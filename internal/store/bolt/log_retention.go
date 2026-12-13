package bolt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/hosthealth"
	"github.com/xirang-grid/xirang/internal/identity"
	"go.etcd.io/bbolt"
)

var logEntries = []byte("log_retention_entries_v1")
var logOrder = []byte("log_retention_order_v1")
var logSetting = []byte("log_retention_v1")

var eventWatermarks = []byte("log_event_watermarks_v1")
var undatedEventIDs = []byte("log_undated_event_ids_v1")
var undatedExpiry = []byte("log_undated_expiry_v1")

// The kind and owner prefix make clearing obsolete allocation slots proportional
// to the members of this job. The opaque owner key may contain NUL (reports).
func logKey(kind byte, owner string, part string) []byte {
	k := make([]byte, 5, 5+len(owner)+len(part))
	k[0] = kind
	binary.BigEndian.PutUint32(k[1:], uint32(len(owner)))
	k = append(k, owner...)
	return append(k, part...)
}

func parseLogKey(k []byte) (byte, string, string, error) {
	if len(k) < 5 {
		return 0, "", "", errors.New("invalid retention index key")
	}
	n := int(binary.BigEndian.Uint32(k[1:5]))
	if n > len(k)-5 {
		return 0, "", "", errors.New("invalid retention index owner")
	}
	return k[0], string(k[5 : 5+n]), string(k[5+n:]), nil
}

type logEntry struct {
	At     time.Time `json:"at"`
	Bytes  int64     `json:"bytes,omitempty"`
	Source string    `json:"source,omitempty"`
	Digest string    `json:"digest,omitempty"`
}

func orderLogKey(at time.Time, k []byte) []byte {
	// Fixed-width UTC fractional seconds preserve chronological ordering even for
	// timestamps outside UnixNano's range.
	key := at.UTC().AppendFormat(nil, "2006-01-02T15:04:05.000000000Z")
	return append(key, k...)
}

func logSettings(tx *bbolt.Tx) (domain.LogRetention, error) {
	var s domain.LogRetention
	data := tx.Bucket(clusterSettingsBucket).Get(logSetting)
	if data == nil {
		return s, errors.New("log retention index unavailable")
	}
	err := json.Unmarshal(data, &s)
	return s, err
}
func putLogSettings(tx *bbolt.Tx, s domain.LogRetention) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return tx.Bucket(clusterSettingsBucket).Put(logSetting, data)
}
func (store *Store) GetLogRetention(ctx context.Context) (domain.LogRetention, error) {
	var s domain.LogRetention
	if err := ctx.Err(); err != nil {
		return s, err
	}
	err := store.database.View(func(tx *bbolt.Tx) error { var err error; s, err = logSettings(tx); return err })
	return s, err
}
func (store *Store) SetLogRetention(ctx context.Context, limit int64, actor domain.Principal) (domain.LogRetention, error) {
	if actor.Role != "admin" || actor.Subject == "" {
		return domain.LogRetention{}, identity.ErrForbidden
	}
	if limit < 0 || limit > 0 && limit < domain.MinLogRetentionBytes {
		return domain.LogRetention{}, fmt.Errorf("%w: log limit must be zero or at least one GiB", identity.ErrInvalid)
	}
	return store.setLogRetention(ctx, limit, actor)
}
func (store *Store) setLogRetention(ctx context.Context, limit int64, actor domain.Principal) (domain.LogRetention, error) {
	var s domain.LogRetention
	if err := ctx.Err(); err != nil {
		return s, err
	}
	err := store.database.Update(func(tx *bbolt.Tx) error {
		var err error
		s, err = logSettings(tx)
		if err != nil {
			return err
		}
		if s.LimitBytes == limit {
			return nil
		}
		s.LimitBytes = limit
		if err := trimLogs(tx, &s); err != nil {
			return err
		}
		if err := putLogSettings(tx, s); err != nil {
			return err
		}
		now := time.Now().UTC()
		return putAudit(tx, domain.AuditEvent{ID: "log_retention_" + strconv.FormatInt(now.UnixNano(), 10), ActorType: actor.AuthMethod, ActorID: actor.Subject, Action: "cluster.logs.retention", TargetKind: "cluster", TargetID: "logs", Outcome: "updated", OccurredAt: now, Details: map[string]string{"limitBytes": strconv.FormatInt(limit, 10), "usedBytes": strconv.FormatInt(s.UsedBytes, 10)}})
	})
	return s, err
}

