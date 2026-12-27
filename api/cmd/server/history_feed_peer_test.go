package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

const (
	initiativeActivity = "/api/initiatives/panel-initiative/history?limit=200"
	historyList        = "/api/documents/panel-doc/history"
	pulseChoice        = "/api/pulse/subscriptions/initiative/panel-initiative"
	pulseProjects      = pulseChoice + "/project-updates"
	pulseSaved         = "/api/pulse/feed?view=all&viewId=panel-view&limit=30"
)

func pulseDraftPage() string {
	return "/api/pulse/feed?view=all&filter=" + url.QueryEscape(`{"match":"all","filters":[{"field":"updateType","operator":"is","values":["initiative"]}]}`) + "&limit=30"
}

// Change access after the handler returns its connection, at the live epoch
// query. Only a retry may join the installer after this change.
func checkPanelDelivery(t *testing.T, p syncChangesPair, client *http.Client, pattern, path string, handle http.HandlerFunc, change func() error, hidden string) {
	t.Helper()
	mux := http.NewServeMux()
	armed, changed := false, false
	mux.HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) {
		if !changed && r.Context().Value(issueReadSnapshotKey{}) == nil {
			t.Fatal("expected a pinned read")
		}
		armed = true
		handle(w, r)
	})
	handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
	resume := startBrowserInstall(t, p.peer, p.data.Workspace.URLKey)
	observe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), peerReadProbe{}, func() bool {
			if !changed {
				t.Fatal("waited before delivery")
			}
			resume()
			return false
		})
		ctx = store.WithSQLQueryPoolObserverForTesting(ctx, func(q string, _ bool) {
			if armed && !changed && strings.Contains(q, "SELECT epoch FROM workspace_authz_epochs") {
				changed = true
				if err := change(); err != nil {
					t.Fatal(err)
				}
			}
		})
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
	got := browserPeerGET(t, p, observe, client, path)
	resume()
	want := browserPeerGET(t, p, p.host.Config.Handler, client, path)
	if !changed || got.Code >= 500 || got.Code != want.Code || !sameBrowserPeerBody(t, got, want) || strings.Contains(got.Body.String(), hidden) {
		t.Fatalf("%s delivery changed=%t status=%d installed=%d", path, changed, got.Code, want.Code)
	}
}

