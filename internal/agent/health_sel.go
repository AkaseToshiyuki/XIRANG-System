package agent

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
)

// Fingerprint the entire record since a BMC may reuse IDs after a clear.
type selCheckpoint struct {
	Version    uint8
	CursorID   uint16
	CursorBody string
	LastErase  string
	LastTail   string
	Gaps       uint64
}

var errSELRecordGone = errors.New("SEL record no longer present")

type selRecord struct {
	body [16]byte
	next uint16
}

func (r selRecord) id() uint16  { return binary.LittleEndian.Uint16(r.body[:2]) }
func (r selRecord) key() string { return hex.EncodeToString(r.body[:]) }

type selCommand func(...string) ([]byte, error)

// IPMI Storage netfn 0x0a, Get SEL Entry 0x43. A zero reservation and offset
// with length 0xff read the entire entry. The first two bytes point to the next
// record. IDs need not be consecutive.
func readSELRecord(run selCommand, id uint16) (selRecord, error) {
	var record selRecord
	data, err := run("raw", "0x0a", "0x43", "0", "0", fmt.Sprintf("0x%02x", byte(id)), fmt.Sprintf("0x%02x", byte(id>>8)), "0", "0xff")
	if err != nil {
		return record, err
	}
	bytes, err := hex.DecodeString(strings.Join(strings.Fields(string(data)), ""))
	if err != nil || len(bytes) != 18 {
		return record, errors.New("invalid Get SEL Entry response")
	}
	record.next = binary.LittleEndian.Uint16(bytes[:2])
	copy(record.body[:], bytes[2:])
	if record.id() == 0 || record.id() == 0xffff || (id != 0 && id != 0xffff && record.id() != id) || record.next == 0 || record.next == record.id() {
		return record, errors.New("invalid SEL record identifier or successor")
	}
	return record, nil
}

// Decode exactly the bytes read, using ipmitool's normal vendor-aware CSV
// display (the same formatter as "sel list"). This avoids a second, racy
// per-entry BMC lookup and preserves previous event identities.
func (collector *hostHealthCollector) decodeSELRecords(records []selRecord, run selCommand) ([]*xirangv1.SystemEvent, bool, error) {
	if len(records) == 0 {
		return nil, false, nil
	}
	// The service has a read-only system temp directory. Its private state
	// directory is writable within the same mount namespace as ipmitool.
	file, err := os.CreateTemp(collector.stateDirectory, "xirang-health-sel-*")
	if err != nil {
		return nil, false, err
	}
	defer os.Remove(file.Name())
	data := make([]byte, 0, len(records)*16)
	for _, record := range records {
		data = append(data, record.body[:]...)
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return nil, false, err
	}
	rows, err := run("-c", "sel", "readraw", file.Name())
	if err != nil {
		return nil, false, err
	}
	events, partial := parseIPMISEL(rows)
	byID := make(map[uint16]*xirangv1.SystemEvent, len(events))
	for _, event := range events {
		field, _, _ := strings.Cut(strings.TrimPrefix(event.Message, "SEL #"), " | ")
		if id, err := strconv.ParseUint(strings.TrimSpace(field), 16, 16); err == nil {
			byID[uint16(id)] = event
		}
	}
	events = nil
	for _, record := range records {
		event := byID[record.id()]
		if event == nil {
			partial = true
			event = &xirangv1.SystemEvent{Source: "ipmi-sel", SourceRecordId: record.key(), Kind: "info", Severity: "info", Component: "BMC",
				Message: fmt.Sprintf("SEL #%04x | type 0x%02x | raw record %s", record.id(), record.body[2], record.key())}
		}
		events = append(events, event)
	}
	return events, partial, nil
}

func (collector *hostHealthCollector) collectSELChain(ctx context.Context, entries int, erase string, run selCommand) ([]*xirangv1.SystemEvent, *xirangv1.HealthSource, error) {
	const pageSize = 32
	status := &xirangv1.HealthSource{Name: "ipmi-sel", Status: "available", Limit: pageSize + 1, Message: "Retained SEL entries collected; BMC clock unverified"}
	state := *collector.selState
	// Older checkpoints suppressed records overlapping a prior tail snapshot,
	// even when the controller no longer retained them. Replay that chain once.
	if state.Version == 0 {
		state = selCheckpoint{LastErase: state.LastErase, Gaps: state.Gaps}
	}
	if erase != "" && state.LastErase != "" && erase != state.LastErase || entries == 0 && state.CursorBody != "" {
		state = selCheckpoint{Gaps: state.Gaps + 1}
	}
	state.Version = 1
	state.LastErase = erase
	var records []selRecord
	if entries > 0 {
		tail, err := readSELRecord(run, 0xffff)
		if err != nil {
			return nil, nil, err
		}
		next := uint16(0)
		if state.CursorBody != "" && state.CursorBody == tail.key() {
			next = 0xffff
		} else if state.CursorBody != "" {
			anchor, err := readSELRecord(run, state.CursorID)
			switch {
			case errors.Is(err, errSELRecordGone) || err == nil && anchor.key() != state.CursorBody:
				state.Gaps++
				state.CursorID, state.CursorBody = 0, ""
			case err != nil:
				return nil, nil, err
			default:
				next = anchor.next
			}
		}
		seen := map[uint16]bool{}
		deadline := time.Now().Add(2 * time.Second)
		for next != 0xffff && len(records) < pageSize && ctx.Err() == nil && time.Now().Before(deadline) {
			var record selRecord
			if next == tail.id() {
				record = tail
			} else if record, err = readSELRecord(run, next); err != nil {
				// Commit the successfully read prefix. The failed record will
				// be retried from its predecessor in the next collection.
				if len(records) == 0 {
					return nil, nil, err
				}
				status.Status, status.Message = "partial", "Incremental SEL read interrupted; retained prefix will be continued"
				break
			}
			if seen[record.id()] {
				return nil, nil, errors.New("cyclic SEL record chain")
			}
			seen[record.id()] = true
			records = append(records, record)
			state.CursorID, state.CursorBody = record.id(), record.key()
			next = record.next
		}
		if next != 0xffff && status.Status == "available" {
			status.Message = "Reading retained SEL history; newest event collected separately"
		}
		if state.LastTail != tail.key() && !seen[tail.id()] && state.CursorBody != tail.key() {
			records = append(records, tail)
		}
		state.LastTail = tail.key()
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	events, partial, err := collector.decodeSELRecords(records, run)
	if err != nil {
		return nil, nil, err
	}
	if partial {
		status.Status, status.Message = "partial", "Some SEL descriptions could not be decoded; original record bytes retained"
	}
	if state.Gaps > collector.selState.Gaps {
		status.Status, status.Message = "partial", "Previous SEL cursor erased or replaced; retained history restarted"
	}
	*collector.selState = state
	return events, status, nil
}
