package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func receiptRequest[T any](t *testing.T, ctx context.Context, handler http.Handler, method, path, workspace, token string, body any, want int) T {
	t.Helper()
	r := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(mustJSON(t, body)))
	r.Header.Set("Content-Type", "application/json")
	if workspace != "" {
		r.Header.Set("X-Workspace-Key", workspace)
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	var result T
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func mcpReceiptAfterCommit(t *testing.T, f *mcpContractFixture, name, event string, args map[string]any) map[string]any {
	t.Helper()
	handler := newHandler(f.service)
	ctx := receiptCancelAfterCommit(t, f.repository, event)
	result := mcpSuccessfulReceipt(t, callMCPReceipt(t, ctx, handler, f.secret, "", name, args))
	if ctx.Err() == nil {
		t.Fatalf("did not observe a committed %s event", event)
	}
	return result
}

func receiptCancelAfterCommit(t *testing.T, repo *store.SQLiteStore, eventType string) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == eventType {
			cancel()
		}
	})
	return ctx
}

func callMCPReceipt(t *testing.T, ctx context.Context, handler http.Handler, token, key, name string, args map[string]any) map[string]any {
	t.Helper()
	if key != "" {
		next := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("Idempotency-Key", key)
			next.ServeHTTP(w, r)
		})
	}
	return receiptRequest[map[string]any](t, ctx, handler, http.MethodPost, "/mcp", "", token,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}, http.StatusOK)
}

func mcpSuccessfulReceipt(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	result, _ := response["result"].(map[string]any)
	content, _ := result["structuredContent"].(map[string]any)
	if result["isError"] != false || content == nil {
		t.Fatalf("expected a successful tool receipt: %v", response)
	}
	return content
}

