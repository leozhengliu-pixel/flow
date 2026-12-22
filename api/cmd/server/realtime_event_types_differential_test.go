package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// collectPublishedEventTypes scans all non-test server and store Go sources so
// any new event type added to the codebase fails TestRealtimeAllEventTypesDifferential
// until it is classified and differentially verified.
func collectPublishedEventTypes(t *testing.T) []string {
	t.Helper()
	literal := regexp.MustCompile(`(?:Mutate(?:Workspace|WorkspaceScoped|WorkspaceWithAggregate|LabelDeletion|NotificationDelivery|WithAggregate)?\([^"\n]*|(?:Realtime|Domain)Event\{[^}\n]*Type:\s*|publish(?:WorkspaceEvent|LoopRunEvent|CodingSessionUpdate|Realtime)\([^"\n]*|eventType\s*:?=\s*)"([a-z_]+\.[a-z_.]+)"`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	stores, err := filepath.Glob("../../internal/store/*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{
		"connected":                  true,
		store.NotificationStateEvent: true,
	}
	for _, file := range append(files, stores...) {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range literal.FindAllStringSubmatch(string(raw), -1) {
			if strings.HasPrefix(match[1], "test.") {
				continue
			}
			seen[match[1]] = true
		}
	}
	result := make([]string, 0, len(seen))
	for kind := range seen {
		result = append(result, kind)
	}
	slices.Sort(result)
	if len(result) < 300 {
		t.Fatalf("event type scan found only %d types; scanner is broken", len(result))
	}
	return result
}

func projectLiveRealtimeForTest(s *server, r *http.Request, event domain.RealtimeEvent) (domain.RealtimeEvent, bool, bool, error) {
	if frame, handled, err := s.sharedLiveEventFrameTraced(r, event, nil); handled {
		defer frame.Close()
		if err != nil || !frame.Visible() {
			return event, false, false, err
		}
		projected, convErr := frame.Event()
		return projected, convErr == nil, frame.noCursor, convErr
	}
	return s.liveDedicatedEvent(r, event)
}

func TestRealtimeAllEventTypesDifferential(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	wsID := f.data.Workspace.ID
	pubTeam := f.data.Teams[0].ID
	prvTeam := idgen.New("rt_prv_")

	memberClient, memberUser := resourceAccessScaleJoin(t, f, "Member Insider", idgen.New("rt-member-")+"@example.test", "member", pubTeam)
	_ = memberClient
	outsiderClient, outsiderUser := resourceAccessScaleJoin(t, f, "Member Outsider", idgen.New("rt-outsider-")+"@example.test", "member", pubTeam)
	_ = outsiderClient
	guestClient, guestUser := resourceAccessScaleJoin(t, f, "Guest Viewer", idgen.New("rt-guest-")+"@example.test", "guest", pubTeam)
	_ = guestClient

	appInst, err := repo.InstallApplication(store.ContextWithActor(t.Context(), f.data.Viewer), ws, domain.ApplicationInstallation{
		ClientID: idgen.New("rt-app-"), Name: "Realtime App", Active: true, InstalledBy: f.data.Viewer.ID,
		Scopes: []string{"read", "write", "app:assignable"}, TeamIDs: []string{pubTeam},
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	var (
		appKey, limitedKey domain.APIKey
		appUser            domain.User
		openIssue          domain.Issue
		privateIssue       domain.Issue
	)
	const (
		docID        = "rt_doc_prv"
		projID       = "rt_proj_prv"
		initID       = "rt_init_prv"
		viewID       = "rt_view_prv"
		labelID      = "rt_label_prv"
		labelGroupID = "rt_lgrp_prv"
		stateID      = "rt_state_prv"
		issueTmplID  = "rt_itmpl_prv"
		docTmplID    = "rt_dtmpl_prv"
		projTmplID   = "rt_ptmpl_prv"
		pipelineID   = "rt_pipe_prv"
		slaID        = "rt_sla_prv"
		triageRuleID = "rt_trule_prv"
		triageRespID = "rt_tresp_prv"
		intakeID     = "rt_intake_prv"
		reviewID     = "rt_review_prv"
		loopID       = "rt_loop_prv"
		custReqID    = "rt_creq_prv"
		notifID      = "rt_notif_member"
	)

	now := time.Now().UTC().Truncate(time.Second)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.rt_diff_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: prvTeam, Key: "RTP", Name: "Private Team", Private: true})
		data.TeamSettings[prvTeam] = domain.TeamSettings{TeamID: prvTeam, Access: "private"}
		data.Projects = append(data.Projects, domain.Project{
			ID: projID, Name: "Private Project", SlugID: "rt-proj-prv", TeamIDs: []string{prvTeam}, Creator: &data.Viewer, CreatedAt: now, UpdatedAt: now,
		})
		data.Initiatives = append(data.Initiatives, domain.Initiative{
			ID: initID, Name: "Private Initiative", LeadTeamID: prvTeam, ProjectIDs: []string{projID}, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now,
		})
		data.Documents = append(data.Documents, domain.Document{
			ID: docID, SlugID: "rt-doc-prv", Title: "Private Doc", TeamIDs: []string{prvTeam}, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now,
		})
		data.SavedViews = append(data.SavedViews, domain.SavedView{ID: viewID, Name: "Private View", Scope: "team", TeamID: prvTeam, OwnerID: memberUser.ID})
		data.Labels = append(data.Labels, domain.IssueLabel{ID: labelID, Name: "Private Label", Scope: prvTeam})
		data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: labelGroupID, Name: "Private Group", Scope: prvTeam})
		data.States = append(data.States, domain.WorkflowState{ID: stateID, Name: "Private State", Type: "started", TeamID: prvTeam})
		data.IssueTemplates = append(data.IssueTemplates, domain.IssueTemplate{ID: issueTmplID, Name: "Private Issue Tmpl", TeamID: prvTeam})
		data.DocumentTemplates = append(data.DocumentTemplates, domain.DocumentTemplate{ID: docTmplID, Name: "Private Doc Tmpl", TeamID: prvTeam})
		data.ProjectTemplates = append(data.ProjectTemplates, domain.ProjectTemplate{ID: projTmplID, Name: "Private Proj Tmpl", TeamIDs: []string{prvTeam}})
		data.ReleasePipelines = append(data.ReleasePipelines, domain.ReleasePipeline{ID: pipelineID, Name: "Private Pipe", TeamIDs: []string{prvTeam}})
		data.SLARules = append(data.SLARules, domain.SLARule{ID: slaID, Name: "Private SLA", TeamIDs: []string{prvTeam}})
		data.TriageRoutingRules = append(data.TriageRoutingRules, domain.TriageRoutingRule{ID: triageRuleID, TeamID: prvTeam})
		data.TriageResponsibilities = append(data.TriageResponsibilities, domain.TriageResponsibility{ID: triageRespID, TeamID: prvTeam})
		data.EmailIntakeAddresses = append(data.EmailIntakeAddresses, domain.EmailIntakeAddress{ID: intakeID, TeamID: prvTeam})
		data.Loops = append(data.Loops, domain.Loop{ID: loopID, Name: "Private Loop", TeamID: prvTeam})
		data.CustomerRequests = append(data.CustomerRequests, domain.CustomerRequest{ID: custReqID, ProjectID: projID})
		data.Notifications = append(data.Notifications, domain.Notification{
			ID: notifID, RecipientID: memberUser.ID, Type: "issue_comment", Title: "Ping", CreatedAt: now,
		})

		for _, u := range data.Users {
			if u.ID == appInst.UserID {
				appUser = u
				break
			}
		}
		if appUser.ID == "" {
			appUser = domain.User{ID: appInst.UserID, Name: "Realtime App", Active: true, App: true}
		}
		appKey = domain.APIKey{
			ID: idgen.New("rt-appkey-"), Name: "App Key", SecretHash: secretHash("rt-appkey-secret"),
			CreatorID: appInst.UserID, SubjectUserID: appInst.UserID,
			Actor: "app", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{pubTeam}, OAuthClientID: appInst.ClientID,
		}
		limitedKey = domain.APIKey{
			ID: idgen.New("rt-limkey-"), Name: "Limited Key", SecretHash: secretHash("rt-limkey-secret"),
			CreatorID: data.Viewer.ID,
			Scopes:    []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{pubTeam},
		}
		data.APIKeys = append(data.APIKeys, appKey, limitedKey)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetTeamMembership(t.Context(), wsID, prvTeam, f.data.Viewer.ID, "owner", true); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetTeamMembership(t.Context(), wsID, prvTeam, memberUser.ID, "member", true); err != nil {
		t.Fatal(err)
	}

	openIssue = authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Public Issue", "teamId": pubTeam}, ws, http.StatusCreated)
	privateIssue = authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Private Issue", "teamId": prvTeam}, ws, http.StatusCreated)

	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.rt_diff_review", "", nil, func(data *domain.Bootstrap) error {
		data.Reviews = append(data.Reviews, domain.CodeReview{ID: reviewID, IssueIDs: []string{privateIssue.ID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	agentTask := domain.AgentTask{
		ID: idgen.New("atask_"), WorkspaceKey: ws, ResourceType: "issue", ResourceID: openIssue.ID, IssueID: openIssue.ID,
		TeamID: pubTeam, AppUserID: appInst.UserID, CreatorID: memberUser.ID, Status: "active", CreatedAt: now, UpdatedAt: now,
	}
	codingSession, _, err := repo.CreateCodingSession(t.Context(), domain.CodingSession{
		ID: idgen.New("csess_"), WorkspaceKey: ws, IssueID: openIssue.ID, AgentSessionID: agentTask.ID,
		CreatorID: memberUser.ID, Source: "issue", Phase: "running", State: "active", CreatedAt: now, UpdatedAt: now,
	}, agentTask, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}

	type viewerSpec struct {
		name string
		req  *http.Request
	}
	makeReq := func(user domain.User, key *domain.APIKey) *http.Request {
		r := scaleRequest(ws, user)
		if key != nil {
			r = r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, *key))
		}
		r, release := beginRequestResourceReads(r)
		t.Cleanup(release)
		return r
	}
	viewers := []viewerSpec{
		{"admin", makeReq(f.data.Viewer, nil)},
		{"member", makeReq(memberUser, nil)},
		{"guest", makeReq(guestUser, nil)},
		{"member-outsider", makeReq(outsiderUser, nil)},
		{"app-key", makeReq(appUser, &appKey)},
		{"team-limited-key", makeReq(f.data.Viewer, &limitedKey)},
	}

	buildEvent := func(index int, kind string) (domain.RealtimeEvent, bool) {
		ev := domain.RealtimeEvent{
			ID:        fmt.Sprintf("diff_evt_%04d", index),
			Type:      kind,
			ActorID:   memberUser.ID,
			Seq:       int64(index + 1),
			CreatedAt: now,
			Payload:   json.RawMessage(`{"name":"test"}`),
		}
		switch {
		case domain.RoutineCredentialEvent(kind):
			ev.AggregateID = limitedKey.ID
			return ev, true
		case kind == "connected":
			ev.Seq = 0
			ev.Payload = json.RawMessage(`{"presence":[]}`)
			return ev, true
		case kind == "workspace.resync_required":
			ev.Seq = 0
			ev.AggregateID = ""
			ev.ActorID = ""
			ev.Payload = nil
			return ev, true
		case kind == "presence.updated":
			ev.Seq = 0
			ev.Payload, _ = json.Marshal(map[string]any{"presence": []domain.Presence{
				{ClientID: "c-open", User: f.data.Viewer, IssueID: openIssue.ID},
				{ClientID: "c-prv", User: f.data.Viewer, DocumentID: docID},
			}})
			return ev, true
		case kind == "workspace_preferences.updated":
			ev.Seq = 0
			return ev, true
		case strings.HasPrefix(kind, "loop_run."):
			ev.Seq = 0
			ev.AggregateID = loopID
			return ev, true
		case kind == "agent_task.replied":
			ev.AggregateID = openIssue.ID
			return ev, true
		case kind == "agent_task.updated":
			ev.Seq = 0
			ev.AggregateID = openIssue.ID
			ev.Payload, _ = json.Marshal(map[string]string{"taskId": agentTask.ID})
			return ev, true
		case strings.HasPrefix(kind, "coding_session."), kind == "coding.approval_requested":
			ev.Seq = 0
			ev.AggregateID = codingSession.ID
			return ev, true
		case kind == "notification.desktop_acknowledged":
			ev.AggregateID = memberUser.ID
			return ev, true
		case kind == "notification.delivery_retried":
			ev.AggregateID = notifID
			return ev, true
		case strings.HasPrefix(kind, "notification."):
			ev.AggregateID = notifID
			return ev, true
		case strings.HasPrefix(kind, "favorite."), strings.HasPrefix(kind, "favorite_folder."),
			strings.HasPrefix(kind, "subscription."), strings.HasPrefix(kind, "notifications."),
			strings.HasPrefix(kind, "draft."), strings.HasPrefix(kind, "drafts."),
			strings.HasPrefix(kind, "ai."):
			ev.AggregateID = "personal_1"
			return ev, true
		case kind == "issue.deleted":
			ev.AggregateID = privateIssue.ID
			ev.Payload, _ = json.Marshal(map[string]any{"issueAccess": []deletedIssueAccess{
				{ID: openIssue.ID, TeamID: pubTeam},
				{ID: privateIssue.ID, TeamID: prvTeam},
			}})
			return ev, true
		case kind == "issue.batch_updated":
			ev.Payload, _ = json.Marshal(map[string]any{"issueIds": []string{openIssue.ID, privateIssue.ID}})
			return ev, true
		case strings.HasPrefix(kind, "issue."), strings.HasPrefix(kind, "comment."), strings.HasPrefix(kind, "attachment."):
			ev.AggregateID = privateIssue.ID
			return ev, true
		case kind == "document.draft_published":
			ev.AggregateID = "draft_1"
			ev.Payload, _ = json.Marshal(map[string]string{"documentId": docID})
			return ev, true
		case strings.HasPrefix(kind, "document."):
			ev.AggregateID = docID
			return ev, true
		case strings.HasPrefix(kind, "project."), strings.HasPrefix(kind, "project_update."):
			ev.AggregateID = projID
			return ev, true
		case strings.HasPrefix(kind, "initiative."), strings.HasPrefix(kind, "initiative_update."):
			ev.AggregateID = initID
			return ev, true
		}

		// Every remaining event type MUST have an explicit rule in realtimeRules.
		rule, known := realtimeRuleFor(kind)
		if !known {
			return ev, false
		}
		if rule.teamAggregate {
			ev.AggregateID = prvTeam
		} else if len(rule.fields) > 0 {
			switch rule.fields[0] {
			case "savedViews":
				ev.AggregateID = viewID
			case "labels":
				ev.AggregateID = labelID
			case "labelGroups":
				ev.AggregateID = labelGroupID
			case "states":
				ev.AggregateID = stateID
			case "issueTemplates":
				ev.AggregateID = issueTmplID
			case "documentTemplates":
				ev.AggregateID = docTmplID
			case "projectTemplates":
				ev.AggregateID = projTmplID
			case "releasePipelines":
				ev.AggregateID = pipelineID
			case "slaRules":
				ev.AggregateID = slaID
			case "triageRoutingRules":
				ev.AggregateID = triageRuleID
			case "triageResponsibilities":
				ev.AggregateID = triageRespID
			case "emailIntakeAddresses":
				ev.AggregateID = intakeID
			case "reviews":
				ev.AggregateID = reviewID
			case "loops":
				ev.AggregateID = loopID
			case "customerRequests":
				ev.AggregateID = custReqID
			default:
				ev.AggregateID = "rec_1"
			}
		} else if rule.audience == realtimeSubject {
			ev.AggregateID = memberUser.ID
		} else {
			ev.AggregateID = "agg_1"
		}
		return ev, true
	}

	collected := collectPublishedEventTypes(t)
	for i, kind := range collected {
		event, classified := buildEvent(i, kind)
		if !classified {
			t.Fatalf("event type %q is published in code but unclassified in realtimeRules/live path", kind)
		}
		for _, v := range viewers {
			oldEv, oldVis, oldErr := f.service.legacyPagedRealtimeEvent(v.req, event)
			newEv, newVis, _, newErr := projectLiveRealtimeForTest(f.service, v.req, event)
			if (oldErr != nil) != (newErr != nil) || oldVis != newVis {
				t.Fatalf("event=%s viewer=%s mismatch: old=(vis=%v err=%v) new=(vis=%v err=%v)",
					kind, v.name, oldVis, oldErr, newVis, newErr)
			}
			if !oldVis {
				continue
			}
			var wantJSON, gotJSON any
			if err := json.Unmarshal(mustJSON(t, oldEv), &wantJSON); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(mustJSON(t, newEv), &gotJSON); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(wantJSON, gotJSON) {
				t.Fatalf("event=%s viewer=%s payload differs:\nold=%s\nnew=%s",
					kind, v.name, mustJSON(t, oldEv), mustJSON(t, newEv))
			}
		}
	}

	// Unknown event types MUST emit a live-validated workspace.resync_required
	// marker (with noCursor=true), NEVER disappear silently.
	for _, unknown := range []domain.RealtimeEvent{
		{ID: "unk_shared", Type: "unclassified_feature.changed", AggregateID: "x", Seq: 999, CreatedAt: now},
		{ID: "unk_dedicated", Type: "agent_task.unclassified_subtype", AggregateID: "x", CreatedAt: now},
	} {
		for _, v := range viewers {
			got, visible, noCursor, err := projectLiveRealtimeForTest(f.service, v.req, unknown)
			if err != nil || !visible || got.Type != "workspace.resync_required" || !noCursor {
				t.Fatalf("unknown event=%s viewer=%s: got=(type=%q vis=%v noCursor=%v err=%v), want workspace.resync_required with noCursor=true",
					unknown.Type, v.name, got.Type, visible, noCursor, err)
			}
		}
	}
}
