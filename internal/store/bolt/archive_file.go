// Copyright and license information is in LICENSE.
package bolt

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/safefile"
	"go.etcd.io/bbolt"
	"golang.org/x/sys/unix"
)

// Each immutable compressed JSONL segment is byte-exact, one UTC day,
// and small enough to verify before any record is exposed to a reader.
const archiveBatch = 2048
const archiveBatchBytes = 4 << 20
const archiveWireLimit = 16 << 20

type archiveRow struct {
	Key   []byte `json:"key"`
	Value []byte `json:"value"`
}
type archiveSegment struct {
	Dir, Digest, Day string
	First, Last      []byte
	Count            int
	From, To         time.Time
	Owner            string
}

func (s archiveSegment) filename() (string, error) {
	if len(s.Digest) != sha256.Size*2 {
		return "", errors.New("invalid archive digest")
	}
	if _, e := hex.DecodeString(s.Digest); e != nil {
		return "", e
	}
	if _, e := time.Parse(time.DateOnly, s.Day); e != nil {
		return "", e
	}
	return s.Day + "-" + s.Digest + ".jsonl.gz", nil
}

func readArchive(ctx context.Context, s archiveSegment) ([]archiveRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, err := s.filename()
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(s.Dir) || filepath.Clean(s.Dir) != s.Dir || s.Count <= 0 || s.Count > archiveBatch {
		return nil, errors.New("invalid archive manifest")
	}
	// Walk every component with O_NOFOLLOW including the configured share.
	f, err := safefile.OpenRegular("/", strings.TrimPrefix(filepath.Join(s.Dir, name), "/"))
	if err != nil {
		return nil, fmt.Errorf("open archive %s: %w", name, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, archiveWireLimit+1))
	if err != nil {
		return nil, err
	}
	if len(b) > archiveWireLimit || fmt.Sprintf("%x", sha256.Sum256(b)) != s.Digest {
		return nil, fmt.Errorf("archive %s checksum mismatch", name)
	}
	gz, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	plain, err := io.ReadAll(io.LimitReader(gz, archiveWireLimit+1))
	if err != nil {
		return nil, err
	}
	if len(plain) > archiveWireLimit {
		return nil, errors.New("archive exceeds decoded limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(plain))
	rows := make([]archiveRow, 0, s.Count)
	for {
		var row archiveRow
		if err := decoder.Decode(&row); err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		if len(rows) >= s.Count || len(row.Key) == 0 || row.Value == nil || len(rows) > 0 && bytes.Compare(rows[len(rows)-1].Key, row.Key) >= 0 {
			return nil, errors.New("archive row count or order differs")
		}
		rows = append(rows, row)
	}
	if len(rows) != s.Count || !bytes.Equal(s.First, rows[0].Key) || !bytes.Equal(s.Last, rows[len(rows)-1].Key) {
		return nil, errors.New("archive does not match catalog")
	}
	return rows, nil
}

func publishArchive(ctx context.Context, stableDir string, dir *os.File, rows []archiveRow, day time.Time) (s archiveSegment, err error) {
	if len(rows) == 0 || len(rows) > archiveBatch || dir == nil || day.IsZero() {
		return s, errors.New("invalid archive batch")
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return s, err
	}
	tmp := fmt.Sprintf(".pending-%x", nonce)
	fd := int(dir.Fd())
	out, err := unix.Openat(fd, tmp, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
	if err != nil {
		return s, err
	}
	f := os.NewFile(uintptr(out), tmp)
	defer f.Close()
	defer unix.Unlinkat(fd, tmp, 0)
	digest := sha256.New()
	gz, err := gzip.NewWriterLevel(io.MultiWriter(f, digest), gzip.BestSpeed)
	if err != nil {
		return s, err
	}
	enc := json.NewEncoder(gz)
	for _, row := range rows {
		if err = ctx.Err(); err != nil {
			return s, err
		}
		if err = enc.Encode(row); err != nil {
			return s, err
		}
	}
	if err = gz.Close(); err != nil {
		return s, err
	}
	if err = f.Chmod(0400); err != nil {
		return s, err
	}
	if err = f.Sync(); err != nil {
		return s, err
	}
	if err = f.Close(); err != nil {
		return s, err
	}
	s = archiveSegment{Dir: stableDir, Digest: hex.EncodeToString(digest.Sum(nil)), Day: day.UTC().Format(time.DateOnly), First: rows[0].Key, Last: rows[len(rows)-1].Key, Count: len(rows)}
	name, err := s.filename()
	if err != nil {
		return s, err
	}
	if err = unix.Linkat(fd, tmp, fd, name, 0); err != nil && !errors.Is(err, unix.EEXIST) {
		return s, err
	}
	if err = dir.Sync(); err != nil {
		return s, err
	}
	a, err := dir.Stat()
	if err != nil {
		return s, err
	}
	b, err := os.Stat(stableDir)
	if err != nil {
		return s, err
	}
	if !os.SameFile(a, b) {
		return s, errors.New("archive destination changed during publication")
	}
	got, err := readArchive(ctx, s)
	if err != nil {
		return s, err
	}
	if !slices.EqualFunc(rows, got, func(a, b archiveRow) bool { return bytes.Equal(a.Key, b.Key) && bytes.Equal(a.Value, b.Value) }) {
		return s, errors.New("archive readback differs")
	}
	return s, nil
}

var archivedUsage = []byte("archive_usage_v1")
var archivedStorage = []byte("archive_storage_v1")
var schemaBeforeArchive = []byte("schema_before_archive")

const archiveSchema = "6"

// Keep the old-reader guard after interactive jobs request schema 4.
func requireInteractiveSchema(tx *bbolt.Tx) error {
	meta := tx.Bucket(schemaMetadataBucket)
	if string(meta.Get([]byte("version"))) == archiveSchema {
		return meta.Put(schemaBeforeArchive, []byte("4"))
	}
	return meta.Put([]byte("version"), []byte("4"))
}

func commitArchive(tx *bbolt.Tx, source, catalog []byte, s archiveSegment, rows []archiveRow) error {
	entries, err := tx.CreateBucketIfNotExists(catalog)
	if err != nil {
		return err
	}
	if entries.Get(s.Last) != nil {
		return errors.New("archive range already committed")
	}
	b := tx.Bucket(source)
	for _, row := range rows {
		if !bytes.Equal(b.Get(row.Key), row.Value) {
			return errors.New("archive source changed before commit")
		}
		if err := b.Delete(row.Key); err != nil {
			return err
		}
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := entries.Put(s.Last, data); err != nil {
		return err
	}
	if err := entries.SetSequence(entries.Sequence() + uint64(s.Count)); err != nil {
		return err
	}
	if bytes.Equal(source, interactiveUsageBucket) {
		if b.Sequence() < uint64(s.Count) {
			return errors.New("receipt count below archive batch")
		}
		if err := b.SetSequence(b.Sequence() - uint64(s.Count)); err != nil {
			return err
		}
	}
	meta := tx.Bucket(schemaMetadataBucket)
	if ver := meta.Get([]byte("version")); string(ver) != archiveSchema {
		if err := meta.Put(schemaBeforeArchive, bytes.Clone(ver)); err != nil {
			return err
		}
		return meta.Put([]byte("version"), []byte(archiveSchema))
	}
	return nil
}

func scanArchive(tx *bbolt.Tx, catalog []byte, fn func(archiveSegment) error) error {
	b := tx.Bucket(catalog)
	if b == nil {
		return nil
	}
	return b.ForEach(func(_, v []byte) error {
		var s archiveSegment
		if err := json.Unmarshal(v, &s); err != nil {
			return err
		}
		return fn(s)
	})
}