func TestMCPWriteReceiptsAfterCommit(t *testing.T) {
	t.Run("project links", func(t *testing.T) {
		f := newMCPContractFixture(t)
		name := "Project receipt with link"
		before := len(f.repository.Bootstrap().Projects)
		receipt := mcpReceiptAfterCommit(t, f, "save_project", "project.resource_created", map[string]any{
			"name": name, "setTeams": []string{f.data.Teams[0].ID}, "links": []map[string]string{{"url": "https://example.test/plan", "title": "Plan"}},
		})
		var project domain.Project
		if err := jsonClone(receipt, &project); err != nil {
			t.Fatal(err)
		}
		projects := f.repository.Bootstrap().Projects
		index := slices.IndexFunc(projects, func(item domain.Project) bool { return item.ID == project.ID })
		if len(projects) != before+1 || index < 0 || len(project.Resources) != 1 || len(projects[index].Resources) != 1 || project.Resources[0].ID != projects[index].Resources[0].ID || !project.UpdatedAt.Equal(projects[index].UpdatedAt) {
			t.Fatal("project and link receipt do not match a single persisted create")
		}
	})
	t.Run("issue links, relations and estimate", func(t *testing.T) {
		f := newMCPContractFixture(t)
		before := len(f.repository.Bootstrap().Issues)
		receipt := mcpReceiptAfterCommit(t, f, "save_issue", "issue.relation_added", map[string]any{
			"team": f.data.Issues[0].Team.ID, "title": "Issue receipt with extras", "estimate": 3,
			"links": []map[string]string{{"url": "https://example.test/issue", "title": "Issue link"}}, "relatedTo": []string{f.data.Issues[0].ID},
		})
		var issue domain.Issue
		if err := jsonClone(receipt, &issue); err != nil {
			t.Fatal(err)
		}
		stored, err := f.repository.IssueRecord(t.Context(), f.data.Workspace.URLKey, issue.ID)
		if err != nil || len(f.repository.Bootstrap().Issues) != before+1 || len(stored.Attachments) != 1 || len(stored.Relations) != 1 || len(issue.Attachments) != 1 || len(issue.Relations) != 1 || issue.Attachments[0].ID != stored.Attachments[0].ID || issue.Relations[0].ID != stored.Relations[0].ID || !reflect.DeepEqual(issue.Estimate, stored.Estimate) || issue.Version != stored.Version || !issue.UpdatedAt.Equal(stored.UpdatedAt) {
			t.Fatalf("issue receipt differs from the committed issue: version %d/%d, updated at %s/%s, error %v", issue.Version, stored.Version, issue.UpdatedAt, stored.UpdatedAt, err)
		}
	})
	t.Run("document create", func(t *testing.T) {
		f := newMCPContractFixture(t)
		before := len(f.repository.Bootstrap().Documents)
		receipt := mcpReceiptAfterCommit(t, f, "save_document", "document.created", map[string]any{"title": "Committed document", "project": f.data.Projects[0].ID})
		document, found := f.document(t, receipt["id"].(string))
		if !found || document.Title != receipt["title"] || len(f.repository.Bootstrap().Documents) != before+1 {
			t.Fatal("document receipt does not match a single persisted create")
		}
	})
	t.Run("triage", func(t *testing.T) {
		f := newMCPContractFixture(t)
		mcpObject(t, f, "save_team", map[string]any{"id": "TST", "triageEnabled": true})
		issue := mcpObject(t, f, "save_issue", map[string]any{"team": "TST", "title": "Snooze receipt", "state": "Backlog"})
		receipt := mcpReceiptAfterCommit(t, f, "triage_issue", "issue.updated", map[string]any{"id": issue["id"], "action": "snooze", "snoozedUntil": "P1W"})
		stored, err := f.repository.IssueRecord(t.Context(), f.data.Workspace.URLKey, issue["id"].(string))
		if err != nil || stored.SnoozedUntil == nil || receipt["snoozedUntil"] != stored.SnoozedUntil.Format(time.RFC3339Nano) {
			t.Fatalf("snooze receipt differs from stored issue: %v", err)
		}
	})
	t.Run("team membership", func(t *testing.T) {
		f := newMCPContractFixture(t)
		seedMCPMembers(t, f, [][2]string{{"Receipt teammate", "teammate@example.test"}})
		team := mcpObject(t, f, "save_team", map[string]any{
			"name": "Receipt team", "key": "RCT", "members": []string{"teammate@example.test"},
		})["id"].(string)
		receipt := mcpReceiptAfterCommit(t, f, "save_team", "team.updated", map[string]any{
			"id": team, "name": "Renamed team", "members": []string{"me"},
		})
		member, found, err := f.repository.TeamMembership(t.Context(), f.data.Workspace.ID, team, f.data.Viewer.ID)
		added, _ := receipt["addedMembers"].([]any)
		if err != nil || !found || member.Role != "owner" || receipt["name"] != "Renamed team" || len(added) != 0 {
			t.Fatalf("team receipt changed its existing owner: %v", err)
		}
		if receipt["memberCount"] != float64(2) {
			t.Fatalf("team receipt lost the existing member: %v", receipt["memberCount"])
		}
		receipt = mcpReceiptAfterCommit(t, f, "save_team", "team.updated", map[string]any{"id": team, "name": "Another name"})
		if receipt["memberCount"] != float64(2) {
			t.Fatalf("metadata-only receipt lost the team roster: %v", receipt["memberCount"])
		}
	})
}

func TestMCPTrashReceiptAfterCommit(t *testing.T) {
	for _, kind := range []string{"document", "project", "initiative", "customer_request"} {
		t.Run(kind, func(t *testing.T) {
			f := newMCPContractFixture(t)
			var item map[string]any
			switch kind {
			case "document":
				item = mcpObject(t, f, "save_document", map[string]any{"title": "Document to trash"})
			case "project":
				item = mcpObject(t, f, "save_project", map[string]any{"name": "Project to trash", "setTeams": []string{f.data.Teams[0].ID}})
			case "initiative":
				item = mcpObject(t, f, "save_initiative", map[string]any{"name": "Initiative to trash"})
			case "customer_request":
				customer := mcpObject(t, f, "save_customer", map[string]any{"name": "Customer with a request"})
				item = mcpObject(t, f, "save_customer_request", map[string]any{"customer": customer["id"], "issue": f.data.Issues[0].ID, "body": "Request to trash"})
			}
			receipt := mcpReceiptAfterCommit(t, f, "delete_"+kind, kind+".deleted", map[string]any{"id": item["id"]})
			trash := f.repository.Bootstrap().Trash
			count := 0
			for _, entry := range trash {
				if entry.ResourceType == kind && entry.ResourceID == receipt["id"] {
					count++
					if receipt["restorableUntil"] != entry.ExpiresAt.Format(time.RFC3339Nano) {
						t.Fatal("receipt did not retain the stored expiry")
					}
				}
			}
			if receipt["deleted"] != true || count != 1 {
				t.Fatalf("expected one trash entry, found %d", count)
			}
		})
	}
}

