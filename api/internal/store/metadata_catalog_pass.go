package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// MetadataCatalogSkip is a collection one catalog pass could not finish,
// for example because a canonical row is not valid JSON. The collection
// stays incomplete (the SQL completeness check and a bounded start report
// it); later passes try it again.
type MetadataCatalogSkip struct {
	Workspace string `json:"workspace"`
	Field     string `json:"field"`
	Error     string `json:"error"`
}

// MetadataCatalogPassReport summarises one pass over every collection.
type MetadataCatalogPassReport struct {
	// Collections is the number of collections visited, Completed those
	// whose catalog is complete after the visit.
	Collections int `json:"collections"`
	Completed   int `json:"completed"`
	// Normalized counts canonical rows rewritten from TEXT to BLOB.
	Normalized int                   `json:"normalized"`
	Skipped    []MetadataCatalogSkip `json:"skipped"`
	Duration   time.Duration         `json:"-"`
}

const metadataCatalogMaxPause = 25 * time.Millisecond

// metadataCatalogCASRetries bounds the retries of one collection's step that
// keeps losing its checkpoint to concurrent writers.
const metadataCatalogCASRetries = 1024

type metadataCatalogPassMode int

const (
	catalogRevisit metadataCatalogPassMode = iota
	catalogRepairOnly
)

// metadataCatalogPass runs the catalog backfill over every collection of
// every workspace once. Every step is the same bounded, checkpointed
// transaction pair (BackfillMetadataCatalog), so live writers can interleave.
// An explicit preparation yields between steps and also revisits completed
// collections. Startup skips those checkpoints. A failed collection is
// reported and skipped so preparation can continue with the next one.
// Only a cancelled context or a failure to find the next collection ends the
// pass early.
func (s *SQLiteStore) metadataCatalogPass(ctx context.Context, mode metadataCatalogPassMode) (report MetadataCatalogPassReport, err error) {
	report.Skipped = []MetadataCatalogSkip{}
	began := time.Now()
	defer func() { report.Duration = time.Since(began) }()
	cursor := metadataCollectionCursor{}
	for {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		next, err := s.nextMetadataCatalogCollection(ctx, cursor)
		if errors.Is(err, sql.ErrNoRows) {
			return report, nil
		}
		if err != nil {
			return report, err
		}
		cursor = next
		workspace, kind := next.Workspace, next.Field
		report.Collections++
		normalized, complete, err := s.completeMetadataCatalogCollection(ctx, workspace, kind, mode)
		report.Normalized += normalized
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		if err != nil {
			report.Skipped = append(report.Skipped, MetadataCatalogSkip{Workspace: workspace, Field: kind, Error: err.Error()})
			continue
		}
		if complete {
			report.Completed++
		}
	}
}

func (s *SQLiteStore) completeMetadataCatalogCollection(ctx context.Context, workspace, kind string, mode metadataCatalogPassMode) (normalized int, complete bool, err error) {
	status, err := s.MetadataCatalogStatus(ctx, workspace, kind)
	if err != nil {
		return 0, false, err
	}
	if status.Complete {
		if mode == catalogRepairOnly {
			return 0, true, nil
		}
		// Revisit: writes after the previous pass may have changed it.
		if err := s.ResetMetadataCatalogBackfill(ctx, workspace, kind); err != nil {
			return 0, false, err
		}
	}
	normalized, err = s.normalizeMetadataRecordStorage(ctx, workspace, kind)
	if err != nil {
		return normalized, false, err
	}
	conflicts := 0
	for {
		if err := ctx.Err(); err != nil {
			return normalized, false, err
		}
		began := time.Now()
		progress, err := s.BackfillMetadataCatalog(ctx, workspace, kind)
		if errors.Is(err, ErrConcurrentWrite) {
			if conflicts++; conflicts > metadataCatalogCASRetries {
				return normalized, false, fmt.Errorf("catalog checkpoint kept changing under concurrent writers: %w", err)
			}
		} else if err != nil {
			return normalized, false, err
		} else if progress.Complete {
			return normalized, true, nil
		}
		if mode == catalogRepairOnly && err == nil {
			continue
		}
		if err := sleepContext(ctx, min(time.Since(began)/4, metadataCatalogMaxPause)); err != nil {
			return normalized, false, err
		}
	}
}

// normalizeMetadataRecordStorage rewrites the collection's canonical rows
// that an older SQLite writer stored as TEXT (or any type other than BLOB)
// as a BLOB of the same bytes, the form every current writer uses. Readers
// that measure a row with LENGTH before streaming it in byte ranges then see
// its byte length. The bytes, and so the record and its version hash, do not
// change. Each batch is an ordinary write transaction (journal capture and
// cache revisions as for any canonical write); a row a concurrent writer has
// replaced in the meantime is already a BLOB and is left alone. Bounded
// replicas leave rows to their own writers; preparation normalises before
// activation.
func (s *SQLiteStore) normalizeMetadataRecordStorage(ctx context.Context, workspace, kind string) (int, error) {
	if s.dialect != "sqlite" || s.BoundedMetadataEnabled() {
		return 0, nil
	}
	normalized := 0
	for {
		rows, err := s.db.QueryContext(ctx, `SELECT record_key,LENGTH(CAST(data AS BLOB)) FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND typeof(data)<>'blob' ORDER BY record_key LIMIT 128`, workspace, kind)
		if err != nil {
			return normalized, err
		}
		keys, bytes := []string{}, int64(0)
		for rows.Next() {
			var key string
			var size int64
			if err := rows.Scan(&key, &size); err != nil {
				rows.Close()
				return normalized, err
			}
			if len(keys) > 0 && bytes+size > 4<<20 {
				break
			}
			keys, bytes = append(keys, key), bytes+size
		}
		err = errors.Join(rows.Err(), rows.Close())
		if err != nil || len(keys) == 0 {
			return normalized, err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return normalized, err
		}
		changed := 0
		for _, key := range keys {
			result, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=CAST(data AS BLOB) WHERE workspace_key=? AND field=? AND record_key=? AND typeof(data)<>'blob'`, workspace, kind, key)
			if err != nil {
				_ = tx.Rollback()
				return normalized, err
			}
			count, _ := result.RowsAffected()
			changed += int(count)
		}
		if err := tx.Commit(); err != nil {
			return normalized, err
		}
		normalized += changed
	}
}

func metadataByteLength(dialect, column string) string {
	if dialect == "sqlite" {
		return "LENGTH(CAST(" + column + " AS BLOB))"
	}
	return "LENGTH(" + column + ")"
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
