package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Workflow administration is intentionally admin-only. The actual route gates
// all M principals; only authorized admins enter the issue-retry primitive.
// Due-only scheduler claiming already has large workflow actions's separate exact proof.
func TestWorkflowPermissionAndOutputMatrix(t *testing.T) {
	f := notificationsSetup(t)
	repo, workspace := f.repository, f.data.Workspace.URLKey
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	foreign := resourceAccessScaleFixture(t, repo)
	prefix := idgen.New("sw322-")
	priorRunID := prefix + "prior"
	f.reader.repo, f.reader.key, f.reader.workspaceID = repo, workspace, f.data.Workspace.ID
	metadata, found := repo.WorkspaceMetadata(workspace)
	if !found {
		t.Fatal("owned M workspace missing")
	}
	private, inherited := "", ""
	for _, project := range metadata.Projects {
		if project.ID == "m2-unrelated" && len(project.TeamIDs) == 1 {
			private = project.TeamIDs[0]
		}
	}
	for team, settings := range metadata.TeamSettings {
		if settings.ParentTeamID == private {
			inherited = team
		}
	}
	if private == "" || inherited == "" {
		t.Fatal("existing private/inherited M teams missing")
	}
	privateAdmin := authClient(t)
	authRequest[domain.AuthSession](t, privateAdmin, http.MethodPost, f.host.URL+"/api/auth/login",
		map[string]string{"email": f.principals[1].user.Email, "password": "p03-fixture-password"}, "", http.StatusOK)
	child := authRequest[domain.Issue](t, privateAdmin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]any{"title": "SW322 inherited retry", "teamId": inherited}, workspace, http.StatusCreated)
	baseline, found := repo.BootstrapFor(workspace)
	if !found {
		t.Fatal("owned complete workflow baseline missing")
	}
	privateIssue := domain.Issue{}
	for _, issue := range baseline.Issues {
		if issue.Team.ID == private && slices.ContainsFunc(issue.Permissions, func(permission domain.IssuePermission) bool {
			return permission.SubjectType == "user" && permission.SubjectID == f.principals[3].user.ID && permission.Role == "viewer"
		}) {
			privateIssue = issue
		}
	}
	if privateIssue.ID == "" || child.ID == "" {
		t.Fatal("private explicit-grant and inherited issue controls missing")
	}
	saved, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{}
	for _, principal := range f.principals {
		_, token, err := repo.Login(t.Context(), principal.user.Email, "p03-fixture-password")
		if err != nil {
			t.Fatal(err)
		}
		tokens[principal.user.ID] = token
	}
	type workflowCase struct {
		name, issueID    string
		foreign, escaped bool
	}
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	// The real retry endpoint does not require the scheduler's due check.
	// Keep this stored retry out of the fixture server's background tick.
	future := time.Now().UTC().Add(24 * time.Hour)
	reset := func(t *testing.T, cell workflowCase, workflowID string) {
		t.Helper()
		repo.SetWebhookSink(nil)
		repo.SetRealtimeSink(nil)
		err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw322_fixture", "", nil, func(data *domain.Bootstrap) error {
			var original domain.Bootstrap
			if err := json.Unmarshal(saved, &original); err != nil {
				return err
			}
			*data = original
			actions := []domain.WorkflowAction{{Type: "notify", Config: map[string]string{"recipientId": f.principals[2].user.ID}}}
			if cell.issueID != "" {
				// Only the member of the issue's team hears about it.
				actions = append([]domain.WorkflowAction{{Type: "setIssuePriority", Config: map[string]string{"priority": "1"}}}, actions...)
				actions = append(actions, domain.WorkflowAction{Type: "notify", Config: map[string]string{"recipientId": f.principals[4].user.ID}})
				for index := range data.Issues {
					if data.Issues[index].ID == cell.issueID {
						data.Issues[index].Priority, data.Issues[index].PriorityLabel = 4, priorityLabel(4)
					}
				}
			}
			data.WorkflowDefinitions = []domain.WorkflowDefinition{{
				ID: workflowID, Name: "SW322 exact workflow", Trigger: "manual", Enabled: true,
				MaxAttempts: 8, CreatorID: baseline.Viewer.ID, CreatedAt: stamp, UpdatedAt: stamp, Actions: actions,
			}}
			data.WorkflowRuns = []domain.WorkflowRun{}
			if cell.issueID != "" {
				data.WorkflowRuns = []domain.WorkflowRun{{
					ID: priorRunID, WorkflowID: workflowID, ResourceType: "issue", ResourceID: cell.issueID,
					Status: "failed", Attempt: 3, NextRetryAt: &future, ScheduledAt: stamp, StartedAt: stamp,
				}}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	pairs, successes, refusals := 0, 0, 0
	f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
		role, status, err := repo.WorkspaceRole(t.Context(), f.data.Workspace.ID, user.ID)
		if err != nil || status != "active" {
			t.Fatal("M principal lost its active membership", err, role, status)
		}
		admin := workspaceAdminRole(role)
		cells := []workflowCase{{name: "actual-manual-route"}, {name: "escaped-manual-route", escaped: true}, {name: "foreign-workspace", foreign: true}}
		if admin {
			cells = append(cells,
				workflowCase{name: "authorized-private-issue-retry", issueID: privateIssue.ID},
				workflowCase{name: "authorized-inherited-issue-retry", issueID: child.ID})
		}
		for _, cell := range cells {
			t.Run(cell.name, func(t *testing.T) {
				workflowID := prefix + "workflow"
				if cell.escaped {
					workflowID += "/escaped"
				}
				var expected any
				warmSQL := 0
				for _, mode := range workflowClosePhases {
					reset(t, cell, workflowID)
					if mode == "sql-reloaded" {
						metadataReloadSourceReloadSource(t, f.reader, repo)
					}
					service := &server{store: repo, realtime: newRealtimeHub()}
					before := discussionWriteSql(t, f)
					beforeMetadata := workflowWriteMetadata(t, f.reader)
					head, err := repo.RecordJournalHead(t.Context(), f.data.Workspace.ID)
					if err != nil {
						t.Fatal(err)
					}
					decodes := repo.WorkspaceMetadataDecodes()
					foreignReader := &scaleDatabase{config: f.reader.config, key: foreign.data.Workspace.URLKey, reader: f.reader.reader}
					var beforeForeign any
					if cell.foreign {
						beforeForeign = workflowWriteMetadata(t, foreignReader)
					}
					prior, err := repo.Events(t.Context(), workflowID)
					if err != nil {
						t.Fatal(err)
					}
					priorIDs := map[string]bool{}
					for _, event := range prior {
						priorIDs[event.ID] = true
					}
					got := discussionWriteOutcome{}
					var run domain.WorkflowRun
					allowed := false
					statements, peakWork := 0, 0
					started := time.Now().UTC()
					func() {
						request := f.literalRequest(user, key, nil)
						request.Method, request.URL.Path = http.MethodPost, "/api/workflows/"+workflowID+"/run"
						request.URL.RawPath = "/api/workflows/" + url.PathEscape(workflowID) + "/run"
						request.SetPathValue("id", workflowID)
						request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tokens[user.ID]})
						if cell.foreign {
							request.Header.Set("X-Workspace-Key", foreign.data.Workspace.URLKey)
						}
						request, release := beginRequestResourceReads(request)
						defer release()
						request = request.WithContext(store.WithSQLStatementObserver(request.Context(), func(string) {
							statements++
							peakWork = max(peakWork, repo.MetadataWorkUsedForTesting())
						}))
						repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
							got.Webhooks = append(got.Webhooks, discussionRoutesEnvelope(t, event))
						})
						repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
							got.Realtime = append(got.Realtime, discussionRoutesEnvelope(t, event))
						})
						defer repo.SetWebhookSink(nil)
						defer repo.SetRealtimeSink(nil)
						recorder := httptest.NewRecorder()
						writer := &responseWriter{ResponseRecorder: recorder, t: t, source: repo, requireHeld: admin && !cell.foreign}
						allowed = service.authorizeWorkspaceRequest(writer, request, user)
						if allowed {
							if cell.issueID == "" {
								service.runWorkflowDefinition(writer, request)
							} else {
								// The same authorized primitive called by retryWorkflowRun.
								run, err = service.executeWorkflow(request.Context(), workspace, workflowID, "retry", "issue", cell.issueID)
								respondMutation(writer, err, http.StatusAccepted, run)
							}
						}
						got.Code, got.Header = recorder.Code, recorder.Header().Clone()
						got.Response = append(json.RawMessage(nil), recorder.Body.Bytes()...)
						if allowed && json.Unmarshal(got.Response, &run) != nil {
							t.Fatal("successful workflow response is not its complete run", string(got.Response))
						}
					}()
					finished := time.Now().UTC()
					required := admin && !cell.foreign
					if allowed != required || required && (got.Code != http.StatusAccepted || run.Status != "succeeded") || !required && got.Code != http.StatusForbidden {
						t.Fatalf("required workflow permission/success refused: mode=%s required=%t allowed=%t status=%d run=%q body=%s", mode, required, allowed, got.Code, run.Status, got.Response)
					}
					if required {
						successes++
					} else {
						refusals++
					}
					if repo.MetadataWorkUsedForTesting() != 0 || repo.WorkspaceMetadataDecodes() != decodes {
						t.Fatal("workflow output leaked work or hydrated full metadata", repo.MetadataWorkUsedForTesting(), repo.WorkspaceMetadataDecodes())
					}
					if after, err := repo.RecordJournalHead(t.Context(), f.data.Workspace.ID); err != nil || (after != head) != required {
						t.Fatalf("journal advanced inconsistently with workflow authority: %q to %q, authorized=%t, error=%v", head, after, required, err)
					}
					got.Rows = discussionWriteSql(t, f)
					afterMetadata := workflowWriteMetadata(t, f.reader)
					events, err := repo.Events(t.Context(), workflowID)
					if err != nil {
						t.Fatal(err)
					}
					for _, event := range events {
						if !priorIDs[event.ID] {
							got.Events = append(got.Events, event)
						}
					}
					if required {
						wantAttempt := 1
						if cell.issueID != "" {
							wantAttempt = 4
							issue, err := repo.IssueRecord(t.Context(), workspace, cell.issueID)
							if err != nil || issue.Priority != 1 {
								t.Fatal("authorized workflow lost its actual private/inherited issue action", err, issue.Priority)
							}
						}
						if run.Attempt != wantAttempt || len(got.Events) != 1 || len(got.Webhooks) == 0 || len(got.Realtime) == 0 {
							t.Fatal("successful workflow lost its atomic run/publication effects", run.Attempt, wantAttempt, len(got.Events), len(got.Webhooks), len(got.Realtime))
						}
						recipient := f.principals[2].user.ID
						if cell.issueID != "" {
							recipient = f.principals[4].user.ID
						}
						notices := 0
						for _, record := range got.Rows.Content {
							if record.Kind != "notification" {
								continue
							}
							var notice domain.Notification
							if err := json.Unmarshal(record.Data, &notice); err != nil {
								t.Fatal(err)
							}
							if notice.SourceType != "workflow" || notice.SourceID != workflowID {
								continue
							}
							notices++
							if notice.RecipientID != recipient || notice.Actor.ID != user.ID || notice.IssueID != cell.issueID {
								t.Fatal("workflow notice lost its recipient/private reference/actual actor", notice.RecipientID, notice.Actor.ID, notice.IssueID)
							}
						}
						if notices != 1 {
							t.Fatal("successful workflow did not persist exactly one complete notice", notices)
						}
					} else if !reflect.DeepEqual(before, got.Rows) || !reflect.DeepEqual(beforeMetadata, afterMetadata) ||
						len(got.Events) != 0 || len(got.Webhooks) != 0 || len(got.Realtime) != 0 {
						t.Fatal("forbidden workflow changed business rows or publication effects")
					}
					if cell.foreign && !reflect.DeepEqual(beforeForeign, workflowWriteMetadata(t, foreignReader)) {
						t.Fatal("cross-workspace refusal changed the foreign tenant")
					}
					got.Response, err = json.Marshal(map[string]any{"response": json.RawMessage(got.Response), "metadata": afterMetadata})
					if err != nil {
						t.Fatal(err)
					}
					normalized := workflowWriteNormalize(t, discussionWriteNormalized(t, got, before, started, finished), run.ID, started, finished)
					if mode == "warm" {
						expected, warmSQL = normalized, statements
					} else {
						pairs++
						if !reflect.DeepEqual(expected, normalized) {
							t.Fatalf("workflow M output/rows/actors/effects differ: mode=%s case=%s", mode, cell.name)
						}
						t.Logf("workflow M case=%s mode=%s SQL warm/reloaded=%d/%d peak-work=%d", cell.name, mode, warmSQL, statements, peakWork)
					}
				}
			})
		}
	})
	if pairs != 76 || successes != 64 || refusals != 88 {
		t.Fatal("workflow M table lost required permission/output cells", pairs, successes, refusals)
	}
	t.Logf("workflow M pairs=%d required-successes=%d exact-refusals=%d; five principals/four credentials, warm and real SQL reload", pairs, successes, refusals)
}
