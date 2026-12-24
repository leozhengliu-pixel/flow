package main

import (
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestTriageRoundRobinRoutingPersists(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	bootstrap := repository.Bootstrap()
	team := bootstrap.Teams[0]
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), bootstrap.Workspace.URLKey, "test.triage_setup", team.ID, nil, func(data *domain.Bootstrap) error {
		data.TeamMembers = []domain.TeamMember{{TeamID: team.ID, UserID: data.Users[0].ID, Role: "owner", JoinedAt: time.Now().UTC()}, {TeamID: team.ID, UserID: data.Users[1].ID, Role: "member", JoinedAt: time.Now().UTC()}}
		settings := teamSettings(data, team.ID)
		settings.TriageEnabled = true
		data.TeamSettings[team.ID] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	responsibility := requestJSON[domain.TriageResponsibility](t, handler, http.MethodPost, "/api/teams/"+team.ID+"/triage-responsibilities", map[string]any{"name": "On-call", "mode": "roundRobin", "userIds": []string{bootstrap.Users[0].ID, bootstrap.Users[1].ID}}, http.StatusCreated)
	requestJSON[domain.TriageRoutingRule](t, handler, http.MethodPost, "/api/teams/"+team.ID+"/triage-rules", map[string]any{"name": "Bugs", "conditions": map[string]string{"titleContains": "bug"}, "responsibilityId": responsibility.ID, "priority": 1, "labelIds": []string{}}, http.StatusCreated)
	first := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{"title": "Bug one", "teamId": team.ID}, http.StatusCreated)
	second := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{"title": "Bug two", "teamId": team.ID}, http.StatusCreated)
	if first.Assignee == nil || second.Assignee == nil || first.Assignee.ID == second.Assignee.ID || first.Priority != 1 || second.Priority != 1 {
		t.Fatalf("round-robin routing failed: first=%#v second=%#v", first.Assignee, second.Assignee)
	}
	persisted := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if len(persisted.TriageAssignments) != 2 || persisted.TriageResponsibilities[0].Cursor != 0 {
		t.Fatalf("triage state was not persisted: %#v %#v", persisted.TriageAssignments, persisted.TriageResponsibilities)
	}
}

func TestWorkflowExecutionHistoryAndRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repository, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	handler := newTestHandler(t, &server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	created := requestJSON[domain.WorkflowDefinition](t, handler, http.MethodPost, "/api/workflows", map[string]any{"name": "Daily reminder", "trigger": "schedule", "schedule": "0 9 * * *", "actions": []map[string]any{{"type": "notify", "config": map[string]string{}}}, "maxAttempts": 3}, http.StatusCreated)
	if created.NextRunAt == nil {
		t.Fatal("scheduled workflow has no next run")
	}
	run := requestJSON[domain.WorkflowRun](t, handler, http.MethodPost, "/api/workflows/"+created.ID+"/run", nil, http.StatusAccepted)
	if run.Status != "succeeded" || run.CompletedAt == nil {
		t.Fatalf("manual workflow run failed: %#v", run)
	}
	checkHistory := func(handler http.Handler) {
		t.Helper()
		runs := requestJSON[[]domain.WorkflowRun](t, handler, http.MethodGet, "/api/workflow-runs?workflowId="+created.ID, nil, http.StatusOK)
		if len(runs) != 1 || runs[0].ID != run.ID || runs[0].Status != "succeeded" || runs[0].Attempt != 1 {
			t.Fatalf("workflow history missing: %#v", runs)
		}
	}
	checkHistory(handler)
	peer, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	checkHistory(newTestHandler(t, &server{store: peer, uploadPath: t.TempDir(), authDisabled: true}))
}

