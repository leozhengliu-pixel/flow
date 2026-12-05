package main

import (
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/outbound"
	"flow/api/internal/store"
)

func testPrivateTeamReference(t *testing.T, check func(*testing.T, scalePlatformFixture)) {
	t.Helper()
	for _, mode := range []string{"on", "off"} {
		t.Run("bounded-"+mode, func(t *testing.T) {
			t.Setenv("FLOW_BOUNDED_METADATA", mode)
			for driver, repo := range scaleServerTestStores(t) {
				t.Run(driver, func(t *testing.T) { check(t, resourceAccessScaleFixture(t, repo)) })
			}
		})
	}
}

func createReferenceTeam(t *testing.T, f scalePlatformFixture, key string, private bool) domain.Team {
	t.Helper()
	return authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.data.Workspace.URLKey+"/teams",
		map[string]any{"name": key, "key": key, "private": private}, "", http.StatusCreated)
}

func TestReferenceWebhooksAllPublicTeamsAndExplicitPrivateMembership(t *testing.T) {
	enableConnectorSecrets(t)
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = slots })
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		workspace := f.data.Workspace.URLKey
		hooksURL := f.host.URL + "/api/webhooks"
		private := createReferenceTeam(t, f, "PRIVATE", true)
		createHook := func(teamIDs []string) domain.Webhook {
			t.Helper()
			return authRequest[domain.Webhook](t, f.admin, http.MethodPost, hooksURL,
				map[string]any{"url": "https://hooks.example.test/flow", "teamIds": teamIDs, "resourceTypes": []string{"issues"}}, workspace, http.StatusCreated)
		}
		all := createHook(nil)
		selected := createHook([]string{private.ID})
		later := createReferenceTeam(t, f, "LATER", true)
		public := createReferenceTeam(t, f, "PUBLIC", false)
		count := func(hook domain.Webhook) int {
			t.Helper()
			page, err := f.repository.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: workspace, WebhookID: hook.ID, Limit: 20})
			if err != nil {
				t.Fatal(err)
			}
			return len(page.Items)
		}
		issues := map[string]domain.Issue{}
		for _, tc := range []struct {
			team    domain.Team
			all     int
			private int
		}{{public, 1, 0}, {private, 0, 1}, {later, 0, 0}} {
			beforeAll, beforeSelected := count(all), count(selected)
			issues[tc.team.ID] = authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issues",
				map[string]any{"title": "Webhook scope", "teamId": tc.team.ID}, workspace, http.StatusCreated)
			if got := count(all) - beforeAll; got != tc.all {
				t.Errorf("all-public deliveries for %s = %d, want %d", tc.team.Key, got, tc.all)
			}
			if got := count(selected) - beforeSelected; got != tc.private {
				t.Errorf("selected deliveries for %s = %d, want %d", tc.team.Key, got, tc.private)
			}
		}
		projects := authRequest[domain.Webhook](t, f.admin, http.MethodPost, hooksURL,
			map[string]any{"url": "https://hooks.example.test/flow", "resourceTypes": []string{"projects"}}, workspace, http.StatusCreated)
		for _, teamIDs := range [][]string{{public.ID}, {public.ID, private.ID}} {
			authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
				map[string]any{"name": "Project webhook scope", "teamIds": teamIDs}, workspace, http.StatusCreated)
		}
		if got := count(projects); got != 1 {
			t.Errorf("all-public project deliveries = %d, want the public-only project", got)
		}
		relations := authRequest[domain.Webhook](t, f.admin, http.MethodPost, hooksURL,
			map[string]any{"url": "https://hooks.example.test/flow", "resourceTypes": []string{"relations"}}, workspace, http.StatusCreated)
		source := f.host.URL + "/api/issues/" + issues[public.ID].ID + "/relations"
		publicTarget := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issues",
			map[string]any{"title": "Public relation target", "teamId": public.ID}, workspace, http.StatusCreated)
		for _, target := range []domain.Issue{publicTarget, issues[private.ID]} {
			relation := authRequest[domain.IssueRelation](t, f.admin, http.MethodPost, source,
				map[string]any{"type": "related", "relatedIssueId": target.ID}, workspace, http.StatusCreated)
			authRequest[any](t, f.admin, http.MethodDelete, source+"/"+relation.ID, nil, workspace, http.StatusNoContent)
		}
		if got := count(relations); got != 2 {
			t.Errorf("all-public relation deliveries = %d, want create and remove for the public relation", got)
		}
		admin, _ := resourceAccessScaleJoin(t, f, "Other admin", idgen.New("private-webhook-")+"@example.test", "admin", public.ID)
		input, err := json.Marshal(map[string]any{"url": "https://hooks.example.test/flow", "teamId": private.ID})
		if err != nil {
			t.Fatal(err)
		}
		for _, request := range []struct{ method, path string }{{http.MethodPost, hooksURL}, {http.MethodPatch, hooksURL + "/" + all.ID}} {
			req, err := http.NewRequest(request.method, request.path, strings.NewReader(string(input)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Workspace-Key", workspace)
			res, err := admin.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusForbidden {
				t.Errorf("%s with a private team the admin hasn't joined: status=%d, want 403", request.method, res.StatusCode)
			}
		}
	})
}