func seedPulseView(t *testing.T, p syncChangesPair, user domain.User) {
	t.Helper()
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.view", "panel-view", nil, func(data *domain.Bootstrap) error {
		data.SavedViews = append(data.SavedViews, domain.SavedView{ID: "panel-view", Name: "Updates", Resource: "pulse", Scope: "personal", OwnerID: user.ID, Filters: []byte(`[{"field":"updateType","operator":"is","values":["initiative"]}]`)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPulseViewsDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	seedPulseView(t, p, user)
	seedForwardInitiative(t, p, user)
	handler := holdBrowserPeer(t, p)
	for _, path := range []string{"/api/pulse/feed?view=following&limit=30", "/api/pulse/feed?view=popular&limit=30", pulseSaved, pulseDraftPage()} {
		first := decodeRecorder[pulseFeedResponse](t, checkBrowserPeerPage(t, p, handler, clients[0], path, "panel-update-00", "panel-update-30"), 200)
		if len(first.Items) != 30 || first.NextCursor == "" {
			t.Fatal("missing continuation")
		}
		next := strings.TrimSuffix(path, "&limit=30") + "&cursor=" + first.NextCursor + "&limit=30"
		checkBrowserPeerPage(t, p, handler, clients[0], next, "panel-update-30", "panel-update-00")
		comparePeerDetails(t, p, handler, clients, path, next)
	}
	for _, path := range []string{pulseChoice, pulseProjects, "/api/pulse/subscriptions/team/" + p.data.Teams[0].ID} {
		checkBrowserPeerPage(t, p, handler, clients[0], path, `"subscribed"`)
		comparePeerDetails(t, p, handler, clients, path)
	}
}

func TestPulseDeliveryDuringPeerLag(t *testing.T) {
	for _, tc := range []struct {
		pattern, path, hidden string
		handle                func(*server, http.ResponseWriter, *http.Request)
	}{
		{"/api/pulse/feed", "/api/pulse/feed?view=following&limit=30", "panel-update-00", (*server).getPulseFeed},
		{"/api/pulse/feed", "/api/pulse/feed?view=popular&limit=30", "panel-update-00", (*server).getPulseFeed},
		{"/api/pulse/feed", pulseSaved, "panel-update-00", (*server).getPulseFeed},
		{"/api/pulse/feed", pulseDraftPage(), "panel-update-00", (*server).getPulseFeed},
		{"/api/pulse/subscriptions/{type}/{id}", pulseChoice, `"subscribed"`, (*server).getPulseSubscription},
		{"/api/pulse/subscriptions/initiative/{id}/project-updates", pulseProjects, `"subscribed"`, (*server).getInitiativeProjectUpdatesSubscription},
	} {
		for _, change := range []string{"role", "team"} {
			t.Run(tc.path+"/"+change, func(t *testing.T) {
				p := newBrowserPeer(t)
				client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader-")+"@example.test", "member", p.private)
				if tc.path == pulseSaved {
					seedPulseView(t, p, user)
				}
				seedForwardInitiative(t, p, user)
				handler := newHandler(p.peer)
				if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
					t.Fatal(err)
				}
				release := holdRouteRefresh(t, p.peer, p.data.Workspace.URLKey)
				checkBrowserPeerPage(t, p, handler, client, tc.path, tc.hidden)
				release()
				checkPanelDelivery(t, p, client, tc.pattern, tc.path, func(w http.ResponseWriter, r *http.Request) { tc.handle(p.peer, w, r) }, func() error {
					if change == "role" {
						return p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, user.ID, "guest")
					}
					return makePanelTeamPrivate(t, p)
				}, tc.hidden)
			})
		}
	}
}

func makePanelTeamPrivate(t *testing.T, p syncChangesPair) error {
	team := p.data.Teams[0].ID
	return p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.team", team, nil, func(data *domain.Bootstrap) error {
		for i := range data.Teams {
			if data.Teams[i].ID == team {
				data.Teams[i].Private = true
				if data.TeamSettings == nil {
					data.TeamSettings = map[string]domain.TeamSettings{}
				}
				settings := data.TeamSettings[team]
				settings.Access = "private"
				data.TeamSettings[team] = settings
				return nil
			}
		}
		return errors.New("missing team")
	})
}

func TestInitiativeHistoryDuringPeerLag(t *testing.T) {
	for _, change := range []string{"role", "team"} {
		t.Run(change, func(t *testing.T) {
			p := newBrowserPeer(t)
			clients, user := peerReaders(t, p)
			admin, operator := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Operator", idgen.New("operator-")+"@example.test", "admin", p.private)
			seedForwardInitiative(t, p, user)
			if err := p.repository.AppendAuditEntries(t.Context(), p.data.Workspace.ID, domain.AuditLogEntry{ID: idgen.New("audit-"), Actor: user, Action: "updated", ResourceType: "initiative", ResourceID: "panel-initiative", Metadata: map[string]any{"title": "Earlier name"}, CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			handler := newHandler(p.peer)
			if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}
			release := holdRouteRefresh(t, p.peer, p.data.Workspace.URLKey)
			checkBrowserPeerPage(t, p, handler, admin, initiativeActivity, "Earlier name")
			checkBrowserPeerPage(t, p, handler, clients[0], initiativeActivity, `"total":0`, "Earlier name")
			comparePeerDetails(t, p, handler, append(clients, admin), initiativeActivity)
			release()
			checkPanelDelivery(t, p, admin, "/api/initiatives/{id}/history", initiativeActivity, p.peer.initiativeHistory, func() error {
				if change == "role" {
					return p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, operator.ID, "member")
				}
				return makePanelTeamPrivate(t, p)
			}, "Earlier name")
		})
	}
}

