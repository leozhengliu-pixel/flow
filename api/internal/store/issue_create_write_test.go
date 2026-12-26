package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueCreatePolicyMatchesPinnedGeneration(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	view, err := f.BoundedMetadataViewForTesting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	view.metadataResidency.requireCoverage = true
	if err := view.reloadResidentWorkspaceLogical(context.WithValue(ctx, optimisticResidentReloadKey{}, true), workspace, true); err != nil {
		t.Fatal(err)
	}
	read, found, err := view.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		t.Fatalf("installed metadata: found=%t err=%v", found, err)
	}
	defer read.Close()
	resident, scope, release, err := read.IssueCreatePolicy(ctx, f.data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// A newer logical-only generation cannot reuse the older resident policy.
	r := view.metadataResidency
	r.mu.Lock()
	stamp := r.stamps[workspace]
	r.stamps[workspace] = copyStamp{workspaceID: stamp.workspaceID, revision: stamp.revision - 1}
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.stamps[workspace] = stamp
		r.mu.Unlock()
	})
	pinned, pinnedScope, closePinned, err := read.IssueCreatePolicy(ctx, f.data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer closePinned()
	if !reflect.DeepEqual(pinned, resident) || !reflect.DeepEqual(pinnedScope, scope) {
		t.Fatal("resident and pinned create policy differed")
	}
}

