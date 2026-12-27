package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (env *workflowCloseEnv) issueData(t *testing.T, issueID string) string {
	t.Helper()
	rows := env.database.query(t, "SELECT id,data FROM issue_records WHERE workspace_key=?", env.workspace)
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			t.Fatal(err)
		}
		if id == issueID {
			return raw
		}
	}
	t.Fatal("missing original issue", rows.Err())
	return ""
}

func TestWorkflowIssueImportedKeys(t *testing.T) {
	for _, tc := range []struct {
		name, id         string
		identifier, want int
	}{
		{"id", "issue_11", 1, 12},
		{"next-identifier", "issue_11", 12, 13},
		{"next-id", "issue_12", 11, 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := workflowCloseSetup(t)
			team := env.issue.Team
			env.reset(t, workflowCloseCase{
				actions: workflowCloseActions(workflowCloseAction("createIssue", "teamId", team.ID, "title", "Follow up")),
				seed:    func(_ *workflowCloseEnv, data *domain.Bootstrap) { data.Issues = []domain.Issue{} },
			}, nil)
			metadataReloadSourceExec(t, env.database, "UPDATE issue_number_sequences SET last_number=10 WHERE workspace_key=?", env.workspace)
			imported := domain.Issue{ID: tc.id, Number: 1, Identifier: fmt.Sprintf("%s-%d", team.Key, tc.identifier),
				Title: "Imported", Team: team, State: env.issue.State, Creator: env.viewer, Version: 1, CreatedAt: env.fixtureClock, UpdatedAt: env.fixtureClock}
			if err := env.repo.ImportIssues(t.Context(), env.workspace, []domain.Issue{imported}); err != nil {
				t.Fatal(err)
			}
			rows := env.database.query(t, "SELECT last_number FROM issue_number_sequences WHERE workspace_key=?", env.workspace)
			var last int
			if !rows.Next() || rows.Scan(&last) != nil || last != 10 {
				rows.Close()
				t.Fatalf("sequence after import = %d, want 10", last)
			}
			rows.Close()
			before := env.issueData(t, imported.ID)
			s := &server{store: env.repo}
			run, err := s.executeWorkflow(t.Context(), env.workspace, env.workflowID, "manual", "", "")
			if env.issueData(t, imported.ID) != before {
				t.Error("imported issue changed")
			}
			want := fmt.Sprintf("issue_%d", tc.want)
			if err != nil || run.Status != "succeeded" || run.Output["issueId"] != want {
				t.Fatalf("expected %s, got %+v, %v", want, run, err)
			}
			created, err := env.repo.IssueRecord(t.Context(), env.workspace, want)
			if err != nil || created.Number != tc.want || created.Title != "Follow up" || created.Identifier != fmt.Sprintf("%s-%d", team.Key, tc.want) {
				t.Fatalf("created issue number=%d identifier=%q title=%q, %v", created.Number, created.Identifier, created.Title, err)
			}
			if runs := env.workflowRuns(t); len(runs) != 1 || runs[0].ID != run.ID {
				t.Fatalf("unexpected run history: %d runs", len(runs))
			}
		})
	}
}

