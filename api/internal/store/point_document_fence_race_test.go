package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// The winning replica prepends while the other replica is in the callback.
// Both began with the same order boundary. A subsequent local create must
// neither reload nor claim to have installed the missing peer document.
func TestPointDocumentCreateCompetingPrepend(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	other := coldIncrementalReloadedView(t, f, workspace)
	clock := time.Now().UTC()
	const local, peer, next = "fence-local", "fence-other", "fence-next"
	var trace WorkspaceReloadTrace
	beforeDelta, beforeFull := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	var attempts int
	projectLinkWrite(t, func(ctx context.Context) error {
		return view.CreatePortfolioDocument(WithWorkspaceReloadTrace(ctx, &trace), workspace, PortfolioDocumentCreate{}, nil, func(data *domain.Bootstrap) (string, error) {
			attempts++
			if attempts == 1 {
				projectLinkWrite(t, projectLinkCreate(other, workspace, peer, nil, clock))
			}
			data.Documents = []domain.Document{{ID: local, SlugID: local, Title: local, Creator: data.Viewer, Version: 1, CreatedAt: clock, UpdatedAt: clock}}
			return local, nil
		})
	})
	projectLinkWrite(t, func(ctx context.Context) error {
		return projectLinkCreate(view, workspace, next, nil, clock)(WithWorkspaceReloadTrace(ctx, &trace))
	})
	if trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || residentReloadIncrementals.Load() != beforeDelta || residentReloadFulls.Load() != beforeFull {
		t.Fatalf("create refreshed workspace: %+v", trace)
	}
	var order []int64
	for _, id := range []string{next, local, peer} {
		var at int64
		if err := f.db.QueryRowContext(t.Context(), "SELECT collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		order = append(order, at)
		var events int
		if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.created' AND aggregate_id=?", f.data.Workspace.ID, id).Scan(&events); err != nil || events != 1 {
			t.Fatalf("%s events=%d err=%v", id, events, err)
		}
	}
	if !(order[0] < order[1] && order[1] < order[2]) {
		t.Fatalf("prepend order %v", order)
	}
	stamp, err := readMetadataStamp(t.Context(), f.db, workspace)
	if err != nil || view.residentPeerSourceCurrent(workspace, stamp) {
		t.Fatalf("certified stale image: %v", err)
	}
	read, err := view.BeginDocumentDirectoryRead(t.Context(), workspace, f.data.Viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	for _, id := range []string{local, peer, next} {
		if !slices.ContainsFunc(read.Entries, func(e DocumentDirectoryEntry) bool { return e.Document.ID == id }) {
			t.Fatalf("authorized directory missed %s", id)
		}
	}
}

func TestPointDocumentCreateRetriesOccupiedKey(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const occupied, newID = "ci-doc-0", "fence-new-id"
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "document.created" {
			events++
		}
	})
	var trace WorkspaceReloadTrace
	projectLinkWrite(t, func(ctx context.Context) error {
		return view.CreatePortfolioDocument(WithWorkspaceReloadTrace(ctx, &trace), workspace, PortfolioDocumentCreate{}, nil, func(data *domain.Bootstrap) (string, error) {
			callbacks++
			id := occupied
			if callbacks > fullMutationAttempts {
				id = newID
			}
			data.Documents = []domain.Document{{ID: id, Title: "New title", Creator: data.Viewer, Version: 1}}
			return id, nil
		})
	})
	if callbacks != fullMutationAttempts+1 || events != 1 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
		t.Fatalf("callbacks=%d events=%d trace=%+v", callbacks, events, trace)
	}
	var title string
	if err := f.db.QueryRowContext(t.Context(), "SELECT "+view.jsonText("data", "title")+" FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, occupied).Scan(&title); err != nil || title != "Doc 0" {
		t.Fatalf("overwrote a conflicting document: %q %v", title, err)
	}
	var count int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.created' AND aggregate_id=?", f.data.Workspace.ID, newID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("events=%d err=%v", count, err)
	}
}

