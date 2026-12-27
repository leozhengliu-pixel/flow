package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// The MySQL journal's AFTER DELETE condition reads workspace_states.
// Only that shared read may prevent an exclusive probe of the root.
func probeRecordOnlyRoot(ctx context.Context, peer *sqlTx, ws string, deleting bool) error {
	const root = "SELECT workspace_key FROM workspace_states WHERE workspace_key=?"
	err := lockRows(ctx, peer, root+" FOR UPDATE NOWAIT", ws)
	if deleting && peer.dialect == "mysql" && DatabaseErrorCode(err) == "mysql_3572" &&
		(!peer.database.appCapture.Load() || peer.database.captureTriggers.Load()) {
		return lockRows(ctx, peer, root+" FOR SHARE NOWAIT", ws)
	}
	return err
}

// Check that the writer has left the root free up to the DELETE itself.
func checkRootBeforeDelete(t *testing.T, f scaleFixture, ws string) {
	t.Helper()
	peer, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err == nil {
		defer peer.Rollback()
		err = probeRecordOnlyRoot(t.Context(), peer, ws, false)
	}
	if err != nil {
		t.Errorf("root before delete: %v", err)
	}
}

func TestMetadataDeltaRootLockOnce(t *testing.T) {
	f, _, ws := lockOrderFixture(t)
	epoch, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	before := scaleColdTeamNative(t, f.SQLiteStore, ws)
	for _, name := range []string{"workspace", "workspace and settings"} {
		t.Run(name, func(t *testing.T) {
			after := before
			after.Workspace.Name += " changed"
			if name == "workspace and settings" {
				after.WorkspaceSettings.WelcomeMessage += " changed"
			}
			reads, locks := 0, 0
			ctx := WithSQLStatementObserver(WithExpectedAuthzEpoch(WithColdWork(t.Context(), "root lock"), epoch), func(q string) {
				if strings.Contains(q, "FROM workspace_states WHERE workspace_key=?") {
					reads++
					if strings.Contains(q, "FOR UPDATE") {
						locks++
					}
				}
			})
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := checkExpectedAuthzEpoch(ctx, tx, f.data.Workspace.ID); err != nil {
				t.Fatal(err)
			}
			if written, err := f.writeWorkspaceMetadataDelta(ctx, tx, ws, before, &after); err != nil || !written {
				t.Fatalf("write delta: written=%t err=%v", written, err)
			}
			if f.dialect == "sqlite" {
				if locks != 0 || name == "workspace and settings" && reads != 1 {
					t.Fatalf("root reads=%d locks=%d", reads, locks)
				}
			} else if locks != 1 {
				t.Fatalf("root locks=%d, want one", locks)
			}
		})
	}
}

