package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func seedInitiativePanel(t *testing.T, p syncChangesPair, author domain.User) {
	t.Helper()
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.initiative", "panel-initiative", nil, func(data *domain.Bootstrap) error {
		data.Initiatives = append(data.Initiatives, domain.Initiative{
			ID: "panel-initiative", Name: "Current initiative", LeadTeamID: p.data.Teams[0].ID, Creator: data.Viewer,
			Comments: []domain.Comment{{ID: "current-comment", Body: "Current discussion", User: author, CreatedAt: time.Now().UTC()}},
		})
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags["pulse"] = true
		if data.InitiativeUpdates == nil {
			data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
		}
		const id = "panel-initiative"
		now := time.Now().UTC()
		for i := range 31 {
			at := now.Add(-time.Duration(i) * time.Hour)
			update := domain.InitiativeUpdate{ID: fmt.Sprintf("panel-update-%02d", i), InitiativeID: id, Body: "Progress", User: author, CreatedAt: at,
				Comments: []domain.Comment{{ID: fmt.Sprintf("reply-%02d", i), Body: "Current reply", User: author, CreatedAt: at}}}
			data.InitiativeUpdates[id] = append(data.InitiativeUpdates[id], update)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Keep the collection layout stable while adding the new initiative and its
// updates. A first installation of the collection can require a label recount.
func seedForwardInitiative(t *testing.T, p syncChangesPair, user domain.User) {
	t.Helper()
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.initiative", "earlier-initiative", nil, func(data *domain.Bootstrap) error {
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "earlier-initiative", Name: "Earlier", LeadTeamID: p.data.Teams[0].ID, Creator: data.Viewer})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	installBrowserPrincipals(t, p)
	seedInitiativePanel(t, p, user)
}

func TestInitiativeDetailDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	seedForwardInitiative(t, p, user)
	handler := holdBrowserPeer(t, p)
	const path = "/api/initiatives/panel-initiative"
	detail := decodeRecorder[domain.Initiative](t, checkBrowserPeerPage(t, p, handler, clients[0], path, "Current initiative"), 200)
	if len(detail.Comments) != 1 || detail.Comments[0].ID != "current-comment" {
		t.Fatal("missing initiative discussion")
	}
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/initiatives/{id}", path, p.peer.getInitiativeRecord, "Current initiative")
}

func TestPulseFeedDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	seedForwardInitiative(t, p, user)
	handler := holdBrowserPeer(t, p)
	for _, view := range []string{"all", "created"} {
		path := "/api/pulse/feed?view=" + view
		first := decodeRecorder[pulseFeedResponse](t, checkBrowserPeerPage(t, p, handler, clients[0], path+"&limit=30", "panel-update-00", "panel-update-30"), 200)
		if len(first.Items) != 30 || first.NextCursor == "" {
			t.Fatal("missing feed continuation")
		}
		next := path + "&cursor=" + first.NextCursor + "&limit=30"
		checkBrowserPeerPage(t, p, handler, clients[0], next, "panel-update-30", "panel-update-00")
		comparePeerDetails(t, p, handler, clients, path+"&limit=30")
	}
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/pulse/feed", "/api/pulse/feed?view=created&limit=30", p.peer.getPulseFeed, "panel-update-00")
}

func TestInitiativeUpdatesDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	seedForwardInitiative(t, p, user)
	handler := holdBrowserPeer(t, p)
	const path = "/api/initiatives/panel-initiative/updates"
	const window = path + "?window=1&limit=20"
	checkBrowserPeerPage(t, p, handler, clients[0], path, "reply-30")
	comparePeerDetails(t, p, handler, clients, path)
	first := decodeRecorder[scaleUpdatePage](t, checkBrowserPeerPage(t, p, handler, clients[0], window, "reply-00", "reply-20"), 200)
	if first.Total != 31 || !first.HasMore || first.NextCursor == "" {
		t.Fatal("missing initiative continuation")
	}
	checkBrowserPeerPage(t, p, handler, clients[0], window+"&cursor="+first.NextCursor, "reply-30", "reply-00")
	checkBrowserPeerPage(t, p, handler, clients[0], path+"?window=1&update=panel-update-00", "base64-json")
	revokeBrowserPeerRead(t, p, clients[0], user, "/api/initiatives/{id}/updates", window, p.peer.listInitiativeUpdates, "reply-00")
}

func TestPulseFeedWaitsForInstallation(t *testing.T) {
	checkBrowserInstall(t, "/api/pulse/feed?view=all&limit=30", "panel-update-00")
	checkBrowserInstall(t, "/api/pulse/feed?view=following&limit=30", "panel-update-00")
	checkBrowserInstall(t, pulseChoice, "subscribed")
	checkBrowserInstall(t, pulseProjects, "subscribed")
}

func TestBrowserPanelsWaitForInstallation(t *testing.T) {
	scaleOptions(t)
	for path, want := range map[string]string{
		initiativeActivity: "",
		historyList + "?projection=summary&limit=200":           "panel-revision",
		historyList + "?limit=200":                              "Earlier content",
		historyList + "/panel-revision":                         "Earlier content",
		"/api/initiatives/panel-initiative/relations":           "nodes",
		"/api/initiatives/panel-initiative":                     "Current initiative",
		"/api/initiatives/panel-initiative/updates":             "panel-update-00",
		"/api/resource-windows/trash?collection=trash&limit=50": "",
		"/api/teams/{id}/settings":                              "",
		"/api/integrations":                                     "",
		"/api/push-subscriptions":                               "",
		"/api/webhooks":                                         "",
	} {
		t.Run(path, func(t *testing.T) { checkBrowserInstall(t, path, want) })
	}
}

