package store

import (
	"testing"

	"flow/api/internal/domain"
)

func TestLegacyProjectEventCoverage(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	ctx := t.Context()
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "project.updated", "legacy-project", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: "legacy-project", Name: "New", TeamIDs: []string{data.Teams[0].ID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.ReloadWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	state, err := f.WorkspacePeerState(ctx, ws)
	if err != nil || !state.Current || state.Pending || state.EventHead <= 0 {
		t.Fatalf("fixture state=%+v err=%v", state, err)
	}
	check := func(want bool) {
		t.Helper()
		if got := f.InstalledWorkspaceCurrent(ctx, ws); got != want {
			t.Fatalf("accepted successor=%t want=%t", got, want)
		}
		statements := 0
		probe := WithSQLStatementObserver(ctx, func(string) { statements++ })
		if got := f.InstalledProjectEventsCover(probe, ws, state.EventHead); got != want || statements != 1 {
			t.Fatalf("accepted=%t want=%t statements=%d", got, want, statements)
		}
	}
	check(true)
	if _, err := f.db.ExecContext(ctx, "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", ws); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.db.ExecContext(ctx, "DELETE FROM record_journal_coverage WHERE workspace_key=?", ws); err != nil {
			t.Error(err)
		}
	}()
	check(false)
}

func TestLegacyProjectEventAfterCompact(t *testing.T) {
	f, writer, peer, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	if err := editSummary(summaryEditContext(ctx, f.data.Viewer), writer, ws, "arrived before notification", nil); err != nil {
		t.Fatal(err)
	}
	state, err := writer.WorkspacePeerState(ctx, ws)
	if err != nil || state.EventHead <= 0 || state.Pending {
		t.Fatalf("writer state=%+v err=%v", state, err)
	}
	if peer.InstalledProjectEventsCover(ctx, ws, state.EventHead) {
		t.Fatal("accepted a stale peer")
	}
	if err := peer.ReloadWorkspace(WithPeerInstall(ctx), ws); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		if got := peer.InstalledWorkspaceCurrent(ctx, ws); got != want {
			t.Fatalf("accepted successor=%t want=%t", got, want)
		}
		if got := peer.InstalledProjectEventsCover(ctx, ws, state.EventHead); got != want {
			t.Fatalf("accepted=%t want=%t", got, want)
		}
	}
	check(true)
	if peer.InstalledProjectEventsCover(ctx, ws, state.EventHead+1) {
		t.Fatal("accepted future events")
	}
	tx := projectSplitTx(t, f)
	if err := writeContentRecord(ctx, tx, ws, "comment", "issue", domain.Comment{ID: "intervening", Body: "new head"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check(false)
}
