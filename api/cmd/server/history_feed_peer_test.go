package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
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
	for _, path := range []string{"/api/pulse/feed?view=all&limit=30", pulseSaved, pulseDraftPage()} {
		full := strings.Replace(path, "limit=30", "limit=100", 1)
		checkBrowserPeerPage(t, p, handler, clients[0], full, "panel-update-30")
		comparePeerDetails(t, p, handler, clients, full)
	}
	for _, view := range []string{"popular", "following"} {
		for _, limit := range []string{"60", "90", "100"} {
			path := "/api/pulse/feed?view=" + view + "&limit=" + limit
			checkBrowserPeerPage(t, p, handler, clients[0], path, "panel-update-30")
			comparePeerDetails(t, p, handler, clients, path)
		}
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
				if change != "share" {
					client, user = resourceAccessScaleJoin(t, p.scalePlatformFixture, "Operator", idgen.New("operator-")+"@example.test", "admin", p.private)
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

// A server that is behind, with no refresh running, still lists the versions.
func TestHistorySummaryBehindPeer(t *testing.T) {
	for _, restricted := range []bool{true, false} {
		t.Run(fmt.Sprintf("restricted=%t", restricted), func(t *testing.T) {
			p := newBrowserPeer(t)
			clients, user := peerReaders(t, p)
			installBrowserPrincipals(t, p)
			seedHistoryDocument(t, p, user.ID, restricted)
			handler := newHandler(p.peer)
			if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}
			path := historyList + "?projection=summary&limit=200"
			p.assertBehind(t)
			got := checkBrowserPeerPage(t, p, handler, clients[0], path, "panel-revision", "Earlier content")
			want := browserPeerGET(t, p, p.host.Config.Handler, clients[0], path)
			if got.Code != want.Code || !sameBrowserPeerBody(t, got, want) {
				t.Fatal("last summary read differs from the installed document history")
			}
			comparePeerDetails(t, p, handler, clients, path)
		})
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
	doc := f.create(t, "History checkpoint")
	var fixture scalePlatformFixture
	fixture.repository = f.db.repo
	fixture.data.Workspace.ID, fixture.data.Workspace.URLKey = f.db.workspaceID, f.db.key
	fixture.host = &httptest.Server{URL: f.address}
	config := f.db.config
	config.MaxOpenConns = 1
	p := syncChangesPeer(t, fixture, config, "")
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.advanceMetadata(t)
	receipt := f.patch(t, f.owner, doc, f.first, http.StatusAccepted)
	p.assertBehind(t)
	head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, doc.ID)
	if err != nil || head.Receipt != receipt.Receipt {
		t.Fatalf("expected a pending checkpoint before history: %v", err)
	}
	resume := startBrowserInstall(t, p.peer, f.db.key)
	checked, waited := false, false
	observe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
			if strings.Contains(q, "FROM document_checkpoints WHERE workspace_key=? AND document_id=?") {
				checked = true
			}
		})
		ctx = context.WithValue(ctx, peerReadProbe{}, func() bool {
			if !checked {
				t.Fatal("joined installation before checking the document checkpoint")
			}
			waited = true
			resume()
			return false
		})
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
	// Folding the checkpoint releases the only connection, then reads the new version.
	path := "/api/documents/" + doc.ID + "/history?projection=summary&limit=200"
	got := browserPeerGET(t, p, observe, f.owner, path)
	head, err = f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, doc.ID)
	if !waited || got.Code != 200 || err != nil || head.Receipt != "" {
		t.Fatalf("history waited=%t status=%d pending=%t err=%v", waited, got.Code, head.Receipt != "", err)
	}
	type page struct {
		Nodes []domain.DocumentRevision
		Total int
	}
	versions := decodeRecorder[page](t, got, 200)
	want := authRequest[page](t, f.owner, "GET", f.address+path, nil, f.db.key, 200)
	if len(want.Nodes) == 0 || !reflect.DeepEqual(versions, want) {
		t.Fatalf("history after the fold: %d versions, want %d", len(versions.Nodes), len(want.Nodes))
	}
}

func TestDocumentHistoryRetryWork(t *testing.T) {
	checkPanelRetryWork(t, historyList, "panel-revision", "?projection=summary&limit=200", "/panel-revision")
}

