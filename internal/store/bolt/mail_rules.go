package bolt

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
	"go.etcd.io/bbolt"
)

func eligibleMailGroup(tx *bbolt.Tx, ids []string, u domain.User) bool {
	for _, id := range ids {
		if !slices.Contains(u.GroupIDs, id) {
			continue
		}
		var group domain.UserGroup
		raw := tx.Bucket(userGroupsBucket).Get([]byte(id))
		if raw != nil && json.Unmarshal(raw, &group) == nil && !group.Disabled {
			return true
		}
	}
	return false
}

// Resolve audiences inside the event transaction. Account events always retain their owner.
func routeRule(tx *bbolt.Tx, rule domain.MailTemplate, admin string, item domain.MailDelivery, queue func(domain.MailDelivery) error) error {
	if item.UserID != "" {
		u, err := storedAccount(tx, item.UserID)
		if err != nil {
			return err
		}
		if u.User.Status != domain.UserStatusActive || !u.User.EmailVerified || u.User.Email != item.Address {
			return nil
		}
		if len(rule.GroupIDs) > 0 && !eligibleMailGroup(tx, rule.GroupIDs, u.User) {
			return nil
		}
		return queue(item)
	}
	if len(rule.GroupIDs) == 0 {
		item.Address = admin
		return queue(item)
	}
	return tx.Bucket(usersBucket).ForEach(func(_, raw []byte) error {
		var u storedUser
		if err := json.Unmarshal(raw, &u); err != nil {
			return err
		}
		if u.User.Status != domain.UserStatusActive || !u.User.EmailVerified || !eligibleMailGroup(tx, rule.GroupIDs, u.User) {
			return nil
		}
		item.UserID, item.Address = u.User.ID, u.User.Email
		return queue(item)
	})
}

func renderMail(t domain.MailTemplate, item domain.MailDelivery, name string) (string, string) {
	fields := map[string]string{"name": name, "title": item.Title, "message": item.Message}
	for k, v := range item.Fields {
		fields[k] = v
	}
	// A queued delivery from an earlier release can predate event-specific fields.
	render := func(template, fallback string) string {
		var replacements []string
		for _, key := range domain.MailFields[item.Kind] {
			if _, ok := fields[key]; !ok && strings.Contains(template, "{"+key+"}") {
				return fallback
			}
		}
		for k, v := range fields {
			replacements = append(replacements, "{"+k+"}", v)
		}
		return strings.NewReplacer(replacements...).Replace(template)
	}
	title := strings.Join(strings.Fields(render(t.Subject, item.Title)), " ")
	return title, render(t.Body, item.Message)
}
