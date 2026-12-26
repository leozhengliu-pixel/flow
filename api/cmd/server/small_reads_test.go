package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func seedSmallRead(t *testing.T, f initiativeLinkFixture, edit func(*domain.Bootstrap)) {
	t.Helper()
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.small_read", "", nil, func(data *domain.Bootstrap) error {
		edit(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func observeSmallRead(t *testing.T, f initiativeLinkFixture, action func(context.Context)) {
	t.Helper()
	const size = 12
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		now := time.Now().UTC()
		for i := range size {
			id := fmt.Sprintf("%s%d", unrelatedReviewPrefix, i)
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("SMALL-%d", i+1), Title: id, Team: data.Teams[0], State: data.States[0], Creator: f.data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: f.data.Viewer, Version: 1, CreatedAt: now}}
		}
	})
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	db := openOutageVerificationDB(t, config)
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := reviewEditRead{"SELECT id FROM " + table + " workspace_key=?", []any{f.key}}
		if n := read.unrelatedRows(t, db, config.Driver); n != size {
			t.Fatalf("seeded %d rows in %s", n, table)
		}
	}
	var mu sync.Mutex
	var reads []reviewEditRead
	var statements int
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		statements++
		q = strings.TrimSpace(q)
		if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) && (strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
			reads = append(reads, reviewEditRead{q, slices.Clone(args)})
		}
	})
	action(ctx)
	mu.Lock()
	total, observed := statements, slices.Clone(reads)
	mu.Unlock()
	var issues, content, locks int
	for _, read := range observed {
		n := read.unrelatedRows(t, db, config.Driver)
		if strings.Contains(read.query, " workspace_content_records ") {
			content += n
		} else {
			issues += n
		}
		if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
			locks += n
		}
	}
	t.Logf("%s statements=%d issue/content selects=%d unrelated issues=%d content=%d locked=%d", config.Driver, total, len(observed), issues, content, locks)
	if total == 0 || issues+content != 0 {
		t.Error("want observed SQL with zero unrelated rows")
	}
}

