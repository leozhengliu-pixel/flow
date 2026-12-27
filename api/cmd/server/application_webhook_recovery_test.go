package main

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Run the rename on entry to the first workspace read, after WorkspaceKeys
// returned and before the store takes its read lock.
type webhookIndexContext struct {
	context.Context
	rename func()
}

func (c *webhookIndexContext) Err() error {
	if c.rename != nil {
		var pcs [16]uintptr
		frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
		for {
			frame, more := frames.Next()
			if strings.HasSuffix(frame.Function, ".BeginInstalledMetadataRead") {
				rename := c.rename
				c.rename = nil
				rename()
				break
			}
			if !more {
				break
			}
		}
	}
	return c.Context.Err()
}

func TestApplicationWebhookOwnerRename(t *testing.T) {
	f := scaleTeamCreateSetup(t)
	workspace, viewer := f.data.Workspace.URLKey, f.data.Viewer
	owner, err := f.repository.CreateWorkspace(store.ContextWithActor(t.Context(), viewer), "Hook owner", idgen.New("owner-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	from := owner.Workspace.URLKey
	t.Cleanup(func() { _ = f.repository.DeleteWorkspace(context.Background(), from) })
	const client = "moved-registration"
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), from, "application_grants.seed", "", nil, func(data *domain.Bootstrap) error {
		data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: "app-" + client, ClientID: client, Name: client, CreatorID: viewer.ID, WebhookEnabled: true, WebhookURL: "https://hooks.example.test/moved", WebhookResourceTypes: []string{"Issue"}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.scaleTriageWriterFixture.prepare = f.prepare(func(t *testing.T) {
		f.mutate(t, "application_grants.seed", func(data *domain.Bootstrap) {
			data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{ID: "grant-" + client, ClientID: client, UserID: viewer.ID, Scopes: []string{"read"}})
		})
	})
	s := f.service(t, "warm")
	s.reconcileApplicationWebhooks(t.Context(), workspace)
	before := f.applicationWebhookReconcileHooks(t)
	if !strings.Contains(before, client) {
		t.Fatal("expected a managed hook before the rename")
	}
	next := owner.Workspace
	next.URLKey = idgen.New("moved-")
	ctx := &webhookIndexContext{Context: t.Context(), rename: func() {
		if _, err := s.store.UpdateWorkspace(workspaceFixtureContext(t.Context()), from, next); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := s.store.UpdateWorkspace(workspaceFixtureContext(context.Background()), next.URLKey, owner.Workspace); err != nil {
				t.Error(err)
			}
		})
	}}
	s.reconcileApplicationWebhooks(ctx, workspace)
	if ctx.rename != nil || s.store.HasWorkspace(from) || !s.store.HasWorkspace(next.URLKey) {
		t.Fatal("owner did not move during index construction")
	}
	if f.applicationWebhookReconcileHooks(t) != before {
		t.Fatal("the managed hook changed during its owner's rename")
	}
}

func TestMemberWebhookChangeDuringRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A missing workspace refuses every pass without touching SQL.
		s := &server{store: &store.SQLiteStore{}}
		defer func() { <-s.backgroundWork().stop() }()
		const key = "pending"
		s.reconcileApplicationWebhooks(t.Context(), key)
		synctest.Wait()
		value, ok := s.webhookReconciles.Load(applicationReconcileKey{key, true})
		if !ok {
			t.Fatal("first refusal scheduled no retry")
		}
		state := value.(*applicationReconcile)
		for range 10 {
			s.queueApplicationWebhookReconcile(key, true)
		}
		for _, pass := range []string{"original retry", "new change", "new retry"} {
			synctest.Wait()
			if !state.waiting.Load() {
				t.Fatalf("no pass waiting for %s", pass)
			}
			<-time.After(applicationMemberPause)
			synctest.Wait()
			state.mu.Lock()
			started := state.started
			state.mu.Unlock()
			if !started.Equal(time.Now()) {
				t.Fatalf("%s did not run on its tick", pass)
			}
		}
		if state.waiting.Load() {
			t.Fatal("retry scheduled more work")
		}
	})
}

func TestApplicationWebhookInstallationLog(t *testing.T) {
	f := scaleTeamCreateSetup(t)
	workspace := f.data.Workspace.URLKey
	f.scaleTriageWriterFixture.prepare = f.prepare(func(t *testing.T) {
		f.mutate(t, "application_grants.seed", func(data *domain.Bootstrap) {
			data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: "app-log", ClientID: "log", Name: "Log", WebhookEnabled: true, WebhookURL: "https://hooks.example.test/log", CreatorID: f.data.Viewer.ID})
		})
	})
	s := f.service(t, "warm")
	defer func() { <-s.backgroundWork().stop() }()
	id := idgen.New("invalid-date-")
	f.exec(t, `INSERT INTO application_installations(id,workspace_key,client_id,user_id,data,webhook_secret) VALUES(?,?,?,?,?,'')`, id, workspace, id, id, []byte(`{"createdAt":"fixture-date-value"}`))
	defer f.exec(t, `DELETE FROM application_installations WHERE id=?`, id)
	logs := newWorkspaceCapture(t)
	s.reconcileApplicationWebhooks(t.Context(), workspace)
	got := logs.String()
	if strings.Contains(got, "fixture-date-value") || !strings.Contains(got, "workspace="+workspace) || !strings.Contains(got, "invalid_timestamp") {
		t.Fatal("expected only the workspace and timestamp error kind")
	}
}

func TestApplicationWebhookCoverageSkip(t *testing.T) {
	f := scaleTeamCreateSetup(t)
	s := f.service(t, "warm")
	defer func() { <-s.backgroundWork().stop() }()
	key := f.data.Workspace.URLKey
	if err := s.store.WithdrawInstalledWorkspaceForTesting(key); err != nil {
		t.Fatal(err)
	}
	logs := newWorkspaceCapture(t)
	for range 2 {
		s.reconcileApplicationWebhooks(t.Context(), key)
		s.recordTeamMemberAudit(t.Context(), key, teamMemberAuditActor{}, "", []domain.TeamMemberChange{{TeamID: f.public, UserID: f.data.Viewer.ID, Action: domain.TeamMemberAdded}}, nil)
	}
	if _, ok := s.webhookReconciles.Load(applicationReconcileKey{key, true}); ok {
		t.Error("scheduled a retry for an uncovered workspace")
	}
	if strings.Count(logs.String(), "Application webhooks: skipping workspace="+key+" ") != 1 {
		t.Error("expected one coverage notice")
	}
}
