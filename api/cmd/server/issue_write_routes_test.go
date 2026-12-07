package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type issueWritePrincipal struct {
	name    string
	cookies []*http.Cookie
	bearer  string
}

type issueWriteVariant struct {
	name string
	seed func(data *domain.Bootstrap, issue *domain.Issue)
}

func TestIssueWriteRoutesGolden(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off") // Seed before opening the bounded view.
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) { checkIssueWriteRoutes(t, repo) })
	}
}

func checkIssueWriteRoutes(t *testing.T, repo *store.SQLiteStore) {
	f := resourceAccessScaleFixture(t, repo)
	repo.SetWebhookSink(func(string, domain.DomainEvent) {})
	workspace, owner := f.data.Workspace.URLKey, f.data.Viewer
	public := f.data.Teams[0]
	private := domain.Team{ID: idgen.New("sw244-private-"), Key: "SWP", Name: "Private", Private: true}
	closed := domain.Team{ID: idgen.New("sw244-archived-"), Key: "SWX", Name: "Archived"}
	stamp := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
	closed.ArchivedAt = &stamp
	publicProject, privateProject := idgen.New("sw244-project-"), idgen.New("sw244-private-project-")
	publicCycle := idgen.New("sw244-cycle-")
	var stateID string
	err := repo.MutateWorkspace(t.Context(), workspace, "scale_p21.sw244_differential", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, private, closed)
		data.TeamSettings[private.ID] = domain.TeamSettings{TeamID: private.ID, Access: "private"}
		settings := data.TeamSettings[public.ID]
		settings.IssueSharingEnabled = true
		data.TeamSettings[public.ID] = settings
		data.WorkspaceSettings.FeatureFlags = map[string]bool{"releases": true, "loops": true, "triage-intelligence": true}
		data.Releases = append(data.Releases, domain.Release{ID: "sw244-release", Name: "Release"})
		data.Projects = append(data.Projects,
			domain.Project{ID: publicProject, Name: "Public project", TeamIDs: []string{public.ID}},
			domain.Project{ID: privateProject, Name: "Private project", TeamIDs: []string{private.ID}},
		)
		for i := range 20 {
			// Unrelated projects with progress history.
			history := make([]domain.ProjectProgressHistoryPoint, 50)
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("sw244-unrelated-%02d", i), Name: "Unrelated", TeamIDs: []string{public.ID}, ProgressHistory: history, ScopeHistory: history})
		}
		data.Cycles = append(data.Cycles, domain.Cycle{ID: publicCycle, TeamID: public.ID, Number: 1, StartsAt: stamp, EndsAt: stamp.Add(14 * 24 * time.Hour)})
		stateID = data.States[1].ID
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	principals := []issueWritePrincipal{{name: "owner", cookies: f.admin.Jar.Cookies(origin)}}
	users := map[string]domain.User{}
	for _, spec := range []struct {
		name, role string
		teams      []string
	}{
		{"admin-private-outsider", "admin", []string{public.ID}},
		{"member", "member", []string{public.ID}},
		{"guest", "guest", []string{public.ID}},
		{"private-member", "member", []string{private.ID}},
		{"inherited-grant", "member", []string{public.ID}},
	} {
		client, user := resourceAccessScaleJoin(t, f, spec.name, idgen.New("sw244-user-")+"@example.test", spec.role, spec.teams...)
		principals = append(principals, issueWritePrincipal{name: spec.name, cookies: client.Jar.Cookies(origin)})
		users[spec.name] = user
	}
	type created struct {
		Key    domain.APIKey `json:"key"`
		Secret string        `json:"secret"`
	}
	key := func(name string, teams []string) created {
		t.Helper()
		input := map[string]any{"name": name + " " + idgen.New(""), "scopes": []string{"read", "write"}}
		if teams != nil {
			input["teamIds"] = teams
		}
		return authRequest[created](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys", input, workspace, http.StatusCreated)
	}
	selected := key("selected", []string{public.ID})
	// Create the private-team key while the owner has access, then remove
	// the membership before checking the issue routes.
	if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, private.ID, owner.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	excluded := key("excluded", []string{private.ID})
	if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, private.ID, owner.ID, "member", false); err != nil {
		t.Fatal(err)
	}
	principals = append(principals,
		issueWritePrincipal{name: "selected-team-key", bearer: selected.Secret},
		issueWritePrincipal{name: "excluded-team-key", bearer: excluded.Secret},
	)
	revoked := key("revoked", nil)
	request, _ := http.NewRequest(http.MethodDelete, f.host.URL+"/api/api-keys/"+revoked.Key.ID, nil)
	request.Header.Set("X-Workspace-Key", workspace)
	if response, err := f.admin.Do(request); err != nil || response.StatusCode >= 300 {
		t.Fatalf("revoke key: %v %v", err, response)
	} else {
		_ = response.Body.Close()
	}
	principals = append(principals, issueWritePrincipal{name: "revoked-key", bearer: revoked.Secret})

	granted := users["inherited-grant"].ID
	variants := []issueWriteVariant{
		{"public", func(*domain.Bootstrap, *domain.Issue) {}},
		{"private-child", func(data *domain.Bootstrap, issue *domain.Issue) {
			// The parent's grant reaches the child.
			parent := domain.Issue{ID: issue.ID + "-parent", Identifier: issue.Identifier + "0", Number: issue.Number*10 + 1, Title: "Parent", Team: private, Creator: owner, State: issue.State, Version: 1, CreatedAt: stamp, UpdatedAt: stamp,
				Permissions: []domain.IssuePermission{{ID: issue.ID + "-grant", IssueID: issue.ID + "-parent", SubjectType: "user", SubjectID: granted, Role: "editor"}}}
			data.Issues = append(data.Issues, parent)
			issue.Team, issue.ParentID = private, &parent.ID
		}},
		{"archived", func(_ *domain.Bootstrap, issue *domain.Issue) { issue.ArchivedAt = &stamp }},
		{"archived-team", func(_ *domain.Bootstrap, issue *domain.Issue) { issue.Team = closed }},
		{"missing", nil},
	}
	routes := []issueWriteScopeBudgetRoute{
		{name: "comment", method: "POST", tail: "/comments", body: `{"body":"A plain comment"}`},
		{name: "priority", method: "PATCH", body: `{"priority":2}`},
		{name: "state", method: "PATCH", body: fmt.Sprintf(`{"stateId":%q}`, stateID)},
		{name: "assignee", method: "PATCH", body: fmt.Sprintf(`{"assigneeId":%q}`, users["member"].ID)},
		{name: "title", method: "PATCH", body: `{"title":"Changed title"}`},
		{name: "project", method: "PATCH", body: fmt.Sprintf(`{"projectId":%q}`, publicProject)},
		{name: "private-project", method: "PATCH", body: fmt.Sprintf(`{"projectId":%q}`, privateProject)},
		{name: "cycle", method: "PATCH", body: fmt.Sprintf(`{"cycleId":%q}`, publicCycle)},
		{name: "team-move", method: "PATCH", body: fmt.Sprintf(`{"teamId":%q}`, private.ID)},
		{name: "delete", method: "DELETE"},
		{name: "share", method: "POST", tail: "/share"},
		{name: "replace-permissions", method: "PUT", tail: "/permissions", body: `{"permissions":[{"subjectType":"workspace","role":"commenter"}]}`},
		{name: "issue-reaction", method: "POST", tail: "/reactions", body: `{"emoji":"thumbsup"}`},
		{name: "edit-comment", method: "PATCH", tail: "/comments/@comment", body: `{"body":"Edited comment"}`},
		{name: "delete-comment", method: "DELETE", tail: "/comments/@comment"},
		{name: "comment-reaction", method: "POST", tail: "/comments/@comment/reactions", body: `{"emoji":"thumbsup"}`},
		{name: "subscribe", method: "PUT", tail: "/comments/@comment/subscription", body: `{"state":"subscribed"}`},
		{name: "relation", method: "POST", tail: "/relations", body: `{"type":"related","relatedIssueId":"@target"}`},
		{name: "link", method: "POST", tail: "/links", body: `{"title":"Example","url":"https://example.test/"}`},
		{name: "delete-attachment", method: "DELETE", tail: "/attachments/@link"},
		{name: "reminder", method: "POST", tail: "/reminders", body: `{"remindAt":"2030-01-02T03:04:05Z"}`},
		{name: "releases", method: "PUT", tail: "/releases", body: `{"releaseIds":["sw244-release"]}`},
		{name: "resolve-action", method: "POST", tail: "/comment-actions/missing", body: `{"status":"dismissed"}`},
		{name: "accept-suggestion", method: "POST", tail: "/suggestions/missing/accept"},
		{name: "read-actions", method: "GET", tail: "/comment-actions"},
	}

	// Seed an independent issue for every route/principal pair.
	ids := map[string]string{}
	number := 1000
	err = repo.MutateWorkspace(t.Context(), workspace, "scale_p21.sw244_differential_issues", "", nil, func(data *domain.Bootstrap) error {
		for _, variant := range variants {
			for _, route := range routes {
				for _, principal := range principals {
					number++
					name := variant.name + "/" + route.name + "/" + principal.name
					id, identifier := fmt.Sprintf("sw244-issue-%d", number), fmt.Sprintf("SWB-%d", number)
					ids[name] = id
					if variant.seed == nil {
						continue
					}
					issue := domain.Issue{ID: id, Identifier: identifier, Number: number, Title: "Initial title", Team: public, Creator: owner, State: data.States[0], Version: 1, CreatedAt: stamp, UpdatedAt: stamp,
						Attachments: []domain.Attachment{{ID: id + "-link", IssueID: id, URL: "https://example.test/", CreatedAt: stamp}}}
					variant.seed(data, &issue)
					target := domain.Issue{ID: id + "-target", Identifier: identifier + "1", Number: number*10 + 2, Title: "Target", Team: issue.Team, Creator: owner, State: data.States[0], Version: 1, CreatedAt: stamp, UpdatedAt: stamp}
					data.Issues = append(data.Issues, issue, target)
					data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: "Initial comment", User: owner, Version: 1, CreatedAt: stamp, Reactions: map[string][]string{}}}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	repo = view
	handler := newTestHandler(t, &server{store: view, uploadPath: t.TempDir()})
	var webhooks []domain.DomainEvent
	var realtime []domain.RealtimeEvent
	repo.SetWebhookSink(func(_ string, event domain.DomainEvent) { webhooks = append(webhooks, event) })
	captureRealtime := func(_ string, event domain.RealtimeEvent) { realtime = append(realtime, event) }
	repo.SetRealtimeSink(captureRealtime)
	f.service.store.SetRealtimeSink(captureRealtime)
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}

	observe := func(t *testing.T, id string, principal issueWritePrincipal, route issueWriteScopeBudgetRoute, wantCode int) {
		t.Helper()
		ctx := t.Context()
		before, beforeErr := repo.IssueRecord(ctx, workspace, id)
		beforeComments, _, beforeCommentErr := repo.ResourceCommentsPage(ctx, workspace, id, "", 100)
		head := issueGoldenHead(t, repo, workspace)
		tail := strings.NewReplacer("@comment", id+"-comment", "@link", id+"-link").Replace(route.tail)
		body := strings.ReplaceAll(route.body, "@target", id+"-target")
		r := httptest.NewRequest(route.method, "/api/issues/"+id+tail, strings.NewReader(body))
		r.Header.Set("X-Workspace-Key", workspace)
		r.Header.Set("X-Request-ID", "sw244-differential")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		for _, cookie := range principal.cookies {
			r.AddCookie(cookie)
		}
		if principal.bearer != "" {
			r.Header.Set("Authorization", "Bearer "+principal.bearer)
		}
		w := httptest.NewRecorder()
		webhooks, realtime = nil, nil
		handler.ServeHTTP(w, r)
		if w.Code != wantCode {
			t.Fatalf("status %d, want %d", w.Code, wantCode)
		}
		row, rowErr := repo.IssueRecord(ctx, workspace, id)
		comments, _, commentErr := repo.ResourceCommentsPage(ctx, workspace, id, "", 100)
		changes, err := repo.WorkspaceChanges(ctx, f.data.Workspace.ID, head, 10)
		if err != nil || changes.HasMore || changes.ResyncRequired {
			t.Fatal("could not replay issue route", err)
		}
		var notifications []domain.Notification
		for _, recipient := range []string{owner.ID, users["member"].ID} {
			page, err := repo.QueryNotifications(ctx, store.NotificationQuery{Workspace: workspace, UserID: recipient, Limit: 200, IncludeArchived: true, SkipUnreadCount: true})
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range page.Notifications {
				if item.IssueID == id {
					notifications = append(notifications, item)
				}
			}
		}
		unchanged := w.Code >= 400 || route.name == "read-actions" || route.name == "team-move"
		if unchanged {
			if !reflect.DeepEqual(row, before) || !reflect.DeepEqual(comments, beforeComments) || (rowErr != nil) != (beforeErr != nil) || (commentErr != nil) != (beforeCommentErr != nil) ||
				len(changes.Records)+len(realtime)+len(webhooks)+len(notifications) != 0 {
				t.Fatal("refused or read-only route changed rows or published")
			}
			return
		}
		wantEvent := checkIssueWriteRouteRows(t, repo, workspace, route.name, row, before, comments, rowErr, w.Body.Bytes(), publicProject, privateProject, stateID, users["member"].ID)
		if len(changes.Records) != 1 || len(webhooks) != 1 || len(realtime) == 0 {
			t.Fatalf("%s replay/webhook/realtime counts %d/%d/%d", wantEvent, len(changes.Records), len(webhooks), len(realtime))
		}
		commit, hook := changes.Records[0], webhooks[0]
		events, err := repo.Events(ctx, id)
		if err != nil || len(events) != 1 || events[0].ID != hook.ID || commit.Seq != head+1 || commit.Event.ID != hook.ID || hook.Type != wantEvent || hook.AggregateID != id ||
			!reflect.DeepEqual(notificationsJSON(t, events[0].Payload), notificationsJSON(t, hook.Payload)) || !reflect.DeepEqual(notificationsJSON(t, events[0].PreviousValues), notificationsJSON(t, hook.PreviousValues)) {
			t.Fatal("route event, SQL and journal differ", err)
		}
		primary := realtime[len(realtime)-1]
		if primary.ID != hook.ID || primary.Type != wantEvent || primary.AggregateID != id {
			t.Fatalf("realtime ended with %s instead of %s", primary.Type, wantEvent)
		}
		for _, event := range realtime[:len(realtime)-1] {
			if event.Type != "notification.created" {
				t.Fatalf("unexpected realtime event before %s: %s", wantEvent, event.Type)
			}
		}
		for _, item := range notifications {
			if item.OccurrenceCount != 1 || item.Actor.ID != hook.ActorID {
				t.Fatal("route notification lost occurrence count or attribution")
			}
		}
	}

	if len(routes) != len(issueWriteRouteStatus) || len(principals) != 9 || len(variants) != 5 {
		t.Fatal("issue write matrix changed")
	}
	for _, variant := range variants {
		for _, route := range routes {
			for index, principal := range principals {
				name := variant.name + "/" + route.name + "/" + principal.name
				t.Run(name, func(t *testing.T) {
					observe(t, ids[name], principal, route, issueWriteExpectedStatus(t, variant.name, route.name, index, principal.name))
				})
			}
		}
	}
}

func checkIssueWriteRouteRows(t *testing.T, repo *store.SQLiteStore, workspace, route string, row, before domain.Issue, comments []domain.Comment, rowErr error, response []byte, publicProject, privateProject, stateID, assignee string) string {
	t.Helper()
	decode := func(value any) {
		t.Helper()
		if err := json.Unmarshal(response, value); err != nil {
			t.Fatal("invalid route response JSON", err)
		}
	}
	if route == "delete" {
		if rowErr == nil || len(comments) != 0 {
			t.Fatal("deleted issue retained its record or comments")
		}
		return "issue.deleted"
	}
	if rowErr != nil || row.ID != before.ID || row.Team.ID != before.Team.ID || !reflect.DeepEqual(row.ArchivedAt, before.ArchivedAt) {
		t.Fatal("route lost issue identity, team or archive state", rowErr)
	}
	switch route {
	case "title", "priority", "state", "assignee", "project", "private-project":
		if row.Version != before.Version+1 {
			t.Fatal("PATCH did not advance the issue version once")
		}
		if route == "title" && row.Title != "Changed title" || route == "priority" && row.Priority != 2 || route == "state" && row.State.ID != stateID ||
			route == "assignee" && (row.Assignee == nil || row.Assignee.ID != assignee) ||
			route == "project" && (row.Project == nil || row.Project.ID != publicProject) ||
			route == "private-project" && (row.Project == nil || row.Project.ID != privateProject) {
			t.Fatal("PATCH did not store the requested field")
		}
		var saved domain.Issue
		decode(&saved)
		if saved.ID != row.ID || saved.Version != row.Version {
			t.Fatal("PATCH response identifies a different version")
		}
		return "issue.updated"
	case "comment", "edit-comment", "comment-reaction":
		var saved domain.Comment
		decode(&saved)
		index := slices.IndexFunc(comments, func(comment domain.Comment) bool { return comment.ID == saved.ID })
		if index < 0 || comments[index].Version != saved.Version || comments[index].Body != saved.Body || !reflect.DeepEqual(comments[index].Reactions, saved.Reactions) {
			t.Fatal("response comment differs from the stored row")
		}
		switch route {
		case "comment":
			if len(comments) != 2 || saved.Body != "A plain comment" || saved.Version != 1 {
				t.Fatal("comment create did not append the requested row")
			}
			return "comment.created"
		case "edit-comment":
			if len(comments) != 1 || saved.ID != row.ID+"-comment" || saved.Body != "Edited comment" || saved.Version != 2 {
				t.Fatal("comment edit did not update the existing row")
			}
			return "comment.updated"
		default:
			if len(saved.Reactions["thumbsup"]) != 1 || saved.Body != "Initial comment" {
				t.Fatal("comment reaction did not update the selected emoji")
			}
			return "comment.reaction_toggled"
		}
	case "delete-comment":
		if len(comments) != 0 {
			t.Fatal("deleted comment row still present")
		}
		return "comment.deleted"
	case "issue-reaction":
		if len(row.Reactions["thumbsup"]) != 1 || row.Version != before.Version+1 {
			t.Fatal("issue reaction did not persist once")
		}
		return "issue.reaction_toggled"
	case "share":
		var saved struct{ Token string }
		decode(&saved)
		if row.ShareToken == "" || row.ShareToken != saved.Token || row.SharedAt == nil {
			t.Fatal("share response and stored token differ")
		}
		return "issue.shared"
	case "replace-permissions":
		if len(row.Permissions) != 1 || row.Permissions[0].SubjectType != "workspace" || row.Permissions[0].Role != "commenter" {
			t.Fatal("workspace commenter grant did not persist")
		}
		return "issue.permissions_updated"
	case "subscribe":
		var saved domain.ThreadSubscription
		decode(&saved)
		if saved.CommentID != row.ID+"-comment" || saved.IssueID != row.ID || saved.State != "subscribed" {
			t.Fatal("wrong thread subscription returned")
		}
		return "comment.thread_subscription"
	case "relation":
		target, err := repo.IssueRecord(t.Context(), workspace, row.ID+"-target")
		if err != nil || len(row.Relations) != 1 || len(target.Relations) != 1 || row.Relations[0].ID != target.Relations[0].ID {
			t.Fatal("relation did not persist on both issues", err)
		}
		return "issue.relation_added"
	case "link":
		var saved domain.Attachment
		decode(&saved)
		if len(row.Attachments) != 2 || !slices.ContainsFunc(row.Attachments, func(attachment domain.Attachment) bool {
			return attachment.ID == saved.ID && attachment.Title == "Example" && attachment.URL == "https://example.test/"
		}) {
			t.Fatal("new link missing from stored issue")
		}
		return "issue.link_created"
	case "delete-attachment":
		if len(row.Attachments) != 0 {
			t.Fatal("deleted attachment was retained")
		}
		return "attachment.deleted"
	case "reminder":
		var saved domain.Notification
		decode(&saved)
		page, err := repo.QueryNotifications(t.Context(), store.NotificationQuery{Workspace: workspace, UserID: saved.RecipientID, Limit: 200, IncludeArchived: true, IncludeSnoozed: true, SkipUnreadCount: true})
		if err != nil || !slices.ContainsFunc(page.Notifications, func(item domain.Notification) bool {
			return item.ID == saved.ID && item.IssueID == row.ID && item.Type == "issueReminder" && item.SnoozedUntil != nil && item.SnoozedUntil.Format(time.RFC3339) == "2030-01-02T03:04:05Z"
		}) {
			t.Fatal("requested reminder was not stored", err)
		}
		return "issue.reminder_created"
	case "releases":
		var saved []domain.Release
		decode(&saved)
		if len(saved) != 1 || saved[0].ID != "sw244-release" || !slices.Contains(saved[0].IssueIDs, row.ID) {
			t.Fatal("release association missing from response")
		}
		return "issue.releases_updated"
	default:
		t.Fatal("unexpected successful issue action", route)
		return ""
	}
}

func issueWriteExpectedStatus(t *testing.T, shape, route string, index int, principal string) int {
	t.Helper()
	wantPrincipals := []string{"owner", "admin-private-outsider", "member", "guest", "private-member", "inherited-grant", "selected-team-key", "excluded-team-key", "revoked-key"}
	if principal != wantPrincipals[index] {
		t.Fatalf("matrix column %d is %s, want %s", index, principal, wantPrincipals[index])
	}
	if principal == "revoked-key" {
		return http.StatusUnauthorized
	}
	if principal == "excluded-team-key" || shape == "archived-team" || shape == "missing" {
		return http.StatusForbidden
	}
	row, ok := issueWriteRouteStatus[route]
	if !ok {
		t.Fatal("missing permission expectations for", route)
	}
	switch shape {
	case "public":
		return row[0][index]
	case "private-child":
		return row[1][index]
	case "archived":
		return row[2][index]
	default:
		t.Fatal("unexpected issue shape", shape)
		return 0
	}
}

// Rows are public, private child and archived. The columns follow the first
// seven principals in issueWriteExpectedStatus.
var issueWriteRouteStatus = map[string][3][7]int{
	"accept-suggestion":   {{404, 404, 404, 404, 403, 404, 404}, {403, 403, 403, 403, 404, 404, 403}, {404, 404, 404, 404, 403, 404, 404}},
	"assignee":            {{200, 200, 200, 200, 403, 200, 200}, {403, 403, 403, 403, 200, 403, 403}, {400, 400, 400, 400, 403, 400, 400}},
	"comment":             {{201, 201, 201, 201, 201, 201, 201}, {403, 403, 403, 403, 201, 201, 403}, {201, 201, 201, 201, 201, 201, 201}},
	"comment-reaction":    {{200, 200, 200, 200, 200, 200, 200}, {403, 403, 403, 403, 200, 200, 403}, {200, 200, 200, 200, 200, 200, 200}},
	"cycle":               {{400, 400, 400, 400, 403, 400, 400}, {403, 403, 403, 403, 400, 403, 403}, {400, 400, 400, 400, 403, 400, 400}},
	"delete":              {{204, 204, 204, 204, 403, 204, 204}, {403, 403, 403, 403, 204, 204, 403}, {204, 204, 204, 204, 403, 204, 204}},
	"delete-attachment":   {{204, 204, 204, 204, 403, 204, 204}, {403, 403, 403, 403, 204, 204, 403}, {204, 204, 204, 204, 403, 204, 204}},
	"delete-comment":      {{204, 204, 204, 204, 403, 204, 204}, {403, 403, 403, 403, 204, 204, 403}, {204, 204, 204, 204, 403, 204, 204}},
	"edit-comment":        {{200, 200, 200, 200, 403, 200, 200}, {403, 403, 403, 403, 200, 200, 403}, {200, 200, 200, 200, 403, 200, 200}},
	"issue-reaction":      {{200, 200, 200, 200, 200, 200, 200}, {403, 403, 403, 403, 200, 200, 403}, {200, 200, 200, 200, 200, 200, 200}},
	"link":                {{201, 201, 201, 201, 403, 201, 201}, {403, 403, 403, 403, 201, 201, 403}, {201, 201, 201, 201, 403, 201, 201}},
	"priority":            {{200, 200, 200, 200, 403, 200, 200}, {403, 403, 403, 403, 200, 403, 403}, {400, 400, 400, 400, 403, 400, 400}},
	"private-project":     {{403, 403, 403, 403, 403, 403, 403}, {403, 403, 403, 403, 200, 403, 403}, {403, 403, 403, 403, 403, 403, 403}},
	"project":             {{200, 200, 200, 200, 403, 200, 200}, {403, 403, 403, 403, 200, 403, 403}, {400, 400, 400, 400, 403, 400, 400}},
	"read-actions":        {{200, 200, 200, 200, 403, 200, 200}, {403, 403, 403, 403, 200, 200, 403}, {200, 200, 200, 200, 403, 200, 200}},
	"relation":            {{201, 201, 201, 201, 403, 201, 201}, {403, 403, 403, 403, 201, 403, 403}, {201, 201, 201, 201, 403, 201, 201}},
	"releases":            {{200, 200, 200, 200, 403, 200, 200}, {403, 403, 403, 403, 200, 200, 403}, {200, 200, 200, 200, 403, 200, 200}},
	"reminder":            {{201, 201, 201, 201, 403, 201, 201}, {403, 403, 403, 403, 201, 201, 403}, {201, 201, 201, 201, 403, 201, 201}},
	"replace-permissions": {{200, 200, 403, 403, 403, 403, 200}, {403, 403, 403, 403, 403, 403, 403}, {200, 200, 403, 403, 403, 403, 200}},
	"resolve-action":      {{403, 403, 403, 403, 403, 403, 403}, {403, 403, 403, 403, 403, 403, 403}, {403, 403, 403, 403, 403, 403, 403}},
	"share":               {{200, 200, 404, 404, 404, 404, 200}, {403, 403, 403, 403, 404, 404, 403}, {200, 200, 404, 404, 404, 404, 200}},
	"state":               {{200, 200, 200, 200, 403, 200, 200}, {403, 403, 403, 403, 200, 403, 403}, {400, 400, 400, 400, 403, 400, 400}},
	"subscribe":           {{200, 200, 200, 200, 200, 200, 200}, {403, 403, 403, 403, 200, 200, 403}, {200, 200, 200, 200, 200, 200, 200}},
	"team-move":           {{403, 403, 403, 403, 403, 403, 403}, {403, 403, 403, 403, 200, 403, 403}, {403, 403, 403, 403, 403, 403, 403}},
	"title":               {{200, 200, 200, 200, 403, 200, 200}, {403, 403, 403, 403, 200, 403, 403}, {400, 400, 400, 400, 403, 400, 400}},
}