func applyLogBudget(tx *bbolt.Tx) error {
	s, err := logSettings(tx)
	if err != nil {
		return err
	}
	if s.LimitBytes == 0 || s.UsedBytes <= s.LimitBytes {
		return nil
	}
	if err := trimLogs(tx, &s); err != nil {
		return err
	}
	return putLogSettings(tx, s)
}
func trimLogs(tx *bbolt.Tx, s *domain.LogRetention) error {
	ordered := tx.Bucket(logOrder)
	for s.LimitBytes > 0 && s.UsedBytes > s.LimitBytes {
		k, ref := ordered.Cursor().First()
		if k == nil {
			return errors.New("log retention index missing oldest record")
		}
		key := bytes.Clone(ref)
		entry, err := readLogEntry(tx, key)
		if err != nil {
			return err
		}
		if entry.Bytes <= 0 || entry.Bytes > s.UsedBytes {
			return errors.New("invalid log retention accounting")
		}
		digest, err := evictLog(tx, key)
		if err != nil {
			return err
		}
		if err := ordered.Delete(orderLogKey(entry.At, key)); err != nil {
			return err
		}
		s.UsedBytes -= entry.Bytes
		entry.Bytes = 0
		entry.Digest = digest
		if err := saveLogEntry(tx, key, entry); err != nil {
			return err
		}
	}
	return nil
}
func readLogEntry(tx *bbolt.Tx, k []byte) (logEntry, error) {
	var entry logEntry
	if raw := tx.Bucket(logEntries).Get(k); raw != nil {
		if err := json.Unmarshal(raw, &entry); err != nil {
			return entry, err
		}
	}
	return entry, nil
}
func saveLogEntry(tx *bbolt.Tx, k []byte, e logEntry) error {
	if e.Bytes == 0 && e.Digest == "" {
		return tx.Bucket(logEntries).Delete(k)
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return tx.Bucket(logEntries).Put(k, raw)
}

// track accounts for a single stored copy. A tombstone retains only a digest
// and observation time so repeated reports cannot refill an evicted field.
func trackLog(tx *bbolt.Tx, k []byte, source string, at time.Time, size int64, digest func() string) (bool, error) {
	old, err := readLogEntry(tx, k)
	if err != nil {
		return false, err
	}
	fingerprint := ""
	if size > 0 && digest != nil {
		fingerprint = digest()
	}
	if old.Bytes == 0 && old.Digest != "" && old.Source == source {
		if size == 0 {
			return false, nil
		}
		if !at.After(old.At) || fingerprint == old.Digest {
			return true, nil
		}
	}
	if old.Bytes == 0 && size == 0 && old.Digest == "" {
		return false, nil
	}
	at = at.UTC()
	// A later heartbeat or final assignment report often repeats an existing
	// tail. Preserve the source observation that first introduced those bytes.
	if old.Bytes == size && old.Source == source && old.Digest == fingerprint {
		return false, nil
	}

	s, err := logSettings(tx)
	if err != nil {
		return false, err
	}
	if old.Bytes > s.UsedBytes || size > math.MaxInt64-(s.UsedBytes-old.Bytes) {
		return false, errors.New("log byte counter overflow")
	}
	if old.Bytes > 0 {
		if err := tx.Bucket(logOrder).Delete(orderLogKey(old.At, k)); err != nil {
			return false, err
		}
	}
	entry := logEntry{At: at, Bytes: size, Source: source, Digest: fingerprint}
	if size > 0 {
		if err := tx.Bucket(logOrder).Put(orderLogKey(at, k), k); err != nil {
			return false, err
		}
	}
	if err := saveLogEntry(tx, k, entry); err != nil {
		return false, err
	}
	s.UsedBytes += size - old.Bytes
	return false, putLogSettings(tx, s)
}

func dropLogEntry(tx *bbolt.Tx, k []byte) error {
	e, err := readLogEntry(tx, k)
	if err != nil {
		return err
	}
	if e.Bytes > 0 {
		s, err := logSettings(tx)
		if err != nil {
			return err
		}
		if e.Bytes > s.UsedBytes {
			return errors.New("invalid retained size")
		}
		s.UsedBytes -= e.Bytes
		if err := tx.Bucket(logOrder).Delete(orderLogKey(e.At, k)); err != nil {
			return err
		}
		if err := putLogSettings(tx, s); err != nil {
			return err
		}
	}
	return tx.Bucket(logEntries).Delete(k)
}
func logDigest(stdout, stderr string) string {
	hash := sha256.New()
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(stdout)))
	hash.Write(n[:])
	hash.Write([]byte(stdout))
	hash.Write([]byte(stderr))
	return hex.EncodeToString(hash.Sum(nil))
}
func trackTails(tx *bbolt.Tx, k []byte, source string, at time.Time, out, errout *string, truncated *bool) error {
	for _, p := range []*string{out, errout} {
		if !utf8.ValidString(*p) {
			*p = string([]rune(*p))
		}
	}
	drop, err := trackLog(tx, k, source, at, int64(len(*out))+int64(len(*errout)), func() string { return logDigest(*out, *errout) })
	if drop {
		*out, *errout = "", ""
		if truncated != nil {
			*truncated = true
		}
	}
	return err
}
func observedAt(preferred *time.Time, fallback time.Time) time.Time {
	if preferred != nil {
		return preferred.UTC()
	}
	return fallback.UTC()
}
func trackJobTails(tx *bbolt.Tx, j *domain.Job) error {
	key := logKey('j', j.ID, "")
	source := strconv.FormatUint(uint64(j.Attempt), 10)
	at := observedAt(j.LogsObservedAt, observedAt(j.FinishedAt, j.CreatedAt))
	if err := trackTails(tx, key, source, at, &j.StdoutTail, &j.StderrTail, &j.LogsTruncated); err != nil {
		return err
	}
	keep := map[string]bool{"": true}
	if j.Allocation != nil {
		for i := range j.Allocation.Members {
			m := &j.Allocation.Members[i]
			part := strconv.Itoa(i)
			keep[part] = true
			at := observedAt(m.LogsObservedAt, observedAt(m.ObservedAt, j.CreatedAt))
			if err := trackTails(tx, logKey('j', j.ID, part), source+"/"+m.AssignmentID, at, &m.StdoutTail, &m.StderrTail, &m.LogsTruncated); err != nil {
				return err
			}
		}
	}
	var removed [][]byte
	cursor := tx.Bucket(logEntries).Cursor()
	for k, _ := cursor.Seek(key); bytes.HasPrefix(k, key); k, _ = cursor.Next() {
		if !keep[string(k[len(key):])] {
			removed = append(removed, bytes.Clone(k))
		}
	}
	for _, k := range removed {
		if err := dropLogEntry(tx, k); err != nil {
			return err
		}
	}
	return nil
}
func trackBuildTail(tx *bbolt.Tx, b *domain.Build) error {
	at := observedAt(b.LogsObservedAt, observedAt(b.FinishedAt, b.StartedAt))
	if at.IsZero() {
		at = b.CreatedAt
	}
	var empty string
	return trackTails(tx, logKey('b', b.ID, ""), "", at, &b.LogTail, &empty, nil)
}