func smallReadActor(f initiativeLinkFixture) mcpActor {
	return mcpActor{WorkspaceKey: f.key, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
}

func TestToolAttachmentDeleteScope(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	issue := f.issueOf(t, f.public)
	a := authRequest[domain.Attachment](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records/"+issue+"/link-attachments", map[string]any{"url": "https://example.test/link", "title": "Link"}, f.key, 201)
	actor := smallReadActor(f)
	observeSmallRead(t, f, func(ctx context.Context) {
		result, err := f.service.callFlowTool(mcpRouteContext(ctx, actor), actor, "delete_attachment", map[string]any{"id": a.ID})
		if err != nil || !reflect.DeepEqual(result, map[string]any{"deleted": true, "id": a.ID}) {
			t.Fatalf("delete: %v, %v", result, err)
		}
	})
}

func TestToolAttachmentDeleteDifferential(t *testing.T) {
	for _, previous := range []bool{false, true} {
		t.Run(fmt.Sprintf("previous=%t", previous), func(t *testing.T) {
			compareToolAttachmentDelete(t, previous)
		})
	}
}

func compareToolAttachmentDelete(t *testing.T, previous bool) {
	f := newInitiativeLinkFixture(t)
	f.repository.SetWebhookSink(func(string, domain.DomainEvent) {})
	t.Cleanup(func() { f.repository.SetWebhookSink(nil) })
	issue := f.issueOf(t, f.public)
	actor := smallReadActor(f)
	a := domain.Attachment{ID: "small-link", IssueID: issue, Title: "Link", URL: "https://example.test/link", Creator: actor.User, CreatedAt: time.Now().UTC()}
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	reader := scaleTriageWriterFixture{reader: &scaleDatabase{config: config, reader: openOutageVerificationDB(t, config)}}
	ctx := mcpRouteContext(store.WithColdTool(t.Context()), actor)
	const events = "SELECT aggregate_id,payload,previous_values FROM domain_events WHERE workspace_id=? AND event_type='attachment.deleted' ORDER BY created_at,id"
	const audits = "SELECT actor_id,user_id,action,resource_type,resource_id,result,metadata FROM audit_events WHERE workspace_id=? ORDER BY seq"
	var originalEvents, originalAudits [][]any
	var histories []domain.ActivityEvent
	for _, legacy := range []bool{true, false} {
		seedSmallRead(t, f, func(data *domain.Bootstrap) {
			target, err := issueByID(data, issue)
			if err != nil {
				t.Fatal(err)
			}
			target.Attachments = []domain.Attachment{a}
			if previous {
				data.Webhooks = []domain.Webhook{{ID: "webhook_small", Enabled: true, URL: "https://example.test/hook"}}
			}
		})
		before := len(reader.rows(t, audits, f.data.Workspace.ID))
		if legacy {
			_, err := f.service.invokeMCPRouteFor(ctx, actor, http.MethodDelete, "/api/issue-records/"+issue+"/attachments/"+a.ID, map[string]string{"id": issue, "attachmentId": a.ID}, nil, f.service.deleteAttachment)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			limited := actor
			limited.APIKey.TeamRestriction, limited.APIKey.TeamIDs = "selected", []string{f.private}
			if _, err := f.service.callFlowTool(mcpRouteContext(t.Context(), limited), limited, "delete_attachment", map[string]any{"id": a.ID}); err == nil || !strings.Contains(err.Error(), "not found") {
				t.Fatalf("other team: %v", err)
			}
			result, err := f.service.callFlowTool(ctx, actor, "delete_attachment", map[string]any{"id": a.ID})
			if err != nil || !reflect.DeepEqual(result, map[string]any{"deleted": true, "id": a.ID}) {
				t.Fatalf("delete: %v, %v", result, err)
			}
		}
		eventRows := reader.rows(t, events, f.data.Workspace.ID)
		auditRows := reader.rows(t, audits, f.data.Workspace.ID)[before:]
		if legacy {
			if len(eventRows) != 1 {
				t.Fatalf("original deletion recorded %d events", len(eventRows))
			}
			if previous && !strings.Contains(fmt.Sprint(eventRows[0][2]), "small-link") {
				t.Fatal("missing original attachment in previous values")
			}
			originalEvents, originalAudits = eventRows, auditRows
		} else if len(eventRows) != 2 || !reflect.DeepEqual(originalEvents[0], eventRows[1]) || !slices.EqualFunc(originalAudits, auditRows, func(a, b []any) bool { return reflect.DeepEqual(a, b) }) {
			t.Fatal("deletion event or audit changed")
		}
		data, ok := f.repository.BootstrapFor(f.key)
		if !ok || len(findIssue(t, data.Issues, issue).Attachments) != 0 {
			t.Fatal("attachment still present")
		}
		histories = nil
		for _, entry := range data.Activities[issue] {
			if entry.Type == "attachment.deleted" {
				histories = append(histories, entry)
			}
		}
	}
	if len(histories) != 2 || histories[0].Actor.ID != histories[1].Actor.ID || !reflect.DeepEqual(histories[0].Metadata, histories[1].Metadata) {
		t.Fatal("deletion activity changed")
	}
}

func smallReadGET(t *testing.T, f initiativeLinkFixture, path, want string) {
	t.Helper()
	observeSmallRead(t, f, func(ctx context.Context) {
		w := f.serve(ctx, f.admin, "", http.MethodGet, path, "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("GET %s: %d, missing %q", path, w.Code, want)
		}
	})
}

func smallReadRequest(t *testing.T, f initiativeLinkFixture, user domain.User, team, path string) *http.Request {
	t.Helper()
	ctx := context.WithValue(workspaceFixtureContext(t.Context()), authUserContextKey{}, user)
	if team != "" {
		ctx = context.WithValue(ctx, apiKeyContextKey{}, domain.APIKey{Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{team}})
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	r.Header.Set("X-Workspace-Key", f.key)
	return r
}

func compareSmallRead(t *testing.T, got, want *httptest.ResponseRecorder) {
	t.Helper()
	decode := func(w *httptest.ResponseRecorder) any {
		var value any
		if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		if obj, ok := value.(map[string]any); ok {
			delete(obj, "requestId")
		}
		return value
	}
	if got.Code != want.Code || !reflect.DeepEqual(decode(got), decode(want)) {
		t.Errorf("response differs from full projection: got %d %s, want %d %s", got.Code, got.Body, want.Code, want.Body)
	}
}

func seedDeliveryHistory(t *testing.T, f initiativeLinkFixture, recipient domain.User) {
	public, private := f.issueOf(t, f.public), f.issueOf(t, f.private)
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		now := time.Now().UTC()
		for i, issue := range []string{public, private, public, public, public} {
			id := fmt.Sprintf("notice-%d", i)
			n := domain.Notification{ID: id, RecipientID: recipient.ID, Type: "comment", Category: "comments", SourceType: "issue", SourceID: issue, IssueID: issue, Actor: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
			switch i {
			case 2:
				n.ArchivedAt = &now
			case 3:
				n.DeletedAt = &now
			case 4:
				n.ID, n.RecipientID = unrelatedReviewPrefix+"notice", "another-user"
			}
			data.Notifications = append(data.Notifications, n)
			data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery-" + n.ID, NotificationID: n.ID, RecipientID: n.RecipientID, Channel: "desktop", Status: "delivered", CreatedAt: now.Add(time.Duration(i%2) * time.Second), UpdatedAt: now})
		}
	})
}

func TestDeliveryHistoryScope(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seedDeliveryHistory(t, f, f.data.Viewer)
	smallReadGET(t, f, "/api/notification-deliveries", "delivery-notice-0")
}

func TestDeliveryHistoryDifferential(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, member := f.join(t, "Reader", "member", f.public)
	seedDeliveryHistory(t, f, member)
	for _, team := range []string{"", f.public} {
		r := smallReadRequest(t, f, member, team, "/api/notification-deliveries")
		data := f.service.workspaceData(r)
		hidden, err := f.service.hiddenNotifications(r)
		if err != nil {
			t.Fatal(err)
		}
		items := []domain.NotificationDelivery{}
		for _, d := range data.NotificationDeliveries {
			if d.RecipientID == member.ID && !hidden.ids[d.NotificationID] {
				items = append(items, d)
			}
		}
		slices.SortFunc(items, func(a, b domain.NotificationDelivery) int { return b.CreatedAt.Compare(a.CreatedAt) })
		got, want := httptest.NewRecorder(), httptest.NewRecorder()
		writeJSON(want, 200, items)
		f.service.listNotificationDeliveries(got, r)
		compareSmallRead(t, got, want)
		if !strings.Contains(got.Body.String(), "delivery-notice-2") || !strings.Contains(got.Body.String(), "delivery-notice-3") || team == "" && strings.Contains(got.Body.String(), "delivery-notice-1") {
			t.Error("wrong archive or private team visibility")
		}
	}
}

// The handler uses the path values for lookup. An unclassified URL keeps
// workspaceData on the full projection for the reference response.
func compareMetadataGET(t *testing.T, f initiativeLinkFixture, handler http.HandlerFunc, user domain.User, team, path, id string, status int) {
	t.Helper()
	r := smallReadRequest(t, f, user, team, path)
	r.SetPathValue("id", id)
	legacy := r.Clone(r.Context())
	legacy.URL.Path = "/api/full-projection"
	got, want := httptest.NewRecorder(), httptest.NewRecorder()
	handler(want, legacy)
	handler(got, r)
	if want.Code != status {
		t.Fatalf("full projection for %s: %d, want %d", path, want.Code, status)
	}
	compareSmallRead(t, got, want)
}

func seedSmallCapacity(t *testing.T, f initiativeLinkFixture) {
	completed := capacityCycle("small-previous", 1, "completed")
	current := capacityCycle("small-current", 2, "current")
	private := capacityCycle("small-private", 3, "current")
	completed.TeamID, current.TeamID, private.TeamID = f.public, f.public, f.private
	override := 42
	current.CapacityOverride = &override
	current.CapacityByMember = map[string]map[string]int{f.data.Viewer.ID: {"mon": 5, current.StartsAt.Format("2006-01-02"): 3}}
	other := capacityCycle(unrelatedReviewPrefix+"cycle", 1, "completed")
	other.TeamID = f.private
	issue, unrelated := f.issueOf(t, f.public), f.issueOf(t, f.private)
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		data.Cycles = []domain.Cycle{completed, current, private, other}
		outside, err := issueByID(data, unrelated)
		otherState := firstStateOfType(data, f.private, "completed")
		if err != nil || otherState == nil {
			t.Fatal("missing other team's issue or state")
		}
		outside.State, outside.CycleID = *otherState, &other.ID
		target, err := issueByID(data, issue)
		state := firstStateOfType(data, f.public, "completed")
		if err != nil || state == nil {
			t.Fatal("missing completed state or issue")
		}
		target.State, target.CycleID = *state, &completed.ID
	})
}

