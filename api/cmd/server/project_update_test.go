package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// scaleProjectUpdateServe runs PATCH /api/projects/{id} as the server
// does: the COLD route mux (the route's own temperature), the real session or
// API-key authentication and workspace authorization, then the handler.
func scaleProjectUpdateServe(f policyDifferentialFixture, source *store.SQLiteStore, token string, user domain.User, key *domain.APIKey, ref string, body any) *httptest.ResponseRecorder {
	service := &server{store: source, realtime: newRealtimeHub(), uploadPath: f.testingT.TempDir()}
	defer func() {
		// Archiving can start detached suggestion cleanup. Stop it before
		// measuring the work held after this request.
		if service.background != nil {
			<-service.background.stop()
		}
	}()
	return scaleProjectUpdateRequest(f, service, token, user, key, ref, body)
}

func scaleProjectUpdateRequest(f policyDifferentialFixture, service *server, token string, user domain.User, key *domain.APIKey, ref string, body any) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/projects/{id}", service.updatePortfolioProject)
	w := httptest.NewRecorder()
	raw, _ := json.Marshal(body)
	if key == nil {
		r := httptest.NewRequest(http.MethodPatch, "/api/projects/"+ref, bytes.NewReader(raw))
		r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		r, closeOutput := beginRequestResourceReads(r)
		defer closeOutput()
		service.withColdMetadataRouteMux(mux, service.authenticate(mux)).ServeHTTP(w, r)
		return w
	}
	r := f.literalRequest(user, key, body)
	r.Method, r.URL.Path = http.MethodPatch, "/api/projects/"+ref
	r, closeOutput := beginRequestResourceReads(r)
	defer closeOutput()
	service.withColdMetadataRouteMux(mux, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if service.authorizeWorkspaceRequest(w, r, user) {
			mux.ServeHTTP(w, r)
		}
	})).ServeHTTP(w, r)
	return w
}

// scaleProjectUpdateNormalize replaces the values a write generates (IDs
// it creates and clocks inside [started, finished]) with stable names, in a
// sorted walk, so the warm and reloaded outcomes compare exactly.
func scaleProjectUpdateNormalize(t *testing.T, value any, existing map[string]bool, started, finished time.Time) any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatal(err)
	}
	generated := map[string]string{}
	var walk func(any) any
	walk = func(value any) any {
		switch value := value.(type) {
		case string:
			if replacement, found := generated[value]; found {
				return replacement
			}
			for _, prefix := range []string{"evt_", "audit_", "project_description_revision_", "project_relation_", "notification_", "delivery_"} {
				if strings.HasPrefix(value, prefix) && !existing[value] {
					generated[value] = fmt.Sprintf("<generated:%s%d>", prefix, len(generated))
					return generated[value]
				}
			}
			// A clock the fixture does not hold was set by this run (its
			// reset or its write): both answers name it alike.
			if clock, err := time.Parse(time.RFC3339Nano, value); err == nil && !existing[value] && !clock.Before(started) && !clock.After(finished.Add(time.Second)) {
				return "<clock>"
			}
			// Raw JSON carried as a string (event payloads in envelopes).
			if len(value) > 1 && (value[0] == '{' || value[0] == '[') {
				var nested any
				nestedDecoder := json.NewDecoder(strings.NewReader(value))
				nestedDecoder.UseNumber()
				if nestedDecoder.Decode(&nested) == nil {
					return walk(nested)
				}
			}
		case map[string]any:
			keys := make([]string, 0, len(value))
			for key := range value {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				if key == "requestId" || key == "seq" || key == "hash" || key == "prevHash" {
					delete(value, key)
					continue
				}
				value[key] = walk(value[key])
			}
		case []any:
			for index := range value {
				value[index] = walk(value[index])
			}
		}
		return value
	}
	return walk(decoded)
}

