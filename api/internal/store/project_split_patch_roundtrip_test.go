package store

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A resource-only patch must leave the phase-2 history intact. Converting
// the whole parent through a database JSON type can turn -0 into 0 even
// though the independent history still holds -0. Float equality misses it.
func TestProjectSplitPatchResourceRoundTrip(t *testing.T) {
	p := domain.Project{
		ID: "patch-project", Name: "Patch", Resources: []domain.ProjectResource{},
		Comments:               []domain.Comment{{ID: "comment", Body: "keep"}},
		IssueCountHistory:      []domain.ProjectProgressHistoryPoint{{Value: 3}},
		ScopeHistory:           []domain.ProjectProgressHistoryPoint{},
		InProgressScopeHistory: []domain.ProjectProgressHistoryPoint{{Value: 1}},
		ProgressHistory:        []domain.ProjectProgressHistoryPoint{{Value: math.Copysign(0, -1)}},
		ProgressHistoryCompact: true,
	}
	f := projectBackfillFixture(t, p)
	ctx, w := ContextWithActor(t.Context(), f.data.Viewer), f.data.Workspace
	// Keep the legacy explicit [] and null that a typed marshal omits.
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, struct {
		domain.Project
		Scope     []domain.ProjectProgressHistoryPoint `json:"scopeHistory"`
		Completed []domain.ProjectProgressHistoryPoint `json:"completedScopeHistory"`
	}{p, p.ScopeHistory, nil})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1); err != nil || page.completed != 1 {
		t.Fatalf("backfill %+v: %v", page, err)
	}
	view := coldIncrementalReloadedView(t, f, w.URLKey)
	if !view.SmallRecordWritesEnabled() {
		t.Fatal("resource patch writer disabled")
	}
	link := domain.ProjectResource{ID: "link", ProjectID: p.ID, Type: "link", URL: "https://example.test/project", PinnedTeamIDs: []string{}}
	var events []string
	view.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
		if workspace != w.URLKey || event.AggregateID != p.ID || event.ActorID != f.data.Viewer.ID || event.ID == "" {
			t.Error("resource event lost workspace, project or actor identity")
		}
		events = append(events, event.Type)
	})
	var version int64
	check := func(stage string, wantLink bool) {
		t.Helper()
		var raw []byte
		var next int64
		if err := f.db.QueryRowContext(ctx, `SELECT p.data,v.version FROM workspace_metadata_records p
			JOIN record_versions v ON v.workspace_key=p.workspace_key AND v.field=p.field AND v.record_key=p.record_key
			WHERE p.workspace_key=? AND p.field='projects' AND p.record_key=? AND v.deleted=0`, w.URLKey, p.ID).Scan(&raw, &next); err != nil {
			t.Fatal(err)
		}
		if next <= version {
			t.Fatalf("%s: project version did not advance from %d to %d", stage, version, next)
		}
		version = next
		var got domain.Project
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if wantLink && (len(got.Resources) != 1 || got.Resources[0].ID != link.ID) || !wantLink && len(got.Resources) != 0 {
			t.Fatalf("%s: wrong resource set", stage)
		}
		if !reflect.DeepEqual(projectSplitProgressImage(&got), projectSplitProgressImage(&p)) || !math.Signbit(got.ProgressHistory[0].Value) {
			t.Errorf("%s: resource patch changed embedded progress", stage)
		}
		if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
			t.Errorf("%s: independent rows diverged from parent: %v", stage, err)
		}
		checkProjectSplitProgress(t, f, p)
	}
	check("backfill", false)
	mutate := func(add bool) func(*domain.Bootstrap) error {
		return func(data *domain.Bootstrap) error {
			if data.Viewer.ID != f.data.Viewer.ID || data.ViewerRole == "" || len(data.Projects) != 1 || data.Projects[0].ID != p.ID {
				return ErrAuthForbidden
			}
			project := &data.Projects[0]
			if add {
				project.Resources = append(project.Resources, link)
			} else {
				if len(project.Resources) != 1 || project.Resources[0].ID != link.ID {
					return ErrConcurrentWrite
				}
				project.Resources = project.Resources[:0]
			}
			project.UpdatedAt = time.Now().UTC()
			return nil
		}
	}
	if err := view.AddProjectResource(ctx, w.URLKey, p.ID, domain.ProjectResourceMutationInput{URL: &link.URL}, mutate(true)); err != nil {
		t.Fatal(err)
	}
	check("add", true)
	if err := view.RemoveProjectResource(ctx, w.URLKey, p.ID, link.ID, mutate(false)); err != nil {
		t.Fatal(err)
	}
	check("remove", false)
	if !reflect.DeepEqual(events, []string{"project.resource_created", "project.resource_deleted"}) {
		t.Fatalf("resource events %v", events)
	}
}
