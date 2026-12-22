package store

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestInlineMetadataBatchQueries(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	count := func(q metadataRowQuerier, names []string, want int) {
		t.Helper()
		var calls int
		ctx := WithSQLStatementObserver(t.Context(), func(string) { calls++ })
		if _, err := f.inlineMetadataFields(ctx, q, ws, names...); err != nil || calls != want {
			t.Fatalf("fields=%v queries=%d want=%d err=%v", names, calls, want, err)
		}
	}
	count(f.db, nil, 0)
	count(f.db, []string{"issues", "unknown"}, 0)
	count(f.db, teamCreateWrittenFields, 1)
	tx, err := f.db.BeginTx(t.Context(), metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for range 2 {
		count(tx, []string{"teams", "teamSettings", "cycleSettings", "teams"}, 1)
	}
	detail := append(slices.Clone(resourceReadCanonicalFields), "teams", "teamSettings")
	count(tx, detail, 1)
	count(tx, append(detail, "teams", "unknown", "cycleSettings"), 2)
	count(tx, []string{"teams"}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := f.inlineMetadataFields(ctx, tx, ws, teamCreateWrittenFields...); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe: got=%v err=%v", got, err)
	}
}

func TestInlineMetadataBatchDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ws := f.data.Workspace.URLKey
	names := []string{"labels", "teams", "teamSettings", "cycleSettings", "states", "cycles", "projectUpdates", "initiativeUpdates", "users", "teams", "unknown", "projects"}
	check := func(workspace string, want []string) {
		t.Helper()
		var single []string
		for _, name := range names {
			ok, err := metadataFieldStoredInline(t.Context(), tx, f.dialect, workspace, name)
			if err != nil {
				t.Fatal(err)
			}
			if ok && !slices.Contains(single, name) {
				single = append(single, name)
			}
		}
		got, err := f.inlineMetadataFields(t.Context(), tx, workspace, names...)
		if err != nil || !slices.Equal(got, single) || !slices.Equal(got, want) {
			t.Fatalf("batched=%v single=%v want=%v err=%v", got, single, want, err)
		}
	}
	check(ws+"-absent", nil)
	replace := func(raw string) {
		t.Helper()
		if _, err := tx.ExecContext(t.Context(), "UPDATE workspace_states SET data=? WHERE workspace_key=?", []byte(raw), ws); err != nil {
			t.Fatal(err)
		}
	}
	replace(`{"teams":[],"teamSettings":{},"cycleSettings":{},"labels":[],"states":null,
		"projectUpdates":{},"initiativeUpdates":{},"users":[],"projects":[],"unknown":[],
		"_flowCollections":{"teams":"map","teamSettings":"map","cycleSettings":"MAP","labels":null,
			"projectUpdates":"updates","initiativeUpdates":"map","users":"array"}}`)
	check(ws, []string{"labels", "teams", "cycleSettings", "initiativeUpdates", "projects"})
	// A second check in this transaction must see a change after the first probe.
	replace(`{"teams":[],"teamSettings":{},"_flowCollections":{"teams":"array"}}`)
	check(ws, []string{"teamSettings"})
}
