package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestScrubPersonJSONReplacesCopiesOfThePerson(t *testing.T) {
	anonymous := domain.DeletedUserIdentity("usr_pat")
	raw := []byte(`{"id":"issue_1","title":"Fix the login","creator":{"id":"usr_pat","name":"pat","displayName":"Pat Doe","email":"pat@example.com","avatarUrl":"https://example.com/pat.png","active":true},"assignee":{"id":"usr_sam","name":"sam","displayName":"Sam","email":"sam@example.com"},"body":{"type":"mention","attrs":{"id":"usr_pat","label":"Pat Doe"}},"audit":{"userId":"usr_pat","userName":"Pat Doe","userEmail":"pat@example.com"},"estimate":12345678901234567890}`)
	next, changed := ScrubPersonJSON(raw, anonymous, false)
	if !changed {
		t.Fatal("nothing changed")
	}
	text := string(next)
	for _, gone := range []string{"Pat Doe", "pat@example.com", "pat.png"} {
		if strings.Contains(text, gone) {
			t.Fatalf("%q kept: %s", gone, text)
		}
	}
	for _, kept := range []string{"Fix the login", `"displayName":"Sam"`, "sam@example.com", `"id":"usr_pat"`, "12345678901234567890", domain.DeletedUserDisplayName, `"deleted":true`} {
		if !strings.Contains(text, kept) {
			t.Fatalf("%q lost: %s", kept, text)
		}
	}
	// A second pass changes nothing.
	if _, again := ScrubPersonJSON(next, anonymous, false); again {
		t.Fatalf("not idempotent: %s", next)
	}
	// Values that do not name the person, and invalid JSON, stay as they are.
	if _, changed := ScrubPersonJSON([]byte(`{"id":"usr_sam","displayName":"Sam"}`), anonymous, false); changed {
		t.Fatal("another person was rewritten")
	}
	if out, changed := ScrubPersonJSON([]byte(`not json usr_pat`), anonymous, false); changed || string(out) != "not json usr_pat" {
		t.Fatal("invalid JSON was rewritten")
	}
	// Events about the person lose the profile they carry without an id.
	profile, changed := ScrubPersonJSON([]byte(`{"displayName":"Pat Doe","username":"pat","jobTitle":"Engineer","teamId":"team_1"}`), anonymous, true)
	if !changed || strings.Contains(string(profile), "Pat Doe") || strings.Contains(string(profile), "Engineer") || !strings.Contains(string(profile), "team_1") {
		t.Fatalf("profile event = %s", profile)
	}
}

