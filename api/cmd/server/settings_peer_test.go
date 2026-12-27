package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestCodingPanelsDuringPeerLag(t *testing.T) {
	for _, path := range []string{"/api/coding/settings", "/api/coding/models", "/api/coding/environments"} {
		t.Run(path, func(t *testing.T) {
			p := newBrowserPeer(t)
			clients, user := peerReaders(t, p)
			config := appconfig.CodingConfig{LLM: appconfig.CodingLLMConfig{OpenSourceModels: []string{"panel-model"}}}
			p.service.initCoding(config)
			p.peer.initCoding(config)
			var handle http.HandlerFunc
			want := "panel-model"
			switch path {
			case "/api/coding/settings":
				handle = p.peer.getCodingSettings
				if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.settings", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.CodingAgentSettings.Model = want
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			case "/api/coding/models":
				handle = p.peer.listCodingModels
			case "/api/coding/environments":
				handle = p.peer.listCodingEnvironments
				want = panelSnapshot(t, p.scalePlatformFixture, user.ID).EnvironmentID
			}
			handler := holdBrowserPeer(t, p)
			checkBrowserPeerPage(t, p, handler, clients[0], path, want)
			comparePeerDetails(t, p, handler, clients, path)
			if path == "/api/coding/environments" {
				comparePeerDetails(t, p, handler, clients, path+"?archived=true")
			}
			revokeBrowserPeerRead(t, p, clients[0], user, path, path, handle, want)
		})
	}
}

func TestAgentHistoryDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	id := seedPeerConversation(t, p.repository, p.data.Workspace.URLKey, user.ID)
	const path = "/api/agent/sessions"
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, clients[0], path, id, "Removed turn", "Earlier answer.")
	checkBrowserPeerPage(t, p, handler, clients[0], path+"?cursor=", id, "Removed turn", "Earlier answer.")
	comparePeerDetails(t, p, handler, clients, path, path+"?cursor=")
	revokeBrowserPeerRead(t, p, clients[0], user, path, path, p.peer.listAgentSessions, id)
}

func TestReviewPagesDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	key := p.data.Workspace.URLKey
	hidden := authRequest[domain.Issue](t, p.admin, "POST", p.host.URL+"/api/issue-records", map[string]string{"title": "Team review", "teamId": p.private}, key, 201)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.reviews", "", nil, func(data *domain.Bootstrap) error {
		data.Reviews = []domain.CodeReview{{ID: "private-review", IssueIDs: []string{hidden.ID}}}
		for i := range 51 {
			data.Reviews = append(data.Reviews, domain.CodeReview{ID: fmt.Sprintf("review-%02d", i)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const path = "/api/reviews"
	handler := holdBrowserPeer(t, p)
	first := checkBrowserPeerPage(t, p, handler, clients[0], path, "review-00", "private-review", "review-50")
	cursor := first.Header().Get("X-Next-Cursor")
	if cursor == "" || cursor != browserPeerGET(t, p, p.host.Config.Handler, clients[0], path).Header().Get("X-Next-Cursor") {
		t.Fatal("review continuation differs from installed page")
	}
	next := path + "?cursor=" + cursor
	checkBrowserPeerPage(t, p, handler, clients[0], next, "review-50")
	comparePeerDetails(t, p, handler, clients, path, next)
	revokeBrowserPeerRead(t, p, clients[0], user, path, next, p.peer.listReviews, "review-50")
}

func TestLoopTemplatesDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	const path = "/api/loop-templates"
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, clients[0], path, loopTemplates[0].ID)
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, path, path, p.peer.listLoopTemplates, loopTemplates[0].ID)
}

func TestUsagePanelsDuringPeerLag(t *testing.T) {
	for _, path := range []string{"/api/coding/usage", "/api/workspace/ai-credits"} {
		t.Run(path, func(t *testing.T) {
			p := newBrowserPeer(t)
			clients, user := peerReaders(t, p)
			p.peer.initCoding(appconfig.CodingConfig{})
			p.service.initCoding(appconfig.CodingConfig{})
			admin, operator := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Operator", idgen.New("usage-")+"@example.test", "admin", p.data.Teams[0].ID)
			if err := p.repository.RecordCodingUsage(t.Context(), domain.CodingUsageRecord{
				ID: idgen.New("usage-"), WorkspaceKey: p.data.Workspace.URLKey, Kind: "runtime", UserID: user.ID, LoopID: "usage-loop", CostMicros: 76543,
			}); err != nil {
				t.Fatal(err)
			}
			handler := holdBrowserPeer(t, p)
			handle := p.peer.getAIUsageCredits
			comparison := path
			if path == "/api/coding/usage" {
				handle = p.peer.getCodingUsage
				// The default window starts relative to the request clock.
				comparison += "?since=2025-01-01T00%3A00%3A00Z"
				checkBrowserPeerPage(t, p, handler, admin, path, "usage-loop")
				changed := retryPreferenceRead(t, p, admin, comparison, handle, func() error {
					return p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, operator.ID, "member")
				})
				if strings.Contains(changed.Body.String(), "usage-loop") {
					t.Fatal("demoted reader received loop usage")
				}
				checkBrowserPeerPage(t, p, handler, clients[0], path, "76543", "usage-loop")
			} else {
				checkBrowserPeerPage(t, p, handler, admin, path, "76543")
				changeBrowserPeerRead(t, p, admin, path, path, handle, "76543", func() error {
					return p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, operator.ID, "member")
				})
			}
			comparePeerDetails(t, p, handler, clients, comparison)
			if path == "/api/coding/usage" {
				revokeBrowserPeerRead(t, p, clients[0], user, path, path, handle, "76543")
			}
		})
	}
}