// Replicas poll the same workspace: the scheduler's snapshot says a run is
// due on each of them, but the due check inside the serialized write lets
// only the first one run it.
func TestScheduledWorkflowRunsOnceAcrossReplicas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repository, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	s := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	handler := newTestHandler(t, s)
	created := requestJSON[domain.WorkflowDefinition](t, handler, http.MethodPost, "/api/workflows", map[string]any{"name": "Daily reminder", "trigger": "schedule", "schedule": "0 9 * * *", "actions": []map[string]any{{"type": "notify", "config": map[string]string{}}}, "maxAttempts": 3}, http.StatusCreated)
	key := repository.WorkspaceKeys()[0]
	past := time.Now().UTC().Add(-time.Minute)
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.workflow_due", created.ID, nil, func(data *domain.Bootstrap) error {
		data.WorkflowDefinitions[0].NextRunAt = &past
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	peerServer := &server{store: peer, uploadPath: t.TempDir(), authDisabled: true}
	peerHandler := newTestHandler(t, peerServer)
	first, err := s.runWorkflow(t.Context(), key, created.ID, "schedule", "", "", true)
	if err != nil {
		t.Fatalf("first replica: %v", err)
	}
	workspaceID, err := peer.WorkspaceIDForKey(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	head, err := peer.RecordJournalHead(t.Context(), workspaceID)
	if err != nil || head == "" {
		t.Fatalf("scheduled run journal head = %q, %v", head, err)
	}
	if _, err := peerServer.runWorkflow(t.Context(), key, created.ID, "schedule", "", "", true); !errors.Is(err, errWorkflowNotDue) {
		t.Fatalf("second replica: err = %v, want errWorkflowNotDue", err)
	}
	if after, err := peer.RecordJournalHead(t.Context(), workspaceID); err != nil || after != head {
		t.Fatalf("refused run changed journal head from %q to %q: %v", head, after, err)
	}
	if err := peer.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	runs := requestJSON[[]domain.WorkflowRun](t, peerHandler, http.MethodGet, "/api/workflow-runs?workflowId="+created.ID, nil, http.StatusOK)
	if len(runs) != 1 || runs[0].ID != first.ID || runs[0].Trigger != "schedule" {
		t.Fatalf("runs = %#v, want one scheduled run", runs)
	}
	manual := requestJSON[domain.WorkflowRun](t, peerHandler, http.MethodPost, "/api/workflows/"+created.ID+"/run", nil, http.StatusAccepted)
	if err := repository.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	runs = requestJSON[[]domain.WorkflowRun](t, handler, http.MethodGet, "/api/workflow-runs?workflowId="+created.ID, nil, http.StatusOK)
	if len(runs) != 2 || runs[0].ID != manual.ID || runs[1].ID != first.ID || manual.Attempt != 2 {
		t.Fatalf("runs = %#v, want manual then scheduled history", runs)
	}
}

// Nobody starts a scheduled run, so nobody follows the issue it creates. The
// person who starts the same workflow by hand still does.
func TestScheduledWorkflowIssueHasNoSubscriber(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	s := &server{store: repository, uploadPath: t.TempDir(), authDisabled: true}
	handler := newTestHandler(t, s)
	workspace := repository.Bootstrap()
	created := requestJSON[domain.WorkflowDefinition](t, handler, http.MethodPost, "/api/workflows", map[string]any{"name": "Weekly check", "trigger": "schedule", "schedule": "0 9 * * *", "actions": []map[string]any{{"type": "createIssue", "config": map[string]string{"teamId": workspace.Teams[0].ID, "title": "Weekly check"}}}, "maxAttempts": 3}, http.StatusCreated)
	key := repository.WorkspaceKeys()[0]
	past := time.Now().UTC().Add(-time.Minute)
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.workflow_due", created.ID, nil, func(data *domain.Bootstrap) error {
		data.WorkflowDefinitions[0].NextRunAt = &past
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scheduled, err := s.runWorkflow(t.Context(), key, created.ID, "schedule", "", "", true)
	if err != nil || scheduled.Status != "succeeded" {
		t.Fatalf("scheduled run = %#v, %v", scheduled, err)
	}
	manual := requestJSON[domain.WorkflowRun](t, handler, http.MethodPost, "/api/workflows/"+created.ID+"/run", nil, http.StatusAccepted)
	data := repository.Bootstrap()
	for _, run := range []struct {
		name, issue string
		subscribers []string
	}{
		{"scheduled", scheduled.Output["issueId"], []string{}},
		{"manual", manual.Output["issueId"], []string{workspace.Viewer.ID}},
	} {
		issue, err := issueByID(&data, run.issue)
		if err != nil {
			t.Fatalf("%s run: %v", run.name, err)
		}
		if !slices.Equal(issue.SubscriberIDs, run.subscribers) {
			t.Errorf("%s run: subscribers = %q, want %q", run.name, issue.SubscriberIDs, run.subscribers)
		}
	}
}

