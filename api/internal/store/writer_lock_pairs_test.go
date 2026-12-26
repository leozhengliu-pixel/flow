package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func pairMetadataRow(ws, field, id string) rowLock {
	return rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", []any{ws, field, id}}
}

func pairIssueRow(ws, id string) rowLock {
	return rowLock{"SELECT id FROM issue_records WHERE workspace_key=? AND id=?", []any{ws, id}}
}

// Run the writer up to its first wait on the peer. Complete the peer's
// locking read before releasing its first row. Check both possible victims,
// including an attempt that the writer successfully retried.
func checkWriterPair(t *testing.T, f scaleFixture, first, second rowLock, write func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(scaleResourceOutputContext(t), 30*time.Second)
	defer cancel()
	ctx, trace := newMutationTrace(ctx, time.Now())
	if f.dialect == "sqlite" {
		if err := write(ctx); err != nil {
			t.Fatal(err)
		}
		return
	}
	requireWhileRowLocked(t, f, first, func(peer *sqlTx) error {
		var key any
		return peer.QueryRowContext(ctx, second.query+" FOR UPDATE", second.args...).Scan(&key)
	}, func() error { return write(ctx) })
	for _, stage := range trace.stages {
		if stage.name == "deadlock-retry" {
			t.Fatal("writer needed a deadlock retry")
		}
	}
}

func TestWriterPairRenameLabelJob(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, nil, nil)
	ctx, ws, id := t.Context(), f.data.Workspace.URLKey, idgen.New("job_")
	if _, err := f.db.ExecContext(ctx, "INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,data) VALUES(?,?,?,?,?)", id, ws, PostCommitCascadeIssueLabels, int64(0), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if f.dialect == "sqlite" {
		tx := beginFenceTx(t, f.SQLiteStore)
		if err := lockProgressJobsForMove(ctx, tx, ws); err != nil {
			t.Fatal(err)
		}
		return
	}
	requireWhileRowLocked(t, f, pairIssueRow(ws, issue.ID), func(move *sqlTx) error {
		err := lockProgressJobsForMove(ctx, move, ws)
		if errors.Is(err, ErrConcurrentWrite) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = move.ExecContext(ctx, "UPDATE post_commit_jobs SET workspace_key=? WHERE workspace_key=?", ws+"-new", ws)
		if err == nil {
			return errors.New("move did not decline the claimed job")
		}
		return err
	}, func() error {
		worker, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			return err
		}
		defer worker.Rollback()
		var one int
		if err := worker.QueryRowContext(ctx, "SELECT 1 FROM post_commit_jobs WHERE id=? AND workspace_key=? FOR UPDATE", id, ws).Scan(&one); err != nil {
			return err
		}
		rows, err := f.lockIssueLabelProjections(ctx, worker, ws, []string{issue.ID}, false)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
		}
		return rows.Err()
	})
}

func TestWriterPairSettingsIssue(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, nil, nil)
	ws, team := f.data.Workspace.URLKey, issue.Team.ID
	checkWriterPair(t, f, pairMetadataRow(ws, "teamSettings", team), pairIssueRow(ws, issue.ID), func(ctx context.Context) error {
		ctx = WithTeamIssueCascade(WithColdWork(ctx, "settings cascade"), func(*domain.Bootstrap) []string { return []string{team} })
		return f.MutateWorkspace(ctx, ws, "team.settings_updated", team, nil, func(data *domain.Bootstrap) error {
			if len(data.Issues) != 1 || data.Issues[0].ID != issue.ID {
				return errors.New("missing cascade issue")
			}
			settings := data.TeamSettings[team]
			settings.Access = "private"
			settings.DetailedHistory = !settings.DetailedHistory
			data.TeamSettings[team] = settings
			return nil
		})
	})
}

