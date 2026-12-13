package bolt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"go.etcd.io/bbolt"
)

func firstUsageToArchive(ctx context.Context, tx *bbolt.Tx) (key []byte, oldest time.Time, err error) {
	c := tx.Bucket(interactiveUsageBucket).Cursor()
	for k, v := c.First(); k != nil; {
		if e := ctx.Err(); e != nil {
			return nil, time.Time{}, e
		}
		stream, _, ok := bytes.Cut(k, []byte{0})
		if !ok {
			return nil, time.Time{}, errors.New("invalid usage stream key")
		}
		var sample domain.InteractiveUsageInterval
		if e := json.Unmarshal(v, &sample); e != nil {
			return nil, time.Time{}, e
		}
		if oldest.IsZero() || sample.IntervalEnd.Before(oldest) {
			key = bytes.Clone(k)
			oldest = sample.IntervalEnd
		}
		k, v = c.Seek(append(bytes.Clone(stream), 1))
	}
	return
}

// Storage runs named in a current baseline can still be extended by a later
// observation; keep those few mutable rows hot even under capacity pressure.
func mutableStorageRows(tx *bbolt.Tx) (map[string]bool, error) {
	active := map[string]bool{}
	err := tx.Bucket(sharedStoragePoints).ForEach(func(k, v []byte) error {
		if string(k) == "@observed" {
			return nil
		}
		var point storagePoint
		if e := json.Unmarshal(v, &point); e != nil {
			return e
		}
		if point.Run != "" {
			active[point.Run] = true
		}
		return nil
	})
	return active, err
}

func nextStorageArchiveDay(tx *bbolt.Tx, mutable map[string]bool) (time.Time, error) {
	c := tx.Bucket(sharedStorageHistory).Cursor()
	for k, _ := c.First(); k != nil; k, _ = c.Next() {
		if mutable[string(k)] {
			continue
		}
		day, _, ok := bytes.Cut(k, []byte{0})
		if !ok {
			return time.Time{}, errors.New("invalid storage run key")
		}
		return time.Parse(time.DateOnly, string(day))
	}
	return time.Time{}, nil
}

func allRowsFit(rows []archiveRow, size int, k, v []byte) bool {
	return len(rows) < archiveBatch && (len(rows) == 0 || size+len(k)+len(v) <= archiveBatchBytes)
}

// RunStateArchive moves one bounded, date-labelled segment. The scheduler
// supplies a pinned directory on a verified shared volume. Repeated calls
// drain the oldest eligible UTC day across all supported history streams.
func (store *Store) RunStateArchive(ctx context.Context, stableDir string, dir *os.File, cutoff time.Time, pressure bool) (int, error) {
	var rows []archiveRow
	var source, catalog []byte
	var day, from, to time.Time
	var owner string
	err := store.database.View(func(tx *bbolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		first, oldest, err := firstUsageToArchive(ctx, tx)
		if err != nil {
			return err
		}
		mutable, err := mutableStorageRows(tx)
		if err != nil {
			return err
		}
		storageDay, err := nextStorageArchiveDay(tx, mutable)
		if err != nil {
			return err
		}
		auditDay, err := oldestAuditRecord(tx)
		if err != nil {
			return err
		}
		source, catalog = interactiveUsageBucket, archivedUsage
		if !storageDay.IsZero() && (oldest.IsZero() || storageDay.Before(oldest)) {
			oldest = storageDay
			source, catalog = sharedStorageHistory, archivedStorage
		}
		if !auditDay.IsZero() && (oldest.IsZero() || auditDay.Before(oldest)) {
			oldest = auditDay
			source, catalog = auditBucket, auditArchives
		}
		if oldest.IsZero() {
			return nil
		}
		day = oldest.UTC().Truncate(24 * time.Hour)
		// Archive complete calendar days on the age schedule.
		if !pressure && day.AddDate(0, 0, 1).After(cutoff) {
			return nil
		}
		if bytes.Equal(source, auditBucket) {
			rows, err = collectAuditRows(tx, day)
			from, to = day, day.AddDate(0, 0, 1)
			return err
		}
		c := tx.Bucket(source).Cursor()
		var prefix []byte
		if bytes.Equal(source, sharedStorageHistory) {
			prefix = []byte(day.Format(time.DateOnly) + "\x00")
			first = prefix
		} else {
			stream, _, _ := bytes.Cut(first, []byte{0})
			prefix = append(bytes.Clone(stream), 0)
		}
		var size int
		for k, v := c.Seek(first); k != nil && bytes.HasPrefix(k, prefix) && allRowsFit(rows, size, k, v); k, v = c.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var start, end time.Time
			if bytes.Equal(source, sharedStorageHistory) {
				if mutable[string(k)] {
					continue
				}
				var interval domain.SharedStorageInterval
				if err := json.Unmarshal(v, &interval); err != nil {
					return err
				}
				start, end = interval.Start, interval.End
			} else {
				var interval domain.InteractiveUsageInterval
				if err := json.Unmarshal(v, &interval); err != nil {
					return err
				}
				if !interval.IntervalEnd.UTC().Truncate(24 * time.Hour).Equal(day) {
					break
				}
				start, end = usageBounds(interval), interval.IntervalEnd
				if len(rows) > 0 && owner != interval.OwnerID {
					return errors.New("usage stream changed owner")
				}
				owner = interval.OwnerID
			}
			if from.IsZero() || start.Before(from) {
				from = start
			}
			if to.IsZero() || end.After(to) {
				to = end
			}
			rows = append(rows, archiveRow{bytes.Clone(k), bytes.Clone(v)})
			size += len(k) + len(v)
		}
		return nil
	})
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	s, err := publishArchive(ctx, stableDir, dir, rows, day)
	if err != nil {
		return 0, err
	}
	s.From, s.To, s.Owner = from, to, owner
	if err := store.database.Update(func(tx *bbolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return commitArchive(tx, source, catalog, s, rows)
	}); err != nil {
		return 0, err
	}
	return len(rows), nil
}