func TestWorkflowIssueKeyBatches(t *testing.T) {
	env := workflowCloseSetup(t)
	create := func(title string) domain.WorkflowAction {
		return workflowCloseAction("createIssue", "teamId", env.issue.Team.ID, "title", title)
	}
	observeChecks := func(ctx context.Context, checks *int) context.Context {
		return store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "WITH numbered AS") || strings.HasPrefix(q, "SELECT ") && strings.Contains(q, "FROM issue_records") && strings.Contains(q, "identifier=") {
				*checks++
			}
		})
	}
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%t", full), func(t *testing.T) {
			env.reset(t, workflowCloseCase{
				actions: workflowCloseActions(create("First"), create("Second"), create("Third")),
				seed: func(_ *workflowCloseEnv, data *domain.Bootstrap) {
					if full {
						data.Notifications = append(data.Notifications, domain.Notification{ID: env.workflowID, RecipientID: env.viewer.ID, Type: "comment",
							IssueID: env.issue.ID, Actor: env.viewer, Category: "comments", LatestActorIDs: []string{}, CreatedAt: env.fixtureClock})
					}
				},
			}, nil)
			var checks int
			ctx := observeChecks(t.Context(), &checks)
			before := store.WorkflowRunFullImageAttemptsForTesting()
			run, err := (&server{store: env.repo}).executeWorkflow(ctx, env.workspace, env.workflowID, "manual", "", "")
			if err != nil || run.Status != "succeeded" || checks != 1 || (store.WorkflowRunFullImageAttemptsForTesting() > before) != full {
				t.Fatalf("full=%t status=%q checks=%d err=%v", full, run.Status, checks, err)
			}
			data, ok := env.repo.BootstrapFor(env.workspace)
			if !ok || len(data.Issues) != len(env.baseline.Issues)+3 || data.Issues[0].Title != "Third" || data.Issues[1].Title != "Second" || data.Issues[2].Title != "First" {
				t.Fatal("expected all three created issues in prepend order")
			}
		})
	}
	t.Run("first occupied issue", func(t *testing.T) {
		// Both 11 and 12 are reserved. A single selection supplies 13 through 15.
		env.reset(t, workflowCloseCase{
			actions: workflowCloseActions(create("First"), create("Second"), create("Third")),
			seed: func(_ *workflowCloseEnv, data *domain.Bootstrap) {
				data.Issues = []domain.Issue{{ID: "issue_11", Number: 1, Identifier: env.issue.Team.Key + "-12", Title: "Imported",
					Team: env.issue.Team, State: env.issue.State, Creator: env.viewer, Version: 1, CreatedAt: env.fixtureClock, UpdatedAt: env.fixtureClock}}
			},
		}, nil)
		metadataReloadSourceExec(t, env.database, "UPDATE issue_number_sequences SET last_number=10 WHERE workspace_key=?", env.workspace)
		var checks int
		ctx := observeChecks(t.Context(), &checks)
		run, err := (&server{store: env.repo}).executeWorkflow(ctx, env.workspace, env.workflowID, "manual", "", "")
		if err != nil || run.Status != "succeeded" || run.Output["issueId"] != "issue_15" || checks != 1 {
			t.Fatalf("expected one check ending at issue_15, got %d, %v, %v", checks, run.Output, err)
		}
	})
}

func TestWorkflowIssueReservedKeys(t *testing.T) {
	env := workflowCloseSetup(t)
	s := &server{store: env.repo}
	team := env.issue.Team
	candidate := nextIssueNumber(env.baseline.Issues) + 100
	for _, key := range []string{"identifier", "id", "free"} {
		t.Run(key, func(t *testing.T) {
			existing := domain.Issue{ID: env.prefix + "external", Identifier: fmt.Sprintf("%s-%d", team.Key, candidate), Number: candidate,
				Team: team, State: env.issue.State, Version: 1, Title: "Original", Creator: env.viewer, CreatedAt: env.fixtureClock, UpdatedAt: env.fixtureClock}
			if key == "id" {
				existing.ID = fmt.Sprintf("issue_%d", candidate)
				existing.Identifier = fmt.Sprintf("OTHER-%d", candidate)
			}
			highest := existing
			highest.Number += 7
			highest.ID, highest.Identifier = env.prefix+"highest", fmt.Sprintf("%s-%d", team.Key, highest.Number)
			wantNumber := candidate + 1
			if key == "free" {
				existing.Number--
				existing.Identifier = fmt.Sprintf("%s-%d", team.Key, existing.Number)
				wantNumber = candidate
			}
			env.reset(t, workflowCloseCase{
				actions: workflowCloseActions(workflowCloseAction("createIssue", "teamId", team.ID, "title", "Follow up")),
				seed: func(_ *workflowCloseEnv, data *domain.Bootstrap) {
					data.Issues = append(data.Issues, existing, highest)
				},
			}, nil)
			metadataReloadSourceExec(t, env.database, "UPDATE issue_number_sequences SET last_number=? WHERE workspace_key=?", candidate-1, env.workspace)
			before := env.issueData(t, existing.ID)
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if key != "free" {
					return
				}
				if strings.HasPrefix(q, "SELECT MAX(") && strings.Contains(q, "FROM issue_records") {
					t.Error("unused keys required a maximum scan")
				}
				if strings.HasPrefix(q, "INSERT INTO issue_records(") && strings.Contains(q, "UPDATE") {
					t.Error("workflow creation must insert only")
				}
			})
			run, err := s.executeWorkflow(ctx, env.workspace, env.workflowID, "manual", "", "")
			if env.issueData(t, existing.ID) != before {
				t.Error("original issue changed")
			}
			want := fmt.Sprintf("issue_%d", wantNumber)
			if err != nil || run.Status != "succeeded" || run.Output["issueId"] != want {
				t.Fatalf("expected %s, got %+v, %v", want, run, err)
			}
			created, err := env.repo.IssueRecord(t.Context(), env.workspace, want)
			if err != nil || created.Number != wantNumber || created.Title != "Follow up" {
				t.Fatalf("created issue number=%d title=%q, %v", created.Number, created.Title, err)
			}
		})
	}
}

