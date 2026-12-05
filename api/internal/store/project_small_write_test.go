package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestSmallProjectResourcesKeepProgressHistory(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	path := filepath.Join(t.TempDir(), "flow.db")
	open := func() *SQLiteStore {
		t.Helper()
		repo, err := OpenSQLiteTestFixture(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		return repo
	}
	ctx := t.Context()
	legacy := open()
	data := legacy.Bootstrap()
	if err := legacy.MutateWorkspace(WithMetadataFields(ctx, "webhooks"), data.Workspace.URLKey, "webhook.created", "resource-hook", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: "resource-hook", URL: "https://example.test/hook", Enabled: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	project := data.Projects[0]
	previous := domain.ProjectResource{ID: "existing-link", ProjectID: project.ID, Type: "link", URL: "https://example.test/existing", PinnedTeamIDs: []string{}}
	project.Resources = []domain.ProjectResource{previous}
	project.Milestones = []domain.ProjectMilestone{{ID: "template-milestone", Name: "Release"}}
	points := make([]domain.ProjectProgressHistoryPoint, 300)
	for i := range points {
		points[i] = domain.ProjectProgressHistoryPoint{Date: time.Unix(int64(i)*86400, 0).UTC(), Value: float64(i), ScopeCount: i + 1}
	}
	project.IssueCountHistory, project.ScopeHistory = points, points
	project.CompletedScopeHistory, project.ProgressHistory = points, points
	raw, err := json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	budget := newMetadataHydrationBudget()
	if err := budget.consume(raw); !errors.Is(err, ErrMetadataPageBudget) {
		t.Fatalf("project needs to exceed the point writer's hydration budget, got %v", err)
	}
	const where = ` FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`
	if _, err := legacy.db.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?`, raw, data.Workspace.URLKey, project.ID); err != nil {
		t.Fatal(err)
	}
	prepared, err := legacy.PrepareBoundedMetadata(ctx)
	if err != nil || !prepared.Ready {
		t.Fatalf("prepare scoped writes: ready=%v, err=%v", prepared.Ready, err)
	}
	t.Setenv("FLOW_BOUNDED_METADATA", "on")
	repo := open()
	if !repo.SmallRecordWritesEnabled() {
		t.Fatal("scoped writes are disabled")
	}
	link := domain.ProjectResource{ID: "scoped-link", ProjectID: project.ID, Type: "link", URL: "https://example.test/handbook", PinnedTeamIDs: []string{}}
	var events []string
	repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		events = append(events, event.Type)
		var payload struct{ Entity domain.Project }
		want := []domain.ProjectResource{previous}
		if event.Type == "project.resource_created" {
			want = append(want, link)
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.Entity.ID != project.ID ||
			len(payload.Entity.ProgressHistory) != 0 || !reflect.DeepEqual(payload.Entity.Milestones, project.Milestones) ||
			!reflect.DeepEqual(payload.Entity.Resources, want) {
			t.Errorf("unexpected project event projection: %v", err)
		}
	})
	var webhooks []domain.DomainEvent
	repo.SetWebhookSink(func(_ string, event domain.DomainEvent) { webhooks = append(webhooks, event) })
	missing := errors.New("missing resource")
	update := func(add bool) func(*domain.Bootstrap) error {
		return func(data *domain.Bootstrap) error {
			if len(data.Projects) == 0 {
				return missing
			}
			p := &data.Projects[0]
			if len(p.ProgressHistory) != 0 || len(p.IssueCountHistory) != 0 || len(p.ScopeHistory) != 0 || len(p.CompletedScopeHistory) != 0 {
				t.Fatal("resource callback received project histories")
			}
			if add {
				p.Resources = append(p.Resources, link)
			} else {
				p.Resources = slices.DeleteFunc(p.Resources, func(r domain.ProjectResource) bool { return r.ID == link.ID })
			}
			p.UpdatedAt = time.Now().UTC()
			return nil
		}
	}
	check := func(wantLink bool) {
		t.Helper()
		var raw []byte
		if err := repo.db.QueryRowContext(ctx, `SELECT data`+where, data.Workspace.URLKey, project.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var stored domain.Project
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(stored.Resources, func(r domain.ProjectResource) bool { return r.ID == link.ID }) != wantLink ||
			!reflect.DeepEqual(stored.Milestones, project.Milestones) ||
			!slices.Equal(stored.IssueCountHistory, points) || !slices.Equal(stored.ScopeHistory, points) ||
			!slices.Equal(stored.CompletedScopeHistory, points) || !slices.Equal(stored.ProgressHistory, points) {
			t.Fatal("scoped resource write changed histories or the template milestone, or failed to persist the link change")
		}
	}
	denied := ContextWithActor(ctx, domain.User{ID: "removed-member"})
	denyMutation := func(*domain.Bootstrap) error {
		t.Fatal("resource callback ran without an active workspace membership")
		return nil
	}
	if err := repo.AddProjectResource(denied, data.Workspace.URLKey, project.ID, domain.ProjectResourceMutationInput{URL: &link.URL}, denyMutation); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("add without active membership: %v", err)
	}
	if err := repo.AddProjectResource(ctx, data.Workspace.URLKey, project.ID, domain.ProjectResourceMutationInput{URL: &link.URL}, update(true)); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := repo.RemoveProjectResource(denied, data.Workspace.URLKey, project.ID, link.ID, denyMutation); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("remove without active membership: %v", err)
	}
	if err := repo.RemoveProjectResource(ctx, data.Workspace.URLKey, project.ID, link.ID, update(false)); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := repo.RemoveProjectResource(ctx, data.Workspace.URLKey, project.ID, link.ID, update(false)); !errors.Is(err, missing) {
		t.Fatalf("repeated removal: %v", err)
	}
	if !slices.Equal(events, []string{"project.resource_created", "project.resource_deleted"}) {
		t.Fatalf("resource events = %v", events)
	}
	if len(webhooks) != len(events) {
		t.Fatalf("got %d webhook events, want %d", len(webhooks), len(events))
	}
	for i, event := range webhooks {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(event.PreviousValues, &fields); err != nil || len(fields) != 2 || fields["updatedAt"] == nil || event.Type != events[i] {
			t.Fatalf("unexpected resource event previous values: %s (%v)", event.PreviousValues, err)
		}
		var resources []domain.ProjectResource
		want := []domain.ProjectResource{previous, link}[:i+1]
		if err := json.Unmarshal(fields["resources"], &resources); err != nil || !reflect.DeepEqual(resources, want) {
			t.Fatalf("unexpected previous resources: %s (%v)", fields["resources"], err)
		}
	}
}

func TestSmallProjectWritePositionAfterDocumentLink(t *testing.T) {
	ctx := t.Context()
	project := domain.Project{ID: "project", Position: 40}
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Projects: []domain.Project{project}}, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	index, err := buildDocumentProjectIndex(ctx, source, nil, nil, false)
	if err != nil || index == nil {
		t.Fatalf("initial project index: %v", err)
	}
	partial := domain.Project{ID: project.ID, Resources: []domain.ProjectResource{{ID: "document"}}}
	a := &smallRecordAttempt{source: source}
	updated, err := a.replaceFields(ctx, "projects", 0, map[string]reflect.Value{"Resources": reflect.ValueOf(partial.Resources)})
	if err != nil {
		t.Fatal(err)
	}
	defer updated.Release()
	next, err := buildDocumentProjectIndex(ctx, updated, index, []residentRecordChange{{field: "projects", ordinal: 0, after: partial}}, false)
	if err != nil || next == nil || next.nextPosition != 41 {
		t.Fatalf("project position was lost in the resource edit: %v", err)
	}
}
