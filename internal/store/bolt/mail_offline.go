package bolt

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/scheduler"
	"go.etcd.io/bbolt"
)

// One entry per node outlives normal delivery receipts. Both the episode and
// the chosen rules commit in the same transaction as their recipient jobs.
type mailOutage struct {
	LastSeen time.Time
	Rules    map[string]bool
}

func (store *Store) QueueOfflineMail(ctx context.Context, nodeID string, now time.Time, revision uint64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	changed := false
	err := store.database.Update(func(tx *bbolt.Tx) error {
		node, err := nodeFromBucket(tx, nodeID)
		if errors.Is(err, scheduler.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if node.RemovedAt != nil || node.LastSeenAt.IsZero() || (node.Status != domain.NodeStatusOffline && node.Status != domain.NodeStatusUnreachable) {
			return nil
		}
		config, err := readMailSettings(tx)
		if err != nil || !config.Settings.Enabled || config.Settings.Revision != revision {
			return err
		}
		bucket := tx.Bucket(clusterSettingsBucket)
		key := "mail-offline/" + node.ID
		var outage mailOutage
		if raw := bucket.Get([]byte(key)); raw != nil {
			if err := json.Unmarshal(raw, &outage); err != nil {
				return err
			}
		}
		if !outage.LastSeen.Equal(node.LastSeenAt) {
			outage = mailOutage{LastSeen: node.LastSeenAt, Rules: map[string]bool{}}
		}
		elapsed := now.Sub(node.LastSeenAt)
		seen := node.LastSeenAt.UTC().Format(time.RFC3339Nano)
		fields := map[string]string{"node": node.Name, "lastSeen": seen, "duration": strconv.FormatInt(int64(elapsed/time.Minute), 10)}
		for id, rule := range config.Settings.Templates {
			if !rule.Enabled || rule.Event(id) != domain.MailOffline || outage.Rules[id] || elapsed < time.Duration(rule.DurationMinutes)*time.Minute {
				continue
			}
			if err := enqueueMail(tx, domain.MailOffline, node.ID+"/"+seen, "", "", "节点离线 / Node offline", node.Name+" — "+seen, now, domain.MailEventData{RuleID: id, Revision: revision, Fields: fields}); err != nil {
				return err
			}
			outage.Rules[id] = true
			changed = true
		}
		if !changed {
			return nil
		}
		for id := range outage.Rules {
			r, ok := config.Settings.Templates[id]
			if !ok || r.Event(id) != domain.MailOffline {
				delete(outage.Rules, id)
			}
		}
		return putMailJSON(bucket, key, outage)
	})
	return changed, err
}
