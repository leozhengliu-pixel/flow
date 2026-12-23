package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A credential changed on a different replica does not invalidate the
// document being trashed. Successful publication must not certify that
// the old local image covers the peer's commit.
func TestPointDocumentDeleteAfterUnrelatedPeerCommit(t *testing.T) {
	peer, initial, workspace := coldIncrementalFixture(t)
	const id = "document_standalone_delete"
	now := time.Now().UTC()
	projectLinkWrite(t, projectLinkCreate(initial, workspace, id, nil, now))
	view := coldIncrementalReloadedView(t, peer, workspace)
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "unrelated credential"), workspace, "api_key.updated", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys[0].Name = "peer changed this key"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stamp, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil || view.residentPeerSourceCurrent(workspace, stamp) {
		t.Fatalf("expected lagging replica: %v", err)
	}
	var events int
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "document.deleted" && event.AggregateID == id {
			events++
		}
	})
	var trace WorkspaceReloadTrace
	delta, full := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	ctx := WithWorkspaceReloadTrace(ContextWithActor(scaleResourceOutputContext(t), peer.data.Viewer), &trace)
	if err := projectLinkDelete(view, workspace, id, now.Add(time.Minute))(ctx); err != nil {
		t.Fatal(err)
	}
	if events != 1 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || residentReloadIncrementals.Load() != delta || residentReloadFulls.Load() != full {
		t.Fatalf("events=%d delta=%d full=%d", events, residentReloadIncrementals.Load()-delta, residentReloadFulls.Load()-full)
	}
	final, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil || final.revision <= stamp.revision || view.residentPeerSourceCurrent(workspace, final) {
		t.Fatalf("partial installation certified as current: %v", err)
	}
	if _, deleted, err := view.RecordVersion(t.Context(), workspace, RecordKey{"documents", id}); err != nil || !deleted {
		t.Fatalf("missing document tombstone: %v", err)
	}
	if found, err := view.DocumentTrashRestoreCandidate(t.Context(), workspace, "trash-"+id); err != nil || !found {
		t.Fatalf("missing trash entry: %v", err)
	}
}

// Measure just the pre-lock source selection. Each view trails one rename.
// The larger fixture adds unrelated metadata before the view is loaded.
func TestPointDocumentDeletePeerReadBound(t *testing.T) {
	counts := CountMetadataReadsForTesting()
	defer metadataLogicalSpoolCounting.Store(false)
	type cost struct {
		statements, manifests int
		work                  MetadataReadCounts
	}
	measure := func(extra int) cost {
		peer, view, workspace, id := deletePeerFixture(t, extra)
		renameDeletePeerKey(t, peer, workspace, "new credential name")
		actor := peer.data.Viewer
		var measured cost
		start := counts()
		ctx := WithSQLStatementObserver(ContextWithActor(t.Context(), actor), func(query string) {
			measured.statements++
			if strings.Contains(query, "r.field,r.record_key,r.collection_order,COALESCE(v.version,-1)") {
				measured.manifests++
			}
		})
		source, err := view.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			t.Fatal(err)
		}
		owner := &ResourceRead{store: view, source: source}
		defer owner.Close()
		if err := owner.reserve(ctx, 128<<10); err != nil {
			t.Fatal(err)
		}
		fence, err := view.beginDocumentDelete(ctx, owner, workspace, &portfolioDocumentImage{ref: id})
		if err != nil || fence == nil {
			t.Fatalf("no delete fence: %v", err)
		}
		defer fence.source.Release()
		end := counts()
		measured.work = MetadataReadCounts{SpoolReads: end.SpoolReads - start.SpoolReads, SpoolBytes: end.SpoolBytes - start.SpoolBytes, DecodedBytes: end.DecodedBytes - start.DecodedBytes}
		t.Logf("extra rows=%d prelock=%+v", extra, measured)
		if measured.manifests != 0 || measured.statements > 10 || fence.source != source || fence.stamp.revision != source.Stamp().revision+1 {
			t.Errorf("unrelated edit rebuilt or rescanned the workspace: %+v", measured)
		}
		return measured
	}
	small, large := measure(0), measure(128)
	if large.statements != small.statements || large.work.DecodedBytes > small.work.DecodedBytes+1024 || large.work.SpoolReads > small.work.SpoolReads+32 {
		t.Fatalf("peer preparation grew with unrelated records: %+v -> %+v", small, large)
	}
}