func TestWebhookPreUpgradeQueueTeamScope(t *testing.T) {
	enableConnectorSecrets(t)
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = slots })
	var received atomic.Int64
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(receiver.Close)
	useOutboundPolicy(t, outbound.Config{}, intranetDNS{"example.com": "93.184.216.34"}, receiver)
	roots := x509.NewCertPool()
	roots.AddCert(receiver.Certificate())
	outboundPolicy = outboundPolicy.WithRoots(roots)

	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		workspace, ctx := f.data.Workspace.URLKey, t.Context()
		public := f.data.Teams[0].ID
		private := createReferenceTeam(t, f, "SELECT", true).ID
		unselected := createReferenceTeam(t, f, "OTHER", true).ID
		createIssue := func(team string) domain.Issue {
			t.Helper()
			return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issues",
				map[string]any{"title": "Before the upgrade", "teamId": team}, workspace, http.StatusCreated)
		}
		open, selectedIssue, other, deleted := createIssue(public), createIssue(private), createIssue(unselected), createIssue(public)
		captured := createIssue(public)
		comment := authRequest[domain.Comment](t, f.admin, http.MethodPost, f.host.URL+"/api/issues/"+selectedIssue.ID+"/comments",
			map[string]string{"body": "Private comment"}, workspace, http.StatusCreated)
		project := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
			map[string]any{"name": "Public project", "teamIds": []string{public}}, workspace, http.StatusCreated)
		mixed := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
			map[string]any{"name": "Project shared by private teams", "teamIds": []string{private, unselected}}, workspace, http.StatusCreated)
		document := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
			map[string]any{"title": "Workspace notes"}, workspace, http.StatusCreated)
		linked := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
			map[string]any{"title": "Issue notes", "issueId": other.ID}, workspace, http.StatusCreated)
		authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issues/"+open.ID,
			map[string]string{"title": "Queued edit"}, workspace, http.StatusOK)
		events, _, err := f.repository.EventsPage(ctx, f.data.Workspace.ID, open.ID, "", 10)
		if err != nil {
			t.Fatal(err)
		}
		updated := slices.IndexFunc(events, func(event domain.DomainEvent) bool { return event.Type == "issue.updated" })
		if updated < 0 {
			t.Fatal("missing queued edit's domain event")
		}
		createHook := func(teamIDs []string) domain.Webhook {
			t.Helper()
			return authRequest[domain.Webhook](t, f.admin, http.MethodPost, f.host.URL+"/api/webhooks",
				map[string]any{"url": "https://example.com/hooks", "teamIds": teamIDs}, workspace, http.StatusCreated)
		}
		all, selected := createHook(nil), createHook([]string{private})
		for _, tc := range []struct {
			name, eventType, resource, eventID string
			hook                               domain.Webhook
			data                               map[string]any
			deleteIssueID, reason              string
		}{
			{"public-legacy-issue-edit", "issue.updated", "Issue", events[updated].ID, all, map[string]any{"title": "Queued edit"}, "", ""},
			{"public-issue-identifier", "issue.updated", "Issue", "", all, map[string]any{"identifier": open.Identifier}, "", ""},
			{"public-project", "project.updated", "Project", "", all, map[string]any{"id": project.ID}, "", ""},
			{"private-selected-comment", "comment.created", "Comment", "", selected, map[string]any{"id": comment.ID}, "", ""},
			{"private-all-public-hook", "issue.updated", "Issue", "", all, map[string]any{"id": other.ID}, "", "private team"},
			{"private-unselected", "issue.updated", "Issue", "", selected, map[string]any{"id": other.ID}, "", "private team"},
			{"public-issue-with-private-history", "issue.updated", "Issue", "", all, map[string]any{"issue": map[string]any{"id": open.ID, "teamId": unselected}}, "", "private team"},
			{"project-with-unselected-private-team", "project.updated", "Project", "", selected, map[string]any{"id": mixed.ID}, "", "private team"},
			{"document-inherits-private-team", "document.updated", "Document", "", all, map[string]any{"id": linked.SlugID}, "", "private team"},
			{"deleted-entity", "issue.updated", "Issue", "", all, map[string]any{"id": deleted.ID}, deleted.ID, "determine"},
			{"deleted-entity-with-saved-team", "issue.updated", "Issue", "", all, map[string]any{"issue": captured, "changes": map[string]string{"title": captured.Title}}, captured.ID, ""},
			{"workspace-wide-document", "document.updated", "Document", "", all, map[string]any{"id": document.ID}, "", ""},
			{"workspace-wide-user", "user.updated", "User", "", all, map[string]any{"id": f.data.Viewer.ID}, "", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				eventID := firstNonEmpty(tc.eventID, idgen.New("evt_queued_"))
				data, err := json.Marshal(tc.data)
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now().UTC()
				resource, action := classifyWebhookEvent(tc.eventType)
				hook := tc.hook
				if tc.eventID != "" || tc.data["issue"] != nil {
					hook.PayloadVersion = 1
				}
				payload, err := webhookEnvelopeBody(hook, f.data.Workspace.ID, webhookEvent{
					resource: resource, legacy: legacyWebhookResourceType(tc.eventType), action: action, eventType: tc.eventType,
					eventID: eventID, payload: data, data: data, createdAt: now,
				})
				if err != nil {
					t.Fatal(err)
				}
				delivery := domain.WebhookDelivery{
					ID: webhookDeliveryID(hook.ID, eventID), WorkspaceKey: workspace, WebhookID: hook.ID, Kind: domain.WebhookDeliveryKindEvent,
					EventID: eventID, EventType: tc.resource, Action: action, URL: hook.URL, Payload: payload, NextAttemptAt: &now,
					SecretRef: webhookSecretRef(hook),
				}
				if inserted, err := f.repository.EnqueueWebhookDelivery(t.Context(), delivery); err != nil || !inserted {
					t.Fatalf("enqueue old event: inserted=%t err=%v", inserted, err)
				}
				queued, err := f.repository.WebhookDelivery(t.Context(), workspace, delivery.ID)
				if err != nil || queued.PublicTeamIDs != nil {
					t.Fatalf("expected a queued delivery without team scope: %v", err)
				}
				if tc.deleteIssueID != "" {
					authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/issues/"+tc.deleteIssueID, nil, workspace, http.StatusNoContent)
				}
				before := received.Load()
				if _, ran := f.service.runWebhookDelivery(t.Context(), delivery.ID, now); !ran {
					t.Fatal("worker did not claim the delivery")
				}
				path := f.host.URL + "/api/webhooks/" + tc.hook.ID + "/deliveries/" + delivery.ID
				history := authRequest[domain.WebhookDelivery](t, f.admin, http.MethodGet, path, nil, workspace, http.StatusOK)
				if tc.reason != "" {
					if history.Status != domain.WebhookDeliveryCanceled || !strings.Contains(history.Error, tc.reason) || history.Attempt != 0 {
						t.Fatalf("cancellation status=%s reason=%q attempts=%d", history.Status, history.Error, history.Attempt)
					}
					authRequest[any](t, f.admin, http.MethodPost, path+"/redeliver", nil, workspace, http.StatusConflict)
					if received.Load() != before {
						t.Fatal("receiver saw the canceled delivery")
					}
					return
				}
				if history.Status != domain.WebhookDeliverySucceeded || history.Attempt != 1 {
					t.Fatalf("delivery status=%s error=%q attempts=%d", history.Status, history.Error, history.Attempt)
				}
				// Older workers may already have canceled an otherwise eligible event.
				if tc.name == "public-legacy-issue-edit" {
					delivery.ID, delivery.Status = idgen.New("whd_canceled_"), domain.WebhookDeliveryCanceled
					if inserted, err := f.repository.EnqueueWebhookDelivery(t.Context(), delivery); err != nil || !inserted {
						t.Fatalf("save canceled delivery: inserted=%t err=%v", inserted, err)
					}
					path = f.host.URL + "/api/webhooks/" + tc.hook.ID + "/deliveries/" + delivery.ID
				}
				redelivered := authRequest[domain.WebhookDelivery](t, f.admin, http.MethodPost, path+"/redeliver", nil, workspace, http.StatusOK)
				if redelivered.Status != domain.WebhookDeliverySucceeded || redelivered.RedeliveryOf != delivery.ID || received.Load() != before+2 {
					t.Fatalf("redelivery status=%s error=%q original=%q posts=%d", redelivered.Status, redelivered.Error, redelivered.RedeliveryOf, received.Load()-before)
				}
			})
		}
	})
}

