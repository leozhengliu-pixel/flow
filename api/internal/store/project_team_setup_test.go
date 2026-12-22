package store

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// The realtime probe creates a project and then a private team on one replica.
// After compaction an exact local insert can be newer than the last verified
// child directory. Creating the team must not rebuild that directory.
func TestProjectThenTeamCreatePhaseFive(t *testing.T) {
	f, _, ws := summaryCompactFixture(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	pass, err := f.runProjectCompactPass(ctx, ws, f.data.Workspace.ID, 64, time.Millisecond)
	if err != nil || !pass.exhausted {
		t.Fatalf("compact remaining parents: %+v %v", pass, err)
	}
	splitDetailCompactPhase(t, f, projectSplitComplete)
	view := coldIncrementalReloadedView(t, f, ws)
	base, reason := view.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatalf("missing initial directory: %s", reason)
	}
	verified := base.state.projectPhase == projectSplitComplete && base.exactProjectBase()
	base.release()
	if !verified {
		t.Fatal("unverified phase 5 directory")
	}

	peer := coldIncrementalReloadedView(t, f, ws)
	const projectID, teamID = "setup-project", "setup-private-team"
	// The COLD read facade omits progress histories. Compare the retained
	// source with a separate full SQL reload and directly expanded child rows.
	initial := incrementalSplitProject(t, f, projectSplitComplete)
	check := func(stage string) domain.Bootstrap {
		t.Helper()
		read := func(store *SQLiteStore) domain.Bootstrap {
			t.Helper()
			source, err := store.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(stage, err)
			}
			defer source.Release()
			data, err := source.Select(ctx, MetadataRecordScope{Fields: []string{"projects", "teams"}}, 2<<20)
			if err != nil {
				t.Fatal(stage, err)
			}
			return data
		}
		got := read(view)
		want := read(coldIncrementalReloadedView(t, f, ws))
		for label, data := range map[string]domain.Bootstrap{
			"installed": got, "reloaded": want,
			"expanded": {Projects: []domain.Project{incrementalSplitProject(t, f, projectSplitComplete)}},
		} {
			idx := slices.IndexFunc(data.Projects, func(p domain.Project) bool { return p.ID == summaryProjectID })
			if idx < 0 {
				t.Fatalf("%s %s: missing original project in %d projects", stage, label, len(data.Projects))
			}
			p := data.Projects[idx]
			t.Logf("%s %s: projects=%d teams=%d comments=%d revisions=%d milestones=%d progress=%d",
				stage, label, len(data.Projects), len(data.Teams), len(p.Comments), len(p.DescriptionRevisions), len(p.Milestones), len(p.ProgressHistory))
			if len(p.Comments) != 1 || p.Comments[0].Body != "original" ||
				len(p.DescriptionRevisions) != 1 || p.DescriptionRevisions[0].Description != "earlier" ||
				len(p.Milestones) != 1 || p.Milestones[0].Name != "original" ||
				len(p.ProgressHistory) != 1 || p.ProgressHistory[0].Value != 7 ||
				!reflect.DeepEqual(p.Comments, initial.Comments) || !reflect.DeepEqual(p.DescriptionRevisions, initial.DescriptionRevisions) ||
				!reflect.DeepEqual(p.Milestones, initial.Milestones) || !reflect.DeepEqual(p.ProgressHistory, initial.ProgressHistory) {
				t.Errorf("%s %s: existing project's split children differ from fixture", stage, label)
			}
		}
		if !reflect.DeepEqual(got.Projects, want.Projects) || !reflect.DeepEqual(got.Teams, want.Teams) {
			t.Errorf("%s: installed projects or teams differ from full SQL reload", stage)
		}
		return got
	}
	before := check("before project")
	var locks, projects, teams int
	var coordinated bool
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
		if key != ws {
			t.Fatal("unexpected workspace")
		}
		locks++
		coordinated = true
		defer func() { coordinated = false }()
		return apply()
	}))
	var events []string
	view.SetRealtimeSink(func(key string, event domain.RealtimeEvent) {
		if key != ws || coordinated {
			t.Error("unexpected publication scope")
		}
		events = append(events, event.Type+"/"+event.AggregateID)
	})
	name := "Probe progress"
	input := domain.ProjectMutationInput{Name: &name, TeamIDs: []string{f.data.Teams[0].ID}}
	err = view.CreateProjectRecord(ctx, ws, input, func(data *domain.Bootstrap, position *float64) (string, error) {
		projects++
		if position == nil || len(data.ProjectStatuses) == 0 {
			t.Fatal("missing project position or status directory")
		}
		now := time.Now().UTC()
		data.Projects = []domain.Project{{
			ID: projectID, Name: name, TeamIDs: input.TeamIDs, Position: *position,
			Status: data.ProjectStatuses[0], CreatedAt: now, UpdatedAt: now,
		}}
		return projectID, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := view.checkResidentMutationCopy(ctx, ws); err != nil {
		t.Fatalf("project did not install an exact local source: %v", err)
	}
	afterProject := check("after project")
	if len(afterProject.Projects) != len(before.Projects)+1 || !reflect.DeepEqual(before.Teams, afterProject.Teams) {
		t.Fatal("project insert changed the wrong collections")
	}

	// A locked full reload does not count as an optimistic trace attempt.
	// Check both the completed builds and the directory reads on this request.
	var trace WorkspaceReloadTrace
	var scans int
	teamCtx, cold := WithColdScope(ctx, "POST /api/workspaces/{workspaceKey}/teams")
	defer cold.Close()
	creator := f.data.Viewer
	teamCtx = WithAuditRequest(teamCtx, AuditRequest{UserID: creator.ID, ActorID: creator.ID, ActorType: AuditActorUser})
	teamCtx = WithSQLStatementObserver(WithWorkspaceReloadTrace(teamCtx, &trace), func(query string) {
		if strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
			scans++
		}
	})
	locked := lockedFullReloads.Load()
	err = view.CreateTeamRecords(teamCtx, ws, map[string]any{"private": true}, TeamCreateWrite{TeamID: teamID}, func(data *domain.Bootstrap) error {
		teams++
		if !coordinated || data.Viewer.ID != f.data.Viewer.ID || data.Workspace.ID != f.data.Workspace.ID {
			t.Fatal("team callback lost its coordinator or actor")
		}
		data.Teams = append(data.Teams, domain.Team{ID: teamID, Key: "PRVRIG", Name: "Probe private", Private: true})
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[teamID] = domain.TeamSettings{TeamID: teamID, Access: "private", Timezone: "Etc/UTC"}
		if data.CycleSettings == nil {
			data.CycleSettings = map[string]domain.CycleSettings{}
		}
		data.CycleSettings[teamID] = domain.CurrentCreationDefaults().Team.NewTeamCycleSettings()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := lockedFullReloads.Load() - locked; n != 0 || scans != 0 || trace.FullAttempts != 0 || trace.DeltaAttempts != 0 {
		t.Errorf("team creation after exact project insert: locked full reloads=%d directory scans=%d trace=%+v", n, scans, trace)
	}
	want := []string{"project.created/" + projectID, "team.created/" + teamID}
	if locks != 1 || projects != 1 || teams != 1 || !slices.Equal(events, want) {
		t.Fatalf("locks=%d project callbacks=%d team callbacks=%d events=%v", locks, projects, teams, events)
	}
	for kind, id := range map[string]string{"project.created": projectID, "team.created": teamID} {
		var count int
		err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type=? AND aggregate_id=?", f.data.Workspace.ID, kind, id).Scan(&count)
		if err != nil || count != 1 {
			t.Fatalf("%s committed events=%d err=%v", kind, count, err)
		}
	}

	stored := check("after team")
	if len(stored.Teams) != len(before.Teams)+1 || !reflect.DeepEqual(stored.Projects, afterProject.Projects) {
		t.Fatal("team insert changed the wrong collections")
	}
	if !slices.ContainsFunc(stored.Teams, func(team domain.Team) bool { return team.ID == teamID && team.Private }) ||
		!slices.ContainsFunc(stored.Projects, func(p domain.Project) bool {
			return p.ID == projectID && p.Name == name && slices.Equal(p.TeamIDs, input.TeamIDs)
		}) {
		t.Fatal("missing team or newly created project")
	}

	// Finish the same authenticated request. The membership and its audit
	// are separate commits. Check the source before the next writer can
	// repair it and conceal which step first lost the exact image.
	verify := func(stage string) {
		t.Helper()
		source, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(stage, err)
		}
		defer source.Release()
		stamp, err := readMetadataStampWithCoverage(ctx, view.db, ws)
		builds := lockedFullReloads.Load() - locked
		behind := source.behind.Load()
		t.Logf("%s: installed=%+v SQL=%+v behind=%t locked=%d scans=%d trace=%+v", stage, source.Stamp(), stamp, behind, builds, scans, trace)
		if err != nil || source.Stamp() != stamp || behind || builds != 0 || scans != 0 || trace.FullAttempts != 0 || trace.DeltaAttempts != 0 {
			t.Errorf("%s: expected an exact local source without rebuild, stamp error=%v", stage, err)
		}
		locked, scans, trace = lockedFullReloads.Load(), 0, WorkspaceReloadTrace{}
	}
	// The independent SQL reload in check above also counts as a full build.
	locked = lockedFullReloads.Load()
	verify("team")
	added, err := view.ChangeTeamMembership(teamCtx, TeamMembershipChangeRequest{
		WorkspaceID: f.data.Workspace.ID, TeamID: teamID, UserID: creator.ID,
		Member: true, Role: "owner", Origin: domain.TeamMemberOriginManual, RetryConcurrentWrites: true,
	})
	if err != nil || len(added.Changes) != 1 {
		t.Fatalf("owner membership: changes=%+v err=%v", added.Changes, err)
	}
	verify("membership")
	change := added.Changes[0]
	if change.Action != domain.TeamMemberAdded || change.UserID != creator.ID || change.TeamID != teamID || change.RoleAfter != "owner" {
		t.Fatalf("unexpected owner change: %+v", change)
	}

	names, found, err := view.BeginMemberDirectoryRead(teamCtx, ws, true)
	if err != nil || !found {
		t.Fatalf("member names: found=%t err=%v", found, err)
	}
	defer names.Close()
	verify("directory")
	user, team := names.Users[creator.ID], names.Teams[teamID]
	userName := user.DisplayName
	if userName == "" {
		userName = user.Name
	}
	auditID := idgen.New("audit_")
	auditCtx := WithMetadataFields(context.WithoutCancel(teamCtx), "auditLog")
	err = view.MutateWorkspaceScoped(auditCtx, ws, "team_member.updated", teamID, map[string]any{"auditEntries": len(added.Changes)}, MetadataRecordScope{}, func(data *domain.Bootstrap) error {
		entry := domain.AuditLogEntry{
			ID: auditID, Actor: creator, Action: change.Action, ResourceType: "team_member", ResourceID: change.UserID, CreatedAt: time.Now().UTC(),
			Metadata: map[string]any{
				"teamId": change.TeamID, "teamKey": team.Key, "teamName": team.Name, "roleAfter": change.RoleAfter,
				"userId": change.UserID, "userName": userName, "userEmail": user.Email, "selfService": true,
				"source": "manual", "reason": "team_created", "origin": domain.TeamMemberOriginOrDefault(change.Origin),
			},
		}
		data.AuditLog = append([]domain.AuditLogEntry{entry}, data.AuditLog...)
		return nil
	})
	if err != nil {
		t.Fatalf("membership audit: %v", err)
	}
	verify("audit")
	changed, err := view.EnsureBuiltinApplication(teamCtx, ws, false)
	if err != nil || changed {
		t.Fatalf("disabled built-in: changed=%t err=%v", changed, err)
	}
	verify("builtin")
	var audits int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events WHERE workspace_id=? AND id=? AND resource_type=? AND action=?", f.data.Workspace.ID, auditID, "team_member", change.Action).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("persisted membership audits=%d err=%v", audits, err)
	}
	if !slices.Equal(events, append(want, "team_member.updated/"+teamID)) {
		t.Fatalf("unexpected post-create events: %v", events)
	}

	var peerTrace WorkspaceReloadTrace
	if err := peer.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &peerTrace), ws); err != nil || peerTrace.FullAttempts != 0 || peerTrace.DeltaAttempts != 1 {
		t.Fatalf("peer after membership audit: %+v %v", peerTrace, err)
	}
	coldIncrementalAssertExact(t, f, peer, ws, "peer after membership audit")
}
