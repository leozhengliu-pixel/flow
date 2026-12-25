package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func projectIssueFixture(t *testing.T) (scaleFixture, *issueCreateFixture) {
	t.Helper()
	f, view, _ := coldIncrementalFixture(t)
	_, token, err := f.createSession(t.Context(), f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	project, state := summaryProjectID, "ci-state-0"
	p := &issueCreateFixture{store: view, data: f.data, token: token, input: domain.IssueCreateInput{
		TeamID: f.data.Teams[0].ID, Title: "Project probe", ProjectID: &project, StateID: &state,
	}}
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "issue.created" {
			p.events.Add(1)
		}
	})
	return f, p
}

func projectIssueCallback(data *domain.Bootstrap) error {
	for _, state := range data.States {
		if state.ID == "ci-state-0" && len(data.Projects) == 1 {
			data.Issues[0].State = state
			data.Issues[0].Project = &domain.ProjectSummary{ID: data.Projects[0].ID, Name: data.Projects[0].Name}
			return nil
		}
	}
	return errors.New("missing project input")
}

func TestIssueCreateProjectBinding(t *testing.T) {
	_, p := projectIssueFixture(t)
	bound := p.bind(t)
	input := p.input
	for _, field := range []string{"project", "state", "title", "team", "template", "description", "plain"} {
		t.Run(field, func(t *testing.T) {
			// Change the original pointers too. Restoring them must not
			// mutate the binding or authorize another shape.
			project, state := *input.ProjectID, *input.StateID
			defer func() { p.input = input; *input.ProjectID, *input.StateID = project, state }()
			switch field {
			case "project":
				*p.input.ProjectID = "ci-project-06"
			case "state":
				*p.input.StateID = "ci-state-1"
			case "title":
				p.input.Title += " changed"
			case "team":
				p.input.TeamID = "other"
			case "template":
				p.input.TemplateID = "other"
			case "description":
				p.input.Description = "extended"
			case "plain":
				p.input.ProjectID, p.input.StateID = nil, nil
			}
			if n, err := p.create(bound, projectIssueCallback); !errors.Is(err, ErrAuthForbidden) || n != 0 || p.events.Load() != 0 {
				t.Fatalf("n=%d events=%d err=%v", n, p.events.Load(), err)
			}
		})
	}
	for _, in := range []domain.IssueCreateInput{
		{TeamID: input.TeamID, Title: input.Title, StateID: input.StateID},
		{TeamID: input.TeamID, Title: input.Title, ProjectID: input.ProjectID},
		{TeamID: input.TeamID, Title: input.Title, ProjectID: input.ProjectID, StateID: input.StateID, TemplateID: "template"},
	} {
		if _, ok := projectIssueCreate(in); ok {
			t.Fatal("unexpected project binding")
		}
	}
	n, err := p.create(bound, func(data *domain.Bootstrap) error {
		if err := projectIssueCallback(data); err != nil {
			return err
		}
		data.Issues[0].Project.ID = "ci-project-06"
		return nil
	})
	if !errors.Is(err, ErrAuthForbidden) || n == 0 || p.events.Load() != 0 {
		t.Fatalf("changed target n=%d events=%d err=%v", n, p.events.Load(), err)
	}
	if next, err := p.create(bound, projectIssueCallback); err != nil || next != n || p.events.Load() != 1 {
		t.Fatalf("after rollback n=%d events=%d err=%v", next, p.events.Load(), err)
	}
}

