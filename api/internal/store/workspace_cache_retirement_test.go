package store

import (
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestWorkspaceCacheRetirement(t *testing.T) {
	f, view, keep := coldIncrementalFixture(t)
	ctx := t.Context()
	key := idgen.New("retire-")
	create := func() string {
		t.Helper()
		data, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Catalog entry", key, "us")
		if err != nil {
			t.Fatal(err)
		}
		return data.Workspace.ID
	}
	old := create()
	defer func() {
		if f.HasWorkspace(key) {
			if err := f.DeleteWorkspace(ctx, key); err != nil {
				t.Error(err)
			}
		}
	}()
	reload := func() {
		t.Helper()
		if err := view.ReloadAllWorkspaces(ctx); err != nil {
			t.Fatal(err)
		}
	}
	reload()
	builds := &view.metadataResidency.residentBuilds
	now := time.Now()
	seed := func(ws string) {
		view.chatSnapshotFlags.Store(ws, true)
		view.issueGroupCounts.put(issueGroupCountKey(IssueRecordQuery{Workspace: ws}, 1), ws, nil, now)
		builds.recordVerdict(residentImageBudgetKey{workspace: ws, bootstrap: true}, 1, 2, nil)
	}
	check := func(ws string, want bool) {
		t.Helper()
		_, chat := view.chatSnapshotFlags.Load(ws)
		_, counts := view.issueGroupCounts.get(issueGroupCountKey(IssueRecordQuery{Workspace: ws}, 1), now)
		builds.mu.Lock()
		_, verdict := builds.verdicts[residentImageBudgetKey{workspace: ws, bootstrap: true}]
		builds.mu.Unlock()
		if chat != want || counts != want || verdict != want {
			t.Errorf("workspace %s retained chat=%t counts=%t verdict=%t, want %t", ws, chat, counts, verdict, want)
		}
	}
	seed(keep)
	for _, replace := range []bool{true, false} {
		seed(key)
		check(key, true)
		if err := f.DeleteWorkspace(ctx, key); err != nil {
			t.Fatal(err)
		}
		if replace && create() == old {
			t.Fatal("replacement needs a new identity")
		}
		reload()
		check(key, false)
		check(keep, true)
	}
	seed(keep)
	view.dropResidentWorkspace(keep)
	check(keep, false)
}