func TestWriterPairAttachmentPolicy(t *testing.T) {
	f, _, ws, _ := attachmentFenceFixture(t)
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT(workspace_id) DO NOTHING", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	epoch, err := f.documentBodySocketEpoch(t.Context(), f.db, ws)
	if err != nil {
		t.Fatal(err)
	}
	checkWriterPair(t, f, pairMetadataRow(ws, "documents", fencedAttachmentID), epochRow(f), func(ctx context.Context) error {
		ctx = WithDocumentAttachmentAuthority(WithColdWork(ctx, "attachment fallback"), f.data.Workspace.ID, f.data.Viewer.ID, "")
		ctx, err := WithAttachmentKeyEpoch(ctx, epoch, nil)
		if err != nil {
			return err
		}
		return f.MutateWorkspace(ctx, ws, "document.attachment_created", fencedAttachmentID, nil, func(data *domain.Bootstrap) error {
			for i := range data.Documents {
				d := &data.Documents[i]
				if d.ID == fencedAttachmentID {
					d.Attachments = append(d.Attachments, domain.Attachment{ID: "ordered"})
					return nil
				}
			}
			return errors.New("missing attachment document")
		})
	})
}

func TestWriterPairThreadIssue(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0]
	for _, op := range f.operations(issue) {
		if op.event == "comment.deleted" {
			checkWriterPair(t, f.scaleFixture, pairMetadataRow(f.ws, "threadSubscriptions", issue.ID+"-watch"), pairIssueRow(f.ws, issue.ID), func(ctx context.Context) error {
				return f.run(t, ctx, issue, op, false)
			})
			return
		}
	}
	t.Fatal("missing comment deletion")
}

func TestWriterPairLinkedDocumentProject(t *testing.T) {
	f, view, ws := lockOrderFixture(t)
	create := projectLinkCreate(view, ws, "linked-document", []string{summaryProjectID}, time.Now().UTC())
	checkWriterPair(t, f, pairMetadataRow(ws, "projects", summaryProjectID), epochRow(f), create)
}

func TestWriterPairDocumentIssue(t *testing.T) {
	const id = "linked-document"
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, []domain.Document{{ID: id, IssueID: "p21-issue", Title: "Before", Version: 1}})
	view, ws := documentPointView(t, f), f.data.Workspace.URLKey
	edit := documentPointWrite(view, ws, documentPointEdit{ref: id, title: "After", projects: []string{}}, time.Now().UTC())
	checkWriterPair(t, f, pairMetadataRow(ws, "documents", id), pairIssueRow(ws, issue.ID), func(ctx context.Context) error {
		return edit(WithDocumentSubscriberValidation(ctx))
	})
}

func TestWriterPairCycleProjectFields(t *testing.T) {
	f, _, ws := lockOrderFixture(t)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "cycle fixture"), ws, "test.cycle", "", nil, func(data *domain.Bootstrap) error {
		data.Cycles = append(data.Cycles, domain.Cycle{ID: "retired-cycle", TeamID: data.Teams[0].ID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,'teamSettings',0) ON CONFLICT(workspace_key,field) DO NOTHING", ws); err != nil {
		t.Fatal(err)
	}
	field := rowLock{"SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='teamSettings'", []any{ws}}
	checkWriterPair(t, f, field, epochRow(f), func(ctx context.Context) error {
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return writeMetadataRecordChanges(ctx, tx, ws, newIssueReferences(f.data), []metadataRecordChange{
			{field: "teamSettings", key: "child", insert: true, raw: []byte(`{"teamId":"child","parentTeamId":"parent"}`)},
			{field: "cycles", key: "retired-cycle", drop: true},
		})
	})
}

