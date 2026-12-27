package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type publicRevocation struct {
	name string
	// prepare creates what is read and returns its path. The visitor sends no
	// workspace; signedIn sends the member's session.
	prepare  func(*testing.T, *revocationPeers) string
	signedIn bool
	// live marks a link that is always read from SQL. During an outage it
	// answers 404, not the 503 of the others.
	live   bool
	revoke func(*testing.T, *revocationPeers) int
	// status is the answer once the revocation is known.
	status int
}

func (p *revocationPeers) sharedDashboard(t *testing.T) (domain.Dashboard, string) {
	t.Helper()
	created := authRequest[domain.Dashboard](t, p.admin, http.MethodPost, p.writerURL+"/api/dashboards", map[string]any{
		"name": revokedMarker + " dashboard", "visibility": "workspace", "teamIds": []string{"seed-open"},
		"widgets": []map[string]any{{"type": "project_progress", "title": "Projects", "width": 1, "config": map[string]any{}}},
	}, p.workspace, http.StatusCreated)
	shared := authRequest[domain.Dashboard](t, p.admin, http.MethodPost, p.writerURL+"/api/dashboards/"+created.ID+"/share", nil, p.workspace, http.StatusOK)
	return shared, "/api/shared/dashboards/" + shared.ShareToken + "?workspace=" + p.workspace
}

// upload stores a finished file of the owner that belongs to no resource.
func (p *revocationPeers) upload(t *testing.T) string {
	t.Helper()
	const name = "asset_revocation.txt"
	now := time.Now().UTC()
	upload := store.FileUpload{ID: "revocation-upload", WorkspaceKey: p.workspace, UserID: p.data.Viewer.ID, ObjectKey: name, Filename: name,
		ContentType: "text/plain", ExpectedSize: int64(len(revokedMarker)), Purpose: "asset", ExpiresAt: now.Add(time.Hour)}
	if err := p.service.store.CreateFileUpload(t.Context(), upload, store.FileUploadQuota{}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := p.service.store.BeginFileUpload(t.Context(), upload.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.service.uploadPath, name), []byte(revokedMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.service.store.FinishFileUpload(t.Context(), upload.ID, true, upload.ExpectedSize, now); err != nil {
		t.Fatal(err)
	}
	return "/uploads/" + name
}

func restrictPublicTeam(t *testing.T, p *revocationPeers) int {
	t.Helper()
	err := p.service.store.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.team_access", "", nil, func(data *domain.Bootstrap) error {
		settings := data.TeamSettings["seed-open"]
		settings.Access = "restricted"
		data.TeamSettings["seed-open"] = settings
		return nil
	})
	if err != nil {
		t.Error(err)
		return http.StatusInternalServerError
	}
	return http.StatusOK
}

