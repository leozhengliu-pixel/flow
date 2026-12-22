package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// Commit another project before each install. A real writer must still
// refuse after two races, but the next writer should only read the tail.
func TestProjectSplitWriterPrefix(t *testing.T) {
	f, peer, view, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	key := coldLabelCacheKey{view.metadataResidency, ws}
	old, ok := knownColdPublication(key)
	if !ok {
		t.Fatal("missing initial directory")
	}
	defer old.source.Release()
	initial, applied, ok := view.residentStamp(ws)
	if !ok {
		t.Fatal("missing initial policy")
	}
	edit := func(id string) {
		t.Helper()
		if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), peer, ws, id, "link-"+id, nil); err != nil {
			t.Fatal(err)
		}
	}
	ids := []string{"ci-project-05", "ci-project-08", "ci-project-09"}
	edit(ids[0])
	var prepared copyStamp
	var head int64
	var builds int
	hook := func() {
		var err error
		prepared, head, _, err = view.readResidentPublicationStamp(ctx, ws, f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		builds++
		if builds >= len(ids) {
			t.Fatal("writer exceeded its attempt limit")
		}
		edit(ids[builds])
	}
	oldHook := residentReloadBeforeInstall.Swap(&hook)
	defer residentReloadBeforeInstall.Store(oldHook)
	var bodies []string
	var checks int
	observe := WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		if strings.HasPrefix(query, "SELECT p.workspace_key,p.field,p.record_key,s.phase") {
			bodies = append(bodies, args[1].(string))
		}
		if strings.HasPrefix(query, "SELECT "+metadataStampColumns+",COALESCE((SELECT MAX(head)") {
			checks++
		}
	})
	var trace WorkspaceReloadTrace
	err := view.RefreshInstalledMetadataSource(WithWorkspaceReloadTrace(observe, &trace), ws)
	residentReloadBeforeInstall.Store(oldHook)
	if !errors.Is(err, errResidentReloadRace) || !errors.Is(err, ErrConcurrentWrite) ||
		trace.DeltaRaces != 2 || trace.DeltaAttempts != 2 || trace.FullAttempts != 0 || builds != 2 || checks != 2 {
		t.Fatalf("builds=%d checks=%d trace=%+v err=%v", builds, checks, trace, err)
	}
	if !slices.Equal(bodies, ids[:2]) {
		t.Errorf("writer expanded projects %v, want %v", bodies, ids[:2])
	}
	if now, pos, ok := view.residentStamp(ws); !ok || initial != now || applied != pos {
		t.Fatal("rejected candidate advanced the installed policy")
	}
	current, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	saved, ok := knownColdPublication(key)
	if !ok {
		t.Fatal("lost directory")
	}
	defer saved.source.Release()
	if !saved.buildOnly || saved.state.stamp != prepared || saved.state.journal == nil || saved.state.journal.head != head ||
		saved.source.Stamp() != prepared || current != old.source || current == saved.source {
		t.Fatal("writer failed to retain a private, exact historical snapshot")
	}
	if state, err := view.WorkspacePeerState(ctx, ws); err != nil || state.Current {
		t.Fatalf("rejected writer appeared current: %+v err=%v", state, err)
	}
	var retry WorkspaceReloadTrace
	err = view.RefreshInstalledMetadataSource(WithWorkspaceReloadTrace(observe, &retry), ws)
	if err != nil || retry.DeltaAttempts != 1 || retry.FullAttempts != 0 || checks != 3 || !slices.Equal(bodies, ids) {
		t.Fatalf("second writer expanded %v checks=%d trace=%+v err=%v", bodies, checks, retry, err)
	}
	coldIncrementalAssertExact(t, f, view, ws, "successful writer after two install races")
}

