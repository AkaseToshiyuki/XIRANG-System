package server

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// Only the authenticated dashboard's latest view shares this one-second
// snapshot. Historical versions and scheduler reads retain their own contracts.
func latestTopologyView(reader TopologyReader, telemetry TelemetryReader) func(context.Context) ([]byte, error) {
	var mu sync.Mutex
	var encoded []byte
	var expires time.Time
	var inflight singleflight.Group
	cached := func() []byte {
		mu.Lock()
		defer mu.Unlock()
		if time.Now().Before(expires) {
			return encoded
		}
		return nil
	}
	return func(ctx context.Context) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if data := cached(); data != nil {
			return data, nil
		}
		done := inflight.DoChan("latest", func() (any, error) {
			if data := cached(); data != nil {
				return data, nil
			}
			readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			snapshot, err := reader.LatestSnapshot(readCtx)
			if err != nil {
				return nil, err
			}
			if telemetry != nil {
				snapshot = enrichTopologySnapshot(readCtx, snapshot, telemetry)
			}
			if err = readCtx.Err(); err != nil {
				return nil, err
			}
			data, err := json.Marshal(snapshot)
			if err == nil {
				mu.Lock()
				encoded, expires = data, time.Now().Add(time.Second)
				mu.Unlock()
			}
			return data, err
		})
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result := <-done:
			if result.Err != nil {
				return nil, result.Err
			}
			return result.Val.([]byte), nil
		}
	}
}
