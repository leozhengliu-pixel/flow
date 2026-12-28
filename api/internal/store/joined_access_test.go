package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// The separate reads are the reference for each decision. In particular the
// viewer checks membership first, while a run checks its account first.
func checkJoinedViewer(t *testing.T, f scaleFixture, ctx context.Context, workspaceID, id string) {
	t.Helper()
	role, status, roleErr := f.WorkspaceRole(ctx, workspaceID, id)
	if roleErr != nil && !errors.Is(roleErr, ErrAuthForbidden) {
		t.Fatal(roleErr)
	}
	want, profileErr := f.authUserByID(applicationPolicyContext(ctx, id, workspaceID), id)
	var teams issueQueryMembership
	wantErr := profileErr
	if roleErr != nil || status != "active" {
		wantErr = ErrAuthForbidden
		want = domain.User{}
	} else if profileErr == nil {
		teams, wantErr = f.readIssueMemberships(ctx, workspaceID, id, role)
	}
	user, membership, err := f.issueQueryViewer(ctx, f.data.Workspace.URLKey, workspaceID, id)
	// The separate team query has no ordering contract.
	byTeam := func(a, b domain.TeamMember) int { return strings.Compare(a.TeamID, b.TeamID) }
	slices.SortFunc(teams.Teams, byTeam)
	slices.SortFunc(membership.Teams, byTeam)
	if !errors.Is(err, wantErr) || !reflect.DeepEqual(user, want) || !reflect.DeepEqual(membership, teams) {
		t.Fatalf("viewer role=%q status=%q: got %+v %v, want %+v %v", role, status, membership, err, teams, wantErr)
	}
	if f.dialect == "sqlite" {
		joined, grants, joinErr := f.joinedIssueViewer(ctx, workspaceID, id, nil, false)
		slices.SortFunc(grants.Teams, byTeam)
		if !errors.Is(joinErr, err) || !reflect.DeepEqual(joined, user) || !reflect.DeepEqual(grants, membership) {
			t.Fatalf("joined viewer: got %+v %v, want %+v %v", grants, joinErr, membership, err)
		}
	}
	want, wantErr = f.UserByID(ctx, id)
	roleReads := 0
	traced := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM workspace_memberships WHERE workspace_id=? AND user_id=?") {
			roleReads++
		}
	})
	actor, gotRole, gotStatus, err := f.AgentRunActor(traced, workspaceID, id)
	if !errors.Is(err, wantErr) || !reflect.DeepEqual(actor, want) {
		t.Fatalf("run account: got %v, want %v", err, wantErr)
	}
	if f.dialect == "sqlite" {
		wantReads := 0
		if wantErr == nil && want.Active && !want.App {
			wantReads = 1
		}
		if roleReads != wantReads {
			t.Fatalf("run membership reads=%d, want %d", roleReads, wantReads)
		}
		joined, r, st, joinErr := f.joinedRunActor(ctx, workspaceID, id)
		if !errors.Is(joinErr, err) || !reflect.DeepEqual(joined, actor) {
			t.Fatalf("joined run account: got %v, want %v", joinErr, err)
		}
		if err == nil && actor.Active && !actor.App && (r != gotRole || st != gotStatus) {
			t.Fatalf("joined run membership: got %q/%q, want %q/%q", r, st, gotRole, gotStatus)
		}
	}
	if wantErr == nil && want.Active && !want.App {
		role, status, roleErr = f.WorkspaceRole(ctx, workspaceID, want.ID)
		if roleErr != nil && !errors.Is(roleErr, ErrAuthForbidden) || gotRole != role || gotStatus != status {
			t.Fatalf("run membership: got %q/%q, want %q/%q (%v)", gotRole, gotStatus, role, status, roleErr)
		}
	}
}

func TestSQLiteAccessMissingAccount(t *testing.T) {
	config := DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "access.db")}
	f := openJournalScaleDatabase(t, config)
	// Only the fixture connection inserts rows without a parent account.
	db, err := sql.Open("sqlite", config.Path+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	ws, id, now := f.data.Workspace.ID, idgen.New("missing-"), time.Now().UTC()
	exec("INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at) VALUES(?,?,'member','active',?)", ws, id, formatStoredTime(now))
	checkJoinedSessionCases(t, f, ws, id, now, exec)
	exec("UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", ws, id)
	checkJoinedViewer(t, f, t.Context(), ws, id)
	exec("DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?", ws, id)
	checkJoinedViewer(t, f, t.Context(), ws, id)
}

func TestJoinedAccessDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace
	member, _ := rotationMember(t, f, false)
	app, err := f.InstallApplication(t.Context(), ws.URLKey, domain.ApplicationInstallation{
		ClientID: idgen.New("joined-"), Name: "Access test", Active: true, InstalledBy: f.data.Viewer.ID,
		TeamIDs: []string{f.data.Teams[0].ID}, Scopes: []string{"read"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if err := f.ErasePersonFromWorkspace(ctx, ws.URLKey, app.UserID); err != nil {
			t.Error(err)
		}
		owner, err := f.BeginMetadataJSONRead(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		defer owner.Close()
		if err := f.EraseAccount(owner.Context(ctx), app.UserID); err != nil {
			t.Error(err)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, _, err := f.issueQueryViewer(ctx, ws.URLKey, ws.ID, member.ID)
		_, _, _, actorErr := f.AgentRunActor(ctx, ws.ID, member.ID)
		_, _, _, ageErr := f.EnforceReadSession(ctx, "missing", 30, ws.ID, member.ID, true)
		for _, got := range []error{err, actorErr, ageErr} {
			if !errors.Is(got, context.Canceled) {
				t.Fatalf("canceled read: %v", got)
			}
		}
	})
	t.Run("application budget", func(t *testing.T) {
		defer f.SetMetadataWorkLimitForTesting(1)()
		_, _, err := f.issueQueryViewer(t.Context(), ws.URLKey, ws.ID, app.UserID)
		if !errors.Is(err, ErrMetadataWorkBudget) {
			t.Fatalf("application lookup: %v", err)
		}
	})
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"", " ", member.ID + " ", strings.ToUpper(member.ID), member.ID + "\x00", member.ID} {
		checkJoinedViewer(t, f, t.Context(), ws.ID, key)
	}
	for _, key := range []string{"", " ", ws.ID + " ", strings.ToUpper(ws.ID), ws.ID + "\x00"} {
		checkJoinedViewer(t, f, t.Context(), key, member.ID)
	}
	checkJoinedViewer(t, f, WithStreamWorkspace(t.Context(), ws.URLKey+"-other", ws.ID), ws.ID, member.ID)
	now := time.Now().UTC()
	exec("DELETE FROM team_memberships WHERE workspace_id=? AND user_id=?", ws.ID, member.ID)
	const addTeam = "INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,?,?)"
	exec(addTeam, ws.ID, "joined-z", member.ID, "member", formatStoredTime(now))
	exec(addTeam, ws.ID, "joined-a", member.ID, "admin", formatStoredTime(now))
	checkJoinedViewer(t, f, t.Context(), ws.ID, member.ID)
	for _, id := range []string{member.ID, app.UserID} {
		for _, active := range []int{0, 1} {
			var deleted any
			if active == 0 {
				deleted = formatStoredTime(now)
			}
			exec("UPDATE auth_users SET active=?,deleted_at=? WHERE id=?", active, deleted, id)
			for _, team := range []bool{false, true} {
				exec("DELETE FROM team_memberships WHERE workspace_id=? AND user_id=?", ws.ID, id)
				if team {
					exec(addTeam, ws.ID, f.data.Teams[0].ID, id, "member", formatStoredTime(now))
				}
				for _, role := range []string{"removed", "suspended", "owner", "admin", "guest", "app", "member"} {
					exec("DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?", ws.ID, id)
					if role != "removed" {
						status := "active"
						if role == "suspended" {
							role, status = "member", "suspended"
						}
						exec("INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at) VALUES(?,?,?,?,?)", ws.ID, id, role, status, formatStoredTime(now))
					}
					for _, workspaceID := range []string{ws.ID, ws.ID + "-foreign"} {
						checkJoinedSessionCases(t, f, workspaceID, id, now, exec)
					}
				}
			}
		}
	}
}

func checkJoinedSessionCases(t *testing.T, f scaleFixture, workspaceID, id string, now time.Time, exec func(string, ...any)) {
	t.Helper()
	owner, err := f.BeginMetadataJSONRead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ctx := owner.Context(t.Context())
	checkJoinedViewer(t, f, ctx, workspaceID, id)
	role, status, err := f.WorkspaceRole(ctx, workspaceID, id)
	if err != nil && !errors.Is(err, ErrAuthForbidden) {
		t.Fatal(err)
	}
	token := idgen.New("session-")
	hash := tokenHash(token)
	for _, session := range []string{"missing", "expired", "current"} {
		if session != "missing" {
			expiry := now.Add(time.Hour)
			if session == "expired" {
				expiry = now.Add(-time.Hour)
			}
			exec("INSERT INTO auth_sessions(token_hash,user_id,expires_at,created_at,last_seen_at) VALUES(?,?,?,?,?)", hash, id, formatStoredTime(expiry), formatStoredTime(now.Add(-48*time.Hour)), formatStoredTime(now))
		}
		var wantErr error
		var want domain.User
		switch session {
		case "missing":
			wantErr = ErrAuthInvalid
		case "expired":
			wantErr = ErrAuthExpired
		default:
			want, wantErr = f.authUserByID(ctx, id)
			if errors.Is(wantErr, sql.ErrNoRows) || wantErr == nil && !want.Active {
				wantErr = ErrAuthInvalid
			}
			if wantErr != nil {
				want = domain.User{}
			}
		}
		if f.dialect == "sqlite" {
			critical := f.db.withCriticalReads(ctx)
			for _, point := range []bool{false, true} {
				var until, joinedUntil time.Time
				expiry, joinedExpiry := &until, &joinedUntil
				if point {
					expiry, joinedExpiry = nil, nil
				}
				user, seen, err := f.readSessionIdentity(critical, hash, expiry)
				joined, joinedSeen, joinErr := f.sessionIdentity(critical, hash, joinedExpiry, false)
				if !errors.Is(joinErr, err) || !reflect.DeepEqual(joined, user) || seen != joinedSeen || !until.Equal(joinedUntil) {
					t.Fatalf("%s identity point=%t: joined %v, separate %v", session, point, joinErr, err)
				}
			}
		}
		got, _, gotErr := f.AuthenticateSessionDeferredActivity(ctx, token)
		if !reflect.DeepEqual(got, want) || !errors.Is(gotErr, wantErr) {
			t.Fatalf("%s session: got %v, want %v", session, gotErr, wantErr)
		}
		if session == "expired" {
			if _, err := f.SessionCreatedAt(ctx, token); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("expired session cleanup: %v", err)
			}
			continue
		}
		for _, evidence := range []bool{false, true} {
			if evidence && session == "current" {
				exec("INSERT INTO auth_session_security(token_hash,provider,issuer,mfa_verified_at) VALUES(?,'oidc','test',?)", hash, formatStoredTime(now))
			}
			auth, err := f.SessionAuthentication(ctx, token)
			if err != nil {
				t.Fatal(err)
			}
			for _, days := range []int{30, 1} {
				age := f.CheckSessionDuration(ctx, token, days)
				wantAuth := auth
				if f.dialect == "sqlite" {
					other := token
					if errors.Is(age, ErrAuthExpired) {
						// Each enforcement must delete its own expired session.
						other = idgen.New("session-")
						exec("INSERT INTO auth_sessions(token_hash,user_id,expires_at,created_at,last_seen_at) SELECT ?,user_id,expires_at,created_at,last_seen_at FROM auth_sessions WHERE token_hash=?", tokenHash(other), hash)
						exec("INSERT INTO auth_session_security(token_hash,provider,issuer,mfa_verified_at) SELECT ?,provider,issuer,mfa_verified_at FROM auth_session_security WHERE token_hash=?", tokenHash(other), hash)
					}
					joined, r, st, joinErr := f.enforceJoinedReadSession(ctx, other, days, workspaceID, id, true)
					if !errors.Is(joinErr, age) || joinErr == nil && (r != role || st != status || !reflect.DeepEqual(auth, joined)) {
						t.Fatalf("%s joined policy, role=%s status=%s days=%d: got %v want %v", session, role, status, days, joinErr, age)
					}
					if errors.Is(age, ErrAuthExpired) {
						if _, err := f.SessionCreatedAt(ctx, other); !errors.Is(err, sql.ErrNoRows) {
							t.Fatalf("joined age cleanup: %v", err)
						}
					}
					if status != "active" {
						// A separate document read stops at the membership decision.
						wantAuth = SessionAuthentication{}
					}
				}
				gotAuth, r, st, err := f.EnforceReadSession(ctx, token, days, workspaceID, id, true)
				if !errors.Is(err, age) || err == nil && (r != role || st != status || !reflect.DeepEqual(wantAuth, gotAuth)) {
					t.Fatalf("%s, role=%s status=%s days=%d evidence=%t: got %v want %v", session, role, status, days, evidence, err, age)
				}
				if errors.Is(age, ErrAuthExpired) {
					if _, err := f.SessionCreatedAt(ctx, token); !errors.Is(err, sql.ErrNoRows) {
						t.Fatalf("age cleanup: %v", err)
					}
					if !evidence {
						exec("INSERT INTO auth_sessions(token_hash,user_id,expires_at,created_at,last_seen_at) VALUES(?,?,?,?,?)", hash, id, formatStoredTime(now.Add(time.Hour)), formatStoredTime(now.Add(-48*time.Hour)), formatStoredTime(now))
					}
				}
			}
		}
	}
}