func TestDocumentPermissionsRetryWork(t *testing.T) {
	const base = "/api/documents/panel-doc"
	checkPanelRetryWork(t, base, "panel-grant", "/permissions")
	for _, exit := range []string{"cancel", "error"} {
		t.Run(exit, func(t *testing.T) {
			p := newBrowserPeer(t)
			seedDocumentPanels(t, p, p.data.Viewer.ID)
			installBrowserPrincipals(t, p)
			holdRouteRefresh(t, p.peer, p.data.Workspace.URLKey)
			mux := http.NewServeMux()
			var cancel context.CancelFunc
			calls := 0
			mux.HandleFunc("GET /api/documents/{id}/permissions", func(w http.ResponseWriter, r *http.Request) {
				calls++
				attempt := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
				if exit == "cancel" {
					cancel()
				} else {
					attempt.anchorRetry = store.ErrMetadataWorkBudget
				}
				p.peer.listDocumentPermissions(w, r)
			})
			handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
			before := p.peer.store.MetadataWorkUsedForTesting()
			w := browserPeerGET(t, p, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx, stop := context.WithCancel(r.Context())
				defer stop()
				cancel = stop
				handler.ServeHTTP(w, r.WithContext(ctx))
			}), p.admin, base+"/permissions")
			if after := p.peer.store.MetadataWorkUsedForTesting(); after != before || calls != 1 ||
				strings.Contains(w.Body.String(), "panel-grant") || exit == "error" && w.Code != http.StatusServiceUnavailable {
				t.Fatalf("status=%d calls=%d work=%d, started at %d", w.Code, calls, after, before)
			}
		})
	}
}

func TestPanelProjectionRetryWork(t *testing.T) {
	checkPanelRetryWork(t, "/api/", "[", "application-installations")
	checkPanelRetryWork(t, "/api/account/", "Reader device", "passkeys")
	checkPanelRetryWork(t, "/api/account/", "Reader signature", "signing-key")
}

func checkPanelRetryWork(t *testing.T, base, want string, tails ...string) {
	t.Helper()
	for _, tail := range tails {
		t.Run(tail, func(t *testing.T) {
			p := newBrowserPeer(t)
			_, other := peerReaders(t, p)
			if strings.HasPrefix(base, "/api/documents/") {
				seedDocumentPanels(t, p, p.data.Viewer.ID)
			} else if base == "/api/account/" {
				seedAccountPanelKeys(t, p, p.data.Viewer)
			}
			installBrowserPrincipals(t, p)
			holdRouteRefresh(t, p.peer, p.data.Workspace.URLKey)
			mux := http.NewServeMux()
			calls := 0
			for pattern, handle := range map[string]http.HandlerFunc{
				"GET /api/application-installations":           p.peer.listApplicationInstallations,
				"GET /api/account/passkeys":                    p.peer.listPasskeys,
				"GET /api/account/signing-key":                 p.peer.getCommitSigningKey,
				"GET /api/documents/{id}/permissions":          p.peer.listDocumentPermissions,
				"GET /api/documents/{id}/history":              p.peer.documentContentHistory,
				"GET /api/documents/{id}/history/{revisionId}": p.peer.scaleRevision,
			} {
				mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
					calls++
					if r.Context().Value(issueReadSnapshotKey{}) == nil {
						t.Fatal("expected pinned panel read")
					}
					handle(w, r)
				})
			}
			handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
			var opened []int
			moved := false
			observe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
					// Compare the first stamp query of each attempt, before either selects panel data.
					if len(opened) == calls && (calls == 0 || moved) && strings.HasPrefix(q, "SELECT workspace_id,(SELECT COALESCE(SUM(revision)") && strings.Contains(q, "workspace_authz_epochs") {
						opened = append(opened, p.peer.store.MetadataWorkUsedForTesting())
					}
					if calls == 1 && !moved && strings.HasPrefix(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
						moved = true
						if err := p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, other.ID, "admin"); err != nil {
							t.Fatal(err)
						}
					}
				})
				handler.ServeHTTP(w, r.WithContext(ctx))
			})
			before := p.peer.store.MetadataWorkUsedForTesting()
			w := browserPeerGET(t, p, observe, p.admin, base+tail)
			if after := p.peer.store.MetadataWorkUsedForTesting(); after != before {
				t.Fatalf("work after delivery = %d, started at %d", after, before)
			}
			if w.Code != 200 || !strings.Contains(w.Body.String(), want) || calls != 2 || len(opened) != 2 || opened[1] != opened[0] {
				t.Fatalf("status=%d calls=%d work at snapshot open=%v", w.Code, calls, opened)
			}
		})
	}
}

