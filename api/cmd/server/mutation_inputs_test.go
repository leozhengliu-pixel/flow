package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"sync"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestScaleMutationSideEffectsOutcomes(t *testing.T) {
	t.Run("hotWrites", func(t *testing.T) { checkHotWriteOutcomes(t, false) })
	t.Run("hotWritesFresh", func(t *testing.T) { checkHotWriteOutcomes(t, true) })
}

func checkHotWriteOutcomes(t *testing.T, fresh bool) {
	t.Helper()
	database := newScaleDatabase(t)
	repo := database.repo
	handler := database.handler(t, true)
	data, _ := repo.BootstrapFor(database.key)
	before, err := repo.RecordJournalHead(t.Context(), database.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	var deliveries sync.Mutex
	var realtime []domain.RealtimeEvent
	var webhooks []domain.DomainEvent
	publisher := &server{store: repo}
	repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		publisher.stampChangeCursor(&event)
		deliveries.Lock()
		defer deliveries.Unlock()
		realtime = append(realtime, event)
	})
	repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		deliveries.Lock()
		defer deliveries.Unlock()
		webhooks = append(webhooks, event)
	})
	team, recipient := data.Teams[0], data.Users[1]
	requestJSON[any](t, handler, http.MethodPost, "/api/loops", map[string]any{"name": "P04 watcher", "status": "published", "triggerType": "issue", "triggerConfig": map[string]any{"event": "updated"}, "instructions": "Watch"}, http.StatusCreated)
	requestJSON[any](t, handler, http.MethodPatch, "/api/teams/"+team.ID+"/settings", map[string]any{"autoCloseSubIssues": true, "autoCloseParents": true, "progressOrder": "last"}, http.StatusOK)
	parent := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issue-records", map[string]any{"title": "P04 parent", "teamId": team.ID, "projectId": data.Projects[0].ID, "subscriberIds": []string{recipient.ID}}, http.StatusCreated)
	child := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issue-records", map[string]any{"title": "P04 child", "teamId": team.ID, "parentId": parent.ID}, http.StatusCreated)
	pinCreatedIssueAges(t, repo, database.key, fresh, parent.ID, child.ID)
	issuePath := "/api/issue-records/" + parent.ID
	requestJSON[domain.Issue](t, handler, http.MethodPatch, issuePath, map[string]any{"title": "P04 renamed", "assigneeId": recipient.ID, "priority": 1}, http.StatusOK)
	mention := map[string]any{"type": "doc", "content": []any{map[string]any{"type": "mention", "userId": recipient.ID}}}
	comment := requestJSON[domain.Comment](t, handler, http.MethodPost, issuePath+"/comments", map[string]any{"body": "P04 mention", "bodyData": mention}, http.StatusCreated)
	requestJSON[domain.Comment](t, handler, http.MethodPost, issuePath+"/comments/"+comment.ID+"/reactions", map[string]any{"emoji": "+1"}, http.StatusOK)
	requestJSON[domain.Comment](t, handler, http.MethodPatch, issuePath+"/comments/"+comment.ID, map[string]any{"body": "P04 edited", "bodyData": mention}, http.StatusOK)
	requestJSON[domain.Comment](t, handler, http.MethodPost, issuePath+"/comments", map[string]any{"body": "P04 reply", "parentId": comment.ID, "bodyData": mention}, http.StatusCreated)
	states := requestJSON[[]domain.WorkflowState](t, handler, http.MethodGet, "/api/teams/"+team.ID+"/states", nil, http.StatusOK)
	completed := slices.IndexFunc(states, func(state domain.WorkflowState) bool { return state.Type == "completed" })
	if completed < 0 {
		t.Fatal("no completed state")
	}
	requestJSON[domain.Issue](t, handler, http.MethodPatch, issuePath, map[string]any{"stateId": states[completed].ID}, http.StatusOK)
	closed := requestJSON[domain.Issue](t, handler, http.MethodGet, "/api/issue-records/"+child.ID, nil, http.StatusOK)
	if closed.State.Type != "completed" {
		t.Fatal("status automation did not close the child")
	}
	linked := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]any{"title": "P04 linked document", "issueId": parent.ID, "projectIds": []string{data.Projects[0].ID}}, http.StatusCreated)
	target := requestJSON[domain.Team](t, handler, http.MethodPost, "/api/workspaces/test-workspace/teams", map[string]any{"name": "P04 move target", "key": "PMV"}, http.StatusCreated)
	requestJSON[domain.Issue](t, handler, http.MethodPatch, issuePath, map[string]any{"teamId": target.ID}, http.StatusOK)
	linked = requestJSON[domain.Document](t, handler, http.MethodGet, "/api/documents/"+linked.ID, nil, http.StatusOK)
	if !slices.Contains(linked.InheritedTeamIDs, target.ID) || !slices.Contains(linked.InheritedTeamIDs, team.ID) {
		t.Fatalf("document lost an inherited issue or project team: %v", linked.InheritedTeamIDs)
	}
	requestJSON[domain.Team](t, handler, http.MethodPatch, "/api/workspaces/test-workspace/teams/"+team.ID, map[string]any{"name": "P04 renamed team"}, http.StatusOK)
	// Project progress follows the issue writes in durable jobs. Run them as
	// a serving worker does, so the reopened database has nothing to rebuild.
	drainPostCommitJobs(t, publisher)
	warm := hotMutationRows(t, database)
	head, err := repo.RecordJournalHead(t.Context(), database.workspaceID)
	if err != nil || head == before {
		t.Fatalf("committed journal cursor = %q, before %q: %v", head, before, err)
	}
	epoch, err := repo.AuthzEpoch(t.Context(), database.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := repo.ReadCommittedChanges(t.Context(), database.workspaceID, before, 100, store.MetadataRecordPageMaxBytes)
	if err != nil || changes.ResyncRequired || changes.HasMore || changes.Next != head || changes.Head != head || changes.AuthzEpoch != epoch || len(changes.Transactions) == 0 {
		t.Fatalf("journal from %q: %d commits, next %q, head %q, epoch %q, resync %t, more %t: %v", before, len(changes.Transactions), changes.Next, changes.Head, changes.AuthzEpoch, changes.ResyncRequired, changes.HasMore, err)
	}
	deliveries.Lock()
	live, hooks := slices.Clone(realtime), slices.Clone(webhooks)
	deliveries.Unlock()
	if len(live) == 0 || len(hooks) == 0 {
		t.Fatal("the writer did not publish realtime and webhook events")
	}
	stored := make(map[string][]sql.NullString, len(warm["events"]))
	for _, row := range warm["events"] {
		stored[row[0].String] = row
	}
	var sequence int64
	for _, event := range live {
		if ephemeralRealtimeEvent(event.Type) {
			if event.Seq != 0 {
				t.Fatalf("ephemeral event %s has replay cursor %d", event.Type, event.Seq)
			}
			continue
		}
		if row := stored[event.ID]; len(row) != 0 {
			if event.Seq <= sequence || row[1].String != fmt.Sprint(event.Seq) || row[2].String != event.Type || row[3].String != event.AggregateID {
				t.Fatalf("realtime event %s at %d followed %d, stored sequence %s", event.Type, event.Seq, sequence, row[1].String)
			}
			sequence = event.Seq
		}
	}
	if sequence == 0 {
		t.Fatal("no journaled realtime events were published")
	}
	for _, event := range hooks {
		if row := stored[event.ID]; len(row) == 0 || row[2].String != event.Type || row[3].String != event.AggregateID || row[5].String != string(event.PreviousValues) {
			t.Fatalf("webhook event %s lost its persisted identity or previous values", event.Type)
		}
	}
	database.reopen(t)
	repo = database.repo
	if reopened, err := repo.RecordJournalHead(t.Context(), database.workspaceID); err != nil || reopened != head {
		t.Fatalf("reopened journal cursor = %q, want %q: %v", reopened, head, err)
	}
	if replayed, err := repo.ReadCommittedChanges(t.Context(), database.workspaceID, before, 100, store.MetadataRecordPageMaxBytes); err != nil || !reflect.DeepEqual(replayed, changes) {
		t.Fatalf("reopen changed ordered journal transactions or epoch: %v", err)
	}
	reopenedRows := hotMutationRows(t, database)
	for name, rows := range warm {
		if !reflect.DeepEqual(rows, reopenedRows[name]) {
			t.Errorf("reopen changed ordered %s rows", name)
		}
	}
	data, _ = repo.BootstrapFor(database.key)
	moved := slices.IndexFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == parent.ID })
	if moved < 0 || data.Issues[moved].Title != "P04 renamed" || data.Issues[moved].Team.ID != target.ID || data.Issues[moved].State.Type != "completed" {
		t.Fatal("reopened issue lost its rename, move, or completed state")
	}
	if comments := data.Comments[parent.ID]; len(comments) != 2 || comments[0].ID != comment.ID || comments[0].Body != "P04 edited" || comments[1].Body != "P04 reply" {
		t.Fatal("reopened issue lost the ordered comment and reply")
	}
	renamed := slices.ContainsFunc(data.Activities[parent.ID], func(activity domain.ActivityEvent) bool {
		return activity.Type == "issue.updated" && activity.Metadata["title"] == "P04 renamed"
	})
	if want := !fresh; renamed != want {
		t.Fatalf("creator's rename recorded update activity %t, want %t", renamed, want)
	}
	if !slices.ContainsFunc(data.Notifications, func(n domain.Notification) bool {
		return n.IssueID == parent.ID && n.Category == "mentions" && n.RecipientID == recipient.ID
	}) {
		t.Fatal("mention notification did not persist")
	}
	if len(data.NotificationDeliveries) == 0 {
		t.Fatal("reopening lost the notification deliveries")
	}
}

