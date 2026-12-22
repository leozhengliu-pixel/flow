package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Updating an installed application's team visibility writes one existing
// user. Do not expand the unrelated compact projects on a catching-up peer.
func TestProjectSplitIncrementalBuiltinUpdate(t *testing.T) {
	checkBuiltinDirectory(t, false)
}

// A peer may observe both the built-in app's new team grant and a
// member's first summary edit in its next metadata transaction.
func TestProjectSplitBuiltinAndFirstEdit(t *testing.T) {
	checkBuiltinDirectory(t, true)
}

func checkBuiltinDirectory(t *testing.T, firstEdit bool) {
	t.Helper()
	f, _, ws := summaryCompactFixture(t)
	ctx := t.Context()
	pass, err := f.runProjectCompactPass(ctx, ws, f.data.Workspace.ID, 64, time.Millisecond)
	if err != nil || !pass.exhausted {
		t.Fatalf("compact remaining parents: %+v %v", pass, err)
	}
	splitDetailCompactPhase(t, f, projectSplitComplete)
	writer := coldIncrementalReloadedView(t, f, ws)
	if changed, err := writer.EnsureBuiltinApplication(ctx, ws, true); err != nil || !changed {
		t.Fatalf("startup: changed=%t err=%v", changed, err)
	}
	var user string
	if err := f.db.QueryRowContext(ctx, "SELECT user_id FROM application_installations WHERE workspace_key=? AND client_id=?", ws, BuiltinApplicationClientID).Scan(&user); err != nil {
		t.Fatal(err)
	}
	// Give the generated user stable preference timestamps across SQL reloads.
	tx := projectSplitTx(t, f)
	at := time.Date(2026, 11, 15, 2, 3, 4, 567, time.UTC)
	settings, prefs := defaultUserSettings(user), defaultNotificationPreferences(user)
	settings.UpdatedAt, prefs.UpdatedAt = at, at
	journalScalePut(t, tx, ws, "userSettings", user, settings)
	journalScalePut(t, tx, ws, "notificationPreferences", user, prefs)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var actor domain.User
	var token string
	if firstEdit {
		actor, token = rotationMember(t, f, false)
		settings, prefs := defaultUserSettings(actor.ID), defaultNotificationPreferences(actor.ID)
		settings.UpdatedAt, prefs.UpdatedAt = at, at
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, ws, "userSettings", actor.ID, settings)
		journalScalePut(t, tx, ws, "notificationPreferences", actor.ID, prefs)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	writer = coldIncrementalReloadedView(t, f, ws)
	writer.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	view := coldIncrementalReloadedView(t, f, ws)
	base, reason := view.captureColdPublishBase(ctx, ws)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	const teamID = "builtin-refresh-private"
	var trace WorkspaceReloadTrace
	write := WithWorkspaceReloadTrace(ContextWithActor(ctx, f.data.Viewer), &trace)
	if err := writer.CreateTeamRecords(write, ws, nil, TeamCreateWrite{TeamID: teamID}, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: teamID, Key: "GBR", Name: "Private", Private: true})
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[teamID] = domain.TeamSettings{TeamID: teamID, Access: "private", Timezone: "Etc/UTC"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	epoch := func() string {
		t.Helper()
		e, err := readAuthzEpoch(ctx, f.db, f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	before := epoch()
	added, err := writer.ChangeTeamMembership(write, TeamMembershipChangeRequest{WorkspaceID: f.data.Workspace.ID, TeamID: teamID, UserID: f.data.Viewer.ID, Member: true, Role: "owner", RetryConcurrentWrites: true})
	if err != nil || len(added.Changes) != 1 || epoch() == before {
		t.Fatalf("owner membership: changes=%+v err=%v", added.Changes, err)
	}
	before = epoch()
	if err := writer.checkResidentMutationCopy(ctx, ws); err != nil {
		t.Fatal("membership lost the local source", err)
	}
	if changed, err := writer.EnsureBuiltinApplication(write, ws, true); err != nil || !changed || epoch() == before {
		t.Fatalf("extend: changed=%t err=%v", changed, err)
	}
	if err := writer.checkResidentMutationCopy(ctx, ws); err != nil || trace.FullAttempts != 0 || trace.DeltaAttempts != 0 {
		t.Fatalf("local extension: %+v err=%v", trace, err)
	}
	expected := []string{user}
	var projects []string
	const summary = "first edit after extension"
	if firstEdit {
		edit := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
		if err := editSummary(edit, writer, ws, summary, nil); err != nil {
			t.Fatal(err)
		}
		expected = append(expected, actor.ID)
		slices.Sort(expected)
		projects = []string{summaryProjectID}
	}
	var recovery WorkspaceReloadTrace
	prepared, err := view.prepareColdPublication(WithWorkspaceReloadTrace(ctx, &recovery), base)
	if err != nil || prepared == nil {
		t.Fatalf("prepare: %v", err)
	}
	defer prepared.close()
	if change := prepared.changes["users"]; change == nil || !slices.Equal(change.keys, expected) {
		t.Fatalf("expected changed users %v, got %+v", expected, change)
	}
	t.Logf("first edit=%t recoveries=%d reasons=%d", firstEdit, recovery.ProjectRecoveries, recovery.ProjectReasons)
	if prepared.plan.part["projects"] || prepared.plan.rebuild["projects"] || !slices.Equal(prepared.plan.keys["projects"], projects) {
		t.Errorf("rebuilt unrelated projects: part=%t rebuild=%t keys=%v", prepared.plan.part["projects"], prepared.plan.rebuild["projects"], prepared.plan.keys["projects"])
	}
	if err := view.tryReloadKnownPublication(ctx, ws, true); err != nil {
		t.Fatal(err)
	}
	got := coldIncrementalAssertExact(t, f, view, ws, "builtin extension")
	if firstEdit && !slices.ContainsFunc(got.Projects, func(p domain.Project) bool {
		return p.ID == summaryProjectID && p.Summary == summary
	}) {
		t.Fatal("lost first edit")
	}
	if !slices.ContainsFunc(got.Users, func(u domain.User) bool { return u.ID == user && u.CanDelegateTo(teamID) }) {
		t.Fatal("missing updated team grant")
	}
}

// A display-only change and a project mutation may arrive in either order.
// The union includes the untouched parent that still names this user.
func TestProjectSplitIncrementalUpdatedDisplay(t *testing.T) {
	checkUpdatedDisplay(t, false)
}

func TestProjectSplitIncrementalMixedDirectory(t *testing.T) {
	checkUpdatedDisplay(t, true)
}

func checkUpdatedDisplay(t *testing.T, mixed bool) {
	t.Helper()
	f, _, ws := summaryCompactFixture(t)
	ctx := t.Context()
	user := domain.User{ID: "display-update", Name: "Peer", DisplayName: "Before", Active: true}
	tx := projectSplitTx(t, f)
	at := time.Date(2026, 11, 15, 2, 3, 4, 567, time.UTC)
	settings, prefs := defaultUserSettings(user.ID), defaultNotificationPreferences(user.ID)
	settings.UpdatedAt, prefs.UpdatedAt = at, at
	journalScalePut(t, tx, ws, "users", user.ID, user)
	journalScalePut(t, tx, ws, "userSettings", user.ID, settings)
	journalScalePut(t, tx, ws, "notificationPreferences", user.ID, prefs)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	p := incrementalSplitProject(t, f, projectSplitCompact)
	p.Lead, p.Creator, p.CreatorID = &user, &user, user.ID
	writeIncrementalSplitProject(t, f, p)
	for _, phase := range []int{projectSplitCompact, projectSplitComplete} {
		if phase == projectSplitComplete {
			pass, err := f.runProjectCompactPass(ctx, ws, f.data.Workspace.ID, 64, time.Millisecond)
			if err != nil || !pass.exhausted {
				t.Fatalf("compact remaining parents: %+v %v", pass, err)
			}
			splitDetailCompactPhase(t, f, phase)
		}
		view := coldIncrementalReloadedView(t, f, ws)
		base, reason := view.captureColdPublishBase(ctx, ws)
		if base == nil {
			t.Fatal(reason)
		}
		defer base.release()
		if phase == projectSplitComplete {
			// A second project is not a display reader but still needs its edit.
			other := incrementalSplitProject(t, f, phase)
			other.ID, other.Name = "update-other", "Added independently"
			other.Lead, other.Creator, other.CreatorID = nil, nil, ""
			other.Comments, other.DescriptionRevisions, other.Milestones = nil, nil, nil
			other.ProgressHistory = nil
			writeIncrementalSplitProject(t, f, other)
		}
		user.DisplayName += "!"
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, ws, "users", user.ID, user)
		if mixed {
			id := "first-compact"
			if phase == projectSplitComplete {
				id = "first-complete"
			}
			fresh := domain.User{ID: id, Name: "New", Active: true}
			settings, prefs := defaultUserSettings(id), defaultNotificationPreferences(id)
			settings.UpdatedAt, prefs.UpdatedAt = at, at
			journalScalePut(t, tx, ws, "users", id, fresh)
			journalScalePut(t, tx, ws, "userSettings", id, settings)
			journalScalePut(t, tx, ws, "notificationPreferences", id, prefs)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		prepared, err := view.prepareColdPublication(ctx, base)
		if err != nil || prepared == nil {
			t.Fatalf("phase %d prepare: %v", phase, err)
		}
		want := []string{summaryProjectID}
		if phase == projectSplitComplete {
			want = append(want, "update-other")
		}
		plan := prepared.plan
		if mixed {
			change := prepared.changes["users"]
			if change == nil || len(change.keys) != 2 {
				prepared.close()
				t.Fatal("expected one inserted and one updated user")
			}
			t.Logf("phase=%d changed users=%d project recovery=%t project keys=%d", phase, len(change.keys), plan.part["projects"], len(plan.keys["projects"]))
		}
		if !plan.patch["projects"] || plan.part["projects"] || !slices.Equal(plan.keys["projects"], want) {
			t.Errorf("phase %d: patch=%t full=%t keys=%v", phase, plan.patch["projects"], plan.part["projects"], plan.keys["projects"])
		}
		prepared.close()
		if err := view.tryReloadKnownPublication(ctx, ws, true); err != nil {
			t.Fatal(err)
		}
		got := coldIncrementalAssertExact(t, f, view, ws, "updated display")
		if !slices.ContainsFunc(got.Projects, func(p domain.Project) bool {
			return p.ID == summaryProjectID && p.Creator != nil && p.Lead != nil && p.Creator.DisplayName == user.DisplayName && p.Lead.DisplayName == user.DisplayName
		}) {
			t.Fatal("missing current lead or creator")
		}
	}
}

func TestProjectSplitIncrementalUpdateEvidence(t *testing.T) {
	ctx := t.Context()
	first := domain.User{ID: "É", Name: "Same"}
	second := domain.User{ID: "E\u0301", Name: "Same"}
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{
		Users: []domain.User{second, first}, // order tied, byte order decides
		Projects: []domain.Project{
			{ID: "a", Lead: &first},
			{ID: "b", Creator: &second},
			{ID: "c", Creator: &domain.User{Name: "Same"}, CreatorID: first.ID},
			{ID: "d", Creator: &domain.User{ID: "é", Name: "Same"}},
			{ID: "e", Comments: []domain.Comment{{User: first}}},
		},
	}, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	for _, mode := range []string{"update", "jump", "moved", "replacement", "alias", "blob", "inline", "old-blob", "bad-field", "bad-version", "other-dependency"} {
		t.Run(mode, func(t *testing.T) {
			state := func() *coldPublishState {
				return &coldPublishState{
					manifestRows: true,
					manifest:     map[string]string{"projects": "array", "users": "array"},
					records: map[string]map[string]coldPublishRecord{
						"users":    {first.ID: {version: 3}, second.ID: {version: 4}},
						"projects": {"a": {version: 1}, "b": {version: 1}, "c": {version: 1}, "d": {version: 1}, "e": {version: 1}},
					},
				}
			}
			before, after := state(), state()
			rows := after.records["users"]
			rows[first.ID] = coldPublishRecord{version: 4}
			switch mode {
			case "jump":
				rows[first.ID] = coldPublishRecord{version: 5}
			case "moved":
				rows[first.ID] = coldPublishRecord{version: 4, order: 1}
			case "replacement":
				delete(rows, first.ID)
				rows["replaced"] = coldPublishRecord{version: 1}
			case "alias":
				for _, s := range []*coldPublishState{before, after} {
					delete(s.records["users"], second.ID)
					s.records["users"]["alias"] = coldPublishRecord{version: 4}
				}
			case "blob":
				rows[first.ID] = coldPublishRecord{version: 4, physical: true}
			case "inline":
				after.occurrences = map[string][]byte{"users": []byte("inline")}
			case "old-blob":
				before.records["users"][first.ID] = coldPublishRecord{version: 3, physical: true}
			case "bad-field":
				before.records["Users"] = map[string]coldPublishRecord{}
			case "bad-version":
				before.records["users"][first.ID] = coldPublishRecord{}
			case "other-dependency":
				after.occurrences = map[string][]byte{"projectStatuses": []byte("changed")}
			}
			keys, ok, err := compactProjectUserReaders(ctx, source, before, after, diffColdPublishStates(before, after))
			if err != nil || ok != (mode == "update") || ok && !slices.Equal(keys, []string{"a"}) {
				t.Fatalf("patch=%t keys=%v err=%v", ok, keys, err)
			}
		})
	}
}