// The terminal assignment report is sometimes the first stored report to
// contain logs. Its payload may repeat a live snapshot already evicted from
// the job/member endpoint. Consult that assignment's watermark before adding
// a new durable copy to the reports endpoint.
func filterTrimmedAssignmentCopy(tx *bbolt.Tx, r *domain.AssignmentReport) error {
	id := tx.Bucket(jobAssignmentsBucket).Get([]byte(r.AssignmentID))
	if id == nil {
		return nil
	}
	j, err := jobFromBucket(tx, string(id))
	if err != nil {
		return err
	}
	if j.Attempt != r.Attempt {
		return nil
	}
	part := ""
	source := strconv.FormatUint(uint64(j.Attempt), 10)
	if j.Allocation != nil {
		index := slices.IndexFunc(j.Allocation.Members, func(m domain.AllocationMember) bool { return m.AssignmentID == r.AssignmentID && m.NodeID == r.NodeID })
		if index < 0 {
			return nil
		}
		part = strconv.Itoa(index)
		source += "/" + r.AssignmentID
	} else if j.AssignmentID != r.AssignmentID || j.NodeID != r.NodeID {
		return nil
	}
	entry, err := readLogEntry(tx, logKey('j', j.ID, part))
	if err != nil {
		return err
	}
	if entry.Bytes == 0 && entry.Digest != "" && entry.Source == source && (!r.OccurredAt.After(entry.At) || entry.Digest == logDigest(r.StdoutTail, r.StderrTail)) {
		r.StdoutTail, r.StderrTail, r.LogsTruncated = "", "", true
	}
	return nil
}

