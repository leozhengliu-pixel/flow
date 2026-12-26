package store

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// No refresh worker runs in this view. Hold the install lock for both edits
// and require the second callback to see the first commit directly from SQL.
func TestDocumentSaveBehindWithoutInstall(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	const id = "ci-doc-0"
	installed, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer installed.Release()
	// Keep the owner's grant and its timestamps identical across peer writes.
	peer := domain.Document{ID: id, Creator: f.data.Viewer}
	normalizeDocumentPermissions(&peer)
	write := func(title string) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		peer.Title = title
		journalScalePut(t, tx, ws, "documents", id, peer)
		journalScalePut(t, tx, ws, "webhooks", "peer-hook", domain.Webhook{ID: "peer-hook", URL: "https://example.org/peer", Enabled: true})
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	write("peer")
	view.SetWebhookSink(func(string, domain.DomainEvent) {})
	defer view.SetWebhookSink(nil)
	epoch, err := readAuthzEpoch(ctx, f.db, f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	checkEpoch := func(step string) {
		t.Helper()
		if after, err := readAuthzEpoch(ctx, f.db, f.data.Workspace.ID); err != nil || after != epoch {
			t.Fatalf("%s title edit changed grant epoch from %q to %q: %v", step, epoch, after, err)
		}
	}
	var reload WorkspaceReloadTrace
	request := WithWorkspaceReloadTrace(ContextWithActor(ctx, f.data.Viewer), &reload)
	request = WithMetadataOutputOwner(withMutationAggregateID(request, id), func(close func()) bool { t.Cleanup(close); return true })
	profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: id, EditorSave: true}}
	view.writeMu.Lock()
	defer view.writeMu.Unlock()
	for _, previous := range []string{"peer", "peer!"} {
		out := &residentWriteOutcome{}
		calls := 0
		handled, err := view.writeResidentDocument(request, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
			calls++
			if len(data.Documents) != 1 || data.Documents[0].Title != previous {
				t.Fatalf("expected SQL title %q", previous)
			}
			data.Documents[0].Title += "!"
			return id, nil
		}, false, out)
		if err != nil || !handled || !out.written || calls != 1 {
			t.Fatalf("handled=%t written=%t calls=%d err=%v", handled, out.written, calls, err)
		}
		checkEpoch(previous + "!")
		if !bytes.Contains(out.event.PreviousValues, []byte(previous)) {
			t.Fatal("event missing SQL previous title")
		}
	}
	routes, found, err := view.BeginWebhookDeliveryRead(ctx, ws, true)
	if err != nil || !found {
		t.Fatalf("webhook read found=%v err=%v", found, err)
	}
	defer routes.Close()
	if !slices.ContainsFunc(routes.Data.Webhooks, func(h domain.Webhook) bool { return h.ID == "peer-hook" }) {
		t.Fatal("event missing SQL webhook receiver")
	}
	// The requested title is already present at preparation. A peer
	// changes it just before the no-op is acknowledged.
	calls := 0
	defer SetResidentWriteBeforeCommitForTesting(func() {
		if calls == 1 {
			write("peer changed")
			checkEpoch("peer")
		}
	})()
	out := &residentWriteOutcome{}
	_, err = view.writeResidentDocument(request, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
		calls++
		if data.Documents[0].Title == "peer!!" {
			return "", ErrNoMutation
		}
		data.Documents[0].Title = "peer!!"
		return id, nil
	}, false, out)
	if err != nil || !out.written || calls != 2 {
		t.Fatalf("no-op race written=%t calls=%d err=%v", out.written, calls, err)
	}
	checkEpoch("retried save")
	current, err := view.retainMetadataLogicalSource(context.Background(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	if current != installed || reload.DeltaAttempts != 0 || reload.FullAttempts != 0 {
		t.Fatalf("save replaced or refreshed its stale source: %+v", reload)
	}
}

// A socket can hold a valid document grant across a sign-out. Even with
// that cached epoch, the append must reject the old session before a receipt.
func TestDocumentBodyDeltaRevokedSession(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	ws := f.data.Workspace.URLKey
	const id = "document_point_00"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	_, token, err := f.Login(ctx, f.data.Viewer.Email, "p09-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := f.DocumentBodySocketEpoch(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	update := DocumentCollaborationUpdate{ID: "collab_" + ws, DocumentID: id, Data: []byte{0, 0}, CreatedAt: time.Now().UTC()}
	t.Run("expired before commit", func(t *testing.T) {
		checked := false
		f.SetWriteCommitForTesting(t, false, func() error {
			checked = true
			return ErrAuthExpired
		}, nil, false)
		created, err := f.AppendDocumentBodyDelta(WithDocumentBodySession(ctx, token), ws, id, f.data.Viewer.ID, epoch, update)
		if !checked || created || !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("checked=%t created=%t err=%v", checked, created, err)
		}
	})
	if err := f.Logout(ctx, token); err != nil {
		t.Fatal(err)
	}
	ok, err := f.AppendDocumentBodyDelta(WithDocumentBodySession(ctx, token), ws, id, f.data.Viewer.ID, epoch, update)
	if ok || !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expired append ok=%t err=%v", ok, err)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM document_body_delta_receipts WHERE update_id=?", update.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("receipts=%d err=%v", count, err)
	}
}

func TestDocumentSaveLocalFormerMembers(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_memberships WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	const former = "suspended-member"
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "test.members", "", nil, func(data *domain.Bootstrap) error {
		data.Members = []domain.WorkspaceMember{{User: domain.User{ID: former}, Status: "suspended"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	const doc = "ci-doc-0"
	request := WithMetadataOutputOwner(withMutationAggregateID(ContextWithServerViewer(ctx, f.data.Viewer), doc), func(close func()) bool { t.Cleanup(close); return true })
	refused := errors.New("former member mention")
	for _, mode := range []string{"sql", "installed", "behind"} {
		if mode == "behind" {
			view.recordMiss(ws, "", true, false)
		}
		profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: doc, EditorSave: true, LocalViewer: true, InstalledCopy: mode == "installed"}}
		handled, err := view.writeResidentDocument(request, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
			if data.FormerMembers()[former] {
				return "", refused
			}
			return "", ErrNoMutation
		}, false, &residentWriteOutcome{})
		if !handled || !errors.Is(err, refused) {
			t.Errorf("mode=%s handled=%t mention decision=%v", mode, handled, err)
		}
	}
}