func TestPersonalDataExportJobsAreRateLimited(t *testing.T) {
	repository, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "exports.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	first, created, err := repository.CreatePersonalDataExport(ctx, "usr_admin", now, 24*time.Hour, 2)
	if err != nil || !created || first.Status != PersonalDataExportQueued {
		t.Fatalf("first = %+v %v %v", first, created, err)
	}
	// One at a time: a request while one is pending returns it.
	pending, created, err := repository.CreatePersonalDataExport(ctx, "usr_admin", now, 24*time.Hour, 2)
	if err != nil || created || pending.ID != first.ID {
		t.Fatalf("pending = %+v %v %v", pending, created, err)
	}
	if err := repository.FinishPersonalDataExport(ctx, first.ID, "personal_data_export_x.zip", 10, "", now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	second, created, err := repository.CreatePersonalDataExport(ctx, "usr_admin", now, 24*time.Hour, 2)
	if err != nil || !created {
		t.Fatalf("second = %+v %v %v", second, created, err)
	}
	if err := repository.FinishPersonalDataExport(ctx, second.ID, "", 0, "boom", now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.CreatePersonalDataExport(ctx, "usr_admin", now, 24*time.Hour, 2); !errors.Is(err, ErrPersonalDataExportLimited) {
		t.Fatalf("third = %v, want the limit", err)
	}
	// Another account has its own budget, and cannot read these.
	if _, err := repository.PersonalDataExport(ctx, "usr_other", first.ID); err == nil {
		t.Fatal("another account read the export")
	}
	// Expired downloads are found for purging, then marked expired.
	expired, err := repository.ExpiredPersonalDataExports(ctx, now.Add(2*time.Hour), "", 10)
	if err != nil || len(expired) != 1 || expired[0].ID != first.ID || expired[0].ObjectKey == "" {
		t.Fatalf("expired = %+v %v", expired, err)
	}
	if matched, err := repository.ExpirePersonalDataExport(ctx, expired[0]); err != nil || !matched {
		t.Fatal("expire export", matched, err)
	}
	if item, _ := repository.PersonalDataExport(ctx, "usr_admin", first.ID); item.Status != PersonalDataExportExpired || item.ObjectKey != "" {
		t.Fatalf("after purge = %+v", item)
	}
	// A job withdrawn while it was built (expired by a workspace purge, or
	// deleted with the account) does not record its archive.
	if err := repository.FinishPersonalDataExport(ctx, first.ID, "personal_data_export_late.zip", 10, "", now, now.Add(time.Hour)); !errors.Is(err, ErrPersonalDataExportGone) {
		t.Fatalf("finishing a withdrawn job = %v", err)
	}
	if live, err := repository.LivePersonalDataExports(ctx, []string{"usr_admin", "usr_other"}); err != nil || len(live) != 0 {
		t.Fatalf("live exports = %+v, %v", live, err)
	}
}

func TestWorkspaceErasureStartedPlan(t *testing.T) {
	ctx := t.Context()
	config := journalScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		// Keep planner statistics local to this test.
		config = DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "erasure.db"), MaxOpenConns: 1}
	}
	repo, err := OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	ws, user := idgen.New("ws_"), idgen.New("usr_")
	cleanupEventTimeOrder(t, repo, ws)
	check := func(workspace, person string, want bool) {
		t.Helper()
		var query string
		var args []any
		observed := WithSQLStatementArgsObserverForTesting(ctx, func(q string, a []any) {
			query, args = q, a
		})
		if got, err := repo.WorkspaceErasureStarted(observed, workspace, person); err != nil || got != want {
			t.Fatalf("erasure started in %s for %s = %v, want %v, err=%v", workspace, person, got, want, err)
		}
		if repo.dialect == "sqlite" {
			scaleAssertPlan(t, repo, query, args, "domain_events_aggregate_idx (aggregate_id=?)")
		}
	}
	check(ws, user, false)
	if repo.dialect == "sqlite" {
		// Small workspaces share issue IDs. One workspace grows after the last analysis.
		if _, err := repo.db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<128)
			INSERT INTO domain_events(id,event_type,aggregate_id,payload,created_at,workspace_id,seq)
			SELECT 'seed-'||i,'issue.created','issue_1',x'7B7D','2026-10-01T00:00:00Z','seed-'||i,1 FROM n`); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.db.ExecContext(ctx, "ANALYZE domain_events"); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1024)
			INSERT INTO domain_events(id,event_type,aggregate_id,payload,created_at,workspace_id,seq)
			SELECT 'event-'||i,'issue.updated','issue_'||i,x'7B7D','2026-12-01T00:00:00Z',?,i FROM n`, ws); err != nil {
			t.Fatal(err)
		}
	}
	const stamp = "2026-12-02T00:00:00Z"
	insertLegacyDomainEvent(t, repo, ws, idgen.New("evt_"), "workspace_member.updated", user, stamp, 1025)
	check(ws, user, false)
	insertLegacyDomainEvent(t, repo, ws, idgen.New("evt_"), "workspace_member.erased", user, stamp, 1026)
	check(ws, user, true)
	check(ws, idgen.New("usr_"), false)
	check(idgen.New("ws_"), user, false)
}

