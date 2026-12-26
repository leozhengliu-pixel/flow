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

func TestProjectEventPeerBounds(t *testing.T) {
	f, writer, peer, ws := projectPeerFixture(t)
	ctx := t.Context()
	if err := editSummary(summaryEditContext(ctx, f.data.Viewer), writer, ws, "peer edit", nil); err != nil {
		t.Fatal(err)
	}
	state, err := writer.WorkspacePeerState(ctx, ws)
	if err != nil || state.EventHead <= 0 || state.Pending {
		t.Fatalf("writer state=%+v err=%v", state, err)
	}
	check := func(stage string, want bool) {
		t.Helper()
		if got := peer.InstalledWorkspaceCurrent(ctx, ws); got != want {
			t.Fatalf("%s: workspace current=%t, want %t", stage, got, want)
		}
		if got := peer.InstalledProjectEventsCover(ctx, ws, state.EventHead); got != want {
			t.Fatalf("%s: event covered=%t, want %t", stage, got, want)
		}
	}
	check("before reload", false)
	if err := peer.ReloadWorkspace(WithPeerInstall(ctx), ws); err != nil {
		t.Fatal(err)
	}
	check("after reload", true)
	if peer.InstalledProjectEventsCover(ctx, ws, state.EventHead+1) {
		t.Fatal("accepted a future event")
	}

	tx := projectFixtureTx(t, f)
	if err := writeContentRecord(ctx, tx, ws, "comment", "issue", domain.Comment{ID: "intervening", Body: "new head"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	next, err := peer.WorkspacePeerState(ctx, ws)
	if err != nil || next.Head <= state.Head || next.MetadataRevision != state.MetadataRevision ||
		next.EventHead != state.EventHead || !next.Current || next.Pending {
		t.Fatalf("expected only a journal advance: before=%+v after=%+v err=%v", state, next, err)
	}
	check("after content write", false)
}
