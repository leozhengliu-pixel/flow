package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSplitBehindHistory(t *testing.T) {
	for _, mode := range []string{"advance", "same", "unbound", "boundary", "pruned", "child", "peer", "ordinary", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			f, writer, view, ws := completeProjectInsertFixture(t)
			ctx := t.Context()
			known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
			if !ok {
				t.Fatal("missing original directory")
			}
			defer known.source.Release()
			key, head, ok := view.residentStamp(ws)
			if !ok || known.state.stamp != key || known.state.journal == nil || known.state.journal.head != head {
				t.Fatal("inconsistent initial boundary")
			}
			if mode != "same" {
				if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), writer, ws, "ci-project-05", "link-ci-project-05", nil); err != nil {
					t.Fatal(err)
				}
			}
			known.source.behind.Store(true)
			switch mode {
			case "unbound":
				known.source.fenceState.Store(nil)
			case "boundary":
				known.source.projectBoundary.Store(nil)
			case "child":
				p := incrementalSplitProject(t, f, projectSplitComplete)
				next := p
				next.Comments = []domain.Comment{{ID: p.Comments[0].ID, Body: "new child"}}
				tx := projectSplitTx(t, f)
				defer tx.Rollback()
				if err := f.writeProjectChildRows(ctx, tx, ws, &p, &next); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			case "pruned":
				if _, err := f.db.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", key.workspaceID); err != nil {
					t.Fatal(err)
				}
			case "replaced":
				hook := func() {
					residentReloadBeforeInstall.Store(nil)
					if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), writer, ws, "ci-project-08", "link-ci-project-08", nil); err != nil {
						t.Fatal(err)
					}
				}
				old := residentReloadBeforeInstall.Swap(&hook)
				defer residentReloadBeforeInstall.Store(old)
			}
			if err := view.checkResidentMutationCopy(ctx, ws); !errors.Is(err, errMutationCopyStale) {
				t.Fatalf("stale source was available to a writer: %v", err)
			}
			var trace WorkspaceReloadTrace
			err := view.prepareAndInstallKnown(WithWorkspaceReloadTrace(ctx, &trace), ws, mode == "peer", mode != "peer" && mode != "ordinary")
			if !known.source.behind.Load() || trace.FullAttempts != 0 || trace.DeltaAttempts != 1 {
				t.Fatalf("changed original source or retried: %+v", trace)
			}
			if mode == "advance" {
				if err != nil {
					t.Fatalf("lost certified historical directory: %v", err)
				}
				coldIncrementalAssertExact(t, f, view, ws, mode)
				return
			}
			want := errColdPublishInexact
			if mode == "replaced" {
				want = errResidentReloadRace
			}
			if !errors.Is(err, want) {
				t.Fatalf("unexpected result: %v, want %v", err, want)
			}
			if current, got, ok := view.residentStamp(ws); !ok || current != key || got != head {
				t.Fatal("advanced rejected state")
			}
		})
	}
}

func TestProjectSplitDetachedWriterHistory(t *testing.T) {
	for _, mode := range []string{"advance", "peer-refresh", "pruned", "raced", "unbound", "peer", "older-sql", "wrong-policy", "other-workspace"} {
		t.Run(mode, func(t *testing.T) { testDetachedWriterHistory(t, mode) })
	}
}

