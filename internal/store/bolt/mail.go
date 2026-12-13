package bolt

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"go.etcd.io/bbolt"
)

var mailBroadcasts = []byte("mail_broadcasts")
var mailOutbox = []byte("mail_outbox")
var mailReceipts = []byte("mail_receipts")
var mailChallenges = []byte("mail_challenges")

type storedMailSettings struct {
	RuleVersion int
	Settings    domain.MailSettings
	Password    string
}

func readMailSettings(tx *bbolt.Tx) (storedMailSettings, error) {
	record := storedMailSettings{Settings: domain.DefaultMailSettings()}
	if raw := tx.Bucket(clusterSettingsBucket).Get([]byte("mail")); raw != nil {
		if err := json.Unmarshal(raw, &record); err != nil {
			return record, err
		}
	}
	if record.RuleVersion == 0 {
		for id, preset := range domain.DefaultMailSettings().Templates {
			prior := record.Settings.Templates[id]
			if prior.Subject == "[XIRANG] {title}" && prior.Body == "{message}" {
				preset.Enabled = prior.Enabled
				record.Settings.Templates[id] = preset
			}
		}
	}
	return record, nil
}
func putMailJSON(bucket *bbolt.Bucket, key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return bucket.Put([]byte(key), data)
}
func (store *Store) MailSettings(ctx context.Context) (domain.MailSettings, error) {
	var result domain.MailSettings
	if err := ctx.Err(); err != nil {
		return result, err
	}
	err := store.database.View(func(tx *bbolt.Tx) error {
		r, err := readMailSettings(tx)
		result = r.Settings
		return err
	})
	return result, err
}
func (store *Store) SaveMailSettings(ctx context.Context, settings domain.MailSettings, password *string, actor domain.Principal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		old, err := readMailSettings(tx)
		if err != nil {
			return err
		}
		if settings.Revision != old.Settings.Revision {
			return identity.ErrConflict
		}
		for ruleID, rule := range settings.Templates {
			seen := map[string]bool{}
			for _, id := range rule.GroupIDs {
				// A deleted audience remains empty until an administrator changes it.
				known := tx.Bucket(userGroupsBucket).Get([]byte(id)) != nil || slices.Contains(old.Settings.Templates[ruleID].GroupIDs, id)
				if id == "" || seen[id] || !known {
					return identity.ErrInvalid
				}
				seen[id] = true
			}
		}
		if err := resetChangedThermalRules(tx, old.Settings, settings); err != nil {
			return err
		}
		settings.Revision++
		secret := old.Password
		if password != nil {
			secret = *password
		} else if settings.Host != old.Settings.Host || settings.Port != old.Settings.Port || settings.Username != old.Settings.Username {
			secret = ""
		}
		if settings.Enabled && settings.Username != "" && secret == "" {
			return identity.ErrInvalid
		}
		if settings.Username == "" {
			secret = ""
		}
		settings.HasPassword = secret != ""
		if err := putMailJSON(tx.Bucket(clusterSettingsBucket), "mail", storedMailSettings{RuleVersion: 1, Settings: settings, Password: secret}); err != nil {
			return err
		}
		now := time.Now().UTC()
		return putAudit(tx, domain.AuditEvent{ID: fmt.Sprintf("mail_settings_%d", now.UnixNano()), ActorID: actor.Subject, ActorType: actor.AuthMethod, Action: "mail.settings.updated", TargetKind: "cluster", TargetID: "mail", OccurredAt: now, Outcome: "succeeded"})
	})
}
func mailKey(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])
}

