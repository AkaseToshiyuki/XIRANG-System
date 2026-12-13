package interactive

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/sys/unix"
)

const maxPendingWALBytes int64 = 64 << 20

var journalRecords = []byte("records")
var journalMetadata = []byte("metadata")
var journalCommitted = []byte("committed")
var journalBytes = []byte("bytes")

// Journal is shared by the supervisor and Agent. bbolt commits the record,
// sequence index and byte count atomically with fsync enabled. Acknowledgement
// and deletion share a transaction, and the latest record is always retained.
// Reopening per operation avoids holding a database lock across processes.
type Journal struct{ directory string }

func openJournal(directory string) (*Journal, error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, err
	}
	return &Journal{directory: directory}, nil
}

func (j *Journal) locked(fn func() error) error {
	lock, err := os.OpenFile(filepath.Join(j.directory, ".lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	deadline := time.Now().Add(time.Second)
	for {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("interactive usage journal lock timed out: %w", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	return fn()
}

func (j *Journal) withDB(fn func(*bolt.DB) error) error {
	return j.locked(func() error {
		path := filepath.Join(j.directory, "usage.db")
		info, err := os.Lstat(path)
		fresh := errors.Is(err, os.ErrNotExist)
		if err != nil && !fresh {
			return err
		}
		if !fresh && !info.Mode().IsRegular() {
			return errors.New("interactive WAL is not a regular file")
		}
		if fresh {
			// An abandoned prototype WAL must never silently become zero usage.
			entries, err := os.ReadDir(j.directory)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if strings.HasSuffix(entry.Name(), ".json") || entry.Name() == "committed" {
					return errors.New("legacy interactive WAL requires explicit recovery")
				}
			}
		}
		db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
		if err != nil {
			return err
		}
		defer db.Close()
		initialized := false
		if err := db.View(func(tx *bolt.Tx) error {
			records, meta := tx.Bucket(journalRecords), tx.Bucket(journalMetadata)
			if (records == nil) != (meta == nil) {
				return errors.New("incomplete interactive WAL schema")
			}
			initialized = records != nil
			return nil
		}); err != nil {
			return err
		}
		if !initialized {
			if err := db.Update(func(tx *bolt.Tx) error {
				if _, err := tx.CreateBucket(journalRecords); err != nil {
					return err
				}
				_, err := tx.CreateBucket(journalMetadata)
				return err
			}); err != nil {
				return err
			}
		}
		if fresh {
			if err := syncDirectory(j.directory); err != nil {
				return err
			}
		}
		return fn(db)
	})
}

func sequenceKey(sequence uint64) []byte {
	var key [8]byte
	binary.BigEndian.PutUint64(key[:], sequence)
	return key[:]
}
func counterValue(value []byte) (uint64, error) {
	if value == nil {
		return 0, nil
	}
	if len(value) != 8 {
		return 0, errors.New("corrupt interactive WAL counter")
	}
	return binary.BigEndian.Uint64(value), nil
}
func decodeJournalRecord(key, data []byte) (domain.InteractiveUsageRecord, error) {
	var record domain.InteractiveUsageRecord
	if len(key) != 8 || len(data) == 0 {
		return record, errors.New("missing interactive WAL record")
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, err
	}
	if record.Sequence != binary.BigEndian.Uint64(key) {
		return record, errors.New("corrupt interactive WAL sequence")
	}
	return record, nil
}

func (j *Journal) Last() (domain.InteractiveUsageRecord, bool, error) {
	var last domain.InteractiveUsageRecord
	var found bool
	err := j.withDB(func(db *bolt.DB) error {
		return db.View(func(tx *bolt.Tx) error {
			key, data := tx.Bucket(journalRecords).Cursor().Last()
			if key == nil {
				return nil
			}
			var err error
			last, err = decodeJournalRecord(key, data)
			found = err == nil
			return err
		})
	})
	return last, found, err
}

func (j *Journal) Append(record domain.InteractiveUsageRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(data) > 1<<20 {
		return ErrInvalid
	}
	return j.withDB(func(db *bolt.DB) error {
		return db.Update(func(tx *bolt.Tx) error {
			records, meta := tx.Bucket(journalRecords), tx.Bucket(journalMetadata)
			key, previousData := records.Cursor().Last()
			var previous domain.InteractiveUsageRecord
			if key != nil {
				previous, err = decodeJournalRecord(key, previousData)
				if err != nil {
					return err
				}
			}
			if previous.Final || previous.Sequence == ^uint64(0) || record.Sequence != previous.Sequence+1 ||
				(previous.Sequence > 0 && (previous.AllocationID != record.AllocationID || previous.JobID != record.JobID)) {
				return ErrConflict
			}
			size, err := counterValue(meta.Get(journalBytes))
			if err != nil {
				return err
			}
			if size > uint64(maxPendingWALBytes) || uint64(len(data)) > uint64(maxPendingWALBytes)-size {
				return errors.New("interactive accounting WAL full; workload must remain frozen until acknowledgements arrive")
			}
			if err := records.Put(sequenceKey(record.Sequence), data); err != nil {
				return err
			}
			return meta.Put(journalBytes, sequenceKey(size+uint64(len(data))))
		})
	})
}

func (j *Journal) nextAfterAck() (domain.InteractiveUsageRecord, bool, error) {
	var record domain.InteractiveUsageRecord
	var found bool
	err := j.withDB(func(db *bolt.DB) error {
		return db.View(func(tx *bolt.Tx) error {
			ack, err := counterValue(tx.Bucket(journalMetadata).Get(journalCommitted))
			if err != nil {
				return err
			}
			if ack == ^uint64(0) {
				return nil
			}
			records := tx.Bucket(journalRecords)
			key, data := records.Cursor().Seek(sequenceKey(ack + 1))
			if key == nil {
				return nil
			}
			record, err = decodeJournalRecord(key, data)
			if err != nil {
				return err
			}
			if record.Sequence != ack+1 {
				return errors.New("interactive accounting WAL has a gap")
			}
			found = true
			return nil
		})
	})
	return record, found, err
}

func (j *Journal) Acknowledge(sequence uint64) error {
	return j.withDB(func(db *bolt.DB) error {
		return db.Update(func(tx *bolt.Tx) error {
			records, meta := tx.Bucket(journalRecords), tx.Bucket(journalMetadata)
			lastKey, data := records.Cursor().Last()
			last, err := decodeJournalRecord(lastKey, data)
			if err != nil {
				return err
			}
			if sequence > last.Sequence {
				return ErrConflict
			}
			previous, err := counterValue(meta.Get(journalCommitted))
			if err != nil {
				return err
			}
			if sequence < previous {
				return nil
			}
			size, err := counterValue(meta.Get(journalBytes))
			if err != nil {
				return err
			}
			cursor := records.Cursor()
			for key, value := cursor.First(); key != nil; key, value = cursor.Next() {
				current, err := counterValue(key)
				if err != nil {
					return err
				}
				if current > sequence || current == last.Sequence {
					break
				}
				if uint64(len(value)) > size {
					return errors.New("corrupt interactive WAL size")
				}
				size -= uint64(len(value))
				if err := cursor.Delete(); err != nil {
					return err
				}
			}
			if err := meta.Put(journalBytes, sequenceKey(size)); err != nil {
				return err
			}
			return meta.Put(journalCommitted, sequenceKey(sequence))
		})
	})
}

func readJSON(path string, target any) error {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func writeJSONAtomic(path string, value any, mode os.FileMode) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeAtomic(path, data, mode)
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".pending-")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer os.Remove(temporary)
	if err := file.Chmod(mode); err != nil {
		file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