func TestIssueCreateProjectVisibilityAndWorkflow(t *testing.T) {
	b := issueCreateSession{team: "team", target: issueCreateProjectTarget{project: "project", state: "state"}}
	data := domain.Bootstrap{
		Projects:     []domain.Project{{ID: "project", TeamIDs: []string{"closed"}}},
		States:       []domain.WorkflowState{{ID: "state", TeamID: "parent"}},
		TeamSettings: map[string]domain.TeamSettings{"team": {ParentTeamID: "parent", InheritWorkflowStatuses: true}},
	}
	scope := bootstrapTeamScope{Teams: map[string]bool{"team": true, "closed": true}, Content: map[string]bool{"team": true}}
	if err := b.verifyProject(&data, scope); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("private team directory granted content: %v", err)
	}
	data.Projects[0].TeamIDs = append(data.Projects[0].TeamIDs, "team")
	if err := b.verifyProject(&data, scope); err != nil {
		t.Fatal(err)
	}
	data.States[0].TeamID = "team"
	if err := b.verifyProject(&data, scope); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("ignored inherited workflow: %v", err)
	}
	data.States[0].TeamID = ""
	if err := b.verifyProject(&data, scope); err != nil {
		t.Fatal(err)
	}
	data.States = append(data.States, domain.WorkflowState{ID: "other", TeamID: "parent"})
	if err := b.verifyProject(&data, scope); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("shared state overrode owner: %v", err)
	}
	data.Projects = append(data.Projects, data.Projects[0])
	if err := b.verifyProject(&data, scope); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("ambiguous project: %v", err)
	}
	data.Projects = nil
	if err := b.verifyProject(&data, scope); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("deleted project: %v", err)
	}
}

func TestIssueCreateProjectExpiry(t *testing.T) {
	f, p := projectIssueFixture(t)
	ctx := p.bind(t)
	if _, err := f.db.ExecContext(t.Context(), "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(time.Unix(1000, 0)), tokenHash(p.token)); err != nil {
		t.Fatal(err)
	}
	n, err := p.create(ctx, projectIssueCallback)
	if !errors.Is(err, ErrAuthForbidden) || n != 0 || p.events.Load() != 0 {
		t.Fatalf("expired session n=%d events=%d err=%v", n, p.events.Load(), err)
	}
}

func TestIssueCreateProjectConcurrentChange(t *testing.T) {
	for _, change := range []string{"project", "state", "settings", "membership", "session"} {
		t.Run(change, func(t *testing.T) {
			f, p := projectIssueFixture(t)
			if p.store.dialect == "sqlite" {
				t.Skip("SQLite already holds its database write lock")
			}
			ws := p.data.Workspace
			project := documentPointStoredProject(t, f, summaryProjectID)
			calls := 0
			n, err := p.create(p.bind(t), func(data *domain.Bootstrap) error {
				if err := projectIssueCallback(data); err != nil {
					return err
				}
				calls++
				if calls != 1 {
					return errors.New("called again with invalid target")
				}
				if change == "session" {
					return p.store.Logout(t.Context(), p.token)
				}
				tx := beginFenceTx(t, f.SQLiteStore)
				switch change {
				case "project":
					project.TeamIDs = []string{"unavailable"}
					journalScalePut(t, tx, ws.URLKey, "projects", project.ID, project)
				case "state":
					state := data.Issues[0].State
					state.TeamID = "unavailable"
					journalScalePut(t, tx, ws.URLKey, "states", state.ID, state)
				case "settings":
					journalScalePut(t, tx, ws.URLKey, "teamSettings", p.input.TeamID, domain.TeamSettings{TeamID: p.input.TeamID, Access: "private"})
				case "membership":
					if _, err := tx.ExecContext(t.Context(), "UPDATE workspace_memberships SET role='member' WHERE workspace_id=? AND user_id=?", ws.ID, p.data.Viewer.ID); err != nil {
						return err
					}
				}
				return tx.Commit()
			})
			want := ErrAuthForbidden
			if change == "state" {
				want = ErrInvalidValue
			}
			if calls != 1 || n == 0 || !errors.Is(err, want) || p.events.Load() != 0 {
				t.Fatalf("calls=%d n=%d events=%d err=%v", calls, n, p.events.Load(), err)
			}
			var count int
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=?", ws.URLKey, fmt.Sprintf("issue_%d", n)).Scan(&count); err != nil || count != 0 {
				t.Fatalf("issues=%d err=%v", count, err)
			}
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?", ws.URLKey, PostCommitProjectProgress).Scan(&count); err != nil || count != 0 {
				t.Fatalf("progress jobs=%d err=%v", count, err)
			}
		})
	}
}