// Lock the policy row while a summary takes its version fences. Whichever
// transaction has to retry must complete, and the edit must commit once.
func TestWriterPairProjectPolicy(t *testing.T) {
	for _, kind := range []string{"root", "users"} {
		t.Run(kind, func(t *testing.T) {
			f, view, ws := lockOrderFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			ctx, trace := newMutationTrace(ctx, time.Now())
			write := func() error {
				return editSummary(summaryEditContext(ctx, f.data.Viewer), view, ws, "ordered", nil)
			}
			if f.dialect == "sqlite" {
				if err := write(); err != nil {
					t.Fatal(err)
				}
				return
			}
			query := "SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'"
			if kind == "users" {
				query = "SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='users'"
				if _, err := f.db.ExecContext(ctx, "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,'users',0) ON CONFLICT(workspace_key,field) DO NOTHING", ws); err != nil {
					t.Fatal(err)
				}
			}
			var result error
			var done chan struct{}
			err := f.membershipWrite(ctx, func(ctx context.Context, peer *sqlTx) error {
				if _, err := lockAuthzEpochRow(ctx, peer, f.data.Workspace.ID, authzEpochExclusive); err != nil {
					return err
				}
				if done == nil {
					done = make(chan struct{})
					go func() {
						defer close(done)
						result = write()
					}()
					if !awaitRowLockWait(t, f.SQLiteStore, done) {
						t.Fatalf("missing project wait: %v", result)
					}
				}
				var version int64
				return peer.QueryRowContext(ctx, query+" FOR UPDATE", ws).Scan(&version)
			})
			if err != nil {
				t.Fatal(err)
			}
			<-done
			if result != nil {
				t.Fatal(result)
			}
			retries := 0
			for _, stage := range trace.stages {
				if stage.name == "deadlock-retry" {
					retries++
				}
			}
			var events int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?", f.data.Workspace.ID, summaryProjectID).Scan(&events); err != nil || retries != 1 || events != 1 {
				t.Fatalf("retries=%d events=%d err=%v", retries, events, err)
			}
		})
	}
}

func TestWriterPairLabelIssue(t *testing.T) {
	for _, mode := range []string{"batch", "single"} {
		t.Run(mode, func(t *testing.T) {
			f := newIssueRowFixture(t)
			const label = "ci-label-1"
			input := domain.IssueUpdateInput{LabelIDs: &[]string{label}}
			checkWriterPair(t, f.scaleFixture, pairMetadataRow(f.workspace, "labels", label), pairIssueRow(f.workspace, f.issue.ID), func(ctx context.Context) error {
				ctx = ContextWithActor(ctx, f.data.Viewer)
				if mode == "single" {
					_, err := f.update(ctx, input, func(_ *domain.Bootstrap, issue *domain.Issue) error {
						issue.Labels = []domain.IssueLabel{{ID: label}}
						return nil
					})
					return err
				}
				ctx = ContextWithIssueBatchUpdate(WithIssueRecordMutations(ctx, f.issue.ID), input)
				payload := domain.BatchIssueUpdateInput{IssueIDs: []string{f.issue.ID}, Update: input}
				return f.view.mutateBoundedIssueBatch(ctx, f.workspace, "issue.batch_updated", payload, func(data *domain.Bootstrap) (string, error) {
					data.Issues[0].Labels = []domain.IssueLabel{{ID: label}}
					return idgen.New("issue_batch_"), nil
				})
			})
		})
	}
}

func TestWriterPairTemplateParent(t *testing.T) {
	f, p := projectIssueFixture(t)
	ws, project := f.data.Workspace.URLKey, *p.input.ProjectID
	parent := domain.Issue{ID: "template-parent", Identifier: "TPL-1", Number: 1, Version: 1, Title: "Parent", Team: f.data.Teams[0], State: f.data.States[0], Creator: f.data.Viewer, Project: &domain.ProjectSummary{ID: project}, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	p.input.ProjectID, p.input.TemplateID, p.input.ParentID = nil, "project-template", &parent.ID
	p.input.StateID = &parent.State.ID
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "template fixture"), ws, "test.template", "", nil, func(data *domain.Bootstrap) error {
		data.Issues = append(data.Issues, parent)
		data.IssueTemplates = append(data.IssueTemplates, domain.IssueTemplate{ID: p.input.TemplateID, ProjectID: project})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.store = coldIncrementalReloadedView(t, f, ws)
	checkWriterPair(t, f, pairMetadataRow(ws, "projects", project), pairIssueRow(ws, parent.ID), func(ctx context.Context) error {
		_, err := p.create(ContextWithActor(ctx, f.data.Viewer), func(data *domain.Bootstrap) error {
			created := &data.Issues[len(data.Issues)-1]
			created.Project, created.ParentID = parent.Project, &parent.ID
			return nil
		})
		return err
	})
}

func TestWriterPairWebhookRoot(t *testing.T) {
	for _, mode := range []string{"health", "failure"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			const id = "webhook_ordered"
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "webhook fixture"), ws, "test.hook", id, nil, func(data *domain.Bootstrap) error {
				data.Webhooks = []domain.Webhook{{ID: id, Enabled: true, URL: "https://example.test/event", TeamRestriction: "all"}}
				data.WebhookFailureEvents = nil
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "failure" {
				rootCollection(t, f.SQLiteStore, ws, "webhookFailureEvents", []byte("null"))
			}
			scaleCompleteWorkspaceCatalog(t, f, ws)
			view := coldIncrementalReloadedView(t, f, ws)
			root := rowLock{"SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'", []any{ws}}
			hook := pairMetadataRow(ws, "webhooks", id)
			if mode == "health" {
				hook = rowLock{"SELECT v.version FROM workspace_metadata_records m JOIN record_versions v ON v.workspace_key=m.workspace_key AND v.field=m.field AND v.record_key=m.record_key WHERE m.workspace_key=? AND m.field='webhooks' AND m.record_key=?", []any{ws, id}}
			}
			checkWriterPair(t, f, hook, root, func(ctx context.Context) error {
				var handled bool
				var err error
				now := time.Now().UTC()
				if mode == "health" {
					handled, err = view.TryWebhookHealth(ctx, ws, id, &now)
				} else {
					handled, err = view.tryWebhookFailure(ctx, ws, domain.WebhookFailureEvent{ID: "first-failure", WebhookID: id, CreatedAt: now}, 503)
				}
				if err == nil && !handled {
					return errors.New("worker declined the webhook")
				}
				return err
			})
		})
	}
}