func testDetachedWriterHistory(t *testing.T, mode string) {
	t.Helper()
	f, writer, view, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	key := coldLabelCacheKey{view.metadataResidency, ws}
	original, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Release()
	if handled, err := view.reloadResidentWorkspaceOptimistic(ctx, ws); !handled || err != nil {
		t.Fatalf("reload handled=%t err=%v", handled, err)
	}
	prior, ok := knownColdPublication(key)
	if !ok {
		t.Fatal("no initial directory")
	}
	defer prior.source.Release()
	if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), writer, ws, "ci-project-05", "link-ci-project-05", nil); err != nil {
		t.Fatal(err)
	}
	// Replay a delayed installation based on the displaced generation.
	// The comparison must leave the newer directory in place but stale.
	delayed, err := writer.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	view.installLogicalCandidate(ws, delayed, original, nil)
	if original == prior.source || !prior.source.behind.Load() {
		t.Fatal("delayed install did not invalidate the winning directory")
	}
	if err := pointProjectCreate(ContextWithActor(ctx, f.data.Viewer), view, ws, "new-after-peer", nil); err != nil {
		t.Fatal(err)
	}
	known, ok := knownColdPublication(key)
	if !ok {
		t.Fatal("lost directory")
	}
	defer known.source.Release()
	current, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	sql, err := readMetadataStampWithCoverage(ctx, view.db, ws)
	if err != nil {
		t.Fatal(err)
	}
	if current == known.source || known.source != prior.source || !current.behind.Load() || current.Stamp().revision != -1 ||
		current.committedStamp() != sql || !prior.source.behind.Load() {
		t.Fatal("expected partial patch over stale baseline")
	}
	if err := view.checkResidentMutationCopy(ctx, ws); !errors.Is(err, errMutationCopyStale) {
		t.Fatalf("partial patch was readable: %v", err)
	}
	before, head, ok := view.residentStamp(ws)
	if !ok || before != prior.state.stamp {
		t.Fatal("lost original policy")
	}
	switch mode {
	case "pruned":
		if _, err := f.db.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", sql.workspaceID); err != nil {
			t.Fatal(err)
		}
	case "unbound":
		prior.source.projectBoundary.Store(nil)
	case "raced":
		hook := func() {
			residentReloadBeforeInstall.Store(nil)
			if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), writer, ws, "ci-project-08", "link-ci-project-08", nil); err != nil {
				t.Fatal(err)
			}
		}
		old := residentReloadBeforeInstall.Swap(&hook)
		defer residentReloadBeforeInstall.Store(old)
	case "older-sql", "wrong-policy", "other-workspace":
		b := coldPublishBase{workspace: ws, source: prior.source, state: prior.state, boundedCatchUp: true}
		policy := before
		if mode == "wrong-policy" {
			policy.revision++
		}
		b.allowProjectHistory(current, policy, head)
		if mode == "wrong-policy" {
			if b.projectHistory {
				t.Fatal("accepted different policy")
			}
			return
		}
		if b.historyFloor != sql {
			t.Fatal("missing commit bound")
		}
		if mode == "older-sql" {
			b.historyFloor.revision++
		} else {
			b.historyFloor.workspaceID = "different"
		}
		p, err := view.prepareColdPublication(ctx, &b)
		if p != nil {
			p.close()
			t.Fatal("accepted stale snapshot")
		}
		if !errors.Is(err, errColdPublishInexact) {
			t.Fatal(err)
		}
		return
	}
	var trace WorkspaceReloadTrace
	if mode == "peer-refresh" {
		err := view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), ws)
		if err != nil || trace.FullAttempts != 0 || trace.DeltaAttempts != 1 {
			t.Fatalf("detached peer err=%v trace=%+v", err, trace)
		}
		coldIncrementalAssertExact(t, f, view, ws, "peer after patch")
		return
	}
	if mode != "advance" {
		err := view.prepareAndInstallKnown(WithWorkspaceReloadTrace(ctx, &trace), ws, mode == "peer", mode != "peer")
		want := errColdPublishInexact
		if mode == "raced" {
			want = errResidentReloadRace
		}
		if !errors.Is(err, want) || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
			t.Fatalf("err=%v want=%v trace=%+v", err, want, trace)
		}
		if stamp, h, ok := view.residentStamp(ws); !ok || stamp != before || h != head {
			t.Fatal("rejected directory advanced")
		}
		return
	}
	err = view.refreshCoordinatedSource(WithWorkspaceReloadTrace(ctx, &trace), ws)
	if err != nil || trace.FullAttempts != 0 || trace.DeltaAttempts != 1 {
		t.Fatalf("writer refresh err=%v trace=%+v", err, trace)
	}
	coldIncrementalAssertExact(t, f, view, ws, "after patch")
}

