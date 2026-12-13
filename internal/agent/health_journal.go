package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const journalMatchLimit = 64
const journalRowLimit = 32768
const journalCatchUp = "Journal catch-up in progress"

// Each lane must reach the same upper bound before this sample is complete.
type journalWindow struct {
	until        time.Time
	warnings     [2]string
	startingGaps uint64
}

func (window journalWindow) pending() bool {
	return window.warnings[0] == journalCatchUp || window.warnings[1] == journalCatchUp
}

var journalRecovery = regexp.MustCompile("(?i)corrected|correctable|uncorrectable|recovered|recovery|repaired|repair completed")

type journalReader func(context.Context, string, []string, func([]byte) bool) error

// Consume forward output directly. Old journalctl versions disagree on +N
// semantics and --grep can scan arbitrarily far between two matching rows.
func streamJournalRows(ctx context.Context, executable string, args []string, visit func([]byte) bool) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 8192), 128<<10)
	stopped := false
	for scanner.Scan() {
		if !visit(scanner.Bytes()) {
			stopped = true
			break
		}
	}
	scanErr := scanner.Err()
	if stopped || scanErr != nil {
		cancel()
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if stopped {
		return nil
	}
	if scanErr != nil {
		return scanErr
	}
	return waitErr
}

// journalctl can encode binary fields as byte arrays, oversized fields as
// null, and repeated fields as arrays. Malformed optional metadata must not
// strand an otherwise valid journal cursor.
type journalField struct {
	text  string
	valid bool
}

func (f *journalField) UnmarshalJSON(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	*f = journalField{}
	switch data[0] {
	case '"':
		if err := json.Unmarshal(data, &f.text); err != nil {
			return err
		}
		f.valid = true
	case '[':
		var raw []byte
		if json.Unmarshal(data, &raw) == nil && utf8.Valid(raw) {
			f.text, f.valid = string(raw), true
		}
	}
	return nil
}

type journalRow struct {
	Cursor     string       `json:"__CURSOR"`
	Timestamp  journalField `json:"__REALTIME_TIMESTAMP"`
	Message    journalField `json:"MESSAGE"`
	Priority   journalField `json:"PRIORITY"`
	Unit       journalField `json:"_SYSTEMD_UNIT"`
	Identifier journalField `json:"SYSLOG_IDENTIFIER"`
	Transport  journalField `json:"_TRANSPORT"`
}

func (row journalRow) event(message string, micros int64, priority int) *xirangv1.SystemEvent {
	kind, severity := classifySystemEvent(message, priority)
	component := row.Unit.text
	if component == "" {
		component = row.Identifier.text
	}
	if component == "" {
		component = row.Transport.text
	}
	ev := &xirangv1.SystemEvent{Source: "journal", SourceRecordId: row.Cursor, Message: healthText(message, 2048), Component: healthText(component, 256), Kind: kind, Severity: severity}
	if micros > 0 {
		ev.OccurredAt = timestamppb.New(time.UnixMicro(micros))
	}
	return ev
}

// journalctl accepts microsecond precision UNIX time with an @ prefix.
func journalTime(us int64) string { return fmt.Sprintf("@%d.%06d", us/1_000_000, us%1_000_000) }

