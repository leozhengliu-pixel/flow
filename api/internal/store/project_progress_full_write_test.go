package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// The 2000-project case is a top-level test of its own so CI can shard it apart
// from the smaller cases and run it from the race-only binary without coverage
// (suite race-nocover in scripts/ci/go-test-selections.tsv): with the race
// detector and atomic coverage it took about half an hour.
func TestProjectProgressFullIssueWriteReadBudget(t *testing.T) {
	testProjectProgressFullIssueWriteReadBudget(t, 0, 1, 400)
	// Unrelated histories that end yesterday: a fixture seeded before
	// midnight UTC and measured after it.
	testProjectProgressFullIssueWriteReadBudget(t, 1, 3)
}

func TestProjectProgressFullIssueWriteReadBudgetLargeWorkspace(t *testing.T) {
	testProjectProgressFullIssueWriteReadBudget(t, 0, 2000)
}

// daysOld dates the fixture's unrelated project histories that many days
// before today.
func testProjectProgressFullIssueWriteReadBudget(t *testing.T, daysOld int, counts ...int) {
	for _, count := range counts {
		name := fmt.Sprint(count)
		if daysOld > 0 {
			name += fmt.Sprintf("_from_%d_days_ago", daysOld)
		}
		t.Run(name, func(t *testing.T) {
			f := journalScaleDatabase(t)
			workspace := f.data.Workspace.URLKey
			now := utcDay(time.Now().UTC())
			start := now.AddDate(0, 0, -7*299).Format("2006-01-02")
			project := domain.Project{ID: "progress-budget-0", Name: "Linked project", StartDate: &start}
			issue := domain.Issue{
				ID: "progress-budget-issue", Identifier: "P-1", Number: 1, Version: 1,
				Title: "Estimate update", Team: f.data.Teams[0], State: f.data.States[0],
				Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now,
				Project: &domain.ProjectSummary{ID: project.ID, Name: project.Name},
			}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.progress_budget_seed", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = []domain.Project{project}
				data.Issues = []domain.Issue{issue}
				refreshProjectProgressHistories(data, now)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			empty := domain.Project{Name: "Unrelated project", StartDate: &start}
			refreshProjectProgress(&empty, nil, nil, nil, nil, now.AddDate(0, 0, -daysOld))
			if len(empty.ProgressHistory) != 300 {
				t.Fatal("expected 300 weekly points")
			}
			// Keep fixture transactions below the normal transaction byte limit.
			for offset := 1; offset < count; offset += 100 {
				tx, err := f.db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				for i := offset; i < min(offset+100, count); i++ {
					empty.ID = fmt.Sprintf("progress-budget-%d", i)
					raw, err := marshalMetadataRecord(empty)
					if err != nil {
						t.Fatal(err)
					}
					if err := writeMetadataRecordRow(t.Context(), tx, workspace, metadataRecordKey{"projects", empty.ID}, metadataRecord{data: raw, order: i}, nil); err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			ctx := WithColdWork(t.Context(), "project progress check")
			installed, ok := f.WorkspaceMetadataForRead(ctx, workspace)
			if !ok || len(installed.Projects) != count || !projectProgressOmitted(installed.Projects[0]) {
				t.Fatal("fixture must have record-backed progress outside the resident image", len(installed.Projects))
			}
			write := func(estimate *float64, observed bool) (int, time.Duration) {
				t.Helper()
				reads := 0
				writeCtx := ctx
				if observed {
					writeCtx = WithSQLStatementObserver(writeCtx, func(query string) {
						if !strings.HasPrefix(query, "SELECT ") || !strings.Contains(query, "FROM workspace_metadata_records") {
							return
						}
						// The only metadata row locked by this callback is its project.
						if !strings.Contains(query, "field='projects'") && !strings.HasPrefix(query, "SELECT record_key,data") {
							return
						}
						if _, bound, ok := strings.Cut(query, "record_key IN ("); ok {
							keys, _, _ := strings.Cut(bound, ")")
							reads += strings.Count(keys, "?")
						} else if strings.Contains(query, "record_key=?") {
							reads++
						} else {
							reads += count
						}
					})
				}
				began := time.Now()
				if err := f.MutateWorkspace(writeCtx, workspace, "issue.updated", issue.ID, nil, func(data *domain.Bootstrap) error {
					data.Issues[0].Title += "!"
					data.Issues[0].Estimate = estimate
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return reads, time.Since(began)
			}
			// A stored history ends on the UTC day of the write that last
			// refreshed it. The first full write on a later day extends every
			// such history to today and the write after it checks again the
			// histories the first one rebuilt: daily work, not the per-write
			// cost measured here. Two settling writes absorb it when the
			// fixture is from an earlier day, and a measurement during which
			// the UTC day changed (the nightly CI runs across midnight) is
			// repeated on the new day.
			var times []time.Duration
			var reads []int
			for attempt := 1; ; attempt++ {
				day := utcDay(time.Now())
				write(nil, false)
				write(nil, false)
				if err := f.MutateWorkspace(ctx, workspace, "workspace.agent_guidance_updated", "", nil, func(data *domain.Bootstrap) error {
					data.Workspace.Name += " updated"
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				times, reads = nil, nil
				for estimate := 2.0; estimate <= 4; estimate++ {
					n, took := write(new(estimate), true)
					reads = append(reads, n)
					times = append(times, took)
				}
				if attempt == 2 || utcDay(time.Now()).Equal(day) {
					break
				}
				t.Logf("the UTC day changed during the measurement (reads %v); measuring again", reads)
			}
			slices.Sort(times)
			t.Logf("projects=%d project_record_reads=%v median=%v", count, reads, times[len(times)/2])
			if !slices.Equal(reads, []int{1, 1, 1}) {
				t.Fatal("a full issue write must read its project's record once")
			}
		})
	}
}

func TestProjectProgressFullWriteRechecksUnrelatedHistory(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	now := utcDay(time.Now().UTC())
	start := now.AddDate(0, 0, -7)
	projects := []domain.Project{
		{ID: "progress-edited", Name: "Edited", StartDate: new(start.Format("2006-01-02"))},
		{ID: "progress-other", Name: "Other", StartDate: new(start.Format("2006-01-02"))},
	}
	issues := make([]domain.Issue, len(projects))
	for i, project := range projects {
		issues[i] = domain.Issue{
			ID: project.ID + "-issue", Identifier: fmt.Sprintf("P-%d", i+1), Number: i + 1, Version: 1,
			Title: project.Name, Team: f.data.Teams[0], State: f.data.States[0], Estimate: new(2.0),
			Creator: f.data.Viewer, CreatedAt: start, UpdatedAt: start,
			Project: &domain.ProjectSummary{ID: project.ID, Name: project.Name},
		}
	}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.progress_check_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects, data.Issues = slices.Clone(projects), issues
		refreshProjectProgressHistories(data, now)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	write := func(activity bool) {
		t.Helper()
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "project progress check"), workspace, "issue.updated", issues[0].ID, nil, func(data *domain.Bootstrap) error {
			for i := range data.Issues {
				if data.Issues[i].ID == issues[0].ID {
					data.Issues[i].Title += "!"
				}
			}
			if activity {
				data.Activities[issues[1].ID] = append(data.Activities[issues[1].ID], domain.ActivityEvent{
					ID: "progress-other-transition", Type: "issue.updated", Actor: f.data.Viewer,
					CreatedAt: now, Metadata: map[string]string{"estimateBefore": "9"},
				})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	storedOther := func(want float64) domain.Project {
		t.Helper()
		stored, err := f.fullProjectRecords(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		for _, project := range stored {
			if project.ID == projects[1].ID {
				if len(project.ProgressHistory) == 0 || project.ProgressHistory[0].ScopeEstimate != want {
					t.Fatalf("unrelated project's first estimate = %v, want %v", project.ProgressHistory, want)
				}
				return project
			}
		}
		t.Fatal("missing unrelated project")
		return domain.Project{}
	}
	write(false)
	storedOther(2)
	write(true)
	write(false)
	stale := storedOther(9)
	stale.ProgressHistory[0].ScopeEstimate = 123
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	journalScalePut(t, tx, workspace, "projects", stale.ID, stale)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	storedOther(123)
	write(false)
	storedOther(9)
}

func TestImportProjectProgressDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	ctx := WithColdWork(t.Context(), "import progress fixture")
	today := utcDay(time.Now())
	start := today.AddDate(0, 0, -14)
	states := progressStates(f.data)
	if states["state_todo"].Type != "unstarted" || states["state_done"].Type != "completed" {
		t.Fatal("expected the default unstarted and completed states")
	}
	project := func(id string) *domain.ProjectSummary { return &domain.ProjectSummary{ID: id, Name: id} }
	issue := func(number int, id string) domain.Issue {
		name := fmt.Sprintf("I-%d", number)
		return domain.Issue{ID: name, Number: number, Identifier: name, Version: 1, Title: name,
			Team: f.data.Teams[0], Creator: f.data.Viewer, State: states["state_todo"], Estimate: new(2.0),
			Project: project(id), CreatedAt: start, UpdatedAt: start}
	}
	if err := f.MutateWorkspace(ctx, key, "test.import_progress", "", nil, func(data *domain.Bootstrap) error {
		for i, id := range []string{"from", "to", "stale", "steady"} {
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: id})
			data.Issues = append(data.Issues, issue(i+1, id))
		}
		refreshProjectProgressHistories(data, today, f.db.projectProgressCompaction)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	stored := func() []domain.Project {
		t.Helper()
		projects, err := f.fullProjectRecords(ctx, key)
		if err != nil || len(projects) != 4 {
			t.Fatalf("stored projects=%d err=%v", len(projects), err)
		}
		return projects
	}
	imported := issue(5, "from")
	imported.ExternalSource = "csv:five"
	run := func(name string, change func(*domain.Bootstrap), want ...string) {
		t.Helper()
		var rebuilt []string
		var activities, checks int
		write := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			switch {
			case strings.Contains(q, "FROM issue_records i LEFT JOIN issue_attribute_records") && strings.Contains(q, "i.project_id=?"):
				rebuilt = append(rebuilt, args[1].(string))
			case strings.Contains(q, progressActivityRows):
				activities++
			case strings.Contains(q, "FROM workspace_metadata_records") && strings.Contains(q, "field='projects'"):
				checks++
			}
		})
		if err := f.MutateWorkspace(write, key, "import.committed", name, nil, func(data *domain.Bootstrap) error {
			change(data)
			data.ImportJobs = append(data.ImportJobs, domain.ImportJob{ID: name, UserID: data.Viewer.ID, Status: "completed", UpdatedAt: today})
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		slices.Sort(rebuilt)
		if !slices.Equal(rebuilt, want) || activities != len(want) {
			t.Errorf("%s: rebuilt %v with %d activity queries, want %v", name, rebuilt, activities, want)
		}
		if name == "flat" && checks > 1 {
			t.Errorf("an import without projects read the project histories %d times", checks)
		}
		// Replay every project from the committed records, as the full rebuild did.
		for _, got := range stored() {
			full := got
			clearProjectProgressHistories(&full)
			if _, err := rebuildProjectProgress(ctx, f.db, key, &f.data, &full, states, today); err != nil {
				t.Fatal(err)
			}
			if !sameProjectProgressHistories(got, full) {
				t.Errorf("%s project %s: stored %v, full rebuild %v", name, got.ID, got.ProgressHistory, full.ProgressHistory)
			}
		}
	}
	run("new", func(data *domain.Bootstrap) { data.Issues = append([]domain.Issue{imported}, data.Issues...) }, "from")
	existing := func(data *domain.Bootstrap) *domain.Issue {
		t.Helper()
		for i := range data.Issues {
			if data.Issues[i].ExternalSource == imported.ExternalSource {
				return &data.Issues[i]
			}
		}
		t.Fatal("missing imported issue")
		return nil
	}
	run("move", func(data *domain.Bootstrap) { existing(data).Project = project("to") }, "from", "to")
	run("complete", func(data *domain.Bootstrap) {
		item := existing(data)
		data.Activities[item.ID] = append(data.Activities[item.ID], domain.ActivityEvent{
			ID: "transition", Type: "issue.updated", Actor: data.Viewer, CreatedAt: today,
			Metadata: domain.ActivityMetadata{"stateBeforeId": item.State.ID, "stateBeforeType": item.State.Type},
		})
		item.State, item.CompletedAt = states["state_done"], &today
	}, "to")
	// A repeated source is already present and contributes no new issue.
	run("repeat", func(data *domain.Bootstrap) { existing(data) })
	run("title-only", func(data *domain.Bootstrap) { existing(data).Title = "Updated title" })
	run("flat", func(data *domain.Bootstrap) {
		next := issue(6, "")
		next.Project = nil
		data.Issues = append([]domain.Issue{next}, data.Issues...)
	})

	projects := stored()
	index := slices.IndexFunc(projects, func(p domain.Project) bool { return p.ID == "stale" })
	if index < 0 || len(projects[index].ProgressHistory) == 0 {
		t.Fatal("missing history before stale import")
	}
	stale := projects[index]
	stale.ProgressHistory[0].ScopeEstimate = 123
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	journalScalePut(t, tx, key, "projects", stale.ID, stale)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(stored(), func(p domain.Project) bool { return p.ID == stale.ID && sameProjectProgressHistories(p, stale) }) {
		t.Fatal("stored history did not become stale")
	}
	run("repeat-with-stale-history", func(data *domain.Bootstrap) { existing(data) }, "stale")
}