func TestWebhookAllPublicTeamsRejectsUnknownAndRechecksPrivacy(t *testing.T) {
	enableConnectorSecrets(t)
	s, handler, seed, path := webhookTestServer(t)
	receiver := newWebhookReceiver(t, http.StatusServiceUnavailable)
	const workspace = "test-workspace"
	hook := requestJSON[domain.Webhook](t, handler, http.MethodPost, "/api/webhooks?workspace="+workspace,
		map[string]any{"url": receiver.server.URL, "resourceTypes": []string{"issues"}}, http.StatusCreated)
	team := seed.Teams[0]
	requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues?workspace="+workspace,
		map[string]any{"title": "Public before retry", "teamId": team.ID}, http.StatusCreated)
	retrying := waitForDelivery(t, s, workspace, hook.ID, func(row domain.WebhookDelivery) bool {
		return row.Status == domain.WebhookDeliveryRetrying
	})
	old := domain.WebhookDelivery{
		ID: "whd_before_upgrade", WorkspaceKey: workspace, WebhookID: hook.ID, Kind: domain.WebhookDeliveryKindEvent,
		EventID: "evt_before_upgrade", EventType: "Issue", URL: receiver.server.URL, Payload: json.RawMessage(`{"type":"Issue"}`), MaxAttempts: 1,
	}
	if _, err := s.store.EnqueueWebhookDelivery(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	peer, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	worker := &server{store: peer, authDisabled: true}
	requestJSON[domain.Team](t, handler, http.MethodPatch, "/api/workspaces/"+workspace+"/teams/"+team.ID,
		map[string]any{"private": true}, http.StatusOK)
	now := retrying.NextAttemptAt.Add(time.Second)
	for _, id := range []string{old.ID, retrying.ID} {
		result, ran := worker.runWebhookDelivery(t.Context(), id, now)
		if !ran || result.Status != domain.WebhookDeliveryCanceled {
			t.Errorf("delivery %s ran=%t, status=%s, want canceled", id, ran, result.Status)
		}
		requestJSON[any](t, handler, http.MethodPost, "/api/webhooks/"+hook.ID+"/deliveries/"+id+"/redeliver?workspace="+workspace,
			nil, http.StatusConflict)
	}
	if count := receiver.count(); count != 1 {
		t.Errorf("receiver saw %d attempts, want only the original public delivery", count)
	}
}

