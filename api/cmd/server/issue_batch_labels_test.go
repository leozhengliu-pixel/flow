package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func labelBatchBody(ids []string, sets map[string][]string, version int64) map[string]any {
	versions := map[string]int64{}
	for _, id := range ids {
		versions[id] = version
	}
	return map[string]any{"issueIds": ids, "update": map[string]any{}, "labelIdsByIssue": sets, "expectedVersions": versions}
}

func checkBatchLabels(t *testing.T, w *httptest.ResponseRecorder, want map[string][]string, version int64) {
	t.Helper()
	var rows []domain.Issue
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != len(want) {
		t.Fatalf("status %d, want %d rows: %.220s", w.Code, len(want), w.Body.String())
	}
	seen := map[string]bool{}
	for _, row := range rows {
		expected, ok := want[row.ID]
		if !ok || seen[row.ID] || row.Version != version || len(row.Labels) != len(expected) {
			t.Fatalf("unexpected issue %s version %d labels %v", row.ID, row.Version, row.Labels)
		}
		seen[row.ID] = true
		for _, label := range row.Labels {
			if !slices.Contains(expected, label.ID) {
				t.Fatalf("unexpected label %s on %s", label.ID, row.ID)
			}
		}
	}
}

func TestBatchLabelSetsAtomic(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	a, b := f.visible.ID, f.hidden.ID
	ids := []string{a, b}
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Webhooks = nil
		pinIssueFixtureAges(false, ids...)(data)
		data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: "single", Name: "Single", ResourceType: "issue"}, domain.LabelGroup{ID: "many", Name: "Many", ResourceType: "issue", MultiSelect: true})
		labels := []domain.IssueLabel{
			{ID: "a", Name: "A", Scope: f.public}, {ID: "b", Name: "B", Scope: f.private},
			{ID: "red", Name: "Red", GroupID: "single"}, {ID: "blue", Name: "Blue", GroupID: "single"},
			{ID: "alpha", Name: "Alpha", GroupID: "many"}, {ID: "beta", Name: "Beta", GroupID: "many"},
		}
		data.Labels = append(data.Labels, labels...)
		for i, id := range ids {
			issue, err := issueByID(data, id)
			if err != nil {
				t.Fatal(err)
			}
			issue.Version = 1
			issue.Labels = []domain.IssueLabel{labels[i], labels[2]}
		}
	}
	for _, source := range []string{"installed", "warm"} {
		t.Run(source, func(t *testing.T) {
			s := f.reset(t, source)
			send := func(body map[string]any) *httptest.ResponseRecorder {
				return f.batchBody(t.Context(), s, f.principals[1].user, nil, ids, body, false)
			}
			before := f.state(t)
			valid := map[string][]string{a: {"a", "blue", "alpha", "beta"}, b: {"b", "blue"}}
			for _, bad := range []map[string][]string{
				{a: {}}, {a: {}, b: {}, "extra": {}}, {a: {}, b: nil}, {a: {"a"}, b: {"a"}}, {a: {"a"}, b: {"red", "blue"}}, {a: {}, b: {"missing"}},
			} {
				if w := send(labelBatchBody(ids, bad, 1)); w.Code != 400 {
					t.Fatalf("invalid label sets %v status=%d", bad, w.Code)
				}
			}
			missing := labelBatchBody(ids, valid, 1)
			delete(missing, "expectedVersions")
			both := labelBatchBody(ids, valid, 1)
			both["update"] = map[string]any{"labelIds": []string{}}
			for _, bad := range []map[string]any{missing, both} {
				if w := send(bad); w.Code != 400 {
					t.Fatalf("ambiguous request status=%d", w.Code)
				}
			}
			if !reflect.DeepEqual(before, f.state(t)) {
				t.Fatal("refused batch changed stored state")
			}
			checkBatchLabels(t, send(labelBatchBody(ids, valid, 1)), valid, 2)
			original := map[string][]string{a: {"a", "red"}, b: {"b", "red"}}
			stale := labelBatchBody(ids, original, 2)
			stale["expectedVersions"].(map[string]int64)[b] = 1
			committed := f.state(t)
			batchConflictRows(t, send(stale), b)
			if !reflect.DeepEqual(committed, f.state(t)) {
				t.Fatal("conflict changed stored state")
			}
			// Undo with the versions returned by the successful edit.
			checkBatchLabels(t, send(labelBatchBody(ids, original, 2)), original, 3)
		})
	}
}