// scaleProjectUpdateEmptyAsNull: an installed field compares nil and
// empty lists as one value. A legacy copy keeps the nil lists the write left
// and a published image the empty lists the load normalization gives them;
// both decode to the same records.
func scaleProjectUpdateEmptyAsNull(t *testing.T, fields map[string]json.RawMessage) map[string]any {
	t.Helper()
	var walk func(any) any
	walk = func(value any) any {
		switch value := value.(type) {
		case []any:
			if len(value) == 0 {
				return nil
			}
			for index := range value {
				value[index] = walk(value[index])
			}
		case map[string]any:
			for key, child := range value {
				value[key] = walk(child)
			}
		}
		return value
	}
	result := map[string]any{}
	for name, raw := range fields {
		var decoded any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&decoded); err != nil {
			t.Fatal(err)
		}
		result[name] = walk(decoded)
	}
	return result
}

func scaleProjectUpdateInstalled(t *testing.T, repo *store.SQLiteStore, workspace string) map[string]json.RawMessage {
	t.Helper()
	names := []string{"projects", "projectRelations", "projectUpdates", "documents"}
	result := map[string]json.RawMessage{}
	if repo.BoundedMetadataEnabled() {
		read, found, err := repo.BeginInstalledMetadataRead(t.Context(), workspace)
		if err != nil || !found {
			t.Fatal("installed project image missing", err)
		}
		defer read.Close()
		for _, name := range names {
			var output strings.Builder
			if err := read.StreamFieldJSON(t.Context(), name, &output); err != nil {
				t.Fatal(err)
			}
			result[name] = json.RawMessage(output.String())
		}
		var projects []domain.Project
		if err := json.Unmarshal(result["projects"], &projects); err != nil {
			t.Fatal(err)
		}
		// The installed logical source still serves storage writers. Compare
		// its header projection and verify the stored history separately.
		for i := range projects {
			store.OmitProjectProgress(&projects[i])
		}
		projectHeaders, err := json.Marshal(projects)
		if err != nil {
			t.Fatal(err)
		}
		result["projects"] = projectHeaders
		return result
	}
	data, found := repo.WorkspaceMetadataFields(workspace, names...)
	if !found {
		t.Fatal("legacy project image missing")
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		result[name] = fields[name]
	}
	return result
}

var zzRows map[string]string