func TestProjectSplitWriterInvalidation(t *testing.T) {
	for _, mode := range []string{"scan", "early", "unbound", "pruned", "cancel", "editor", "checkpoint", "nonblocking"} {
		t.Run(mode, func(t *testing.T) {
			f, writer, view, ws := completeProjectInsertFixture(t)
			old, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
			if !ok {
				t.Fatal("missing initial directory")
			}
			defer old.source.Release()
			if err := pointProjectAdd(ContextWithActor(t.Context(), f.data.Viewer), writer, ws, "ci-project-05", "link-ci-project-05", nil); err != nil {
				t.Fatal(err)
			}
			var trace WorkspaceReloadTrace
			ctx, cancel := context.WithCancel(WithWorkspaceReloadTrace(t.Context(), &trace))
			defer cancel()
			needle := "SELECT r.field,r.record_key,r.collection_order,COALESCE(v.version"
			switch mode {
			case "early":
				needle = "SELECT field,version,0,0 FROM metadata_field_versions"
			case "unbound":
				old.source.projectBoundary.Store(nil)
			case "pruned":
				if _, err := f.db.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", old.state.stamp.workspaceID); err != nil {
					t.Fatal(err)
				}
			case "editor":
				ctx = context.WithValue(ctx, documentSaveCatchUpKey{}, ws)
			case "checkpoint":
				ctx = context.WithValue(ctx, archiveCheckpointKey{}, true)
			case "nonblocking":
				ctx = context.WithValue(ctx, refreshWithoutWaitKey{}, true)
			}
			flipped := false
			ctx = WithSQLStatementArgsObserverForTesting(ctx, func(query string, _ []any) {
				if !flipped && strings.Contains(query, needle) {
					flipped = old.source.behind.CompareAndSwap(false, true)
					if mode == "cancel" {
						cancel()
					}
				}
			})
			var err error
			if mode == "early" || mode == "scan" {
				err = view.refreshCoordinatedSource(ctx, ws)
			} else {
				err = view.reloadPublicationInSlot(ctx, ws, true, false)
			}
			if !flipped || !old.source.behind.Load() || trace.FullAttempts != 0 {
				t.Fatalf("flip=%v err=%v trace=%+v", flipped, err, trace)
			}
			switch mode {
			case "scan", "early":
				if err != nil || trace.RaceScan != 1 || trace.DeltaAttempts != 2 {
					t.Fatalf("did not restart from fresh snapshot: %v %+v", err, trace)
				}
				coldIncrementalAssertExact(t, f, view, ws, mode)
				return
			case "cancel":
				if !errors.Is(err, context.Canceled) || trace.DeltaAttempts != 1 {
					t.Fatalf("canceled: %v %+v", err, trace)
				}
			default:
				if !errors.Is(err, errColdPublishInexact) {
					t.Fatalf("invalid history was not rejected: %v %+v", err, trace)
				}
				if mode != "unbound" && mode != "pruned" && trace.DeltaAttempts != 1 {
					t.Fatalf("unexpected retry: %+v", trace)
				}
			}
			if now, head, ok := view.residentStamp(ws); !ok || now != old.state.stamp || head != old.state.journal.head {
				t.Fatal("rejected scan advanced the installation")
			}
		})
	}
}

