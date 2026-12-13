package bolt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"go.etcd.io/bbolt"
)

func (store *Store) ApplyAssignmentUsage(ctx context.Context, snapshot domain.AssignmentUsageSnapshot) (domain.Job, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, false, err
	}
	var result domain.Job
	changed := false
	err := store.database.Update(func(tx *bbolt.Tx) error {
		jobID := tx.Bucket(jobAssignmentsBucket).Get([]byte(snapshot.AssignmentID))
		if jobID == nil {
			// A final usage sample may arrive after the control assignment was released.
			jobID = tx.Bucket(finishedAssignmentsBucket).Get([]byte(snapshot.AssignmentID))
			if jobID == nil {
				return nil
			}
		}
		job, err := jobFromBucket(tx, string(jobID))
		if err != nil {
			return err
		}
		if job.IsInteractive() {
			return errors.New("interactive usage requires an ordered durable receipt")
		}
		previous := job.UsageCheckpoint
		var member *domain.AllocationMember
		if job.Allocation != nil {
			var ok bool
			member, ok = job.Allocation.MemberByAssignment(snapshot.AssignmentID)
			if !ok || member.NodeID != snapshot.NodeID || job.Attempt != snapshot.Attempt {
				return nil
			}
			previous = member.UsageCheckpoint
		} else if job.AssignmentID != snapshot.AssignmentID || job.NodeID != snapshot.NodeID || job.Attempt != snapshot.Attempt {
			return nil
		}
		if previous.ObservedAt != nil && !snapshot.ObservedAt.After(*previous.ObservedAt) {
			return nil
		}
		// Cumulative counters must never move backwards within one attempt.
		if snapshot.CPUUsageMicros < previous.CPUUsageMicros ||
			snapshot.MemoryByteSeconds < previous.MemoryByteSeconds ||
			snapshot.GPUDeviceSeconds < previous.GPUDeviceSeconds ||
			snapshot.WallTimeMillis < previous.WallTimeMillis {
			return errors.New("assignment usage counters moved backwards")
		}
		delta := domain.DailyUsage{
			Date: snapshot.ObservedAt.UTC().Format("2006-01-02"), OwnerID: job.OwnerID, OwnerName: job.OwnerName,
			CPUUsageMicros:     snapshot.CPUUsageMicros - previous.CPUUsageMicros,
			MemoryByteSeconds:  snapshot.MemoryByteSeconds - previous.MemoryByteSeconds,
			GPUDeviceSeconds:   snapshot.GPUDeviceSeconds - previous.GPUDeviceSeconds,
			WallTimeMillis:     snapshot.WallTimeMillis - previous.WallTimeMillis,
			PeakWorkspaceBytes: snapshot.WorkspaceBytes,
		}
		if previous.ObservedAt != nil {
			seconds := uint64(snapshot.ObservedAt.Sub(*previous.ObservedAt) / time.Second)
			delta.WorkspaceByteSeconds = saturatingMultiply(previous.WorkspaceBytes, seconds)
		}
		if err := addPeriodUsage(tx.Bucket(usageDailyBucket), delta.Date, delta); err != nil {
			return err
		}
		observedAt := snapshot.ObservedAt.UTC()
		if err := addHourlyUsage(tx, observedAt, delta); err != nil {
			return err
		}
		checkpoint := domain.JobUsage{
			CPUUsageMicros: snapshot.CPUUsageMicros, MemoryByteSeconds: snapshot.MemoryByteSeconds,
			GPUDeviceSeconds: snapshot.GPUDeviceSeconds, WallTimeMillis: snapshot.WallTimeMillis,
			WorkspaceBytes: snapshot.WorkspaceBytes, PeakWorkspaceBytes: previous.PeakWorkspaceBytes,
			FilesystemAvailableBytes: snapshot.FilesystemAvailableBytes, FilesystemTotalBytes: snapshot.FilesystemTotalBytes,
			ObservedAt: &observedAt,
		}
		if member != nil {
			member.UsageCheckpoint = checkpoint
			member.Usage = accumulateJobUsage(member.Usage, snapshot, delta, observedAt)
		} else {
			job.UsageCheckpoint = checkpoint
		}
		total := job.Usage
		total.CPUUsageMicros = saturatingAdd(total.CPUUsageMicros, delta.CPUUsageMicros)
		total.MemoryByteSeconds = saturatingAdd(total.MemoryByteSeconds, delta.MemoryByteSeconds)
		total.GPUDeviceSeconds = saturatingAdd(total.GPUDeviceSeconds, delta.GPUDeviceSeconds)
		total.WallTimeMillis = saturatingAdd(total.WallTimeMillis, delta.WallTimeMillis)
		if member != nil {
			if total.WorkspaceBytes >= previous.WorkspaceBytes {
				total.WorkspaceBytes -= previous.WorkspaceBytes
			} else {
				total.WorkspaceBytes = 0
			}
			total.WorkspaceBytes = saturatingAdd(total.WorkspaceBytes, snapshot.WorkspaceBytes)
			if total.FilesystemAvailableBytes == 0 || (snapshot.FilesystemAvailableBytes > 0 && snapshot.FilesystemAvailableBytes < total.FilesystemAvailableBytes) {
				total.FilesystemAvailableBytes = snapshot.FilesystemAvailableBytes
			}
			if snapshot.FilesystemTotalBytes > total.FilesystemTotalBytes {
				total.FilesystemTotalBytes = snapshot.FilesystemTotalBytes
			}
		} else {
			total.WorkspaceBytes = snapshot.WorkspaceBytes
			total.FilesystemAvailableBytes, total.FilesystemTotalBytes = snapshot.FilesystemAvailableBytes, snapshot.FilesystemTotalBytes
		}
		total.ObservedAt = &observedAt
		if snapshot.WorkspaceBytes > total.PeakWorkspaceBytes {
			total.PeakWorkspaceBytes = snapshot.WorkspaceBytes
		}
		job.Usage = total
		job.UpdatedAt = snapshot.ReceivedAt.UTC()
		if err := putJob(tx, job); err != nil {
			return err
		}
		result, changed = job, true
		return nil
	})
	return result, changed, err
}