func TestAgentRunMCPReplaysReceiptAfterCommitCancellation(t *testing.T) {
	f := newMCPContractFixture(t)
	f.service.agent.Enabled, f.service.agent.ToolsEnabled, f.service.agent.WriteTools = true, true, true
	f.service.agent.WorkerSecret = testWorkerSecret
	handler := newHandler(f.service)
	run, token := startWorkerTestRun(t, f.service, handler, store.AgentRunInput{WorkspaceKey: f.data.Workspace.URLKey, SessionID: "receipt-test-chat", Kind: store.AgentRunKindChat}, agentRunPrincipal{Mode: agentRunModeUser, UserID: f.data.Viewer.ID})
	key := run.ID + ":receipt"
	args := map[string]any{"title": "Document with a replayable receipt"}
	before := len(f.repository.Bootstrap().Documents)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var entered atomic.Bool
	f.repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type != "document.created" || !entered.CompareAndSwap(false, true) {
			return
		}
		// A competing request reaches the server before the first receipt is stored.
		competing := callMCPReceipt(t, t.Context(), handler, token, key, "save_document", args)
		result, _ := competing["result"].(map[string]any)
		if result["isError"] != true || !strings.Contains(string(mustJSON(t, result)), "call is running") {
			t.Error("competing request did not respect the in-progress claim")
		}
		cancel()
	})
	first := mcpSuccessfulReceipt(t, callMCPReceipt(t, ctx, handler, token, key, "save_document", args))
	if ctx.Err() == nil {
		t.Fatal("did not cancel after the document commit")
	}
	second := mcpSuccessfulReceipt(t, callMCPReceipt(t, t.Context(), handler, token, key, "save_document", args))
	if first["id"] == "" || !reflect.DeepEqual(first, second) || len(f.repository.Bootstrap().Documents) != before+1 {
		t.Fatal("the retry failed to replay the one committed receipt")
	}
}

func TestMCPArchiveReceiptAfterCommit(t *testing.T) {
	f, token, _, identifier := mcpSessionFixture(t)
	handler := newHandler(f.service)
	ctx := receiptCancelAfterCommit(t, f.repository, "agent_task.updated")
	args := map[string]any{"id": "mention_member"}
	archived := mcpSuccessfulReceipt(t, callMCPReceipt(t, ctx, handler, token, "", "archive_agent_session", args))
	session := archived["session"].(map[string]any)
	if ctx.Err() == nil || session["issueIdentifier"] != identifier || archived["alreadyArchived"] != false {
		t.Fatal("archive receipt lost the authorized issue or commit outcome")
	}
	replay := mcpSuccessfulReceipt(t, callMCPReceipt(t, t.Context(), handler, token, "", "archive_agent_session", args))
	if replay["alreadyArchived"] != true {
		t.Fatal("archive replay changed the session again")
	}
}

func TestIssuePatchReceiptAfterCommit(t *testing.T) {
	f := newMCPContractFixture(t)
	issue := f.data.Issues[0]
	key := f.addMCPKey(t, "issue-patch-receipt", f.data.Viewer.ID, []string{"read", "write"}, []string{issue.Team.ID})
	label := f.data.Labels[0]
	handler := newHandler(f.service)
	ctx := receiptCancelAfterCommit(t, f.repository, "issue.updated")
	updated := receiptRequest[domain.Issue](t, ctx, handler, http.MethodPatch, "/api/issue-records/"+issue.ID,
		f.data.Workspace.URLKey, key, map[string]any{"title": "Changed issue", "labelIds": []string{label.ID}}, http.StatusOK)
	stored, err := f.repository.IssueRecord(t.Context(), f.data.Workspace.URLKey, issue.ID)
	if ctx.Err() == nil || err != nil || updated.ID != stored.ID || updated.Title != "Changed issue" || updated.Version != stored.Version || len(updated.Labels) != 1 || updated.Labels[0].ID != label.ID {
		t.Fatalf("incomplete issue receipt after commit: %v", err)
	}
}

