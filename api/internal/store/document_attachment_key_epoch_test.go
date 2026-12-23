package store

import (
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestPointDocumentAttachmentKeyEpoch(t *testing.T) {
	for _, mode := range []string{"live", "expired", "revoked-before-write", "revoked-in-callback", "revoked-before-slug"} {
		t.Run(mode, func(t *testing.T) {
			f, view, workspace, ctx := attachmentFenceFixture(t)
			key := domain.APIKey{
				ID: "attachment-key", CreatorID: f.data.Viewer.ID, Scopes: []string{"read", "write"},
				SecretHash: tokenHash("attachment-test-key"), CreatedAt: time.Now().UTC(),
			}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "attachment credential fixture"), workspace, "api_key.created", key.ID, nil, func(data *domain.Bootstrap) error {
				data.APIKeys = append(data.APIKeys, key)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := view.ReloadWorkspace(ctx, workspace); err != nil {
				t.Fatal(err)
			}
			epoch, err := view.DocumentBodySocketEpoch(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			auth, err := view.AuthenticateAPIKeyRecord(ctx, workspace, key.SecretHash, nil)
			if err != nil || auth.Key.ID != key.ID || auth.User.ID != key.CreatorID {
				t.Fatalf("expected a live key at admission: %v", err)
			}
			ctx = WithDocumentAttachmentAuthority(ctx, auth.Workspace.ID, auth.User.ID, "")
			expires := auth.Key.ExpiresAt
			if mode == "expired" {
				// Model a passed deadline at commit without sleeping or changing SQL.
				past := time.Unix(1, 0)
				expires = &past
			}
			ctx, err = WithAttachmentKeyEpoch(ctx, epoch, expires, false)
			if err != nil {
				t.Fatal(err)
			}

			revoke := func() {
				t.Helper()
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "attachment key revocation"), workspace, "api_key.revoked", key.ID, nil, func(data *domain.Bootstrap) error {
					for i := range data.APIKeys {
						if data.APIKeys[i].ID == key.ID {
							now := time.Now().UTC()
							data.APIKeys[i].RevokedAt = &now
							return nil
						}
					}
					return errors.New("missing attachment key")
				}); err != nil {
					t.Fatal(err)
				}
				if current, err := f.DocumentBodySocketEpoch(t.Context(), workspace); err != nil || current == epoch {
					t.Fatalf("revocation did not advance the authority stamp: %v", err)
				}
			}
			ref := fencedAttachmentID
			if mode == "revoked-before-slug" {
				ref = "attachment-slug"
			}
			if mode == "revoked-before-write" || mode == "revoked-before-slug" {
				revoke()
			}
			var calls, published int
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.Type == "document.attachment_created" {
					published++
				}
			})
			err = view.AppendDocumentAttachment(ctx, workspace, ref, "upload", func(data *domain.Bootstrap) error {
				calls++
				if err := appendFencedFile(t, data, "upload"); err != nil {
					return err
				}
				if mode == "revoked-in-callback" && calls == 1 {
					revoke()
				}
				return nil
			})
			want := 0
			if mode == "live" {
				want = 1
				if err != nil || calls != 1 {
					t.Errorf("live key: calls=%d err=%v", calls, err)
				}
			} else if !errors.Is(err, ErrAuthForbidden) {
				t.Errorf("expected permission denial, got %v", err)
			}
			if mode == "revoked-in-callback" && calls == 0 || mode == "revoked-before-slug" && calls != 0 {
				t.Errorf("unexpected callback count %d", calls)
			}
			var persisted int
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.attachment_created'", f.data.Workspace.ID).Scan(&persisted); err != nil {
				t.Fatal(err)
			}
			saved := readFencedAttachment(t, f, workspace, fencedAttachmentID).Attachments
			if len(saved) != 1+want || saved[0].ID != "existing" || want == 1 && saved[1].ID != "upload" || persisted != want || published != want {
				t.Fatalf("attachments=%d persisted=%d published=%d want new=%d", len(saved), persisted, published, want)
			}
		})
	}
}