func TestMetadataDeltaLockOrderScope(t *testing.T) {
	for _, action := range []string{"edit", "project", "insert conflict", "peer insert", "remove"} {
		t.Run(action, func(t *testing.T) {
			f, _, ws := lockOrderFixture(t)
			epoch, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			before := scaleColdTeamNative(t, f.SQLiteStore, ws)
			after := before
			after.Labels = slices.Clone(before.Labels)
			i := slices.IndexFunc(before.Labels, func(l domain.IssueLabel) bool { return l.ID == "ci-label-0" })
			switch action {
			case "project":
				after.Projects = slices.Clone(before.Projects)
				j := slices.IndexFunc(before.Projects, func(p domain.Project) bool { return p.ID == "ci-project-00" })
				after.Projects[j].Name += " updated"
			case "edit":
				after.Labels[i].Name += " updated"
			case "remove":
				after.Labels = slices.Delete(after.Labels, i, i+1)
			case "peer insert":
				if f.dialect == "sqlite" {
					t.Skip("one writer")
				}
				label := before.Labels[i]
				label.ID = "competing-label"
				after.Labels = append(after.Labels, label)
			case "insert conflict":
				before.Labels = slices.Delete(slices.Clone(before.Labels), i, i+1)
				after.Labels[i].Name += " competing"
			}
			statements := 0
			inserted, deleting := false, false
			ctx := WithSQLStatementObserver(WithExpectedAuthzEpoch(WithColdWork(t.Context(), "lock scope"), epoch), func(q string) {
				statements++
				if f.dialect == "mysql" && action == "remove" && strings.HasPrefix(q, "DELETE FROM workspace_metadata_records ") {
					checkRootBeforeDelete(t, f, ws)
					deleting = true
				}
				// Publish a new key after the ordered read but before the epoch check.
				if action == "peer insert" && !inserted && strings.Contains(q, "FROM workspace_authz_epochs") && strings.Contains(q, "FOR UPDATE") {
					peerCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
					defer cancel()
					peer, err := f.db.BeginTx(peerCtx, f.recordTxOptions())
					if err != nil {
						t.Fatal(err)
					}
					defer peer.Rollback()
					label := after.Labels[len(after.Labels)-1]
					label.Name = "peer"
					journalScalePut(t, peer, ws, "labels", label.ID, label)
					if err := peer.Commit(); err != nil {
						t.Fatalf("peer insert: %v", err)
					}
					inserted = true
				}
			})
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := checkExpectedAuthzEpoch(ctx, tx, f.data.Workspace.ID); err != nil {
				t.Fatal(err)
			}
			_, err = f.writeWorkspaceMetadataDelta(ctx, tx, ws, before, &after)
			t.Logf("%s through delta statements=%d", action, statements)
			if action == "peer insert" && !inserted {
				t.Fatalf("did not reach the epoch check: %v", err)
			}
			if action == "insert conflict" || inserted {
				if !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("insert over existing key: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if f.dialect != "sqlite" {
				root := beginFenceTx(t, f.SQLiteStore)
				err := probeRecordOnlyRoot(t.Context(), root, ws, deleting)
				root.Rollback()
				if err != nil {
					t.Errorf("workspace root: %v", err)
				}
				for _, q := range []string{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key='ci-label-1'", "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key='ci-project-01'"} {
					peer := beginFenceTx(t, f.SQLiteStore)
					err := lockRows(t.Context(), peer, q+" FOR UPDATE NOWAIT", ws)
					peer.Rollback()
					if err != nil {
						t.Errorf("unrelated lock %s: %v", q, err)
					}
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s through commit statements=%d", action, statements)
		})
	}
}

func TestIssueDeleteLockOrderPeers(t *testing.T) {
	for _, action := range []string{"delete", "root", "issue", "document", "settings", "inline", "unrelated inline"} {
		t.Run(action, func(t *testing.T) {
			d := newIssueDeleteFixture(t, nil)
			if action != "delete" && d.store.dialect == "sqlite" {
				t.Skip("one writer")
			}
			ws, id := d.data.Workspace.URLKey, d.selection.ID
			const doc = "document_delete_peer"
			now := time.Now().UTC()
			projectLinkWrite(t, projectLinkCreate(d.store, ws, doc, nil, now))
			if strings.HasSuffix(action, "inline") {
				err := d.store.MutateWorkspace(WithColdWork(t.Context(), "inline deletion fixture"), ws, "test.events", id, nil, func(data *domain.Bootstrap) error {
					data.SLAEvents = []domain.SLAEvent{{ID: strings.Repeat("x", 192), IssueID: "peer-1", Type: "started", CreatedAt: now}}
					if action == "inline" {
						data.SLAEvents = append(data.SLAEvents, domain.SLAEvent{ID: "linked", IssueID: id, Type: "started", CreatedAt: now})
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if rolloutCollectionShapes(t, d.store, ws)["slaEvents"] != "" {
					t.Fatal("events were not inline")
				}
			}
			if rolloutCollectionShapes(t, d.store, ws)["trash"] != "array" {
				t.Fatal("expected record-backed trash")
			}
			tx, err := d.store.db.BeginTx(t.Context(), d.store.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			for n := range 2 {
				issue := domain.Issue{ID: fmt.Sprintf("peer-%d", n), Identifier: fmt.Sprintf("PEER-%d", 9001+n), Number: 9001 + n, Title: "peer", Version: 1, Creator: d.data.Viewer, Team: d.data.Teams[0], State: d.data.States[0], CreatedAt: now, UpdatedAt: now}
				if n == 0 {
					issue.ParentID = &id
				}
				if err := d.store.writeIssueRecord(t.Context(), tx, ws, issue); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			// Bind against the epoch after creating the document and both issues.
			d.ctx, err = d.store.WithIssueDeleteSession(d.ctx, ws, d.data.Workspace.ID, d.token, d.selection, allowProjectFixtureMethod)
			if err != nil {
				t.Fatal(err)
			}
			peer := coldIncrementalReloadedView(t, scaleFixture{d.store.testViewOwner, d.data}, ws)
			stop := errors.New("peer committed")
			statements := 0
			ctx := WithSQLStatementObserver(WithMetadataOutputOwner(d.ctx, func(close func()) bool { t.Cleanup(close); return true }), func(string) { statements++ })
			err = d.store.DeleteIssueScoped(ctx, ws, d.selection, map[string]string{"id": id}, func(_ domain.Bootstrap, target domain.Issue) bool { return target.ID == id || target.ID == "peer-0" }, func(data *domain.Bootstrap, children []string) error {
				if len(data.Issues) != 2 || !slices.Contains(children, "peer-0") {
					return fmt.Errorf("family not loaded: %v", children)
				}
				if action == "inline" {
					if len(data.SLAEvents) != 1 || data.SLAEvents[0].ID != "linked" {
						return errors.New("missing inline event")
					}
					probe := beginFenceTx(t, peer)
					err := lockRows(t.Context(), probe, "SELECT workspace_key FROM workspace_states WHERE workspace_key=? FOR UPDATE NOWAIT", ws)
					probe.Rollback()
					if !databaseLockWait(err) && DatabaseErrorCode(err) != "mysql_3572" {
						return fmt.Errorf("inline root reservation: %v", err)
					}
					data.SLAEvents = nil
				}
				if action == "delete" || action == "inline" {
					for _, issue := range data.Issues {
						data.Trash = append(data.Trash, domain.TrashEntry{ID: "trash_" + issue.ID, ResourceType: "issue", ResourceID: issue.ID, DeletedAt: now})
						delete(data.Comments, issue.ID)
						delete(data.Activities, issue.ID)
					}
					data.Issues = nil
					return nil
				}
				// The delete holds its family and content locks throughout the callback.
				other, cancel := context.WithTimeout(ContextWithActor(scaleResourceOutputContext(t), d.data.Viewer), 3*time.Second)
				defer cancel()
				if action == "root" || action == "unrelated inline" {
					probe := beginFenceTx(t, peer)
					defer probe.Rollback()
					if err := lockRows(other, probe, "SELECT workspace_key FROM workspace_states WHERE workspace_key=? FOR UPDATE NOWAIT", ws); err != nil {
						return fmt.Errorf("family deletion held root: %w", err)
					}
					return stop
				}
				if action == "settings" {
					var root bool
					other = WithSQLStatementObserver(other, func(q string) {
						if strings.Contains(q, "FROM workspace_states WHERE workspace_key=?") && strings.HasSuffix(q, "FOR UPDATE") {
							root = true
						}
					})
					err := peer.MutateWorkspaceScoped(other, ws, "workspace.settings_updated", "", nil, MetadataRecordScope{Fields: []string{"workspaceSettings"}}, func(data *domain.Bootstrap) error {
						data.WorkspaceSettings.RestrictFileUploads = !data.WorkspaceSettings.RestrictFileUploads
						return nil
					})
					if err != nil || !root {
						return fmt.Errorf("settings write root=%v err=%v", root, err)
					}
					return stop
				}
				title := "unrelated edit"
				if action == "issue" {
					got, err := peer.UpdateIssueRecord(other, ws, "peer-1", nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}, func(_ *domain.Bootstrap, current *domain.Issue) error { current.Title = title; return nil })
					if err != nil {
						return fmt.Errorf("issue edit: %w", err)
					}
					if got.Title != title {
						return errors.New("issue title not saved")
					}
				} else {
					out := &residentWriteOutcome{}
					req := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: doc, EditorSave: true}}
					handled, err := peer.writeResidentDocument(withMutationAggregateID(other, doc), ws, "document.updated", nil, req, func(data *domain.Bootstrap) (string, error) { data.Documents[0].Title = title; return doc, nil }, false, out)
					if err != nil || !handled || !out.written {
						return fmt.Errorf("document save handled=%v written=%v err=%v", handled, out.written, err)
					}
				}
				return stop
			})
			if action == "delete" || action == "inline" {
				t.Logf("family delete statements=%d", statements)
				if err != nil {
					t.Fatal(err)
				}
				if action == "inline" {
					events := string(inlineWriterField(t, d.store, ws, "slaEvents"))
					if strings.Contains(events, `"linked"`) || !strings.Contains(events, strings.Repeat("x", 192)) {
						t.Fatal("expected only the unrelated event to remain")
					}
				}
			} else if !errors.Is(err, stop) {
				t.Fatalf("paused deletion: %v", err)
			}
		})
	}
}

func TestWorkflowIssueCountLockOrderTail(t *testing.T) {
	d := newIssueDeleteFixture(t, nil)
	f, ws := d.store, d.data.Workspace.URLKey
	var writes int
	var early bool
	committing := false
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "SELECT COUNT(*) FROM issue_records WHERE") && !committing {
			early = true
		}
		if strings.HasPrefix(q, "INSERT INTO issue_collection_counts") {
			writes++
		}
	})
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range 2 {
		if err := writeWorkflowRunIssueTotals(ctx, tx, ws, i+1, 0); err != nil {
			t.Fatal(err)
		}
	}
	if f.dialect != "sqlite" {
		ctx, cancel := context.WithTimeout(d.ctx, 3*time.Second)
		defer cancel()
		if err := d.remove(ctx, nil); err != nil {
			t.Fatalf("peer deletion: %v", err)
		}
	}
	committing = true
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var total, actual int
	if err := f.db.QueryRowContext(t.Context(), "SELECT total,(SELECT COUNT(*) FROM issue_records WHERE workspace_key=?) FROM issue_collection_counts WHERE workspace_key=?", ws, ws).Scan(&total, &actual); err != nil || total != actual {
		t.Errorf("after workflow commit total=%d actual=%d err=%v", total, actual, err)
	}
	if early {
		t.Error("issue total read before the commit tail")
	}
	if writes != 2 {
		t.Errorf("queued two totals, wrote %d", writes)
	}
}

// Once the collections have their shapes, these writes only need the
// canonical records. Check the root lock mode while waiting for the epoch.
func TestOAuthRecordOnlyLockOrder(t *testing.T) {
	for _, action := range []string{"install", "uninstall", "grant", "revoke"} {
		t.Run(action, func(t *testing.T) {
			f, view, ws := lockOrderFixture(t)
			if f.dialect == "sqlite" {
				t.Skip("one writer")
			}
			ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "lock scope")
			app := domain.ApplicationInstallation{ClientID: "scope", Name: "Scope", InstalledBy: f.data.Viewer.ID, Scopes: []string{"read"}, Active: true, TeamIDs: []string{f.data.Teams[0].ID}}
			grant := func(client string) error {
				_, err := view.CreateOAuthAuthorizationGrant(ctx, "code-"+client, domain.OAuthAuthorizationCode{ClientID: client, UserID: f.data.Viewer.ID, WorkspaceKey: ws, Scopes: app.Scopes, ExpiresAt: time.Now().Add(time.Hour)}, domain.OAuthAuthorization{ID: "grant-" + client}, nil)
				return err
			}
			var installed domain.ApplicationInstallation
			var err error
			switch action {
			case "uninstall":
				installed, err = view.InstallApplication(ctx, ws, app, "")
			case "grant", "revoke":
				err = grant("initial")
			}
			if err != nil {
				t.Fatal(err)
			}
			var deleting atomic.Bool
			if f.dialect == "mysql" && action == "uninstall" {
				ctx = WithSQLStatementObserver(ctx, func(q string) {
					if strings.HasPrefix(q, "DELETE FROM team_memberships ") {
						checkRootBeforeDelete(t, f, ws)
						deleting.Store(true)
					}
				})
			}
			requireWhileRowLocked(t, f, epochRow(f), func(peer *sqlTx) error {
				return probeRecordOnlyRoot(t.Context(), peer, ws, deleting.Load())
			}, func() error {
				switch action {
				case "install":
					_, err = view.InstallApplication(ctx, ws, app, "")
				case "uninstall":
					_, err = view.UninstallApplication(ctx, ws, installed.ID)
				case "grant":
					return grant("another")
				case "revoke":
					return view.RevokeOAuthAuthorizationRecords(ctx, ws, "grant-initial", f.data.Viewer.ID)
				}
				return err
			})
		})
	}
}