func enqueueMail(tx *bbolt.Tx, kind, event, user, address, title, message string, now time.Time, data ...domain.MailEventData) error {
	_, err := enqueueMailIfNew(tx, kind, event, user, address, title, message, now, data...)
	return err
}
func enqueueMailIfNew(tx *bbolt.Tx, kind, event, user, address, title, message string, now time.Time, data ...domain.MailEventData) (bool, error) {
	if tx.Bucket(clusterSettingsBucket).Get([]byte("mail")) == nil {
		return false, nil
	}
	config, err := readMailSettings(tx)
	if err != nil || !config.Settings.Enabled {
		return false, err
	}
	item := domain.MailDelivery{Kind: kind, UserID: user, Address: address, Title: title, Message: message, Created: now, Next: now, Expires: now.Add(7 * 24 * time.Hour)}
	var selected string
	if len(data) > 0 {
		if data[0].RuleID != "" && data[0].Revision != config.Settings.Revision {
			return false, nil
		}
		selected = data[0].RuleID
		item.Fields = data[0].Fields
	}
	changed := false
	security := kind == domain.MailVerify || kind == domain.MailReset
	queue := func(m domain.MailDelivery) error {
		if m.Address == "" {
			return nil
		}
		key := mailKey(m.RuleID, event, m.UserID, m.Address)
		if security {
			m.ID = "0-" + key
		} else {
			m.ID = "1-" + key
		}
		if tx.Bucket(mailOutbox).Get([]byte(m.ID)) != nil || tx.Bucket(mailReceipts).Get([]byte(m.ID)) != nil {
			return nil
		}
		changed = true
		return putMailJSON(tx.Bucket(mailOutbox), m.ID, m)
	}
	if security {
		u, err := storedAccount(tx, user)
		if err != nil {
			return false, err
		}
		item.Generation = u.MailGeneration
		event = fmt.Sprintf("%s/%d", event, item.Generation)
		item.Expires = now.Add(20 * time.Minute)
		item.RuleID = kind
		err = queue(item)
		return changed, err
	}
	for id, rule := range config.Settings.Templates {
		if !rule.Enabled || rule.Event(id) != kind || (selected != "" && id != selected) {
			continue
		}
		item.RuleID = id
		if err := routeRule(tx, rule, config.Settings.AdminEmail, item, queue); err != nil {
			return false, err
		}
	}
	return changed, nil
}
func (store *Store) QueueMail(ctx context.Context, kind, event string, user domain.User, title, message string, now time.Time, data ...domain.MailEventData) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var changed bool
	err := store.database.Update(func(tx *bbolt.Tx) error {
		var err error
		changed, err = enqueueMailIfNew(tx, kind, event, user.ID, user.Email, title, message, now, data...)
		return err
	})
	return changed, err
}

type mailChallenge struct {
	Digest  [32]byte
	Address string
	Expires time.Time
}

func challengeKey(kind, user string) string { return kind + "/" + user }
func invalidateMailChallenges(tx *bbolt.Tx, user string) error {
	for _, kind := range []string{domain.MailVerify, domain.MailReset} {
		if err := tx.Bucket(mailChallenges).Delete([]byte(challengeKey(kind, user))); err != nil {
			return err
		}
	}
	return nil
}
func requestChallenge(tx *bbolt.Tx, user domain.User, kind string, now time.Time) error {
	// A stable slot limits requests to one per account and mailbox every five minutes.
	slot := fmt.Sprint(now.Unix() / 300)
	return enqueueMail(tx, kind, slot, user.ID, user.Email, "", "", now)
}
func (store *Store) SetAccountEmail(ctx context.Context, id, email string, generation uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		u, err := storedAccount(tx, id)
		if err != nil {
			return err
		}
		if u.User.Status != domain.UserStatusActive || u.User.CredentialGeneration != generation {
			return identity.ErrForbidden
		}
		return applyAccountEmail(tx, &u, email, domain.Principal{Subject: id, AuthMethod: "local_password"})
	})
}

func (store *Store) SetManagedAccountEmail(ctx context.Context, id, expectedEmail, email string, actor domain.Principal) (domain.User, error) {
	if err := ctx.Err(); err != nil {
		return domain.User{}, err
	}
	if actor.Role != "admin" || actor.Subject == "" {
		return domain.User{}, identity.ErrForbidden
	}
	var result domain.User
	err := store.database.Update(func(tx *bbolt.Tx) error {
		if actor.UserID != "" {
			admin, err := storedAccount(tx, actor.UserID)
			if err != nil {
				return err
			}
			if admin.User.Role != "admin" || admin.User.Status != domain.UserStatusActive || admin.User.CredentialGeneration != actor.CredentialGeneration {
				return identity.ErrForbidden
			}
		}
		u, err := storedAccount(tx, id)
		if err != nil {
			return err
		}
		if u.User.Status == domain.UserStatusRetired {
			return identity.ErrConflict
		}
		if u.User.Email != email {
			if u.User.Email != expectedEmail {
				return identity.ErrConflict
			}
			if err := applyAccountEmail(tx, &u, email, actor); err != nil {
				return err
			}
		}
		result = u.User
		return nil
	})
	return result, err
}

