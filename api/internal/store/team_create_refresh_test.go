package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// A creation neither waits for the workspace lock nor for this server to
// catch up. Only a change of what it read runs it again.
func TestTeamCreateIgnoresOtherWriters(t *testing.T) {
	const teamID = "team-private-refresh"
	errTaken := errors.New("team key taken")
	for _, mode := range []string{"current", "peer-project", "partial-project", "no-base", "every-try", "key-taken", "role-lost", "suspended", "forbidden", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			actor := f.data.Viewer
			peer := coldIncrementalReloadedView(t, f, ws)
			const projectID = "project-before-team"
			parentID := f.data.Teams[0].ID
			switch mode {
			case "peer-project", "partial-project":
				creator := view
				if mode == "peer-project" {
					creator = peer
				} else {
					writerPeerChange(t, f, ws, 1)
				}
				if err := pointProjectCreate(ContextWithActor(t.Context(), actor), creator, ws, projectID, nil); err != nil {
					t.Fatal(err)
				}
			case "no-base":
				writerPeerChange(t, f, ws, 1)
				forgetColdPublications(view.metadataResidency, ws)
			case "forbidden":
				actor.ID += "-not-a-member"
			}
			// The role is not part of the installed image, and its second try
			// reads a current one.
			exact := mode == "current" || mode == "role-lost" || mode == "forbidden"
			ctx, cancel := context.WithCancel(ContextWithActor(t.Context(), actor))
			defer cancel()
			var trace WorkspaceReloadTrace
			var locks, callbacks, events int
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				return apply()
			}))
			view.SetWebhookSink(func(workspace string, event domain.DomainEvent) {
				if workspace == ws && event.Type == "team.created" && event.AggregateID == teamID {
					events++
				}
			})
			membership := func(set string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_memberships SET "+set+" WHERE workspace_id=? AND user_id=?", append(args, f.data.Workspace.ID, actor.ID)...); err != nil {
					t.Fatal(err)
				}
			}
			var role string
			err := view.CreateTeamRecords(WithWorkspaceReloadTrace(ctx, &trace), ws, map[string]any{"private": true}, TeamCreateWrite{TeamID: teamID}, func(data *domain.Bootstrap) error {
				callbacks++
				if !view.writeMu.TryLock() {
					t.Error("callback runs under the write lock")
				} else {
					view.writeMu.Unlock()
				}
				if data.Viewer.ID != actor.ID || data.Workspace.ID != f.data.Workspace.ID || len(data.Teams) == 0 {
					t.Error("incorrect callback inputs")
				}
				role = data.ViewerRole
				// Everything below commits between admission and this commit.
				switch mode {
				case "every-try":
					writerPeerChange(t, f, ws, 10+callbacks)
					if err := pointProjectCreate(ContextWithActor(t.Context(), actor), peer, ws, fmt.Sprintf("project-during-team-%d", callbacks), nil); err != nil {
						t.Error(err)
					}
				case "key-taken":
					if domain.TeamKeyTaken(data, "PRVRIG", teamID) {
						return errTaken
					}
					if err := peer.CreateTeamRecords(ContextWithActor(t.Context(), actor), ws, nil, TeamCreateWrite{TeamID: "team-winner"}, func(data *domain.Bootstrap) error {
						data.Teams = append(data.Teams, domain.Team{ID: "team-winner", Name: "Winner", Key: "PRVRIG"})
						return nil
					}); err != nil {
						t.Error(err)
					}
				case "role-lost":
					if callbacks == 1 {
						membership("role=?", "member")
					}
				case "suspended":
					membership("status=?", "suspended")
				case "canceled":
					cancel()
				}
				settings := data.TeamSettings[parentID]
				settings.TeamID, settings.Access = teamID, "private"
				data.TeamSettings[teamID] = settings
				data.Teams = append(data.Teams, domain.Team{ID: teamID, Name: "Private probe", Key: "PRVRIG", Private: true})
				return nil
			})
			var wantErr error
			wantCallbacks, wantEvents := 1, 1
			switch mode {
			case "key-taken":
				wantErr, wantCallbacks, wantEvents = errTaken, 2, 0
			case "role-lost":
				// The callback decides again with the role the actor has now.
				wantCallbacks = 2
				if role != "member" {
					t.Fatalf("second callback saw role %q", role)
				}
			case "suspended":
				wantErr, wantEvents = ErrAuthForbidden, 0
			case "forbidden":
				wantErr, wantCallbacks, wantEvents = ErrAuthForbidden, 0, 0
			case "canceled":
				wantErr, wantEvents = context.Canceled, 0
			}
			if !errors.Is(err, wantErr) || callbacks != wantCallbacks || events != wantEvents {
				t.Fatalf("err=%v callbacks=%d events=%d", err, callbacks, events)
			}
			if locks != 0 || trace.FullAttempts != 0 || trace.DeltaAttempts != 0 || view.metadataResidency.work.used != 0 {
				t.Fatalf("workspace locks=%d work=%d reloads=%+v", locks, view.metadataResidency.work.used, trace)
			}
			var count int
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='team.created' AND aggregate_id=?", f.data.Workspace.ID, teamID).Scan(&count); err != nil || count != wantEvents {
				t.Fatalf("committed team events=%d err=%v", count, err)
			}
			if wantEvents == 0 {
				return
			}
			served, ok := view.storedWorkspace(ws)
			if !ok || !slices.ContainsFunc(served.Teams, func(team domain.Team) bool { return team.ID == teamID && team.Private }) {
				t.Fatal("this server does not serve the new team")
			}
			if stamp, _, _ := view.residentStamp(ws); !exact && stamp.revision >= 0 {
				t.Fatalf("a server that is behind certified revision %d", stamp.revision)
			}
			refresh := view.RefreshInstalledMetadataSource
			if mode == "no-base" {
				refresh = view.ReloadWorkspace
			}
			if err := refresh(WithColdWork(t.Context(), "team creation test"), ws); err != nil {
				t.Fatal(err)
			}
			stored := coldIncrementalAssertExact(t, f, view, ws, mode)
			if (mode == "peer-project" || mode == "partial-project") && !slices.ContainsFunc(stored.Projects, func(project domain.Project) bool { return project.ID == projectID }) {
				t.Fatal("lost project on team creation")
			}
		})
	}
}

