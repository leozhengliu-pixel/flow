package store

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func completeProjectInsertFixture(t *testing.T) (scaleFixture, *SQLiteStore, *SQLiteStore, string) {
	t.Helper()
	f, _, ws := summaryCompactFixture(t)
	pass, err := f.runProjectCompactPass(t.Context(), ws, f.data.Workspace.ID, 64, time.Millisecond)
	if err != nil || !pass.exhausted {
		t.Fatalf("compact remaining parents: %+v %v", pass, err)
	}
	splitDetailCompactPhase(t, f, projectSplitComplete)
	return f, coldIncrementalReloadedView(t, f, ws), coldIncrementalReloadedView(t, f, ws), ws
}

func TestProjectSplitIncrementalInsert(t *testing.T) {
	f, writer, peer, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	base, reason := peer.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	const id = "created-peer-project"
	if err := pointProjectCreate(ContextWithActor(ctx, f.data.Viewer), writer, ws, id, nil); err != nil {
		t.Fatal(err)
	}
	prepared, err := peer.prepareColdPublication(ctx, base)
	if err != nil || prepared == nil {
		t.Fatalf("cannot derive newly created compact project: %v", err)
	}
	plan := prepared.plan
	prepared.close()
	if !plan.patch["projects"] || plan.rebuild["projects"] || len(plan.keys["projects"]) != 1 || plan.keys["projects"][0] != id {
		t.Fatalf("expected a single project patch, got %+v", plan)
	}
	var trace WorkspaceReloadTrace
	if err := peer.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), ws); err != nil || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
		t.Fatalf("peer insert: %+v %v", trace, err)
	}
	got := coldIncrementalAssertExact(t, f, peer, ws, "new compact project")
	if len(got.Projects) == 0 || got.Projects[0].ID != id {
		t.Fatalf("missing new project at first position")
	}
}

func TestProjectSplitIncrementalInsertProof(t *testing.T) {
	makeProof := func(phase int) projectChangeProof {
		return projectChangeProof{before: &coldPublishState{projectPhase: phase,
			records: map[string]map[string]coldPublishRecord{"projects": {"old": {version: 3}}}},
			latest: make(map[RecordKey]int64)}
	}
	parent := RecordDelta{Key: RecordKey{"projects", "new"}, Version: "1"}
	progress := RecordDelta{Key: projectSplitProgressKey("new"), Version: "1"}
	for name, records := range map[string][]RecordDelta{
		"missing progress":   {parent},
		"orphan progress":    {progress},
		"duplicate progress": {progress, parent, progress},
		"recreated":          {{Key: parent.Key, Version: "3"}, progress},
		"stale progress":     {parent, {Key: progress.Key, Version: "2"}},
		"deleted progress":   {parent, {Key: progress.Key, Version: "1", Deleted: true}},
		"other owner":        {parent, {Key: projectSplitProgressKey("old"), Version: "1"}},
		"moved comment":      {parent, progress, {Key: RecordKey{projectCommentKind, `["new","c"]`}, Version: "1"}},
		"moved milestone":    {parent, progress, {Key: projectMilestoneKey("new", "m"), Version: "1"}},
	} {
		p := makeProof(projectSplitComplete)
		if p.accept(CommittedChange{Records: records}) {
			t.Errorf("accepted %s", name)
		}
	}
	create := CommittedChange{Records: []RecordDelta{progress, parent}}
	mixed := makeProof(projectSplitCompact)
	if mixed.accept(create) {
		t.Fatal("accepted an insert before completion")
	}
	p := makeProof(projectSplitComplete)
	if !p.accept(create) || p.matchesDirectory(p.before, "projects") {
		t.Fatal("expected a valid transaction requiring a new directory entry")
	}
	if p.accept(CommittedChange{Records: []RecordDelta{{Key: parent.Key, Version: "2"}}}) {
		t.Fatal("accepted later edit as a simple insert")
	}
}

func TestProjectSplitIncrementalInsertLabels(t *testing.T) {
	f, _, peer, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	count := func(data domain.Bootstrap) int {
		t.Helper()
		for _, l := range data.Labels {
			if l.ID == "ci-label-2" {
				return l.IssueCount
			}
		}
		t.Fatal("missing label")
		return 0
	}
	before := count(scaleColdTeamNative(t, peer, ws))
	// Two inserts at the same collection order in reverse ID order.
	f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) { tx.sequencing = nil }})
	defer f.db.commitHooks.Store(nil)
	tx := projectSplitTx(t, f)
	for _, id := range []string{"new-b", "new-a"} {
		record := splitWriteRecord(t, domain.Project{ID: id, Name: id, LabelIDs: []string{"ci-label-2"}})
		record.order = -1000
		if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", id}, record, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.db.commitHooks.Store(nil)
	if f.dialect != "sqlite" {
		var early WorkspaceReloadTrace
		if err := peer.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &early), ws); !errors.Is(err, errResidentReloadRace) || early.DeltaAttempts != 3 || early.DeltaRaces != 3 || early.FullAttempts != 0 {
			t.Fatalf("unsettled insert: %+v %v", early, err)
		}
		if err := f.db.sequenceWorkspaceEvents(ctx, f.data.Workspace.ID, nil); err != nil {
			t.Fatal(err)
		}
	}
	var trace WorkspaceReloadTrace
	if err := peer.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), ws); err != nil || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
		t.Fatalf("peer insert: %+v %v", trace, err)
	}
	got := coldIncrementalAssertExact(t, f, peer, ws, "labelled inserts")
	if len(got.Projects) < 2 || got.Projects[0].ID != "new-a" || got.Projects[1].ID != "new-b" || count(got) != before+2 {
		t.Fatal("new projects out of order or lost label counts")
	}
}