func TestEmailIntakeVerificationRotationAndIdempotency(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	teamID := repository.Bootstrap().Teams[0].ID
	data := repository.Bootstrap()
	for _, state := range statesForTeam(&data, teamID) {
		if state.Type == "backlog" {
			requestJSON[domain.TeamSettings](t, handler, http.MethodPatch, "/api/teams/"+teamID+"/settings", map[string]any{"triageEnabled": true, "defaultStateId": state.ID, "triageAction": "notify", "triageActionUserIds": []string{data.Viewer.ID}}, http.StatusOK)
			break
		}
	}
	type createResponse struct {
		Address      domain.EmailIntakeAddress `json:"address"`
		InboundToken string                    `json:"inboundToken"`
		DNSRecord    map[string]string         `json:"dnsRecord"`
	}
	created := requestJSON[createResponse](t, handler, http.MethodPost, "/api/teams/"+teamID+"/email-intake-addresses", map[string]string{"localPart": "issues", "domain": "example.test"}, http.StatusCreated)
	requestJSON[domain.EmailIntakeAddress](t, handler, http.MethodPost, "/api/teams/"+teamID+"/email-intake-addresses/"+created.Address.ID+"/verify", map[string]string{"txtValue": created.DNSRecord["value"]}, http.StatusOK)
	input := map[string]any{"messageId": "mail-1", "from": "customer@example.test", "subject": "Email issue", "text": "Imported body"}
	first := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/email-intake/"+created.InboundToken+"/receive", input, http.StatusCreated)
	second := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/email-intake/"+created.InboundToken+"/receive", input, http.StatusOK)
	if first.ID != second.ID {
		t.Fatalf("duplicate email created two issues: %s %s", first.ID, second.ID)
	}
	count := 0
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), data.Workspace.URLKey, "test.read", teamID, nil, func(next *domain.Bootstrap) error {
		for _, notice := range next.Notifications {
			if notice.IssueID == first.ID && notice.RecipientID == data.Viewer.ID && notice.Category == "triage" {
				count++
			}
		}
		return store.ErrNoMutation
	}); err != nil && err != store.ErrNoMutation {
		t.Fatal(err)
	}
	if first.State.Type != "backlog" || count != 1 {
		t.Errorf("mail in %s produced %d notices for the responsible viewer, want one", first.State.Type, count)
	}
	requestJSON[any](t, handler, http.MethodPost, "/api/email-intake/"+created.InboundToken+"/receive", map[string]any{"messageId": "mail-2", "from": "customer@example.test", "subject": "Unsafe attachment", "attachments": []string{"javascript:alert(1)"}}, http.StatusBadRequest)
	type rotateResponse struct {
		Address      domain.EmailIntakeAddress `json:"address"`
		InboundToken string                    `json:"inboundToken"`
	}
	rotated := requestJSON[rotateResponse](t, handler, http.MethodPost, "/api/teams/"+teamID+"/email-intake-addresses/"+created.Address.ID+"/rotate", nil, http.StatusOK)
	if rotated.InboundToken == created.InboundToken || len(rotated.Address.Aliases) != 1 {
		t.Fatalf("address rotation failed: %#v", rotated)
	}
}