// Both account editors invalidate all outstanding codes, change the delivery
// generation, and audit the actor in the same transaction as the address.
func applyAccountEmail(tx *bbolt.Tx, u *storedUser, email string, actor domain.Principal) error {
	id := u.User.ID
	now := time.Now().UTC()
	if u.User.Email != email {
		if err := invalidateMailChallenges(tx, id); err != nil {
			return err
		}
		u.MailGeneration++
		u.User.Email = email
		u.User.EmailVerified = false
		u.User.UpdatedAt = now
		if err := putMailJSON(tx.Bucket(usersBucket), id, u); err != nil {
			return err
		}
		if err := putAudit(tx, domain.AuditEvent{ID: fmt.Sprintf("account_email_changed_%s_%d", id, now.UnixNano()), ActorType: actor.AuthMethod, ActorID: actor.Subject, Action: "access.email.changed", TargetKind: "user", TargetID: id, Outcome: "succeeded", OccurredAt: now}); err != nil {
			return err
		}
	}
	if email != "" && !u.User.EmailVerified && (u.User.Status == domain.UserStatusActive || u.User.Status == domain.UserStatusPending) {
		return requestChallenge(tx, u.User, domain.MailVerify, now)
	}
	return nil
}

func (store *Store) ForgotPassword(ctx context.Context, username, email string) (bool, error) {
	var changed bool
	if err := ctx.Err(); err != nil {
		return false, err
	}
	err := store.database.Update(func(tx *bbolt.Tx) error {
		id := tx.Bucket(usernamesBucket).Get([]byte(strings.ToLower(strings.TrimSpace(username))))
		if id == nil {
			return nil
		}
		u, err := storedAccount(tx, string(id))
		if err != nil {
			return err
		}
		if u.User.Status != domain.UserStatusActive || !u.User.EmailVerified || !strings.EqualFold(email, u.User.Email) {
			return nil
		}
		now := time.Now().UTC()
		slot := fmt.Sprint(now.Unix() / 300)
		changed, err = enqueueMailIfNew(tx, domain.MailReset, slot, u.User.ID, u.User.Email, "", "", now)
		return err
	})
	return changed, err
}
func checkChallenge(tx *bbolt.Tx, kind, username, code string, now time.Time) (storedUser, error) {
	var u storedUser
	id := tx.Bucket(usernamesBucket).Get([]byte(strings.ToLower(strings.TrimSpace(username))))
	if id == nil {
		return u, identity.ErrInvalid
	}
	u, err := storedAccount(tx, string(id))
	if err != nil {
		return u, err
	}
	var c mailChallenge
	raw := tx.Bucket(mailChallenges).Get([]byte(challengeKey(kind, u.User.ID)))
	if raw == nil {
		return u, identity.ErrInvalid
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return u, err
	}
	sum := sha256.Sum256([]byte(code))
	if !now.Before(c.Expires) || c.Address != u.User.Email || subtle.ConstantTimeCompare(sum[:], c.Digest[:]) != 1 {
		return u, identity.ErrInvalid
	}
	if kind == domain.MailReset && (!u.User.EmailVerified || u.User.Status != domain.UserStatusActive) {
		return u, identity.ErrInvalid
	}
	if kind == domain.MailVerify && (u.User.EmailVerified || (u.User.Status != domain.UserStatusPending && u.User.Status != domain.UserStatusActive)) {
		return u, identity.ErrInvalid
	}
	return u, nil
}
func (store *Store) CheckResetCode(ctx context.Context, username, code string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.View(func(tx *bbolt.Tx) error {
		_, err := checkChallenge(tx, domain.MailReset, username, code, time.Now())
		return err
	})
}
func welcomeMail(tx *bbolt.Tx, u domain.User, now time.Time) error {
	if !u.EmailVerified || u.Status != domain.UserStatusActive || u.ApprovedAt == nil {
		return nil
	}
	return enqueueMail(tx, domain.MailActivation, u.ApprovedAt.Format(time.RFC3339Nano), u.ID, u.Email, "账户已开通 / Account activated", "XIRANG: "+u.Username+" — 账户已开通，可登录控制台。 Your account is active. You can now sign in.", now)
}
func (store *Store) ConsumeMailCode(ctx context.Context, kind, username, code, passwordHash string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var id string
	err := store.database.Update(func(tx *bbolt.Tx) error {
		now := time.Now().UTC()
		u, err := checkChallenge(tx, kind, username, code, now)
		if err != nil {
			return err
		}
		id = u.User.ID
		if kind == domain.MailReset {
			if passwordHash == "" {
				return identity.ErrInvalid
			}
			if err := revokeAccountCredentials(tx, id, now); err != nil {
				return err
			}
			u.MailGeneration++
			u.PasswordHash = passwordHash
			u.User.CredentialGeneration++
		} else if kind == domain.MailVerify {
			u.User.EmailVerified = true
		} else {
			return identity.ErrInvalid
		}
		u.User.UpdatedAt = now
		if err := invalidateMailChallenges(tx, id); err != nil {
			return err
		}
		if err := putMailJSON(tx.Bucket(usersBucket), id, u); err != nil {
			return err
		}
		if kind == domain.MailVerify {
			if err := welcomeMail(tx, u.User, now); err != nil {
				return err
			}
		}
		return putAudit(tx, domain.AuditEvent{ID: fmt.Sprintf("account_mail_%s_%d", id, now.UnixNano()), ActorType: "email_challenge", ActorID: id, Action: "access.email." + kind, TargetKind: "user", TargetID: id, Outcome: "succeeded", OccurredAt: now})
	})
	return id, err
}

