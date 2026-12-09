package store

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
)

// DatabaseInspection exposes SQL reports without running migrations or
// starting retention workers. It can report on a database that cannot be
// admitted for serving.
type DatabaseInspection struct {
	store *SQLiteStore
}

func OpenDatabaseForInspection(ctx context.Context, config DatabaseConfig) (*DatabaseInspection, error) {
	dialect := normalizeDatabaseDriver(config.Driver)
	driver, dsn, path, err := databaseConnection(config, dialect)
	if err != nil {
		return nil, err
	}
	if dialect == "sqlite" {
		path = sqliteFilePath(path)
		if path == "" {
			return nil, errors.New("inspection requires a SQLite database file")
		}
		path, err = filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
		dsn = uri.String()
	}
	db, err := openDatabasePool(driver, dsn)
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect to %s database: %w", dialect, err)
	}
	return &DatabaseInspection{store: &SQLiteStore{
		db: &sqlDatabase{DB: db, dialect: dialect}, dialect: dialect,
		recordJournalCapture: normalizeRecordJournalCapture(config.RecordJournalCapture),
	}}, nil
}

func (i *DatabaseInspection) Close() error { return i.store.db.Close() }

func (i *DatabaseInspection) AuditWorkspaces(ctx context.Context) ([]string, error) {
	return i.store.AuditWorkspaces(ctx)
}

func (i *DatabaseInspection) VerifyAuditChain(ctx context.Context, workspaceID string) (AuditChainReport, error) {
	return i.store.VerifyAuditChain(ctx, workspaceID)
}

func (i *DatabaseInspection) RecordJournalCaptureStatus(ctx context.Context) (RecordJournalCaptureStatus, error) {
	return i.store.RecordJournalCaptureStatus(ctx)
}

// DatabaseMaintenance applies migrations but does not admit a serving image.
type DatabaseMaintenance struct {
	store *SQLiteStore
}

func OpenDatabaseForMaintenance(ctx context.Context, config DatabaseConfig) (*DatabaseMaintenance, error) {
	s, err := openDatabase(ctx, config, openDatabaseMaintenance)
	if err != nil {
		return nil, err
	}
	return &DatabaseMaintenance{store: s}, nil
}

func (m *DatabaseMaintenance) Close() error { return m.store.Close() }

func (m *DatabaseMaintenance) PrepareMetadata(ctx context.Context) (report BoundedMetadataPreparation, err error) {
	err = m.store.WithStartupLock(ctx, "metadata preparation", func(ctx context.Context) error {
		report, err = m.store.PrepareBoundedMetadata(ctx)
		return err
	})
	return report, err
}

func (m *DatabaseMaintenance) ResyncRecordJournal(ctx context.Context) (count int, err error) {
	err = m.store.WithStartupLock(ctx, "record journal resync", func(ctx context.Context) error {
		count, err = m.store.ScheduleRecordJournalResync(ctx)
		return err
	})
	return count, err
}

func (m *DatabaseMaintenance) DropRecordJournalTriggers(ctx context.Context) error {
	return m.store.DropRecordJournalTriggers(ctx)
}

func (m *DatabaseMaintenance) RecordJournalCaptureStatus(ctx context.Context) (RecordJournalCaptureStatus, error) {
	return m.store.RecordJournalCaptureStatus(ctx)
}
