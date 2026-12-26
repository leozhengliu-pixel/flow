package store

import (
	"fmt"
	"strings"
	"testing"
)

func TestWorkspaceReloadPrefixProgress(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	peer := coldIncrementalReloadedView(t, f, ws)
	initial, head, _ := view.residentStamp(ws)
	edit := func(i int) {
		t.Helper()
		if err := pointProjectAdd(ContextWithActor(t.Context(), f.data.Viewer), peer, ws, fmt.Sprintf("ci-project-%02d", i), fmt.Sprintf("r-%d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	edit(0)
	var scans, locked, bodies, builds int
	var last copyStamp
	previous, err := view.retainMetadataLogicalSource(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer previous.Release()
	hook := func() {
		var err error
		last, err = readMetadataStamp(t.Context(), view.db, ws)
		if err != nil {
			t.Fatal(err)
		}
		builds++
		edit(builds)
	}
	residentReloadBeforeInstall.Store(&hook)
	defer residentReloadBeforeInstall.Store(nil)
	ctx := WithSQLStatementArgsObserverForTesting(WithPeerInstall(t.Context()), func(query string, args []any) {
		if strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") && strings.HasSuffix(query, "WHERE r.workspace_key=?") {
			scans++
			if !view.writeMu.TryLock() {
				locked++
			} else {
				view.writeMu.Unlock()
			}
		}
		if len(args) == 4 && args[1] == ws && args[2] == "projects" && strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?") {
			bodies++
		}
	})
	for round := 1; round <= 2; round++ {
		if round == 2 {
			view.markSaveUnpublished(ws, f.data.Workspace.ID, false)
		}
		var trace WorkspaceReloadTrace
		err := view.ReloadWorkspace(WithWorkspaceReloadTrace(ctx, &trace), ws)
		t.Logf("round=%d builds=%d scans=%d locked=%d bodies=%d trace=%+v err=%v", round, builds, scans, locked, bodies, trace, err)
		if err != nil || trace.DeltaRaces != 2 || trace.DeltaAttempts != 3 || trace.FullAttempts != 0 || locked != 0 || builds != round*3 || scans != builds || bodies != builds {
			t.Fatal("repeated work or unverified install")
		}
		known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
		if !ok {
			t.Fatal("missing build base")
		}
		defer known.source.Release()
		if known.buildOnly || known.state.stamp != last || known.source.Stamp() != last {
			t.Fatal("the last build was not kept at the version it read")
		}
		state, err := view.WorkspacePeerState(t.Context(), ws)
		if err != nil || state.Current {
			t.Fatalf("an older build marked current: %+v err=%v", state, err)
		}
		source, err := view.retainMetadataLogicalSource(t.Context(), ws)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Release()
		if source == previous || source != known.source {
			t.Fatal("the last build is not installed")
		}
		if now, applied, ok := view.residentStamp(ws); !ok || now != last || !metadataStampPrecedes(initial, now) || applied <= head {
			t.Fatalf("installed %+v at %d after %+v at %d", now, applied, initial, head)
		} else {
			previous, initial, head = source, now, applied
		}
	}
	residentReloadBeforeInstall.Store(nil)
	if !view.WorkspaceUnpublished(ws) {
		t.Fatal("older prefix cleared the key mark")
	}
	if err := view.ReloadWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if scans != 7 || bodies != 7 || locked != 0 {
		t.Fatalf("scans=%d bodies=%d locked=%d", scans, bodies, locked)
	}
	coldIncrementalAssertExact(t, f, view, ws, "after sustained races")
}

// A concurrent eviction must also invalidate a pending replacement of the
// build base. In particular, an old builder cannot resurrect an evicted key.
func TestWorkspaceReloadPrefixEviction(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	peer := coldIncrementalReloadedView(t, f, ws)
	edit := func(summary string) {
		t.Helper()
		if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), peer, ws, summary, nil); err != nil {
			t.Fatal(err)
		}
	}
	edit("pending")
	key := coldLabelCacheKey{view.metadataResidency, ws}
	var builds int
	hook := func() {
		builds++
		if builds == 1 {
			edit("new commit")
			forgetColdPublications(view.metadataResidency, ws)
			return
		}
		if unexpected, ok := knownColdPublication(key); ok {
			unexpected.source.Release()
			t.Fatal("eviction undone by stale builder")
		}
	}
	residentReloadBeforeInstall.Store(&hook)
	defer residentReloadBeforeInstall.Store(nil)
	var trace WorkspaceReloadTrace
	if err := view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(t.Context()), &trace), ws); err != nil {
		t.Fatal(err)
	}
	residentReloadBeforeInstall.Store(nil)
	if builds != 2 || trace.DeltaAttempts != 1 || trace.DeltaRaces != 1 || trace.FullAttempts != 1 || trace.LockedReload != 0 {
		t.Fatalf("builds=%d trace=%+v", builds, trace)
	}
	coldIncrementalAssertExact(t, f, view, ws, "evicted prefix")
}
