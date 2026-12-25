package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func applicationDocumentFixture(t *testing.T, kept bool) (DatabaseConfig, scaleFixture, *SQLiteStore) {
	t.Helper()
	config := preparationDatabase(t)
	if kept {
		previous := openCaptureStore(t, config, RecordJournalCaptureTriggers)
		t.Cleanup(func() { previous.Close() })
		restoreVersion52Triggers(t, previous)
	}
	config.RecordJournalCapture = RecordJournalCaptureApplication
	f := openJournalScaleDatabase(t, config)
	if !f.db.appCapture.Load() || f.db.captureTriggers.Load() != kept {
		t.Fatal("unexpected application capture mode")
	}
	ws := f.data.Workspace.URLKey
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "document settings"), ws, "test.settings", "", nil, func(data *domain.Bootstrap) error {
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags["documents"] = true
		now := time.Now().UTC()
		data.Documents = append(data.Documents, domain.Document{ID: fencedAttachmentID, SlugID: "upgrade-doc",
			Title: "Before", Content: "Original", Creator: data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, ws)
	view := coldIncrementalReloadedView(t, f, ws)
	return config, f, view
}

// One changed settings key in 00c76961e. Use the earlier server's own
// capture statements for the row, then commit through the journal.
func writeEarlierDocumentSettings(t *testing.T, f scaleFixture) {
	t.Helper()
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// feature_flags_mutation.go:79-96,135
	rows, err := tx.QueryContext(ctx, `SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='workspaceSettings'`+" FOR UPDATE", ws)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var flags map[string]bool
	for rows.Next() {
		var key string
		var value []byte
		if err := rows.Scan(&key, &value); err != nil {
			t.Fatal(err)
		}
		if key == "featureFlags" {
			if err := json.Unmarshal(value, &flags); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := rows.Err(); err != nil || !flags["documents"] {
		t.Fatalf("expected documents enabled: %v", err)
	}
	flags["documents"] = false
	value, err := json.Marshal(flags)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.beginRecordJournal(ctx); err != nil {
		t.Fatal(err)
	}
	const upsert = `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'workspaceSettings',?,0,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data`
	if err := tx.captureExec(ctx, rewriteSQL(upsert, tx.dialect), ws, "featureFlags", value); err != nil {
		t.Fatal(err)
	}
	// record_capture.go:628-629,932-933,964-965, each with a single row.
	if err := tx.captureExec(ctx, "INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES (?,?,?,1,?) ON DUPLICATE KEY UPDATE version=version+1,deleted=VALUES(deleted)", ws, "workspaceSettings", "featureFlags", 0); err != nil {
		t.Fatal(err)
	}
	if err := tx.captureExec(ctx, "INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES (?,?,?,?,?) ON DUPLICATE KEY UPDATE source=VALUES(source)", tx.journalToken, ws, "workspaceSettings", "featureFlags", "workspace_metadata_records"); err != nil {
		t.Fatal(err)
	}
	// database.go:1093, feature_flags_mutation.go:144-145, change_log.go:90-103.
	tx.queueCacheRevision(ws, cacheKindMetadata)
	id := idgen.New("evt_")
	tx.sequencing = append(tx.sequencing, pendingEventSequence{workspaceID: f.data.Workspace.ID, eventID: id})
	if _, err := tx.ExecContext(ctx, `INSERT INTO domain_events(id,event_type,aggregate_id,payload,previous_values,created_at,workspace_id,seq,actor_id) VALUES(?,?,?,?,?,?,?,?,?)`,
		id, "workspace_preferences.updated", "workspace", []byte(`{"featureFlags":{"documents":false}}`), []byte{}, formatStoredTime(time.Now()), f.data.Workspace.ID, nil, f.data.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestDocumentSaveAcrossEarlierSettingsWrite(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("MySQL application capture")
	}
	for name, kept := range map[string]bool{"application": false, "kept": true} {
		t.Run(name, func(t *testing.T) {
			_, f, view := applicationDocumentFixture(t, kept)
			ws := f.data.Workspace.URLKey
			before := readFencedAttachment(t, f, ws, fencedAttachmentID)
			checked, changed := false, false
			request := DocumentUpdateWriteRequest{Ref: fencedAttachmentID, EditorSave: true,
				PrepareEditorSave: func(_ context.Context, data domain.Bootstrap, _ string) error {
					if !data.WorkspaceSettings.FeatureFlags["documents"] {
						return ErrAuthForbidden
					}
					checked = true
					return nil
				}}
			ctx := WithDocumentUpdateWrite(ContextWithActor(t.Context(), f.data.Viewer), request)
			ctx = WithMutationScope(ctx, MutationScope{Resources: []string{fencedAttachmentID}})
			ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
			defer SetResidentWriteBeforeCommitForTesting(func() {
				if !changed {
					writeEarlierDocumentSettings(t, f)
					changed = true
				}
			})()
			err := view.MutateWorkspace(ctx, ws, "document.updated", fencedAttachmentID, nil, func(data *domain.Bootstrap) error {
				data.Documents[0].Title = "New title"
				return nil
			})
			after := readFencedAttachment(t, f, ws, fencedAttachmentID)
			if !checked || !changed || after.Title != before.Title || !errors.Is(err, ErrAuthForbidden) && !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("checked=%t settings committed=%t title changed=%t err=%v", checked, changed, after.Title != before.Title, err)
			}
		})
	}
}
