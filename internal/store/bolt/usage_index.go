// Copyright and license information is in LICENSE.
package bolt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"strconv"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"go.etcd.io/bbolt"
)

var usageBlocks = []byte("billing_hour_blocks_v1")
var usageCountVersion = []byte("interactive_usage_count_version")
var usageExceptions = []byte("billing_boundary_intervals_v1")

// The raw WAL remains authoritative. A block contains consecutive samples of
// one job within a UTC hour. A tariff change inside the block requires replay
// of its original receipts to preserve fractional charges exactly.
type usageBlock struct {
	Sample      domain.InteractiveUsageInterval
	First, Last string
	Replay      bool
}

func usageBounds(s domain.InteractiveUsageInterval) time.Time {
	if s.GapStart != nil && s.GapStart.Before(s.IntervalStart) {
		return *s.GapStart
	}
	return s.IntervalStart
}

func usageBlockKey(s domain.InteractiveUsageInterval) string {
	start, end := s.IntervalStart.UTC(), s.IntervalEnd.UTC()
	if s.Gap || !end.After(start) || end.After(start.Truncate(time.Hour).Add(time.Hour)) {
		return ""
	}
	return start.Format(time.DateOnly) + "\x00" + s.OwnerID + "\x00" + start.Format("15") + "\x00" + s.JobID
}

func (b *usageBlock) add(key []byte, s domain.InteractiveUsageInterval) {
	if b.First == "" {
		b.First, b.Last = string(key), string(key)
		b.Sample = domain.InteractiveUsageInterval{InteractiveUsageRecord: domain.InteractiveUsageRecord{IntervalStart: s.IntervalStart, IntervalEnd: s.IntervalEnd, Phase: s.Phase, WorkspaceBytes: s.WorkspaceBytes}, OwnerID: s.OwnerID, OwnerName: s.OwnerName, Delta: s.Delta}
		return
	}
	b.First = min(b.First, string(key))
	b.Last = max(b.Last, string(key))
	if s.IntervalStart.Before(b.Sample.IntervalStart) {
		b.Sample.IntervalStart = s.IntervalStart
	}
	if s.IntervalEnd.After(b.Sample.IntervalEnd) {
		b.Sample.IntervalEnd = s.IntervalEnd
	}
	if s.Phase == "storage" {
		b.Sample.Phase = s.Phase
	}
	b.Sample.WorkspaceBytes = max(b.Sample.WorkspaceBytes, s.WorkspaceBytes)
	cur := &b.Sample.Delta
	if math.MaxUint64-cur.WallTimeNanos < s.Delta.WallTimeNanos || math.MaxUint64-cur.CPUUsageMicros < s.Delta.CPUUsageMicros {
		b.Replay = true
		return
	}
	cur.CPUUsageMicros += s.Delta.CPUUsageMicros
	cur.WallTimeNanos += s.Delta.WallTimeNanos
	var err error
	if cur.MemoryByteSeconds, err = cur.MemoryByteSeconds.Add(s.Delta.MemoryByteSeconds); err != nil {
		b.Replay = true
	}
	if cur.GPUDeviceSeconds, err = cur.GPUDeviceSeconds.Add(s.Delta.GPUDeviceSeconds); err != nil {
		b.Replay = true
	}
	if cur.WorkspaceByteSeconds, err = cur.WorkspaceByteSeconds.Add(s.Delta.WorkspaceByteSeconds); err != nil {
		b.Replay = true
	}
}

// During backfill keys are visited in job/sequence order. Keep the pending
// block in memory so each hour is written once instead of once per receipt.
type usageIndexer struct {
	key   string
	block usageBlock
}

func (idx *usageIndexer) flush(tx *bbolt.Tx) error {
	if idx.key == "" {
		return nil
	}
	data, err := json.Marshal(idx.block)
	if err != nil {
		return err
	}
	return tx.Bucket(usageBlocks).Put([]byte(idx.key), data)
}
func (idx *usageIndexer) add(tx *bbolt.Tx, rawKey []byte, s domain.InteractiveUsageInterval) error {
	group := usageBlockKey(s)
	if group == "" {
		day := usageBounds(s).UTC().Format(time.DateOnly)
		if day != s.IntervalEnd.UTC().Format(time.DateOnly) {
			day = "~"
		}
		return tx.Bucket(usageExceptions).Put([]byte(day+"\x00"+s.OwnerID+"\x00"+string(rawKey)), rawKey)
	}
	if idx.key != group {
		if err := idx.flush(tx); err != nil {
			return err
		}
		idx.key, idx.block = group, usageBlock{}
		if old := tx.Bucket(usageBlocks).Get([]byte(group)); old != nil {
			if err := json.Unmarshal(old, &idx.block); err != nil {
				return err
			}
		}
	}
	idx.block.add(rawKey, s)
	return nil
}

// Receipt sequences start at one and advance without gaps per allocation or
// workspace. Check the last key of each stream so writers predating both
// counters are detected even when they append to a previously migrated DB.
func usageStreamCount(raw *bbolt.Bucket) (uint64, bool) {
	c := raw.Cursor()
	var count uint64
	for key, _ := c.First(); key != nil; {
		id, first, ok := bytes.Cut(key, []byte{0})
		start, err := strconv.ParseUint(string(first), 10, 64)
		if !ok || len(first) != 20 || err != nil || start == 0 {
			return 0, false
		}
		end := append(bytes.Clone(id), 1)
		next, _ := c.Seek(end)
		var last []byte
		if next == nil {
			last, _ = c.Last()
		} else {
			last, _ = c.Prev()
		}
		owner, seq, ok := bytes.Cut(last, []byte{0})
		if !ok || !bytes.Equal(id, owner) || len(seq) != 20 {
			return 0, false
		}
		n, err := strconv.ParseUint(string(seq), 10, 64)
		if err != nil || n < start || math.MaxUint64-count < n-start+1 {
			return 0, false
		}
		count += n - start + 1
		key, _ = c.Seek(end)
	}
	return count, true
}