func (collector *hostHealthCollector) readLane(ctx context.Context, index int, now time.Time, matchLimit int) ([]*xirangv1.SystemEvent, string) {
	state := collector.journalState
	cursor := state.Cursors[index]
	if state.SinceMicros[index] > now.UnixMicro() {
		return nil, "Journal clock precedes the saved position; waiting for the collection window"
	}
	args := []string{"--system", "--quiet", "--no-pager", "--output=json", "--output-fields=MESSAGE,PRIORITY,_SYSTEMD_UNIT,SYSLOG_IDENTIFIER,_TRANSPORT", "--until=" + journalTime(now.UnixMicro())}
	if cursor != "" {
		args = append(args, "--cursor="+cursor)
	} else {
		start := state.SinceMicros[index]
		if start == 0 {
			start = now.Add(-24 * time.Hour).UnixMicro()
		}
		args = append(args, "--since="+journalTime(start))
	}
	if index == 0 {
		args = append(args, "--priority=0..4")
	}
	var events []*xirangv1.SystemEvent
	var warning string
	rows := 0
	anchorSeen := cursor == ""
	rotated := false
	read := collector.journalRows
	if read == nil {
		read = streamJournalRows
	}
	err := read(ctx, collector.journal, args, func(line []byte) bool {
		var row journalRow
		if json.Unmarshal(line, &row) != nil || row.Cursor == "" || len(row.Cursor) > 1024 || !utf8.ValidString(row.Cursor) || strings.ContainsRune(row.Cursor, 0) {
			warning = "Invalid journal record; resume follows the last complete record"
			return false
		}
		micros, _ := strconv.ParseInt(row.Timestamp.text, 10, 64)
		if !anchorSeen {
			if row.Cursor != cursor {
				rotated = true
				return false
			}
			anchorSeen = true
			if micros > 0 && micros <= now.UnixMicro() {
				state.SinceMicros[index] = micros
			}
			return true
		}
		priority, e := strconv.Atoi(row.Priority.text)
		if e != nil || priority < 0 || priority > 7 {
			priority = 6
		}
		message := row.Message.text
		skipped := false
		// Priority 0--4 belongs only to the indexed lane. An ordinary row in
		// the second lane still provides a durable position for this scan.
		if index == 0 || priority > 4 {
			if !row.Message.valid {
				skipped = true
			} else if index == 0 || journalRecovery.MatchString(message) {
				if len(events) == matchLimit {
					warning = journalCatchUp
					return false // leave this matching record for the next page
				}
				if micros > now.Add(24*time.Hour).UnixMicro() {
					micros = 0
					skipped = true
				}
				// A blank printk record still carries its journal priority,
				// timestamp and identity. The wire format requires nonblank text.
				if strings.TrimSpace(message) == "" {
					message = "[empty Journal message]"
				}
				ev := row.event(message, micros, priority)
				if strings.TrimSpace(ev.Message) == "" {
					skipped = true
				} else {
					events = append(events, ev)
				}
			}
		}
		if skipped {
			state.Skipped++
			state.Gaps++
			warning = "Journal record had unavailable data; scanning continued"
		}
		state.Cursors[index] = row.Cursor
		if micros > 0 && micros <= now.UnixMicro() {
			state.SinceMicros[index] = micros // fallback if retention removes this cursor
		}
		rows++
		if rows >= journalRowLimit {
			warning = journalCatchUp
			return false
		}
		return true
	})
	if err != nil {
		return events, "Journal read interrupted; resuming after the last complete record"
	}
	if rotated || !anchorSeen && warning == "" {
		state.Cursors[index] = ""
		state.Rotations++
		state.Gaps++
		return events, "Saved journal cursor no longer retained; resuming at its last known time"
	}
	if state.Cursors[index] == "" && warning == "" {
		// Even a completely empty first window establishes a lower bound.
		state.SinceMicros[index] = now.UnixMicro()
	}
	return events, warning
}

func (collector *hostHealthCollector) collectJournalIncremental(ctx context.Context) ([]*xirangv1.SystemEvent, *xirangv1.HealthSource) {
	collector.journalWindow = journalWindow{until: time.Now(), startingGaps: collector.journalState.Gaps}
	return collector.readJournalPage(ctx, true, journalMatchLimit)
}

func (collector *hostHealthCollector) readJournalPage(ctx context.Context, first bool, matchLimit int) ([]*xirangv1.SystemEvent, *xirangv1.HealthSource) {
	window := &collector.journalWindow
	source := &xirangv1.HealthSource{Name: "journal", Status: "available", Limit: 2 * journalMatchLimit, Message: "Forward journal collection with independent priority and recovery cursors"}
	var events []*xirangv1.SystemEvent
	seen := map[string]bool{}
	for index := range window.warnings {
		if !first && window.warnings[index] != journalCatchUp {
			continue
		}
		page, warning := collector.readLane(ctx, index, window.until, matchLimit)
		window.warnings[index] = warning
		for _, event := range page {
			if !seen[event.SourceRecordId] {
				events = append(events, event)
				seen[event.SourceRecordId] = true
			}
		}
	}
	for _, warning := range window.warnings {
		if warning != "" {
			source.Status, source.Message = "partial", warning
			if warning != journalCatchUp {
				break
			}
		}
	}
	if source.Status == "available" && collector.journalState.Gaps > window.startingGaps {
		source.Status, source.Message = "partial", "Journal record had unavailable data; scanning continued"
	}
	return events, source
}