func trackReportTails(tx *bbolt.Tx, key []byte, r *domain.AssignmentReport) error {
	return trackTails(tx, logKey('r', string(key), ""), "", r.OccurredAt, &r.StdoutTail, &r.StderrTail, &r.LogsTruncated)
}
func trackEvent(tx *bbolt.Tx, node, id string, event domain.SystemEvent, data []byte) (bool, error) {
	k := logKey('e', node, id)
	if event.OccurredAt != nil {
		watermark := tx.Bucket(eventWatermarks).Get([]byte(node))
		if watermark != nil && bytes.Compare(orderLogKey(*event.OccurredAt, []byte(id)), watermark) <= 0 {
			return true, nil
		}
	} else if tx.Bucket(undatedEventIDs).Get(k) != nil {
		return true, nil
	}
	return trackLog(tx, k, "", observedAt(event.OccurredAt, event.ReceivedAt), int64(len(data)), nil)
}

// Dated events need a single chronological watermark per node. For undated
// events the stable ID is the only identity across deliveries with different
// receive times; keep it for the source history window, beyond the Agent outbox TTL.
func rememberEventTrim(tx *bbolt.Tx, node, id string, raw []byte, now time.Time) error {
	var event domain.SystemEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return err
	}
	if event.OccurredAt != nil {
		mark := orderLogKey(*event.OccurredAt, []byte(id))
		b := tx.Bucket(eventWatermarks)
		if bytes.Compare(mark, b.Get([]byte(node))) > 0 {
			return b.Put([]byte(node), mark)
		}
		return nil
	}
	key := logKey('e', node, id)
	until := orderLogKey(now.Add(hosthealth.Retention), key)
	if err := tx.Bucket(undatedEventIDs).Put(key, until); err != nil {
		return err
	}
	return tx.Bucket(undatedExpiry).Put(until, key)
}
func pruneEventReplayIDs(tx *bbolt.Tx, now time.Time) error {
	expires := tx.Bucket(undatedExpiry)
	// All keys at now lie below the immediate successor prefix.
	end := orderLogKey(now.Add(time.Nanosecond), nil)
	for {
		k, id := expires.Cursor().First()
		if k == nil || bytes.Compare(k, end) >= 0 {
			return nil
		}
		if err := tx.Bucket(undatedEventIDs).Delete(id); err != nil {
			return err
		}
		if err := expires.Delete(k); err != nil {
			return err
		}
	}
}