func TestPointDocumentCreateRevokedDuringCallback(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "document.created" {
			events++
		}
	})
	ctx := ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer)
	err := view.CreatePortfolioDocument(ctx, workspace, PortfolioDocumentCreate{}, nil, func(data *domain.Bootstrap) (string, error) {
		callbacks++
		if callbacks == 1 {
			tx := beginFenceTx(t, f.SQLiteStore)
			if _, err := tx.ExecContext(t.Context(), "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
				return "", err
			}
			if err := tx.Commit(); err != nil {
				return "", err
			}
		}
		data.Documents = []domain.Document{{ID: "new-after-revoke", Title: "Revoked", Creator: data.Viewer, Version: 1}}
		return data.Documents[0].ID, nil
	})
	if !errors.Is(err, ErrAuthForbidden) || events != 0 || callbacks != 1 {
		t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
	}
}

// Pause the outer write after it retained its input but before its first
// SQL read. The inner write installs into the very same replica. The outer
// transaction then sees the inner revision, but its input image does not.
func TestPointDocumentCreateOverlappingPreparation(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	at := time.Now().UTC()
	const inner, outer = "installed-first", "prepared-first"
	interleaved := false
	var trace WorkspaceReloadTrace
	projectLinkWrite(t, func(ctx context.Context) error {
		ctx = WithWorkspaceReloadTrace(ctx, &trace)
		ctx = WithSQLStatementObserver(ctx, func(query string) {
			if !interleaved && strings.Contains(query, "FROM record_journal_coverage WHERE workspace_key=?") {
				interleaved = true
				projectLinkWrite(t, projectLinkCreate(view, workspace, inner, nil, at))
			}
		})
		return projectLinkCreate(view, workspace, outer, nil, at.Add(time.Second))(ctx)
	})
	if !interleaved || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
		t.Fatalf("interleaved=%v trace=%+v", interleaved, trace)
	}
	check := func(behind bool) {
		t.Helper()
		source, err := view.retainMetadataLogicalSource(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Release()
		data, err := source.Select(t.Context(), MetadataRecordScope{Read: []RecordKey{{"documents", inner}, {"documents", outer}}}, metadataWorkBytes())
		if err != nil || len(data.Documents) != 2 || data.Documents[0].ID != outer || data.Documents[1].ID != inner {
			t.Fatalf("overlapping installation lost or reordered a document: count=%d err=%v", len(data.Documents), err)
		}
		stamp, err := readMetadataStamp(t.Context(), f.db, workspace)
		if err != nil || source.behind.Load() != behind || view.residentPeerSourceCurrent(workspace, stamp) == behind {
			t.Fatalf("want behind=%v got stamp=%v sql=%v marker=%v err=%v", behind, source.Stamp(), stamp, source.behind.Load(), err)
		}
	}
	check(true)
	if err := view.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	check(false)
}

// A completed reload has already incorporated this transaction. A later
// writer may have committed from an older snapshot and still need recovery.
// In both cases the late publication must leave the winning image alone.
func TestPointDocumentCreateLatePublication(t *testing.T) {
	for _, mode := range []string{"reload", "newer commit"} {
		t.Run(mode, func(t *testing.T) {
			f, view, workspace := coldIncrementalFixture(t)
			const first, second = "committed-first", "installed-first"
			at := time.Now().UTC()
			var winner *metadataLogicalSource
			f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
				if tx.metadataCommitStamps[workspace] == nil || tx.context().Value(pausedCommitKey{}) == nil {
					return
				}
				if mode == "reload" {
					if err := view.ReloadWorkspace(t.Context(), workspace); err != nil {
						t.Fatal(err)
					}
				} else {
					projectLinkWrite(t, projectLinkCreate(view, workspace, second, nil, at.Add(time.Second)))
				}
				var err error
				winner, err = view.retainMetadataLogicalSource(t.Context(), workspace)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(winner.Release)
			}})
			defer f.db.commitHooks.Store(nil)
			projectLinkWrite(t, func(ctx context.Context) error {
				return projectLinkCreate(view, workspace, first, nil, at)(context.WithValue(ctx, pausedCommitKey{}, true))
			})
			installed, err := view.retainMetadataLogicalSource(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer installed.Release()
			stamp, err := readMetadataStamp(t.Context(), f.db, workspace)
			if err != nil || winner != installed || installed.committedStamp() != stamp ||
				installed.behind.Load() != (mode != "reload") || view.residentPeerSourceCurrent(workspace, stamp) != (mode == "reload") {
				t.Fatalf("winner preserved=%t installed=%v committed=%v behind=%v sql=%v err=%v", winner == installed, installed.Stamp(), installed.committedStamp(), installed.behind.Load(), stamp, err)
			}
			read, err := view.BeginDocumentDirectoryRead(t.Context(), workspace, f.data.Viewer.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			ids := []string{first}
			if mode != "reload" {
				ids = append(ids, second)
			}
			for _, id := range ids {
				if !slices.ContainsFunc(read.Entries, func(e DocumentDirectoryEntry) bool { return e.Document.ID == id }) {
					t.Fatalf("directory missed %s", id)
				}
				var events int
				if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.created' AND aggregate_id=?", f.data.Workspace.ID, id).Scan(&events); err != nil || events != 1 {
					t.Fatalf("events for %s=%d err=%v", id, events, err)
				}
			}
		})
	}
}