func hotMutationRows(t *testing.T, database *scaleDatabase) map[string][][]sql.NullString {
	t.Helper()
	result := make(map[string][][]sql.NullString)
	for name, query := range map[string]string{
		"root":     "SELECT data FROM workspace_states WHERE workspace_key=?",
		"metadata": "SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? ORDER BY field,collection_order,record_key",
		"issues":   "SELECT id,data FROM issue_records WHERE workspace_key=? ORDER BY id",
		"content":  "SELECT kind,resource_id,id,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,created_at,id",
		"search":   "SELECT issue_id,content FROM issue_search_documents WHERE workspace_key=? ORDER BY issue_id",
		"events":   "SELECT id,seq,event_type,aggregate_id,payload,previous_values FROM domain_events WHERE workspace_id=? ORDER BY seq,id",
	} {
		var arg any = database.key
		if name == "events" {
			arg = database.workspaceID
		}
		rows := database.query(t, query, arg)
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]sql.NullString, len(columns))
			args := make([]any, len(columns))
			for i := range values {
				args[i] = &values[i]
			}
			if err := rows.Scan(args...); err != nil {
				t.Fatal(err)
			}
			result[name] = append(result[name], values)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return result
}

// Preserve counts, histories, nil/empty shapes and previous values. Only
// clocks and generated identifiers may differ between independent fixtures.
func scaleNormalize(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return mutationNanoID.ReplaceAllString(string(raw), "<n>")
	}
	var walk func(any, string) any
	walk = func(value any, key string) any {
		switch v := value.(type) {
		case map[string]any:
			result := map[string]any{}
			for field, child := range v {
				if field != "slugId" {
					result[mutationNanoID.ReplaceAllString(field, "<n>")] = walk(child, field)
				}
			}
			return result
		case []any:
			for i := range v {
				v[i] = walk(v[i], key)
			}
			if key == "notifications" || key == "notificationDeliveries" || key == "auditLog" {
				sort.Slice(v, func(i, j int) bool {
					a, _ := json.Marshal(v[i])
					b, _ := json.Marshal(v[j])
					return string(a) < string(b)
				})
			}
			return v
		case string:
			if mutationTimestamp.MatchString(v) {
				return "<time>"
			}
			return mutationNanoID.ReplaceAllString(v, "<n>")
		}
		return value
	}
	encoded, _ := json.Marshal(walk(value, ""))
	return string(encoded)
}