func ensureUsageIndex(tx *bbolt.Tx) error {
	raw := tx.Bucket(interactiveUsageBucket)
	blocks := tx.Bucket(usageBlocks)
	indexed := blocks != nil && tx.Bucket(usageExceptions) != nil
	var cold uint64
	if b := tx.Bucket(archivedUsage); b != nil {
		cold = b.Sequence()
	}
	meta := tx.Bucket(schemaMetadataBucket)
	if indexed && string(meta.Get(usageCountVersion)) == "1" && raw.Sequence()+cold == blocks.Sequence() {
		if streams, ok := usageStreamCount(raw); ok && streams == raw.Sequence() {
			return nil
		}
	}

	// Earlier writers advanced only the index sequence. Validate their count
	// against the receipts before adopting it, including after a downgrade.
	started := time.Now()
	count := uint64(raw.Stats().KeyN)
	slog.Info("validated usage receipt count", "receipts", count, "elapsed", time.Since(started).String())
	if err := raw.SetSequence(count); err != nil {
		return err
	}
	if err := meta.Put(usageCountVersion, []byte("1")); err != nil {
		return err
	}
	if indexed && blocks.Sequence() == count+cold {
		return nil
	}
	for _, name := range [][]byte{usageBlocks, usageExceptions} {
		if tx.Bucket(name) != nil {
			if err := tx.DeleteBucket(name); err != nil {
				return err
			}
		}
		if _, err := tx.CreateBucket(name); err != nil {
			return err
		}
	}
	var idx usageIndexer
	add := func(k, v []byte) error {
		var s domain.InteractiveUsageInterval
		if err := json.Unmarshal(v, &s); err != nil {
			return err
		}
		return idx.add(tx, k, s)
	}
	if err := scanArchive(tx, archivedUsage, func(s archiveSegment) error {
		rows, err := readArchive(context.Background(), s)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := add(row.Key, row.Value); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := raw.ForEach(add); err != nil {
		return err
	}
	if err := idx.flush(tx); err != nil {
		return err
	}
	return tx.Bucket(usageBlocks).SetSequence(count + cold)
}

func putUsageInterval(tx *bbolt.Tx, key []byte, s domain.InteractiveUsageInterval) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	raw := tx.Bucket(interactiveUsageBucket)
	if err = raw.Put(key, data); err != nil {
		return err
	}
	var idx usageIndexer
	if err = idx.add(tx, key, s); err != nil {
		return err
	}
	if err = idx.flush(tx); err != nil {
		return err
	}
	if _, err := raw.NextSequence(); err != nil {
		return err
	}
	_, err = tx.Bucket(usageBlocks).NextSequence()
	return err
}

func (store *Store) BillingIntervals(ctx context.Context, from, to time.Time, owner string, rates []domain.BillingRate) ([]domain.InteractiveUsageInterval, error) {
	var rows []domain.InteractiveUsageInterval
	visits := func(b *bbolt.Bucket, prefix string, visit func([]byte, []byte) error) error {
		p := []byte(prefix + "\x00")
		if owner != "" {
			p = append(p, owner...)
			p = append(p, 0)
		}
		c := b.Cursor()
		for k, v := c.Seek(p); k != nil && bytes.HasPrefix(k, p); k, v = c.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(k, v); err != nil {
				return err
			}
		}
		return nil
	}
	err := store.database.View(func(tx *bbolt.Tx) error {
		reader := receiptReader{ctx: ctx, tx: tx}
		include := func(s domain.InteractiveUsageInterval) {
			if s.IntervalEnd.After(from) && usageBounds(s).Before(to) {
				rows = append(rows, s)
			}
		}
		exact := func(_, key []byte) error {
			var s domain.InteractiveUsageInterval
			if err := reader.get(key, &s); err != nil {
				return err
			}
			include(s)
			return nil
		}
		block := func(group, data []byte) error {
			var b usageBlock
			if err := json.Unmarshal(data, &b); err != nil {
				return err
			}
			s := b.Sample
			if !s.IntervalEnd.After(from) || !s.IntervalStart.Before(to) {
				return nil
			}
			replay := b.Replay || s.IntervalStart.Before(from) || s.IntervalEnd.After(to)
			for _, r := range rates {
				if r.EffectiveAt.After(s.IntervalStart) && r.EffectiveAt.Before(s.IntervalEnd) {
					replay = true
					break
				}
			}
			if !replay {
				rows = append(rows, s)
				return nil
			}
			first, last := []byte(b.First), []byte(b.Last)
			var foundFirst, foundLast bool
			err := reader.walk(first, last, func(k, v []byte) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				var item domain.InteractiveUsageInterval
				if err := json.Unmarshal(v, &item); err != nil {
					return err
				}
				if usageBlockKey(item) == string(group) {
					include(item)
				}
				foundFirst = foundFirst || bytes.Equal(k, first)
				foundLast = foundLast || bytes.Equal(k, last)
				return nil
			})
			if err == nil && (!foundFirst || !foundLast) {
				return errors.New("missing billing block boundary receipt")
			}
			return err
		}
		for day := from.UTC().Truncate(24 * time.Hour); day.Before(to); day = day.AddDate(0, 0, 1) {
			prefix := day.Format(time.DateOnly)
			if err := visits(tx.Bucket(usageBlocks), prefix, block); err != nil {
				return err
			}
			if err := visits(tx.Bucket(usageExceptions), prefix, exact); err != nil {
				return err
			}
		}
		return visits(tx.Bucket(usageExceptions), "~", exact)
	})
	return rows, err
}
