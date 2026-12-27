package store

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestCycleHistoryFreshWorkspace(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	if !f.contentActivityCyclesReady(ctx, f.data.Workspace.URLKey) {
		t.Fatal("empty workspace needs a complete cycle index at creation")
	}
	key := idgen.New("cycles-")
	_, err := f.CreateWorkspaceWith(ctx, "Seeded", key, "us", func(data *domain.Bootstrap) error {
		for i, field := range []string{"cycle", "cycleBefore", "initialCycle"} {
			issue := perfIssue(*data, i)
			data.Issues = append(data.Issues, issue)
			data.Activities[issue.ID] = []domain.ActivityEvent{{
				ID: idgen.New("activity_"), Type: "issue.updated", CreatedAt: issue.CreatedAt,
				Actor: data.Viewer, Metadata: domain.ActivityMetadata{field: "cycle_seed"},
			}}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.DeleteWorkspace(ctx, key)
	read := func(indexed bool) []string {
		t.Helper()
		var refs, activity bool
		observed := WithSQLStatementObserver(ctx, func(q string) {
			refs = refs || strings.Contains(q, "FROM issue_activity_cycles ")
			activity = activity || strings.Contains(q, "FROM workspace_content_records")
		})
		ids, err := f.CycleHistoryIssueIDs(observed, key, "cycle_seed")
		if err != nil || refs != indexed || activity == indexed {
			t.Fatalf("indexed=%t: refs=%t activity=%t err=%v", indexed, refs, activity, err)
		}
		slices.Sort(ids)
		query := IssueRecordQuery{Workspace: key, Archived: "all", AllowedTeamIDs: []string{}}
		if hidden, err := f.FormerCycleIssueIDs(ctx, query, "cycle_seed", 1); err != nil || len(hidden) != 0 {
			t.Fatalf("hidden ids %v: %v", hidden, err)
		}
		query.AllowedTeamIDs = nil
		if limited, err := f.FormerCycleIssueIDs(ctx, query, "cycle_seed", 1); err != nil || len(limited) != 1 || !slices.Contains(ids, limited[0]) {
			t.Fatalf("limited ids %v: %v", limited, err)
		}
		return ids
	}
	ids := read(true)
	if _, err := f.db.ExecContext(ctx, "DELETE FROM issue_activity_cycles_migrations WHERE workspace_key=?", key); err != nil {
		t.Fatal(err)
	}
	if fallback := read(false); len(ids) != 3 || !slices.Equal(ids, fallback) {
		t.Fatalf("seeded cycle history: indexed %v, fallback %v", ids, fallback)
	}
}

func TestCycleHistoryKeyReuse(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "rename workspace")
	key := f.data.Workspace.URLKey
	moved := f.data.Workspace
	moved.URLKey += "-moved"
	if _, err := f.UpdateWorkspace(ctx, key, moved); err != nil {
		t.Fatal(err)
	}
	defer f.DeleteWorkspace(ctx, moved.URLKey)
	if !f.contentActivityCyclesReady(ctx, moved.URLKey) {
		t.Fatal("cycle marker did not follow the address change")
	}
	// A late activity under the former address has no index entry.
	row, err := contentRecordRowFor(key, "activity", "issue_late", domain.ActivityEvent{
		ID: "activity_late", Type: "issue.updated", CreatedAt: time.Now().UTC(), Actor: f.data.Viewer,
		Metadata: domain.ActivityMetadata{"cycleBefore": "cycle_late"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, contentRecordUpsertPrefix+contentRecordTuple, row.args()...); err != nil {
		t.Fatal(err)
	}
	// A duplicate keeps the destination activity and its references.
	for address, cycle := range map[string]string{key: "previous", moved.URLKey: "current"} {
		duplicate, err := contentRecordRowFor(address, "activity", "issue_current", domain.ActivityEvent{
			ID: "activity_current", Type: "issue.updated", CreatedAt: time.Now().UTC(), Actor: f.data.Viewer,
			Metadata: domain.ActivityMetadata{"cycle": cycle},
		})
		if err != nil {
			t.Fatal(err)
		}
		tx := beginFenceTx(t, f.SQLiteStore)
		if err := writeContentRecordRows(ctx, tx, []contentRecordRow{duplicate}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	plans, err := f.workspaceKeyMovePlan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.adoptWorkspaceKey(ctx, moved.ID, key, plans); err != nil {
		t.Fatal(err)
	}
	if !f.contentActivityCyclesReady(ctx, moved.URLKey) {
		t.Fatal("adopted activity should be indexed before commit")
	}
	if ids, err := f.CycleHistoryIssueIDs(ctx, moved.URLKey, "cycle_late"); err != nil || !slices.Equal(ids, []string{"issue_late"}) {
		t.Fatalf("adopted history: %v, %v", ids, err)
	}
	for cycle, want := range map[string][]string{"previous": nil, "current": {"issue_current"}} {
		if ids, err := f.CycleHistoryIssueIDs(ctx, moved.URLKey, cycle); err != nil || !slices.Equal(ids, want) {
			t.Fatalf("history for %s: %v, %v", cycle, ids, err)
		}
	}
	for _, step := range []string{"rename", "purge"} {
		if countWhere(t, f.SQLiteStore, "issue_activity_cycles_migrations", "workspace_key", key) != 0 {
			t.Fatalf("marker left after %s", step)
		}
		if _, err := f.CreateWorkspace(ctx, "Replacement", key, "us"); err != nil {
			t.Fatal(err)
		}
		if !f.contentActivityCyclesReady(ctx, key) {
			t.Fatalf("replacement missing marker after %s", step)
		}
		if ids, err := f.CycleHistoryIssueIDs(ctx, key, "cycle_late"); err != nil || len(ids) != 0 {
			t.Fatalf("replacement history after %s: %v, %v", step, ids, err)
		}
		if step == "rename" {
			if err := f.DeleteWorkspace(ctx, key); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestCycleHistoryAdoptionFallback(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "rename workspace")
	old, current := idgen.New("former-"), f.data.Workspace.URLKey
	row := contentRecordRow{workspace: old, kind: "activity", resource: "issue_late", id: "late",
		raw: []byte(`{"id":"late","createdAt":"unknown","metadata":{"cycle":"cycle_late"}}`)}
	if _, err := f.db.ExecContext(ctx, contentRecordUpsertPrefix+contentRecordTuple, row.args()...); err != nil {
		t.Fatal(err)
	}
	if _, err := f.adoptWorkspaceRows(ctx, f.data.Workspace.ID, old, current, nil); err != nil {
		t.Fatal(err)
	}
	if f.contentActivityCyclesReady(ctx, current) {
		t.Fatal("undecodable activity needs the history fallback")
	}
	if ids, err := f.CycleHistoryIssueIDs(ctx, current, "cycle_late"); err != nil || !slices.Equal(ids, []string{"issue_late"}) {
		t.Fatalf("fallback after adoption: %v, %v", ids, err)
	}
	// The fixture's cleanup loads the whole workspace.
	if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND id='late'", current); err != nil {
		t.Fatal(err)
	}
}

func TestCycleHistoryBackfillSkipsMissingMarker(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	first, last := f.data.Workspace.URLKey, idgen.New("zz-cycles-")
	if _, err := f.CreateWorkspace(ctx, "Later", last, "us"); err != nil {
		t.Fatal(err)
	}
	defer f.DeleteWorkspace(ctx, last)
	// The pass still has the previous key in its workspace list.
	if _, err := f.db.ExecContext(ctx, "DELETE FROM issue_activity_cycles_migrations WHERE workspace_key=?", first); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE issue_activity_cycles_migrations SET complete=0 WHERE workspace_key=?", last); err != nil {
		t.Fatal(err)
	}
	if err := f.backfillContentActivityCycles(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.contentActivityCyclesReady(ctx, last) || countWhere(t, f.SQLiteStore, "issue_activity_cycles_migrations", "workspace_key", first) != 0 {
		t.Fatal("expected only the remaining workspace to complete")
	}
}

func TestCycleHistoryConcurrentCreation(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	key := idgen.New("cycles-")
	defer f.DeleteWorkspace(ctx, key)
	var winner domain.Bootstrap
	_, err = peer.CreateWorkspaceWith(ctx, "Second", key, "us", func(*domain.Bootstrap) error {
		// Another server commits after the key check, without a cycle marker.
		var err error
		winner, err = f.CreateWorkspace(ctx, "First", key, "us")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(ctx, "DELETE FROM issue_activity_cycles_migrations WHERE workspace_key=?", key); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	if err == nil || winner.Workspace.ID == "" {
		t.Fatalf("expected the competing creation to fail after the first commit: %v", err)
	}
	if id, err := f.WorkspaceIDForKey(ctx, key); err != nil || id != winner.Workspace.ID || f.contentActivityCyclesReady(ctx, key) {
		t.Fatalf("expected original workspace without a marker, got %q, %v", id, err)
	}
}

// TestIssueActivityCycleReferences covers the activity-to-cycle index the
// cycle graph reads instead of scanning every activity row.
func TestIssueActivityCycleReferences(t *testing.T) {
	ctx := context.Background()
	repository, workspace := perfWorkspace(t)
	key := workspace.Workspace.URLKey
	now := time.Now().UTC()
	event := domain.ActivityEvent{
		ID: "activity_cycle_ref", Type: "issue.updated", CreatedAt: now, Actor: workspace.Viewer,
		Metadata: map[string]string{"cycle": "cycle_new", "cycleBefore": "cycle_old"},
	}
	row, err := contentRecordRowFor(key, "activity", "issue_perf_001", event)
	if err != nil {
		t.Fatal(err)
	}
	if len(row.cycleRefs) != 2 {
		t.Fatalf("cycle refs: %#v", row.cycleRefs)
	}
	tx, err := repository.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeContentRecordRows(ctx, tx, []contentRecordRow{row}); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, cycle := range []string{"cycle_new", "cycle_old"} {
		ids, err := repository.CycleHistoryIssueIDs(ctx, key, cycle)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 || ids[0] != "issue_perf_001" {
			t.Fatalf("cycle %s ids: %#v", cycle, ids)
		}
	}
}

// TestActivityCycleBackfillIndexesExistingRows covers the one-time migration
// for activities written before the side table existed.
func TestActivityCycleBackfillIndexesExistingRows(t *testing.T) {
	ctx := context.Background()
	repository, workspace := perfWorkspace(t)
	key := workspace.Workspace.URLKey
	now := time.Now().UTC()
	event := domain.ActivityEvent{
		ID: "activity_backfill", Type: "issue.updated", CreatedAt: now, Actor: workspace.Viewer,
		Metadata: map[string]string{"initialCycle": "cycle_initial"},
	}
	raw, _ := json.Marshal(event)
	if _, err := repository.db.ExecContext(ctx, `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data,owner_id,parent_id,status,next_attempt_at,record_version) VALUES(?,?,?,?,?,?,?,?,?,?,1)`,
		key, "activity", "issue_perf_002", event.ID, now.Format(time.RFC3339Nano), raw, "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.db.ExecContext(ctx, `UPDATE issue_activity_cycles_migrations SET complete=0 WHERE workspace_key=?`, key); err != nil {
		t.Fatal(err)
	}
	// Before the backfill reaches the workspace the read falls back to the
	// activity JSON and still answers.
	fallback, err := repository.CycleHistoryIssueIDs(ctx, key, "cycle_initial")
	if err != nil {
		t.Fatal(err)
	}
	if len(fallback) != 1 || fallback[0] != "issue_perf_002" {
		t.Fatalf("fallback ids: %#v", fallback)
	}
	if err := repository.migrateContentActivityCycles(ctx); err != nil {
		t.Fatal(err)
	}
	ids, err := repository.CycleHistoryIssueIDs(ctx, key, "cycle_initial")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "issue_perf_002" {
		t.Fatalf("backfilled ids: %#v", ids)
	}
}