// Below a parent team, a member needs to own that team when the creation
// commits. The metadata can list the members of the teams; a change of a
// membership updates neither that copy nor its version. The writer that holds
// the workspace decides on the same rows when it reads them.
func TestTeamCreateRechecksParentOwner(t *testing.T) {
	type variant struct {
		locked, listed bool
		change         string
	}
	var variants []variant
	for _, listed := range []bool{true, false} {
		for _, change := range []string{"none", "removed-before", "suspended", "left"} {
			variants = append(variants, variant{false, listed, change}, variant{true, listed, change})
		}
		for _, change := range []string{"removed", "demoted", "admin-demoted"} {
			variants = append(variants, variant{false, listed, change})
		}
	}
	for _, test := range variants {
		listed, change := test.listed, test.change
		t.Run(fmt.Sprintf("locked=%t/listed=%t/%s", test.locked, listed, change), func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			peer := coldIncrementalReloadedView(t, f, ws)
			actor, workspaceID, parentID := f.data.Viewer, f.data.Workspace.ID, f.data.Teams[0].ID
			ctx := ContextWithActor(t.Context(), actor)
			role := func(role string) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET role=? WHERE workspace_id=? AND user_id=?", role, workspaceID, actor.ID); err != nil {
					t.Fatal(err)
				}
			}
			member := func(userID, role string, member bool) {
				t.Helper()
				if _, err := peer.ChangeTeamMembership(ctx, TeamMembershipChangeRequest{WorkspaceID: workspaceID, TeamID: parentID, UserID: userID, Member: member, Role: role, SelfLeave: true}); err != nil {
					t.Fatal(err)
				}
			}
			role("admin")
			member(actor.ID, "owner", true)
			if err := f.MutateWorkspace(WithColdWork(ctx, "team member fixture"), ws, "test.team_members", parentID, nil, func(data *domain.Bootstrap) error {
				data.TeamMembers = nil
				if listed {
					data.TeamMembers = []domain.TeamMember{{TeamID: parentID, UserID: actor.ID, Role: "owner"}}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for _, server := range []*SQLiteStore{view, peer} {
				if err := server.RefreshInstalledMetadataSource(ctx, ws); err != nil {
					t.Fatal(err)
				}
			}
			if change == "admin-demoted" {
				member(actor.ID, "owner", false)
			} else {
				role("member")
			}
			// The route reads the memberships before it calls the writer.
			earlier, err := view.ListTeamMembers(ctx, workspaceID)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "removed-before":
				member(actor.ID, "owner", false)
			case "suspended", "left":
				// The team row stays behind.
				query := "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?"
				if change == "left" {
					query = "DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?"
				}
				if _, err := f.db.ExecContext(ctx, query, workspaceID, actor.ID); err != nil {
					t.Fatal(err)
				}
			}
			create := ctx
			if test.locked {
				create = WithProjectResourceCredential(ctx, domain.APIKey{ID: "limited", TeamRestriction: "selected", TeamIDs: []string{parentID}}, nil)
			}
			callbacks := 0
			err = view.CreateTeamRecords(create, ws, nil, TeamCreateWrite{TeamID: "team-below", SourceTeamIDs: []string{parentID}}, func(data *domain.Bootstrap) error {
				callbacks++
				if !isWorkspaceAdminRole(data.ViewerRole) && !slices.ContainsFunc(data.TeamMembers, func(member domain.TeamMember) bool {
					return member.TeamID == parentID && member.UserID == actor.ID && member.Role == "owner"
				}) {
					return ErrAuthForbidden
				}
				if len(data.TeamMembers) == 0 {
					data.TeamMembers = slices.Clone(earlier)
				}
				if callbacks == 1 {
					switch change {
					case "removed":
						member(actor.ID, "owner", false)
					case "demoted":
						if _, err := f.db.ExecContext(ctx, "UPDATE team_memberships SET role='member' WHERE workspace_id=? AND team_id=? AND user_id=?", workspaceID, parentID, actor.ID); err != nil {
							t.Fatal(err)
						}
					case "admin-demoted":
						role("member")
					}
				}
				data.Teams = append(data.Teams, domain.Team{ID: "team-below", Name: "Below", Key: "BELOW"})
				return nil
			})
			wantErr, wantCallbacks, wantEvents := ErrAuthForbidden, 2, 0
			switch change {
			case "none":
				wantErr, wantCallbacks, wantEvents = nil, 1, 1
			case "removed-before":
				wantCallbacks = 1
			case "suspended", "left":
				wantCallbacks = 0
			}
			var events int
			if scanErr := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='team.created' AND aggregate_id='team-below'", workspaceID).Scan(&events); scanErr != nil {
				t.Fatal(scanErr)
			}
			if !errors.Is(err, wantErr) || callbacks != wantCallbacks || events != wantEvents {
				t.Fatalf("err=%v callbacks=%d events=%d", err, callbacks, events)
			}
		})
	}
}