// A project writer must remain queued while overlapping readers finish.
// The summary has the same requirement during a policy change.
func TestProjectWaitsForPolicyHolders(t *testing.T) {
	for _, action := range []string{"create", "summary"} {
		t.Run(action, func(t *testing.T) {
			f, view, ws := lockOrderFixture(t)
			ctx, cancel := context.WithTimeout(ContextWithActor(t.Context(), f.data.Viewer), 30*time.Second)
			defer cancel()
			const id = "waiting-project"
			write := func() error {
				if action == "create" {
					return pointProjectCreate(ctx, view, ws, id, nil)
				}
				return editSummary(summaryEditContext(ctx, f.data.Viewer), view, ws, "waited", nil)
			}
			if f.dialect == "sqlite" {
				if err := write(); err != nil {
					t.Fatal(err)
				}
			} else {
				mode, count := authzEpochShared, 2
				if action == "summary" {
					mode, count = authzEpochExclusive, 1
				}
				var holders []*sqlTx
				for range count {
					tx := beginFenceTx(t, f.SQLiteStore)
					if _, err := lockAuthzEpochRow(ctx, tx, f.data.Workspace.ID, mode); err != nil {
						t.Fatal(err)
					}
					holders = append(holders, tx)
				}
				done := make(chan struct{})
				var result error
				go func() {
					defer close(done)
					result = write()
				}()
				for _, holder := range holders {
					if !awaitRowLockWait(t, f.SQLiteStore, done) {
						t.Fatalf("project finished with policy still held: %v", result)
					}
					if err := holder.Commit(); err != nil {
						t.Fatal(err)
					}
				}
				<-done
				if result != nil {
					t.Fatal(result)
				}
			}
			if action == "create" {
				if got := documentPointStoredProject(t, f, id); got.ID != id {
					t.Fatal("missing created project")
				}
			} else if got := documentPointStoredProject(t, f, summaryProjectID); got.Summary != "waited" {
				t.Fatal("missing summary")
			}
		})
	}
}