func TestReferenceLastOwnerCanLeaveAndWorkspaceAdminCanManageTeam(t *testing.T) {
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		workspace := f.data.Workspace.URLKey
		team := createReferenceTeam(t, f, "SOLO", true)
		membersURL := f.host.URL + "/api/teams/" + team.ID + "/members"
		_, next := resourceAccessScaleJoin(t, f, "Next owner", idgen.New("next-owner-")+"@example.test", "member", team.ID)
		membershipURL := f.host.URL + "/api/workspaces/" + workspace + "/teams/" + team.ID + "/members/" + f.data.Viewer.ID
		if status, message := teamMembershipRequest(t, f.admin, membershipURL, false, "member"); status != http.StatusNoContent {
			t.Fatalf("last owner's self-leave status=%d error=%q", status, message)
		}
		members := authRequest[[]domain.TeamMember](t, f.admin, http.MethodGet, membersURL, nil, workspace, http.StatusOK)
		if slices.ContainsFunc(members, func(member domain.TeamMember) bool {
			return member.Role == "owner" || member.UserID == f.data.Viewer.ID
		}) {
			t.Fatalf("owner remained after leaving: %v", members)
		}
		member := authRequest[domain.TeamMember](t, f.admin, http.MethodPut, membersURL+"/"+next.ID, map[string]string{"role": "owner"}, workspace, http.StatusOK)
		if member.Role != "owner" {
			t.Fatal("workspace admin could not appoint a new team owner")
		}
	})
}