func TestCycleCapacityScope(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seedSmallCapacity(t, f)
	smallReadGET(t, f, "/api/cycles/small-current/capacity", `"capacity":42`)
}

func TestCycleCapacityDifferential(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, member := f.join(t, "Reader", "member", f.public)
	seedSmallCapacity(t, f)
	for _, tc := range []struct {
		user     domain.User
		team, id string
		status   int
	}{
		{member, "", "small-current", 200}, {member, "", "small-previous", 200}, {member, "", "small-private", 404},
		{f.data.Viewer, f.public, "small-current", 200}, {f.data.Viewer, f.public, "small-private", 404}, {f.data.Viewer, "", "missing", 404},
	} {
		compareMetadataGET(t, f, f.service.getCycleCapacity, tc.user, tc.team, "/api/cycles/"+tc.id+"/capacity", tc.id, tc.status)
	}
}

func seedSmallTemplates(t *testing.T, f initiativeLinkFixture) {
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		data.IssueTemplates = []domain.IssueTemplate{
			{ID: "common", Name: "Common", Scope: "workspace"},
			{ID: "private-default", Name: "Private default", TeamID: f.private, Scope: "workspace"},
			{ID: "narrow", Name: "Narrow", Scope: "workspace", VisibilityTeamID: f.public},
			{ID: "team-only", Name: "Team", Scope: "team", TeamID: f.public},
			{ID: "private-only", Name: "Private", Scope: "team", TeamID: f.private},
		}
	})
}