func evictLog(tx *bbolt.Tx, k []byte) (string, error) {
	kind, owner, part, err := parseLogKey(k)
	if err != nil {
		return "", err
	}
	var bucket *bbolt.Bucket
	var value any
	var out, stderr *string
	var key = []byte(owner)
	switch kind {
	case 'j':
		j, err := jobFromBucket(tx, owner)
		if err != nil {
			return "", err
		}
		bucket = tx.Bucket(jobsBucket)
		value = &j
		if part == "" {
			out, stderr = &j.StdoutTail, &j.StderrTail
			j.LogsTruncated = true
		} else {
			i, err := strconv.Atoi(part)
			if err != nil || j.Allocation == nil || i < 0 || i >= len(j.Allocation.Members) {
				return "", errors.New("invalid member log index")
			}
			m := &j.Allocation.Members[i]
			out, stderr = &m.StdoutTail, &m.StderrTail
			m.LogsTruncated = true
		}
	case 'r':
		var r domain.AssignmentReport
		bucket = tx.Bucket(assignmentsBucket)
		if err := json.Unmarshal(bucket.Get(key), &r); err != nil {
			return "", err
		}
		out, stderr = &r.StdoutTail, &r.StderrTail
		r.LogsTruncated = true
		value = &r
	case 'b':
		var b domain.Build
		bucket = tx.Bucket(buildsBucket)
		if err := json.Unmarshal(bucket.Get(key), &b); err != nil {
			return "", err
		}
		var empty string
		out, stderr = &b.LogTail, &empty
		value = &b
	case 'e':
		bucket = tx.Bucket(systemEventsBucket).Bucket(key)
		if bucket == nil || bucket.Get([]byte(part)) == nil {
			return "", errors.New("state event missing from retention index")
		}
		if err := rememberEventTrim(tx, owner, part, bucket.Get([]byte(part)), time.Now().UTC()); err != nil {
			return "", err
		}
		return "", bucket.Delete([]byte(part))
	default:
		return "", errors.New("unknown log retention record type")
	}
	digest := logDigest(*out, *stderr)
	*out, *stderr = "", ""
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return digest, bucket.Put(key, raw)
}

// Backfill once per state image, without emitting notifications or rewriting
// historical job metadata. Subsequent opens use the persisted indexed count.
func ensureLogRetention(tx *bbolt.Tx) error {
	if tx.Bucket(clusterSettingsBucket).Get(logSetting) != nil {
		return nil
	}
	for _, name := range [][]byte{logEntries, logOrder, eventWatermarks, undatedEventIDs, undatedExpiry} {
		if _, err := tx.CreateBucketIfNotExists(name); err != nil {
			return err
		}
	}
	if err := putLogSettings(tx, domain.LogRetention{}); err != nil {
		return err
	}
	if err := tx.Bucket(jobsBucket).ForEach(func(_, raw []byte) error {
		var j domain.Job
		if err := json.Unmarshal(raw, &j); err != nil {
			return err
		}
		return trackJobTails(tx, &j)
	}); err != nil {
		return err
	}
	if err := tx.Bucket(buildsBucket).ForEach(func(_, raw []byte) error {
		var b domain.Build
		if err := json.Unmarshal(raw, &b); err != nil {
			return err
		}
		return trackBuildTail(tx, &b)
	}); err != nil {
		return err
	}
	if err := tx.Bucket(assignmentsBucket).ForEach(func(k, raw []byte) error {
		var r domain.AssignmentReport
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		return trackReportTails(tx, k, &r)
	}); err != nil {
		return err
	}
	root := tx.Bucket(systemEventsBucket)
	return root.ForEach(func(node, raw []byte) error {
		b := root.Bucket(node)
		if b == nil {
			return errors.New("invalid system event bucket")
		}
		return b.ForEach(func(k, data []byte) error {
			var ev domain.SystemEvent
			if err := json.Unmarshal(data, &ev); err != nil {
				return err
			}
			_, err := trackEvent(tx, string(node), string(k), ev, data)
			return err
		})
	})
}