func TestPointDocumentCreateAfterPeerDelete(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	peer := coldIncrementalReloadedView(t, f, workspace)
	const id = "ci-doc-0"
	at := time.Now().UTC()
	epoch := func() string {
		t.Helper()
		e, err := view.AuthzEpoch(t.Context(), f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	original := epoch()
	projectLinkWrite(t, projectLinkDelete(peer, workspace, id, at))
	tombstone := epoch()
	if original == tombstone {
		t.Fatal("deletion did not invalidate the old authorization epoch")
	}
	key := RecordKey{"documents", id}
	version, deleted, err := view.RecordVersion(t.Context(), workspace, key)
	if err != nil || !deleted || version == "" {
		t.Fatalf("missing tombstone %q deleted=%v err=%v", version, deleted, err)
	}
	var events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "document.created" {
			events++
		}
	})
	var hooks []domain.DomainEvent
	view.SetWebhookSink(func(_ string, event domain.DomainEvent) { hooks = append(hooks, event) })
	beforeDelta, beforeFull := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	var trace WorkspaceReloadTrace
	projectLinkWrite(t, func(ctx context.Context) error {
		return projectLinkCreate(view, workspace, id, nil, at.Add(time.Second))(WithWorkspaceReloadTrace(ctx, &trace))
	})
	if trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || residentReloadIncrementals.Load() != beforeDelta || residentReloadFulls.Load() != beforeFull {
		t.Fatalf("tombstone required a workspace reload: %+v", trace)
	}
	if epoch() == tombstone {
		t.Fatal("recreation did not invalidate the deletion epoch")
	}
	if len(hooks) != 1 || hooks[0].Type != "document.created" || hooks[0].AggregateID != id || len(hooks[0].PreviousValues) != 0 {
		t.Fatalf("recreation inherited previous values or duplicated webhook: count=%d", len(hooks))
	}
	var snapshot struct{ Entity domain.Document }
	if err := json.Unmarshal(hooks[0].Snapshot, &snapshot); err != nil || snapshot.Entity.ID != id || snapshot.Entity.Title != "Document "+id {
		t.Fatalf("webhook snapshot id=%q title=%q err=%v", snapshot.Entity.ID, snapshot.Entity.Title, err)
	}
	next, deleted, err := view.RecordVersion(t.Context(), workspace, key)
	if err != nil || deleted || next == version || next == "" || events != 1 {
		t.Fatalf("version %q -> %q deleted=%v events=%d err=%v", version, next, deleted, events, err)
	}
	source, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	data, err := source.Select(t.Context(), MetadataRecordScope{Fields: []string{"documents"}}, metadataWorkBytes())
	if err != nil || len(data.Documents) == 0 || data.Documents[0].ID != id || data.Documents[0].Title != "Document "+id ||
		slices.ContainsFunc(data.Documents[1:], func(d domain.Document) bool { return d.ID == id }) {
		t.Fatalf("recreated document was duplicated or out of order: count=%d err=%v", len(data.Documents), err)
	}
	stamp, err := readMetadataStamp(t.Context(), f.db, workspace)
	if err != nil || !source.behind.Load() || source.Stamp().revision >= 0 || view.residentPeerSourceCurrent(workspace, stamp) {
		t.Fatalf("recreation certified the missing trash entry: source=%v sql=%v err=%v", source.Stamp(), stamp, err)
	}
	read, err := view.BeginDocumentDirectoryRead(t.Context(), workspace, f.data.Viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	matches := 0
	for _, entry := range read.Entries {
		if entry.Document.ID == id {
			matches++
			if entry.Document.Title != "Document "+id {
				t.Fatalf("directory retained title %q", entry.Document.Title)
			}
		}
	}
	if matches != 1 {
		t.Fatalf("directory contains %d occurrences of recreated ID", matches)
	}
}

func TestPointDocumentCreateMissingEpoch(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM workspace_authz_epochs WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	before, err := view.AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if err != nil || !strings.HasSuffix(before, ":0") {
		t.Fatalf("initial authority %q err=%v", before, err)
	}
	projectLinkWrite(t, func(ctx context.Context) error {
		return projectLinkCreate(view, workspace, "first-epoch", nil, time.Now().UTC())(ContextWithActor(ctx, f.data.Viewer))
	})
	var epoch int64
	if err := f.db.QueryRowContext(t.Context(), "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?", f.data.Workspace.ID).Scan(&epoch); err != nil || epoch != 0 {
		t.Fatalf("epoch=%d err=%v", epoch, err)
	}
	// The trigger deliberately skips revocation for a first-version
	// split document. The zero row still serializes subsequent writers.
	if after, err := view.AuthzEpoch(t.Context(), f.data.Workspace.ID); err != nil || after != before {
		t.Fatalf("first insert advanced epoch %q -> %q err=%v", before, after, err)
	}
	projectLinkWrite(t, projectLinkDelete(view, workspace, "first-epoch", time.Now().UTC()))
	if after, err := view.AuthzEpoch(t.Context(), f.data.Workspace.ID); err != nil || after == before {
		t.Fatalf("deletion failed to revoke epoch %q -> %q err=%v", before, after, err)
	}
}

func TestPointDocumentCreateCannotOverwriteUnversionedRow(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-doc-0"
	predicate, args := recordFencePredicate(workspace, []RecordKey{{"documents", id}}, f.dialect == "sqlite")
	deleted, err := f.db.ExecContext(t.Context(), "DELETE FROM record_versions WHERE "+predicate, args...)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := deleted.RowsAffected(); err != nil || count != 1 {
		t.Fatalf("deleted versions=%d err=%v", count, err)
	}
	err = projectLinkCreate(view, workspace, id, nil, time.Now().UTC())(scaleResourceOutputContext(t))
	if !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("unversioned row was treated as absent: %v", err)
	}
	var title string
	if err := f.db.QueryRowContext(t.Context(), "SELECT "+view.jsonText("data", "title")+" FROM workspace_metadata_records WHERE "+predicate, args...).Scan(&title); err != nil || title != "Doc 0" {
		t.Fatalf("original title=%q err=%v", title, err)
	}
	var events int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.created' AND aggregate_id=?", f.data.Workspace.ID, id).Scan(&events); err != nil || events != 0 {
		t.Fatalf("failed attempt published events=%d err=%v", events, err)
	}
}