func TestScalePermissionMatrixMutationInputs(t *testing.T) {
	for _, item := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"adminPrivateOutsiderAndMember", TestPrivateTeamAccessSplitsAdminSettingsFromContent},
		{"explicitGrant", TestPrivateIssueExplicitShareAndTeamOwnerInheritance},
		{"guestWriteAndRevoke", scaleGuestWriteAndRevoke},
		{"apiKeysAndHiddenReferences", TestIssueDetailHTTPHistoryAndVisibilityHonorSharesAndAPIKeyScopes},
		{"apiKeyEmptyAndSelected", TestAPIKeyScopesAndTeamProjection},
		{"inheritance", TestSubTeamInheritsSettingsLabelsAndCycles},
		{"oldIdentifierAndTeamMove", TestIssuePatchMovesIssueToAnotherTeam},
		{"notificationAudience", TestIssueMoveNotifiesInvitedSubscribersWhoCanOpenIt},
		{"queuedRevocation", TestCollaborationIssueAccessRevocationReachesOpenSockets},
		{"replay", TestRealtimeReplayAndPeerEventsFollowReadAccess},
		{"workspaceIsolation", TestWorkspaceAccessStatusBranches},
	} {
		t.Run(item.name, item.run)
	}
}

func TestScaleRequestAttribution(t *testing.T) {
	t.Run("chat", TestAgentChatToolCallsAttributeHistoryToFlowOnBehalfOfTheUser)
	t.Run("thread", TestAgentThreadToolCallsAttributeHistoryToFlowOnBehalfOfTheInvoker)
	t.Run("worker", TestAgentRunTokenActsLikeTheInProcessChatAgent)
	t.Run("oauth", TestOAuthViaApplicationAttribution)
	t.Run("appMentions", TestMCPSaveCommentAppMentions)
}