func TestIssueCreateProjectLockOrder(t *testing.T) {
	f, p := projectIssueFixture(t)
	var got []string
	entered := false
	ctx := WithSQLStatementObserver(p.bind(t), func(q string) {
		if !entered {
			return
		}
		switch {
		case strings.HasPrefix(q, "SELECT id,email,name,display_name,avatar_url,email_verified_at,active,deleted_at FROM auth_users WHERE id=?"):
			if f.dialect != "sqlite" && !strings.HasSuffix(q, " FOR SHARE NOWAIT") {
				t.Errorf("expected a nonblocking account check: %s", q)
			}
			got = append(got, "account")
		case strings.HasPrefix(q, "SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?"):
			if f.dialect != "sqlite" && !strings.HasSuffix(q, " FOR SHARE NOWAIT") {
				t.Errorf("expected a nonblocking session check: %s", q)
			}
			got = append(got, "session")
		case strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?"):
			got = append(got, "epoch")
		case strings.HasPrefix(q, "SELECT field,version FROM metadata_field_versions"):
			if strings.HasSuffix(q, " FOR SHARE NOWAIT") != (f.dialect != "sqlite") {
				t.Errorf("unexpected field lock: %s", q)
			}
			got = append(got, "fields")
		}
	})
	_, err := p.create(ctx, func(data *domain.Bootstrap) error {
		entered = true
		return projectIssueCallback(data)
	})
	if want := []string{"account", "session", "epoch", "fields", "session"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("locks=%v want=%v err=%v", got, want, err)
	}
}

func TestIssueCreateProjectMissingCounters(t *testing.T) {
	f, p := projectIssueFixture(t)
	ctx := p.bind(t)
	b := ctx.Value(issueCreateSessionKey{}).(issueCreateSession)
	if _, err := f.db.ExecContext(ctx, "DELETE FROM metadata_field_versions WHERE workspace_key=? AND field IN ('states','teamSettings')", b.workspace); err != nil {
		t.Fatal(err)
	}
	if f.dialect == "sqlite" {
		f.db.SetMaxOpenConns(1)
	}
	stale := b
	stale.workspaceID += "-old"
	if _, err := stale.workflowVersions(ctx); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("retired workspace: %v", err)
	}
	if versions, err := b.readWorkflowVersions(ctx, f.db, ""); err != nil || len(versions) != 0 {
		t.Fatalf("unauthorized repair: %v %v", versions, err)
	}
	calls := 0
	_, err := p.create(ctx, func(data *domain.Bootstrap) error {
		calls++
		return projectIssueCallback(data)
	})
	if err != nil || calls != 1 || p.events.Load() != 1 {
		t.Fatalf("calls=%d events=%d err=%v", calls, p.events.Load(), err)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE metadata_field_versions SET version=7 WHERE workspace_key=? AND field='states'", b.workspace); err != nil {
		t.Fatal(err)
	}
	// A concurrent writer filled the absent counter after the initial read.
	if err := b.seedWorkflowVersions(ctx, nil); err != nil {
		t.Fatal(err)
	}
	got, err := b.readWorkflowVersions(ctx, f.db, "")
	if err != nil || len(got) != 2 || got["states"] != 7 || got["teamSettings"] != 0 {
		t.Fatalf("counters=%v err=%v", got, err)
	}
}

func TestIssueCreateProjectWorkflowContention(t *testing.T) {
	testProjectWorkflowContention(t, false)
}

func TestIssueCreateProjectStateDeletion(t *testing.T) {
	testProjectWorkflowContention(t, true)
}