func TestPointDocumentCreateTeamChangedDuringCallback(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id, renamed = "team-fence", "Updated team"
	var callbacks int
	var trace WorkspaceReloadTrace
	projectLinkWrite(t, func(ctx context.Context) error {
		ctx = WithWorkspaceReloadTrace(ContextWithActor(ctx, f.data.Viewer), &trace)
		return view.CreatePortfolioDocument(ctx, workspace, PortfolioDocumentCreate{}, nil, func(data *domain.Bootstrap) (string, error) {
			callbacks++
			if len(data.Teams) == 0 {
				t.Fatal("missing callback teams")
			}
			if callbacks == 1 {
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "team rename"), workspace, "team.updated", data.Teams[0].ID, nil, func(peer *domain.Bootstrap) error {
					peer.Teams[0].Name = renamed
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			data.Documents = []domain.Document{{ID: id, SlugID: id, Title: data.Teams[0].Name, Creator: data.Viewer, Version: 1}}
			return id, nil
		})
	})
	var title string
	if err := f.db.QueryRowContext(t.Context(), "SELECT "+view.jsonText("data", "title")+" FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, id).Scan(&title); err != nil || title != renamed || callbacks != 2 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
		t.Fatalf("title=%q callbacks=%d trace=%+v err=%v", title, callbacks, trace, err)
	}
}