func issueLabelReceiptFixture(t *testing.T) (*mcpContractFixture, string, string) {
	t.Helper()
	f := newMCPContractFixture(t)
	issue := f.data.Issues[0]
	key := f.addMCPKey(t, "issue-label-receipt", f.data.Viewer.ID, []string{"read", "write"}, []string{issue.Team.ID})
	immediateIssueMail(t, f.service, f.data.Workspace.URLKey, issue.Creator)
	// With a dispatch in progress the scheduler records the next workspace synchronously.
	f.service.mailer = &smtpMailer{}
	f.service.notificationEmailPending.Store(true)
	for _, label := range f.data.Labels {
		if labelScopeIsWorkspace(label.Scope) && labelAvailableForResource(&f.data, label, "issue") && !slices.Contains(issueLabelIDs(issue.Labels), label.ID) {
			return f, key, label.ID
		}
	}
	t.Fatal("missing unused workspace label")
	return nil, "", ""
}

func TestIssueLabelReceiptAfterCommit(t *testing.T) {
	f, key, label := issueLabelReceiptFixture(t)
	issue, workspace := f.data.Issues[0], f.data.Workspace.URLKey
	handler := newHandler(f.service)
	ctx := receiptCancelAfterCommit(t, f.repository, "issue.updated")
	updated := receiptRequest[domain.Issue](t, ctx, handler, http.MethodPatch, "/api/issue-records/"+issue.ID,
		workspace, key, map[string][]string{"addedLabelIds": {label}}, http.StatusOK)
	stored, err := f.repository.IssueRecord(t.Context(), workspace, issue.ID)
	if ctx.Err() == nil || err != nil || stored.ID != issue.ID || stored.Version <= issue.Version || !slices.Contains(issueLabelIDs(stored.Labels), label) ||
		updated.ID != stored.ID || updated.Version != stored.Version || !sameStringSet(issueLabelIDs(updated.Labels), issueLabelIDs(stored.Labels)) {
		t.Fatalf("incomplete label receipt after commit: %v", err)
	}
	if !slices.Equal(f.service.notificationEmailQueue, []string{workspace}) {
		t.Fatal("expected immediate email dispatch after cancellation")
	}
}

func TestIssueLabelReceiptProjectionFailure(t *testing.T) {
	f, key, label := issueLabelReceiptFixture(t)
	issue, workspace := f.data.Issues[0], f.data.Workspace.URLKey
	handler := newHandler(f.service)
	var committed atomic.Bool
	f.repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "issue.updated" && event.AggregateID == issue.ID {
			if err := f.repository.CloseDatabasePoolForTesting(); err != nil {
				t.Error(err)
			}
			committed.Store(true)
		}
	})
	body := mustJSON(t, map[string][]string{"addedLabelIds": {label}})
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/api/issue-records/"+issue.ID, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", workspace)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	var reply map[string]any
	if !committed.Load() || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" ||
		json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply["code"] != "write_unconfirmed" || strings.Contains(w.Body.String(), label) {
		t.Fatalf("expected an unconfirmed receipt without label data, got %d %s", w.Code, w.Body.String())
	}
	if !slices.Equal(f.service.notificationEmailQueue, []string{workspace}) {
		t.Fatal("expected immediate email dispatch despite projection failure")
	}
}

func TestIssueLabelBatchReceiptAfterCommit(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 4)[2:]
	f.editBaseline = func(data *domain.Bootstrap) { data.Webhooks = nil }
	s := f.reset(t, "warm")
	s.mailer = &smtpMailer{}
	s.notificationEmailPending.Store(true)
	ctx := receiptCancelAfterCommit(t, s.store, "issue.batch_updated")
	const label = "triage-l-public"
	w := f.batchRequest(ctx, s, f.data.Viewer, nil, ids, map[string]any{"addedLabelIds": []string{label}}, nil, false)
	checkBatchLabels(t, w, map[string][]string{ids[0]: {label}, ids[1]: {label}}, 2)
	if ctx.Err() == nil || !slices.Equal(s.notificationEmailQueue, []string{f.data.Workspace.URLKey}) {
		t.Fatal("expected cancellation and queued mail for committed batch")
	}
}

