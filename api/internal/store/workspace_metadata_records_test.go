package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestMetadataDeltaInsertConflict(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	tx := beginFenceTx(t, f.SQLiteStore)
	key := metadataRecordKey{"labels", "delta-label"}
	journalScalePut(t, tx, ws, key.field, key.key, domain.IssueLabel{ID: key.key, Name: "First"})
	tx.deltaInserts = map[metadataRecordKey]bool{key: true}
	value := metadataRecord{data: []byte(`{"id":"delta-label","name":"Second"}`)}
	err := writeMetadataRecordRow(t.Context(), tx, ws, key, value, nil)
	if !errors.Is(err, ErrConcurrentWrite) || tx.writeErr != err {
		t.Fatalf("duplicate insert returned %v, transaction retained %v", err, tx.writeErr)
	}
	if commit := tx.Commit(); commit != err {
		t.Fatalf("commit returned %v, want %v", commit, err)
	}
}

func TestProjectWriterRefusals(t *testing.T) {
	f := journalScaleDatabase(t)
	w := f.data.Workspace
	refuse := func(t *testing.T, tx *sqlTx, ctx context.Context, key string, want error) {
		t.Helper()
		err := tx.checkProjectWriter(ctx, key)
		if !errors.Is(err, want) || tx.writeErr != err {
			t.Fatalf("check returned %v, transaction retained %v, want %v", err, tx.writeErr, want)
		}
		if next := tx.checkProjectWriter(t.Context(), w.URLKey); next != err {
			t.Fatalf("valid key after refusal returned %v, want %v", next, err)
		}
		if commit := tx.Commit(); commit != err {
			t.Fatalf("commit returned %v, want %v", commit, err)
		}
	}
	for _, tc := range []struct{ name, value string }{
		{"empty", ""}, {"NUL", "a\x00b"}, {"invalid UTF-8", "a\xffb"},
	} {
		t.Run(tc.name+" key", func(t *testing.T) {
			refuse(t, beginFenceTx(t, f.SQLiteStore), t.Context(), tc.value, ErrMetadataRecordQuery)
		})
		t.Run(tc.name+" ID", func(t *testing.T) {
			tx := beginFenceTx(t, f.SQLiteStore)
			if err := tx.checkProjectWriter(t.Context(), w.URLKey); err != nil {
				t.Fatal(err)
			}
			// A new explicit ID must be checked even for a previously checked key.
			ctx := context.WithValue(t.Context(), projectWriteRootKey{}, projectWriteRoot{w.URLKey, tc.value})
			refuse(t, tx, ctx, w.URLKey, ErrMetadataRecordQuery)
		})
	}
	t.Run("missing key", func(t *testing.T) {
		tx := beginFenceTx(t, f.SQLiteStore)
		ctx := context.WithValue(t.Context(), projectWriteRootKey{}, projectWriteRoot{w.URLKey, w.ID})
		if err := tx.checkProjectWriter(ctx, w.URLKey); err != nil {
			t.Fatal(err)
		}
		refuse(t, tx, ctx, w.URLKey+"-missing", ErrConcurrentWrite)
	})
	t.Run("cancelled lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		refuse(t, beginFenceTx(t, f.SQLiteStore), ctx, w.URLKey, context.Canceled)
	})
	if f.dialect == "mysql" {
		t.Run("case-insensitive lookup", func(t *testing.T) {
			key := strings.ToUpper(w.URLKey)
			var stored string
			if err := f.db.QueryRowContext(t.Context(), "SELECT workspace_key FROM workspace_states WHERE workspace_key=?", key).Scan(&stored); err != nil || stored != w.URLKey || stored == key {
				t.Fatalf("expected case-insensitive workspace match, got %q, %v", stored, err)
			}
			refuse(t, beginFenceTx(t, f.SQLiteStore), t.Context(), key, ErrConcurrentWrite)
		})
	}
}

func TestProjectWriterMetadataIdentity(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	key := metadataRecordKey{"projects", "p"}
	ctx := context.WithValue(t.Context(), projectWriteRootKey{}, projectWriteRoot{workspace, ""})
	for _, operation := range []string{"inline", "upsert", "delete"} {
		t.Run(operation, func(t *testing.T) {
			tx := beginFenceTx(t, f.SQLiteStore)
			var err error
			switch operation {
			case "inline":
				_, err = writeWorkspaceMetadataRecords(ctx, tx, workspace, []byte(`{"projects":[{"id":"p"},{"id":"p"}]}`), nil)
			case "upsert":
				err = writeMetadataRecordRow(ctx, tx, workspace, key, metadataRecord{data: []byte(`{"id":"p"}`)}, nil)
			case "delete":
				err = tx.deleteMetadataParentRow(ctx, workspace, key)
			}
			if !errors.Is(err, ErrMetadataRecordQuery) || tx.writeErr != err {
				t.Fatalf("project %s returned %v, transaction retained %v", operation, err, tx.writeErr)
			}
			if commit := tx.Commit(); commit != err {
				t.Fatalf("commit returned %v, want %v", commit, err)
			}
		})
	}
}

func TestProjectWriterWorkspaceIdentity(t *testing.T) {
	f, view, workspace, source := fenceFixture(t)
	// Give the writer a valid root with the same key but an ID different
	// from the one read when preparing the edit.
	root := projectWriteRoot{workspace, f.data.Workspace.ID + "-other"}
	ctx := context.WithValue(t.Context(), projectWriteRootKey{}, root)
	before := documentPointStoredProject(t, f, summaryProjectID)
	head := scaleHead(t, f)
	t.Run("summary", func(t *testing.T) {
		err := editSummary(summaryEditContext(ctx, f.data.Viewer), view, workspace, "new summary", nil)
		if !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("summary returned %v", err)
		}
	})
	t.Run("resource", func(t *testing.T) {
		err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), view, workspace, summaryProjectID, "new-link", nil)
		if !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("resource returned %v", err)
		}
	})
	t.Run("initiative links", func(t *testing.T) {
		// The summary fixture has Unicode escapes, which select the general
		// merge path. Use a row eligible for the link update.
		project := documentPointStoredProject(t, f, "ci-project-00")
		base := &coldPublishBase{workspace: workspace, source: source, state: source.fenceState.Load()}
		writer := &SQLiteStore{coldWrite: &coldFullWrite{source: source, publishBase: base}}
		tx := beginFenceTx(t, f.SQLiteStore)
		after := project
		after.Initiatives = []string{"ci-initiative-0"}
		wrote, err := writer.writeInitiativeProjectLinks(ctx, tx, workspace, []domain.Project{project}, []domain.Project{after})
		if wrote || !errors.Is(err, ErrConcurrentWrite) || tx.writeErr != err {
			t.Fatalf("initiative links wrote=%v, error %v, transaction retained %v", wrote, err, tx.writeErr)
		}
		if commit := tx.Commit(); commit != err {
			t.Fatalf("commit returned %v, want %v", commit, err)
		}
	})
	if head != scaleHead(t, f) || !reflect.DeepEqual(before, documentPointStoredProject(t, f, summaryProjectID)) {
		t.Fatal("workspace mismatch changed the project or journal")
	}
}