func testProjectWorkflowContention(t *testing.T, deleting bool) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	f, p := projectIssueFixture(t)
	ctx, cancel := context.WithTimeout(p.bind(t), 15*time.Second)
	defer cancel()
	b := ctx.Value(issueCreateSessionKey{}).(issueCreateSession)
	if _, err := b.workflowVersions(ctx); err != nil {
		t.Fatal(err)
	}
	writer := beginFenceTx(t, f.SQLiteStore)
	defer writer.Rollback()
	if deleting {
		// Pause deletion after locking the state, before changing its version.
		var key string
		if err := writer.QueryRowContext(ctx, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='states' AND record_key=? FOR UPDATE", b.workspace, b.target.state).Scan(&key); err != nil {
			t.Fatal(err)
		}
	} else {
		var version int64
		if err := writer.QueryRowContext(ctx, "SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='teamSettings' FOR UPDATE", b.workspace).Scan(&version); err != nil {
			t.Fatal(err)
		}

	}
	// Both locks can precede a policy epoch update. Exhaust the bounded
	// retries without resolving the blocker or replaying a commit.
	var attempts int
	n, err := p.create(ctx, func(data *domain.Bootstrap) error {
		attempts++
		return projectIssueCallback(data)
	})
	if !errors.Is(err, ErrConcurrentWrite) || errors.Is(err, ErrDatabaseWriteBusy) || databaseLockWait(err) ||
		n == 0 || attempts != fullMutationAttempts || p.events.Load() != 0 {
		t.Fatalf("attempts=%d n=%d events=%d err=%v", attempts, n, p.events.Load(), err)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	var jobs int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?", b.workspace, PostCommitProjectProgress).Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("after conflicts jobs=%d err=%v", jobs, err)
	}
	if next, err := p.create(ctx, projectIssueCallback); err != nil || next != n || p.events.Load() != 1 {
		t.Fatalf("after release n=%d next=%d events=%d err=%v", n, next, p.events.Load(), err)
	}
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?", b.workspace, PostCommitProjectProgress).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("after release jobs=%d err=%v", jobs, err)
	}
}

func TestIssueCreateProjectStateIdentity(t *testing.T) {
	f, p := projectIssueFixture(t)
	ctx := p.bind(t)
	b := ctx.Value(issueCreateSessionKey{}).(issueCreateSession)
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	if err := lockWorkflowTarget(ctx, tx, b.workspace, "states", b.target.state); err != nil {
		t.Fatal(err)
	}
	if err := lockWorkflowTarget(ctx, tx, b.workspace, "states", "missing"); !errors.Is(err, errFieldVersionConflict) {
		t.Fatalf("missing state: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='states' AND record_key=?", `{"id":"different"}`, b.workspace, b.target.state); err != nil {
		t.Fatal(err)
	}
	if err := lockWorkflowTarget(ctx, tx, b.workspace, "states", b.target.state); !errors.Is(err, errFieldVersionConflict) {
		t.Fatalf("mismatched state: %v", err)
	}
}

func TestIssueCreateInlineProjectLockOrder(t *testing.T) {
	f, p := projectIssueFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("single writer")
	}
	ctx := p.bind(t)
	// Exercise the inline shape and stop before persisting any project progress.
	ws := p.data.Workspace.URLKey
	var raw []byte
	if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	root["projects"] = json.RawMessage(`[{"id":"inline"}]`)
	raw, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", raw, ws); err != nil {
		t.Fatal(err)
	}
	// The fixture changed the root outside the installed view. Start the
	// lock count with the inline revision an ordinary creator would see.
	if err := p.store.checkResidentMutationCopy(ctx, ws); !errors.Is(err, errMutationCopyStale) {
		t.Fatalf("expected stale copy after changing the root: %v", err)
	}
	if err := p.store.refreshCoordinatedSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	var got []string
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		switch {
		case strings.Contains(q, " FROM auth_users WHERE id=? FOR SHARE"):
			got = append(got, "account")
		case strings.HasPrefix(q, "SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") && strings.Contains(q, " FOR SHARE"):
			got = append(got, "session")
		case strings.HasPrefix(q, "SELECT workspace_id FROM workspace_states WHERE workspace_key=") && strings.HasSuffix(q, " FOR UPDATE"):
			got = append(got, "root")
		}
	})
	stop := errors.New("callback reached")
	calls := 0
	_, err = p.create(ctx, func(*domain.Bootstrap) error {
		calls++
		return stop
	})
	if !errors.Is(err, stop) || calls != 1 || !slices.Equal(got, []string{"account", "session", "root"}) {
		t.Fatalf("locks=%v callbacks=%d err=%v", got, calls, err)
	}
}

