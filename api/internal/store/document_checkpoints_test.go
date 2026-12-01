package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestScaleDocumentCheckpointTransactions(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "on")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	config := DatabaseConfig{
		Driver: "sqlite", Path: filepath.Join(t.TempDir(), "checkpoint.db"),
		FixtureProfile: "test", FixturePassword: "test-password", DocumentCheckpoints: new(true),
	}
	if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); driver != "" && driver != "sqlite" {
		config.Driver, config.URL, config.MaxOpenConns = driver, os.Getenv("FLOW_TEST_DATABASE_URL"), 4
		config.DocumentCheckpoints = nil
	}
	t.Run(config.Driver, func(t *testing.T) {
		testDocumentCheckpointTransactions(t, config)
	})
	if config.Driver == "mysql" {
		t.Run("application-capture", func(t *testing.T) {
			config.RecordJournalCapture = RecordJournalCaptureApplication
			testDocumentCheckpointTransactions(t, config)
		})
	}
}

func testDocumentCheckpointTransactions(t *testing.T, config DatabaseConfig) {
	ctx := t.Context()
	open := func() *SQLiteStore {
		t.Helper()
		repo, err := OpenDatabase(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		return repo
	}
	writer := open()
	if !writer.DocumentCheckpointsAvailable() {
		t.Fatal("checkpoints unavailable")
	}
	if config.Driver == "sqlite" {
		var sync int
		tx, done, err := writer.beginDocumentCheckpointWrite(ctx)
		if err != nil {
			t.Fatal(err)
		}
		err = tx.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&sync)
		_ = tx.Rollback()
		done()
		if err != nil || sync != 2 {
			t.Fatalf("SQLite synchronous=%d, err=%v", sync, err)
		}
		if err := writer.db.DB.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&sync); err != nil || sync != 1 {
			t.Fatalf("legacy SQLite synchronous=%d, err=%v", sync, err)
		}
	}
	workspace := "test-workspace"
	id := idgen.New("checkpoint-doc-")
	if err := writer.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "checkpoint.test.seed", id, nil, func(data *domain.Bootstrap) error {
		data.Documents = append(data.Documents, domain.Document{ID: id, SlugID: id, Title: "Checkpoint test", Content: "original", Creator: data.Viewer})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	readPoint := func(repo *SQLiteStore) *DocumentRead {
		t.Helper()
		read, err := repo.BeginDocumentRead(ctx, workspace, "", nil, DocumentReadRequest{Ref: id, AuthorizationOnly: true, SkipProjects: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(read.Close)
		return read
	}
	peer := open()
	// Two replicas authorize the same base. Only one can append the first
	// patch, even though neither write changes the canonical record version.
	one, two := readPoint(writer), readPoint(peer)
	firstBody := []byte(`{"patch":"one"}`)
	update := DocumentCollaborationUpdate{DocumentID: id, Data: []byte{0, 0}}
	first, err := writer.StageDocumentCheckpoint(ctx, one, id, "", firstBody, update)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.StageDocumentCheckpoint(ctx, two, id, "", []byte(`{"patch":"stale"}`), update); !errors.Is(err, ErrDocumentCheckpointConflict) {
		t.Fatalf("stale parent: %v", err)
	}
	secondBody := []byte(`{"patch":"two"}`)
	second, err := peer.StageDocumentCheckpoint(ctx, two, id, first.Receipt, secondBody, update)
	if err != nil || second.Sequence != 2 {
		t.Fatalf("second receipt: %+v, %v", second, err)
	}
	if err := writer.ClearDocumentCheckpoint(ctx, first); !errors.Is(err, ErrDocumentCheckpointConflict) {
		t.Fatalf("cleared newer edits: %v", err)
	}
	one.Close()
	two.Close()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	config.DocumentCheckpoints = new(false)
	if config.Driver == "sqlite" {
		t.Setenv("FLOW_BOUNDED_METADATA", "off")
		legacy, err := OpenDatabase(config)
		if err == nil {
			_ = legacy.Close()
			t.Fatal("opened without recovery while checkpoints were pending")
		}
		if !strings.Contains(err.Error(), "pending document checkpoints require bounded metadata") {
			t.Fatal(err)
		}
		t.Setenv("FLOW_BOUNDED_METADATA", "on")
	}
	logs := captureSlog(t)
	reopened := open()
	if !strings.Contains(logs.String(), "level=WARN msg=\"document checkpoint acceptance is off and pending receipts remain") {
		t.Fatal("disabled startup did not warn about pending receipts")
	}
	if reopened.DocumentCheckpointsAvailable() || !reopened.DocumentCheckpointRecoveryEnabled() {
		t.Fatal("rollback must still recover committed checkpoints")
	}
	var records [][]byte
	if err := reopened.WalkDocumentCheckpoints(ctx, second, func(raw []byte) error {
		records = append(records, bytes.Clone(raw))
		return nil
	}); err != nil || len(records) != 2 || !bytes.Equal(records[0], firstBody) || !bytes.Equal(records[1], secondBody) {
		t.Fatalf("replay after reopening: %q, %v", records, err)
	}
	// Use the real journal capture path. Write a different key, then the
	// protected document. The protected key must roll back both changes.
	var original string
	if err := reopened.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, id).Scan(&original); err != nil {
		t.Fatal(err)
	}
	write := func(folding bool) error {
		ctx := ctx
		if folding {
			ctx = WithDocumentCheckpoint(ctx, second)
		}
		newKey := idgen.New("checkpoint-other-")
		tx, err := reopened.db.BeginTx(ctx, reopened.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET collection_order=collection_order+1 WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, newKey); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='documents' AND record_key=?`, original+"\n", workspace, id); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := write(false); !errors.Is(err, ErrDocumentCheckpointConflict) {
		t.Fatalf("unguarded canonical write: %v", err)
	}
	if err := write(true); err != nil {
		t.Fatal("commit fold", err)
	}
	if head, err := reopened.DocumentCheckpoint(ctx, workspace, id); err != nil || head.Receipt != "" {
		t.Fatalf("consumed log: %+v, %v", head, err)
	}
	t.Run("FlagOffDoesNotProbeCheckpointLogAtCommit", func(t *testing.T) {
		off := open()
		if off.DocumentCheckpointRecoveryEnabled() {
			t.Error("disabled store started recovery with an empty log")
		}
		var checkpointSQL bool
		observed := WithSQLStatementObserver(ctx, func(query string) {
			checkpointSQL = checkpointSQL || strings.Contains(query, "document_checkpoints")
		})
		err := off.MutateWorkspace(WithColdWork(observed, "workspace fixture"), workspace, "checkpoint.test.off", id, nil, func(data *domain.Bootstrap) error {
			for i := range data.Documents {
				if data.Documents[i].ID == id {
					data.Documents[i].Title = "Flag off"
				}
			}
			return nil
		})
		if err != nil || checkpointSQL {
			t.Fatalf("flag-off commit queried checkpoint log: %t, %v", checkpointSQL, err)
		}
	})
}
