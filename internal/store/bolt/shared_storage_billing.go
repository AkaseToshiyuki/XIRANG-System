package bolt

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"go.etcd.io/bbolt"
)

var sharedStoragePoints = []byte("shared_storage_baseline")
var sharedStorageHistory = []byte("shared_storage_intervals")

type storagePoint struct {
	Bytes      uint64
	ObservedAt time.Time
	Run        string
}

// Integrate the previous observed size up to the next complete scan. Missing
// owners lose their baseline. Long outages and time before installation are unbilled.
func (store *Store) RecordSharedStorage(ctx context.Context, now time.Time, samples map[string]domain.PersonalSharedUsage) error {
	now = now.UTC()
	return store.database.Update(func(tx *bbolt.Tx) error {
		points, history := tx.Bucket(sharedStoragePoints), tx.Bucket(sharedStorageHistory)
		// A retry or an older complete scan must never supersede a newer baseline.
		const timestamp = "@observed"
		if last := points.Get([]byte(timestamp)); last != nil {
			var observed time.Time
			if err := observed.UnmarshalBinary(last); err != nil {
				return err
			}
			if !now.After(observed) {
				return nil
			}
		}
		var missing [][]byte
		if err := points.ForEach(func(k, v []byte) error {
			if _, ok := samples[string(k)]; !ok && string(k) != timestamp {
				missing = append(missing, bytes.Clone(k))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, k := range missing {
			if err := points.Delete(k); err != nil {
				return err
			}
		}
		for id, s := range samples {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := []byte(id)
			point := storagePoint{Bytes: s.Bytes, ObservedAt: now}
			if data := points.Get(key); data != nil {
				var prev storagePoint
				if err := json.Unmarshal(data, &prev); err != nil {
					return err
				}
				if elapsed := now.Sub(prev.ObservedAt); elapsed > 0 && elapsed <= 10*time.Minute {
					interval := domain.SharedStorageInterval{OwnerID: id, OwnerName: s.OwnerName, Start: prev.ObservedAt, End: now, Bytes: prev.Bytes}
					run := prev.ObservedAt.Format(time.DateOnly) + "\x00" + id + "\x00" + prev.ObservedAt.Format(time.RFC3339Nano)
					if prev.Run != "" {
						var old domain.SharedStorageInterval
						if err := json.Unmarshal(history.Get([]byte(prev.Run)), &old); err != nil {
							return err
						}
						if old.Bytes == prev.Bytes && old.End.Equal(prev.ObservedAt) && old.Start.Truncate(24*time.Hour).Equal(prev.ObservedAt.Truncate(24*time.Hour)) {
							interval.Start, run = old.Start, prev.Run
						}
					}
					encoded, err := json.Marshal(interval)
					if err != nil {
						return err
					}
					if err = history.Put([]byte(run), encoded); err != nil {
						return err
					}
					point.Run = run
				}
			}
			encoded, err := json.Marshal(point)
			if err != nil {
				return err
			}
			if err = points.Put(key, encoded); err != nil {
				return err
			}
		}
		encoded, err := now.MarshalBinary()
		if err != nil {
			return err
		}
		return points.Put([]byte(timestamp), encoded)
	})
}

func (store *Store) ListSharedStorageIntervals(ctx context.Context, from, to time.Time, owner string) ([]domain.SharedStorageInterval, error) {
	var result []domain.SharedStorageInterval
	err := store.database.View(func(tx *bbolt.Tx) error {
		visit := func(k, v []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var item domain.SharedStorageInterval
			if err := json.Unmarshal(v, &item); err != nil {
				return err
			}
			if (owner == "" || item.OwnerID == owner) && item.End.After(from) && item.Start.Before(to) {
				result = append(result, item)
			}
			return nil
		}
		if err := scanArchive(tx, archivedStorage, func(s archiveSegment) error {
			if !s.To.After(from) || !s.From.Before(to) {
				return nil
			}
			rows, err := readArchive(ctx, s)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if err := visit(row.Key, row.Value); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		cursor := tx.Bucket(sharedStorageHistory).Cursor()
		// A run may extend at most one scan past midnight.
		for day := from.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1); day.Before(to); day = day.AddDate(0, 0, 1) {
			prefix := []byte(day.Format(time.DateOnly) + "\x00")
			if owner != "" {
				prefix = append(prefix, owner...)
				prefix = append(prefix, 0)
			}
			for k, v := cursor.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = cursor.Next() {
				if err := visit(k, v); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return result, err
}