func deletePeerFixture(t *testing.T, extra int) (scaleFixture, *SQLiteStore, string, string) {
	t.Helper()
	peer, _, workspace := coldIncrementalFixture(t)
	const id = "document_peer_gap"
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "delete gap fixture"), workspace, "test.delete_gap", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys[0].TeamRestriction = "all"
		data.APIKeys[0].Name = "initial name"
		data.Documents = append(data.Documents, domain.Document{ID: id, SlugID: id, Title: "Original", Creator: data.Viewer, CreatedAt: at, UpdatedAt: at, Version: 1})
		for i := range extra {
			name := fmt.Sprintf("delete_peer_%04d", i)
			data.SavedViews = append(data.SavedViews, domain.SavedView{ID: name, Name: name, Resource: "issues", Scope: "workspace"})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return peer, coldIncrementalReloadedView(t, peer, workspace), workspace, id
}

func renameDeletePeerKey(t *testing.T, peer scaleFixture, workspace, name string) {
	t.Helper()
	before, err := peer.AuthzEpoch(t.Context(), peer.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "unrelated credential edit"), workspace, "api_key.updated", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys[0].Name = name
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if after, err := peer.AuthzEpoch(t.Context(), peer.data.Workspace.ID); err != nil || after != before {
		t.Fatalf("rename changed authorization: %v", err)
	}
}

// A retained installation cannot borrow a policy reader's newer journal
// position. Both endpoints must be complete, and the fallback must use
// the actual peer version when a dependency changed.
func TestPointDocumentDeletePeerBoundary(t *testing.T) {
	peer, view, workspace, id := deletePeerFixture(t, 0)
	ctx := ContextWithActor(t.Context(), peer.data.Viewer)
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	check := func(label string, reuse bool, title string) {
		t.Helper()
		if err := source.Retain(); err != nil {
			t.Fatal(err)
		}
		owner := &ResourceRead{store: view, source: source}
		defer owner.Close()
		if err := owner.reserve(ctx, 128<<10); err != nil {
			t.Fatal(err)
		}
		f, err := view.beginDocumentDelete(ctx, owner, workspace, &portfolioDocumentImage{ref: id})
		if err != nil || f == nil {
			t.Fatalf("%s: %v", label, err)
		}
		defer f.source.Release()
		if (source == f.source) != reuse {
			t.Fatalf("%s reuse=%v", label, source == f.source)
		}
		index, _, _ := metadataLogicalField("documents")
		lookup := f.source.fields[index].documentPointIndex()
		if lookup == nil {
			t.Fatalf("%s: missing document index", label)
		}
		pos, _ := lookup.resolve(id)
		if pos < 0 {
			t.Fatalf("%s: missing document", label)
		}
		name, err := issueHotField(ctx, lookup.rows[pos].node, "Title")
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := name.StringEqual(ctx, title); err != nil || !ok {
			t.Fatalf("%s stale document: %v", label, err)
		}
	}
	renameDeletePeerKey(t, peer, workspace, "first")
	check("settled", true, "Original")
	func() {
		r := view.metadataResidency
		r.mu.Lock()
		applied := r.applied[workspace]
		r.applied[workspace] = applied + 1
		r.mu.Unlock()
		defer func() { r.mu.Lock(); r.applied[workspace] = applied; r.mu.Unlock() }()
		check("independently advanced policy head", false, "Original")
	}()
	func() {
		original := source.fenceState.Load()
		if original == nil {
			t.Fatal("missing base")
		}
		copied := *original
		source.fenceState.Store(&copied)
		defer source.fenceState.Store(original)
		check("copied publication", false, "Original")
	}()
	renameDeletePeerKey(t, peer, workspace, "second")
	check("two adjacent commits", true, "Original")
	if err := peer.MutateWorkspace(WithColdWork(ctx, "delete gap dependency"), workspace, "document.updated", id, nil, func(data *domain.Bootstrap) error {
		for i := range data.Documents {
			doc := &data.Documents[i]
			if doc.ID == id {
				doc.Title = "Peer title"
				doc.Version++
				return nil
			}
		}
		return fmt.Errorf("document not found")
	}); err != nil {
		t.Fatal(err)
	}
	check("document dependency", false, "Peer title")
}