func TestWorkflowRetryReadFailures(t *testing.T) {
	env := workflowCloseSetup(t)
	s := &server{store: env.repo}
	prior := env.priorRun("prior", env.workflowID, "failed", 1, &env.futureTime)
	env.reset(t, workflowCloseCase{seed: func(_ *workflowCloseEnv, data *domain.Bootstrap) {
		data.WorkflowRuns = []domain.WorkflowRun{prior}
	}}, nil)
	for _, tc := range []struct {
		name string
		want int
	}{{"busy", 503}, {"run-read", 503}, {"read", 500}, {"absent", 404}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), authUserContextKey{}, env.viewer)
			id := prior.ID
			switch tc.name {
			case "busy", "run-read":
				room := env.repo.MetadataWorkReadRoomForTesting()
				if tc.name == "run-read" {
					// Admit the installed read, then refuse its run projection.
					room -= 96 << 10
				}
				release, err := env.repo.HoldMetadataReadWorkForTesting(room)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "read":
				ctx = context.WithValue(ctx, issueRequestAccessKey{}, issueRequestAccess{workspace: env.workspace, userID: env.viewer.ID, err: io.ErrUnexpectedEOF})
			case "absent":
				id = env.prefix + "missing"
			}
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/workflow-runs/"+id+"/retry", nil)
			r.Header.Set("X-Workspace-Key", env.workspace)
			r.SetPathValue("runId", id)
			w := httptest.NewRecorder()
			s.retryWorkflowRun(w, r)
			if w.Code != tc.want || (w.Header().Get("Retry-After") != "") != (tc.want == 503) {
				t.Fatalf("HTTP %d Retry-After %q, want HTTP %d", w.Code, w.Header().Get("Retry-After"), tc.want)
			}
		})
	}
	if runs := env.workflowRuns(t); len(runs) != 1 || runs[0].ID != prior.ID || runs[0].Status != prior.Status {
		t.Fatalf("unexpected retry history %+v", runs)
	}
}

