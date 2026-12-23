package store

import (
	"database/sql"
	"errors"
	"strconv"
	"testing"

	"flow/api/internal/domain"
)

// A team grant commits separately from its audit. Catch up at that boundary,
// then revoke it without replacing the session or changing the project image.
func TestProjectSplitMembershipEpochReuse(t *testing.T) {
	f, writer, _, ws := completeProjectInsertFixture(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	member, token := rotationMember(t, f, false)
	team := domain.Team{ID: "epoch-private", Key: "EPV", Name: "Private", Private: true}
	owner := ContextWithActor(ctx, f.data.Viewer)
	err := writer.CreateTeamRecords(owner, ws, map[string]any{"private": true}, TeamCreateWrite{TeamID: team.ID}, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, team)
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, Access: "private"}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(view *SQLiteStore, visible bool) AccessContext {
		t.Helper()
		user, _, err := view.AuthenticatePointReadSession(ctx, token)
		if err != nil || user.ID != member.ID {
			t.Fatalf("session identity changed: %v", err)
		}
		access, err := view.ResolveAccess(ctx, ws, user.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := view.TeamRecordForAccess(ctx, access, team.ID)
		if visible && (err != nil || got.ID != team.ID) || !visible && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("private team visible=%t want=%t err=%v", got.ID == team.ID, visible, err)
		}
		return access
	}
	state := func(view *SQLiteStore) PeerWorkspaceState {
		t.Helper()
		current, err := view.WorkspacePeerState(ctx, ws)
		if err != nil || current.WorkspaceID != id || current.Pending {
			t.Fatalf("unsettled workspace: %+v err=%v", current, err)
		}
		return current
	}
	for _, grant := range []bool{true, false} {
		// Separate cold copies keep the page and reload tests independent.
		pageView := coldIncrementalReloadedView(t, f, ws)
		peer := coldIncrementalReloadedView(t, f, ws)
		previous := resolve(peer, !grant)
		before := state(peer)
		if !before.Current || !state(pageView).Current {
			t.Fatal("missing exact phase-five baseline")
		}
		change, err := writer.ChangeTeamMembership(owner, TeamMembershipChangeRequest{
			WorkspaceID: id, TeamID: team.ID, UserID: member.ID, Member: grant, Role: "member",
		})
		if err != nil || len(change.Changes) != 1 {
			t.Fatalf("grant=%t changes=%v err=%v", grant, change.Changes, err)
		}
		after := state(peer)
		oldEpoch, oldErr := strconv.ParseInt(before.AuthzEpoch, 10, 64)
		newEpoch, newErr := strconv.ParseInt(after.AuthzEpoch, 10, 64)
		if oldErr != nil || newErr != nil || newEpoch <= oldEpoch || after.Head <= before.Head ||
			before.MetadataRevision != after.MetadataRevision || after.Current || state(pageView).Current {
			t.Fatalf("expected an authorization-only change: before=%+v after=%+v", before, after)
		}
		checkAccess := func() {
			t.Helper()
			if _, err := peer.TeamRecordForAccess(ctx, previous, team.ID); !errors.Is(err, ErrAuthForbidden) {
				t.Fatalf("stale authorization survived grant=%t: %v", grant, err)
			}
			resolve(peer, grant)
		}
		checkAccess()

		page, err := pageView.ReadCommittedChanges(ctx, id, strconv.FormatInt(before.Head, 10), 100, MetadataRecordPageMaxBytes)
		if err != nil || page.ResyncRequired || page.HasMore || len(page.Transactions) == 0 || page.Next != strconv.FormatInt(after.Head, 10) {
			t.Fatalf("missing membership interval grant=%t: %v", grant, err)
		}
		checkCurrent := func(view *SQLiteStore, path string) {
			t.Helper()
			now := state(view)
			if !now.Current || now.InstalledPolicyHead != after.Head || now.AuthzEpoch != after.AuthzEpoch {
				t.Errorf("%s grant=%t unverified boundary: %+v", path, grant, now)
			}
			resolve(view, grant)
			coldIncrementalAssertExact(t, f, view, ws, path)
		}
		if applied, err := pageView.ApplyCommittedPage(ctx, id, page); err != nil || applied != page.Next {
			t.Errorf("page grant=%t applied=%q err=%v", grant, applied, err)
		} else {
			checkCurrent(pageView, "page")
		}

		var trace WorkspaceReloadTrace
		full, locked := residentReloadFulls.Load(), lockedFullReloads.Load()
		err = peer.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), ws)
		if err != nil || trace.FullAttempts != 0 || residentReloadFulls.Load() != full || lockedFullReloads.Load() != locked {
			t.Errorf("reload grant=%t trace=%+v err=%v", grant, trace, err)
		}
		checkAccess()
		checkCurrent(peer, "reload")
	}
}

func TestProjectSplitMembershipEpochRace(t *testing.T) {
	f, writer, _, ws := completeProjectInsertFixture(t)
	ctx, id := t.Context(), f.data.Workspace.ID
	member, token := rotationMember(t, f, false)
	team := domain.Team{ID: "epoch-race", Key: "ERC", Name: "Race", Private: true}
	owner := ContextWithActor(ctx, f.data.Viewer)
	if err := writer.CreateTeamRecords(owner, ws, map[string]any{"private": true}, TeamCreateWrite{TeamID: team.ID}, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, team)
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, Access: "private"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer := coldIncrementalReloadedView(t, f, ws)
	before, err := peer.WorkspacePeerState(ctx, ws)
	if err != nil || !before.Current {
		t.Fatal("baseline", err)
	}
	set := func(grant bool) {
		t.Helper()
		if _, err := writer.ChangeTeamMembership(owner, TeamMembershipChangeRequest{WorkspaceID: id, TeamID: team.ID, UserID: member.ID, Member: grant, Role: "member"}); err != nil {
			t.Fatal(err)
		}
	}
	set(true)
	user, _, err := peer.AuthenticatePointReadSession(ctx, token)
	if err != nil || user.ID != member.ID {
		t.Fatal("session", err)
	}
	access, err := peer.ResolveAccess(ctx, ws, user.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.TeamRecordForAccess(ctx, access, team.ID); err != nil {
		t.Fatal(err)
	}
	revoked := false
	hook := func() {
		if !revoked {
			revoked = true
			set(false)
		}
	}
	old := residentReloadBeforeInstall.Swap(&hook)
	defer residentReloadBeforeInstall.Store(old)
	if err := peer.tryReloadKnownPublication(WithPeerInstall(ctx), ws, true); !errors.Is(err, errResidentReloadRace) || !revoked {
		t.Fatalf("lost race not detected: revoked=%v err=%v", revoked, err)
	}
	state, err := peer.WorkspacePeerState(ctx, ws)
	if err != nil || state.Current || state.InstalledPolicyHead != before.InstalledPolicyHead {
		t.Fatalf("installed stale grant: %+v %v", state, err)
	}
	if _, err := peer.TeamRecordForAccess(ctx, access, team.ID); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("old grant survived: %v", err)
	}
	var trace WorkspaceReloadTrace
	if err := peer.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), ws); err != nil || trace.FullAttempts != 0 {
		t.Fatalf("catch-up after race: %+v %v", trace, err)
	}
	state, err = peer.WorkspacePeerState(ctx, ws)
	if err != nil || !state.Current || state.InstalledPolicyHead != state.Head {
		t.Fatalf("inexact recovery: %+v %v", state, err)
	}
}
