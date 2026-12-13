package bolt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"go.etcd.io/bbolt"
)

var auditArchives = []byte("audit_archives_v1")

const auditTimeLayout = "20060102T150405.000000000Z"

// All writers prefix the key with UTC time. Keep undated legacy records online.
func oldestAuditRecord(tx *bbolt.Tx) (time.Time, error) {
	k, _ := tx.Bucket(auditBucket).Cursor().Seek([]byte("00010101T000000.000000001Z"))
	if k == nil {
		return time.Time{}, nil
	}
	stamp, _, ok := strings.Cut(string(k), "_")
	if !ok {
		return time.Time{}, errors.New("invalid audit timestamp key")
	}
	return time.Parse(auditTimeLayout, stamp)
}

func collectAuditRows(tx *bbolt.Tx, day time.Time) ([]archiveRow, error) {
	prefix := []byte(day.UTC().Format("20060102") + "T")
	c := tx.Bucket(auditBucket).Cursor()
	var rows []archiveRow
	size := 0
	for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
		if bytes.HasPrefix(k, []byte("00010101T000000.000000000Z_")) {
			continue
		}
		rows = append(rows, archiveRow{Key: bytes.Clone(k), Value: bytes.Clone(v)})
		size += len(k) + len(v)
		if len(rows) >= archiveBatch || size >= archiveBatchBytes {
			break
		}
	}
	return rows, nil
}

// A replay of an audit event already moved to cold storage must not create a
// second hot copy. Usually the key is newer than the entire catalog.
func storeAuditRow(tx *bbolt.Tx, key, value []byte) error {
	if b := tx.Bucket(auditArchives); b != nil {
		c := b.Cursor()
		for _, manifest := c.Seek(key); manifest != nil; _, manifest = c.Next() {
			var seg archiveSegment
			if err := json.Unmarshal(manifest, &seg); err != nil {
				return err
			}
			if bytes.Compare(seg.First, key) > 0 {
				continue
			}
			rows, err := readArchive(context.Background(), seg)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if bytes.Equal(row.Key, key) {
					if !bytes.Equal(row.Value, value) {
						return errors.New("archived audit event is immutable")
					}
					return nil
				}
			}
		}
	}
	return tx.Bucket(auditBucket).Put(key, value)
}

func listAuditHistory(ctx context.Context, tx *bbolt.Tx, limit int) ([]domain.AuditEvent, error) {
	// Merge late events with the archived prefix. The ordinary recent-only
	// listing reads no archive files when their newest key precedes the cutoff.
	values := make(map[string][]byte, limit)
	var floor []byte
	c := tx.Bucket(auditBucket).Cursor()
	for k, v := c.Last(); k != nil && len(values) < limit; k, v = c.Prev() {
		values[string(k)] = v
		if len(values) == limit {
			floor = k
		}
	}
	var segments []archiveSegment
	if err := scanArchive(tx, auditArchives, func(s archiveSegment) error {
		if floor == nil || bytes.Compare(s.Last, floor) >= 0 {
			segments = append(segments, s)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	slices.SortFunc(segments, func(a, b archiveSegment) int { return bytes.Compare(b.Last, a.Last) })
	for _, segment := range segments {
		if floor != nil && bytes.Compare(segment.Last, floor) < 0 {
			break
		}
		rows, err := readArchive(ctx, segment)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if floor != nil && bytes.Compare(row.Key, floor) < 0 {
				continue
			}
			key := string(row.Key)
			if _, exists := values[key]; !exists {
				values[key] = row.Value
			}
		}
		if len(values) >= limit {
			keys := make([]string, 0, len(values))
			for key := range values {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			floor = []byte(keys[len(keys)-limit])
			for _, key := range keys[:len(keys)-limit] {
				delete(values, key)
			}
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	result := make([]domain.AuditEvent, 0, len(keys))
	for i := len(keys) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var event domain.AuditEvent
		if err := json.Unmarshal(values[keys[i]], &event); err != nil {
			return nil, err
		}
		result = append(result, event)
	}
	return result, nil
}
