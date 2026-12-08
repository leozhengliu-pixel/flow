package store

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestScaleProjectLinkedIssueCreateBudget(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	metadataLogicalSpoolCounting.Store(true)
	t.Cleanup(func() {
		metadataLogicalSpoolCounting.Store(false)
		legacyMetadataPointRefusedForTesting.Store(false)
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
		create(view, "warm", 2, 1, 1)
		cost := create(view, "measured", 2, 1, 2)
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
			legacyMetadataPointRefusedForTesting.Store(true)
			create(view, "refused", 2, 2, 3)
			legacyMetadataPointRefusedForTesting.Store(false)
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
	// The point plan walks frame headers. It must not reread project bodies.
	if large.read-small.read > (largeBytes-smallBytes)/16 {
		t.Fatal("create read unrelated project bodies")
	}
}