// A single segment cache serves consecutive boundary receipts and tariff
// replays inside one read transaction. Hot-only lookups never touch the share.
type receiptReader struct {
	ctx    context.Context
	tx     *bbolt.Tx
	cached string
	rows   []archiveRow
}

func (r *receiptReader) load(s archiveSegment) ([]archiveRow, error) {
	if r.cached != s.Digest {
		rows, err := readArchive(r.ctx, s)
		if err != nil {
			return nil, err
		}
		r.rows = rows
		r.cached = s.Digest
	}
	return r.rows, nil
}

func (r *receiptReader) walk(first, last []byte, visit func([]byte, []byte) error) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if b := r.tx.Bucket(archivedUsage); b != nil {
		c := b.Cursor()
		for k, v := c.Seek(first); k != nil; k, v = c.Next() {
			var s archiveSegment
			if err := json.Unmarshal(v, &s); err != nil {
				return err
			}
			if bytes.Compare(s.First, last) > 0 {
				break
			}
			rows, err := r.load(s)
			if err != nil {
				return err
			}
			i := sort.Search(len(rows), func(i int) bool { return bytes.Compare(rows[i].Key, first) >= 0 })
			for ; i < len(rows) && bytes.Compare(rows[i].Key, last) <= 0; i++ {
				if err := visit(rows[i].Key, rows[i].Value); err != nil {
					return err
				}
			}
		}
	}
	c := r.tx.Bucket(interactiveUsageBucket).Cursor()
	for k, v := c.Seek(first); k != nil && bytes.Compare(k, last) <= 0; k, v = c.Next() {
		if err := visit(k, v); err != nil {
			return err
		}
	}
	return nil
}

func (r *receiptReader) get(key []byte, out *domain.InteractiveUsageInterval) error {
	if v := r.tx.Bucket(interactiveUsageBucket).Get(key); v != nil {
		return json.Unmarshal(v, out)
	}
	found := false
	err := r.walk(key, key, func(_, v []byte) error { found = true; return json.Unmarshal(v, out) })
	if err == nil && !found {
		return errors.New("missing usage receipt")
	}
	return err
}

// Only an authenticated duplicate can request cold I/O. Release the global
// write transaction while the immutable receipt is read, then re-run normal
// admission checks before acknowledging the retry.
func (store *Store) updateReceipt(ctx context.Context, key []byte, apply func(*bbolt.Tx, func(*domain.InteractiveUsageInterval) error) error) error {
	needCold := errors.New("read archived retry outside write transaction")
	var previous *domain.InteractiveUsageInterval
	update := func(tx *bbolt.Tx) error {
		return apply(tx, func(out *domain.InteractiveUsageInterval) error {
			if v := tx.Bucket(interactiveUsageBucket).Get(key); v != nil {
				return json.Unmarshal(v, out)
			}
			if previous == nil {
				return needCold
			}
			*out = *previous
			return nil
		})
	}
	err := store.database.Update(update)
	if !errors.Is(err, needCold) {
		return err
	}
	previous = new(domain.InteractiveUsageInterval)
	if err := store.database.View(func(tx *bbolt.Tx) error {
		return (&receiptReader{ctx: ctx, tx: tx}).get(key, previous)
	}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(update)
}