func scaleProjectUpdateRows(t *testing.T, reader *scaleDatabase, workspace string) [][]any {
	t.Helper()
	rows := reader.query(t, `SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('projects','projectRelations','projectUpdates','documents','users','issueSuggestions') ORDER BY field,record_key`, workspace)
	defer rows.Close()
	result := [][]any{}
	for rows.Next() {
		var field, key string
		var order int64
		var raw []byte
		if err := rows.Scan(&field, &key, &order, &raw); err != nil {
			t.Fatal(err)
		}
		result = append(result, []any{field, key, order, json.RawMessage(raw)})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

// PATCH /api/projects/{id} preserves its outcomes and canonical rows after
// reload, including validation failures, permissions and publications.
func TestScaleProjectUpdateOutcomes(t *testing.T) {
	testStarted := time.Now().UTC()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := setupPolicyDifferential(t, repo)
	workspace, prefix := f.data.Workspace.URLKey, idgen.New("projupd-")
	reader := &scaleDatabase{config: config, key: workspace, workspaceID: f.data.Workspace.ID}
	t.Cleanup(func() {
		if reader.reader != nil {
			_ = reader.reader.Close()
		}
	})
	sqlFixture := notificationsFixture{reader: reader}
	sqlFixture.data.Workspace.URLKey = workspace
	projectID, dependencyID, otherID, privateID := prefix+"project", prefix+"dependency", prefix+"other", prefix+"private"
	inlineID := prefix + strings.Repeat("x", 192)
	attachedID := prefix + "attached"
	started, labelID, groupA, groupB := prefix+"started", prefix+"label", prefix+"group-a", prefix+"group-b"
	initiativeID, formerID := prefix+"initiative", f.principals[2].user.ID
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Project update suggestion", "teamId": f.public}, workspace, http.StatusCreated)
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	privateTeam := ""
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.project_update_seed", "", nil, func(data *domain.Bootstrap) error {
		for _, team := range data.Teams {
			if team.Private && strings.HasPrefix(team.ID, "m2-private-") {
				privateTeam = team.ID
			}
		}
		status := domain.ProjectStatus{ID: prefix + "backlog", Name: "Backlog", Color: "#999999", Type: "backlog"}
		data.ProjectStatuses = append(data.ProjectStatuses, status, domain.ProjectStatus{ID: started, Name: "Started", Color: "#00aa00", Type: "started"})
		data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: prefix + "group", Name: "Project group", ResourceType: "project"})
		data.Labels = append(data.Labels,
			domain.IssueLabel{ID: labelID, Name: "Project label", ResourceType: "project"},
			domain.IssueLabel{ID: groupA, Name: "Group A", ResourceType: "project", GroupID: prefix + "group"},
			domain.IssueLabel{ID: groupB, Name: "Group B", ResourceType: "project", GroupID: prefix + "group"},
			domain.IssueLabel{ID: prefix + "issue-label", Name: "Issue label"},
		)
		lead := data.Viewer
		data.Projects = append(data.Projects,
			domain.Project{ID: projectID, Name: "Project", SlugID: "project-0123456789ab", Icon: "Project", Color: "#5e6ad2",
				Summary: "before", Description: "Before description", Status: status, Priority: 2, PriorityLabel: "High", Health: "onTrack",
				Lead: &lead, MemberIDs: []string{data.Viewer.ID}, TeamIDs: []string{f.public}, LabelIDs: []string{}, DependencyIDs: []string{dependencyID},
				Initiatives: []string{}, Customers: []string{}, TargetDate: optionalString("2026-12-01"), TargetDateResolution: "month",
				Resources:            []domain.ProjectResource{{ID: prefix + "resource", Title: "Kept resource", URL: "https://example.test", PinnedTeamIDs: []string{}}},
				Milestones:           []domain.ProjectMilestone{{ID: prefix + "milestone", ProjectID: projectID, Name: "Kept milestone"}},
				DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: prefix + "revision", ProjectID: projectID, Description: "Older", Author: data.Viewer, CreatedAt: clock}},
				UpdateCadence:        "weekly", CreatedAt: clock, UpdatedAt: clock},
			domain.Project{ID: dependencyID, Name: "Dependency", TeamIDs: []string{f.public}, Status: status, CreatedAt: clock, UpdatedAt: clock},
			domain.Project{ID: otherID, Name: "Other", TeamIDs: []string{f.public}, Status: status, Description: strings.Repeat("other body ", 4000), CreatedAt: clock, UpdatedAt: clock},
			domain.Project{ID: privateID, Name: "Private", TeamIDs: []string{privateTeam}, Status: status, CreatedAt: clock, UpdatedAt: clock},
		)
		data.Documents = append(data.Documents, domain.Document{
			ID: attachedID, Title: "Attached document", Content: "Keep the attached body", ProjectIDs: []string{projectID, otherID},
			InheritedTeamIDs: []string{f.public}, Creator: data.Viewer, CreatedAt: clock, UpdatedAt: clock,
		})
		data.ProjectRelations = append(data.ProjectRelations, domain.ProjectRelation{ID: prefix + "relation", ProjectID: projectID, RelatedProjectID: dependencyID, Type: "blocked_by", CreatedAt: clock, UpdatedAt: clock})
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: initiativeID, Name: "Initiative", Status: "active", CreatedAt: clock, UpdatedAt: clock})
		if data.ProjectUpdates == nil {
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		}
		due := clock.Add(24 * time.Hour)
		data.ProjectUpdates[projectID] = []domain.ProjectUpdate{{ID: prefix + "update", ProjectID: projectID, Body: "Update", Health: "onTrack", User: data.Viewer, DueAt: &due, Missing: true, CreatedAt: clock}}
		data.Notifications = append(data.Notifications, domain.Notification{ID: prefix + "reminder", RecipientID: data.Viewer.ID, Type: "projectUpdateReminder", SourceType: "project", SourceID: projectID, ProjectID: projectID, Actor: data.Viewer, Category: "reminders", CreatedAt: clock, UpdatedAt: clock})
		data.IssueSuggestions = append(data.IssueSuggestions, domain.IssueSuggestion{ID: prefix + "suggestion", IssueID: issue.ID, Type: "project", State: "active", StateChangedAt: clock, SuggestedProjectID: projectID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if privateTeam == "" {
		t.Fatal("private team fixture missing")
	}
	linked := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]any{"title": "Project progress", "teamId": f.public, "projectId": projectID}, workspace, http.StatusCreated)
	if linked.Project == nil || linked.Project.ID != projectID {
		t.Fatal("progress fixture did not attach the issue")
	}
	// The baseline is the loaded (normalized) fixture, so a warm copy and
	// a published image start from the same values.
	if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	baseline, found := repo.BootstrapFor(workspace)
	if !found {
		t.Fatal("project fixture missing")
	}
	saved, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	existing := map[string]bool{}
	var collect func(any)
	collect = func(value any) {
		switch value := value.(type) {
		case string:
			existing[value] = true
		case map[string]any:
			for _, child := range value {
				collect(child)
			}
		case []any:
			for _, child := range value {
				collect(child)
			}
		}
	}
	var savedValue any
	_ = json.Unmarshal(saved, &savedValue)
	collect(savedValue)
	tokens := map[string]string{}
	for _, principal := range f.principals {
		_, token, err := repo.Login(t.Context(), principal.user.Email, "p03-fixture-password")
		if err != nil {
			t.Fatal(err)
		}
		tokens[principal.user.ID] = token
	}
	schedule := map[string]any{"mode": "never", "frequencyDays": 7, "weekday": 1, "hour": 9, "timezone": "UTC"}
	type projectCase struct {
		name, ref string
		body      map[string]any
		code      int
	}
	cases := []projectCase{
		{"summary", projectID, map[string]any{"summary": "After"}, 200},
		{"name", projectID, map[string]any{"name": "  Renamed project  "}, 200},
		{"name-empty", projectID, map[string]any{"name": "  "}, 400},
		{"description", projectID, map[string]any{"description": "New description"}, 200},
		{"description-same", projectID, map[string]any{"description": "Before description", "summary": "With same description"}, 200},
		{"icon-color", projectID, map[string]any{"icon": "Rocket", "color": "#ff0000"}, 200},
		{"status", projectID, map[string]any{"statusId": started}, 200},
		{"status-invalid", projectID, map[string]any{"statusId": prefix + "no-status"}, 400},
		{"priority", projectID, map[string]any{"priority": 0}, 200},
		{"priority-invalid", projectID, map[string]any{"priority": 7}, 400},
		{"position", projectID, map[string]any{"position": 3.5}, 200},
		{"health", projectID, map[string]any{"health": "atRisk"}, 200},
		{"health-invalid", projectID, map[string]any{"health": "bad"}, 400},
		{"lead", projectID, map[string]any{"leadId": f.principals[1].user.ID}, 200},
		{"lead-clear", projectID, map[string]any{"leadId": ""}, 200},
		{"lead-invalid", projectID, map[string]any{"leadId": prefix + "nobody"}, 403},
		{"lead-former", projectID, map[string]any{"leadId": formerID}, 400},
		{"members", projectID, map[string]any{"memberIds": []string{f.data.Viewer.ID, f.principals[1].user.ID}}, 200},
		{"members-invalid", projectID, map[string]any{"memberIds": []string{prefix + "nobody"}}, 403},
		{"members-former", projectID, map[string]any{"memberIds": []string{formerID}}, 400},
		{"labels", projectID, map[string]any{"labelIds": []string{labelID, groupA}}, 200},
		{"labels-issue-label", projectID, map[string]any{"labelIds": []string{prefix + "issue-label"}}, 400},
		{"labels-same-group", projectID, map[string]any{"labelIds": []string{groupA, groupB}}, 400},
		{"dependencies", projectID, map[string]any{"dependencyIds": []string{otherID}}, 200},
		{"dependencies-same", projectID, map[string]any{"dependencyIds": []string{dependencyID}}, 200},
		{"dependency-self", projectID, map[string]any{"dependencyIds": []string{projectID}}, 400},
		{"dependency-missing", projectID, map[string]any{"dependencyIds": []string{prefix + "no-project"}}, 403},
		{"dependency-relations", projectID, map[string]any{"dependencyRelations": []map[string]string{{"projectId": otherID, "type": "blocks"}, {"projectId": dependencyID, "type": "blocked_by"}}}, 200},
		{"dependency-relations-conflict", projectID, map[string]any{"dependencyRelations": []map[string]string{{"projectId": otherID, "type": "blocks"}, {"projectId": otherID, "type": "blocked_by"}}}, 400},
		{"initiatives", projectID, map[string]any{"initiatives": []string{initiativeID, initiativeID}}, 200},
		{"initiatives-disabled", projectID, map[string]any{"initiatives": []string{initiativeID}}, 400},
		{"customers-unknown", projectID, map[string]any{"customers": []string{" acme ", "acme"}}, 403},
		{"target-date", projectID, map[string]any{"targetDate": "2027-01-01", "targetDateResolution": "quarter"}, 200},
		{"target-date-clear", projectID, map[string]any{"targetDate": ""}, 200},
		{"target-resolution-invalid", projectID, map[string]any{"targetDateResolution": "week"}, 400},
		{"start-resolution", projectID, map[string]any{"startDateResolution": "month"}, 200},
		{"slack", projectID, map[string]any{"slackChannelId": " C1 ", "slackChannelName": " general "}, 200},
		{"cadence", projectID, map[string]any{"updateCadence": "monthly"}, 200},
		{"cadence-invalid", projectID, map[string]any{"updateCadence": "daily"}, 400},
		{"unarchive", projectID, map[string]any{"archived": false}, 200},
		{"archived-false-noop", projectID, map[string]any{"archived": false}, 200},
		{"no-op", projectID, map[string]any{"summary": "before"}, 200},
		{"empty", projectID, map[string]any{}, 200},
		{"missing", prefix + "missing", map[string]any{"summary": "x"}, 403},
		{"slug-ref", "project-0123456789ab", map[string]any{"summary": "x"}, 404},
		{"many-fields", projectID, map[string]any{"name": "All", "summary": "s", "description": "d", "statusId": started, "priority": 1, "leadId": f.principals[1].user.ID, "targetDate": "2027-02-02", "labelIds": []string{labelID}}, http.StatusServiceUnavailable},
		{"archive", projectID, map[string]any{"archived": true}, 200},
		{"update-schedule-never", projectID, map[string]any{"updateSchedule": schedule}, 200},
		{"update-schedule-invalid", projectID, map[string]any{"updateSchedule": map[string]any{"mode": "sometimes"}}, 400},
		{"start-date", projectID, map[string]any{"startDate": "2026-01-05"}, 200},
		{"start-date-clear", projectID, map[string]any{"startDate": ""}, 200},
		{"teams-outside", projectID, map[string]any{"teamIds": []string{f.public, privateTeam}}, 403},
		{"summary-and-teams", projectID, map[string]any{"summary": "With teams", "teamIds": []string{f.public}}, 200},
		{"inline-reference", inlineID, map[string]any{"summary": "Imported record edit"}, 200},
	}
	formerSuspended := false
	run := func(t *testing.T, test projectCase, principal domain.User, credential *domain.APIKey) {
		t.Helper()
		var expected any
		for _, mode := range []string{"warm", "reloaded"} {
			repo.SetWebhookSink(nil)
			repo.SetRealtimeSink(nil)
			if formerSuspended {
				if err := repo.ResumeMember(t.Context(), f.data.Workspace.ID, formerID); err != nil {
					t.Fatal(err)
				}
				formerSuspended = false
			}
			err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.project_update_reset", "", nil, func(data *domain.Bootstrap) error {
				var restored domain.Bootstrap
				if err := json.Unmarshal(saved, &restored); err != nil {
					return err
				}
				*data = restored
				for index := range data.Projects {
					if data.Projects[index].ID != projectID {
						continue
					}
					switch test.name {
					case "unarchive":
						data.Projects[index].ArchivedAt = &clock
					case "start-date-clear":
						data.Projects[index].StartDate = optionalString("2026-01-05")
					}
				}
				if test.name == "initiatives-disabled" {
					if data.WorkspaceSettings.FeatureFlags == nil {
						data.WorkspaceSettings.FeatureFlags = map[string]bool{}
					}
					data.WorkspaceSettings.FeatureFlags["initiatives"] = false
				}
				if test.name == "inline-reference" {
					data.Projects = append(data.Projects, domain.Project{
						ID: inlineID, Name: "Legacy imported project", TeamIDs: []string{f.public}, CreatedAt: clock, UpdatedAt: clock,
					})
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(test.name, "-former") {
				if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, formerID); err != nil {
					t.Fatal(err)
				}
				formerSuspended = true
			}
			if mode == "reloaded" {
				if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
					t.Fatal(err)
				}
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			memberDirectories.Delete(fmt.Sprintf("%p:%s", repo, f.data.Workspace.ID))
			// The seeded issue reaches the project's progress in a queued job.
			drainPostCommitJobs(t, &server{store: repo})
			before := discussionWriteSql(t, sqlFixture)
			var canonicalBefore [][]any
			wantBudgetRefusal := test.name == "many-fields"
			if wantBudgetRefusal {
				canonicalBefore = scaleProjectUpdateRows(t, reader, workspace)
			}
			priorEvents, err := repo.Events(t.Context(), test.ref)
			if err != nil {
				t.Fatal(err)
			}
			eventIDs := map[string]bool{}
			for _, event := range priorEvents {
				eventIDs[event.ID] = true
			}
			priorAudits, err := repo.ListAuditEntries(t.Context(), f.data.Workspace.ID, store.AuditQuery{ResourceID: projectID})
			if err != nil {
				t.Fatal(err)
			}
			auditIDs := map[string]bool{}
			for _, audit := range priorAudits {
				auditIDs[audit.ID] = true
			}
			got := discussionWriteOutcome{}
			repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
				got.Webhooks = append(got.Webhooks, discussionRoutesEnvelope(t, event))
			})
			repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
				got.Realtime = append(got.Realtime, discussionRoutesEnvelope(t, event))
			})
			coldBefore := store.ColdSlotAcquisitionsForTesting()
			viewsBefore := store.ColdAccessorReadsForTesting()
			began := time.Now().UTC()
			service := &server{store: repo, realtime: newRealtimeHub(), uploadPath: t.TempDir()}
			restoreLimit := func() {}
			if wantBudgetRefusal {
				// Under the write lock the combined edit holds a 200 MiB policy
				// reservation and admits a few MiB more for its own reads.
				// 202 MiB has room for the reservation only. The refusal is
				// retryable contention, as when others use the rest.
				restoreLimit = repo.SetMetadataWorkLimitForTesting(236 << 20)
			}
			println("ZZ begin", test.name, mode)
			response := scaleProjectUpdateRequest(f, service, tokens[principal.ID], principal, credential, test.ref, test.body)
			println("ZZ end", test.name, mode, response.Code)
			restoreLimit()
			coldTaken := store.ColdSlotAcquisitionsForTesting() - coldBefore
			viewsTaken := store.ColdAccessorReadsForTesting() - viewsBefore
			if test.name == "archive" {
				// Compare persisted effects after the detached prune finishes.
				background := service.backgroundWork()
				waitForCondition(t, func() bool {
					background.mu.Lock()
					defer background.mu.Unlock()
					return background.running == 0
				})
			}
			finished := time.Now().UTC()
			repo.SetWebhookSink(nil)
			repo.SetRealtimeSink(nil)
			if repo.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("project edit left work admitted", repo.MetadataWorkUsedForTesting())
			}
			installed := scaleProjectUpdateInstalled(t, repo, workspace)
			got.Code, got.Header, got.Rows = response.Code, response.Header(), discussionWriteSql(t, sqlFixture)
			after, err := repo.Events(t.Context(), test.ref)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range after {
				if !eventIDs[event.ID] {
					got.Events = append(got.Events, event)
				}
			}
			audits, err := repo.ListAuditEntries(t.Context(), f.data.Workspace.ID, store.AuditQuery{ResourceID: projectID})
			if err != nil {
				t.Fatal(err)
			}
			newAudits := []domain.AuditLogEntry{}
			for _, audit := range audits {
				if !auditIDs[audit.ID] {
					newAudits = append(newAudits, audit)
				}
			}
			canonicalAfter := scaleProjectUpdateRows(t, reader, workspace)
			got.Response, err = json.Marshal(map[string]any{
				"response": json.RawMessage(response.Body.Bytes()), "installed": scaleProjectUpdateEmptyAsNull(t, installed), "audits": newAudits,
				"canonical": canonicalAfter,
			})
			if err != nil {
				t.Fatal(err)
			}
			normalized := scaleProjectUpdateNormalize(t, discussionWriteNormalized(t, got, before, began, finished), existing, testStarted, finished)
			{
				rows := map[string]string{}
				for _, item := range scaleProjectUpdateRows(t, reader, workspace) {
					rows[fmt.Sprint(item[0], "/", strings.TrimPrefix(item[1].(string), prefix), "/", item[2])] = string(item[3].(json.RawMessage))
				}
				if mode == "warm" {
					zzRows = rows
				} else {
					for key, row := range rows {
						if zz, ok := zzRows[key]; !ok {
							println("ZZ only reloaded", test.name, key, row[:min(300, len(row))])
						} else if zz != row {
							var left, right map[string]any
							_ = json.Unmarshal([]byte(zz), &left)
							_ = json.Unmarshal([]byte(row), &right)
							for name := range right {
								if !reflect.DeepEqual(left[name], right[name]) {
									l, _ := json.Marshal(left[name])
									r, _ := json.Marshal(right[name])
									println("ZZ row", test.name, key, name, string(l[:min(150, len(l))]), "=>", string(r[:min(150, len(r))]))
								}
							}
							for name := range left {
								if _, ok := right[name]; !ok {
									println("ZZ row lost", test.name, key, name)
								}
							}
						}
					}
					for key, row := range zzRows {
						if _, ok := rows[key]; !ok {
							println("ZZ only warm", test.name, key, row[:min(300, len(row))])
						}
					}
				}
			}
			if mode == "warm" {
				expected = normalized
			} else if !reflect.DeepEqual(expected, normalized) {
				t.Fatalf("project update differs: case=%s mode=%s principal=%s status=%d: %s", test.name, mode, principal.ID, response.Code, documentUpdateDiffPath(expected, normalized, ""))
			}
			if wantBudgetRefusal {
				// The reservation fits the lowered limit, not the work beside it.
				if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "workspace is busy loading") ||
					!reflect.DeepEqual(canonicalBefore, canonicalAfter) || !reflect.DeepEqual(before, got.Rows) ||
					len(got.Webhooks)+len(got.Realtime) != 0 {
					t.Fatalf("combined edit did not leave a retryable, unchanged workspace: %d %s", response.Code, response.Body.String())
				}
			} else if test.code != 0 && response.Code != test.code {
				t.Fatalf("project update case=%s mode=%s status=%d want %d: %s", test.name, mode, response.Code, test.code, response.Body.String())
			}
			if response.Code >= 300 || test.name == "no-op" || test.name == "empty" || test.name == "archived-false-noop" || test.name == "dependencies-same" {
				if len(got.Events) != 0 || len(newAudits) != 0 {
					t.Fatalf("a refused or unchanged project edit wrote: case=%s events=%d audits=%d", test.name, len(got.Events), len(newAudits))
				}
			} else if len(got.Events) != 1 || len(got.Realtime) == 0 {
				t.Fatalf("a project edit did not publish its one event: case=%s events=%d realtime=%d", test.name, len(got.Events), len(got.Realtime))
			}
			if coldTaken != 0 || viewsTaken != 0 {
				t.Fatalf("project edit used the COLD lane: case=%s acquisitions=%d views=%d", test.name, coldTaken, viewsTaken)
			}
			switch test.name {
			case "start-date", "start-date-clear":
				read, err := repo.BeginProjectProgressRead(t.Context(), workspace, principal.ID, credential, projectID, store.ProjectProgressWindow{Limit: store.ProjectProgressMaxPage})
				if err != nil {
					t.Fatal(err)
				}
				history := read.History.IssueCountHistory
				read.Close()
				if len(history) == 0 || history[len(history)-1].ScopeCount != 1 {
					t.Errorf("%s project history did not include the linked issue", mode)
				}
			case "lead", "members", "summary-and-teams":
				// The stored row leaves the count to its readers.
				var projects []domain.Project
				if err := json.Unmarshal(installed["projects"], &projects); err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(projects, func(project domain.Project) bool { return project.ID == projectID && project.IssueCount == 1 }) {
					t.Errorf("%s edit lost the project's issue count", mode)
				}
			case "move-to-private-team":
				var documents []domain.Document
				if err := json.Unmarshal(installed["documents"], &documents); err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(documents, func(doc domain.Document) bool {
					return doc.ID == attachedID && slices.Equal(doc.InheritedTeamIDs, []string{privateTeam, f.public}) && doc.Content == "Keep the attached body"
				}) {
					t.Fatal("project move did not update the linked document's inherited teams")
				}
			}
			t.Logf("project case=%s mode=%s status=%d cold=%d", test.name, mode, response.Code, coldTaken)
		}
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) { run(t, test, baseline.Viewer, nil) })
	}
	t.Run("move-to-private-team", func(t *testing.T) {
		run(t, projectCase{name: "move-to-private-team", ref: projectID, body: map[string]any{"teamIds": []string{privateTeam}}, code: 200}, f.principals[1].user, nil)
	})
	t.Run("permission-shared", func(t *testing.T) {
		f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
			run(t, projectCase{name: "permission-shared", ref: projectID, body: map[string]any{"summary": "Matrix edit"}}, user, key)
		})
	})
	t.Run("permission-private", func(t *testing.T) {
		f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
			run(t, projectCase{name: "permission-private", ref: privateID, body: map[string]any{"summary": "Private edit", "priority": 1}}, user, key)
		})
	})
	t.Run("permission-outsider", func(t *testing.T) {
		outsider := domain.User{ID: prefix + "outsider", Name: "Outsider", Email: prefix + "outsider@example.test", Active: true}
		for _, key := range []*domain.APIKey{{ID: "m2-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "all"}, {ID: "m2-read", Scopes: []string{"read"}, TeamRestriction: "all"}} {
			run(t, projectCase{name: "permission-outsider", ref: projectID, body: map[string]any{"summary": "Outsider edit"}}, outsider, key)
		}
	})
}