func TestWorkflowFirstFreeIssueNumber(t *testing.T) {
	for _, mode := range []string{"trigger", "consecutive", "blob", "gap", "number", "full"} {
		t.Run(mode, func(t *testing.T) {
			env := workflowCloseSetup(t)
			if mode == "blob" && env.database.config.Driver != "sqlite" {
				t.Skip("SQLite storage classes")
			}
			team := env.issue.Team
			env.reset(t, workflowCloseCase{
				defTrigger: "issueCreated",
				actions:    workflowCloseActions(workflowCloseAction("createIssue", "teamId", team.ID, "title", "Automatic")),
				seed: func(_ *workflowCloseEnv, data *domain.Bootstrap) {
					data.Issues = []domain.Issue{}
					if mode == "full" {
						data.Notifications = append(data.Notifications, domain.Notification{ID: env.workflowID, RecipientID: env.viewer.ID, Type: "comment",
							IssueID: env.issue.ID, Actor: env.viewer, Category: "comments", LatestActorIDs: []string{}, CreatedAt: env.fixtureClock})
					}
				},
			}, nil)
			imports := []domain.Issue{}
			add := func(id string, number, suffix int) {
				imports = append(imports, domain.Issue{ID: id, Number: number, Identifier: fmt.Sprintf("%s-%d", team.Key, suffix),
					Title: "Imported", Team: team, State: env.issue.State, Creator: env.viewer, Version: 1, CreatedAt: env.fixtureClock, UpdatedAt: env.fixtureClock})
			}
			want := 12
			switch mode {
			case "trigger":
				add("issue_12", 1, 1)
				want = 13
			case "consecutive", "full":
				for n := 1; n <= 6; n++ {
					add(fmt.Sprintf("import-%d", n), n, n+10)
				}
				want = 17
			case "blob":
				add("issue_11", 1, 1)
			case "gap":
				add("issue_11", 1, 13)
			case "number":
				add("external", 11, 1)
				add("higher", 19, 19)
			}
			if err := env.repo.ImportIssues(t.Context(), env.workspace, imports); err != nil {
				t.Fatal(err)
			}
			metadataReloadSourceExec(t, env.database, "UPDATE issue_number_sequences SET last_number=10 WHERE workspace_key=?", env.workspace)
			if mode == "blob" {
				metadataReloadSourceExec(t, env.database, "UPDATE issue_records SET id=CAST(id AS BLOB) WHERE workspace_key=? AND id='issue_11'", env.workspace)
				repairFixtureJournal(t, env.repo)
			}
			before := map[string]string{}
			for _, issue := range imports {
				before[issue.ID] = env.issueData(t, issue.ID)
			}
			full := store.WorkflowRunFullImageAttemptsForTesting()
			checks := 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.HasPrefix(q, "WITH numbered AS") {
					checks++
				}
			})
			if mode == "trigger" {
				ctx, closeOutput := beginMetadataOutputReads(store.WithIssueRecordMutations(store.ContextWithActor(ctx, env.viewer)))
				defer closeOutput()
				input := domain.IssueCreateInput{Title: "Root", TeamID: team.ID}
				var root domain.Issue
				err := env.repo.MutateWorkspaceWithAggregate(ctx, env.workspace, "issue.created", input, func(data *domain.Bootstrap) (string, error) {
					return createIssueInWorkspace(data, input, "", &root)
				})
				if err != nil || root.Number != 11 {
					t.Fatalf("root number=%d, err=%v", root.Number, err)
				}
			} else {
				run, err := (&server{store: env.repo}).executeWorkflow(ctx, env.workspace, env.workflowID, "manual", "", "")
				if err != nil || run.Status != "succeeded" || run.Output["issueId"] != fmt.Sprintf("issue_%d", want) {
					t.Fatalf("want issue_%d, got %+v, %v", want, run, err)
				}
			}
			for id, raw := range before {
				if env.issueData(t, id) != raw {
					t.Errorf("%s changed", id)
				}
			}
			if mode != "full" && checks != 1 {
				t.Errorf("wanted one allocation query, got %d", checks)
			}
			if runs := env.workflowRuns(t); len(runs) != 1 || runs[0].Status != "succeeded" {
				t.Errorf("unexpected workflow history: %+v", runs)
			}
			attempts := store.WorkflowRunFullImageAttemptsForTesting() - full
			if mode == "full" {
				attempts--
			}
			if attempts != 0 {
				t.Fatalf("unexpected extra full attempts: %d", attempts)
			}
			created, err := env.repo.IssueRecord(t.Context(), env.workspace, fmt.Sprintf("issue_%d", want))
			if err != nil || created.Number != want || created.Title != "Automatic" || created.Identifier != fmt.Sprintf("%s-%d", team.Key, want) {
				t.Fatalf("want automatic issue %d, got %d %q %q, %v", want, created.Number, created.Identifier, created.Title, err)
			}
		})
	}
}