func TestBrowserResourceAuthorizationRetry(t *testing.T) {
	t.Run("exhausted", func(t *testing.T) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, initiativeActivity, nil)
		noteAuthorizationError(r, store.ErrPeerSnapshotRequired)
		w := httptest.NewRecorder()
		if !writeResourceAuthorizationFailure(w, r) || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Fatalf("exhausted resource authorization returned %d", w.Code)
		}
	})
	for _, path := range []string{"/api/documents/missing/history?limit=200", "/api/initiatives/missing/history?limit=200", "/api/initiatives/missing", "/api/initiatives/missing/updates"} {
		t.Run(path, func(t *testing.T) {
			p := newBrowserPeer(t)
			installBrowserPrincipals(t, p)
			// The installed retry waits only when the peer is behind SQL.
			p.advanceMetadata(t)
			p.assertBehind(t)
			mux := http.NewServeMux()
			for _, pattern := range []string{"GET /api/documents/{id}/history", "GET /api/initiatives/{id}/history", "GET /api/initiatives/{id}", "GET /api/initiatives/{id}/updates"} {
				mux.HandleFunc(pattern, func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected dispatch") })
			}
			next := p.peer.authenticate(mux)
			// Model the source error reported by the resource reader. The installed
			// denial must be independent of the first attempt's failure.
			handler := p.peer.withColdMetadataRouteMux(mux, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				noteAuthorizationError(r, store.ErrPeerSnapshotRequired)
				next.ServeHTTP(w, r)
			}))
			w := browserInstallGET(t, p, handler, p.admin, path)
			if w.Code != http.StatusForbidden {
				t.Fatalf("installed authorization returned %d", w.Code)
			}
		})
	}
}

func seedInitiativeSlugs(t *testing.T) (syncChangesPair, string, string) {
	t.Helper()
	p := newBrowserPeer(t)
	seedForwardInitiative(t, p, p.data.Viewer)
	const slug, former = "current-123456789abc", "former-abcdef123456"
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.slug", "panel-initiative", nil, func(data *domain.Bootstrap) error {
		item, err := initiativeByID(data, "panel-initiative")
		if err == nil {
			item.SlugID, item.PreviousSlugIDs = slug, []string{former}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return p, slug, former
}

func TestInitiativeHistorySlugDuringPeerLag(t *testing.T) {
	p, slug, former := seedInitiativeSlugs(t)
	if err := p.repository.AppendAuditEntries(t.Context(), p.data.Workspace.ID, domain.AuditLogEntry{ID: idgen.New("audit-"), Actor: p.data.Viewer, Action: "updated", ResourceType: "initiative", ResourceID: "panel-initiative", Metadata: map[string]any{"title": "Earlier name"}, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	handler := holdBrowserPeer(t, p)
	want := browserPeerGET(t, p, p.host.Config.Handler, p.admin, initiativeActivity)
	if want.Code != 200 || !strings.Contains(want.Body.String(), "Earlier name") {
		t.Fatal("missing initiative audit entry")
	}
	for _, ref := range []string{slug, former, "123456789abc"} {
		path := strings.Replace(initiativeActivity, "panel-initiative", ref, 1)
		for _, h := range []http.Handler{p.host.Config.Handler, handler} {
			got := browserPeerGET(t, p, h, p.admin, path)
			if got.Code != 200 || !sameBrowserPeerBody(t, got, want) {
				t.Errorf("history for %s differs from ID, status=%d", ref, got.Code)
			}
		}
	}
	p.assertBehind(t)
}

func TestInitiativeInstalledPolicyDelivery(t *testing.T) {
	scaleOptions(t)
	for _, tail := range []string{"", "/updates", "/updates?window=1&limit=20"} {
		t.Run("detail"+tail, func(t *testing.T) {
			p := newBrowserPeer(t)
			_, other := peerReaders(t, p)
			seedForwardInitiative(t, p, other)
			seedBulkProjectChange(t, p)
			mux := http.NewServeMux()
			dispatched := false
			for pattern, handle := range map[string]http.HandlerFunc{
				"GET /api/initiatives/{id}":         p.peer.getInitiativeRecord,
				"GET /api/initiatives/{id}/updates": p.peer.listInitiativeUpdates,
			} {
				mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
					anchor, _ := r.Context().Value(installedAnchorKey{}).(*store.IssueReadSnapshot)
					if anchor == nil || r.Context().Value(issueReadSnapshotKey{}) != nil {
						t.Fatal("expected installed retry")
					}
					_, epoch := anchor.Authority()
					access, ok := requestPointResourceAuthority(r, "initiatives", r.PathValue("id"))
					if tail == "" {
						detail, _ := r.Context().Value(resourceReadHandoffKey{}).(*resourceReadHandoff)
						if detail == nil {
							t.Fatal("missing detail authority")
						}
						access = detail.access
					} else if !ok {
						t.Fatal("missing updates authority")
					}
					if access.AuthzEpoch == "" || access.AuthzEpoch == epoch {
						t.Fatal("expected resource authorization under the new policy")
					}
					dispatched = true
					handle(w, r)
				})
			}
			handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
			anchored, changed := false, false
			observe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
					// The installed retry checks workspace identity after reading its epoch.
					if strings.HasPrefix(q, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
						anchored = true
					}
					if anchored && !changed && strings.HasPrefix(q, "SELECT workspace_id FROM workspace_states WHERE ") {
						changed = true
						if err := p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, other.ID, "admin"); err != nil {
							t.Fatal(err)
						}
					}
				})
				handler.ServeHTTP(w, r.WithContext(ctx))
			})
			w := browserInstallGET(t, p, observe, p.admin, "/api/initiatives/panel-initiative"+tail)
			if !changed || !dispatched || w.Code != http.StatusServiceUnavailable {
				t.Fatalf("policy changed=%t reached handler=%t status=%d", changed, dispatched, w.Code)
			}
		})
	}
}

func TestInitiativeUpdatesSlugDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	t.Run("installed retry", func(t *testing.T) {
		p, slug, _ := seedInitiativeSlugs(t)
		seedBulkProjectChange(t, p)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/initiatives/{id}/updates", p.peer.listInitiativeUpdates)
		handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
		got := browserInstallGET(t, p, handler, p.admin, "/api/initiatives/"+slug+"/updates")
		if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "panel-update-00") {
			t.Fatalf("installed updates by slug returned %d", got.Code)
		}
	})
	p, slug, former := seedInitiativeSlugs(t)
	handler := holdBrowserPeer(t, p)
	want := browserPeerGET(t, p, p.host.Config.Handler, p.admin, "/api/initiatives/panel-initiative/updates")
	if want.Code != http.StatusOK || !strings.Contains(want.Body.String(), "panel-update-00") {
		t.Fatal("missing initiative updates by ID")
	}
	for _, ref := range []string{slug, former, "123456789abc"} {
		path := "/api/initiatives/" + ref + "/updates"
		for _, h := range []http.Handler{handler, p.host.Config.Handler} {
			got := browserPeerGET(t, p, h, p.admin, path)
			if got.Code != http.StatusOK || !sameBrowserPeerBody(t, got, want) {
				t.Errorf("updates for %s differ from ID, status=%d", ref, got.Code)
			}
			page := decodeRecorder[scaleUpdatePage](t, browserPeerGET(t, p, h, p.admin, path+"?window=1&limit=20"), 200)
			if page.Total != 31 || !page.HasMore || page.NextCursor == "" {
				t.Errorf("missing updates continuation for %s", ref)
			}
		}
	}
	p.assertBehind(t)
}

type panicHistoryWriter struct{ http.ResponseWriter }

func (panicHistoryWriter) WriteHeader(status int) { panic(status) }

func TestDocumentRevisionPanicReleasesWork(t *testing.T) {
	for _, mode := range []string{"installed", "pinned"} {
		t.Run(mode, func(t *testing.T) {
			p := newBrowserPeer(t)
			seedDocumentPanels(t, p, p.data.Viewer.ID)
			installBrowserPrincipals(t, p)
			if mode == "pinned" {
				holdRouteRefresh(t, p.peer, p.data.Workspace.URLKey)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/documents/{id}/history/{revisionId}", func(w http.ResponseWriter, r *http.Request) {
				if (r.Context().Value(issueReadSnapshotKey{}) != nil) != (mode == "pinned") {
					t.Fatal("unexpected history source")
				}
				p.peer.scaleRevision(panicHistoryWriter{w}, r)
			})
			handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
			before := p.peer.store.MetadataWorkUsedForTesting()
			func() {
				defer func() {
					if got := recover(); got != http.StatusNotFound {
						t.Fatalf("expected panic writing missing document, got %v", got)
					}
				}()
				browserPeerGET(t, p, handler, p.admin, "/api/documents/missing/history/panel-revision")
			}()
			if after := p.peer.store.MetadataWorkUsedForTesting(); after != before {
				t.Fatalf("work before panic=%d after=%d", before, after)
			}
		})
	}
}

func TestDocumentHistoryAfterCheckpointFold(t *testing.T) {
	f := newCheckpointHTTPFixture(t)
	doc, _ := f.seed(t, "Full history checkpoint")
	page := authRequest[struct {
		Nodes []domain.DocumentRevision `json:"nodes"`
	}](t, f.owner, http.MethodGet, f.path(doc.ID)+"/history?limit=200", nil, f.db.key, http.StatusOK)
	if len(page.Nodes) == 0 || page.Nodes[0].Content != checkpointHTTPBase+" first" {
		t.Fatal("full history is missing the folded revision")
	}
}