func TestWorkspaceTemplateScope(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seedSmallTemplates(t, f)
	smallReadGET(t, f, "/api/issue-templates", `"id":"common"`)
}

func TestWorkspaceTemplateDifferential(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, guest := f.join(t, "Guest", "guest", f.public)
	seedSmallTemplates(t, f)
	for _, user := range []domain.User{f.data.Viewer, guest} {
		for _, team := range []string{"", f.public} {
			compareMetadataGET(t, f, f.service.listWorkspaceIssueTemplates, user, team, "/api/issue-templates", "", 200)
		}
	}
}

func TestTeamTemplateScope(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seedSmallTemplates(t, f)
	smallReadGET(t, f, "/api/teams/"+f.public+"/templates", `"id":"narrow"`)
}

func TestTeamTemplateDifferential(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, member := f.join(t, "Reader", "member", f.public)
	seedSmallTemplates(t, f)
	for _, user := range []domain.User{f.data.Viewer, member} {
		for _, id := range []string{f.public, f.private} {
			for _, team := range []string{"", f.public} {
				compareMetadataGET(t, f, f.service.listIssueTemplates, user, team, "/api/teams/"+id+"/templates", id, 200)
			}
		}
	}
}

const smallAttachmentURL = "https://example.test/files/target"

func TestAttachmentURLScope(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	other, target := f.issueOf(t, f.public), f.issueOf(t, f.public)
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		for i := range data.Issues {
			issue := &data.Issues[i]
			switch issue.ID {
			case other:
				issue.Attachments = []domain.Attachment{{ID: unrelatedReviewPrefix + "attachment", URL: "https://example.test/elsewhere"}}
			case target:
				issue.Attachments = []domain.Attachment{{ID: "found", URL: "https://example.test/direct", ProviderURL: smallAttachmentURL}}
			}
		}
	})
	smallReadGET(t, f, "/api/attachments/by-url?url="+smallAttachmentURL, `"id":"found"`)
}