func accumulateJobUsage(total domain.JobUsage, snapshot domain.AssignmentUsageSnapshot, delta domain.DailyUsage, observedAt time.Time) domain.JobUsage {
	total.CPUUsageMicros = saturatingAdd(total.CPUUsageMicros, delta.CPUUsageMicros)
	total.MemoryByteSeconds = saturatingAdd(total.MemoryByteSeconds, delta.MemoryByteSeconds)
	total.GPUDeviceSeconds = saturatingAdd(total.GPUDeviceSeconds, delta.GPUDeviceSeconds)
	total.WallTimeMillis = saturatingAdd(total.WallTimeMillis, delta.WallTimeMillis)
	total.WorkspaceBytes = snapshot.WorkspaceBytes
	total.FilesystemAvailableBytes, total.FilesystemTotalBytes = snapshot.FilesystemAvailableBytes, snapshot.FilesystemTotalBytes
	total.ObservedAt = &observedAt
	if snapshot.WorkspaceBytes > total.PeakWorkspaceBytes {
		total.PeakWorkspaceBytes = snapshot.WorkspaceBytes
	}
	return total
}

// Only intra-hour tariff boundaries need extra counters. One seek per receipt
// avoids scanning rate history or retaining an entry for every sample.
const tariffTimeLayout = "2006-01-02T15:04:05.000000000"

var tariffBoundaries = []byte("billing_intrahour_boundaries")

func indexTariffBoundary(index *bbolt.Bucket, at time.Time) error {
	at = at.UTC()
	if at.Equal(at.Truncate(time.Hour)) {
		return nil
	}
	return index.Put([]byte(at.Format(tariffTimeLayout)), []byte{1})
}

func openTariffBoundaries(tx *bbolt.Tx) error {
	index, err := tx.CreateBucketIfNotExists(tariffBoundaries)
	if err != nil {
		return err
	}
	// Rate history is small and immutable. Reopening after an older writer must
	// also index tariffs introduced while that writer owned the database.
	return tx.Bucket(billingRatesBucket).ForEach(func(_, v []byte) error {
		var rate domain.BillingRate
		if err := json.Unmarshal(v, &rate); err != nil {
			return err
		}
		return indexTariffBoundary(index, rate.EffectiveAt)
	})
}

func addHourlyUsage(tx *bbolt.Tx, observed time.Time, delta domain.DailyUsage) error {
	if delta.OwnerID == "" {
		return nil
	}
	hour := observed.Format("2006-01-02T15")
	bucket := tx.Bucket(usageHourlyBucket)
	if err := addPeriodUsage(bucket, hour, delta); err != nil {
		return err
	}
	cursor := tx.Bucket(tariffBoundaries).Cursor()
	after := append([]byte(observed.Format(tariffTimeLayout)), 0)
	k, _ := cursor.Seek(after)
	if k == nil {
		k, _ = cursor.Last()
	} else {
		k, _ = cursor.Prev()
	}
	if !bytes.HasPrefix(k, []byte(hour+":")) {
		return nil
	}
	key := hour + "\x00" + delta.OwnerID + "\x00" + string(k[len(time.DateOnly)+1:])
	return addUsageAtKey(bucket, []byte(key), delta)
}