func TestPushSubscriptionOwnershipAndNotificationBulkLifecycle(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	subscription := requestJSON[domain.PushSubscription](t, handler, http.MethodPost, "/api/push-subscriptions", map[string]string{"endpoint": "https://push.example.test/subscription", "p256dh": "public-key", "auth": "auth-secret"}, http.StatusCreated)
	listed := requestJSON[[]domain.PushSubscription](t, handler, http.MethodGet, "/api/push-subscriptions", nil, http.StatusOK)
	if len(listed) != 1 || listed[0].ID != subscription.ID {
		t.Fatalf("push subscription missing: %#v", listed)
	}
	until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	result := requestJSON[map[string]int](t, handler, http.MethodPost, "/api/notifications/batch", map[string]any{"action": "snoozeAll", "snoozedUntil": until}, http.StatusOK)
	if result["updated"] == 0 {
		t.Fatal("snooze all changed no notifications")
	}
	requestJSON[map[string]int](t, handler, http.MethodPost, "/api/notifications/batch", map[string]any{"action": "archiveAll"}, http.StatusOK)
	requestJSON[any](t, handler, http.MethodDelete, "/api/push-subscriptions/"+subscription.ID, nil, http.StatusNoContent)
}

func TestTriageResponsibilityNotifiesAndAssigns(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	bootstrap := repository.Bootstrap()
	team := bootstrap.Teams[0]
	backlog := ""
	for _, state := range statesForTeam(&bootstrap, team.ID) {
		if state.Type == "backlog" {
			backlog = state.ID
			break
		}
	}
	if backlog == "" || len(bootstrap.Users) < 2 {
		t.Fatal("fixture needs a backlog status and two users")
	}
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	path := "/api/teams/" + team.ID + "/settings"
	requestJSON[map[string]any](t, handler, http.MethodPatch, path, map[string]any{"triageAction": "escalate"}, http.StatusBadRequest)
	requestJSON[map[string]any](t, handler, http.MethodPatch, path, map[string]any{"triageActionUserIds": []string{"missing-user"}}, http.StatusBadRequest)
	requestJSON[map[string]any](t, handler, http.MethodPatch, path, map[string]any{"triageAction": "assign", "triageActionUserIds": []string{bootstrap.Users[0].ID, bootstrap.Users[1].ID}}, http.StatusBadRequest)
	other := bootstrap.Users[1]
	settings := requestJSON[domain.TeamSettings](t, handler, http.MethodPatch, path, map[string]any{"triageEnabled": true, "triageAction": "notify", "triageActionUserIds": []string{other.ID, other.ID}}, http.StatusOK)
	if settings.TriageAction != "notify" || len(settings.TriageActionUserIDs) != 1 || settings.TriageActionUserIDs[0] != other.ID {
		t.Fatalf("triage responsibility not saved: %#v %#v", settings.TriageAction, settings.TriageActionUserIDs)
	}
	notified := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{"title": "Incoming", "teamId": team.ID, "stateId": backlog}, http.StatusCreated)
	found := false
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), bootstrap.Workspace.URLKey, "test.read", team.ID, nil, func(data *domain.Bootstrap) error {
		for _, notification := range data.Notifications {
			if notification.IssueID == notified.ID && notification.RecipientID == other.ID && notification.Category == "triage" {
				found = true
			}
		}
		return store.ErrNoMutation
	}); err != nil && err != store.ErrNoMutation {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("notify did not create a triage notification for the responsible member")
	}
	requestJSON[domain.TeamSettings](t, handler, http.MethodPatch, path, map[string]any{"triageAction": "assign", "triageActionUserIds": []string{other.ID}}, http.StatusOK)
	assigned := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{"title": "Incoming two", "teamId": team.ID, "stateId": backlog}, http.StatusCreated)
	if assigned.Assignee == nil || assigned.Assignee.ID != other.ID {
		t.Fatalf("assign did not set the responsible member: %#v", assigned.Assignee)
	}
	started := ""
	for _, state := range statesForTeam(&bootstrap, team.ID) {
		if state.Type == "started" {
			started = state.ID
		}
	}
	outside := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{"title": "Not triage", "teamId": team.ID, "stateId": started}, http.StatusCreated)
	if outside.Assignee != nil && outside.Assignee.ID == other.ID {
		t.Fatal("issues created outside triage must not be assigned by triage responsibility")
	}
}
