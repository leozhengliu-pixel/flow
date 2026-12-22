package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func incrementalSplitProject(t *testing.T, f scaleFixture, phase int) domain.Project {
	t.Helper()
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	var out bytes.Buffer
	if err := owner.writeExpandedProject(t.Context(), tx, f.data.Workspace.URLKey, summaryProjectID, phase, &out); err != nil {
		t.Fatal(err)
	}
	var project domain.Project
	if err := json.Unmarshal(out.Bytes(), &project); err != nil {
		t.Fatal(err)
	}
	return project
}

func writeIncrementalSplitProject(t *testing.T, f scaleFixture, p domain.Project) {
	t.Helper()
	tx := projectSplitTx(t, f)
	if err := writeMetadataRecordRow(t.Context(), tx, f.data.Workspace.URLKey, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestProjectSplitIncrementalPatch(t *testing.T) {
	f, _, ws := summaryCompactFixture(t)
	ctx := t.Context()
	for _, phase := range []int{projectSplitCompact, projectSplitComplete} {
		if phase == projectSplitComplete {
			pass, err := f.runProjectCompactPass(ctx, ws, f.data.Workspace.ID, 64, time.Millisecond)
			if err != nil || !pass.exhausted {
				t.Fatalf("compact remaining parents: %+v %v", pass, err)
			}
			splitDetailCompactPhase(t, f, phase)
		}
		view := coldIncrementalReloadedView(t, f, ws)
		base, reason := view.captureColdPublishBase(ctx, ws)
		if base == nil {
			t.Fatalf("phase %d, no baseline: %s", phase, reason)
		}
		defer base.release()
		if base.state.projectPhase != phase || !base.exactProjectBase() {
			t.Fatalf("unverified phase %d baseline", phase)
		}
		if prepared, err := view.prepareColdPublication(ctx, base); err != nil || prepared != nil {
			t.Fatalf("phase %d, equal head: %v", phase, err)
		}
		p := incrementalSplitProject(t, f, phase)
		name := "replaced"
		if phase == projectSplitComplete {
			name = "original"
		}
		p.Comments[0].Body = name
		p.DescriptionRevisions[0].Description = name
		p.Milestones[0].Name = name
		p.ProgressHistory[0].Value++
		writeIncrementalSplitProject(t, f, p)
		head := scaleHead(t, f)
		physical := projectCompactData(t, f, p.ID)
		prepared, err := view.prepareColdPublication(ctx, base)
		if err != nil || prepared == nil {
			t.Fatalf("phase %d, cannot derive compact project: %v", phase, err)
		}
		if !prepared.plan.patch["projects"] || prepared.plan.rebuild["projects"] || len(prepared.plan.keys["projects"]) != 1 || prepared.plan.keys["projects"][0] != p.ID {
			prepared.close()
			t.Fatalf("phase %d, expected a single project patch", phase)
		}
		prepared.close()
		if err := view.tryReloadKnownPublication(ctx, ws, true); err != nil {
			t.Fatal(err)
		}
		coldIncrementalAssertExact(t, f, view, ws, "compact child patch")
		// The COLD facade intentionally omits progress. Inspect the exact
		// installed logical source, including all progress history fields.
		source, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		data, err := source.Select(ctx, MetadataRecordScope{Fields: []string{"projects"}}, 2<<20)
		source.Release()
		if err != nil {
			t.Fatal(err)
		}
		var got domain.Project
		for _, project := range data.Projects {
			if project.ID == p.ID {
				got = project
				break
			}
		}
		if got.ID != p.ID || len(got.Comments) != 1 || got.Comments[0].Body != name || len(got.Milestones) != 1 || got.Milestones[0].Name != name ||
			len(got.DescriptionRevisions) != 1 || got.DescriptionRevisions[0].Description != name || len(got.ProgressHistory) != 1 || got.ProgressHistory[0].Value != p.ProgressHistory[0].Value {
			t.Fatalf("phase %d project %q: comments=%v revisions=%v milestones=%v progress=%v", phase, got.ID, got.Comments, got.DescriptionRevisions, got.Milestones, got.ProgressHistory)
		}
		if scaleHead(t, f) != head || !bytes.Equal(physical, projectCompactData(t, f, p.ID)) || !bytes.Contains(physical, []byte(projectSplitCompactKey)) {
			t.Fatal("derivation changed physical state")
		}
	}
}

func TestProjectSplitIncrementalChildOnly(t *testing.T) {
	f, _, ws := summaryCompactFixture(t)
	ctx := t.Context()
	view := coldIncrementalReloadedView(t, f, ws)
	base, reason := view.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	// An unrelated issue comment may advance peer policy at the same
	// metadata stamp. It must not advance the logical proof's own head.
	checkCurrent := func(want bool) {
		t.Helper()
		state, err := view.WorkspacePeerState(ctx, ws)
		if err != nil || state.Current != want {
			t.Fatalf("Current=%t want %t: %v", state.Current, want, err)
		}
	}
	checkCurrent(true)
	head := scaleHead(t, f)
	other := projectSplitTx(t, f)
	if err := writeContentRecord(ctx, other, ws, "comment", "issue", domain.Comment{ID: "ordinary", Body: "issue comment"}); err != nil {
		t.Fatal(err)
	}
	if err := other.Commit(); err != nil {
		t.Fatal(err)
	}
	id := f.data.Workspace.ID
	page, err := view.ReadCommittedChanges(ctx, id, head, 100, MetadataRecordPageMaxBytes)
	if err != nil || len(page.Transactions) != 1 {
		t.Fatalf("unrelated page: %v", err)
	}
	if applied, err := view.ApplyCommittedPage(ctx, id, page); err != nil || applied != page.Next {
		t.Fatalf("unrelated page refused: %q %v", applied, err)
	}
	checkCurrent(true)
	head = page.Next
	_, appliedBefore, _ := view.residentStamp(ws)
	p := incrementalSplitProject(t, f, projectSplitCompact)
	q := p
	q.Comments = []domain.Comment{{ID: p.Comments[0].ID, Body: "replaced"}}
	tx := projectSplitTx(t, f)
	if err := f.writeProjectChildRows(ctx, tx, ws, &p, &q); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	stamp, err := readMetadataStamp(ctx, f.db, ws)
	if err != nil || stamp != base.state.stamp {
		t.Fatalf("child-only edit unexpectedly advanced metadata: %v", err)
	}
	checkCurrent(false)
	page, err = view.ReadCommittedChanges(ctx, id, head, 100, MetadataRecordPageMaxBytes)
	if err != nil || len(page.Transactions) != 1 {
		t.Fatalf("child-only page: %v", err)
	}
	if applied, err := view.ApplyCommittedPage(ctx, id, page); !errors.Is(err, ErrPeerSnapshotRequired) || applied != "" {
		t.Fatalf("child-only page advanced stale policy: %q %v", applied, err)
	}
	if _, appliedAfter, _ := view.residentStamp(ws); appliedAfter != appliedBefore {
		t.Fatal("failed attempt advanced the policy head")
	}
	reject := func() {
		t.Helper()
		got, err := view.prepareColdPublication(ctx, base)
		if got != nil {
			got.close()
		}
		if got != nil || !errors.Is(err, errColdPublishInexact) {
			t.Fatalf("accepted child without accompanying parent: %v", err)
		}
	}
	reject()
	checkCurrent(false)
	// A subsequent edit of the same parent cannot serve as evidence for
	// the earlier independent child change.
	q.Name += " later"
	writeIncrementalSplitProject(t, f, q)
	reject()
}

func TestProjectSplitIncrementalProof(t *testing.T) {
	parent := RecordDelta{Key: RecordKey{"projects", "a"}, Version: "5"}
	child := RecordDelta{Key: RecordKey{projectCommentKind, `["a","c"]`}, Version: "2"}
	mile := RecordDelta{Key: projectMilestoneKey("a", "m"), Version: "1"}
	proof := func() projectChangeProof {
		return projectChangeProof{before: &coldPublishState{records: map[string]map[string]coldPublishRecord{
			"projects": {"a": {version: 4}, "b": {version: 4}},
		}}, latest: make(map[RecordKey]int64)}
	}
	for _, deltas := range [][]RecordDelta{
		{child},
		{parent, child, child},
		{parent, {Key: RecordKey{projectCommentKind, `["b","c"]`}, Version: "1"}},
		{parent, {Key: projectMilestoneKey("b", "m"), Version: "1"}},
		{parent, {Key: RecordKey{projectCommentKind, `["a","c","other"]`}, Version: "1"}},
		{parent, {Key: child.Key, Version: "3", Deleted: true}},
		{parent, {Key: mile.Key, Version: "3"}},
		{{Key: parent.Key, Version: "6"}},
		{{Key: parent.Key, Version: "5", Deleted: true}},
	} {
		p := proof()
		if p.accept(CommittedChange{Records: deltas}) {
			t.Fatalf("accepted incomplete change %+v", deltas)
		}
	}
	p := proof()
	if !p.accept(CommittedChange{Records: []RecordDelta{child, mile, parent}}) {
		t.Fatal("rejected complete same-transaction evidence")
	}
	if p.matchesDirectory(p.before, "projects") || p.matchesDirectory(p.before, projectMilestoneField) {
		t.Fatal("accepted missing directory updates")
	}
}

func TestProjectSplitIncrementalWatermark(t *testing.T) {
	f, _, ws := summaryCompactFixture(t)
	ctx := t.Context()
	view := coldIncrementalReloadedView(t, f, ws)
	base, reason := view.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	p := incrementalSplitProject(t, f, projectSplitCompact)
	p.Name += " one"
	writeIncrementalSplitProject(t, f, p)
	prepared, err := view.prepareColdPublication(ctx, base)
	if err != nil || prepared == nil {
		t.Fatalf("no initial patch: %v", err)
	}
	defer prepared.close()
	if err := prepared.checkProjectInstall(ctx, view); err != nil {
		t.Fatal(err)
	}
	p.Name += " two"
	writeIncrementalSplitProject(t, f, p)
	if err := prepared.checkProjectInstall(ctx, view); !errors.Is(err, errResidentReloadRace) {
		t.Fatalf("did not reject superseded publication: %v", err)
	}
	current, err := view.prepareColdPublication(ctx, base)
	if err != nil || current == nil {
		t.Fatalf("two contiguous edits: %v", err)
	}
	current.close()
	for {
		n, err := f.PruneRecordJournal(ctx, f.data.Workspace.ID, time.Now().Add(time.Hour), 0)
		if err != nil {
			t.Fatal(err)
		}
		if n < 128 {
			break
		}
	}
	current, err = view.prepareColdPublication(ctx, base)
	if current != nil {
		current.close()
	}
	if current != nil || !errors.Is(err, errColdPublishInexact) {
		t.Fatalf("accepted a pruned gap: %v", err)
	}
}