func TestDocumentHistoryDuringPeerLag(t *testing.T) {
	for _, tail := range []string{"?projection=summary&limit=200", "?limit=200", "/panel-revision"} {
		for _, change := range []string{"share", "role", "team"} {
			t.Run(tail+"/"+change, func(t *testing.T) {
				p := newBrowserPeer(t)
				clients, user := peerReaders(t, p)
				client := clients[0]
				if change == "role" {
					client, user = resourceAccessScaleJoin(t, p.scalePlatformFixture, "Operator", idgen.New("operator-")+"@example.test", "admin", p.private)
				} else if change == "team" {
					client = clients[3]
				}
				installBrowserPrincipals(t, p)
				viewer := user.ID
				if change != "share" {
					viewer = p.data.Viewer.ID
				}
				seedHistoryDocument(t, p, viewer, change != "team")
				handler := newHandler(p.peer)
				if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
					t.Fatal(err)
				}
				release := holdRouteRefresh(t, p.peer, p.data.Workspace.URLKey)
				path := historyList + tail
				if strings.HasPrefix(tail, "?projection") {
					checkBrowserPeerPage(t, p, handler, client, path, "panel-revision", "Earlier content")
				} else {
					checkBrowserPeerPage(t, p, handler, client, path, "Earlier content")
				}
				comparePeerDetails(t, p, handler, clients, path)
				release()
				pattern, handle := "/api/documents/{id}/history", p.peer.documentContentHistory
				if strings.HasPrefix(tail, "/") {
					pattern += "/{revisionId}"
					handle = p.peer.scaleRevision
				}
				checkPanelDelivery(t, p, client, pattern, path, handle, func() error {
					if change == "role" {
						return p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, user.ID, "member")
					}
					if change == "team" {
						return makePanelTeamPrivate(t, p)
					}
					return p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.grant", "panel-doc", nil, func(data *domain.Bootstrap) error {
						for i := range data.Documents {
							if data.Documents[i].ID == "panel-doc" {
								data.Documents[i].Permissions = nil
								return nil
							}
						}
						return errors.New("missing document")
					})
				}, "panel-revision")
			})
		}
	}
}

func TestHistoryAndPulseRestrictedKeyDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	key := scaleKey(t, p.scalePlatformFixture, []string{"read"}, []string{p.data.Teams[0].ID})
	seedForwardInitiative(t, p, p.data.Viewer)
	seedDocumentPanels(t, p, p.data.Viewer.ID)
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.refuseRefresh(t)
	for _, path := range []string{initiativeActivity, historyList + "?projection=summary&limit=200", historyList + "?limit=200", historyList + "/panel-revision", "/api/pulse/feed?view=following&limit=30", "/api/pulse/feed?view=popular&limit=30", pulseDraftPage(), pulseSaved, pulseChoice, pulseProjects} {
		req := httptest.NewRequestWithContext(t.Context(), "GET", p.host.URL+path, nil)
		req.Header.Set("X-Workspace-Key", p.data.Workspace.URLKey)
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 503 || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s restricted key: %d", path, w.Code)
		}
	}
}

func TestDocumentHistoryCheckpointDuringPeerLag(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	doc, _ := f.seed(t, "History checkpoint")
	var fixture scalePlatformFixture
	fixture.data.Workspace.ID, fixture.data.Workspace.URLKey = f.db.workspaceID, f.db.key
	fixture.host = &httptest.Server{URL: f.address}
	config := f.db.config
	config.MaxOpenConns = 1
	p := syncChangesPeer(t, fixture, config, "")
	mux := http.NewServeMux()
	installed := false
	mux.HandleFunc("GET /api/documents/{id}/history", func(w http.ResponseWriter, r *http.Request) {
		installed = r.Context().Value(issueReadSnapshotKey{}) == nil && r.Context().Value(installedAnchorKey{}) != nil
		p.peer.documentContentHistory(w, r)
	})
	handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
	got := browserInstallGET(t, p, handler, f.owner, "/api/documents/"+doc.ID+"/history?projection=summary&limit=200")
	head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, doc.ID)
	if got.Code != 200 || !installed || err != nil || head.Receipt != "" {
		t.Fatalf("history status=%d installed=%t pending=%t err=%v", got.Code, installed, head.Receipt != "", err)
	}
}