func addPeriodUsage(bucket *bbolt.Bucket, period string, delta domain.DailyUsage) error {
	if delta.OwnerID == "" {
		return nil
	}
	key := []byte(period + "\x00" + delta.OwnerID)
	return addUsageAtKey(bucket, key, delta)
}

func addUsageAtKey(bucket *bbolt.Bucket, key []byte, delta domain.DailyUsage) error {
	var current domain.DailyUsage
	if encoded := bucket.Get(key); encoded != nil {
		if err := json.Unmarshal(encoded, &current); err != nil {
			return err
		}
	} else {
		current.Date, current.OwnerID, current.OwnerName = delta.Date, delta.OwnerID, delta.OwnerName
	}
	current.AddCounters(delta)
	encoded, err := json.Marshal(current)
	if err != nil {
		return err
	}
	return bucket.Put(key, encoded)
}

func saturatingAdd(left, right uint64) uint64 {
	if math.MaxUint64-left < right {
		return math.MaxUint64
	}
	return left + right
}

func saturatingMultiply(left, right uint64) uint64 {
	if left != 0 && right > math.MaxUint64/left {
		return math.MaxUint64
	}
	return left * right
}

func (store *Store) ListDailyUsage(ctx context.Context, from, to, ownerID string) ([]domain.DailyUsage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := []domain.DailyUsage{}
	err := store.database.View(func(tx *bbolt.Tx) error {
		cursor := tx.Bucket(usageDailyBucket).Cursor()
		upper := to + "\x01"
		for k, v := cursor.Seek([]byte(from + "\x00")); k != nil && string(k) < upper; k, v = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if ownerID != "" && !strings.HasSuffix(string(k), "\x00"+ownerID) {
				continue
			}
			var usage domain.DailyUsage
			if err := json.Unmarshal(v, &usage); err != nil {
				return err
			}
			result = append(result, usage)
		}
		return nil
	})
	return result, err
}

func (store *Store) PutBillingRate(ctx context.Context, rate domain.BillingRate, audit domain.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.database.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(billingRatesBucket)
		if bucket.Get([]byte(rate.ID)) != nil {
			return errors.New("billing rate already exists")
		}
		encoded, err := json.Marshal(rate)
		if err != nil {
			return err
		}
		if err := bucket.Put([]byte(rate.ID), encoded); err != nil {
			return err
		}
		if err := indexTariffBoundary(tx.Bucket(tariffBoundaries), rate.EffectiveAt); err != nil {
			return err
		}
		return putAudit(tx, audit)
	})
}

func (store *Store) ListBillingRates(ctx context.Context) ([]domain.BillingRate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rates := []domain.BillingRate{}
	err := store.database.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(billingRatesBucket).ForEach(func(_, encoded []byte) error {
			var rate domain.BillingRate
			if err := json.Unmarshal(encoded, &rate); err != nil {
				return err
			}
			if strings.TrimSpace(rate.Currency) != "" {
				rates = append(rates, rate)
			}
			return nil
		})
	})
	sort.Slice(rates, func(i, j int) bool { return rates[i].EffectiveAt.Before(rates[j].EffectiveAt) })
	return rates, err
}

// Read batch totals and all available hourly counters in one snapshot.
func (store *Store) BatchBillDay(ctx context.Context, date, ownerID string) (daily domain.DailyUsage, hours map[string]domain.DailyUsage, err error) {
	hours = make(map[string]domain.DailyUsage)
	err = store.database.View(func(tx *bbolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		suffix := "\x00" + ownerID
		if v := tx.Bucket(usageDailyBucket).Get([]byte(date + suffix)); v != nil {
			if err := json.Unmarshal(v, &daily); err != nil {
				return err
			}
		}
		day, err := time.Parse(time.DateOnly, date)
		if err != nil {
			return err
		}
		for i := range 24 {
			at := day.Add(time.Hour * time.Duration(i))
			if v := tx.Bucket(usageHourlyBucket).Get([]byte(at.Format("2006-01-02T15") + suffix)); v != nil {
				var sample domain.DailyUsage
				if err := json.Unmarshal(v, &sample); err != nil {
					return err
				}
				hours[at.Format("15:04")] = sample
				prefix := []byte(at.Format("2006-01-02T15") + suffix + "\x00")
				cursor := tx.Bucket(usageHourlyBucket).Cursor()
				for k, v := cursor.Seek(prefix); bytes.HasPrefix(k, prefix); k, v = cursor.Next() {
					var part domain.DailyUsage
					if err := json.Unmarshal(v, &part); err != nil {
						return err
					}
					hours[string(k[len(prefix):])] = part
				}
			}
		}
		return nil
	})
	return
}