func TestProjectSplitIncrementalInsertRecreated(t *testing.T) {
	f, _, peer, ws := completeProjectInsertFixture(t)
	base, reason := peer.captureColdPublishBase(t.Context(), ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	p := domain.Project{ID: "reused", Name: "first"}
	writeIncrementalSplitProject(t, f, p)
	tx := projectSplitTx(t, f)
	if err := deleteMetadataRecordRow(t.Context(), tx, ws, metadataRecordKey{"projects", p.ID}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	p.Name = "second"
	writeIncrementalSplitProject(t, f, p)
	got, err := peer.prepareColdPublication(t.Context(), base)
	if got != nil {
		got.close()
	}
	if got != nil || !errors.Is(err, errColdPublishInexact) {
		t.Fatalf("accepted delete and recreate: %v", err)
	}
}

// SQLite's content trigger does not log moving just the resource_id.
// Exercise the physical checks independently of the journal evidence.
func TestProjectSplitIncrementalInsertMovedChild(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite content trigger fixture")
	}
	f, _, peer, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	base, reason := peer.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	const id = "new-project"
	writeIncrementalSplitProject(t, f, domain.Project{ID: id, Name: id})
	for _, test := range []struct{ kind, from, to string }{
		{projectCommentKind, summaryProjectID, id},
		{projectProgressKind, id, "absent-project"},
	} {
		t.Run(test.kind, func(t *testing.T) {
			move := func(from, to string) {
				t.Helper()
				result, err := f.db.ExecContext(ctx, `UPDATE workspace_content_records SET resource_id=? WHERE workspace_key=? AND kind=? AND resource_id=?`, to, ws, test.kind, from)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("moved %d rows: %v", n, err)
				}
			}
			move(test.from, test.to)
			defer move(test.to, test.from)
			got, err := peer.prepareColdPublication(ctx, base)
			if got != nil {
				got.close()
			}
			if got != nil || err == nil {
				t.Fatal("accepted moved project child")
			}
		})
	}
	got, err := peer.prepareColdPublication(ctx, base)
	if err != nil || got == nil {
		t.Fatalf("rejected restored project: %v", err)
	}
	got.close()
}

// Omit a child from the journal while preserving a valid compact header
// and matching physical rows. Expansion alone cannot detect this omission.
func TestProjectSplitIncrementalInsertOmittedChild(t *testing.T) {
	f, _, peer, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	base, reason := peer.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	writeIncrementalSplitProject(t, f, domain.Project{
		ID: "has-comment", Name: "with child",
		Comments: []domain.Comment{{ID: "new-comment", Body: "not in journal"}},
	})
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	var raw []byte
	id, seq := f.data.Workspace.ID, base.state.journal.head+1
	if err := tx.QueryRowContext(ctx, "SELECT payload FROM record_journal WHERE workspace_id=? AND seq=?", id, seq).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var change CommittedChange
	if err := json.Unmarshal(raw, &change); err != nil {
		t.Fatal(err)
	}
	n := len(change.Records)
	change.Records = slices.DeleteFunc(change.Records, func(d RecordDelta) bool { return d.Key.Kind == projectCommentKind })
	if len(change.Records) != n-1 {
		t.Fatal("expected one child delta")
	}
	raw, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE record_journal SET payload=? WHERE workspace_id=? AND seq=?", raw, id, seq); err != nil {
		t.Fatal(err)
	}
	stamp, err := readMetadataStamp(ctx, tx, ws)
	if err != nil {
		t.Fatal(err)
	}
	owner := &ResourceRead{store: peer}
	defer owner.Close()
	source, _, _, _, err := peer.deriveColdPublication(ctx, tx, base, stamp, owner)
	if source != nil {
		source.Release()
	}
	if source != nil || !errors.Is(err, errColdPublishInexact) || !strings.Contains(err.Error(), "unreported project children") {
		t.Fatalf("expected omitted child detection after expansion: %v", err)
	}
}
