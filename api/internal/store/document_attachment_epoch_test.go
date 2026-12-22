package store

import (
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Probe from a second connection just before the metadata UPDATE. At this
// point the trigger cannot have upgraded a shared lock yet.
func probeAttachmentEpoch(t *testing.T, view *SQLiteStore, workspaceID string, exclusive bool) {
	t.Helper()
	check := func(clause string, blocked bool) {
		t.Helper()
		tx, err := view.db.BeginTx(t.Context(), view.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var value int64
		err = tx.QueryRowContext(t.Context(), "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?"+clause+" NOWAIT", workspaceID).Scan(&value)
		code := DatabaseErrorCode(err)
		if blocked {
			if code != "postgres_55P03" && code != "mysql_3572" {
				t.Errorf("epoch lock%s unexpectedly passed or failed differently: %v", clause, err)
			}
		} else if err != nil {
			t.Errorf("second shared reader refused: %v", err)
		}
	}
	check(" FOR SHARE", exclusive)
	check(" FOR UPDATE", true)
}

func TestPointDocumentAttachmentEpochMode(t *testing.T) {
	for _, path := range []string{"id", "slug", "id-missing"} {
		t.Run(path, func(t *testing.T) {
			f := journalScaleDatabase(t)
			workspace, wsid := f.data.Workspace.URLKey, f.data.Workspace.ID
			const id = "document_point_00"
			ref := id
			if path == "slug" {
				ref = "slug-" + id
			}
			seedDocumentPointDocuments(t, f, time.Now().UTC())
			if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
				t.Fatalf("prepare ready=%v err=%v", report.Ready, err)
			}
			view := coldIncrementalReloadedView(t, f, workspace)
			initial := readFencedAttachment(t, f, workspace, id)
			if initial.Creator.ID == "" || len(initial.Permissions) != 0 {
				t.Fatal("expected unmaterialized creator permission")
			}
			epoch := func() string {
				t.Helper()
				value, err := readAuthzEpoch(t.Context(), f.db, wsid)
				if err != nil {
					t.Fatal(err)
				}
				return value
			}
			for i, file := range []string{"first", "second", "missing"} {
				missing := file == "missing" || path == "id-missing" && i == 0
				if missing {
					if _, err := f.db.ExecContext(t.Context(), "DELETE FROM workspace_authz_epochs WHERE workspace_id=?", wsid); err != nil {
						t.Fatal(err)
					}
				}
				before := epoch()
				var documentLocked, shared, exclusive, inserted, relocked, probed bool
				var callbackBeforeLock bool
				ctx := WithSQLStatementObserver(ContextWithActor(t.Context(), f.data.Viewer), func(q string) {
					switch {
					case strings.Contains(q, "FROM workspace_metadata_records WHERE workspace_key=? AND field=") && strings.Contains(q, "FOR UPDATE"):
						documentLocked = true
					case strings.HasPrefix(q, "INSERT INTO workspace_authz_epochs"):
						if missing && i == 0 && view.dialect == "mysql" && strings.Contains(rewriteSQL(q, "mysql"), "INSERT IGNORE") {
							t.Error("an epoch-changing writer must not upgrade a duplicate-key shared lock")
						}
						if !inserted && view.dialect != "sqlite" && missing {
							// Let another writer win the row initialization. The losing
							// INSERT must not be mistaken for a successful epoch check.
							if _, err := f.db.ExecContext(t.Context(), "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0)", wsid); err != nil {
								t.Fatal(err)
							}
						}
						inserted = true
					case strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id="):
						if view.dialect != "sqlite" && !strings.Contains(q, "FOR ") {
							return
						}
						if view.dialect != "sqlite" && !documentLocked {
							t.Error("locked epoch before document")
						}
						relocked = relocked || inserted
						shared = shared || strings.Contains(q, "FOR SHARE")
						exclusive = exclusive || strings.Contains(q, "FOR UPDATE")
					case strings.HasPrefix(q, "UPDATE workspace_metadata_records SET data="):
						if !probed && view.dialect != "sqlite" {
							probed = true
							probeAttachmentEpoch(t, view, wsid, i == 0)
						}
					}
				})
				err := view.AppendDocumentAttachment(ctx, workspace, ref, file, func(data *domain.Bootstrap) error {
					callbackBeforeLock = !documentLocked
					if len(data.Documents) != 1 || len(data.Documents[0].Permissions) == 0 {
						t.Fatal("missing creator permission in callback")
					}
					return appendFencedFile(t, data, file)
				})
				if err != nil {
					t.Fatalf("append %s: %v", file, err)
				}
				after := epoch()
				doc := readFencedAttachment(t, f, workspace, id)
				t.Logf("%s grants=%d epoch changed=%t shared=%t exclusive=%t inserted=%t relocked=%t", file, len(doc.Permissions), before != after, shared, exclusive, inserted, relocked)
				if len(doc.Permissions) != 1 || len(doc.Attachments) != i+1 || doc.Attachments[i].ID != file || (before != after) != (i == 0) {
					t.Fatalf("incorrect grant, epoch or attachment on %s", file)
				}
				if missing && (!inserted || !relocked) {
					t.Error("missing epoch was not initialized and rechecked")
				}
				if view.dialect != "sqlite" {
					if !probed || exclusive != (i == 0) || shared != (i > 0) {
						t.Errorf("wrong pre-update epoch mode on %s", file)
					}
					if callbackBeforeLock != (path != "slug") {
						t.Errorf("unexpected attachment path for %s", ref)
					}
				}
			}
		})
	}
}
