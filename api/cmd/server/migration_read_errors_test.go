package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestMigrationReadsBeforeDelivery(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		key, user := f.data.Workspace.URLKey, f.data.Viewer
		ctx := context.WithValue(store.ContextWithActor(workspaceFixtureContext(t.Context()), user), authUserContextKey{}, user)
		source := domain.User{ID: "source", Email: "invite@example.test"}
		raw, err := json.Marshal(domain.MigrationBundle{Workspace: f.data.Workspace, Users: []domain.User{source}})
		if err != nil {
			t.Fatal(err)
		}
		job := domain.MigrationJob{ID: idgen.New("migration_"), UserID: user.ID, Status: "mapping", Target: "flow", Bundle: raw, CreatedAt: time.Now().UTC(), Mappings: []domain.MigrationEntityMapping{migrationMapping("user", source.ID, "Invite", "", "", "invite")}}
		if err := repo.MutateWorkspace(ctx, key, "migration.previewed", job.ID, nil, func(data *domain.Bootstrap) error {
			data.MigrationJobs = append(data.MigrationJobs, job)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		invites := func() int {
			items, err := repo.ListInvitations(ctx, f.data.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			return len(items)
		}
		var sink *mailSink
		f.service.mailer, sink = newSinkMailer(t)
		for _, tc := range []struct {
			name    string
			handler http.HandlerFunc
			status  string
		}{{"bundle", f.service.downloadMigrationBundle, ""}, {"invite", f.service.inviteMigrationUsers, "mapping"}, {"execute", f.service.executeMigration, "completed"}, {"rollback", f.service.rollbackMigration, "rolled_back"}} {
			request := func(ctx context.Context) *httptest.ResponseRecorder {
				method := http.MethodPost
				if tc.name == "bundle" {
					method = http.MethodGet
				}
				r := httptest.NewRequestWithContext(ctx, method, "/api/migrations/"+tc.name, strings.NewReader("{}"))
				r.SetPathValue("id", job.ID)
				r.Header.Set("X-Workspace-Key", key)
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				tc.handler(w, r)
				return w
			}
			before := invites()
			for _, failure := range []struct {
				cause  error
				status int
			}{{syscall.ECONNRESET, 503}, {errors.New("invalid stored record"), 500}} {
				fault := refuseQuery(ctx, ".SelectedMembers")
				fault.cause = failure.cause
				w := request(fault)
				if !fault.fired.Load() || w.Code != failure.status || w.Header().Get("Content-Disposition") != "" || invites() != before || len(sink.take()) != 0 {
					t.Fatalf("%s with refused directory got %d, fault fired=%t", tc.name, w.Code, fault.fired.Load())
				}
			}
			w := request(ctx)
			if w.Code != 200 {
				t.Fatalf("%s retry got %d", tc.name, w.Code)
			}
			if tc.name == "bundle" {
				var b domain.MigrationBundle
				if json.Unmarshal(w.Body.Bytes(), &b) != nil || b.Workspace.ID != f.data.Workspace.ID || len(b.Users) == 0 {
					t.Fatal("missing exported data")
				}
				continue
			}
			var saved domain.MigrationJob
			if json.Unmarshal(w.Body.Bytes(), &saved) != nil || saved.Status != tc.status || saved.ID != job.ID {
				t.Fatalf("unexpected %s result", tc.name)
			}
			if tc.name == "invite" {
				if len(saved.Mappings) != 1 || saved.Mappings[0].Status != "invited" || invites() != before+1 || len(sink.take()) != 1 {
					t.Fatal("missing invitation result")
				}
				if request(ctx).Code != 200 || invites() != before+1 || len(sink.take()) != 0 {
					t.Fatal("repeated invitation")
				}
			}
		}
	}
}

func TestPersonalArchiveRequiresCompleteReads(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		key, user := f.data.Workspace.URLKey, f.data.Viewer
		ctx := workspaceFixtureContext(t.Context())
		save := func(missing bool) {
			message := domain.AgentMessage{ID: "msg", Role: "user", Content: "One answer"}
			if missing {
				message.Content = ""
				message.Offloaded = domain.OffloadedContent{"content": {Key: "missing", Size: 12}}
			}
			if err := repo.MutateWorkspace(ctx, key, "agent.session_created", "chat", nil, func(data *domain.Bootstrap) error {
				data.AgentSessions = []domain.AgentSession{{ID: "chat", UserID: user.ID, Messages: []domain.AgentMessage{message}, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		export := func(ctx context.Context, ok bool) {
			t.Helper()
			path, size, err := f.service.writePersonalDataArchive(ctx, idgen.New("archive-"), user.ID)
			if ok && (err != nil || path == "" || size == 0) || !ok && (err == nil || path != "" || size != 0) {
				t.Fatalf("archive published=%t, expected %t, err=%v", path != "", ok, err)
			}
		}
		fault := failSettingsRead(ctx, ".AccountCreatedAt", syscall.ECONNRESET)
		export(fault, false)
		if !fault.fired.Load() {
			t.Fatal("missing account read")
		}
		save(true)
		bodyFault := refuseQuery(ctx, ".LoadAgentSessionBodies")
		export(bodyFault, false)
		if !bodyFault.fired.Load() {
			t.Fatal("missing chat body lookup")
		}
		export(ctx, true)
		save(false)
		export(ctx, true)
	}
}