func TestMemberHandleReceiptAfterCommit(t *testing.T) {
	f := newSCIMFixture(t)
	created := f.call(t, http.MethodPost, "/scim/v2/test-workspace/Users", map[string]any{
		"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:User"}, "userName": "receipt@example.test", "externalId": "receipt-member", "active": true,
	}, http.StatusCreated)
	id := created["id"].(string)
	commits := 0
	f.repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "workspace_member.username_updated" && event.AggregateID == id {
			commits++
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = store.WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "FROM workspace_memberships m JOIN auth_users u") && strings.Contains(query, "ORDER BY lower(u.display_name)") {
			cancel()
		}
	})
	path := "/api/workspaces/test-workspace/members/" + id
	patch := map[string]string{"username": "new-handle"}
	member := receiptRequest[domain.WorkspaceMember](t, ctx, f.handler, http.MethodPatch, path, "", "", patch, http.StatusOK)
	replayed := receiptRequest[domain.WorkspaceMember](t, ctx, f.handler, http.MethodPatch, path, "", "", patch, http.StatusOK)
	read, found, err := f.repository.BeginAccountCollectionRead(t.Context(), "test-workspace", id, false)
	if err != nil || !found {
		t.Fatalf("read stored account settings: found=%v err=%v", found, err)
	}
	defer read.Close()
	var raw bytes.Buffer
	if err := f.repository.StreamCanonicalMetadataRecord(t.Context(), "test-workspace", store.RecordKey{Kind: "userSettings", ID: id}, &raw); err != nil {
		t.Fatalf("read canonical member settings: %v", err)
	}
	var stored domain.UserSettings
	if err := json.Unmarshal(raw.Bytes(), &stored); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil || commits != 1 || !reflect.DeepEqual(member, replayed) || member.User.ID != id || member.User.Username != "new-handle" || read.Settings.Username != member.User.Username || stored.Username != member.User.Username {
		t.Fatalf("member receipt = %q/%q after %d commits, want %q/new-handle; stored handle = %q, request err = %v", member.User.ID, member.User.Username, commits, id, read.Settings.Username, ctx.Err())
	}
}