func publicRevocations() []publicRevocation {
	calendar := func(t *testing.T, p *revocationPeers, id string) string {
		t.Helper()
		err := p.service.store.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.calendar", "", nil, func(data *domain.Bootstrap) error {
			now := time.Now().UTC()
			data.Cycles = append(data.Cycles, domain.Cycle{ID: id, TeamID: "seed-open", Name: revokedMarker + " open cycle", Status: "active", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), CalendarToken: "open-cycle-token"})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return "/api/calendar/cycles/" + id + ".ics?token=open-cycle-token"
	}
	var dashboard domain.Dashboard
	return []publicRevocation{
		{name: "dashboard link withdrawn", status: http.StatusNotFound,
			prepare: func(t *testing.T, p *revocationPeers) (path string) {
				dashboard, path = p.sharedDashboard(t)
				return path
			},
			revoke: func(t *testing.T, p *revocationPeers) int {
				return p.adminStatus(t, http.MethodDelete, "/api/dashboards/"+dashboard.ID+"/share", nil)
			}},
		{name: "team of the dashboard made private", status: http.StatusOK,
			prepare: func(t *testing.T, p *revocationPeers) string {
				created, path := p.sharedDashboard(t)
				// Only the project's name can carry the marker.
				if status := p.adminStatus(t, http.MethodPatch, "/api/dashboards/"+created.ID, map[string]any{"name": "Shared"}); status != http.StatusOK {
					t.Fatalf("rename: %d", status)
				}
				return path
			},
			revoke: func(t *testing.T, p *revocationPeers) int {
				return p.adminStatus(t, http.MethodPatch, "/api/workspaces/"+p.workspace+"/teams/seed-open", map[string]any{"private": true})
			}},
		{name: "dashboard team access restricted", status: http.StatusOK,
			prepare: func(t *testing.T, p *revocationPeers) string {
				created, path := p.sharedDashboard(t)
				if status := p.adminStatus(t, http.MethodPatch, "/api/dashboards/"+created.ID, map[string]any{"name": "Shared"}); status != http.StatusOK {
					t.Fatalf("rename: %d", status)
				}
				return path
			},
			revoke: restrictPublicTeam},
		{name: "calendar team access restricted", status: http.StatusNotFound,
			prepare: func(t *testing.T, p *revocationPeers) string {
				return calendar(t, p, "open-cycle")
			},
			revoke: restrictPublicTeam},
		{name: "issue link withdrawn", live: true, status: http.StatusNotFound,
			prepare: func(t *testing.T, p *revocationPeers) string {
				shared := authRequest[struct{ Token string }](t, p.admin, http.MethodPost, p.writerURL+"/api/issues/seed-issue/share", nil, p.workspace, http.StatusOK)
				return "/api/shared/issues/" + shared.Token + "?workspace=" + p.workspace
			},
			revoke: func(t *testing.T, p *revocationPeers) int {
				return p.adminStatus(t, http.MethodDelete, "/api/issues/seed-issue/share", nil)
			}},
		{name: "cycles of the calendar deleted", status: http.StatusNotFound,
			prepare: func(t *testing.T, p *revocationPeers) string {
				return calendar(t, p, "open-cycle")
			},
			revoke: func(t *testing.T, p *revocationPeers) int {
				return p.adminStatus(t, http.MethodDelete, "/api/teams/seed-open/cycles", nil)
			}},
		{name: "cycles without their own rows deleted", status: http.StatusNotFound,
			prepare: func(t *testing.T, p *revocationPeers) string {
				return calendar(t, p, strings.Repeat("long-cycle-", 20))
			},
			revoke: func(t *testing.T, p *revocationPeers) int {
				return p.adminStatus(t, http.MethodDelete, "/api/teams/seed-open/cycles", nil)
			}},
		{name: "second factor required for an upload", status: http.StatusNotFound, signedIn: true,
			prepare: func(t *testing.T, p *revocationPeers) string { return p.upload(t) },
			revoke: func(t *testing.T, p *revocationPeers) int {
				err := p.service.store.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.RequireTwoFactor = true
					return nil
				})
				if err != nil {
					t.Error(err)
					return http.StatusInternalServerError
				}
				return http.StatusOK
			}},
	}
}

// visit sends no workspace header: these routes find the workspace themselves.
func (p *revocationPeers) visit(t *testing.T, client *http.Client, base, path string) revocationAnswer {
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
	if err != nil {
		t.Error(err)
		return revocationAnswer{}
	}
	timed := *client
	timed.Timeout = 20 * time.Second
	response, err := timed.Do(r)
	if err != nil {
		t.Error(err)
		return revocationAnswer{}
	}
	defer response.Body.Close()
	var body bytes.Buffer
	if _, err := body.ReadFrom(response.Body); err != nil {
		t.Error(err)
	}
	return revocationAnswer{response.StatusCode, body.Bytes()}
}

func (a revocationAnswer) showsRevoked() bool {
	return bytes.Contains(a.body, []byte(revokedMarker)) || bytes.Contains(a.body, []byte(movedMarker))
}

