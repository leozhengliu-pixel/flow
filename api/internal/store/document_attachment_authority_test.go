package store

import (
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestPointDocumentAttachmentSessionFence(t *testing.T) {
	for _, mode := range []string{"live", "logout-in-callback", "wrong-workspace"} {
		t.Run(mode, func(t *testing.T) {
			f, view, workspace, ctx := attachmentFenceFixture(t)
			session, token, err := f.Login(t.Context(), f.data.Viewer.Email, "p09-fixture-password")
			if err != nil {
				t.Fatal(err)
			}
			if session.User.ID != f.data.Viewer.ID {
				t.Fatal("session does not match fixture actor")
			}
			id := f.data.Workspace.ID
			if mode == "wrong-workspace" {
				id += "-old"
			}
			ctx = WithDocumentAttachmentAuthority(ctx, id, session.User.ID, token)
			var callbacks, events int
			view.SetRealtimeSink(func(_ string, ev domain.RealtimeEvent) {
				if ev.Type == "document.attachment_created" {
					events++
				}
			})
			err = view.AppendDocumentAttachment(ctx, workspace, fencedAttachmentID, "upload", func(data *domain.Bootstrap) error {
				callbacks++
				if mode == "logout-in-callback" && callbacks == 1 {
					if err := f.Logout(t.Context(), token); err != nil {
						t.Fatal(err)
					}
				}
				return appendFencedFile(t, data, "upload")
			})
			wantEvents := 0
			if mode == "live" {
				wantEvents = 1
			}
			if mode == "live" && err != nil || mode != "live" && !errors.Is(err, ErrAuthForbidden) {
				t.Fatalf("unexpected result %v", err)
			}
			if mode == "wrong-workspace" && callbacks != 0 || mode != "wrong-workspace" && callbacks != 1 {
				t.Errorf("callbacks=%d", callbacks)
			}
			saved := readFencedAttachment(t, f, workspace, fencedAttachmentID).Attachments
			if len(saved) != 1+wantEvents || saved[0].ID != "existing" || wantEvents == 1 && saved[1].ID != "upload" || events != wantEvents {
				t.Fatalf("saved=%d events=%d want new=%d", len(saved), events, wantEvents)
			}
		})
	}
}

func TestDocumentAttachmentRootBeforeEpoch(t *testing.T) {
	f, view, ws, ctx := attachmentFenceFixture(t)
	requireLockOrder(t, f, rowLock{"SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'", []any{ws}}, epochRow(f), func() error {
		return view.AppendDocumentAttachment(ctx, ws, fencedAttachmentID, "ordered", func(data *domain.Bootstrap) error { return appendFencedFile(t, data, "ordered") })
	})
}