func TestBatchLabelSetsAccess(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	client := f.principalClients[f.principals[2].user.ID]
	ids := []string{f.visible.ID, f.hidden.ID}
	f.editBaseline = func(data *domain.Bootstrap) {
		row, err := issueByID(data, f.hidden.ID)
		if err != nil {
			t.Fatal(err)
		}
		row.Permissions = []domain.IssuePermission{{ID: "batch-viewer", IssueID: row.ID, SubjectType: "user", SubjectID: f.principals[2].user.ID, Role: "viewer", CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}}
	}
	f.reset(t, "installed")
	if code := authRequestStatus(t, client, http.MethodGet, f.host.URL+"/api/issue-records/"+ids[1], nil, f.data.Workspace.URLKey); code != http.StatusOK {
		t.Fatalf("viewer read status=%d", code)
	}
	before := f.state(t)
	id := ids[0]
	for _, maps := range []string{
		fmt.Sprintf(`"labelIdsByIssue":{%q:[],%q:[]},"expectedVersions":{%q:1}`, id, id, id),
		fmt.Sprintf(`"labelIdsByIssue":{%q:[]},"expectedVersions":{%q:1,%q:1}`, id, id, id),
		fmt.Sprintf(`"labelIdsByIssue":null,"expectedVersions":{%q:1}`, id),
	} {
		raw := json.RawMessage(fmt.Sprintf(`{"issueIds":[%q],"update":{},%s}`, id, maps))
		if code := authRequestStatus(t, client, http.MethodPost, f.host.URL+"/api/issue-records/batch", raw, f.data.Workspace.URLKey); code != http.StatusBadRequest {
			t.Fatalf("invalid map status=%d", code)
		}
	}
	body := labelBatchBody(ids, map[string][]string{ids[0]: {"triage-l-public"}, ids[1]: {}}, 1)
	for _, route := range []string{"/api/issue-records/batch", "/api/issues/batch"} {
		if got := authRequestStatus(t, client, http.MethodPost, f.host.URL+route, body, f.data.Workspace.URLKey); got != http.StatusForbidden {
			t.Fatalf("status=%d", got)
		}
	}
	reply := authRequest[map[string]string](t, f.admin, http.MethodPost, f.host.URL+"/api/issues/batch",
		labelBatchBody(ids[:1], map[string][]string{id: {"triage-l-public"}}, f.visible.Version), f.data.Workspace.URLKey, http.StatusConflict)
	if reply["code"] != "SEPARATE_EDITS_REQUIRED" {
		t.Fatalf("unexpected refusal %v", reply)
	}
	if !reflect.DeepEqual(before, f.state(t)) {
		t.Fatal("refused edit changed rows")
	}
}

func TestBatchLabelSetsStatements(t *testing.T) {
	for _, n := range []int{2, 30} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := scaleIssueUpdateSetup(t)
			ids := scaleIssueBatchBulk(t, f, n+2)[2:]
			sets := map[string][]string{}
			for _, id := range ids {
				sets[id] = []string{"triage-l-public"}
			}
			f.editBaseline = func(data *domain.Bootstrap) {
				data.Webhooks = nil
				for i := range data.Issues {
					data.Issues[i].SubscriberIDs = nil
				}
			}
			for _, source := range []string{"installed", "warm"} {
				count := func(shared bool) int64 {
					s := f.reset(t, source)
					body := labelBatchBody(ids, sets, 1)
					if shared {
						delete(body, "labelIdsByIssue")
						body["update"] = map[string]any{"labelIds": sets[ids[0]]}
					}
					var total atomic.Int64
					ctx := store.WithSQLStatementObserver(t.Context(), func(string) { total.Add(1) })
					checkBatchLabels(t, f.batchBody(ctx, s, f.data.Viewer, nil, ids, body, false), sets, 2)
					return total.Load()
				}
				base, got := count(true), count(false)
				t.Logf("%s: shared=%d per issue=%d", source, base, got)
				if base == 0 || got == 0 || got != base {
					t.Fatalf("shared=%d per issue=%d", base, got)
				}
			}
		})
	}
}