func TestIssueCreatePublicationReusesCertifiedPolicy(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	view, err := f.BoundedMetadataViewForTesting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	view.metadataResidency.requireCoverage = true
	if err := view.reloadResidentWorkspaceLogical(context.WithValue(ctx, optimisticResidentReloadKey{}, true), workspace, true); err != nil {
		t.Fatal(err)
	}
	view.writeMu.Lock()
	defer view.writeMu.Unlock()
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	for _, name := range []string{"unchanged", "lagging-policy", "changed-policy", "uncertified-base"} {
		t.Run(name, func(t *testing.T) {
			var preflights int
			ctx := WithSQLStatementObserver(t.Context(), func(query string) {
				if strings.Contains(query, "AND NOT (") && strings.Contains(query, "ORDER BY field,record_key LIMIT 1") {
					preflights++
				}
			})
			tx, err := view.db.BeginTx(ctx, view.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
				t.Fatal(err)
			}
			base, err := readMetadataStamp(ctx, tx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := source.Transform(ctx, func(field string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
				if name == "changed-policy" && field == "workspace" {
					changed := f.data.Workspace
					changed.Name = "Candidate workspace"
					return metadataAggregateNativeNode{reflect.ValueOf(changed)}, true, nil
				}
				return metadataAggregateStoredNode{node}, false, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if name == "uncertified-base" {
				base.revision++
			}
			if name == "lagging-policy" {
				// Logical-only writers advance the source without installing policy.
				old := view.metadataResidency.stamps[workspace]
				view.metadataResidency.stamps[workspace] = copyStamp{workspaceID: old.workspaceID, revision: old.revision - 1}
				t.Cleanup(func() { view.metadataResidency.stamps[workspace] = old })
			}
			publication, err := view.prepareIssueCreatePublication(ctx, tx, workspace, source, candidate, base)
			if err != nil {
				candidate.Release()
				t.Fatal(err)
			}
			defer publication.Close()
			if reused := publication.owner == nil; reused != (name == "unchanged") {
				t.Fatalf("reused policy = %t for %s", reused, name)
			}
			if scanned := preflights != 0; scanned != (name == "changed-policy" || name == "uncertified-base") {
				t.Fatalf("scanned canonical policy = %t for %s", scanned, name)
			}
			if name == "changed-policy" && publication.policy.Workspace.Name != "Candidate workspace" {
				t.Fatal("policy did not reflect the candidate")
			}
			if (name == "unchanged" || name == "lagging-policy") && !reflect.DeepEqual(publication.policy, view.workspaces[workspace]) {
				t.Fatal("publication policy did not match the source generation")
			}
			if err := publication.Install(); !errors.Is(err, ErrBoundedMetadataCoverage) {
				t.Fatal("installed an uncommitted candidate", err)
			}
		})
	}
}

func TestIssueCreateSingleRowIndexPreimages(t *testing.T) {
	f := journalScaleDatabase(t)
	repo := documentPointView(t, f)
	workspace := f.data.Workspace.URLKey
	for _, name := range []string{"fresh", "orphan", "existing", "large preimage", "deleted label"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC()
			issue := domain.Issue{ID: "create-" + name, Identifier: "CREATE-" + name, Number: 1,
				Title: "Created", Version: 1, Team: f.data.Teams[0], State: f.data.States[0], Creator: f.data.Viewer,
				CreatedAt: now, UpdatedAt: now, Labels: []domain.IssueLabel{{ID: "create-label"}}}
			switch name {
			case "orphan":
				if _, err := repo.db.ExecContext(ctx, `INSERT INTO issue_label_records(workspace_key,issue_id,label_id) VALUES(?,?,'orphan-label')`, workspace, issue.ID); err != nil {
					t.Fatal(err)
				}
			case "existing", "large preimage":
				prior := issue
				prior.Title = "Previous"
				prior.Labels = []domain.IssueLabel{{ID: "old-label"}}
				if name == "large preimage" {
					prior.Description = strings.Repeat("x", 70<<10)
				}
				if err := repo.ImportIssues(ctx, workspace, []domain.Issue{prior}); err != nil {
					t.Fatal(err)
				}
				issue.Version++
			case "deleted label":
				if _, err := repo.db.ExecContext(ctx, `INSERT INTO issue_label_tombstones(workspace_key,label_id,first_label_value,suggested_field) VALUES(?,?,?,?)`,
					workspace, "deleted", indexKey("deleted"), indexKey("suggestedLabel:deleted")); err != nil {
					t.Fatal(err)
				}
				issue.Labels = []domain.IssueLabel{{ID: "deleted"}}
			}
			var probes, indexReads int
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if strings.HasPrefix(query, "SELECT EXISTS(SELECT 1 FROM issue_search_documents") {
					probes++
				}
				if strings.HasPrefix(query, "SELECT issue_id,label_id FROM issue_label_records") {
					indexReads++
				}
			})
			ctx = withIssueRecordWriteAdmission(withCriticalAdmission(ctx), repo)
			tx, err := repo.db.BeginTx(ctx, repo.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			rows := repo.newIssueMutationRows(tx, workspace)
			defer rows.Close()
			err = repo.writeIssueCreateRows(ctx, tx, workspace, rows, []domain.Issue{issue}, f.data)
			if name == "deleted label" {
				if !errors.Is(err, ErrConcurrentWrite) || probes != 1 || indexReads != 0 {
					t.Fatalf("deleted label with %d probes and %d old index reads: %v", probes, indexReads, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if (probes == 1) != (name == "fresh" || name == "orphan") || (indexReads == 1) != (name != "fresh") {
				t.Fatalf("got %d probes and %d old index reads", probes, indexReads)
			}
			var count int
			var label string
			err = repo.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(label_id),'') FROM issue_label_records WHERE workspace_key=? AND issue_id=?`,
				workspace, issue.ID).Scan(&count, &label)
			if err != nil || count != 1 || label != "create-label" {
				t.Fatalf("issue label count = %d, label = %q: %v", count, label, err)
			}
			version, deleted, err := repo.RecordVersion(ctx, workspace, RecordKey{Kind: "issues", ID: issue.ID})
			if err != nil || deleted || version == "" {
				t.Fatalf("issue journal version = %q, deleted = %t: %v", version, deleted, err)
			}
		})
	}
	if repo.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("issue row write leaked work")
	}
}

func TestScaleProjectLinkedIssueCreateBudget(t *testing.T) {
	metadataLogicalSpoolCounting.Store(true)
	t.Cleanup(func() {
		metadataLogicalSpoolCounting.Store(false)
	})
	at := time.Now().UTC()
	measure := func(t *testing.T, count int) (projectLinkWriteCost, int64) {
		f := journalScaleDatabase(t)
		view := documentPointView(t, f)
		workspace := f.data.Workspace.URLKey
		projects := documentPointProjects(count, 150, at.AddDate(0, 0, -150))
		lead := f.data.Viewer
		lead.Via = &domain.ActorBot{ID: "hidden-attribution"}
		for i := range projects {
			projects[i].Lead = &lead
		}
		if err := view.SeedDocumentBudgetProjectsForTesting(t.Context(), workspace, projects); err != nil {
			t.Fatal(err)
		}
		project, other := projects[0], projects[count-1]
		untouched := documentPointStoredProject(t, f, other.ID)
		team, state := f.data.Teams[0], f.data.States[0]
		events := 0
		view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
			if event.Type == "issue.created" {
				events++
			}
		})
		create := func(repo *SQLiteStore, id string, wantPlans int64, wantCallbacks, wantIssues int) projectLinkWriteCost {
			t.Helper()
			plans := legacyMetadataPointPlans.Load()
			calls := 0
			cost := projectLinkWrite(t, func(ctx context.Context) error {
				input := domain.IssueCreateInput{TeamID: team.ID, ProjectID: &project.ID, Title: id}
				ctx = WithIssueRecordMutations(ContextWithActor(ctx, f.data.Viewer))
				return repo.MutateWorkspaceWithAggregate(ctx, workspace, "issue.created", input, func(data *domain.Bootstrap) (string, error) {
					calls++
					if len(data.Projects) != 1 || data.Projects[0].ID != project.ID {
						return "", fmt.Errorf("create did not select the linked project")
					}
					if lead := data.Projects[0].Lead; lead == nil || lead.ID != project.Lead.ID || lead.Via != nil {
						return "", fmt.Errorf("create did not apply the project snapshot projection")
					}
					data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: "BUDGET-" + id, Number: data.NextIssueNumber,
						Title: input.Title, Version: 1, Team: team, State: state, Creator: data.Viewer,
						Project: &domain.ProjectSummary{ID: project.ID, Name: project.Name}, CreatedAt: at, UpdatedAt: at})
					return id, nil
				})
			})
			if planned := legacyMetadataPointPlans.Load() - plans; calls != wantCallbacks || planned != wantPlans {
				t.Fatalf("%s ran %d callbacks and %d point plans, want %d and %d", id, calls, planned, wantCallbacks, wantPlans)
			}
			runProjectProgressFixture(t, repo, workspace)
			if saved := documentPointStoredProject(t, f, project.ID); len(saved.IssueCountHistory) == 0 ||
				saved.IssueCountHistory[len(saved.IssueCountHistory)-1].Value != float64(wantIssues) {
				t.Fatalf("%s did not persist progress for %d issues", id, wantIssues)
			}
			if got := documentPointStoredProject(t, f, other.ID); !reflect.DeepEqual(got, untouched) {
				t.Fatal("create rewrote an unrelated project")
			}
			if repo.WorkspaceMetadataDecodes() != 0 || repo.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("create decoded the workspace or leaked work")
			}
			return cost
		}
		create(view, "warm", 0, 1, 1)
		cost := create(view, "measured", 0, 1, 2)
		read, found, err := view.BeginInstalledMetadataRead(t.Context(), workspace)
		if err != nil || !found {
			t.Fatal(found, err)
		}
		field, _, _ := metadataLogicalField("projects")
		frame := read.source.fields[field]
		index := frame.documentProjectIndex()
		read.Close()
		if index == nil || len(index.rows) != count {
			t.Fatal("create did not publish the project index")
		}
		if count == 40 {
			peer := documentPointView(t, f)
			refused := false
			f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
				if refused {
					return
				}
				var jobs int
				if err := tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?`, workspace, PostCommitProjectProgress).Scan(&jobs); err != nil {
					t.Errorf("check staged progress jobs: %v", err)
					return
				}
				if jobs > 0 {
					refused = true
					tx.writeErr = ErrConcurrentWrite
				}
			}})
			t.Cleanup(func() { f.db.commitHooks.Store(nil) })
			create(view, "refused", 0, 2, 3)
			f.db.commitHooks.Store(nil)
			if !refused {
				t.Fatal("refusal hook did not fire on the first create attempt")
			}
			create(peer, "stale", 0, 1, 4)
			if events != 3 || countIssueRows(t, view, workspace) != 4 {
				t.Fatalf("create retry changed event or issue counts: %d events", events)
			}
		}
		return cost, frame.size
	}
	var small, large projectLinkWriteCost
	var smallBytes, largeBytes int64
	t.Run("40_projects", func(t *testing.T) { small, smallBytes = measure(t, 40) })
	t.Run("400_projects", func(t *testing.T) { large, largeBytes = measure(t, 400) })
	if t.Failed() {
		return
	}
	t.Logf("project bytes %d -> %d, SQL statements %d -> %d, written %d -> %d bytes, spool reads %d -> %d bytes",
		smallBytes, largeBytes, small.statements, large.statements, small.written, large.written, small.read, large.read)
	if small.statements != large.statements || large.written > small.written+256 {
		t.Fatal("unrelated projects increased SQL statements or write bytes")
	}
	// Project selection must not reread unrelated project bodies.
	if large.read-small.read > (largeBytes-smallBytes)/16 {
		t.Fatal("create read unrelated project bodies")
	}
	t.Run("project_session_refusal_retry", func(t *testing.T) {
		f, p := projectIssueFixture(t)
		ws := p.data.Workspace.URLKey
		refused := false
		f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
			if refused {
				return
			}
			var jobs int
			if err := tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?`, ws, PostCommitProjectProgress).Scan(&jobs); err != nil {
				t.Errorf("check staged progress jobs: %v", err)
				return
			}
			if jobs > 0 {
				refused = true
				tx.writeErr = ErrConcurrentWrite
			}
		}})
		t.Cleanup(func() { f.db.commitHooks.Store(nil) })
		calls := 0
		n, err := p.create(p.bind(t), func(data *domain.Bootstrap) error {
			calls++
			return projectIssueCallback(data)
		})
		f.db.commitHooks.Store(nil)
		if err != nil || !refused || calls != 2 || n == 0 || p.events.Load() != 1 {
			t.Fatalf("refused=%v calls=%d n=%d events=%d err=%v", refused, calls, n, p.events.Load(), err)
		}
		var jobs, issues int
		if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?", ws, PostCommitProjectProgress).Scan(&jobs); err != nil || jobs != 1 {
			t.Fatalf("progress jobs=%d err=%v", jobs, err)
		}
		if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=?", ws, fmt.Sprintf("issue_%d", n)).Scan(&issues); err != nil || issues != 1 {
			t.Fatalf("issues=%d err=%v", issues, err)
		}
	})
}

func TestScaleIssueCreateStaleProjectPlan(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	view, peer := documentPointView(t, f), documentPointView(t, f)
	at := time.Now().UTC()
	projects := documentPointProjects(2048, 2, at.AddDate(0, 0, -2))
	if err := view.SeedDocumentBudgetProjectsForTesting(t.Context(), workspace, projects); err != nil {
		t.Fatal(err)
	}
	// Start the two writers on the same installed generation.
	source, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	peer.installMetadataLogicalSource(workspace, source)
	project := projects[len(projects)-1]
	untouched := documentPointStoredProject(t, f, projects[0].ID)
	create := func(repo *SQLiteStore, id string) int64 {
		work := repo.metadataResidency.work
		charges := func() int64 {
			work.mu.Lock()
			defer work.mu.Unlock()
			return work.holderAdmissions
		}
		before := charges()
		cost := projectLinkWrite(t, func(ctx context.Context) error {
			ctx, _ = WithInteractiveWrite(ctx, time.Time{})
			ctx = WithIssueRecordMutations(ContextWithActor(ctx, f.data.Viewer))
			input := domain.IssueCreateInput{TeamID: f.data.Teams[0].ID, ProjectID: &project.ID, Title: id}
			return repo.MutateWorkspaceWithAggregate(ctx, workspace, "issue.created", input, func(data *domain.Bootstrap) (string, error) {
				if len(data.Projects) != 1 || data.Projects[0].ID != project.ID {
					return "", fmt.Errorf("expected only the referenced project")
				}
				data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: "PLAN-" + id, Number: data.NextIssueNumber,
					Title: id, Version: 1, Team: f.data.Teams[0], State: f.data.States[0], Creator: data.Viewer,
					Project: &domain.ProjectSummary{ID: project.ID, Name: project.Name}, CreatedAt: at, UpdatedAt: at})
				return id, nil
			})
		})
		count := charges() - before
		t.Logf("%s: %d work admissions under lock, %d SQL statements", id, count, cost.statements)
		return count
	}
	fresh := create(view, "fresh")
	runProjectProgressFixture(t, view, workspace)
	stamp, err := readMetadataStamp(t.Context(), f.db, workspace)
	if err != nil || source.Stamp() == stamp {
		t.Fatalf("expected the second writer to have a stale generation: %v", err)
	}
	stale := create(peer, "stale")
	runProjectProgressFixture(t, peer, workspace)
	if saved := documentPointStoredProject(t, f, project.ID); len(saved.IssueCountHistory) == 0 || saved.IssueCountHistory[len(saved.IssueCountHistory)-1].Value != 2 {
		t.Fatal("lost a peer's progress")
	}
	if got := documentPointStoredProject(t, f, projects[0].ID); !reflect.DeepEqual(got, untouched) {
		t.Fatal("rewrote an unrelated project")
	}
	// The collection-wide proof can be unavailable even though the linked
	// project is unambiguous and backed by a record.
	current, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	field, _, _ := metadataLogicalField("projects")
	index := current.fields[field].documentProjectIndex()
	if index == nil {
		t.Fatal("missing project index")
	}
	index.recordIDs = false
	unproven := create(view, "without-proof")
	for _, count := range []int64{fresh, stale, unproven} {
		if count == 0 || count > 512 {
			t.Fatalf("expected bounded work under lock, got %d admissions", count)
		}
	}
}

func TestIssueCreateRechecksQueuedSnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	view := documentPointView(t, f)
	workspace := f.data.Workspace.URLKey
	projectLinkWrite(t, func(ctx context.Context) error {
		ctx = WithIssueRecordMutations(ContextWithActor(ctx, f.data.Viewer))
		unlock := view.HoldWriteLockForTesting()
		defer unlock()
		done := make(chan error, 1)
		called := false
		go func() {
			input := domain.IssueCreateInput{TeamID: f.data.Teams[0].ID, Title: "Queued"}
			done <- view.MutateWorkspaceWithAggregate(ctx, workspace, "issue.created", input, func(data *domain.Bootstrap) (string, error) {
				called = true
				if len(data.Teams) == 0 || data.Teams[0].Name != "New generation" {
					return "", fmt.Errorf("callback used the generation from before the lock wait")
				}
				return "", ErrNoMutation
			})
		}()
		waitForWriteLockWaiters(t, &view.writeMu, 1, 0)
		err := view.EditInstalledMetadataFixtureForTesting(ctx, workspace, []string{"teams"}, func(data *domain.Bootstrap) {
			data.Teams[0].Name = "New generation"
		})
		unlock()
		if writeErr := <-done; writeErr != nil {
			return writeErr
		}
		if !called {
			t.Fatal("creation callback did not run")
		}
		return err
	})
}