func TestDocumentLifecycleReceiptsSkipHistoryReadback(t *testing.T) {
	for _, action := range []string{"revision", "trash", "draft"} {
		t.Run(action, func(t *testing.T) {
			repo, handler := newDocumentLifecycleServer(t)
			const workspace = "test-workspace"
			doc := requestJSON[domain.Document](t, handler, http.MethodPost, "/api/documents", map[string]string{"title": "History receipt", "content": "Current body"}, http.StatusCreated)
			oldBody := strings.Repeat("offloaded old revision body ", 5000)
			oldID := doc.ID + "-old"
			err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.receipt_history", doc.ID, nil, func(data *domain.Bootstrap) error {
				stored, err := documentByID(data, doc.ID)
				if err != nil {
					return err
				}
				stored.Revisions = []domain.DocumentRevision{
					{ID: doc.ID + "-selected", DocumentID: doc.ID, Content: "Selected revision", Title: "Selected title", Author: data.Viewer, CreatedAt: doc.CreatedAt},
					{ID: oldID, DocumentID: doc.ID, Content: oldBody, Title: "Old revision", Author: data.Viewer, CreatedAt: doc.CreatedAt.Add(-time.Hour)},
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			path := "/api/documents/" + doc.ID
			var endpoint, event, wantBody string
			switch action {
			case "revision":
				endpoint, event, wantBody = path+"/restore/"+doc.ID+"-selected", "document.revision_restored", "Selected revision"
			case "trash":
				requestJSON[any](t, handler, http.MethodDelete, path, nil, http.StatusNoContent)
				endpoint, event, wantBody = path+"/restore", "document.restored", doc.Content
			case "draft":
				draft := requestJSON[domain.DocumentContentDraft](t, handler, http.MethodPost, path+"/drafts", map[string]string{"content": "Published draft"}, http.StatusCreated)
				endpoint, event, wantBody = path+"/drafts/"+draft.ID+"/publish", "document.draft_published", draft.Content
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			commits, reads := 0, 0
			repo.SetRealtimeSink(func(_ string, published domain.RealtimeEvent) {
				if published.Type == event {
					commits++
				}
			})
			ctx = store.WithSQLStatementObserver(ctx, func(query string) {
				if commits > 0 && strings.HasPrefix(query, "SELECT") && strings.Contains(query, "FROM metadata_blobs") {
					reads++
					cancel()
				}
			})
			saved := receiptRequest[domain.Document](t, ctx, handler, http.MethodPost, endpoint, workspace, "", nil, http.StatusOK)
			if commits != 1 || reads != 0 || saved.ID != doc.ID || saved.Content != wantBody || saved.Version != doc.Version+1 {
				t.Fatalf("document receipt after %d commits and %d history reads has version %d", commits, reads, saved.Version)
			}
			index := slices.IndexFunc(saved.Revisions, func(revision domain.DocumentRevision) bool { return revision.ID == oldID })
			if index < 0 || saved.Revisions[index].Content != "" {
				t.Fatal("receipt should retain the old revision entry without loading its body")
			}
			history := documentHistory(t, handler, doc.ID)
			index = slices.IndexFunc(history, func(revision domain.DocumentRevision) bool { return revision.ID == oldID })
			if index < 0 || history[index].Content != oldBody {
				t.Fatal("the history endpoint lost the old revision body")
			}
		})
	}
}

func TestTeamDefaultFavoritesReceiptSkipsReadback(t *testing.T) {
	f := newMCPContractFixture(t)
	f.service.authDisabled = true
	handler := newHandler(f.service)
	team := f.data.Teams[0].ID
	body := map[string]any{"items": []map[string]string{{"resourceType": "team", "resourceId": team}}}
	var before []domain.TeamDefaultFavorite
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		reads := 0
		ctx = store.WithSQLStatementObserver(ctx, func(query string) {
			if strings.Contains(query, "FROM team_default_favorites WHERE workspace_key=? AND team_id=?") && strings.HasPrefix(query, "SELECT") {
				reads++
				if reads > 1 {
					cancel()
				}
			}
		})
		result := receiptRequest[struct {
			Items []domain.TeamDefaultFavorite `json:"items"`
		}](t, ctx, handler, http.MethodPut, "/api/teams/"+team+"/default-favorites", f.data.Workspace.URLKey, "", body, http.StatusOK)
		cancel()
		if reads != 1 || len(result.Items) != 1 || before != nil && !reflect.DeepEqual(result.Items, before) {
			t.Fatalf("favorite receipt read back or changed on replay: %d reads", reads)
		}
		before = result.Items
	}
}

func TestProjectArchiveReceiptDoesNotWaitForSuggestionCleanup(t *testing.T) {
	f := newMCPContractFixture(t)
	project := mcpObject(t, f, "save_project", map[string]any{"name": "Project with suggestions", "setTeams": []string{f.data.Teams[0].ID}})["id"].(string)
	workspace, issueID := f.data.Workspace.URLKey, f.data.Issues[0].ID
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.receipt_suggestion", issueID, nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		data.IssueSuggestions = append(data.IssueSuggestions,
			domain.IssueSuggestion{ID: "receipt-suggestion", IssueID: issueID, Type: "project", SuggestedProjectID: project, State: "pending", CreatedAt: now},
			// Represent a suggestion generated after an archive was reversed.
			domain.IssueSuggestion{ID: "newer-suggestion", IssueID: issueID, Type: "project", SuggestedProjectID: project, State: "pending", CreatedAt: now.Add(time.Hour)},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.service.authDisabled = true
	handler := newHandler(f.service)
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var prunes atomic.Int32
	f.repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "issue.suggestions_pruned" && prunes.Add(1) == 1 {
			close(started)
			<-release
		}
	})
	f.service.goWorker(func(ctx context.Context) {
		f.service.runPostCommitWork(ctx, f.service.runPostCommitJob)
	})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/api/projects/"+project, bytes.NewBufferString(`{"archived":true}`))
	request.Header.Set("X-Workspace-Key", workspace)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(response, request)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("project archive did not prune its suggestion")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("project archive waited for suggestion cleanup")
	}
	var saved domain.Project
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &saved) != nil || saved.ID != project || saved.ArchivedAt == nil || prunes.Load() != 1 {
		t.Fatal("project archive did not return its written record")
	}
	suggestions := f.repository.Bootstrap().IssueSuggestions
	if slices.ContainsFunc(suggestions, func(item domain.IssueSuggestion) bool { return item.ID == "receipt-suggestion" }) ||
		!slices.ContainsFunc(suggestions, func(item domain.IssueSuggestion) bool { return item.ID == "newer-suggestion" }) {
		t.Fatal("project archive did not prune only suggestions from before the archive")
	}
}