func TestAttachmentURLDifferential(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, member := f.join(t, "Reader", "member", f.public)
	public, private, shared := f.issueOf(t, f.public), f.issueOf(t, f.private), f.issueOf(t, f.private)
	const many = "https://example.test/many"
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		now := time.Now().UTC()
		for i := range data.Issues {
			issue := &data.Issues[i]
			switch issue.ID {
			case private:
				issue.Attachments = []domain.Attachment{{ID: "private", URL: smallAttachmentURL}}
			case shared:
				issue.Permissions = []domain.IssuePermission{{ID: "shared", IssueID: shared, SubjectType: "user", SubjectID: member.ID, Role: "viewer", CreatedAt: now, UpdatedAt: now}}
				issue.Attachments = []domain.Attachment{{ID: "shared-link", URL: "https://example.test/other", LinkbackURL: smallAttachmentURL}}
			case public:
				issue.ArchivedAt = &now
				issue.Attachments = []domain.Attachment{
					{ID: "direct", URL: smallAttachmentURL, ProviderURL: smallAttachmentURL, Creator: member},
					{ID: "provider", URL: "https://example.test/a", ProviderURL: smallAttachmentURL},
					{ID: "case", URL: strings.ToUpper(smallAttachmentURL)},
				}
				for j := range 103 {
					issue.Attachments = append(issue.Attachments, domain.Attachment{ID: fmt.Sprintf("many-%d", j), URL: many})
				}
			}
		}
	})
	for _, tc := range []struct {
		user         domain.User
		team, needle string
		count        int
	}{
		{f.data.Viewer, "", smallAttachmentURL, 4}, {member, "", smallAttachmentURL, 3}, {f.data.Viewer, f.public, smallAttachmentURL, 2}, {member, f.public, smallAttachmentURL, 2}, {member, "", many, 100}, {member, "", many + "-missing", 0},
	} {
		r := smallReadRequest(t, f, tc.user, tc.team, "/api/attachments/by-url?archived=false&url="+tc.needle)
		items := []domain.Attachment{}
		for _, issue := range f.service.workspaceData(r).Issues {
			for _, a := range issue.Attachments {
				if (a.URL == tc.needle || a.ProviderURL == tc.needle || a.LinkbackURL == tc.needle) && len(items) < 100 {
					items = append(items, a)
				}
			}
		}
		if len(items) != tc.count {
			t.Fatalf("full projection gave %d, want %d", len(items), tc.count)
		}
		got, want := httptest.NewRecorder(), httptest.NewRecorder()
		writeJSON(want, 200, items)
		f.service.findAttachmentsByURL(got, r)
		compareSmallRead(t, got, want)
	}
	for _, needle := range []string{"", strings.Repeat("x", 2049)} {
		r := smallReadRequest(t, f, member, "", "/api/attachments/by-url?url="+needle)
		w := httptest.NewRecorder()
		f.service.findAttachmentsByURL(w, r)
		if w.Code != 400 {
			t.Errorf("invalid URL status %d", w.Code)
		}
	}
}
