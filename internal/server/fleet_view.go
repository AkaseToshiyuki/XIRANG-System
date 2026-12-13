package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"hash/maphash"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/xirang-grid/xirang/internal/fleetrevision"
	"golang.org/x/sync/singleflight"
)

// One instance belongs to one fleet endpoint and response shape. Callers must
// authenticate before joining. Readers without a reliable revision only share
// overlapping transactions; versioned readers can also reuse committed results.
type fleetView struct {
	active    singleflight.Group
	revisions fleetrevision.Source
	mu        sync.RWMutex
	slots     [256]struct {
		key  string
		data []byte
	}
}

var fleetHashSeed = maphash.MakeSeed()

func (view *fleetView) lookup(slot uint64, key string) []byte {
	view.mu.RLock()
	defer view.mu.RUnlock()
	if entry := &view.slots[slot]; entry.key == key {
		return entry.data
	}
	return nil
}

func writeFleetJSON(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(data)
}

func (view *fleetView) serve(w http.ResponseWriter, r *http.Request, ids []string, read func(context.Context, []string) (any, error)) {
	requestCtx := r.Context()
	if err := requestCtx.Err(); err != nil {
		return
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	// Node IDs are opaque. Length prefixes keep every distinct ID set separate.
	var key []byte
	for _, id := range ids {
		key = strconv.AppendInt(key, int64(len(id)), 10)
		key = append(key, ':')
		key = append(key, id...)
	}
	var slot uint64
	if view.revisions != nil {
		slot = maphash.Bytes(fleetHashSeed, key) % uint64(len(view.slots))
		// Delimit the length-prefixed IDs from the fixed-width revision vector.
		key = append(key, ';')
		for _, id := range ids {
			key = binary.BigEndian.AppendUint64(key, view.revisions.FleetRevision(id))
		}
	}
	version := string(key)
	if view.revisions != nil {
		if data := view.lookup(slot, version); data != nil {
			writeFleetJSON(w, data)
			return
		}
	}
	result := view.active.DoChan(version, func() (any, error) {
		if view.revisions != nil {
			if data := view.lookup(slot, version); data != nil {
				return data, nil
			}
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), 30*time.Second)
		defer cancel()
		data, err := read(ctx, ids)
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(data)
		// Keep at most 32 MiB of payload per response shape.
		if err == nil && view.revisions != nil && len(encoded) <= 128<<10 {
			view.mu.Lock()
			view.slots[slot].key, view.slots[slot].data = version, encoded
			view.mu.Unlock()
		}
		return encoded, err
	})
	select {
	case <-requestCtx.Done():
		return
	case done := <-result:
		if done.Err != nil {
			writeError(w, done.Err)
			return
		}
		writeFleetJSON(w, done.Val.([]byte))
	}
}