func TestIssueCreateProjectRetiredRoot(t *testing.T) {
	f, p := projectIssueFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("single writer")
	}
	ctx := p.bind(t)
	b := ctx.Value(issueCreateSessionKey{}).(issueCreateSession)
	b.workspace = "retired-" + b.workspace
	tx := beginFenceTx(t, f.SQLiteStore)
	if err := b.lockInlineProject(ctx, tx); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("retired root: %v", err)
	}
}

func TestIssueCreateInlineWorkflowTargets(t *testing.T) {
	f, p := projectIssueFixture(t)
	ws := p.data.Workspace.URLKey
	cycle := domain.Cycle{ID: "active-cycle", TeamID: p.input.TeamID, Status: "current"}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.inline_workflow", "", nil, func(data *domain.Bootstrap) error {
		// A separate overlong key keeps each collection in the root.
		long := strings.Repeat("x", 192)
		data.Cycles = append(data.Cycles, cycle, domain.Cycle{ID: long})
		data.States = append(data.States, domain.WorkflowState{ID: long})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.store.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	ctx := p.bind(t)
	for field, id := range map[string]string{"cycles": cycle.ID, "states": *p.input.StateID} {
		inline, err := metadataFieldStoredInline(ctx, f.db, f.dialect, ws, field)
		if err != nil || !inline {
			t.Fatalf("%s inline=%t err=%v", field, inline, err)
		}
		tx := beginFenceTx(t, f.SQLiteStore)
		if err := lockWorkflowTarget(ctx, tx, ws, field, id); err != nil {
			t.Errorf("inline %s: %v", field, err)
		}
		_ = tx.Rollback()
	}
	n, err := p.create(ctx, func(data *domain.Bootstrap) error {
		data.Issues[0].CycleID = &cycle.ID
		return projectIssueCallback(data)
	})
	if err != nil {
		t.Fatal(err)
	}
	issue, err := p.store.IssueRecord(ctx, ws, fmt.Sprintf("issue_%d", n))
	if err != nil || issue.State.ID != *p.input.StateID || optionalString(issue.CycleID) != cycle.ID {
		t.Fatalf("stored state=%q cycle=%q err=%v", issue.State.ID, optionalString(issue.CycleID), err)
	}
}