func TestBatchLabelSetsEffects(t *testing.T) {
	for _, n := range []int{25, 30} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			var subscriber string
			f, s, ids, all, priority := bulkLoopFixture(t, n, func(data *domain.Bootstrap, ids []string) {
				data.Webhooks = nil
				subscriber = data.Loops[0].OwnerID
				data.Notifications = []domain.Notification{}
				data.NotificationDeliveries = []domain.NotificationDelivery{}
				for i := range data.Issues {
					if slices.Contains(ids, data.Issues[i].ID) {
						data.Issues[i].SubscriberIDs = []string{subscriber}
					}
				}
			})
			var hooks atomic.Int32
			s.store.SetWebhookSink(func(_ string, e domain.DomainEvent) {
				if e.Type == "issue.batch_updated" {
					hooks.Add(1)
				}
			})
			sets := map[string][]string{}
			for _, id := range ids {
				sets[id] = []string{"triage-l-public"}
			}
			send := func() *httptest.ResponseRecorder {
				return f.batchBody(t.Context(), s, f.data.Viewer, nil, ids, labelBatchBody(ids, sets, 1), false)
			}
			checkBatchLabels(t, send(), sets, 2)
			ws := f.data.Workspace.URLKey
			if n == 25 {
				bulkLoopRuns(t, s, ws, all, 25)
			} else if skip := bulkLoopRuns(t, s, ws, all, 1)[0]; skip.TriggerReason != "bulk_limit" || skip.TriggerValue != "30" {
				t.Fatalf("unexpected limit decision: %s", skip.TriggerReason)
			}
			bulkLoopRuns(t, s, ws, priority, 0)
			batchConflictRows(t, send(), ids...)
			waitBulkDispatch(t, s)
			if hooks.Load() != 1 {
				t.Fatalf("webhooks=%d", hooks.Load())
			}
			seen := map[string]int{}
			for _, row := range f.rows(t, "SELECT owner_id,resource_id FROM workspace_content_records WHERE workspace_key=? AND kind='notification'", ws) {
				if row[0] == subscriber {
					seen[row[1].(string)]++
				}
			}
			for _, id := range ids {
				if seen[id] != 1 {
					t.Fatalf("%s notices=%d", id, seen[id])
				}
			}
		})
	}
}

func requireSeparateLabelEdits(t *testing.T, f scaleIssueUpdateFixture, s *server, ids []string, body map[string]any) {
	t.Helper()
	before := f.state(t)
	var events atomic.Int32
	s.store.SetWebhookSink(func(string, domain.DomainEvent) { events.Add(1) })
	defer s.store.SetWebhookSink(nil)
	w := f.batchBody(t.Context(), s, f.data.Viewer, nil, ids, body, false)
	var reply struct{ Code, Error string }
	if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Code != "SEPARATE_EDITS_REQUIRED" || reply.Error == "" {
		t.Fatalf("status %d, expected separate edits: %.200s", w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(before, f.state(t)) || events.Load() != 0 {
		t.Fatal("refused label edits changed stored state or published an event")
	}
}

func TestBatchLabelReceivers(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 4)[2:]
	sets := map[string][]string{ids[0]: {"triage-l-public"}, ids[1]: {"triage-l-public"}}
	body := labelBatchBody(ids, sets, 1)
	hook := domain.Webhook{ID: "label-hook", URL: "https://example.test/issues", Enabled: true, ResourceTypes: []string{"issues"}, PayloadVersion: 2}
	for _, source := range []string{"installed", "warm"} {
		for _, name := range []string{"none", "disabled", "other", "audit", "issues", "all", "application"} {
			t.Run(source+"/"+name, func(t *testing.T) {
				h := hook
				switch name {
				case "disabled":
					h.Enabled = false
				case "other":
					h.ResourceTypes = []string{"labels"}
				case "audit":
					h.AuditLog = true
				case "all":
					h.ResourceTypes, h.PayloadVersion = nil, 1
				case "application":
					h.ManagedBy, h.ApplicationClientID = "application", "label-app"
					h.TeamRestriction, h.TeamIDs = "selected", []string{f.public}
				}
				f.editBaseline = func(data *domain.Bootstrap) {
					data.Webhooks = nil
					if name != "none" {
						data.Webhooks = []domain.Webhook{h}
					}
				}
				s := f.reset(t, source)
				if name == "issues" || name == "all" || name == "application" {
					bad := labelBatchBody(ids, map[string][]string{ids[0]: sets[ids[0]], ids[1]: {"missing"}}, 1)
					if w := f.batchBody(t.Context(), s, f.data.Viewer, nil, ids, bad, false); w.Code != 400 {
						t.Fatalf("invalid label status %d", w.Code)
					}
					requireSeparateLabelEdits(t, f, s, ids, body)
					unchanged := map[string][]string{ids[0]: {}, ids[1]: {}}
					requireSeparateLabelEdits(t, f, s, ids, labelBatchBody(ids, unchanged, 1))
					if w := f.batch(s, f.data.Viewer, nil, ids, map[string]any{"priority": 2}, false); w.Code != 200 {
						t.Fatalf("priority status %d", w.Code)
					}
					return
				}
				checkBatchLabels(t, f.batchBody(t.Context(), s, f.data.Viewer, nil, ids, body, false), sets, 2)
			})
		}
	}
}

func TestBatchLabelReceiversOnPeer(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 3)[2:]
	sets := map[string][]string{ids[0]: {"triage-l-public"}}
	ws := f.data.Workspace.URLKey
	f.editBaseline = func(data *domain.Bootstrap) { data.Webhooks = nil }
	for _, name := range []string{"webhook", "chat", "disconnected", "unavailable"} {
		t.Run(name, func(t *testing.T) {
			s := f.reset(t, "reopened")
			if name == "webhook" {
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.webhook_added", "", nil, func(data *domain.Bootstrap) error {
					data.Webhooks = []domain.Webhook{{ID: "peer-label", Enabled: true, URL: "https://example.test/issues", ResourceTypes: []string{"issues"}}}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				record := domain.ChatIntegrationRecord{WorkspaceKey: ws, Provider: chatPersonalProviders()[0], AppID: idgen.New("app_"), ConnectionID: idgen.New("chat_"), TenantKey: ws, Connected: name != "disconnected"}
				if err := f.repository.PutChatIntegration(t.Context(), record); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := f.repository.DeleteChatIntegration(t.Context(), ws, record.ConnectionID); err != nil {
						t.Error(err)
					}
				}()
				if name == "unavailable" {
					f.exec(t, "UPDATE chat_integrations SET payload=? WHERE connection_id=?", []byte("{"), record.ConnectionID)
				}
			}
			body := labelBatchBody(ids, sets, 1)
			if name == "disconnected" {
				checkBatchLabels(t, f.batchBody(t.Context(), s, f.data.Viewer, nil, ids, body, false), sets, 2)
				return
			}
			if name == "unavailable" {
				before := f.state(t)
				w := f.batchBody(t.Context(), s, f.data.Viewer, nil, ids, body, false)
				if w.Code != http.StatusServiceUnavailable || !reflect.DeepEqual(before, f.state(t)) {
					t.Fatalf("unavailable receiver check returned %d or changed rows", w.Code)
				}
				return
			}
			requireSeparateLabelEdits(t, f, s, ids, body)
		})
	}
}

