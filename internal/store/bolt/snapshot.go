package bolt

import (
	"context"
	"errors"
	"io"
	"os"

	"go.etcd.io/bbolt"
)

type archiveBuckets struct{ source, catalog []byte }

func archiveSources() []archiveBuckets {
	return []archiveBuckets{{interactiveUsageBucket, archivedUsage}, {sharedStorageHistory, archivedStorage}, {auditBucket, auditArchives}}
}
func containsArchive(tx *bbolt.Tx) bool {
	for _, pair := range archiveSources() {
		if tx.Bucket(pair.catalog) != nil {
			return true
		}
	}
	return false
}

// Hydrate the copy, never the live store. Each bounded segment is verified
// before use. A completed backup is self-contained even after a share moves.
func hydrateArchives(ctx context.Context, db *bbolt.DB, source, catalog []byte) error {
	var segments []archiveSegment
	if err := db.View(func(tx *bbolt.Tx) error {
		return scanArchive(tx, catalog, func(s archiveSegment) error { segments = append(segments, s); return nil })
	}); err != nil {
		return err
	}
	for _, s := range segments {
		rows, err := readArchive(ctx, s)
		if err != nil {
			return err
		}
		if err = db.Update(func(tx *bbolt.Tx) error {
			b := tx.Bucket(source)
			for _, row := range rows {
				if b.Get(row.Key) != nil {
					return errors.New("backup contains duplicate archived key")
				}
				if err := b.Put(row.Key, row.Value); err != nil {
					return err
				}
			}
			if string(source) == string(interactiveUsageBucket) {
				return b.SetSequence(b.Sequence() + uint64(len(rows)))
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if len(segments) > 0 {
		return db.Update(func(tx *bbolt.Tx) error { return tx.DeleteBucket(catalog) })
	}
	return nil
}

func hydrateSnapshot(ctx context.Context, file *os.File) error {
	db, err := bbolt.Open(file.Name(), 0600, nil)
	if err != nil {
		return err
	}
	defer db.Close()
	for _, pair := range archiveSources() {
		if err := hydrateArchives(ctx, db, pair.source, pair.catalog); err != nil {
			return err
		}
	}
	return db.Update(func(tx *bbolt.Tx) error {
		meta := tx.Bucket(schemaMetadataBucket)
		original := meta.Get(schemaBeforeArchive)
		if string(meta.Get([]byte("version"))) != archiveSchema || len(original) == 0 {
			return errors.New("backup archive schema inconsistent")
		}
		if err := meta.Put([]byte("version"), original); err != nil {
			return err
		}
		return meta.Delete(schemaBeforeArchive)
	})
}

func (store *Store) Snapshot(ctx context.Context, writer io.Writer) error {
	return store.snapshot(ctx, nil, writer)
}

// SnapshotToFile writes and hashes a portable backup directly in its private
// staging directory. The normal hot-only path hashes during the first copy.
func (store *Store) SnapshotToFile(ctx context.Context, file *os.File, digest io.Writer) error {
	return store.snapshot(ctx, file, digest)
}

func (store *Store) snapshot(ctx context.Context, file *os.File, writer io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var stage *os.File
	err := store.database.View(func(tx *bbolt.Tx) error {
		dest := writer
		if containsArchive(tx) {
			stage = file
			if stage == nil {
				var err error
				stage, err = os.CreateTemp("", ".xirang-portable-*.db")
				if err != nil {
					return err
				}
			}
			dest = stage
		} else if file != nil {
			dest = io.MultiWriter(file, writer)
		}
		_, err := tx.WriteTo(dest)
		return err
	})
	if stage != nil && file == nil {
		defer os.Remove(stage.Name())
		defer stage.Close()
	}
	if err != nil || stage == nil {
		return err
	}
	if err := stage.Sync(); err != nil {
		return err
	}
	if err := hydrateSnapshot(ctx, stage); err != nil {
		return err
	}
	if _, err := stage.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err = io.Copy(writer, stage)
	return err
}