// These routes do not pass the freshness check of signed-in workspace
// requests. A revocation of another server holds for them once it has
// committed, whether or not a refresh of the installed copy is running and
// although no event has arrived.
func TestPublicReadersSeePeerRevocation(t *testing.T) {
	for _, building := range []bool{false, true} {
		for _, tc := range publicRevocations() {
			name := map[bool]string{false: "no refresh", true: "refresh held open"}[building]
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				p := newRevocationPeers(t, "on", false)
				member, _ := p.seed(t)
				path := tc.prepare(t, p)
				client := &http.Client{}
				if tc.signedIn {
					client = member
				}
				// Relations wait for the installed copy. The project itself
				// reads a snapshot and would leave the copy as it is.
				refresh := func() revocationAnswer {
					return p.send(t, p.admin, "", p.readerURL, revocationRequest{method: http.MethodGet, path: "/api/projects/seed-moved/relations"})
				}
				if a := refresh(); a.status != http.StatusOK {
					t.Fatalf("refresh before: %d: %.300s", a.status, a.body)
				}
				if a := p.visit(t, client, p.readerURL, path); a.status != http.StatusOK || !a.showsRevoked() {
					t.Fatalf("before the revocation: %d: %.500s", a.status, a.body)
				}
				check := func() {
					if status := tc.revoke(t, p); status >= 300 {
						t.Errorf("revocation: %d", status)
						return
					}
					peer := p.visit(t, client, p.writerURL, path)
					if peer.status != tc.status || peer.showsRevoked() {
						t.Errorf("the server that wrote it: %d: %.500s", peer.status, peer.body)
						return
					}
					if a := p.visit(t, client, p.readerURL, path); a.status != tc.status || a.showsRevoked() {
						t.Errorf("after the revocation: %d, want %d: %.500s", a.status, tc.status, a.body)
					}
				}
				if !building {
					check()
					return
				}
				held := false
				hook := func(n int) {
					if n == 1 {
						held = true
						check()
					}
				}
				if status := p.adminStatus(t, http.MethodPost, "/api/labels", map[string]any{"name": "Starts a refresh", "color": "#5e6ad2"}); status != http.StatusCreated {
					t.Fatalf("label: %d", status)
				}
				p.builds.Store(0)
				p.beforeInstall.Store(&hook)
				refresh()
				p.beforeInstall.Store(nil)
				if !held {
					t.Fatal("no refresh was held open")
				}
			})
		}
	}
}

// Without the database nothing can tell whether the installed copy still
// holds, so these routes refuse for now instead of serving it.
func TestPublicReadersRefuseDuringOutage(t *testing.T) {
	for _, tc := range publicRevocations() {
		if tc.live {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			p := newRevocationPeers(t, "on", false)
			member, _ := p.seed(t)
			path := tc.prepare(t, p)
			client := &http.Client{}
			if tc.signedIn {
				client = member
			}
			if a := p.send(t, p.admin, "", p.readerURL, revocationRequest{method: http.MethodGet, path: "/api/projects/seed-moved/relations"}); a.status != http.StatusOK {
				t.Fatalf("refresh before: %d: %.300s", a.status, a.body)
			}
			if a := p.visit(t, client, p.readerURL, path); a.status != http.StatusOK {
				t.Fatalf("before the outage: %d: %.500s", a.status, a.body)
			}
			if err := p.reader.store.CloseDatabasePoolForTesting(); err != nil {
				t.Fatal(err)
			}
			if a := p.visit(t, client, p.readerURL, path); a.status != http.StatusServiceUnavailable || a.showsRevoked() {
				t.Errorf("during the outage: %d: %.500s", a.status, a.body)
			}
		})
	}
}

// Settings stored before the sign-in fields existed get the defaults when a
// server loads the workspace. The check of an upload reads them from SQL and
// must decide the same.
func TestUploadWithOldStoredSettings(t *testing.T) {
	p := newRevocationPeers(t, "on", false)
	member, _ := p.seed(t)
	path := p.upload(t)
	db := rtSQL(t, p.config)
	defer db.Close()
	placeholder := "?"
	if strings.HasPrefix(p.config.Driver, "postgres") {
		placeholder = "$1"
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM workspace_metadata_records WHERE field='workspaceSettings'
		AND record_key IN ('requireTwoFactor','disableAdminBypass','emailAuthEnabled','googleAuthEnabled','sessionDurationDays') AND workspace_key=`+placeholder, p.workspace); err != nil {
		t.Fatal(err)
	}
	started := &server{store: openScaleServerTestStore(t, p.config), uploadPath: p.reader.uploadPath}
	host := httptest.NewServer(newTestHandler(t, started))
	t.Cleanup(host.Close)
	for _, state := range []string{"current", "behind"} {
		if state == "behind" {
			if status := p.adminStatus(t, http.MethodPost, "/api/labels", map[string]any{"name": "Newer than the copy", "color": "#5e6ad2"}); status != http.StatusCreated {
				t.Fatalf("label: %d", status)
			}
		}
		if a := p.visit(t, member, host.URL, path); a.status != http.StatusOK || !a.showsRevoked() {
			t.Errorf("installed copy %s: %d: %.500s", state, a.status, a.body)
		}
	}
}
