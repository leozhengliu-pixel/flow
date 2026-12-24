package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

func TestProjectSummaryAdmissionRace(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	member, actor := resourceAccessScaleJoin(t, f, "Summary editor", idgen.New("summary-member-")+"@example.test", "member", "scope-public")
	_, other := resourceAccessScaleJoin(t, f, "Other editor", idgen.New("other-")+"@example.test", "member", "scope-public")
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("summary-lag"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	reader := openScaleServerTestStore(t, config)
	var refreshes atomic.Int64
	peer := &server{store: reader, coordinator: coordinator, uploadPath: t.TempDir(),
		reloadWorkspaceFn: func(context.Context, string) error {
			refreshes.Add(1)
			return errors.New("summary waited for a workspace refresh")
		},
	}
	peer.coordinationStarted.Store(true)
	handler := newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	const project = "scope-allowed-project"
	for _, test := range []struct {
		name           string
		status         int
		checks, events int64
	}{
		{"unrelated", http.StatusOK, 2, 1},
		{"continuous", http.StatusServiceUnavailable, 2, 0},
		{"during preparation", http.StatusOK, 2, 1},
		{"continuous during preparation", http.StatusServiceUnavailable, 2, 0},
		{"revoked", http.StatusForbidden, 1, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := writer.UpdateMemberRole(t.Context(), id, other.ID, "member"); err != nil {
				t.Fatal(err)
			}
			var checks, events, preparations atomic.Int64
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if strings.Contains(q, "INSERT INTO domain_events(") && len(args) >= 3 && args[1] == "project.updated" && args[2] == project {
					events.Add(1)
				}
				if strings.HasSuffix(test.name, "during preparation") && strings.Contains(q, "SELECT m.generation,b.version,e.epoch,") {
					n := preparations.Add(1)
					if n == 1 || test.name == "continuous during preparation" {
						role := "admin"
						if n%2 == 0 {
							role = "member"
						}
						if err := writer.UpdateMemberRole(t.Context(), id, other.ID, role); err != nil {
							t.Error(err)
						}
					}
				}
				if !strings.Contains(q, "FROM workspace_states w CROSS JOIN record_journal_mode m") || !strings.Contains(q, "LEFT JOIN auth_sessions s") {
					return
				}
				// The pinned read has ended. Move the live epoch before the final check.
				n := checks.Add(1)
				var err error
				switch {
				case test.name == "revoked" && n == 1:
					err = writer.RemoveMember(t.Context(), id, actor.ID)
				case test.name == "unrelated" && n == 1:
					err = writer.UpdateMemberRole(t.Context(), id, other.ID, "admin")
				case test.name == "continuous":
					role := "admin"
					if n%2 == 0 {
						role = "member"
					}
					err = writer.UpdateMemberRole(t.Context(), id, other.ID, role)
				}
				if err != nil {
					t.Error(err)
				}
			})
			req := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+"/api/projects/"+project, strings.NewReader(`{"summary":"`+test.name+`"}`))
			req.Header.Set("X-Workspace-Key", ws)
			req.Header.Set("Content-Type", "application/json")
			for _, cookie := range member.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code == http.StatusServiceUnavailable && w.Header().Get("Retry-After") == "" {
				t.Error("missing Retry-After")
			}
			if w.Code != test.status || checks.Load() != test.checks || events.Load() != test.events || refreshes.Load() != 0 {
				t.Fatalf("status=%d checks=%d events=%d refreshes=%d", w.Code, checks.Load(), events.Load(), refreshes.Load())
			}
		})
	}
}

func TestProjectSummaryFallbackAfterEpochChange(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	id := f.project(t, "Summary fallback", f.public)
	move := f.policyMoves(t)
	// Inline statuses require the installed writer after the summary header read.
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.inline_status", "", nil, func(data *domain.Bootstrap) error {
		data.ProjectStatuses = append(data.ProjectStatuses,
			domain.ProjectStatus{ID: "inline", Name: "First", Type: "planned"},
			domain.ProjectStatus{ID: "inline", Name: "Second", Type: "planned"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := f.epoch(t)
	var admissions, inputs, events atomic.Int64
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if strings.Contains(q, "FROM workspace_states w CROSS JOIN record_journal_mode m") && strings.Contains(q, "LEFT JOIN auth_sessions s") {
			admissions.Add(1)
		}
		if strings.Contains(q, "FROM workspace_states w LEFT JOIN metadata_field_versions u") && strings.Contains(q, "p.field='projectStatuses'") && inputs.Add(1) == 1 {
			move()
		}
		if strings.Contains(q, "INSERT INTO domain_events(") && len(args) >= 3 && args[1] == "project.updated" && args[2] == id {
			events.Add(1)
		}
	})
	path := "/api/projects/" + id
	w := f.serve(ctx, f.admin, "", http.MethodPatch, path, `{"summary":"Rechecked"}`)
	var got domain.Project
	if w.Code != http.StatusOK || admissions.Load() != 1 || inputs.Load() == 0 || before == f.epoch(t) || events.Load() != 1 ||
		json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != id || got.Summary != "Rechecked" {
		t.Fatalf("status=%d admissions=%d inputs=%d events=%d summary=%q", w.Code, admissions.Load(), inputs.Load(), events.Load(), got.Summary)
	}
	if stored := authRequest[domain.Project](t, f.admin, http.MethodGet, f.host.URL+path, nil, f.key, http.StatusOK); stored.Summary != got.Summary {
		t.Fatal("stored summary differs from the response")
	}
}