func TestReferencePrivateTeamDisappearsFromDirectoriesWhenAdminLeaves(t *testing.T) {
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		workspace := f.data.Workspace.URLKey
		public := f.data.Teams[0].ID
		team := createReferenceTeam(t, f, "PRIVATE", true)
		admin, user := resourceAccessScaleJoin(t, f, "Departing admin", idgen.New("departing-admin-")+"@example.test", "admin", public, team.ID)
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issues", map[string]any{"title": "Private issue", "teamId": team.ID}, workspace, http.StatusCreated)
		token := authRequest[struct{ Secret string }](t, admin, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Directory", "scopes": []string{"read"}}, workspace, http.StatusCreated).Secret
		checkDirectories := func(joined bool) {
			t.Helper()
			for _, path := range []string{"/api/teams", "/api/bootstrap", "/api/issue-records/bootstrap"} {
				response := resourceAccessScaleRead(t, f, nil, token, http.MethodGet, path, workspace)
				if response.Code != http.StatusOK {
					t.Errorf("%s status=%d", path, response.Code)
					continue
				}
				var result struct{ Nodes, Teams []domain.Team }
				if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				teams := append(result.Nodes, result.Teams...)
				has := func(id string) bool {
					return slices.ContainsFunc(teams, func(team domain.Team) bool { return team.ID == id })
				}
				if has(team.ID) != joined || !has(public) {
					t.Errorf("%s joined=%t: private team present=%t, public team present=%t", path, joined, has(team.ID), has(public))
				}
			}
		}
		checkDirectories(true)
		membershipURL := f.host.URL + "/api/workspaces/" + workspace + "/teams/" + team.ID + "/members/" + user.ID
		for attempt := 0; ; attempt++ {
			status, message := teamMembershipRequest(t, admin, membershipURL, false, "member")
			if status == http.StatusNoContent {
				break
			}
			if status != http.StatusConflict || !strings.Contains(message, "conflicts with a change made at the same time") || attempt == 4 {
				t.Fatalf("private-team leave status=%d error=%q", status, message)
			}
			time.Sleep(20 * time.Millisecond)
		}
		checkDirectories(false)
		if status := applicationStatus(t, f.host.URL, token, http.MethodGet, "/api/issue-records/"+issue.ID, ""); status != http.StatusNotFound {
			t.Errorf("private issue after leaving: status=%d, want 404", status)
		}
		authRequest[domain.TeamSettings](t, admin, http.MethodGet, f.host.URL+"/api/teams/"+team.ID+"/settings", nil, workspace, http.StatusOK)
	})
}