// The creator joins the new team in a second transaction. The server's own
// image can lack the team then: a team it cannot find is read from SQL.
func TestTeamMemberJoinsTeamBeforeRefresh(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	peer := coldIncrementalReloadedView(t, f, ws)
	ctx, actor := ContextWithActor(t.Context(), f.data.Viewer), f.data.Viewer
	parentID := ""
	for _, id := range []string{"team-late-parent", "team-late-child"} {
		if err := peer.CreateTeamRecords(ctx, ws, nil, TeamCreateWrite{TeamID: id, SourceTeamIDs: []string{parentID}}, func(data *domain.Bootstrap) error {
			settings := data.TeamSettings[f.data.Teams[0].ID]
			settings.TeamID, settings.ParentTeamID = id, parentID
			data.TeamSettings[id] = settings
			data.Teams = append(data.Teams, domain.Team{ID: id, Name: id, Key: strings.ToUpper(id[len(id)-3:])})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		parentID = id
	}
	var trace WorkspaceReloadTrace
	join := func(teamID string) (TeamMembershipChangeResult, error) {
		return view.ChangeTeamMembership(WithWorkspaceReloadTrace(ctx, &trace), TeamMembershipChangeRequest{WorkspaceID: f.data.Workspace.ID, TeamID: teamID, UserID: actor.ID, Member: true, Role: "owner"})
	}
	result, err := join("team-late-child")
	if err != nil {
		t.Fatal(err)
	}
	var joined []string
	for _, change := range result.Changes {
		joined = append(joined, change.TeamID+" "+change.TeamKey+" "+change.RoleAfter)
	}
	if want := []string{"team-late-child ILD owner", "team-late-parent ENT member"}; !slices.Equal(joined, want) {
		t.Fatalf("joined %q, want %q", joined, want)
	}
	if _, err := join("team-unknown"); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("unknown team: %v", err)
	}
	if trace.FullAttempts != 0 || trace.DeltaAttempts != 0 {
		t.Fatalf("reloads=%+v", trace)
	}
}

// Compare the callback's complete input with the original full display pass.
// The synthetic warm image includes duplicate and empty directory keys, a
// missing user, stale members and unrelated project and issue references.
func TestTeamCreateDisplayProjection(t *testing.T) {
	for _, mode := range []string{"signed-in", "development", "development-nil", "development-empty"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f, view, ws := coldIncrementalFixture(t)
			image := legacyReferencesData(100)
			image.Workspace = f.data.Workspace
			// Leave an unrelated, unchanged collection as a traversal witness.
			image.Notifications = []domain.Notification{}
			switch mode {
			case "development-nil":
				image.Members = nil
			case "development-empty":
				image.Members = []domain.WorkspaceMember{}
			}
			stamp, _, ok := view.residentStamp(ws)
			if !ok {
				t.Fatal("fixture missing installed stamp")
			}
			source, err := captureMetadataLogicalSource(ctx, image, stamp)
			if err != nil {
				t.Fatal(err)
			}
			view.installMetadataLogicalSource(ws, source)
			request := TeamCreateWrite{TeamID: "new-private-team", SourceTeamIDs: []string{"team"}, Development: mode != "signed-in"}
			start := metadataDisplayRefreshesKept.Load()
			reference, err := view.refreshLegacyDisplayImage(ctx, source)
			if err != nil {
				t.Fatal(err)
			}
			defer reference.Release()
			want, _, err := view.loadTeamCreateInputs(ctx, view.db, reference, ws, request)
			if err != nil {
				t.Fatal(err)
			}
			defer want.close()
			expected := want.data
			domain.EnsureTeamDirectory(&expected)
			snapshotTeamMutation("team.created", request.TeamID, &expected, false)
			if mode == "development" && (len(expected.Members) == 0 || expected.Members[0].User.Name != "Last duplicate user") {
				t.Fatal("reference did not refresh stale member")
			}
			if !request.Development && (expected.Members != nil || expected.Users != nil) {
				t.Fatal("unexpected signed-in member data")
			}
			after := metadataDisplayRefreshesKept.Load()
			if after == start {
				t.Fatal("reference did not inspect an unchanged collection")
			}
			callbacks := 0
			err = view.CreateTeamRecords(ctx, ws, nil, request, func(got *domain.Bootstrap) error {
				callbacks++
				coldDecodeAssertEqual(t, mode, *got, expected)
				return ErrNoMutation
			})
			if err != nil || callbacks != 1 {
				t.Fatalf("err=%v callbacks=%d", err, callbacks)
			}
			if metadataDisplayRefreshesKept.Load() != after {
				t.Fatal("unrelated display pass ran during team creation")
			}
		})
	}
}
