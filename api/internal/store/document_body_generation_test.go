package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestDocumentBodyGenerationRejoin(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	const record = "rejoin"
	put := func(collaboration string) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		journalScalePut(t, tx, workspace, "documents", record, domain.Document{ID: record, CollaborationID: collaboration})
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	put("")
	if err := f.RegisterDocumentBodyGeneration(ctx, workspace, record, record, nil); err != nil {
		t.Fatal(err)
	}
	rejoin := func(seed []byte) {
		t.Helper()
		var reads, writes, commits int
		observed := WithSQLStatementObserver(ctx, func(query string) {
			if strings.HasPrefix(strings.TrimSpace(query), "SELECT ") {
				reads++
			} else {
				writes++
			}
		})
		f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
			if tx.context() == observed {
				commits++
			}
		}})
		defer f.db.commitHooks.Store(nil)
		if err := f.RegisterDocumentBodyGeneration(observed, workspace, record, record, seed); err != nil {
			t.Fatal(err)
		}
		if reads != 1 || writes != 0 || commits != 0 {
			t.Errorf("existing generation: %d reads, %d writes, %d commits", reads, writes, commits)
		}
	}
	rejoin(nil)
	if err := f.RegisterDocumentBodyGeneration(ctx, workspace, record, record, []byte("initial")); err != nil {
		t.Fatal(err)
	}
	rejoin([]byte("later"))
	generation, err := f.DocumentBodyGenerationForRef(ctx, workspace, record)
	if err != nil || string(generation.Seed) != "initial" {
		t.Fatalf("first seed = %q, %v", generation.Seed, err)
	}

	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// A caller's older read snapshot must never certify the live generation.
	pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: f.db, workspace: workspace, reader: tx})
	if err := f.RegisterDocumentBodyGeneration(pinned, workspace, record, record, nil); err == nil {
		t.Fatal("registered inside a workspace snapshot")
	}
	replace := WithDocumentBodyReplacement(ctx, &DocumentBodyReplacement{RecordID: record, CollaborationID: record})
	if err := checkDocumentBodyReplacement(replace, tx, workspace, record); !errors.Is(err, ErrDocumentBodyGeneration) {
		t.Fatalf("replace joined body: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// A historical marker alone cannot authorize a rejoin after a restore.
	put("restored")
	if err := f.RegisterDocumentBodyGeneration(ctx, workspace, record, record, nil); !errors.Is(err, ErrDocumentBodyGeneration) {
		t.Fatalf("rejoin old generation: %v", err)
	}
	if err := f.RegisterDocumentBodyGeneration(ctx, workspace, record, "restored", nil); err != nil {
		t.Fatal(err)
	}
}
