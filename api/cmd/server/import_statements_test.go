package main

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestFullWriteImportStatements(t *testing.T) {
	for _, n := range []int{20, 200} {
		t.Run(fmt.Sprint(n), func(t *testing.T) { compareImportStatements(t, n) })
	}
}

func compareImportStatements(t *testing.T, n int) {
	t.Helper()
	useProductionAggregateLookups(t)
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)

	f := resourceAccessScaleFixture(t, repo)
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	key := f.data.Workspace.URLKey
	projects := make([]domain.Project, 200)
	team, state := f.data.Teams[0], f.data.States[0]
	for i := range projects {
		id := fmt.Sprintf("p%04d", i)
		projects[i] = domain.Project{ID: id, Name: id, TeamIDs: []string{team.ID}}
	}
	start := time.Now().UTC()
	issues := make([]domain.Issue, 10*len(projects))
	for i := range issues {
		id := fmt.Sprintf("hold%05d", i)
		p := projects[i/10]
		issues[i] = domain.Issue{ID: id, Number: i + 1, Identifier: fmt.Sprintf("%s-%d", team.Key, i+1), Title: id, Version: 1,
			Team: domain.Team{ID: team.ID, Key: team.Key}, State: domain.WorkflowState{ID: state.ID, Type: state.Type}, Creator: domain.User{ID: f.data.Viewer.ID},
			Project: &domain.ProjectSummary{ID: p.ID, Name: p.Name}, CreatedAt: start.AddDate(0, 0, -7), UpdatedAt: start.AddDate(0, 0, -1)}
	}
	for part := range slices.Chunk(issues, 1000) {
		if err := repo.ImportIssues(ctx, key, part); err != nil {
			t.Fatal(err)
		}
	}
	rows := make([]map[string]string, n)
	for i := range rows {
		rows[i] = map[string]string{"title": fmt.Sprintf("Imported %d", i)}
	}
	if err := repo.MutateWorkspace(ctx, key, "issue.updated", "hold00001", nil, func(d *domain.Bootstrap) error {
		if len(d.Issues) != len(issues) {
			return fmt.Errorf("seed issues=%d", len(d.Issues))
		}
		d.Projects = projects
		if d.Comments == nil {
			d.Comments = map[string][]domain.Comment{}
		}
		d.Comments["hold00001"] = []domain.Comment{{ID: "c", User: d.Viewer, Body: "Prior comment", CreatedAt: start}}
		d.Notifications = []domain.Notification{{ID: "n", RecipientID: d.Viewer.ID, Actor: d.Viewer, IssueID: "hold00001", CreatedAt: start, UpdatedAt: start}}
		d.NotificationDeliveries = []domain.NotificationDelivery{{ID: "d", NotificationID: "n", RecipientID: d.Viewer.ID, Status: "delivered", CreatedAt: start, UpdatedAt: start}}
		d.ImportJobs = []domain.ImportJob{{ID: "hold", UserID: d.Viewer.ID, Status: "running", CreatedAt: start, UpdatedAt: start, Rows: rows, RowsTotal: n}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.MutateWorkspace(ctx, key, "issue.updated", "hold00001", nil, func(*domain.Bootstrap) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspace(ctx, key); err != nil {
		t.Fatal(err)
	}
	var upserts, search, checks, packets, bodies, activities, actors, cycles, probes, dirty int
	var mu sync.Mutex
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(q, "SELECT id,data FROM issue_records WHERE workspace_key=? AND "):
			bodies += len(args) - 1
		case q == "SELECT @@SESSION.max_allowed_packet":
			packets++
		case strings.HasPrefix(q, "SELECT CONCAT(LOWER(SHA2(CONVERT(content USING utf8mb4),256))"):
			checks++
		case strings.HasPrefix(q, "SELECT content<>? FROM metadata_search_documents"):
			t.Error("settled project required a single search read")
		case strings.HasPrefix(q, "UPDATE metadata_search_documents SET content=?") && len(args) > 2 && args[2] == "projects":
			search++
		case strings.HasPrefix(q, "INSERT INTO workspace_content_records(") && len(args) > 1 && args[1] == "activity":
			activities++
		case strings.HasPrefix(q, "INSERT INTO issue_actor_records("):
			actors++
		case strings.HasPrefix(q, "DELETE FROM issue_activity_cycles "):
			cycles++
		case strings.HasPrefix(q, "SELECT data,record_version FROM workspace_content_records"):
			probes++
		case strings.HasPrefix(q, "DELETE") && strings.Contains(q, "FROM record_journal_dirty"):
			dirty++
		}
		if len(args) > 1 && args[1] == "projects" {
			if strings.HasPrefix(q, "INSERT INTO workspace_metadata_records(") {
				upserts++
			}
			if strings.HasPrefix(q, "INSERT INTO metadata_search_documents(") {
				search++
			}
		}
	})
	input := importCommitInput{TeamID: f.data.Teams[0].ID, Mapping: map[string]string{"title": "title"}}
	f.service.commitImportSync(ctx, key, "hold", input, start)
	read, err := repo.HydrateWorkspaceMetadata(ctx, key, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "importJobs", ID: "hold"}}})
	if err != nil || len(read.Data.ImportJobs) != 1 || read.Data.ImportJobs[0].Status != "completed" || read.Data.ImportJobs[0].Imported != n {
		t.Fatalf("import failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()

	pages := 1
	if cfg.Driver == "sqlite" {
		pages = (n + 89) / 90
	}
	wantSearch, wantChecks, wantPackets := 4, 0, 0
	if cfg.Driver == "mysql" {
		// All 200 keys match on four locked pages. Content and search
		// share one session packet check.
		wantSearch, wantChecks, wantPackets = 0, 4, 1
	}
	if upserts != 0 || search != wantSearch || checks != wantChecks || packets != wantPackets || bodies != n {
		t.Errorf("project writes=%d search writes=%d checks=%d packets=%d body keys=%d", upserts, search, checks, packets, bodies)
	}
	if activities != pages || actors != pages || cycles != pages || probes != 0 {
		t.Errorf("activities=%d actors=%d cycles=%d probes=%d want %d pages and no probes", activities, actors, cycles, probes, pages)
	}
	if n == 200 && (dirty == 0 || dirty > 10) {
		t.Errorf("dirty deletes=%d", dirty)
	}
}
