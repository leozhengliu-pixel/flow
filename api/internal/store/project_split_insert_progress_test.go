package store

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// The peer misses both project creation and the subsequent worker publication.
// It must obtain the final progress singleton, not the first (empty) image.
func TestProjectSplitInsertProgressChain(t *testing.T) {
	f, writer, peer, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	base, reason := peer.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	id := "created-with-progress"
	if err := pointProjectCreate(ContextWithActor(ctx, f.data.Viewer), writer, ws, id, nil); err != nil {
		t.Fatal(err)
	}
	team, state := f.data.Teams[0], f.data.States[0]
	input := domain.IssueCreateInput{TeamID: team.ID, Title: "Progress probe", ProjectID: &id}
	create := WithIssueRecordMutations(ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer))
	err := writer.MutateWorkspaceWithAggregate(create, ws, "issue.created", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		issue := domain.Issue{ID: "probe-issue", Identifier: "PROBE-1", Number: data.NextIssueNumber,
			Title: input.Title, Version: 1, Team: team, State: state, Creator: data.Viewer,
			Project: &domain.ProjectSummary{ID: id, Name: id}, CreatedAt: now, UpdatedAt: now}
		data.Issues = append(data.Issues, issue)
		return issue.ID, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	job := claimProjectProgressFixture(t, writer, ws)
	if job.IDs[0] != id {
		t.Fatalf("unexpected progress target %v", job.IDs)
	}
	if err := writer.RunProjectProgressJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	want := expandedProgressFixture(t, f, id)
	h := want.IssueCountHistory
	if len(h) == 0 || h[len(h)-1].Value != 1 {
		t.Fatalf("missing worker update: %v", h)
	}

	prepared, err := peer.prepareColdPublication(ctx, base)
	if err != nil || prepared == nil {
		t.Fatalf("cannot derive the insert followed by progress: %v", err)
	}
	plan := prepared.plan
	prepared.close()
	if !plan.patch["projects"] || plan.rebuild["projects"] || !slices.Equal(plan.keys["projects"], []string{id}) {
		t.Fatalf("expected one patch for the final project, got %+v", plan)
	}
	var trace WorkspaceReloadTrace
	if err := peer.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), ws); err != nil || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
		t.Fatalf("peer progress: %+v %v", trace, err)
	}
	coldIncrementalAssertExact(t, f, peer, ws, "insert followed by progress")
	// The facade omits histories. Compare the retained source with a full
	// recovery and the five progress series with an independent expansion.
	read := func(view *SQLiteStore) []domain.Project {
		t.Helper()
		source, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Release()
		data, err := source.Select(ctx, MetadataRecordScope{Fields: []string{"projects"}}, 2<<20)
		if err != nil {
			t.Fatal(err)
		}
		return data.Projects
	}
	got := read(peer)
	if !reflect.DeepEqual(got, read(coldIncrementalReloadedView(t, f, ws))) {
		t.Fatal("installed projects differ from full recovery")
	}
	pos := slices.IndexFunc(got, func(p domain.Project) bool { return p.ID == id })
	if pos < 0 || !sameSplitProgress(&got[pos], &want) {
		t.Fatal("installed progress differs from the expanded SQL row")
	}
}

func TestProjectSplitInsertProgressChainProof(t *testing.T) {
	key, progress := RecordKey{"projects", "new"}, projectSplitProgressKey("new")
	initial := func(t *testing.T) projectChangeProof {
		t.Helper()
		p := projectChangeProof{before: &coldPublishState{projectPhase: projectSplitComplete}, latest: make(map[RecordKey]int64)}
		if !p.accept(CommittedChange{Records: []RecordDelta{{Key: key, Version: "1"}, {Key: progress, Version: "1"}}}) {
			t.Fatal("rejected valid first versions")
		}
		return p
	}
	parent := RecordDelta{Key: key, Version: "2"}
	child := RecordDelta{Key: progress, Version: "2"}
	p := initial(t)
	if !p.accept(CommittedChange{Records: []RecordDelta{child, parent}}) ||
		!p.accept(CommittedChange{Records: []RecordDelta{{Key: key, Version: "3"}, {Key: progress, Version: "3"}}}) ||
		p.latest[key] != 3 || p.latest[progress] != 3 {
		t.Fatalf("expected paired versions through 3, got %v", p.latest)
	}
	for name, deltas := range map[string][]RecordDelta{
		"parent only":              {parent},
		"progress only":            {child},
		"duplicate":                {parent, child, child},
		"missing parent version":   {{Key: key, Version: "3"}, child},
		"missing progress version": {parent, {Key: progress, Version: "3"}},
		"paired jump":              {{Key: key, Version: "3"}, {Key: progress, Version: "3"}},
		"parent deleted":           {{Key: key, Version: "2", Deleted: true}, child},
		"progress deleted":         {parent, {Key: progress, Version: "2", Deleted: true}},
		"other progress":           {parent, {Key: projectSplitProgressKey("other"), Version: "2"}},
		"added comment":            {parent, child, {Key: RecordKey{projectCommentKind, `["new","c"]`}, Version: "1"}},
		"added milestone":          {parent, child, {Key: projectMilestoneKey("new", "m"), Version: "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			proof := initial(t)
			if proof.accept(CommittedChange{Records: deltas}) {
				t.Fatal("accepted incomplete or unrelated project history")
			}
		})
	}
}
