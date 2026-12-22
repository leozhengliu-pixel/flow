package store

import (
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// At the writer's session query a competing session owner must still be
// able to lock the document and epoch. At the epoch query it must no longer
// be able to take the session. NOWAIT makes a reversed pair fail without
// relying on which transaction the database chooses as a deadlock victim.
func TestDocumentSessionLockOrder(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires row locks")
	}
	for _, path := range []string{"attachment-id", "attachment-slug", "editor"} {
		t.Run(path, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ws, actor := f.data.Workspace.URLKey, f.data.Viewer
			const id = "document_point_00"
			seedDocumentPointDocuments(t, f, time.Now().UTC())
			_, token, err := f.Login(t.Context(), f.data.Viewer.Email, "p09-fixture-password")
			if err != nil {
				t.Fatal(err)
			}
			if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
				t.Fatalf("prepare ready=%v err=%v", report.Ready, err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			var session, epoch bool
			ctx := WithSQLStatementObserver(ContextWithActor(t.Context(), actor), func(query string) {
				if !strings.Contains(query, " FOR ") {
					return
				}
				atSession := strings.Contains(query, "FROM auth_sessions WHERE token_hash=")
				atEpoch := strings.Contains(query, "FROM workspace_authz_epochs WHERE workspace_id=")
				if !atSession && !atEpoch {
					return
				}
				other, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer other.Rollback()
				probe := func(row, sql string, blocked bool, args ...any) {
					t.Helper()
					var one int
					err := other.QueryRowContext(t.Context(), "SELECT 1 FROM "+sql+" FOR UPDATE NOWAIT", args...).Scan(&one)
					code := DatabaseErrorCode(err)
					if !blocked && err != nil || blocked && code != "postgres_55P03" && code != "mysql_3572" {
						t.Fatalf("%s lock, want blocked=%t, got %v", row, blocked, err)
					}
				}
				probe("session", "auth_sessions WHERE token_hash=?", atEpoch, tokenHash(token))
				if atSession {
					probe("document", "workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", false, ws, id)
					probe("epoch", "workspace_authz_epochs WHERE workspace_id=?", false, f.data.Workspace.ID)
					probe("account", "auth_users WHERE id=?", true, actor.ID)
					session = true
				} else {
					epoch = true
				}
			})
			if path == "editor" {
				ctx = WithDocumentUpdateWrite(ctx, DocumentUpdateWriteRequest{Ref: id, EditorSave: true, EditorSessionToken: token})
				ctx = WithMutationScope(ctx, MutationScope{Resources: []string{id}})
				ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
				err = view.MutateWorkspace(ctx, ws, "document.updated", id, nil, func(data *domain.Bootstrap) error {
					data.Documents[0].Title = "Edited"
					return nil
				})
			} else {
				ref := id
				if path == "attachment-slug" {
					ref = "slug-" + id
				}
				ctx = WithDocumentAttachmentAuthority(ctx, f.data.Workspace.ID, actor.ID, token)
				err = view.AppendDocumentAttachment(ctx, ws, ref, "upload", func(data *domain.Bootstrap) error {
					return appendFencedFile(t, data, "upload")
				})
			}
			if err != nil || !session || !epoch {
				t.Fatalf("session=%t epoch=%t err=%v", session, epoch, err)
			}
		})
	}
}