// A row-backed deletion queues progress without changing the project's
// membership on any surviving issue. It can finish under a project edit.
func TestIssueDeleteQueuesProgressWithBusyProject(t *testing.T) {
	f, p := projectIssueFixture(t)
	ws, wid := f.data.Workspace.URLKey, f.data.Workspace.ID
	n, err := p.create(p.bind(t), projectIssueCallback)
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("issue_%d", n)
	d := issueDeleteFixture{issueCreateFixture: p, selection: IssueDeleteSelection{ID: id, Principal: f.data.Viewer.ID, KeepChildren: true}}
	ctx, cancel := context.WithTimeout(ContextWithActor(t.Context(), f.data.Viewer), 10*time.Second)
	defer cancel()
	access, err := p.store.ResolveAccess(ctx, ws, f.data.Viewer.ID, nil)
	if err != nil || access.WorkspaceID != wid || access.AuthzEpoch == "" {
		t.Fatalf("family policy: %v", err)
	}
	ctx = WithIssueFamilyAccess(WithIssueRecordMutations(ctx, id), access, p.token, nil)
	jobs := func() int {
		var count int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?", ws, PostCommitProjectProgress).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := jobs()
	if f.dialect != "sqlite" {
		peer := beginFenceTx(t, f.SQLiteStore)
		row := pairMetadataRow(ws, "projects", summaryProjectID)
		if err := lockRows(ctx, peer, row.query+" FOR UPDATE", row.args...); err != nil {
			t.Fatal(err)
		}
		defer peer.Rollback()
	}
	if err := d.remove(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if added := jobs() - before; added != 1 {
		t.Fatalf("progress jobs added=%d", added)
	}
}

func TestIssueProgressBeforePolicy(t *testing.T) {
	for _, path := range []string{"delete", "scoped", "full", "image", "image root"} {
		t.Run(path, func(t *testing.T) {
			f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
			ws := f.data.Workspace.URLKey
			if _, err := f.db.ExecContext(t.Context(), "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT(workspace_id) DO NOTHING", f.data.Workspace.ID); err != nil {
				t.Fatal(err)
			}
			epoch, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
			if err != nil || epoch == "" {
				t.Fatalf("policy: %v", err)
			}
			var view *SQLiteStore
			first, later := pairMetadataRow(ws, "projects", issue.Project.ID), epochRow(f)
			if path == "image" || path == "image root" {
				view = documentPointView(t, f)
				if path == "image root" {
					first = rowLock{"SELECT workspace_key FROM workspace_states WHERE workspace_key=?", []any{ws}}
					later = pairIssueRow(ws, issue.ID)
				}
			}
			checkWriterPair(t, f, first, later, func(ctx context.Context) error {
				ctx = WithExpectedAuthzEpoch(WithColdWork(ctx, "issue progress"), epoch)
				event := "issue.updated"
				switch path {
				case "image", "image root":
					id := issue.Project.ID
					date := time.Now().UTC().Format("2006-01-02")
					profile := &portfolioProjectImage{ref: id, input: domain.ProjectMutationInput{StartDate: &date}}
					return view.mutateBoundedScopedImageFull(withMutationAggregateID(ctx, id), ws, "project.updated", profile.input, profile, func(data *domain.Bootstrap) (string, error) {
						if len(data.Projects) != 1 || data.Projects[0].ID != id {
							return "", errors.New("missing project")
						}
						data.Projects[0].StartDate = &date
						return id, nil
					})
				case "delete":
					ctx = WithIssueRecordMutations(ctx, issue.ID)
					event = "issue.deleted"
				case "scoped":
					ctx = WithMutationScope(ctx, MutationScope{IssueIDs: []string{issue.ID}})
				}
				return f.MutateWorkspace(ctx, ws, event, issue.ID, nil, func(data *domain.Bootstrap) error {
					if len(data.Issues) != 1 || data.Issues[0].ID != issue.ID {
						return errors.New("missing project issue")
					}
					if path == "delete" {
						data.Issues = nil
					} else {
						data.Issues[0].State = domain.WorkflowState{ID: "p21-completed", TeamID: issue.Team.ID, Name: "Completed", Type: "completed"}
						data.Issues[0].Version++
					}
					return nil
				})
			})
		})
	}
}

func TestEmptyIssueFrameEpoch(t *testing.T) {
	f, _, ws := lockOrderFixture(t)
	epoch, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
	if err != nil || epoch == "" {
		t.Fatalf("policy: %v", err)
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	ctx := WithExpectedAuthzEpoch(t.Context(), epoch)
	if err := checkExpectedAuthzEpoch(ctx, tx, f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	var batch legacyIssueFrameWriteBatch
	if err := batch.write(ctx, tx, ws); err != nil {
		t.Fatal(err)
	}
	if f.dialect != "sqlite" && tx.expectedEpoch == nil {
		t.Fatal("empty issue batch consumed the epoch check")
	}
}
