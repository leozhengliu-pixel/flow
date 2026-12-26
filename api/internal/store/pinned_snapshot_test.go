package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestPinnedSnapshotStampLifetime(t *testing.T) {
	_, view, ws := coldIncrementalFixture(t)
	for _, finish := range []string{"End", "Close"} {
		t.Run(finish, func(t *testing.T) {
			snap, err := view.BeginIssueReadSnapshot(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			ctx, tx := snap.Context(), snap.tx
			defer func() {
				if snap.ctx != nil {
					snap.Close()
				}
			}()
			binding, epoch, err := view.directorySnapshot(ctx, ws, "member")
			if err != nil || binding.reader != tx || epoch == "" {
				t.Fatalf("open directory snapshot: %v", err)
			}
			other := &issueSnapshotState{tx: &sqlTx{}}
			other.open.Store(true)
			mixed := context.WithValue(ctx, issueSnapshotStateKey{binding}, other)
			for _, reader := range []*sqlTx{nil, tx} {
				if stamp, got, ok := view.pinnedSnapshotStamp(ctx, reader, ws); !ok || stamp != binding.stamp || got != epoch {
					t.Fatal("open snapshot did not supply its stamp and epoch")
				}
				if _, _, ok := view.pinnedSnapshotStamp(mixed, reader, ws); ok {
					t.Error("accepted state from another transaction")
				}
			}
			if _, _, ok := view.pinnedSnapshotStamp(ctx, other.tx, ws); ok {
				t.Error("accepted another reader")
			}
			if finish == "End" {
				if _, err := snap.End(); err != nil {
					t.Fatal(err)
				}
			} else {
				snap.Close()
			}
			for _, reader := range []*sqlTx{nil, tx} {
				if _, _, ok := view.pinnedSnapshotStamp(ctx, reader, ws); ok {
					t.Error("accepted a stamp after snapshot completion")
				}
			}
			if _, _, err := view.directorySnapshot(ctx, ws, "member"); !errors.Is(err, sql.ErrTxDone) {
				t.Errorf("ordinary directory read after %s: got %v, want sql.ErrTxDone", finish, err)
			}
		})
	}
}

func TestBrowserSessionPrincipalGuards(t *testing.T) {

	f, view, ws := coldIncrementalFixture(t)
	wsID := f.data.Workspace.ID
	member, token := rotationMember(t, f, true)

	// Add member to a second private team so the unfiltered membership has 2 teams.
	team2 := domain.Team{ID: "guard-team-2", Name: "Guard Private", Key: "GP2", Private: true}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.guard_team", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, team2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,'member',?)`,
		wsID, team2.ID, member.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	view = coldIncrementalReloadedView(t, f, ws)

	// (a) Application actor IDs are ignored by BindBrowserSession and never hit the snapshot cache.
	appSnap, err := view.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	appSnap.BindBrowserSession("app_test_actor", token)
	if appSnap.state.matchesBrowserActor("app_test_actor") || appSnap.state.matchesBrowserToken(tokenHash(token)) {
		t.Fatal("BindBrowserSession must reject app_ actors")
	}
	appSnap.Close()

	// (b) Filtered/mutated caller TeamMembers never corrupt the unfiltered copy
	// cached on the snapshot for IssueQueryAccess / ResolveProjectDirectoryAccess.
	snap, err := view.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	snap.BindBrowserSession(member.ID, token)

	// First read populates cached unfiltered principal (2 teams) via ResolveProjectDirectoryAccess.
	if _, err := view.ResolveProjectDirectoryAccess(snap.Context(), ws, member.ID, nil); err != nil {
		t.Fatal(err)
	}
	// Mutate a returned copy from principalFor to simulate downstream filtering.
	_, _, gotMembers, ok := snap.state.principalFor(member.ID)
	if !ok || len(gotMembers) < 2 {
		t.Fatalf("expected >=2 cached teams, ok=%t len=%d", ok, len(gotMembers))
	}
	gotMembers[0].TeamID = "mutated-team"
	gotMembers = gotMembers[:1]
	_ = gotMembers

	// IssueQueryAccess in the same snapshot must still see the intact unfiltered 2-team list!
	meta, queryAccess, err := view.IssueQueryAccess(snap.Context(), ws, member.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(queryAccess.VisibleTeamIDs, f.data.Teams[0].ID) || !slices.Contains(queryAccess.VisibleTeamIDs, team2.ID) {
		t.Errorf("unfiltered teams lost after caller slice mutation: visible=%v metaTeams=%v", queryAccess.VisibleTeamIDs, meta.TeamMembers)
	}

	// (c) CheckSessionDuration caches row for (member.ID, token);
	// WriteAuthority for the same (member.ID, token) reuses it, while a
	// mismatched actor with the same token refuses ErrAuthForbidden!
	if err := view.CheckSessionDuration(snap.Context(), token, 30); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := snap.state.sessionFor(tokenHash(token), member.ID); !ok {
		t.Fatal("missing session")
	}
	if _, _, ok := snap.state.sessionFor(tokenHash("other"), member.ID); ok {
		t.Fatal("different token matched")
	}
	auth, err := snap.WriteAuthority(member.ID, token, 30*24*time.Hour, nil)
	if err != nil || auth == nil {
		t.Fatalf("WriteAuthority with matching browser session failed: %v", err)
	}
	if _, err := snap.WriteAuthority("other-user-id", token, 30*24*time.Hour, nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("WriteAuthority with mismatched actor returned %v, want ErrAuthForbidden", err)
	}
}

func TestKeepPolicyStampGuards(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()

	base, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Release()
	beforeStamp, _, ok := view.residentStamp(ws)
	if !ok || beforeStamp != base.Stamp() {
		t.Fatalf("unexpected initial stamp: ok=%t resident=%+v base=%+v", ok, beforeStamp, base.Stamp())
	}

	// (a) Candidate with all policy fields pointer-identical advances r.stamps.
	nextStamp := copyStamp{workspaceID: beforeStamp.workspaceID, revision: beforeStamp.revision + 1}
	samePolicy, err := base.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
		return nil, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := samePolicy.setPublicationStamp(nextStamp, nextStamp, false, true); err != nil {
		t.Fatal(err)
	}
	retired := view.swapLogicalCandidate(ws, samePolicy, base, nil, swapExact, false)
	if retired != nil {
		retired.Release()
	}
	afterStamp, applied, ok := view.residentStamp(ws)
	if !ok || afterStamp != nextStamp || applied != 0 {
		t.Fatalf("expected stamp %+v applied=0: got stamp=%+v applied=%d ok=%t", nextStamp, afterStamp, applied, ok)
	}

	// (b) Candidate with a changed policy field (workspaceSettings replaced) must not advance r.stamps.
	policyStamp := copyStamp{workspaceID: nextStamp.workspaceID, revision: nextStamp.revision + 1}
	changedPolicy, err := samePolicy.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == "workspaceSettings" {
			settings := f.data.WorkspaceSettings
			settings.RequireTwoFactor = !settings.RequireTwoFactor
			return metadataAggregateNativeNode{value: reflect.ValueOf(settings)}, true, nil
		}
		return nil, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := changedPolicy.setPublicationStamp(policyStamp, policyStamp, false, true); err != nil {
		t.Fatal(err)
	}
	retired = view.swapLogicalCandidate(ws, changedPolicy, samePolicy, nil, swapExact, false)
	if retired != nil {
		retired.Release()
	}
	unchangedStamp, _, _ := view.residentStamp(ws)
	if unchangedStamp != nextStamp {
		t.Fatalf("policy-changing candidate must not advance resident stamp: got=%+v want=%+v", unchangedStamp, nextStamp)
	}

	// (c) Candidate marked behind must not advance r.stamps even when policy fields match.
	behindStamp := copyStamp{workspaceID: policyStamp.workspaceID, revision: policyStamp.revision + 1}
	behindCand, err := changedPolicy.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
		return nil, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := behindCand.setPublicationStamp(behindStamp, behindStamp, true, false); err != nil {
		t.Fatal(err)
	}
	retired = view.swapLogicalCandidate(ws, behindCand, changedPolicy, nil, swapExact, false)
	if retired != nil {
		retired.Release()
	}
	stillStamp, _, _ := view.residentStamp(ws)
	if stillStamp != nextStamp {
		t.Fatalf("behind candidate must not advance resident stamp: got=%+v want=%+v", stillStamp, nextStamp)
	}
}