func scaleGuestWriteAndRevoke(t *testing.T) {
	t.Helper()
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	database := newScaleDatabase(t)
	repo := database.repo
	host := httptest.NewServer(database.handler(t, false))
	defer host.Close()
	admin := database.login(t, host.URL, database.users[0])
	guest, user := database.join(t, host.URL, admin, "P04 Guest", "guest", "team_test")
	team := authRequest[domain.Team](t, admin, http.MethodPost, host.URL+"/api/workspaces/test-workspace/teams", map[string]any{"name": "P04 private", "key": "PVT", "private": true}, "", http.StatusCreated)
	issue := authRequest[domain.Issue](t, admin, http.MethodPost, host.URL+"/api/issues", map[string]any{"title": "Private P04 issue", "teamId": team.ID}, "test-workspace", http.StatusCreated)
	path := host.URL + "/api/issues/" + issue.ID
	authRequest[any](t, guest, http.MethodPatch, path, map[string]string{"title": "Blocked"}, "test-workspace", http.StatusForbidden)
	authRequest[any](t, admin, http.MethodPut, path+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": user.ID, "role": "editor"}}}, "test-workspace", http.StatusOK)
	authRequest[domain.Issue](t, guest, http.MethodPatch, path, map[string]string{"title": "Granted guest edit"}, "test-workspace", http.StatusOK)
	authRequest[domain.Comment](t, guest, http.MethodPost, path+"/comments", map[string]string{"body": "Granted guest comment"}, "test-workspace", http.StatusCreated)
	foreign, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), database.users[0]), "P04 other workspace", idgen.New("p04-other-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.DeleteWorkspace(context.Background(), foreign.Workspace.URLKey) })
	authRequest[any](t, guest, http.MethodPatch, path, map[string]string{"title": "Cross workspace edit"}, foreign.Workspace.URLKey, http.StatusForbidden)
	authRequest[any](t, admin, http.MethodPut, path+"/permissions", map[string]any{"permissions": []any{}}, "test-workspace", http.StatusOK)
	authRequest[any](t, guest, http.MethodPatch, path, map[string]string{"title": "Revoked edit"}, "test-workspace", http.StatusForbidden)
}