// Fail one condition at a time after the writer has prepared a valid
// candidate. Use one attempt so the next attempt cannot mask a bad swap.
func TestProjectSplitWriterPrefixRejection(t *testing.T) {
	f, peer, _, ws := completeProjectInsertFixture(t)
	for _, mode := range []string{"cancel", "generation", "coverage", "evict", "local", "scoped", "nonblocking", "borrowed"} {
		t.Run(mode, func(t *testing.T) {
			view := coldIncrementalReloadedView(t, f, ws)
			key := coldLabelCacheKey{view.metadataResidency, ws}
			old, ok := knownColdPublication(key)
			if !ok {
				t.Fatal("missing initial directory")
			}
			defer old.source.Release()
			edit := func(s string) {
				t.Helper()
				if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), peer, ws, mode+s, nil); err != nil {
					t.Fatal(err)
				}
			}
			edit(" prepared")
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(t.Context(), query, args...); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := errResidentReloadRace
			switch mode {
			case "nonblocking":
				ctx = context.WithValue(ctx, refreshWithoutWaitKey{}, true)
			case "borrowed":
				ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{})
			case "scoped":
				ctx = WithMetadataRecords(ctx, MetadataRecordScope{Fields: []string{"teams"}})
			case "coverage":
				want = ErrRecordJournalCoverage
				defer exec("DELETE FROM record_journal_coverage WHERE workspace_key=?", ws)
			case "generation":
				defer exec("UPDATE record_journal_mode SET generation=? WHERE id=1", old.state.generation)
			case "cancel":
				want = context.Canceled
			}
			ready := false
			hook := func() {
				residentReloadBeforeInstall.Store(nil)
				edit(" newer")
				switch mode {
				case "cancel":
					cancel()
				case "generation":
					exec("UPDATE record_journal_mode SET generation=? WHERE id=1", "rjg-writer-reset")
				case "coverage":
					exec("INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", ws)
				case "evict":
					forgetColdPublications(key.residency, ws)
				}
				ready = true
			}
			oldHook := residentReloadBeforeInstall.Swap(&hook)
			defer residentReloadBeforeInstall.Store(oldHook)
			var changed bool
			if mode == "local" {
				ctx = WithSQLStatementObserver(ctx, func(q string) {
					if ready && strings.HasPrefix(q, "SELECT "+metadataStampColumns+",COALESCE((SELECT MAX(head)") {
						// Simulate an independent local swap during the probe.
						r := key.residency
						r.mu.Lock()
						r.applied[ws]++
						r.mu.Unlock()
						changed = true
					}
				})
			}
			err := view.prepareAndInstallKnown(ctx, ws, false, true)
			if !ready || !errors.Is(err, want) || (mode == "local" && !changed) {
				t.Fatalf("ready=%t changed=%t err=%v want=%v", ready, changed, err, want)
			}
			next, found := knownColdPublication(key)
			if found {
				defer next.source.Release()
			}
			if mode == "evict" && found || mode != "evict" && (!found || next != old) {
				t.Fatal("writer prefix changed without all preconditions")
			}
		})
	}
}

// A fenced resource write can install one project even when a different
// project changed on another replica. The local image is useful for another
// patch but cannot certify either the writer's base or the recovered result.
func TestProjectSplitWriterPrefixBehind(t *testing.T) {
	f, peer, view, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	key := coldLabelCacheKey{view.metadataResidency, ws}
	old, ok := knownColdPublication(key)
	if !ok {
		t.Fatal("missing initial directory")
	}
	defer old.source.Release()
	ids := []string{"ci-project-05", "ci-project-08", "ci-project-09", "ci-project-10"}
	edit := func(s *SQLiteStore, n int) {
		t.Helper()
		if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), s, ws, ids[n], "link-"+ids[n], nil); err != nil {
			t.Fatal(err)
		}
	}
	edit(peer, 0)
	edit(view, 1)
	local, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer local.Release()
	before, applied, ok := view.residentStamp(ws)
	if !ok || local == old.source || !local.behind.Load() || local.Stamp().revision >= 0 || old.source.behind.Load() {
		t.Fatal("expected a real partial local publication and an independent exact directory")
	}
	var builds int
	hook := func() {
		if builds >= 2 {
			t.Fatal("writer exceeded its attempt limit")
		}
		edit(peer, 2+builds)
		builds++
	}
	oldHook := residentReloadBeforeInstall.Swap(&hook)
	defer residentReloadBeforeInstall.Store(oldHook)
	var bodies []string
	observe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.HasPrefix(q, "SELECT p.workspace_key,p.field,p.record_key,s.phase") {
			bodies = append(bodies, args[1].(string))
		}
	})
	err = view.RefreshInstalledMetadataSource(observe, ws)
	residentReloadBeforeInstall.Store(oldHook)
	if !errors.Is(err, errResidentReloadRace) || builds != 2 || !slices.Equal(bodies, ids[:3]) {
		t.Fatalf("builds=%d expansions=%v err=%v", builds, bodies, err)
	}
	current, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	if now, pos, ok := view.residentStamp(ws); !ok || now != before || pos != applied || current != local || !current.behind.Load() {
		t.Fatal("private directory altered the partial installation")
	}
	if state, err := view.WorkspacePeerState(ctx, ws); err != nil || state.Current {
		t.Fatalf("partial installation appeared current: %+v err=%v", state, err)
	}
	if err := view.RefreshInstalledMetadataSource(observe, ws); err != nil || !slices.Equal(bodies, ids) {
		t.Fatalf("expansions=%v err=%v", bodies, err)
	}
	coldIncrementalAssertExact(t, f, view, ws, "writer after an incomplete local publication")
}