func TestBatchLabelPatchDeliveries(t *testing.T) {
	enableConnectorSecrets(t)
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 4)[2:]
	ws := f.data.Workspace.URLKey
	hooks := []string{idgen.New("hook_"), idgen.New("hook_")}
	receivers := []*webhookReceiver{newWebhookReceiver(t, 200), newWebhookReceiver(t, 200)}
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Webhooks = nil
		for i, receiver := range receivers {
			data.Webhooks = append(data.Webhooks, domain.Webhook{ID: hooks[i], URL: receiver.server.URL, PayloadVersion: i + 1, Enabled: true, ResourceTypes: []string{"issues"}})
		}
	}
	s := f.reset(t, "warm")
	s.authDisabled = true
	cleanupTestServer(t, s)
	sets := map[string][]string{ids[0]: {"triage-l-public"}, ids[1]: {"triage-l-public"}}
	requireSeparateLabelEdits(t, f, s, ids, labelBatchBody(ids, sets, 1))
	for i := range receivers {
		if err := f.repository.SetWebhookSigningSecret(t.Context(), store.WebhookSecretRef(hooks[i]), ws, "test signing key"); err != nil {
			t.Fatal(err)
		}
	}
	s.store.SetWebhookSink(s.dispatchDomainEvent)
	defer s.store.SetWebhookSink(nil)
	for _, id := range ids {
		if w := f.patch(s, f.data.Viewer, nil, id, map[string]any{"expectedVersion": 1, "labelIds": sets[id]}, false); w.Code != 200 {
			t.Fatalf("patch status %d: %.200s", w.Code, w.Body.String())
		}
		var eventID string
		for _, event := range f.events(t) {
			if event[1] == "issue.updated" && event[2] == id {
				eventID = event[0].(string)
			}
		}
		if eventID == "" {
			t.Fatalf("no update recorded for %s", id)
		}
		for i, receiver := range receivers {
			eventField := []string{"id", "eventId"}[i]
			_, delivery := receiver.waitFor(t, func(body map[string]any, _ http.Header) bool {
				return body[eventField] == eventID && body["eventType"] == "issue.updated"
			})
			var body struct {
				Type, Action string
				Data         struct {
					ID       string
					Labels   []domain.IssueLabel
					LabelIDs []string
				}
				UpdatedFrom, PreviousValues map[string]json.RawMessage
			}
			if json.Unmarshal(delivery.body, &body) != nil || body.UpdatedFrom["labels"] == nil {
				t.Fatal("missing previous labels")
			}
			if i == 0 && (body.Type != "issues" || body.Action != "updated" || !slices.Equal(body.Data.LabelIDs, sets[id]) || body.PreviousValues["labels"] == nil) {
				t.Fatal("unexpected legacy label delivery")
			}
			if i == 1 && (body.Type != "Issue" || body.Action != "update" || body.Data.ID != id || !slicesContainsIssueLabel(body.Data.Labels, "triage-l-public")) {
				t.Fatal("unexpected issue delivery")
			}
		}
	}
	waitBulkDispatch(t, s)
	for _, receiver := range receivers {
		if got := receiver.count(); got != len(ids) {
			t.Fatalf("got %d deliveries for %d edits", got, len(ids))
		}
	}
}
