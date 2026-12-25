package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestSmallProjectWritesPrepareBeforeMembershipLock(t *testing.T) {
	for _, create := range []bool{true, false} {
		name := "resource"
		if create {
			name = "create"
		}
		t.Run(name, func(t *testing.T) {
			if create && journalScaleDatabaseConfig(t).Driver == "mysql" {
				for _, mode := range []string{"suspend", "success", "role-change"} {
					t.Run(mode, func(t *testing.T) { checkMySQLProjectCreateMembership(t, mode) })
				}
				return
			}
			f := journalScaleDatabase(t)
			workspace, actor := f.data.Workspace.URLKey, f.data.Viewer
			const id = "prepared-project"
			if !create {
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "project resource fixture"), workspace, "project.created", id, nil, func(data *domain.Bootstrap) error {
					data.Projects = append(data.Projects, domain.Project{ID: id, Name: "Before"})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
				t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
			}
			view := coldIncrementalReloadedView(t, f, workspace)
			membershipReads, callbacks, events := 0, 0, 0
			view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
			ctx := WithSQLStatementObserver(ContextWithActor(t.Context(), actor), func(q string) {
				if strings.HasPrefix(q, "SELECT ") && strings.Contains(q, "FROM workspace_memberships") && strings.Contains(q, "status") {
					membershipReads++
					if view.dialect != "sqlite" && strings.Contains(q, " FOR SHARE") != (callbacks != 0) {
						t.Errorf("unexpected membership lock at callback count %d: %s", callbacks, q)
					}
				}
			})
			prepare := func() error {
				if membershipReads != 1 || callbacks != 0 {
					t.Errorf("callback after %d membership reads and %d callbacks", membershipReads, callbacks)
				}
				callbacks++
				if view.dialect == "sqlite" {
					return nil
				}
				// This update must finish before the callback returns. The
				// subsequent locking read must see and reject the suspension.
				change, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				_, err := f.db.ExecContext(change, `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, actor.ID)
				return err
			}
			var err error
			if create {
				err = view.CreateProjectRecord(ctx, workspace, domain.ProjectMutationInput{}, func(data *domain.Bootstrap, position *float64) (string, error) {
					data.Projects = []domain.Project{{ID: id, Name: "Prepared", Position: *position}}
					return id, prepare()
				})
			} else {
				link := domain.ProjectResource{ID: "prepared-link", ProjectID: id, URL: "https://example.test/project"}
				err = view.AddProjectResource(ctx, workspace, id, domain.ProjectResourceMutationInput{URL: &link.URL}, func(data *domain.Bootstrap) error {
					data.Projects[0].Resources = append(data.Projects[0].Resources, link)
					return prepare()
				})
			}
			if view.dialect == "sqlite" {
				if err != nil || events != 1 {
					t.Fatalf("project write published %d events: %v", events, err)
				}
			} else if !errors.Is(err, ErrAuthForbidden) || events != 0 {
				t.Fatalf("suspended actor's write published %d events: %v", events, err)
			}
			if membershipReads != 2 || callbacks != 1 {
				t.Fatalf("write made %d membership reads and %d callbacks", membershipReads, callbacks)
			}
		})
	}
}

// MySQL takes the membership lock after preparing the journal. An epoch
// conflict ends an attempt before persistence, so the next membership read
// belongs to a new, unlocked preparation even if a callback already ran.
func checkMySQLProjectCreateMembership(t *testing.T, mode string) {
	t.Helper()
	f := journalScaleDatabase(t)
	workspace, actor := f.data.Workspace.URLKey, f.data.Viewer
	workspaceID := f.data.Workspace.ID
	const id = "prepared-project"
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	var steps []string
	var events, hooks []string
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events = append(events, e.ID) })
	view.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e.ID) })
	ctx := WithSQLStatementObserver(ContextWithActor(t.Context(), actor), func(q string) {
		switch {
		case strings.HasPrefix(q, "SELECT m.generation,v.version,e.epoch,"):
			steps = append(steps, "snapshot")
		case strings.HasPrefix(q, "SELECT ") && strings.Contains(q, "FROM workspace_memberships") && strings.Contains(q, "status"):
			switch {
			case q == "SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?":
				steps = append(steps, "member")
			case strings.Contains(q, "LEFT JOIN team_memberships") && strings.HasSuffix(q, " FOR SHARE NOWAIT"):
				steps = append(steps, "lock-member")
			default:
				t.Errorf("unexpected membership statement: %s", q)
			}
		case q == "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=? FOR UPDATE NOWAIT":
			steps = append(steps, "lock-epoch")
		case strings.HasPrefix(q, "INSERT INTO workspace_metadata_records("):
			steps = append(steps, "project")
		case strings.HasPrefix(q, "INSERT INTO domain_events("):
			steps = append(steps, "event")
		case strings.HasPrefix(q, "INSERT INTO record_journal("):
			steps = append(steps, "journal")
		}
	})
	before, err := readAuthzEpoch(t.Context(), f.db, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	changed := false
	err = view.CreateProjectRecord(ctx, workspace, domain.ProjectMutationInput{}, func(data *domain.Bootstrap, position *float64) (string, error) {
		steps = append(steps, "callback-"+data.ViewerRole)
		if position == nil {
			t.Fatal("missing project position")
		}
		data.Projects = []domain.Project{{ID: id, Name: "Prepared by " + data.ViewerRole, Position: *position}}
		if mode != "success" && !changed {
			// A second writer must be able to change the grants before the
			// callback returns. Do not include its SQL in the create trace.
			change, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			q := "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?"
			if mode == "role-change" {
				q = "UPDATE workspace_memberships SET role='admin' WHERE workspace_id=? AND user_id=?"
			}
			if _, err := f.db.ExecContext(change, q, workspaceID, actor.ID); err != nil {
				return "", err
			}
			after, err := readAuthzEpoch(change, f.db, workspaceID)
			if err != nil || before == after {
				t.Fatalf("membership change did not advance the authorization epoch: %v", err)
			}
			changed = true
		}
		return id, nil
	})

	want := []string{"snapshot", "member", "callback-owner", "lock-epoch"}
	if mode != "success" {
		want = append(want, "snapshot", "member")
	}
	if mode == "role-change" {
		want = append(want, "callback-admin", "lock-epoch")
	}
	if mode != "suspend" {
		want = append(want, "project", "event", "journal", "lock-member")
	}
	if !slices.Equal(steps, want) {
		t.Fatalf("create steps %v, want %v, err=%v", steps, want, err)
	}
	var records, catalog, persisted int
	if readErr := f.db.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?),
		(SELECT COUNT(*) FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?),
		(SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=?)`,
		workspace, id, workspace, id, workspaceID, id).Scan(&records, &catalog, &persisted); readErr != nil {
		t.Fatal(readErr)
	}
	if mode == "suspend" {
		if !errors.Is(err, ErrAuthForbidden) || records+catalog+persisted+len(events)+len(hooks) != 0 {
			t.Fatalf("suspended create records=%d catalog=%d persisted=%d events=%v hooks=%v err=%v", records, catalog, persisted, events, hooks, err)
		}
		return
	}
	if err != nil || records != 1 || catalog != 1 || persisted != 1 || len(events) != 1 || !slices.Equal(events, hooks) {
		t.Fatalf("create records=%d catalog=%d persisted=%d events=%v hooks=%v err=%v", records, catalog, persisted, events, hooks, err)
	}
	wantName := "Prepared by owner"
	if mode == "role-change" {
		wantName = "Prepared by admin"
	}
	if got := documentPointStoredProject(t, f, id); got.Name != wantName {
		t.Fatalf("stored project name %q, want %q", got.Name, wantName)
	}
}

func TestSmallProjectCreateKeepsPreparationAcrossSQLiteActivity(t *testing.T) {
	if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); driver != "" && driver != "sqlite" {
		t.Skip("requires a SQLite write snapshot")
	}
	f := journalScaleDatabase(t)
	workspace, actor := f.data.Workspace.URLKey, f.data.Viewer
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	ctx := ContextWithActor(t.Context(), actor)
	const id = "project-after-activity"
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "project.created" {
			events++
		}
	})
	err := view.CreateProjectRecord(ctx, workspace, domain.ProjectMutationInput{}, func(data *domain.Bootstrap, position *float64) (string, error) {
		callbacks++
		// This commit invalidates the SQLite write snapshot without changing
		// the metadata revision or authority used to prepare the project.
		_, err := f.db.ExecContext(ctx, `UPDATE workspace_memberships SET last_seen_at=? WHERE workspace_id=? AND user_id=?`,
			formatStoredTime(time.Now().UTC().Add(time.Duration(callbacks)*time.Minute)), f.data.Workspace.ID, actor.ID)
		data.Projects = []domain.Project{{ID: id, Name: "Prepared", Position: *position}}
		return id, err
	})
	if err != nil || callbacks != 1 || events != 1 {
		t.Fatalf("create ran %d callbacks and published %d events: %v", callbacks, events, err)
	}
}

func TestSmallProjectResourcesKeepProgressHistory(t *testing.T) {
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
	if err := legacy.MutateWorkspace(WithMetadataFields(WithColdWork(ctx, "webhook fixture"), "webhooks"), data.Workspace.URLKey, "webhook.created", "resource-hook", nil, func(data *domain.Bootstrap) error {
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