func seedBulkProjectChange(t *testing.T, p syncChangesPair) {
	t.Helper()
	key := p.data.Workspace.URLKey
	// More than one record fence batch needs the installer's project build.
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.projects", "", nil, func(data *domain.Bootstrap) error {
		for i := range 250 {
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("bulk-%d", i), Name: "Other", TeamIDs: []string{p.data.Teams[0].ID}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.assertBehind(t)
}

func TestPulseFeedRetryUsesInstallation(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	p := newBrowserPeer(t)
	newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	seedInitiativePanel(t, p, p.data.Viewer)
	installBrowserPrincipals(t, p)
	seedBulkProjectChange(t, p)
	resume := startBrowserInstall(t, p.peer, p.data.Workspace.URLKey)
	snapshots, waits, installed := 0, 0, 0
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/pulse/feed", func(w http.ResponseWriter, r *http.Request) {
		if read, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); pinned {
			snapshots++
			if snapshots == 1 {
				// Spend the ordinary policy retry before reading the feed.
				if !p.peer.retryIssueRead(w, read.request.Context(), read) {
					t.Fatal("policy retry refused")
				}
				return
			}
		} else {
			installed++
		}
		p.peer.getPulseFeed(w, r)
	})
	handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
	observe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), peerReadProbe{}, func() bool {
			waits++
			resume()
			return false
		})
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
	w := browserPeerGET(t, p, observe, p.admin, "/api/pulse/feed?view=all&limit=30")
	if snapshots != 2 || waits != 1 || installed != 1 || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "panel-update-00") {
		t.Fatalf("snapshots=%d waits=%d installed=%d status=%d", snapshots, waits, installed, w.Code)
	}
}

func checkBrowserInstall(t *testing.T, path, want string) {
	t.Helper()
	p := newBrowserPeer(t)
	path = strings.ReplaceAll(path, "{id}", p.data.Teams[0].ID)
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	installBrowserPrincipals(t, p)
	if strings.HasPrefix(path, "/api/documents/") {
		seedDocumentPanels(t, p, p.data.Viewer.ID)
	} else {
		seedInitiativePanel(t, p, p.data.Viewer)
	}
	seedBulkProjectChange(t, p)
	policies, bodies := 0, 0
	before := store.SnapshotRecoveryStatsForTesting()["fullReads"]
	observe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := store.WithSQLStatementArgsObserverForTesting(r.Context(), func(q string, args []any) {
			if strings.Contains(q, "workspace_authz_epochs") {
				policies++
			}
			if !strings.Contains(q, "FROM workspace_metadata_records WHERE") {
				return
			}
			if !strings.Contains(q, "THEN data") && !strings.Contains(q, "THEN CAST(data AS BLOB)") &&
				!strings.HasPrefix(q, "SELECT SUBSTR(") && !strings.HasPrefix(q, "SELECT record_key,data ") &&
				!strings.HasPrefix(q, "SELECT record_key,CAST(data AS BLOB) ") {
				return
			}
			for _, field := range []string{"documents", "projects", "projectUpdates", "initiativeUpdates", "users", "savedViews", "trash", "integrationConnections", "pushSubscriptions", "webhooks", "issueTemplates", "projectTemplates"} {
				if slices.Contains(args, any(field)) {
					bodies++
				}
			}
		})
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
	w := browserInstallGET(t, p, observe, p.admin, path)
	full := store.SnapshotRecoveryStatsForTesting()["fullReads"] - before
	if policies == 0 || bodies != 0 || full != 0 || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
		t.Fatalf("policy queries=%d body queries=%d full recoveries=%d status=%d", policies, bodies, full, w.Code)
	}
}

func TestInitiativeRelationsDuringPeerLag(t *testing.T) {
	const pattern = "/api/initiatives/{id}/relations"
	const path = "/api/initiatives/panel-initiative/relations"
	checkBrowserPanelDelivery(t, pattern, func(t *testing.T, p syncChangesPair) (string, http.HandlerFunc) {
		seedForwardInitiative(t, p, p.data.Viewer)
		return path, p.peer.listInitiativeRelations
	})
	p := newBrowserPeer(t)
	clients, user := peerReaders(t, p)
	seedForwardInitiative(t, p, user)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.relations", "panel-initiative", nil, func(data *domain.Bootstrap) error {
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "private-panel", Name: "Private", LeadTeamID: p.private, Creator: data.Viewer})
		data.InitiativeRelations = append(data.InitiativeRelations,
			domain.InitiativeRelation{ID: "outgoing", InitiativeID: "panel-initiative", RelatedInitiativeID: "earlier-initiative", Type: "related", SortOrder: 2},
			domain.InitiativeRelation{ID: "incoming", InitiativeID: "earlier-initiative", RelatedInitiativeID: "panel-initiative", Type: "related", SortOrder: 1},
			domain.InitiativeRelation{ID: "private-link", InitiativeID: "private-panel", RelatedInitiativeID: "panel-initiative", Type: "related"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := holdBrowserPeer(t, p)
	page := decodeRecorder[struct{ Nodes []domain.InitiativeRelation }](t, checkBrowserPeerPage(t, p, handler, clients[0], path, "incoming", "private-link"), http.StatusOK)
	if len(page.Nodes) != 2 || page.Nodes[0].ID != "incoming" || page.Nodes[1].ID != "outgoing" {
		t.Fatal("expected visible relations in sort order")
	}
	comparePeerDetails(t, p, handler, clients, path)
	revokeBrowserPeerRead(t, p, clients[0], user, pattern, path, p.peer.listInitiativeRelations, "incoming")
}
