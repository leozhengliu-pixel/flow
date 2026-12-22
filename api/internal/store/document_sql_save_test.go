package store

import (
	"context"
	"errors"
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
	write := func(title string) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		journalScalePut(t, tx, ws, "documents", id, domain.Document{ID: id, Title: title, Creator: f.data.Viewer})
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	write("peer")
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
	}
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
	if err := f.Logout(ctx, token); err != nil {
		t.Fatal(err)
	}
	update := DocumentCollaborationUpdate{ID: "collab_" + ws, DocumentID: id, Data: []byte{0, 0}, CreatedAt: time.Now().UTC()}
	ok, err := f.AppendDocumentBodyDelta(WithDocumentBodySession(ctx, token), ws, id, f.data.Viewer.ID, epoch, update)
	if ok || !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expired append ok=%t err=%v", ok, err)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM document_body_delta_receipts WHERE update_id=?", update.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("receipts=%d err=%v", count, err)
	}
}