func TestErasedMemberCannotRejoinTheWorkspace(t *testing.T) {
	repository, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "erase.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	ctx := context.Background()
	user, _, err := repository.Register(ctx, "Pat Doe", "pat@example.com", "a-long-password")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := repository.BootstrapFor("test-workspace")
	if err := repository.EnsureWorkspaceMembership(ctx, data.Workspace.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	// The account still belongs to a workspace: it is erased from those first.
	if err := repository.EraseAccount(ctx, user.ID); err == nil {
		t.Fatal("an account with memberships was erased")
	}
	if err := repository.ErasePersonFromWorkspace(ctx, "test-workspace", user.ID); err != nil {
		t.Fatal(err)
	}
	if erased, err := repository.ErasedFromWorkspace(ctx, data.Workspace.ID, user.ID); err != nil || !erased {
		t.Fatalf("erased = %v %v", erased, err)
	}
	former, err := repository.BeginFormerMembersRead(ctx, "test-workspace")
	defer former.Close()
	if err != nil || !former.Members()[user.ID] {
		t.Fatalf("erased member missing from former members: %v", err)
	}
	if err := repository.EnsureWorkspaceMembership(ctx, data.Workspace.ID, user.ID); !errors.Is(err, ErrErasedFromWorkspace) {
		t.Fatalf("rejoin = %v", err)
	}
	departed, err := repository.ListDepartedMembers(ctx, data.Workspace.ID, "test-workspace")
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range departed {
		if member.User.ID == user.ID && (member.User.DisplayName != domain.DeletedUserDisplayName || member.User.Email != "") {
			t.Fatalf("departed member keeps their identity: %+v", member.User)
		}
	}
	if err := repository.EraseAccount(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	tombstone, err := repository.UserByID(ctx, user.ID)
	if err != nil || !tombstone.Deleted || tombstone.Email != "" || tombstone.DisplayName != domain.DeletedUserDisplayName || tombstone.Active {
		t.Fatalf("tombstone = %+v %v", tombstone, err)
	}
	// The address is free again.
	if _, _, err := repository.Register(ctx, "Pat Again", "pat@example.com", "a-long-password"); err != nil {
		t.Fatal(err)
	}
}

func TestSoleAdminWorkspaces(t *testing.T) {
	repository, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "admins.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	ctx := context.Background()
	sole, err := repository.SoleAdminWorkspaces(ctx, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := repository.BootstrapFor("test-workspace")
	admins := 0
	for _, user := range data.Users {
		if role, status, err := repository.WorkspaceRole(ctx, data.Workspace.ID, user.ID); err == nil && status == "active" && isWorkspaceAdminRole(role) {
			admins++
		}
	}
	if (admins == 1) != (len(sole) == 1) {
		t.Fatalf("sole admin workspaces = %v with %d admins", sole, admins)
	}
}

func TestAccountWorkspaceChecksLoadPeerCreations(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	for name, lookup := range map[string]func(context.Context, string) ([]string, error){"account": peer.AccountWorkspaces, "sole admin": peer.SoleAdminWorkspaces} {
		key := idgen.New("peer-")
		if _, err := f.CreateWorkspace(ctx, "Other", key, "us"); err != nil {
			t.Fatal(err)
		}
		defer f.DeleteWorkspace(ctx, key)
		keys, err := lookup(ctx, f.data.Viewer.ID)
		if err != nil || !slices.Contains(keys, key) || !peer.HasWorkspace(key) {
			t.Errorf("%s lookup = %v, %v, want loaded %s", name, keys, err, key)
		}
	}
}

func TestAccountWorkspaceChecksAfterPeerRename(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "rename workspace")
	old := idgen.New("before-")
	data, err := f.CreateWorkspace(ctx, "Before", old, "us")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	renamed := data.Workspace
	renamed.URLKey = idgen.New("after-")
	if _, err := f.UpdateWorkspace(ctx, old, renamed); err != nil {
		t.Fatal(err)
	}
	defer f.DeleteWorkspace(ctx, renamed.URLKey)
	if err := peer.ReloadWorkspace(ctx, renamed.URLKey); err != nil {
		t.Fatal(err)
	}
	if !peer.HasWorkspace(old) || !peer.HasWorkspace(renamed.URLKey) {
		t.Fatal("expected both keys on the peer")
	}
	// Both copies have the same ID. Neither lookup should depend on map iteration order.
	for range 128 {
		for _, lookup := range []func(context.Context, string) ([]string, error){peer.AccountWorkspaces, peer.SoleAdminWorkspaces} {
			keys, err := lookup(ctx, f.data.Viewer.ID)
			if err != nil || !slices.Contains(keys, renamed.URLKey) || slices.Contains(keys, old) {
				t.Fatalf("workspace keys %v, %v", keys, err)
			}
		}
	}
}

func TestMemberErasureDeletesInvitationsBeforeMemberships(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	u := originTestMember(t, f.SQLiteStore, f.data, "Erase "+ws)
	inv, err := f.Invite(ctx, ws, f.data.Viewer.ID, u.Email, "member", nil)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	observed := WithSQLStatementObserver(ctx, func(q string) {
		for _, table := range []string{"workspace_invitations", "team_memberships", "workspace_memberships"} {
			if strings.HasPrefix(q, "DELETE FROM "+table+" ") {
				order = append(order, table)
			}
		}
	})
	if err := f.ErasePersonFromWorkspace(observed, f.data.Workspace.URLKey, u.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{"workspace_invitations", "team_memberships", "workspace_memberships"}) {
		t.Errorf("deletion order %v", order)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_invitations WHERE id=?", inv.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("invitation remains", count, err)
	}
	if err := f.EraseAccount(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
}

func TestChatCleanupUsesSessionKeys(t *testing.T) {
	ctx := t.Context()
	for _, repo := range resourceAccessScaleStores(t) {
		ws := repo.data.Workspace.URLKey
		enqueue := func(session, user string) AgentRun {
			t.Helper()
			run, created, err := repo.EnqueueAgentRun(ctx, AgentRunInput{
				WorkspaceKey: ws, SessionID: session, Kind: AgentRunKindChat,
				Principal: mustMarshal(t, map[string]string{"mode": "user", "userId": user}), NotBefore: time.Now().Add(time.Hour),
			})
			if err != nil || !created {
				t.Fatalf("enqueue: created=%v err=%v", created, err)
			}
			return run
		}
		suspend := func(run AgentRun) {
			t.Helper()
			if err := repo.SaveAgentSessionState(ctx, AgentSessionState{WorkspaceKey: ws, SessionID: run.SessionID, RunID: run.ID, Data: []byte("waiting")}); err != nil {
				t.Fatal(err)
			}
		}
		// Two pages of runs and one suspension without a run.
		suspend(AgentRun{SessionID: "no-run"})
		sessions := []string{"no-run"}
		for i := range 33 {
			run := enqueue(idgen.New("session-"), "owner")
			sessions = append(sessions, run.SessionID)
			if i == 0 || i == 32 {
				suspend(run)
			}
		}
		orphan := enqueue("orphan", "owner")
		suspend(orphan)
		enqueue("shared", "owner")
		current := enqueue("shared", "other")
		suspend(current)

		var deletes []string
		pages := 0
		observed := WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "DELETE FROM agent_session_states ") {
				deletes = append(deletes, q)
			}
			if strings.HasPrefix(q, "DELETE FROM agent_runs ") {
				pages++
			}
		})
		if err := repo.DeleteAgentSessionRuns(observed, ws, sessions); err != nil {
			t.Fatal(err)
		}
		if pages != 2 || len(deletes) != 1 || !strings.Contains(deletes[0], "session_id") || strings.Contains(deletes[0], "run_id") {
			t.Errorf("whole sessions: got %d run pages and %v, want two pages and one delete by session", pages, deletes)
		}
		states := func(want ...string) {
			t.Helper()
			got, err := queryStrings(ctx, repo.db, "SELECT session_id FROM agent_session_states WHERE workspace_key=? ORDER BY session_id", ws)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("suspended sessions = %v, want %v, err=%v", got, want, err)
			}
		}
		states("orphan", "shared")

		// Stop after the first batch statement. Erasure must still be able to
		// finish the run cleanup without the purged session ID.
		purged := enqueue("purged", "owner")
		suspend(purged)
		interrupted, cancel := context.WithCancel(ctx)
		statements := 0
		interrupted = WithSQLStatementObserver(interrupted, func(string) {
			statements++
			if statements == 2 {
				cancel()
			}
		})
		err := repo.DeleteAgentSessionRuns(interrupted, ws, []string{purged.SessionID})
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted purge: %v", err)
		}
		states("orphan", "shared")
		if _, err := repo.AgentRun(ctx, purged.ID); err != nil {
			t.Fatalf("run before erasure: %v", err)
		}

		deletes, pages = nil, 0
		if err := repo.DeleteUserChatRuns(observed, ws, "owner"); err != nil {
			t.Fatal(err)
		}
		if pages != 1 || len(deletes) != 1 || !strings.Contains(deletes[0], "session_id") || !strings.Contains(deletes[0], "run_id") {
			t.Errorf("orphan runs: got %d run pages and %v, want one page and one delete by session and run", pages, deletes)
		}
		states("shared")
		if runs, err := queryStrings(ctx, repo.db, "SELECT id FROM agent_runs WHERE workspace_key=?", ws); err != nil || !slices.Equal(runs, []string{current.ID}) {
			t.Errorf("remaining runs = %v, want %s, err=%v", runs, current.ID, err)
		}
	}
}