func TestIssueCreateSessionCycleLock(t *testing.T) {
	for _, shape := range []string{"simple", "project", "unbound"} {
		t.Run(shape, func(t *testing.T) {
			f, p := projectIssueFixture(t)
			if shape != "project" {
				p.input.ProjectID, p.input.StateID = nil, nil
			}
			ws := p.data.Workspace.URLKey
			cycle := domain.Cycle{ID: "active-cycle", Status: "current", TeamID: p.input.TeamID}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "cycles.seeded", "", nil, func(data *domain.Bootstrap) error {
				data.Cycles = append(data.Cycles, cycle)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := p.store.ReloadWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			ctx := ContextWithActor(t.Context(), p.data.Viewer)
			if shape != "unbound" {
				ctx = p.bind(t)
			}
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			callback := func(data *domain.Bootstrap) error {
				index := slices.IndexFunc(data.Cycles, func(c domain.Cycle) bool {
					return c.ID == cycle.ID && c.TeamID == p.input.TeamID && c.Status == "current"
				})
				if index < 0 {
					return errors.New("current cycle missing from creation inputs")
				}
				data.Issues[0].CycleID = &data.Cycles[index].ID
				if shape == "project" {
					return projectIssueCallback(data)
				}
				return nil
			}
			if f.dialect != "sqlite" {
				writer := beginFenceTx(t, f.SQLiteStore)
				defer writer.Rollback()
				var id string
				if err := writer.QueryRowContext(ctx, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='cycles' AND record_key=? FOR UPDATE", ws, cycle.ID).Scan(&id); err != nil {
					t.Fatal(err)
				}
				attempts := 0
				_, err := p.create(ctx, func(data *domain.Bootstrap) error {
					attempts++
					return callback(data)
				})
				if !errors.Is(err, ErrConcurrentWrite) || databaseLockWait(err) || attempts != fullMutationAttempts || p.events.Load() != 0 {
					t.Fatalf("cycle held: attempts=%d events=%d err=%v", attempts, p.events.Load(), err)
				}
				if err := writer.Rollback(); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := p.create(ctx, callback); err != nil || p.events.Load() != 1 {
				t.Fatalf("cycle released: events=%d err=%v", p.events.Load(), err)
			}
			if shape == "unbound" {
				p.input.CycleID = &cycle.ID
				explicit := WithSQLStatementObserver(ctx, func(q string) {
					if strings.Contains(q, "field='cycles' AND record_key=?") {
						t.Error("explicit cycle checked again")
					}
				})
				if _, err := p.create(explicit, callback); err != nil {
					t.Fatal(err)
				}
			}
			if shape == "simple" {
				plain := WithSQLStatementObserver(ctx, func(q string) {
					if strings.Contains(q, "field='cycles'") {
						t.Error("cycle lookup on plain creation")
					}
				})
				if _, err := p.create(plain, nil); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestIssueCreateJournalLockOrder(t *testing.T) {
	for _, kind := range []string{"ordinary", "project"} {
		t.Run(kind, func(t *testing.T) {
			var p *issueCreateFixture
			var hook func(*domain.Bootstrap) error
			if kind == "project" {
				_, p = projectIssueFixture(t)
				hook = projectIssueCallback
			} else {
				p = newIssueCreateFixture(t)
			}
			journal, sequence := 0, false
			ctx := WithSQLStatementObserver(p.bind(t), func(q string) {
				switch {
				case strings.HasPrefix(q, "SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1"):
					journal++
					if sequence {
						t.Error("journal mode read after the issue number")
					}
				case strings.HasPrefix(q, "SELECT last_number FROM issue_number_sequences WHERE workspace_key=?"):
					sequence = true
					if journal == 0 {
						t.Error("issue number before journal mode")
					}
				}
			})
			if _, err := p.create(ctx, hook); err != nil || !sequence || journal != 1 {
				t.Fatalf("journal reads %d, sequence %t, create %v", journal, sequence, err)
			}
		})
	}
}

func TestIssueCreateWorkflowSeedLock(t *testing.T) {
	f, p := projectIssueFixture(t)
	ctx := p.bind(t)
	b := ctx.Value(issueCreateSessionKey{}).(issueCreateSession)
	checked := false
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "SELECT s.expires_at FROM workspace_states w") {
			checked = true
			if f.dialect != "sqlite" && !strings.HasSuffix(q, " FOR SHARE NOWAIT") {
				t.Error("workflow seed must check the joined rows without waiting")
			}
		}
	})
	if err := b.seedWorkflowVersions(ctx, nil); err != nil || !checked {
		t.Fatalf("seed check=%t err=%v", checked, err)
	}
}

func TestIssueCreateWorkflowSeedOutcome(t *testing.T) {
	f, p := projectIssueFixture(t)
	ctx := WithToolWriteOutcome(p.bind(t))
	workspace := f.data.Workspace.URLKey
	if _, err := f.db.ExecContext(ctx, "DELETE FROM metadata_field_versions WHERE workspace_key=? AND field='states'", workspace); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("decline before issue commit")
	if _, err := p.create(ctx, func(*domain.Bootstrap) error { return stop }); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	b := ctx.Value(issueCreateSessionKey{}).(issueCreateSession)
	if versions, err := b.readWorkflowVersions(ctx, f.db, ""); err != nil || len(versions) != 2 {
		t.Fatalf("seeded counters=%v err=%v", versions, err)
	}
	if WriteMayHaveCommitted(ctx) {
		t.Error("workflow seed marked the declined issue creation as committed")
	}
	if _, err := p.create(ctx, projectIssueCallback); err != nil || !WriteMayHaveCommitted(ctx) {
		t.Fatalf("issue commit marked=%t err=%v", WriteMayHaveCommitted(ctx), err)
	}
}
