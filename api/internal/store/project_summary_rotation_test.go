package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

const rotationPeerKey, rotationPeerName = "ci-key-1", "peer changed before member edit"

// A member has a valid session and membership before their first write, even
// when the directory sync has not happened yet. In both cases the last editor
// was the owner. Keep the account viewer distinct from the workspace viewer.
func TestProjectScopedSummaryRotation(t *testing.T) {
	for _, mode := range []string{"existing-user", "missing-user", "existing-user-exact", "missing-user-exact", "existing-user-race", "existing-user-project-race"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			id, team := f.data.Workspace.ID, f.data.Teams[0].ID
			existing := strings.HasPrefix(mode, "existing-user")
			actor, token := rotationMember(t, f, existing)
			view := coldIncrementalReloadedView(t, f, ws)
			if err := view.checkResidentMutationCopy(ctx, ws); err != nil {
				t.Fatal(err)
			}
			keyRace := mode == "existing-user-race"
			renameKey := func() {
				if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "api_key.updated", rotationPeerKey, nil, func(data *domain.Bootstrap) error {
					for i := range data.APIKeys {
						if data.APIKeys[i].ID == rotationPeerKey {
							data.APIKeys[i].Name = rotationPeerName
							if keyRace {
								// A rename alone does not guarantee an epoch advance.
								// Change an explicit policy field in the same edit.
								data.APIKeys[i].Scopes = []string{"read", "write"}
							}
							return nil
						}
					}
					return errors.New("missing peer key")
				}); err != nil {
					t.Fatal(err)
				}
				if err := view.checkResidentMutationCopy(ctx, ws); !errors.Is(err, errMutationCopyStale) {
					t.Fatalf("expected a behind replica, got %v", err)
				}
			}
			exact, race := strings.HasSuffix(mode, "-exact"), strings.HasSuffix(mode, "-race")
			projectRace := mode == "existing-user-project-race"
			const otherID = "ci-project-08"
			var peer *SQLiteStore
			if projectRace {
				peer = coldIncrementalReloadedView(t, f, ws)
			}
			if !race {
				renameKey()
			}
			if exact {
				view = coldIncrementalReloadedView(t, f, ws)
			}
			policyBefore, _, knownBefore := view.residentStamp(ws)
			before := readSummaryRotation(t, f, actor, existing, !race)
			afterPeer := before
			wantCalls := 1
			if !resourceWireEqual(before.viewer, f.data.Viewer) || before.viewer.ID == actor.ID || !resourceWireEqual(before.account, view.viewer) {
				t.Fatal("unexpected initial workspace or account viewer")
			}
			var locks, calls int
			var callbackTeam bool
			var published []domain.RealtimeEvent
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				return apply()
			}))
			view.SetRealtimeSink(func(workspace string, e domain.RealtimeEvent) {
				if workspace != ws {
					t.Error("published to a different workspace")
				}
				published = append(published, e)
			})
			var reload WorkspaceReloadTrace
			write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
			write = WithAuditRequest(write, AuditRequest{UserID: actor.ID, ActorType: AuditActorUser, ActorID: actor.ID})
			write, trace := startMutationTrace(WithWorkspaceReloadTrace(write, &reload))
			full, delta, decodes := residentReloadFulls.Load(), residentReloadIncrementals.Load(), view.WorkspaceMetadataDecodes()
			const summary = "member after owner"
			err := editSummary(write, view, ws, summary, func(data *domain.Bootstrap) error {
				calls++
				if race && calls == 1 {
					if keyRace {
						renameKey()
					} else if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), peer, ws, otherID, "peer", nil); err != nil {
						return err
					}
					afterPeer = readSummaryRotation(t, f, actor, existing, keyRace)
					advance := afterPeer.epoch - before.epoch
					t.Logf("peer epoch delta=%d", advance)
					if keyRace && advance != 1 || projectRace && advance != 0 {
						t.Fatalf("unexpected peer epoch advance %d", advance)
					}
					if advance != 0 {
						wantCalls++
					}
				}
				callbackTeam = slices.Contains(data.ViewerTeamIDs, team)
				if !resourceWireEqual(data.Viewer, actor) || data.ViewerRole != "member" || !slices.ContainsFunc(data.Users, func(u domain.User) bool { return resourceWireEqual(u, actor) }) {
					return errors.New("callback missing current member, role or directory entry")
				}
				return nil
			})
			full, delta, decodes = residentReloadFulls.Load()-full, residentReloadIncrementals.Load()-delta, view.WorkspaceMetadataDecodes()-decodes
			var reasons []string
			for _, stage := range trace.stages {
				if strings.HasPrefix(stage.name, "summary-fallback-") {
					reasons = append(reasons, stage.name)
				}
			}
			t.Logf("fallback=%v locks=%d full=%d delta=%d decodes=%d reload=%+v callbacks=%d published=%d callbackTeam=%t", reasons, locks, full, delta, decodes, reload, calls, len(published), callbackTeam)
			if err != nil {
				t.Fatal(err)
			}

			after := readSummaryRotation(t, f, actor, true, !projectRace)
			if projectRace {
				requirePointResources(t, documentPointStoredProject(t, f, otherID), "peer")
			}
			t.Logf("version deltas root=%d project=%d member=%d owner=%d usersField=%d epoch=%d viewerChanged=%t accountChanged=%t",
				after.root-before.root, after.project-before.project, after.member-before.member, after.owner-before.owner, after.usersField-before.usersField, after.epoch-afterPeer.epoch,
				!resourceWireEqual(before.viewer, after.viewer), !resourceWireEqual(before.account, after.account))
			wantViewer, wantRoot := before.viewer, before.root
			if !resourceWireEqual(after.viewer, wantViewer) || !resourceWireEqual(after.account, before.account) {
				t.Fatal("unexpected workspace viewer or account change")
			}
			if after.root != wantRoot || after.project != before.project+1 || after.owner != before.owner {
				t.Fatal("unexpected workspace, project or owner version")
			}
			if existing && (after.member != before.member || after.usersField != before.usersField || after.epoch != afterPeer.epoch) ||
				!existing && (after.member != 1 || after.usersField != before.usersField+1 || after.epoch != before.epoch+1) {
				t.Fatal("unexpected member version or authorization epoch")
			}
			policy, ok := view.storedWorkspace(ws)
			if !ok || !resourceWireEqual(policy.Viewer, wantViewer) {
				t.Fatal("installed policy has the wrong viewer")
			}
			// A new directory entry affects unselected user defaults.
			// Only a pre-existing member can certify this partial update.
			exact = exact && existing
			state, err := view.WorkspacePeerState(ctx, ws)
			if err != nil || state.Current != exact {
				t.Fatalf("peer freshness=%t want=%t err=%v", state.Current, exact, err)
			}
			source, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			stamp, _, known := view.residentStamp(ws)
			// An exact project-only edit keeps the policy current. After a
			// raced one it stays at its revision. A first insertion replaces
			// the policy and the source together.
			wantStamp := source.Stamp()
			if existing && !exact {
				wantStamp = policyBefore
			}
			if !knownBefore || !known || stamp != wantStamp || source.behind.Load() == exact || (source.Stamp().revision >= 0) != exact {
				t.Fatalf("inconsistent policy and source, want exact=%t: policy=%+v want=%+v known=%t/%t source=%+v behind=%t", exact, stamp, wantStamp, knownBefore, known, source.Stamp(), source.behind.Load())
			}
			image, err := source.Select(ctx, MetadataRecordScope{Read: []RecordKey{{"users", actor.ID}}}, 1<<20)
			if err != nil || !resourceWireEqual(image.Viewer, wantViewer) || len(image.Users) != 1 || !resourceWireEqual(image.Users[0], actor) {
				t.Fatalf("installed actor differs from SQL: %v", err)
			}
			p := documentPointStoredProject(t, f, summaryProjectID)
			if p.Summary != summary || p.Description != "R&D <notes>" || p.Creator == nil || p.Creator.ID != f.data.Viewer.ID {
				t.Fatal("wrong project postimage or creator changed")
			}
			if len(published) != 1 || published[0].ID == "" {
				t.Fatalf("expected one publication with an event ID, got %d", len(published))
			}
			var events, matching int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(CASE WHEN id=? AND actor_id=? THEN 1 END) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?`, published[0].ID, actor.ID, id, summaryProjectID).Scan(&events, &matching); err != nil {
				t.Fatal(err)
			}
			if !callbackTeam || calls != wantCalls || events != 1 || matching != 1 {
				t.Fatalf("callbacks=%d want=%d events=%d matching actor=%d published=%d", calls, wantCalls, events, matching, len(published))
			}
			e := published[0]
			var body struct{ Entity domain.Project }
			if e.ActorID != actor.ID || e.Type != "project.updated" || e.AggregateID != summaryProjectID ||
				json.Unmarshal(e.Payload, &body) != nil || body.Entity.ID != summaryProjectID || body.Entity.Summary != summary {
				t.Fatal("wrong realtime actor or project postimage")
			}
			if locks != 0 || delta != 0 || full != 0 || decodes != 0 || reload.DeltaAttempts != 0 || reload.FullAttempts != 0 || reload.LockedReload != 0 {
				t.Fatal("member rotation coordinated or reloaded the workspace")
			}
		})
	}
}

type summaryRotationState struct {
	viewer, account                                 domain.User
	root, project, member, owner, usersField, epoch int64
}

// Inspect canonical rows independently of the writer's installed image.
func readSummaryRotation(t *testing.T, f scaleFixture, actor domain.User, present, changedKey bool) summaryRotationState {
	t.Helper()
	ctx := t.Context()
	ws, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	live, err := f.authUserByID(ctx, actor.ID)
	if err != nil || !resourceWireEqual(live, actor) {
		t.Fatalf("member account mismatch: %v", err)
	}
	if role, status, err := f.WorkspaceRole(ctx, id, actor.ID); err != nil || role != "member" || status != "active" {
		t.Fatalf("unexpected member role=%s status=%s err=%v", role, status, err)
	}
	if teams, err := f.actorTeamIDs(ctx, id, actor.ID); err != nil || len(teams) != 1 || teams[0] != f.data.Teams[0].ID {
		t.Fatalf("member team scope changed: %v", err)
	}
	var state summaryRotationState
	var account, viewer []byte
	var key string
	if err := f.db.QueryRowContext(ctx, "SELECT last_workspace_key,viewer FROM account_state WHERE id=1").Scan(&key, &account); err != nil || key != ws {
		t.Fatalf("wrong account workspace: %v", err)
	}
	if err := f.db.QueryRowContext(ctx, "SELECT "+f.jsonText("data", "viewer")+" FROM workspace_states WHERE workspace_key=?", ws).Scan(&viewer); err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(account, &state.account) != nil || json.Unmarshal(viewer, &state.viewer) != nil {
		t.Fatal("invalid account or workspace viewer")
	}
	read := func(field, key string, dest any, want bool) {
		t.Helper()
		var raw []byte
		err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", ws, field, key).Scan(&raw)
		if !want && errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err != nil || !want || json.Unmarshal(raw, dest) != nil {
			t.Fatalf("unexpected %s row, want present=%t err=%v", field, want, err)
		}
	}
	var member domain.User
	read("users", actor.ID, &member, present)
	if present && !resourceWireEqual(member, actor) {
		t.Fatal("directory entry differs from the authenticated member")
	}
	var peer domain.APIKey
	read("apiKeys", rotationPeerKey, &peer, true)
	if (peer.Name == rotationPeerName) != changedKey {
		t.Fatal("missing peer edit")
	}
	version := func(field, key string, want bool) int64 {
		t.Helper()
		var v int64
		var deleted int
		err := f.db.QueryRowContext(ctx, "SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field=? AND record_key=?", ws, field, key).Scan(&v, &deleted)
		if !want && errors.Is(err, sql.ErrNoRows) {
			return 0
		}
		if err != nil || !want || deleted != 0 || v < 1 {
			t.Fatalf("unexpected version for %s, want present=%t err=%v", field, want, err)
		}
		return v
	}
	state.root = version("@core", "root", true)
	state.project = version("projects", summaryProjectID, true)
	state.member = version("users", actor.ID, present)
	state.owner = version("users", f.data.Viewer.ID, true)
	if err := f.db.QueryRowContext(ctx, "SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='users'", ws).Scan(&state.usersField); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(ctx, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?", id).Scan(&state.epoch); err != nil {
		t.Fatal(err)
	}
	return state
}

func rotationMember(t *testing.T, f scaleFixture, existing bool) (domain.User, string) {
	t.Helper()
	ctx := t.Context()
	id, team, ws := f.data.Workspace.ID, f.data.Teams[0].ID, f.data.Workspace.URLKey
	actor := scaleUser(t, f.SQLiteStore)
	now := formatStoredTime(time.Now())
	if _, err := f.db.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,'member','active',?,?)`, id, actor.ID, now, now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := f.RemoveMember(cleanup, id, actor.ID); err != nil {
			t.Error(err)
		}
	})
	if _, err := f.db.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,'member',?,?)`, id, team, actor.ID, now, domain.TeamMemberOriginInvitation); err != nil {
		t.Fatal(err)
	}
	_, token, err := f.createSession(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	if existing {
		if n, err := f.syncMemberDirectory(ctx, ws, actor.ID); err != nil || n != 1 {
			t.Fatalf("directory sync added=%d err=%v", n, err)
		}
	}
	return actor, token
}

func TestProjectScopedSummaryRotationRevoked(t *testing.T) {
	for _, mode := range []string{"existing-user", "missing-user", "profile", "logout"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			existing := mode == "existing-user"
			actor, token := rotationMember(t, f, existing)
			view := coldIncrementalReloadedView(t, f, ws)
			write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
			write = WithAuditRequest(write, AuditRequest{UserID: actor.ID, ActorType: AuditActorUser, ActorID: actor.ID})
			var calls, events, locks int
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				return apply()
			}))
			view.SetRealtimeSink(func(string, domain.RealtimeEvent) { events++ })
			err := editSummary(write, view, ws, "must not commit", func(data *domain.Bootstrap) error {
				calls++
				if calls > 1 {
					t.Fatal("retried with invalidated member")
				}
				switch mode {
				case "logout":
					return f.Logout(ctx, token)
				case "profile":
					_, err := f.db.ExecContext(ctx, "UPDATE auth_users SET display_name=? WHERE id=?", "new profile", actor.ID)
					return err
				default:
					_, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, actor.ID)
					return err
				}
			})
			want := ErrAuthForbidden
			if mode == "profile" {
				want = ErrResourceAccessChanged
			}
			if !errors.Is(err, want) || calls != 1 || events != 0 || locks != 0 {
				t.Fatalf("err=%v callbacks=%d published=%d locks=%d", err, calls, events, locks)
			}
			var viewer string
			var users, persisted int
			if err := f.db.QueryRowContext(ctx, "SELECT "+f.jsonText("data", "viewer.id")+" FROM workspace_states WHERE workspace_key=?", ws).Scan(&viewer); err != nil {
				t.Fatal(err)
			}
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='users' AND record_key=?", ws, actor.ID).Scan(&users); err != nil {
				t.Fatal(err)
			}
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?", f.data.Workspace.ID, summaryProjectID).Scan(&persisted); err != nil {
				t.Fatal(err)
			}
			if viewer != f.data.Viewer.ID || (users == 1) != existing || persisted != 0 || documentPointStoredProject(t, f, summaryProjectID).Summary != "" {
				t.Fatal("rejected edit changed viewer, directory, project or event log")
			}
		})
	}
}

// Updating account display fields does not update the workspace directory.
// An already stale directory must be refreshable by the authenticated edit.
// In contrast, a profile changed during the callback must abort that write.
func TestProjectScopedSummaryRotationProfileRefresh(t *testing.T) {
	for _, change := range []string{"profile", "confirmed address", "new address"} {
		t.Run(change, func(t *testing.T) { testSummaryRotationRefresh(t, change) })
	}
}

func testSummaryRotationRefresh(t *testing.T, change string) {
	f, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	actor, token := rotationMember(t, f, true)
	var err error
	switch change {
	case "profile":
		_, err = f.UpdateProfile(ctx, actor.ID, "new display", "new username", "")
	case "confirmed address":
		// As VerifyEmail stores it, in either direction.
		verified := any(formatStoredTime(time.Now()))
		if actor.EmailVerified {
			verified = nil
		}
		_, err = f.db.ExecContext(ctx, "UPDATE auth_users SET email_verified_at=? WHERE id=?", verified, actor.ID)
	case "new address":
		_, err = f.db.ExecContext(ctx, "UPDATE auth_users SET email=? WHERE id=?", actor.ID+"-new@example.test", actor.ID)
	}
	if err != nil {
		t.Fatal(err)
	}
	if actor, err = f.authUserByID(ctx, actor.ID); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
	write = WithAuditRequest(write, AuditRequest{UserID: actor.ID, ActorType: AuditActorUser, ActorID: actor.ID})
	write, trace := startMutationTrace(write)
	var calls, events, locks int
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks++
		return apply()
	}))
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		events++
		if e.ActorID != actor.ID {
			t.Error("wrong publishing actor")
		}
	})
	const summary = "after rename"
	err = editSummary(write, view, ws, summary, func(data *domain.Bootstrap) error {
		calls++
		if !resourceWireEqual(data.Viewer, actor) || !slices.ContainsFunc(data.Users, func(u domain.User) bool { return resourceWireEqual(u, actor) }) {
			return errors.New("stale display in callback")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fallback := slices.ContainsFunc(trace.stages, func(stage mutationStage) bool { return stage.name == "summary-fallback-profile" })
	if calls != 1 || events != 1 || locks != 1 || !fallback {
		t.Fatalf("callbacks=%d published=%d locks=%d profileFallback=%t", calls, events, locks, fallback)
	}
	after := readSummaryRotation(t, f, actor, true, false)
	if !resourceWireEqual(after.viewer, f.data.Viewer) || documentPointStoredProject(t, f, summaryProjectID).Summary != summary {
		t.Fatal("stored viewer changed or project did not persist")
	}
}
