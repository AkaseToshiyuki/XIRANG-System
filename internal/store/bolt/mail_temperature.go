package bolt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"go.etcd.io/bbolt"
)

type hotSensor struct {
	Since time.Time
	Sent  bool
	Value float64
}
type thermalHistory struct {
	Through time.Time
	Sensors map[string]hotSensor
}

func resetChangedThermalRules(tx *bbolt.Tx, old, next domain.MailSettings) error {
	bucket := tx.Bucket(clusterSettingsBucket)
	ids := map[string]bool{}
	for id, rule := range old.Templates {
		if rule.Event(id) == domain.MailTemperature {
			ids[id] = true
		}
	}
	for id, rule := range next.Templates {
		if rule.Event(id) == domain.MailTemperature {
			ids[id] = true
		}
	}
	for id := range ids {
		prev, rule := old.Templates[id], next.Templates[id]
		if old.Enabled == next.Enabled && prev.Enabled == rule.Enabled && prev.TemperatureC == rule.TemperatureC && prev.DurationMinutes == rule.DurationMinutes && prev.Event(id) == rule.Event(id) {
			continue
		}
		prefix := []byte("mail-thermal/" + id + "/")
		cur := bucket.Cursor()
		for k, _ := cur.Seek(prefix); bytes.HasPrefix(k, prefix); k, _ = cur.Seek(prefix) {
			if err := cur.Delete(); err != nil {
				return err
			}
		}
		if next.Enabled && rule.Enabled && rule.Event(id) == domain.MailTemperature {
			if err := putMailJSON(bucket, string(prefix)+"start", time.Now().UTC()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *thermalHistory) observe(s domain.NodeResourceObservation, threshold int, gap time.Duration) {
	next := map[string]hotSensor{}
	add := func(id string, value float64, valid bool) {
		if !valid || value <= float64(threshold) {
			return
		}
		sensor := h.Sensors[id]
		if sensor.Since.IsZero() || s.ObservedAt.Sub(h.Through) > gap {
			sensor = hotSensor{Since: s.ObservedAt}
		}
		sensor.Value = value
		next[id] = sensor
	}
	if d := s.ReceivedAt.Sub(s.ObservedAt); d >= -gap && d <= gap {
		for id, temperature := range s.CPUSensorTemperatures {
			add("CPU "+id, temperature, !domain.IsCPUControlSensor(id))
		}
		for _, gpu := range s.Accelerators {
			add("GPU "+gpu.ID, gpu.TemperatureC, gpu.TemperatureAvailable)
		}
		// Aggregate GPU temperatures may refer to different cards at each sample.
	}
	h.Sensors = next
	h.Through = s.ObservedAt
}

func (store *Store) EvaluateMailTemperatures(ctx context.Context, node domain.Node, samples []domain.NodeResourceObservation, now time.Time, gap time.Duration, revision uint64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if len(samples) == 0 {
		return false, nil
	}
	changed := false
	err := store.database.Update(func(tx *bbolt.Tx) error {
		config, err := readMailSettings(tx)
		if err != nil {
			return err
		}
		if !config.Settings.Enabled || config.Settings.Revision != revision {
			return nil
		}
		bucket := tx.Bucket(clusterSettingsBucket)
		for id, rule := range config.Settings.Templates {
			if !rule.Enabled || rule.Event(id) != domain.MailTemperature {
				continue
			}
			prefix := "mail-thermal/" + id + "/"
			key := prefix + "node/" + node.ID
			var h thermalHistory
			if raw := bucket.Get([]byte(key)); raw != nil {
				if err := json.Unmarshal(raw, &h); err != nil {
					return err
				}
			} else if raw := bucket.Get([]byte(prefix + "start")); raw != nil {
				if err := json.Unmarshal(raw, &h.Through); err != nil {
					return err
				}
			}
			before := h.Through
			for _, s := range samples {
				if s.NodeID != node.ID || !s.ObservedAt.After(h.Through) || s.ObservedAt.After(now) {
					continue
				}
				h.observe(s, rule.TemperatureC, gap)
			}
			if !h.Through.After(before) {
				continue
			}
			for sensor, hot := range h.Sensors {
				duration := h.Through.Sub(hot.Since)
				if hot.Sent || now.Sub(h.Through) > gap || duration <= time.Duration(rule.DurationMinutes)*time.Minute {
					continue
				}
				fields := map[string]string{"node": node.Name, "sensor": sensor, "duration": strconv.FormatFloat(duration.Minutes(), 'f', 1, 64), "threshold": strconv.Itoa(rule.TemperatureC), "temperature": strconv.FormatFloat(hot.Value, 'f', 1, 64)}
				event := mailKey(node.ID, sensor, hot.Since.UTC().Format(time.RFC3339Nano))
				message := fmt.Sprintf("%s · %s: %s °C, >%d °C (%s min)", node.Name, sensor, fields["temperature"], rule.TemperatureC, fields["duration"])
				if err := enqueueMail(tx, domain.MailTemperature, event, "", "", "持续高温 / Sustained high temperature", message, now, domain.MailEventData{RuleID: id, Revision: revision, Fields: fields}); err != nil {
					return err
				}
				hot.Sent = true
				h.Sensors[sensor] = hot
			}
			if err := putMailJSON(bucket, key, h); err != nil {
				return err
			}
			changed = true
		}
		return nil
	})
	return changed, err
}
