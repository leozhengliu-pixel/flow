//go:build loadtest

package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const acceptanceWorkspace = "acceptance-history"
const acceptanceAlternate = "acceptance-switch"

func TestAcceptanceSeed(t *testing.T) {
	out := os.Getenv("ACCEPTANCE_SEED_DIR")
	if out == "" {
		t.Skip("run through scripts/acceptance/run.sh")
	}
	config := loadRigDatabaseConfig()
	if (config.Driver != "mysql" && config.Driver != "postgres") || config.URL == "" {
		t.Fatal("the acceptance seed requires a disposable server database")
	}
	config.FixtureProfile, config.FixturePassword = "", ""
	for _, flag := range []string{"FLOW_BOUNDED_METADATA", "FLOW_RECORD_JOURNAL", "FLOW_RECORD_HYDRATION", "FLOW_METADATA_CATALOG"} {
		t.Setenv(flag, "off")
	}
	t.Setenv("FLOW_AUTH_DISABLED", "false")
	ctx := t.Context()
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	service := &server{store: repo, uploadPath: t.TempDir()}
	service.workflowSchedulerStarted.Store(true)
	service.deliverySchedulerStarted.Store(true)
	service.loopReconcilerStarted.Store(true)
	host := httptest.NewServer(newHandler(service))
	defer host.Close()
	owner, admin := verifiedAuthClient(t, host.URL, "Acceptance Owner", "acceptance-owner@example.test")
	workspace := acceptanceWorkspace
	for _, item := range []struct{ key, name string }{{workspace, "Harbor Works"}, {acceptanceAlternate, "Field Office"}} {
		_, err := loadRigCall(ctx, owner, "POST", host.URL+"/api/workspaces", "", map[string]any{
			"name": item.name, "urlKey": item.key, "region": "us", "tutorial": false,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}

	teamCount, userCount, projectCount, issueCount := 20, 300, 2000, 40000
	documentCount, viewCount, initiativeCount, points, labelCount := 3000, 100, 100, 300, 80
	profile := os.Getenv("ACCEPTANCE_PROFILE")
	sampleDocument := 0
	switch profile {
	case "ci", "budget", "groups":
		teamCount, userCount, projectCount, issueCount = 3, 18, 24, 360
		documentCount, viewCount, initiativeCount, points, labelCount = 36, 8, 6, 30, 12
	case "authorization":
		issueCount, documentCount, viewCount, initiativeCount, points, labelCount = 360, 36, 8, 6, 30, 12
		sampleDocument = 1 // This fixture document has no links.
	}
	call := func(method, path string, input, result any) {
		t.Helper()
		if _, err := loadRigCall(ctx, owner, method, host.URL+path, workspace, input, result); err != nil {
			t.Fatal(err)
		}
	}
	fixture := loadRigFixture{Workspace: workspace, IssueCount: issueCount, Admin: loadRigIdentity{ID: admin.ID}}
	teamIDs := make([]string, 0, teamCount)
	for index := 0; index < teamCount; index++ {
		var team domain.Team
		call("POST", "/api/workspaces/"+workspace+"/teams", map[string]any{
			"name": fmt.Sprintf("Harbor Team %02d", index+1), "key": fmt.Sprintf("HB%02d", index+1), "private": index >= 2 && index%3 == 0,
		}, &team)
		teamIDs = append(teamIDs, team.ID)
		fixture.Teams = append(fixture.Teams, loadRigTeam{ID: team.ID, Key: team.Key, Private: team.Private})
	}
	for i := 0; i < labelCount; i++ {
		var label domain.IssueLabel
		call("POST", "/api/labels", map[string]any{"name": fmt.Sprintf("Harbor Label %02d", i+1), "color": "#4cb782"}, &label)
		fixture.LabelIDs = append(fixture.LabelIDs, label.ID)
	}
	memberTeams := teamIDs
	if profile == "groups" {
		// The first member edits an issue in the third team.
		memberTeams = []string{teamIDs[2], teamIDs[1], teamIDs[0]}
	}
	people, err := repo.SeedScalePrincipals(ctx, workspace, memberTeams, userCount-1, false)
	if err != nil {
		t.Fatal(err)
	}
	actors := []domain.User{admin}
	for _, person := range people {
		actors = append(actors, person.User)
		fixture.Identities = append(fixture.Identities, loadRigIdentity{ID: person.User.ID, Role: person.Role, TeamIDs: person.TeamIDs})
	}
	// SeedScalePrincipals writes memberships directly and skips the directory
	// sync that normally follows a join.
	if err := repo.AppendAcceptanceRows(ctx, workspace, "users", actors[1:]); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspace(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	data, ok := repo.BootstrapFor(workspace)
	if !ok {
		t.Fatal("legacy workspace missing")
	}
	if len(data.Users) != userCount {
		t.Fatalf("legacy workspace directory has %d users, want %d", len(data.Users), userCount)
	}
	fixture.WorkspaceID = data.Workspace.ID
	if profile == "authorization" {
		if err := repo.MutateWorkspace(ctx, workspace, "acceptance.triage", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
			settings := data.TeamSettings[teamIDs[0]]
			settings.TriageEnabled = true
			data.TeamSettings[teamIDs[0]] = settings
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if profile == "groups" {
		// Triage would keep the backlog rows these journeys select out of the lists.
		if err := repo.MutateWorkspace(ctx, workspace, "acceptance.triage", "", nil, func(data *domain.Bootstrap) error {
			for _, id := range teamIDs {
				settings := data.TeamSettings[id]
				settings.TriageEnabled = false
				data.TeamSettings[id] = settings
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	historyStart := now.Truncate(24*time.Hour).AddDate(0, 0, -points+1)
	cycles := make([]domain.Cycle, 0, len(teamIDs)*12)
	for teamIndex, teamID := range teamIDs {
		for index := 0; index < 12; index++ {
			start := now.Truncate(24*time.Hour).AddDate(0, 0, (index-10)*14-3)
			status := "completed"
			if index == 10 {
				status = "active"
			} else if index == 11 {
				status = "upcoming"
			}
			cycles = append(cycles, domain.Cycle{ID: fmt.Sprintf("seed-cycle-%02d-%02d", teamIndex, index), TeamID: teamID,
				Number: index + 1, Name: fmt.Sprintf("Iteration %d", index+1), Status: status, StartsAt: start, EndsAt: start.AddDate(0, 0, 14), CreatedAt: start.AddDate(0, 0, -14), UpdatedAt: start})
		}
	}
	projects := make([]domain.Project, 0, projectCount)
	projectStatus := domain.ProjectStatus{ID: "started", Name: "In Progress", Type: "started", Color: "#4cb782"}
	for _, status := range data.ProjectStatuses {
		if status.Type == "started" {
			projectStatus = status
			break
		}
	}
	for i := 0; i < projectCount; i++ {
		id, slug := fmt.Sprintf("seed-project-%05d", i), fmt.Sprintf("harbor-project-%d-%012x", i+1, i+1)
		actor, teamID := actors[i%len(actors)], teamIDs[i%len(teamIDs)]
		startDate, targetDate := historyStart.Format(time.DateOnly), now.AddDate(0, 1, 0).Format(time.DateOnly)
		project := domain.Project{ID: id, SlugID: slug, Name: fmt.Sprintf("Harbor Project %04d", i+1),
			Summary: "Maintenance and delivery history", Description: loadRigFiller("Release notes", 1500+i%600),
			Status: projectStatus, Health: "onTrack", TeamIDs: []string{teamID}, CreatorID: actor.ID, MemberIDs: []string{actor.ID},
			CreatedAt: historyStart.AddDate(0, -2, 0), UpdatedAt: now.Add(-time.Duration(i%500) * time.Minute), Progress: .62,
			StartDate: &startDate, TargetDate: &targetDate}
		project.IssueCountHistory = make([]domain.ProjectProgressHistoryPoint, 0, points)
		project.ScopeHistory = make([]domain.ProjectProgressHistoryPoint, 0, points)
		project.CompletedScopeHistory = make([]domain.ProjectProgressHistoryPoint, 0, points)
		project.ProgressHistory = make([]domain.ProjectProgressHistoryPoint, 0, points)
		for day := 0; day < points; day++ {
			date := historyStart.AddDate(0, 0, day)
			scope, completed := float64(8+i%23+day/12), float64(day/6)
			project.IssueCountHistory = append(project.IssueCountHistory, domain.ProjectProgressHistoryPoint{Date: date, Value: completed})
			project.ScopeHistory = append(project.ScopeHistory, domain.ProjectProgressHistoryPoint{Date: date, Value: scope * 3})
			project.CompletedScopeHistory = append(project.CompletedScopeHistory, domain.ProjectProgressHistoryPoint{Date: date, Value: min(scope, completed) * 3})
			project.ProgressHistory = append(project.ProgressHistory, domain.ProjectProgressHistoryPoint{Date: date, Value: min(scope, completed) * 3})
		}
		projects = append(projects, project)
		fixture.Projects = append(fixture.Projects, loadRigRef{ID: id, TeamID: teamID})
	}
	documents := make([]domain.Document, 0, documentCount)
	for i := 0; i < documentCount; i++ {
		actor, project := actors[i%len(actors)], &projects[i%len(projects)]
		size := 900 + (i*7919)%6200
		if i%43 == 0 {
			size = (128 + 64*(i%5)) << 10
		}
		id, slug, title := fmt.Sprintf("seed-doc-%05d", i), fmt.Sprintf("harbor-runbook-%d-%012x", i+1, i+1), fmt.Sprintf("Harbor Runbook %04d", i+1)
		created := historyStart.AddDate(0, 0, -i%150)
		doc := domain.Document{ID: id, SlugID: slug, Title: title, Content: loadRigFiller(title, size), Creator: actor,
			TeamIDs: project.TeamIDs, ProjectIDs: []string{}, SubscriberIDs: []string{actor.ID}, Version: 2, ContentVersion: 1, CreatedAt: created, UpdatedAt: now}
		doc.Revisions = []domain.DocumentRevision{{ID: id + "-rev", DocumentID: id, Title: title, Content: "Original runbook", Author: actor, AuthorIDs: []string{actor.ID}, CreatedAt: created}}
		if i%3 == 0 {
			doc.ProjectIDs = []string{project.ID}
			project.Resources = append(project.Resources, domain.ProjectResource{ID: id, ProjectID: project.ID, Type: "document", URL: "/" + workspace + "/document/" + slug, Title: title, CreatedAt: created})
		}
		documents = append(documents, doc)
	}
	views := make([]domain.SavedView, 0, viewCount)
	for i := 0; i < viewCount; i++ {
		id := fmt.Sprintf("seed-view-%03d", i)
		display := json.RawMessage(`{}`)
		if i == 0 {
			display = json.RawMessage(`{"layout":"split"}`)
		}
		views = append(views, domain.SavedView{ID: id, SlugID: id, Name: fmt.Sprintf("Harbor Queue %03d", i+1), Resource: "issues", Scope: "workspace", View: "list", OwnerID: admin.ID, CreatedAt: historyStart, UpdatedAt: now,
			Filters: json.RawMessage(`{}`), Display: display, Insights: json.RawMessage(`{}`)})
	}
	if profile == "groups" {
		// A team saved view uses the cursor list even on a fresh browser.
		views[1].Scope, views[1].TeamID, views[1].View = "team", teamIDs[0], "all"
		views[1].Display = json.RawMessage(`{"layout":"list","grouping":"status","ordering":"title","orderDirection":"asc","showEmptyGroups":false}`)
	}
	initiatives := make([]domain.Initiative, 0, initiativeCount)
	for i := 0; i < initiativeCount; i++ {
		id := fmt.Sprintf("seed-initiative-%03d", i)
		project := &projects[i]
		initiatives = append(initiatives, domain.Initiative{ID: id, SlugID: id, Name: fmt.Sprintf("Harbor Initiative %03d", i+1), Status: "Active", Creator: admin, LeadTeamID: project.TeamIDs[0], ProjectIDs: []string{project.ID}, CreatedAt: historyStart, UpdatedAt: now})
		project.Initiatives = []string{id}
	}
	pins := make([]domain.TeamPinnedResource, 0, len(teamIDs)*2)
	for i, teamID := range teamIDs {
		pins = append(pins, domain.TeamPinnedResource{ID: fmt.Sprintf("seed-pin-%02d", i), TeamID: teamID, ResourceType: "document", ResourceID: documents[i].ID, Title: documents[i].Title, CreatedAt: historyStart, UpdatedAt: now})
		url := fmt.Sprintf("https://handbook.example.test/teams/%d", i+1)
		pins = append(pins, domain.TeamPinnedResource{ID: fmt.Sprintf("seed-link-%02d", i), TeamID: teamID, ResourceType: "link", ResourceID: url, URL: url, Title: "Harbor Handbook", Position: 1, CreatedAt: historyStart, UpdatedAt: now})
	}
	for _, collection := range []struct {
		name string
		rows any
	}{{"cycles", cycles}, {"projects", projects}, {"documents", documents}, {"savedViews", views}, {"initiatives", initiatives}, {"teamPinnedResources", pins}} {
		if err := repo.AppendAcceptanceRows(ctx, workspace, collection.name, collection.rows); err != nil {
			t.Fatal(err)
		}
		t.Logf("legacy wrote %s", collection.name)
	}
	if profile == "groups" {
		// Two complete feed pages and a third page for the open reply.
		if err := repo.ReloadWorkspace(ctx, workspace); err != nil {
			t.Fatal(err)
		}
		if err := repo.MutateWorkspace(ctx, workspace, "acceptance.feed", "", nil, func(data *domain.Bootstrap) error {
			id := projects[0].ID
			if data.ProjectUpdates == nil {
				data.ProjectUpdates = make(map[string][]domain.ProjectUpdate)
			}
			for n := 1; n <= 65; n++ {
				data.ProjectUpdates[id] = append(data.ProjectUpdates[id], domain.ProjectUpdate{
					ID: fmt.Sprintf("seed-update-%03d", n), ProjectID: id, Body: fmt.Sprintf("Harbor bulletin %02d", n),
					Health: "onTrack", CreatedAt: now.Add(-time.Duration(n) * time.Minute), User: admin,
				})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	data.Cycles, data.Projects, data.Users = cycles, projects, actors
	world := newLoadRigWorld(data, fixture, issueCount)
	world.projects = nil // Assign each issue to a project owned by its own team.
	refresh := os.Getenv("ACCEPTANCE_JOURNEY") == "refresh"
	var releaseIssues []string
	for start := 0; start < issueCount; start += 1000 {
		issues := make([]domain.Issue, 0, 1000)
		var items []store.LoadRigContent
		for i := start; i < min(start+1000, issueCount); i++ {
			issue := world.issue(i)
			// Distribute states and labels within each team, even when the team
			// count shares factors with the load rig's rotation.
			withinTeam := i / len(teamIDs)
			states := world.states[issue.Team.ID]
			issue.State = states[(withinTeam+i%len(teamIDs))%len(states)]
			if refresh && i%len(teamIDs) == 0 && withinTeam >= 10 && withinTeam < 90 {
				releaseIssues = append(releaseIssues, issue.ID)
				// Four inspections share one searchable relay code. The single-letter
				// suffix distinguishes the rows without adding a ranking term.
				issue.Title = fmt.Sprintf("Inspect harbor signal relay R%02d-%c", withinTeam/4, 'A'+withinTeam%4)
				issue.Description = "Verify the harbor signal relay before departure."
				issue.Assignee = &admin
				for _, state := range states {
					if state.Type == "started" {
						issue.State = state
						break
					}
				}
			}
			if profile == "groups" {
				// Separate teams for the cursor list, the hidden middle group and live edits.
				kind := "backlog"
				issue.ArchivedAt = nil
				switch issue.Team.ID {
				case teamIDs[0]:
					issue.Title = fmt.Sprintf("Bulk row %03d", withinTeam+1)
				case teamIDs[1]:
					kinds := []string{"backlog", "backlog", "unstarted", "unstarted", "started", "started"}
					if withinTeam < len(kinds) {
						kind = kinds[withinTeam]
						issue.Title = fmt.Sprintf("Range %s %d", kind, withinTeam+1)
					} else {
						issue.ArchivedAt = &now
					}
				case teamIDs[2]:
					issue.ArchivedAt = &now
				}
				for _, state := range states {
					if state.Type == kind {
						issue.State = state
						break
					}
				}
			}
			if profile == "authorization" && i == len(teamIDs) {
				for _, state := range states {
					if state.Type == "backlog" {
						issue.State, issue.TriagedAt = state, nil
						break
					}
				}
			}
			issue.StartedAt, issue.CompletedAt, issue.CanceledAt = nil, nil, nil
			switch issue.State.Type {
			case "started":
				issue.StartedAt = &issue.UpdatedAt
			case "completed":
				issue.CompletedAt = &issue.UpdatedAt
			case "canceled":
				issue.CanceledAt = &issue.UpdatedAt
			}
			if len(issue.Labels) == 0 && withinTeam%3 == 0 && len(world.labels) > 0 {
				issue.Labels = append(issue.Labels, world.labels[(withinTeam+i)%len(world.labels)])
			}
			if profile != "authorization" || i != len(teamIDs) {
				project := projects[i%len(projects)]
				issue.Project = &domain.ProjectSummary{ID: project.ID, Name: project.Name, Color: project.Color}
			}
			if i%13 == 0 {
				attachment := domain.Attachment{ID: issue.ID + "-note", IssueID: issue.ID, Title: "Incident notebook", URL: fmt.Sprintf("https://handbook.example.test/issues/%d", i+1), Creator: admin, CreatedAt: issue.CreatedAt}
				items = append(items, store.LoadRigContent{Kind: "attachment", Resource: issue.ID, Item: attachment})
			}
			issues = append(issues, issue)
			items = append(items, world.content(i)...)
		}
		if err := repo.ImportIssues(ctx, workspace, issues); err != nil {
			t.Fatal(err)
		}
		for offset := 0; offset < len(items); offset += 1000 {
			if err := repo.SeedLoadRigContent(ctx, workspace, items[offset:min(offset+1000, len(items))]); err != nil {
				t.Fatal(err)
			}
		}
		if start%5000 == 0 {
			t.Logf("legacy wrote %d/%d issues", min(start+1000, issueCount), issueCount)
		}
	}
	for start := 0; start < userCount*6; start += 200 {
		var notifications []store.LoadRigContent
		for i := start; i < min(start+200, userCount*6); i++ {
			recipient, issue := actors[i%len(actors)], world.ref(1+i%(issueCount-1))
			item := domain.Notification{ID: fmt.Sprintf("seed-inbox-%05d", i), RecipientID: recipient.ID, IssueID: issue.ID, SourceID: issue.ID, SourceType: "issue",
				Type: "issue.updated", Category: "updates", Actor: actors[(i+1)%len(actors)], GroupKey: issue.ID, OccurrenceCount: 1, CreatedAt: now.Add(-time.Duration(i) * time.Minute), UpdatedAt: now}
			notifications = append(notifications, store.LoadRigContent{Kind: "notification", Resource: issue.ID, Item: item})
		}
		if err := repo.SeedLoadRigContent(ctx, workspace, notifications); err != nil {
			t.Fatal(err)
		}
	}
	if refresh {
		seedRefresh(t, repo, admin, projects[0], releaseIssues, now)
		userCount++ // Installed inspection app.
	}
	seed := map[string]any{
		"workspace": workspace, "workspaceId": data.Workspace.ID, "alternate": acceptanceAlternate, "ownerId": admin.ID,
		"teams": fixture.Teams, "teamNames": []string{"Harbor Team 01", "Harbor Team 02"},
		"project": projects[0].ID, "projectSlug": projects[0].SlugID, "projectName": projects[0].Name,
		"document": documents[sampleDocument].ID, "documentSlug": documents[sampleDocument].SlugID, "documentTitle": documents[sampleDocument].Title,
		"saveDocument": documents[3].ID, "saveDocumentSlug": documents[3].SlugID, "saveDocumentProject": projects[3].Name,
		"pinDocumentTitle": documents[len(teamIDs)].Title,
		"issue":            world.ref(len(teamIDs)), "label": "Harbor Label 01", "labelId": fixture.LabelIDs[0],
		"counts":     map[string]int{"teams": teamCount, "users": userCount, "projects": projectCount, "pointsPerSeries": points, "issues": issueCount, "documents": documentCount, "views": viewCount, "initiatives": initiativeCount, "labels": labelCount, "cycles": len(cycles), "pins": len(pins)},
		"legacyRows": repo.LoadRigTableRows(ctx, workspace), "databaseBytes": repo.LoadRigDatabaseBytes(ctx),
	}
	if err := loadRigWriteJSON(filepath.Join(out, "seed.json"), seed, 0o600); err != nil {
		t.Fatal(err)
	}
	var sessions []string
	for _, person := range people {
		if person.Role == "member" {
			sessions = append(sessions, person.Token)
		}
		if len(sessions) == 40 {
			break
		}
	}
	if err := loadRigWriteJSON(filepath.Join(out, "sessions.json"), sessions, 0o600); err != nil {
		t.Fatal(err)
	}
}

func seedRefresh(t *testing.T, repo *store.SQLiteStore, admin domain.User, project domain.Project, issues []string, now time.Time) {
	t.Helper()
	ctx := t.Context()
	pipeline := domain.ReleasePipeline{ID: "seed-pipeline", SlugID: "harbor", Name: "Harbor", Type: "scheduled",
		TeamIDs: project.TeamIDs, Stages: []string{"Testing"}, StageStatuses: map[string]string{"Testing": "inProgress"}, PathFilters: []string{}, CreatedAt: now, UpdatedAt: now}
	release := domain.Release{ID: "seed-release", SlugID: "signals", Name: "Signals", PipelineID: pipeline.ID,
		Status: "inProgress", Stage: "Testing", IssueIDs: issues,
		SubscriberIDs: []string{admin.ID}, Resources: []domain.ReleaseResource{}, ProjectIDs: []string{project.ID}, Creator: admin, CreatedAt: now, UpdatedAt: now}
	favorites := []domain.Favorite{
		{ID: "seed-release-link", UserID: admin.ID, ResourceType: "release", ResourceID: release.ID, CreatedAt: now},
		{ID: "seed-project-link", UserID: admin.ID, ResourceType: "project", ResourceID: project.ID, Position: 1, CreatedAt: now},
	}
	for _, field := range []struct {
		name string
		rows any
	}{{"releasePipelines", []domain.ReleasePipeline{pipeline}}, {"releases", []domain.Release{release}}, {"favorites", favorites}} {
		if err := repo.AppendAcceptanceRows(ctx, acceptanceWorkspace, field.name, field.rows); err != nil {
			t.Fatal(err)
		}
	}
	// Project Activity opens its task directory only for workspaces with an app user.
	app, err := repo.InstallApplication(ctx, acceptanceWorkspace, domain.ApplicationInstallation{
		ClientID: "seed-inspections", Name: "Inspections", InstalledBy: admin.ID, Scopes: []string{"read"}, TeamIDs: project.TeamIDs, Active: true,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	task, err := repo.CreateAgentInitiatedTask(ctx, domain.AgentTask{ID: "seed-inspection", WorkspaceKey: acceptanceWorkspace,
		ResourceType: "project", ResourceID: project.ID, TeamID: project.TeamIDs[0], CreatorID: admin.ID, AppUserID: app.UserID, Prompt: "Check signals"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendAgentActivity(ctx, acceptanceWorkspace, task.ID, task.Version, domain.AgentActivity{
		ActorID: app.UserID, Type: "response", Body: "Signals checked",
	}); err != nil {
		t.Fatal(err)
	}
}
