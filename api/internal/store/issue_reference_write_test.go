package store

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueMoveRechecksAttachedDocuments(t *testing.T) {
	for _, mode := range []string{"single", "batch"} {
		t.Run(mode, func(t *testing.T) {
			f := newIssueRowCopyFixture(t, false)
			issue := f.seedIssue(t, "move-with-doc", 9451, nil)
			f.reloadView(t)
			update := domain.IssueUpdateInput{TeamID: &f.teamB.ID}
			ctx := WithIssueRenumbering(ContextWithActor(t.Context(), f.member))
			if mode == "single" {
				ctx = WithIssueRenumbering(f.authCtx(t))
			}
			scans, locks := 0, 0
			attached := false
			ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if scans == 1 && !attached && f.dialect != "sqlite" {
					attached = true
					f.seedAttachedDoc(t, "move-doc", issue.ID, "")
				}
				if strings.HasPrefix(q, "SELECT record_key FROM ") && len(args) > 1 && args[1] == "documents" && !strings.Contains(q, "FOR UPDATE") {
					scans++
				}
				if strings.Contains(q, "FROM issue_records") && strings.Contains(q, "FOR UPDATE") {
					locks++
				}
			})
			stop := errors.New("move callback")
			check := func() error {
				if f.dialect != "sqlite" && (!attached || locks < 2 || scans < 3) {
					t.Errorf("move reached callback with scans=%d issue locks=%d attached=%t", scans, locks, attached)
				}
				if mode == "single" && scans < 2 {
					t.Error("missing second document read")
				}
				return stop
			}
			var err error
			if mode == "single" {
				_, err = f.view.UpdateIssueRecord(ctx, f.workspace, issue.ID, nil, IssueMutationScope{Payload: update}, func(*domain.Bootstrap, *domain.Issue) error { return check() })
			} else {
				ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
				ctx = ContextWithIssueBatchUpdate(WithIssueRecordMutations(ctx, issue.ID), update)
				err = f.view.mutateBoundedIssueBatch(ctx, f.workspace, "issue.batch_updated", domain.BatchIssueUpdateInput{IssueIDs: []string{issue.ID}, Update: update}, func(*domain.Bootstrap) (string, error) { return "", check() })
			}
			if !errors.Is(err, stop) {
				t.Fatalf("move: %v", err)
			}
		})
	}
}

// A document written past the journal is not in the catalog of relations. A move
// must still find it, or its previous team could go on reading it.
func TestIssueMoveFindsUncataloguedDocument(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "move-uncatalogued", 9461, nil)
	f.seedAttachedDoc(t, "uncatalogued-doc", issue.ID, "")
	f.reloadView(t)
	ctx := WithIssueRenumbering(f.authCtx(t))
	if result, err := f.db.ExecContext(t.Context(), `DELETE FROM metadata_catalog_relations WHERE workspace_key=? AND field='documents' AND relation='issueId'`, f.workspace); err != nil {
		t.Fatal(err)
	} else if n, err := result.RowsAffected(); err != nil || n == 0 {
		t.Fatalf("removed %d relations: %v", n, err)
	}
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')`, f.workspace); err != nil {
		t.Fatal(err)
	}
	stop, found := errors.New("move callback"), false
	_, err := f.view.UpdateIssueRecord(ctx, f.workspace, issue.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{TeamID: &f.teamB.ID}}, func(data *domain.Bootstrap, _ *domain.Issue) error {
		found = slices.ContainsFunc(data.Documents, func(doc domain.Document) bool { return doc.ID == "uncatalogued-doc" })
		return stop
	})
	if !errors.Is(err, stop) || !found {
		t.Fatalf("move found the attached document %t: %v", found, err)
	}
}

func TestIssueCreateSelectedReferences(t *testing.T) {
	for _, mode := range []string{"default", "fallback", "labels", "template"} {
		t.Run(mode, func(t *testing.T) {
			f, p := projectIssueFixture(t)
			ws := f.data.Workspace.URLKey
			p.input.ProjectID, p.input.StateID = nil, nil
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.create_defaults", "", nil, func(data *domain.Bootstrap) error {
				settings := data.TeamSettings[p.input.TeamID]
				settings.TeamID, settings.DefaultStateID = p.input.TeamID, "ci-state-0"
				if mode == "fallback" {
					// A team workflow supersedes the shared default. The first
					// state by position, name and ID need not be stored first.
					settings.DefaultStateID = "state_backlog"
					for _, id := range []string{"ready-b", "ready-a"} {
						data.States = append(data.States, domain.WorkflowState{ID: id, TeamID: p.input.TeamID, Name: "Ready", Type: "unstarted", Position: 1})
					}
				}
				data.TeamSettings[p.input.TeamID] = settings
				data.IssueTemplates = append(data.IssueTemplates, domain.IssueTemplate{ID: "create-template", StateID: "ci-state-1", LabelIDs: []string{"ci-label-0"}})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			p.store = coldIncrementalReloadedView(t, f, ws)
			ctx := ContextWithActor(t.Context(), f.data.Viewer)
			state := "ci-state-0"
			switch mode {
			case "default":
				ctx = p.bind(t)
			case "fallback":
				ctx = p.bind(t)
				state = "ready-a"
			case "labels":
				p.input.LabelIDs = []string{"ci-label-0"}
			case "template":
				p.input.TemplateID = "create-template"
				state = "ci-state-1"
			}
			if mode == "fallback" {
				ctx = WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
					if strings.HasPrefix(query, "SELECT field,record_key FROM workspace_metadata_records") && strings.HasSuffix(query, " FOR SHARE NOWAIT") {
						if len(args) != 3 || args[1] != "states" || args[2] != state {
							t.Error("expected only the workflow fallback in the lock plan")
						}
					}
				})
			}
			stop := errors.New("selected")
			_, err := p.create(ctx, func(data *domain.Bootstrap) error {
				if f.dialect != "sqlite" {
					probe := func(field, key string) {
						tx := beginFenceTx(t, f.SQLiteStore)
						defer tx.Rollback()
						var id string
						err := tx.QueryRowContext(t.Context(), "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=? FOR UPDATE NOWAIT", ws, field, key).Scan(&id)
						if !errors.Is(workflowLockError(tx, err), ErrConcurrentWrite) {
							t.Errorf("expected shared lock on %s/%s, got %v", field, key, err)
						}
					}
					probe("states", state)
					if mode == "labels" || mode == "template" {
						probe("labels", "ci-label-0")
					}
				}
				return stop
			})
			if !errors.Is(err, stop) {
				t.Fatalf("create: %v", err)
			}
		})
	}
}
