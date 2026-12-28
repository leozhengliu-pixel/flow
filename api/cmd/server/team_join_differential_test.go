package main

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestTeamJoinDifferential(t *testing.T) {
	f := seedDirectory(t, 12, 2, 8)
	ctx, repo, ws := t.Context(), f.repository, f.data.Workspace
	const parent = "join-000"
	a, b, archived := f.teams[0], f.teams[1], f.teams[2]
	invite := func(role string, ids ...string) domain.Invitation {
		t.Helper()
		i, err := repo.Invite(ctx, ws.ID, f.data.Viewer.ID, f.viewer.Email, role, ids)
		if err != nil {
			t.Fatal(err)
		}
		return i
	}
	first, second := invite("member", a, archived, b, a), invite("member", a, archived, b, a)
	unavailable := invite("guest", archived)
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "test.teams", "", nil, func(d *domain.Bootstrap) error {
		now := time.Now().UTC()
		for i := range d.Teams {
			if d.Teams[i].ID == archived {
				d.Teams[i].ArchivedAt = &now
				return nil
			}
		}
		return errors.New("missing team")
	}); err != nil {
		t.Fatal(err)
	}
	old := store.WithIndividualMembershipSQLForTesting(ctx)
	member := func(user, team string, want bool, origin string) {
		t.Helper()
		m, ok, err := repo.TeamMembership(ctx, ws.ID, team, user)
		if err != nil || ok != want || ok && (m.Role != "member" || m.Origin != origin) {
			t.Fatalf("team %s: found %v, role %s, origin %s: %v", team, ok, m.Role, m.Origin, err)
		}
	}
	clearTeams := func() {
		if _, err := f.db.Exec("DELETE FROM team_memberships WHERE workspace_id=? AND user_id=? AND team_id LIKE 'join-%'", ws.ID, f.viewer.ID); err != nil {
			t.Fatal(err)
		}
		repairFixtureJournal(t, repo)
	}
	accept := func(c context.Context, offer domain.Invitation, want []string) []any {
		t.Helper()
		var result store.InvitationAcceptance
		effects := f.effects(t, func() {
			var err error
			result, err = repo.AcceptInvitationWithChanges(c, offer.Token, f.viewer.ID)
			if err != nil || result.InvitationID != offer.ID || len(result.Changes) != len(want) {
				t.Fatalf("accept: %v %v", result.Changes, err)
			}
			if _, err = repo.AcceptInvitationWithChanges(c, offer.Token, f.viewer.ID); !errors.Is(err, store.ErrAuthExpired) {
				t.Fatalf("reused invitation: %v", err)
			}
		})
		for i, change := range result.Changes {
			if change.TeamID != want[i] || change.Origin != domain.TeamMemberOriginInvitation || change.Inherited != (change.TeamID == parent) {
				t.Fatalf("change %d: %+v", i, change)
			}
		}
		for _, team := range []string{a, b, parent, archived} {
			member(f.viewer.ID, team, slices.Contains(want, team), domain.TeamMemberOriginInvitation)
		}
		result.Membership.JoinedAt = time.Time{}
		result.InvitationID = ""
		return []any{result, effects}
	}
	want := []string{a, parent, b}
	base := accept(old, first, want)
	clearTeams()
	// Cancel at the second child after the first child and its parent were inserted.
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	hit := false
	interrupted = store.WithSQLStatementArgsObserverForTesting(interrupted, func(q string, args []any) {
		if strings.HasPrefix(q, "INSERT INTO team_memberships(") && args[1] == b {
			hit = true
			cancel()
		}
	})
	if _, err := repo.AcceptInvitationWithChanges(interrupted, second.Token, f.viewer.ID); err == nil || !hit {
		t.Fatal("expected canceled acceptance")
	}
	for _, team := range want {
		member(f.viewer.ID, team, false, "")
	}
	if got := accept(ctx, second, want); !reflect.DeepEqual(base, got) {
		t.Fatal("invitation answers, origins or events differ")
	}

	clearTeams()
	f.versionSQL(t, "UPDATE workspace_memberships SET role='guest' WHERE workspace_id=? AND user_id=?", ws.ID, f.viewer.ID)
	repairFixtureJournal(t, repo)
	guest := func(c context.Context) []any {
		clearTeams()
		_, err := repo.AcceptInvitationWithChanges(c, unavailable.Token, f.viewer.ID)
		if err == nil || !strings.Contains(err.Error(), "No team is available") {
			t.Fatalf("unavailable guest team: %v", err)
		}
		return append(accept(c, invite("guest", a, b), []string{a, b}), err.Error())
	}
	if !reflect.DeepEqual(guest(old), guest(ctx)) {
		t.Fatal("guest invitation differs")
	}

	// Both children are still present. A restored parent takes the first
	// child's origin. An existing parent keeps its own.
	f.versionSQL(t, "UPDATE team_memberships SET origin='sync' WHERE workspace_id=? AND team_id=? AND user_id=?", ws.ID, a, f.viewer.ID)
	repairFixtureJournal(t, repo)
	promote := func(c context.Context, probes int, origin string) {
		t.Helper()
		reads := 0
		c = store.WithSQLStatementArgsObserverForTesting(c, func(q string, args []any) {
			if strings.HasPrefix(q, "SELECT role FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?") && args[1] == parent {
				reads++
			}
		})
		if err := repo.UpdateMemberRole(c, ws.ID, f.viewer.ID, "member"); err != nil || reads != probes {
			t.Fatalf("promotion with %d parent reads: %v", reads, err)
		}
		member(f.viewer.ID, parent, true, origin)
		if err := repo.UpdateMemberRole(ctx, ws.ID, f.viewer.ID, "guest"); err != nil {
			t.Fatal(err)
		}
	}
	promote(old, 2, domain.TeamMemberOriginSync)
	f.versionSQL(t, "DELETE FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?", ws.ID, parent, f.viewer.ID)
	repairFixtureJournal(t, repo)
	promote(ctx, 1, domain.TeamMemberOriginSync)
	f.versionSQL(t, "UPDATE team_memberships SET origin='manual' WHERE workspace_id=? AND team_id=? AND user_id=?", ws.ID, parent, f.viewer.ID)
	repairFixtureJournal(t, repo)
	promote(old, 2, domain.TeamMemberOriginManual)
	promote(ctx, 1, domain.TeamMemberOriginManual)

	input := domain.ApplicationInstallation{ClientID: "join-test", Name: "Join test", InstalledBy: f.data.Viewer.ID, Scopes: []string{"read"}, TeamIDs: []string{a}, Active: true}
	initial, err := repo.InstallApplication(ctx, ws.URLKey, input, "")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{ws.URLKey, initial.UserID})
	install := func(c context.Context) []any {
		t.Helper()
		var app domain.ApplicationInstallation
		effects := f.effects(t, func() {
			request := input
			request.TeamIDs = []string{b, archived, a, b}
			var err error
			app, err = repo.InstallApplication(c, ws.URLKey, request, "")
			if err != nil || !slices.Equal(app.TeamIDs, []string{a, b, archived}) || slices.Contains(app.GrantedTeamIDs, archived) {
				t.Fatalf("selected %v granted %v: %v", app.TeamIDs, app.GrantedTeamIDs, err)
			}
			key := store.RecordKey{Kind: "users", ID: app.UserID}
			version, deleted, err := repo.RecordVersion(c, ws.URLKey, key)
			if err != nil || deleted || version == "" {
				t.Fatalf("application version %q: %v", version, err)
			}
			request.TeamIDs = []string{a, b, "missing"}
			if _, err := repo.InstallApplication(c, ws.URLKey, request, ""); !errors.Is(err, store.ErrAuthForbidden) {
				t.Fatalf("missing team: %v", err)
			}
			request.TeamIDs, request.InstalledBy = []string{a, b}, f.viewer.ID
			if _, err := repo.InstallApplication(c, ws.URLKey, request, ""); !errors.Is(err, store.ErrAuthForbidden) {
				t.Fatalf("installer role: %v", err)
			}
			if v, d, err := repo.RecordVersion(c, ws.URLKey, key); err != nil || d || v != version {
				t.Fatal("refusal changed application user")
			}
		})
		for _, id := range []string{a, b, archived, parent} {
			member(app.UserID, id, id != parent, domain.TeamMemberOriginManual)
		}
		if len(effects) != 1 {
			t.Fatalf("installation events: %d", len(effects))
		}
		app.UpdatedAt = time.Time{}
		return []any{app, effects}
	}
	base = install(old)
	if _, err := repo.InstallApplication(ctx, ws.URLKey, input, ""); err != nil {
		t.Fatal(err)
	}
	if got := install(ctx); !reflect.DeepEqual(got, base) {
		t.Fatal("application answer or events differ")
	}
}