func TestProjectSplitPeerHistory(t *testing.T) {
	for _, mode := range []string{"advance", "same", "pruned", "unbound", "raced", "flip-scan", "flip-unbound", "ordinary", "nonblocking", "policy-only"} {
		t.Run(mode, func(t *testing.T) {
			f, writer, view, ws := completeProjectInsertFixture(t)
			ctx := WithPeerInstall(t.Context())
			key := coldLabelCacheKey{view.metadataResidency, ws}
			old, ok := knownColdPublication(key)
			if !ok {
				t.Fatal("missing initial directory")
			}
			defer old.source.Release()
			prior, head, ok := view.residentStamp(ws)
			if !ok {
				t.Fatal("missing policy")
			}
			edit := func(id string) {
				t.Helper()
				if err := pointProjectAdd(ContextWithActor(t.Context(), f.data.Viewer), writer, ws, id, "link-"+id, nil); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "same" {
				edit("ci-project-05")
			}
			var trace WorkspaceReloadTrace
			ctx = WithWorkspaceReloadTrace(ctx, &trace)
			if mode == "flip-scan" || mode == "flip-unbound" {
				if mode == "flip-unbound" {
					old.source.projectBoundary.Store(nil)
				}
				flipped := false
				ctx = WithSQLStatementArgsObserverForTesting(ctx, func(query string, _ []any) {
					if !flipped && strings.Contains(query, "SELECT r.field,r.record_key,r.collection_order,COALESCE(v.version") {
						flipped = old.source.behind.CompareAndSwap(false, true)
					}
				})
				err := view.reloadPublicationInSlot(ctx, ws, false, true)
				if !flipped || !old.source.behind.Load() || trace.DeltaAttempts != 2 || trace.RaceScan != 1 || trace.FullAttempts != 0 {
					t.Fatalf("scan flip=%v err=%v trace=%+v", flipped, err, trace)
				}
				if mode == "flip-unbound" {
					now, h, ok := view.residentStamp(ws)
					if !errors.Is(err, errColdPublishInexact) || !ok || now != prior || h != head {
						t.Fatalf("unbound history changed policy: err=%v", err)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					coldIncrementalAssertExact(t, f, view, ws, "peer invalidated during scan")
				}
				return
			}
			old.source.behind.Store(true)
			switch mode {
			case "advance":
				err := view.ReloadWorkspace(ctx, ws)
				if err != nil || trace.FullAttempts != 0 || trace.DeltaAttempts != 1 || !old.source.behind.Load() {
					t.Fatalf("peer err=%v trace=%+v", err, trace)
				}
				coldIncrementalAssertExact(t, f, view, ws, "peer after lost install")
				return
			case "raced":
				hook := func() { residentReloadBeforeInstall.Store(nil); edit("ci-project-08") }
				prev := residentReloadBeforeInstall.Swap(&hook)
				defer residentReloadBeforeInstall.Store(prev)
				err := view.ReloadWorkspace(ctx, ws)
				if err != nil || trace.FullAttempts != 0 || trace.DeltaAttempts != 2 || trace.RaceRevision != 1 {
					t.Fatalf("raced peer err=%v trace=%+v", err, trace)
				}
				coldIncrementalAssertExact(t, f, view, ws, "peer after race")
				return
			case "pruned":
				if _, err := f.db.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", prior.workspaceID); err != nil {
					t.Fatal(err)
				}
			case "unbound":
				old.source.projectBoundary.Store(nil)
			case "ordinary":
				ctx = WithWorkspaceReloadTrace(t.Context(), &trace)
			case "nonblocking":
				ctx = context.WithValue(ctx, refreshWithoutWaitKey{}, true)
			}
			var retry *projectPeerRetry
			if mode != "policy-only" {
				retry = &projectPeerRetry{}
			}
			err := view.prepareAndInstallRetry(ctx, ws, true, false, retry)
			if !errors.Is(err, errColdPublishInexact) || trace.FullAttempts != 0 || trace.DeltaAttempts != 1 {
				t.Fatalf("unsafe peer accepted err=%v trace=%+v", err, trace)
			}
			if now, h, ok := view.residentStamp(ws); !ok || now != prior || h != head || !old.source.behind.Load() {
				t.Fatal("rejected history changed policy")
			}
		})
	}
}

func TestProjectSplitPartialPolicyHistory(t *testing.T) {
	for _, mode := range []string{"writer", "peer", "pending", "head", "identity", "unbound", "pruned", "raced"} {
		t.Run(mode, func(t *testing.T) {
			f, writer, view, ws := completeProjectInsertFixture(t)
			ctx := t.Context()
			actor, token := rotationMember(t, f, false)
			key := coldLabelCacheKey{view.metadataResidency, ws}
			prior, ok := knownColdPublication(key)
			if !ok {
				t.Fatal("no verified directory")
			}
			defer prior.source.Release()
			if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), writer, ws, "ci-project-05", "peer-link", nil); err != nil {
				t.Fatal(err)
			}
			// A missed install invalidates the old source. A first member
			// edit installs both a partial source and its incomplete policy.
			prior.source.behind.Store(true)
			if mode == "pending" && f.dialect != "sqlite" {
				f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) { tx.sequencing = nil }})
				defer f.db.commitHooks.Store(nil)
			}
			write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
			if err := editSummary(write, view, ws, "member edit", nil); err != nil {
				t.Fatal(err)
			}
			current, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer current.Release()
			stamp, head, ok := view.residentStamp(ws)
			if !ok || head != 0 || stamp.revision != -1 || current == prior.source || !current.behind.Load() ||
				stamp != current.Stamp() || !metadataStampPrecedes(prior.state.stamp, current.committedStamp()) {
				t.Fatalf("partial policy missing: revision=%d head=%d behind=%t", stamp.revision, head, current.behind.Load())
			}
			if mode == "pending" && f.dialect != "sqlite" {
				f.db.commitHooks.Store(nil)
				var trace WorkspaceReloadTrace
				err = view.refreshCoordinatedSource(WithWorkspaceReloadTrace(ctx, &trace), ws)
				if !errors.Is(err, errResidentReloadRace) || trace.RaceNumbering != 2 || trace.FullAttempts != 0 {
					t.Fatalf("unsettled writer err=%v trace=%+v", err, trace)
				}
				var peer WorkspaceReloadTrace
				err = view.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &peer), ws)
				if !errors.Is(err, errResidentReloadRace) || peer.RaceNumbering != 3 || peer.FullAttempts != 0 {
					t.Fatalf("unsettled peer err=%v trace=%+v", err, peer)
				}
				if s, h, ok := view.residentStamp(ws); !ok || s != stamp || h != head {
					t.Fatal("published before numbering")
				}
				if err := f.db.sequenceWorkspaceEvents(ctx, stamp.workspaceID, nil); err != nil {
					t.Fatal(err)
				}
			}
			r := view.metadataResidency
			switch mode {
			case "head", "identity":
				if mode == "head" {
					head = 1
				} else {
					stamp.workspaceID = "other"
				}
				r.mu.Lock()
				r.stamps[ws], r.applied[ws] = stamp, head
				r.mu.Unlock()
			case "unbound":
				prior.source.projectBoundary.Store(nil)
			case "pruned":
				if _, err := f.db.ExecContext(ctx, "UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", stamp.workspaceID); err != nil {
					t.Fatal(err)
				}
			case "raced":
				hook := func() {
					residentReloadBeforeInstall.Store(nil)
					if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), writer, ws, "ci-project-08", "raced-link", nil); err != nil {
						t.Fatal(err)
					}
				}
				old := residentReloadBeforeInstall.Swap(&hook)
				defer residentReloadBeforeInstall.Store(old)
			}
			var trace WorkspaceReloadTrace
			ctx = WithWorkspaceReloadTrace(ctx, &trace)
			switch mode {
			case "peer":
				err = view.ReloadWorkspace(WithPeerInstall(ctx), ws)
			case "writer", "pending":
				err = view.refreshDiscussionCreation(ctx, ws)
			default:
				err = view.prepareAndInstallKnown(ctx, ws, false, true)
				want := errColdPublishInexact
				if mode == "raced" {
					want = errResidentReloadRace
				}
				if !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
				if s, h, ok := view.residentStamp(ws); !ok || s != stamp || h != head {
					t.Fatal("rejected history changed policy")
				}
				return
			}
			if err != nil || trace.FullAttempts != 0 || trace.DeltaAttempts != 1 {
				t.Fatalf("refresh err=%v trace=%+v", err, trace)
			}
			state, err := view.WorkspacePeerState(ctx, ws)
			if err != nil || !state.Current || state.InstalledRevision != state.MetadataRevision {
				t.Fatalf("not current after refresh: %+v, %v", state, err)
			}
			// The first member has no persisted settings. Each reconstruction
			// supplies its own clock for these two defaults only.
			var stored int
			err = f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_metadata_records
				WHERE workspace_key=? AND field IN ('userSettings','notificationPreferences') AND record_key=?`, ws, actor.ID).Scan(&stored)
			if err != nil || stored != 0 {
				t.Fatalf("expected synthesized preferences, stored=%d err=%v", stored, err)
			}
			fresh := coldIncrementalReloadedView(t, f, ws)
			actual, expected := scaleColdTeamNative(t, view, ws), scaleColdTeamNative(t, fresh, ws)
			for _, data := range []*domain.Bootstrap{&actual, &expected} {
				settings, prefs := data.UserSettings[actor.ID], data.NotificationPreferences[actor.ID]
				if settings.UpdatedAt.IsZero() || prefs.UpdatedAt.IsZero() {
					t.Fatal("missing member defaults")
				}
				settings.UpdatedAt, prefs.UpdatedAt = time.Time{}, time.Time{}
				data.UserSettings[actor.ID], data.NotificationPreferences[actor.ID] = settings, prefs
			}
			policy, ok := view.storedWorkspace(ws)
			want, found := fresh.storedWorkspace(ws)
			if !ok || !found || !reflect.DeepEqual(policy, want) || !reflect.DeepEqual(actual, expected) {
				t.Fatal("recovered image or policy differs from a fresh SQL reload")
			}
		})
	}
}