func TestChatSettingsReceiptAfterCommit(t *testing.T) {
	s, handler := chatTestServer(t)
	mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			return chatTestResponse(200, `{"code":0,"tenant_access_token":"fixture-token","expire":3600}`), nil
		case "/open-apis/bot/v3/info/":
			return chatTestResponse(200, `{"code":0,"bot":{"open_id":"ou_bot","app_name":"Receipt bot"}}`), nil
		case "/open-apis/tenant/v2/tenant/query":
			return chatTestResponse(200, `{"code":0,"data":{"tenant":{"tenant_key":"fixture-tenant","name":"Fixture"}}}`), nil
		default:
			return chatTestResponse(404, `{"code":404}`), nil
		}
	})
	path := "/api/integrations/feishu/chat"
	var connectionID string
	for _, method := range []string{http.MethodPut, http.MethodPut, http.MethodPost} {
		ctx := receiptCancelAfterCommit(t, s.store, "integration.updated")
		var input any
		endpoint := path
		if method == http.MethodPut {
			input = map[string]string{"appId": "fixture-app", "appSecret": "fixture-secret", "encryptKey": "fixture-encryption", "verificationToken": "fixture-verification"}
		} else {
			endpoint += "/test"
		}
		result := receiptRequest[struct {
			Connection            domain.IntegrationConnection `json:"connection"`
			CredentialsConfigured bool                         `json:"credentialsConfigured"`
		}](t, ctx, handler, method, endpoint+"?workspace=test-workspace", "", "", input, http.StatusOK)
		if ctx.Err() == nil || !result.CredentialsConfigured || result.Connection.ID == "" || connectionID != "" && connectionID != result.Connection.ID {
			t.Fatal("chat response lost the committed connection or created a duplicate")
		}
		connectionID = result.Connection.ID
	}
}

func TestNotificationRetryReceiptDoesNotWaitForMail(t *testing.T) {
	f := newMCPContractFixture(t)
	f.service.authDisabled = true
	workspace, viewer := f.data.Workspace.URLKey, f.data.Viewer
	now := time.Now().UTC()
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.receipt_delivery", "receipt-mail", nil, func(data *domain.Bootstrap) error {
		data.Notifications = append(data.Notifications, domain.Notification{ID: "receipt-notification", RecipientID: viewer.ID, Type: "integration", Title: "Delivery receipt", Actor: viewer, CreatedAt: now, UpdatedAt: now})
		data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "receipt-mail", NotificationID: "receipt-notification", RecipientID: viewer.ID, Channel: "email", Status: "failed", CreatedAt: now, UpdatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	var sends atomic.Int32
	f.service.mailer = &smtpMailer{from: "sender@example.test", appURL: "https://example.test", transport: func(string, []string, []byte) error {
		if sends.Add(1) == 1 {
			started <- struct{}{}
		}
		<-release
		return nil
	}}
	handler := newHandler(f.service)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/notification-deliveries/receipt-mail/retry", nil)
	r.Header.Set("X-Workspace-Key", workspace)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(w, r)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("queued email did not reach the sender")
	}
	select {
	case <-done:
		if w.Code != http.StatusOK || sends.Load() != 1 {
			t.Fatalf("retry receipt status %d with %d email attempts", w.Code, sends.Load())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("retry receipt waited for the email sender")
	}
}
