package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func checkEditorBinding(t *testing.T, view *SQLiteStore, ws string, ctx context.Context, request DocumentUpdateWriteRequest, title string, want error) {
	t.Helper()
	principal, prepared, calls := false, 0, 0
	ctx = WithSQLStatementObserver(withMutationAggregateID(ctx, request.Ref), func(q string) {
		if strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id") {
			principal = true
		}
	})
	request.PrepareEditorSave = func(_ context.Context, _ domain.Bootstrap, epoch string) error {
		prepared++
		if (epoch != "") != request.InstalledCopy {
			t.Errorf("%s: unexpected save source", title)
		}
		return nil
	}
	out := &residentWriteOutcome{}
	handled, err := view.writeResidentDocument(ctx, ws, "document.updated", nil, &documentUpdateImageProfile{request: request}, func(data *domain.Bootstrap) (string, error) {
		calls++
		data.Documents[0].Title = title
		return request.Ref, nil
	}, false, out)
	n := 0
	if want == nil {
		n = 1
	}
	if !principal || !handled || !errors.Is(err, want) || prepared != n || calls != n || out.written != (want == nil) {
		t.Fatalf("%s installed=%t principal=%t handled=%t prepared=%d calls=%d written=%t err=%v", title, request.InstalledCopy, principal, handled, prepared, calls, out.written, err)
	}
}

func TestDocumentSaveAdmissionScope(t *testing.T) {
	f := newKeptIndexFixture(t)
	user := f.data.Viewer
	token := scaleSessionFor(t, f.SQLiteStore, user)
	for _, installed := range []bool{true, false} {
		current := admittedAuthority(t, f.view, f.ws, user.ID, token, 30*24*time.Hour, nil)
		for _, name := range []string{"workspace", "id", "session", "epoch", "current"} {
			a := *current
			req := DocumentUpdateWriteRequest{Ref: "ci-doc-2", EditorSave: true, InstalledCopy: installed, EditorSessionToken: token}
			want := ErrAuthForbidden
			switch name {
			case "workspace":
				a.workspace += "-other"
			case "id":
				a.workspaceID += "-other"
			case "session":
				req.EditorSessionToken = ""
			case "epoch":
				a.epoch += "-old"
				want = ErrResourceAccessChanged
			case "current":
				want = nil
			}
			ctx := WithWriteAuthority(ContextWithActor(scaleResourceOutputContext(t), user), &a)
			title := name
			if installed {
				title += " installed"
			}
			checkEditorBinding(t, f.view, f.ws, ctx, req, title, want)
		}
	}
}

func TestDocumentFoldEditorPrincipal(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	actor := f.data.Viewer
	token := scaleSessionFor(t, f.SQLiteStore, actor)
	const ref = "ci-doc-0"
	for _, suspended := range []bool{false, true} {
		var want error
		if suspended {
			if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, actor.ID); err != nil {
				t.Fatal(err)
			}
			want = ErrAuthForbidden
		}
		for _, name := range []string{"workspace", "document", "session"} {
			head := DocumentBodyDeltaHead{Workspace: ws, RecordID: ref}
			req := DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}
			switch name {
			case "workspace":
				head.Workspace += "-other"
			case "document":
				head.RecordID += "-other"
			case "session":
				req.EditorSessionToken = token
			}
			checkEditorBinding(t, view, ws, WithDocumentFoldActor(scaleResourceOutputContext(t), head, actor), req, name, want)
		}
	}
}