func (store *Store) DueMail(ctx context.Context, now time.Time, limit int) ([]string, error) {
	var ids []string
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	err := store.database.View(func(tx *bbolt.Tx) error {
		c := tx.Bucket(mailOutbox).Cursor()
		for k, v := c.First(); k != nil && len(ids) < limit; k, v = c.Next() {
			var m domain.MailDelivery
			if err := json.Unmarshal(v, &m); err != nil {
				return err
			}
			if !m.Next.After(now) || !m.Expires.After(now) {
				ids = append(ids, string(k))
			}
		}
		return nil
	})
	return ids, err
}

// PrepareMail rechecks the recipient and policy, then leases the delivery. Codes
// exist in plaintext only between this transaction and the SMTP transport.
func (store *Store) PrepareMail(ctx context.Context, id string, now time.Time) (domain.MailDelivery, domain.MailSettings, string, error) {
	var m domain.MailDelivery
	var config storedMailSettings
	if err := ctx.Err(); err != nil {
		return m, config.Settings, "", err
	}
	err := store.database.Update(func(tx *bbolt.Tx) error {
		box := tx.Bucket(mailOutbox)
		raw := box.Get([]byte(id))
		if raw == nil {
			return nil
		}
		var item domain.MailDelivery
		if err := json.Unmarshal(raw, &item); err != nil {
			return err
		}
		var err error
		config, err = readMailSettings(tx)
		if err != nil {
			return err
		}
		if !config.Settings.Enabled || !item.Expires.After(now) {
			return box.Delete([]byte(id))
		}
		if item.Next.After(now) {
			return nil
		}
		security := item.Kind == domain.MailVerify || item.Kind == domain.MailReset
		if item.RuleID == "" {
			item.RuleID = item.Kind
		}
		rule := config.Settings.Templates[item.RuleID]
		if !security && (!rule.Enabled || rule.Event(item.RuleID) != item.Kind) {
			return box.Delete([]byte(id))
		}
		name := ""
		if item.UserID != "" {
			u, err := storedAccount(tx, item.UserID)
			if err != nil {
				return err
			}
			valid := u.User.Status == domain.UserStatusActive && u.User.EmailVerified
			if item.Kind == domain.MailVerify {
				valid = (u.User.Status == domain.UserStatusActive || u.User.Status == domain.UserStatusPending) && !u.User.EmailVerified
			}
			if !security && len(rule.GroupIDs) > 0 && !eligibleMailGroup(tx, rule.GroupIDs, u.User) {
				valid = false
			}
			if !security && !domain.MailForAccount(item.Kind) && len(rule.GroupIDs) == 0 {
				valid = false
			}
			if !valid || u.User.Email != item.Address || (security && item.Generation != u.MailGeneration) {
				return box.Delete([]byte(id))
			}
			name = u.User.Username
		} else if item.Address != config.Settings.AdminEmail || len(rule.GroupIDs) > 0 {
			return box.Delete([]byte(id))
		}
		item.Attempts++
		item.Next = now.Add(2 * time.Minute)
		if err := putMailJSON(box, id, item); err != nil {
			return err
		}
		m = item
		if security {
			challenges := tx.Bucket(mailChallenges)
			key := challengeKey(item.Kind, item.UserID)
			if old := challenges.Get([]byte(key)); old != nil {
				var prior mailChallenge
				if err := json.Unmarshal(old, &prior); err != nil {
					return err
				}
				if prior.Expires.After(item.Expires) {
					m = domain.MailDelivery{}
					return box.Delete([]byte(id))
				}
			}
			settings := tx.Bucket(clusterSettingsBucket)
			secret := settings.Get([]byte("mail-code-key"))
			if secret == nil {
				secret = make([]byte, 32)
				if _, err := rand.Read(secret); err != nil {
					return err
				}
				if err := settings.Put([]byte("mail-code-key"), secret); err != nil {
					return err
				}
			}
			mac := hmac.New(sha256.New, secret)
			mac.Write([]byte(id))
			code := base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:24])
			if err := putMailJSON(challenges, key, mailChallenge{sha256.Sum256([]byte(code)), item.Address, item.Expires}); err != nil {
				return err
			}
			m.Title = "[XIRANG] 验证邮箱 / Verify email"
			if item.Kind == domain.MailReset {
				m.Title = "[XIRANG] 重置密码 / Reset password"
			}
			m.Message = fmt.Sprintf("%s\n\n账户 / Account: %s\n验证码 / Code: %s\n有效期至 / Expires: %s UTC\n", m.Title, name, code, item.Expires.UTC().Format("2006-01-02 15:04"))
		} else {
			m.Title, m.Message = renderMail(rule, m, name)
		}
		return nil
	})
	return m, config.Settings, config.Password, err
}
func (store *Store) CompleteMail(ctx context.Context, id string, attempt int, now time.Time, failure *domain.MailFailure) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		box := tx.Bucket(mailOutbox)
		raw := box.Get([]byte(id))
		if raw == nil {
			return nil
		}
		var m domain.MailDelivery
		if err := json.Unmarshal(raw, &m); err != nil {
			return err
		}
		if m.Attempts != attempt {
			return nil
		}
		if failure == nil {
			if err := putMailJSON(tx.Bucket(clusterSettingsBucket), "mail-last-accepted", now); err != nil {
				return err
			}
			if err := box.Delete([]byte(id)); err != nil {
				return err
			}
			return putMailJSON(tx.Bucket(mailReceipts), id, now)
		}
		if err := putMailJSON(tx.Bucket(clusterSettingsBucket), "mail-last-failure", now); err != nil {
			return err
		}
		if err := putMailJSON(tx.Bucket(clusterSettingsBucket), "mail-last-failure-detail", failure); err != nil {
			return err
		}
		m.Next = now.Add(time.Minute << min(m.Attempts-1, 8))
		return putMailJSON(box, id, m)
	})
}
func (store *Store) PruneMail(ctx context.Context, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		for _, bucket := range [][]byte{mailReceipts, mailChallenges} {
			b := tx.Bucket(bucket)
			var keys []string
			if err := b.ForEach(func(k, v []byte) error {
				var expiry time.Time
				if string(bucket) == string(mailReceipts) {
					if err := json.Unmarshal(v, &expiry); err != nil {
						return err
					}
					expiry = expiry.Add(45 * 24 * time.Hour)
				} else {
					var c mailChallenge
					if err := json.Unmarshal(v, &c); err != nil {
						return err
					}
					expiry = c.Expires
				}
				if !expiry.After(now) {
					keys = append(keys, string(k))
				}
				return nil
			}); err != nil {
				return err
			}
			for _, key := range keys {
				if err := b.Delete([]byte(key)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// A broadcast and its idempotency receipt commit with all recipient rows.
func (store *Store) Announce(ctx context.Context, id, title, message string, actor domain.Principal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		config, err := readMailSettings(tx)
		if err != nil {
			return err
		}
		if !config.Settings.Enabled || !config.Settings.EnabledFor(domain.MailAnnouncement) {
			return identity.ErrConflict
		}
		now := time.Now().UTC()
		auditID := "mail_announcement_" + mailKey(actor.Subject, id)
		digest := mailKey(title, message)
		if raw := tx.Bucket(mailBroadcasts).Get([]byte(auditID)); raw != nil {
			if string(raw) != digest {
				return identity.ErrConflict
			}
			return nil
		}
		if err := tx.Bucket(mailBroadcasts).Put([]byte(auditID), []byte(digest)); err != nil {
			return err
		}
		count := 0
		err = tx.Bucket(usersBucket).ForEach(func(_, raw []byte) error {
			var u storedUser
			if err := json.Unmarshal(raw, &u); err != nil {
				return err
			}
			if u.User.Status != domain.UserStatusActive || !u.User.EmailVerified {
				return nil
			}
			added, err := enqueueMailIfNew(tx, domain.MailAnnouncement, auditID, u.User.ID, u.User.Email, title, message, now)
			if added {
				count++
			}
			return err
		})
		if err != nil {
			return err
		}
		return putAudit(tx, domain.AuditEvent{ID: auditID, ActorID: actor.Subject, ActorType: actor.AuthMethod, Action: "mail.announcement.queued", TargetKind: "announcement", TargetID: id, Outcome: "succeeded", OccurredAt: now, Details: map[string]string{"recipients": fmt.Sprint(count), "digest": mailKey(title, message)}})
	})
}

func (s *Store) MailStatus(ctx context.Context) (domain.MailStatus, error) {
	var status domain.MailStatus
	if err := ctx.Err(); err != nil {
		return status, err
	}
	err := s.database.View(func(tx *bbolt.Tx) error {
		settings := tx.Bucket(clusterSettingsBucket)
		if raw := settings.Get([]byte("mail-last-failure-detail")); raw != nil {
			if err := json.Unmarshal(raw, &status.LastFailureDetail); err != nil {
				return err
			}
		}
		for k, dest := range map[string]**time.Time{"mail-last-accepted": &status.LastAccepted, "mail-last-failure": &status.LastFailure} {
			if raw := settings.Get([]byte(k)); raw != nil {
				if err := json.Unmarshal(raw, dest); err != nil {
					return err
				}
			}
		}
		return tx.Bucket(mailOutbox).ForEach(func(_, raw []byte) error {
			var item domain.MailDelivery
			if err := json.Unmarshal(raw, &item); err != nil {
				return err
			}
			if item.Attempts > 0 {
				status.Retrying++
			} else {
				status.Queued++
			}
			return nil
		})
	})
	return status, err
}

func revokeAccountCredentials(tx *bbolt.Tx, id string, now time.Time) error {
	bucket := tx.Bucket(apiTokensBucket)
	var revoke []domain.APIToken
	if err := bucket.ForEach(func(_, raw []byte) error {
		var token domain.APIToken
		if err := json.Unmarshal(raw, &token); err != nil {
			return err
		}
		if token.UserID == id && token.RevokedAt == nil && token.ExpiresAt.After(now) {
			token.RevokedAt = &now
			revoke = append(revoke, token)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, token := range revoke {
		if err := putMailJSON(bucket, token.ID, token); err != nil {
			return err
		}
	}
	return nil
}
