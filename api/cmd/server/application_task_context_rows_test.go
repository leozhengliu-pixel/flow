package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type taskIssueSelect struct {
	query string
	args  []any
}

// Replay after closing the task read. The marked issues are immutable and
// carry their marker in both their physical ID and their stored JSON.
func (read taskIssueSelect) markedRows(t *testing.T, db *sql.DB, driver, marker string) int {
	t.Helper()
	q := strings.TrimSuffix(strings.TrimSuffix(read.query, " FOR UPDATE"), " FOR SHARE")
	rows, err := db.QueryContext(t.Context(), pinnedRequestRebind(driver, q), read.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	values := make([]sql.RawBytes, len(columns))
	dest := make([]any, len(values))
	for i := range values {
		dest[i] = &values[i]
	}
	n := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if bytes.Contains(value, []byte(marker)) {
				n++
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestScaleApplicationTaskContextRows(t *testing.T) {
	checkTaskContextRows(t, []string{"document", codingEnvironmentAnchorResource, "project"}, 0,
		func(service *server, r *http.Request, task domain.AgentTask) (domain.Bootstrap, error) {
			_, data, err := service.authorizedAgentTask(r, task.ID, false)
			return data, err
		})
}

func checkTaskContextRows(t *testing.T, kinds []string, wantQueries int, load func(*server, *http.Request, domain.AgentTask) (domain.Bootstrap, error)) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	db := openOutageVerificationDB(t, config)
	f := setupPolicyDifferential(t, repo)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer
	marker := idgen.New("task-unrelated-")
	const size = 300
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.task_rows", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: "task-project", Name: "Selected", TeamIDs: []string{f.public}})
		data.Documents = append(data.Documents, domain.Document{ID: "task-document", Title: "Selected", Creator: owner, TeamIDs: []string{f.public}})
		now := time.Now().UTC()
		for i := range size + 1 {
			id := fmt.Sprintf("%s-%d", marker, i)
			issue := domain.Issue{ID: id, Identifier: fmt.Sprintf("ROW-%d", i+1), Title: id, Team: domain.Team{ID: f.public}, Creator: owner, State: data.States[0], CreatedAt: now, UpdatedAt: now, Version: 1}
			if i == size {
				issue.ID, issue.Title = "task-related", "Related"
				issue.Project = &domain.ProjectSummary{ID: "task-project"}
			}
			data.Issues = append(data.Issues, issue)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, ws); err != nil {
		t.Fatal(err)
	}
	seed := taskIssueSelect{"SELECT id,data FROM issue_records WHERE workspace_key=?", []any{ws}}
	if got := seed.markedRows(t, db, config.Driver, marker); got != size {
		t.Fatalf("seeded %d unrelated issues, want %d", got, size)
	}
	service := &server{store: f.probe}
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			task := domain.AgentTask{ID: idgen.New("mention_"), WorkspaceKey: ws, ResourceType: kind, ResourceID: "task-" + kind, TeamID: f.public, CreatorID: owner.ID}
			if err := repo.CreateMentionTask(t.Context(), task); err != nil {
				t.Fatal(err)
			}
			r := f.literalRequest(owner, nil, nil)
			r.Method, r.URL.Path = http.MethodGet, "/api/agent-tasks/"+task.ID
			var mu sync.Mutex
			var reads []taskIssueSelect
			var projected bool
			ctx, closeOutputs := applicationOutputContext(r.Context())
			r = r.WithContext(store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				mu.Lock()
				defer mu.Unlock()
				q = strings.TrimSpace(q)
				if strings.HasSuffix(q, ") projection_work") {
					projected = true
				}
				if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) && strings.Contains(q, "issue_records") {
					reads = append(reads, taskIssueSelect{q, slices.Clone(args)})
				}
			}))
			data, err := load(service, r, task)
			closeOutputs()
			if err != nil || data.Viewer.ID != owner.ID {
				t.Fatalf("task read: %v", err)
			}
			mu.Lock()
			observed, ran := slices.Clone(reads), projected
			mu.Unlock()
			if !ran {
				t.Fatal("task projection was not observed")
			}
			total := 0
			for _, read := range observed {
				total += read.markedRows(t, db, config.Driver, marker)
			}
			if total != 0 || len(observed) != wantQueries {
				t.Errorf("%s: %d unrelated rows in %d issue selects, want zero rows in %d selects", config.Driver, total, len(observed), wantQueries)
			}
		})
	}
}