func TestPointDocumentDeletePeerDifferential(t *testing.T) {
	peer, view, workspace, id := deletePeerFixture(t, 0)
	renameDeletePeerKey(t, peer, workspace, "before delete")
	installed, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer installed.Release()
	start := installed.Stamp()
	const title = "Original"
	var events []domain.DomainEvent
	view.SetWebhookSink(func(_ string, e domain.DomainEvent) { events = append(events, e) })
	var previous []byte
	callbacks := 0
	run := func(ctx context.Context) error {
		return view.DeletePortfolioDocument(ContextWithActor(ctx, peer.data.Viewer), workspace, id, nil, func(data *domain.Bootstrap, ref string) error {
			callbacks++
			if ref != id || len(data.Documents) != 1 || data.Documents[0].Title != title {
				return fmt.Errorf("wrong delete input")
			}
			if callbacks == 1 {
				renameDeletePeerKey(t, peer, workspace, "during delete")
			}
			previous = aggregatePreviousValues(domain.Bootstrap{Documents: data.Documents}, domain.Bootstrap{}, id)
			raw, err := json.Marshal(data.Documents[0])
			if err != nil {
				return err
			}
			at := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
			data.Trash = []domain.TrashEntry{{ID: "trash_" + id, ResourceType: "document", ResourceID: id, Payload: raw, DeletedBy: data.Viewer, DeletedAt: at, ExpiresAt: at.Add(720 * time.Hour)}}
			data.Documents = nil
			return nil
		})
	}
	var manifests int
	projectLinkWrite(t, func(ctx context.Context) error {
		return run(WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "r.field,r.record_key,r.collection_order,COALESCE(v.version,-1)") {
				manifests++
			}
		}))
	})
	if manifests != 0 || callbacks != 1 || len(events) != 1 || len(previous) == 0 || !bytes.Equal(events[0].PreviousValues, previous) {
		t.Fatalf("manifests=%d callbacks=%d events=%d", manifests, callbacks, len(events))
	}
	current, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	if current == installed || current.Stamp().revision >= 0 || !current.behind.Load() || installed.Stamp() != start {
		t.Fatal("unrelated edits not marked missing or original source mutated")
	}
	fresh := coldIncrementalReloadedView(t, peer, workspace)
	for _, field := range []string{"documents", "trash"} {
		index, _, _ := metadataLogicalField(field)
		got, err := current.fields[index].Value(t.Context(), metadataWorkBytes())
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(got.Interface())
		if err != nil {
			t.Fatal(err)
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		want, err := projectLinkInstalledField(t, fresh, workspace, field)
		if err != nil || !reflect.DeepEqual(value, want) {
			t.Errorf("installed %s differs from SQL reload: %v", field, err)
		}
	}
}

func TestPointDocumentDeleteCredentials(t *testing.T) {
	peer, view, workspace, id := deletePeerFixture(t, 0)
	actor := peer.data.Viewer
	for _, tc := range []struct {
		name, kind, credential, user string
		want                         bool
	}{
		{"session", AuditActorUser, actor.ID, actor.ID, true},
		{"key", AuditActorAPIKey, "key", actor.ID, false},
		{"oauth", AuditActorOAuthApp, "client", actor.ID, false},
		{"other-user", AuditActorUser, actor.ID, "another", false},
		{"other-actor", AuditActorUser, "another", actor.ID, false},
		{"unknown", "", "", actor.ID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithAuditRequest(ContextWithActor(t.Context(), actor), AuditRequest{ActorType: tc.kind, ActorID: tc.credential, UserID: tc.user})
			source, err := view.retainMetadataLogicalSource(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			owner := &ResourceRead{store: view, source: source}
			defer owner.Close()
			if err := owner.reserve(ctx, 128<<10); err != nil {
				t.Fatal(err)
			}
			f, err := view.beginDocumentDelete(ctx, owner, workspace, &portfolioDocumentImage{ref: id})
			if f != nil {
				defer f.source.Release()
			}
			if err != nil || (f != nil) != tc.want {
				t.Fatalf("point delete=%v want=%v err=%v", f != nil, tc.want, err)
			}
		})
	}
}