func TestAccountPanelsDuringPeerLag(t *testing.T) {
	for _, tc := range []struct {
		path, want string
		handle     func(*server, http.ResponseWriter, *http.Request)
	}{
		{"/api/account/connections", "available", (*server).listPersonalConnections},
		{"/api/account/identities", "panel-reader", (*server).listAccountIdentities},
		{"/api/account/sessions", `"current":true`, (*server).listAccountSessions},
		{"/api/account/passkeys", "Reader device", (*server).listPasskeys},
		{"/api/account/signing-key", "Reader signature", (*server).getCommitSigningKey},
	} {
		t.Run(tc.path, func(t *testing.T) {
			p := newBrowserPeer(t)
			clients, user := peerReaders(t, p)
			key := p.data.Workspace.URLKey
			if err := p.peer.store.ReloadWorkspace(t.Context(), key); err != nil {
				t.Fatal(err)
			}
			switch tc.path {
			case "/api/account/identities":
				if err := p.repository.LinkExternalIdentity(t.Context(), user.ID, "oidc", "https://issuer.example.test", user.ID, "panel-reader", "{}"); err != nil {
					t.Fatal(err)
				}
			case "/api/account/signing-key", "/api/account/passkeys":
				seedAccountPanelKeys(t, p, user)
			}
			handler := holdBrowserPeer(t, p)
			checkBrowserPeerPage(t, p, handler, clients[0], tc.path, tc.want, "Other device")
			comparePeerDetails(t, p, handler, clients, tc.path)
			revokeBrowserPeerRead(t, p, clients[0], user, tc.path, tc.path, func(w http.ResponseWriter, r *http.Request) { tc.handle(p.peer, w, r) }, tc.want)
		})
	}
}

func seedAccountPanelKeys(t *testing.T, p syncChangesPair, user domain.User) {
	t.Helper()
	key := p.data.Workspace.URLKey
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.account", "", nil, func(data *domain.Bootstrap) error {
		if data.UserSettings == nil {
			data.UserSettings = map[string]domain.UserSettings{}
		}
		data.UserSettings[user.ID] = domain.UserSettings{UserID: user.ID, CommitSigningKey: &domain.CommitSigningKey{Name: "Reader signature"}}
		data.Passkeys = append(data.Passkeys,
			domain.Passkey{ID: idgen.New("device-"), UserID: user.ID, Name: "Reader device"},
			domain.Passkey{ID: idgen.New("device-"), UserID: p.data.Viewer.ID, Name: "Other device"},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAccountPanelWorkThroughWrite(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	seedAccountPanelKeys(t, p, user)
	installBrowserPrincipals(t, p)
	repo := p.peer.store
	for _, pinned := range []bool{false, true} {
		if pinned {
			holdRouteRefresh(t, p.peer, p.data.Workspace.URLKey)
		}
		for _, tc := range []struct {
			path, want string
			handle     http.HandlerFunc
		}{
			{"/api/account/passkeys", "Reader device", p.peer.listPasskeys},
			{"/api/account/signing-key", "Reader signature", p.peer.getCommitSigningKey},
		} {
			t.Run(fmt.Sprintf("%s/pinned=%t", tc.path, pinned), func(t *testing.T) {
				mux := http.NewServeMux()
				before, admitted, writing := repo.MetadataWorkUsedForTesting(), 0, 0
				mux.HandleFunc("GET "+tc.path, func(w http.ResponseWriter, r *http.Request) {
					if (r.Context().Value(issueReadSnapshotKey{}) != nil) != pinned {
						t.Fatal("unexpected account read mode")
					}
					admitted = repo.MetadataWorkUsedForTesting()
					tc.handle(w, r)
				})
				handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
				w := browserPeerGET(t, p, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					handler.ServeHTTP(&syncV2WriteObserver{
						ResponseRecorder: w.(*httptest.ResponseRecorder),
						observe:          func([]byte) { writing = repo.MetadataWorkUsedForTesting() },
					}, r)
				}), clients[0], tc.path)
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), "Other device") {
					t.Fatalf("unexpected account response, status %d", w.Code)
				}
				if after := repo.MetadataWorkUsedForTesting(); writing <= admitted || after != before {
					t.Fatalf("account work before=%d admitted=%d writing=%d after=%d", before, admitted, writing, after)
				}
			})
		}
	}
}
