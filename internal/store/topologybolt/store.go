package topologybolt

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/networkhealth"
	"github.com/xirang-grid/xirang/internal/topology"
	"go.etcd.io/bbolt"
)

var (
	reportsBucket   = []byte("reports")
	snapshotsBucket = []byte("snapshots")
	metadataBucket  = []byte("metadata")
	latestKey       = []byte("latest")
)

const defaultRetention = 120

type Store struct {
	database  *bbolt.DB
	retention int
}

func Open(path string, retention int) (*Store, error) {
	if retention <= 0 {
		retention = defaultRetention
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	database, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return nil, err
	}
	store := &Store{database: database, retention: retention}
	if err := database.Update(func(transaction *bbolt.Tx) error {
		for _, bucket := range [][]byte{reportsBucket, snapshotsBucket, metadataBucket} {
			if _, err := transaction.CreateBucketIfNotExists(bucket); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		_ = database.Close()
		return nil, err
	}
	return store, nil
}

func (store *Store) Close() error { return store.database.Close() }

func (store *Store) ApplyReport(ctx context.Context, report domain.NodeTopologyReport, builder topology.SnapshotBuilder) (domain.TopologySnapshot, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.TopologySnapshot{}, false, err
	}
	var snapshot domain.TopologySnapshot
	changed := false
	err := store.database.Update(func(transaction *bbolt.Tx) error {
		reports := transaction.Bucket(reportsBucket)
		if encoded := reports.Get([]byte(report.NodeID)); encoded != nil {
			var previous domain.NodeTopologyReport
			if err := json.Unmarshal(encoded, &previous); err != nil {
				return err
			}
			if report.ObservedAt.Before(previous.ObservedAt) || previous.ContentHash == report.ContentHash {
				latest, err := latestSnapshot(transaction)
				snapshot = latest
				return err
			}
			if report.PartialProbeWindow {
				report.PathProbes = mergeProbeWindow(previous.PathProbes, report)
			}
		}
		encoded, err := json.Marshal(report)
		if err != nil {
			return err
		}
		if err := reports.Put([]byte(report.NodeID), encoded); err != nil {
			return err
		}
		allReports := []domain.NodeTopologyReport{report}
		if err := reports.ForEach(func(id, value []byte) error {
			if string(id) == report.NodeID {
				return nil
			}
			var item domain.NodeTopologyReport
			if err := json.Unmarshal(value, &item); err != nil {
				return err
			}
			allReports = append(allReports, item)
			return nil
		}); err != nil {
			return err
		}
		snapshots := transaction.Bucket(snapshotsBucket)
		version, err := snapshots.NextSequence()
		if err != nil {
			return err
		}
		snapshot = builder(allReports, version, time.Now())
		encodedSnapshot, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		key := versionKey(version)
		if err := snapshots.Put(key, encodedSnapshot); err != nil {
			return err
		}
		if err := transaction.Bucket(metadataBucket).Put(latestKey, key); err != nil {
			return err
		}
		for version > uint64(store.retention) {
			oldest, _ := snapshots.Cursor().First()
			if oldest == nil || binary.BigEndian.Uint64(oldest) > version-uint64(store.retention) {
				break
			}
			if err := snapshots.Delete(oldest); err != nil {
				return err
			}
		}
		changed = true
		return nil
	})
	return snapshot, changed, err
}

func (store *Store) LatestSnapshot(ctx context.Context) (domain.TopologySnapshot, error) {
	if err := ctx.Err(); err != nil {
		return domain.TopologySnapshot{}, err
	}
	var snapshot domain.TopologySnapshot
	err := store.database.View(func(transaction *bbolt.Tx) error {
		var err error
		snapshot, err = latestSnapshot(transaction)
		return err
	})
	return snapshot, err
}

func (store *Store) GetSnapshot(ctx context.Context, version uint64) (domain.TopologySnapshot, error) {
	if err := ctx.Err(); err != nil {
		return domain.TopologySnapshot{}, err
	}
	var snapshot domain.TopologySnapshot
	err := store.database.View(func(transaction *bbolt.Tx) error {
		encoded := transaction.Bucket(snapshotsBucket).Get(versionKey(version))
		if encoded == nil {
			return topology.ErrNotFound
		}
		return json.Unmarshal(encoded, &snapshot)
	})
	return snapshot, err
}

func latestSnapshot(transaction *bbolt.Tx) (domain.TopologySnapshot, error) {
	key := transaction.Bucket(metadataBucket).Get(latestKey)
	if key == nil {
		return domain.TopologySnapshot{}, topology.ErrNotFound
	}
	encoded := transaction.Bucket(snapshotsBucket).Get(key)
	if encoded == nil {
		return domain.TopologySnapshot{}, topology.ErrNotFound
	}
	var snapshot domain.TopologySnapshot
	return snapshot, json.Unmarshal(encoded, &snapshot)
}

func versionKey(version uint64) []byte {
	key := make([]byte, 8)
	binary.BigEndian.PutUint64(key, version)
	return key
}

// Merge by the complete directed endpoint identity. A failed measurement
// replaces success only for that pair. Unvisited pairs retain their own clock.
func mergeProbeWindow(previous []domain.NetworkPathProbe, incoming domain.NodeTopologyReport) []domain.NetworkPathProbe {
	type key struct{ target, localIF, localIP, remoteIF, remoteIP string }
	identity := func(p domain.NetworkPathProbe) key {
		return key{p.TargetNodeID, p.SourceInterface, p.SourceAddress, p.TargetInterface, p.TargetAddress}
	}
	positions := make(map[key]int, len(incoming.PathProbes)+len(previous))
	invalid := make(map[string]bool, len(incoming.InvalidatedProbeTargetIDs))
	for _, id := range incoming.InvalidatedProbeTargetIDs {
		invalid[id] = true
	}
	cutoff := incoming.ReceivedAt.Add(-networkhealth.ProbeMaxAge)
	out := make([]domain.NetworkPathProbe, 0, len(incoming.PathProbes))
	add := func(p domain.NetworkPathProbe) {
		if p.ObservedAt.Before(cutoff) {
			return
		}
		k := identity(p)
		if i, ok := positions[k]; ok {
			old := out[i]
			if p.ObservedAt.After(old.ObservedAt) || (p.ObservedAt.Equal(old.ObservedAt) && !p.Reachable) {
				out[i] = p
			}
			return
		}
		positions[k] = len(out)
		out = append(out, p)
	}
	for _, p := range incoming.PathProbes {
		add(p)
	}
	for _, p := range previous {
		if !invalid[p.TargetNodeID] {
			add(p)
		}
	}
	// Four full 30-second windows can overlap the 95-second lifetime.
	// Bound retained state even if inventory refreshes cause extra windows.
	const maxRetained = 4 * 4096
	if len(out) > maxRetained {
		sort.SliceStable(out, func(i, j int) bool { return out[i].ObservedAt.After(out[j].ObservedAt) })
		out = out[:maxRetained]
	}
	return out
}
