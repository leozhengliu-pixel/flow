package store

import (
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func admittedAuthority(t *testing.T, view *SQLiteStore, workspace, actor, token string, duration time.Duration, key *domain.APIKey) *WriteAuthority {
	t.Helper()
	read, err := view.BeginIssueReadSnapshot(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	authority, err := read.WriteAuthority(actor, token, duration, key)
	if err != nil {
		t.Fatal(err)
	}
	return authority
}

func heldAuthority(t *testing.T, view *SQLiteStore, authority *WriteAuthority) error {
	t.Helper()
	tx := beginFenceTx(t, view)
	defer tx.Rollback()
	return view.lockWriteAuthority(t.Context(), tx, authority, authzEpochShared)
}

// A session ends by logout, by its own expiry or by the workspace's session
// duration. Only the first one writes anything.
func TestWriteAuthoritySession(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	member, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	month := 30 * 24 * time.Hour
	authority := admittedAuthority(t, view, ws, member.ID, token, month, nil)
	if err := heldAuthority(t, view, authority); err != nil {
		t.Fatal("live session", err)
	}
	if over := admittedAuthority(t, view, ws, member.ID, token, time.Nanosecond, nil); !errors.Is(heldAuthority(t, view, over), ErrAuthForbidden) {
		t.Fatal("a session past the workspace duration still writes")
	}
	expired := *authority
	expired.deadline = time.Now().Add(-time.Second)
	if err := heldAuthority(t, view, &expired); !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("expired credential", err)
	}
	if err := f.Logout(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	if err := heldAuthority(t, view, authority); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatal("logout after admission", err)
	}
	if err := heldAuthority(t, view, nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("missing authority", err)
	}
}

// The registration of an OAuth application can live in another workspace.
// Narrowing it moves only that workspace's epoch.
func TestWriteAuthorityForeignHome(t *testing.T) {
	ctx, f, view, workspace, narrow := pointProjectApplicationFixture(t)
	key := ctx.Value(projectResourceCredentialKey{}).(projectResourceCredential).key
	authority := admittedAuthority(t, view, workspace, f.data.Viewer.ID, "", 0, &key)
	if authority.homeID == "" || authority.homeEpoch == "" {
		t.Fatalf("foreign home not bound: %+v", authority)
	}
	if err := heldAuthority(t, view, authority); err != nil {
		t.Fatal("live key", err)
	}
	if err := narrow(); err != nil {
		t.Fatal(err)
	}
	if err := heldAuthority(t, view, authority); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatal("narrowed registration", err)
	}
}

func TestLockSessionLifetime(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	member, token := rotationMember(t, f, true)
	ctx := t.Context()
	lifetime := func(userID, credential string) (time.Time, error) {
		t.Helper()
		tx := beginFenceTx(t, f.SQLiteStore)
		defer tx.Rollback()
		return lockSessionLifetime(ctx, tx, ws, credential, userID)
	}
	set := func(days int) {
		t.Helper()
		tx := beginFenceTx(t, f.SQLiteStore)
		defer tx.Rollback()
		journalScalePut(t, tx, ws, "workspaceSettings", "sessionDurationDays", days)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	if _, err := f.db.ExecContext(ctx, "UPDATE auth_sessions SET created_at=?,expires_at=? WHERE token_hash=?",
		formatStoredTime(now.Add(-48*time.Hour)), formatStoredTime(now.Add(240*time.Hour)), tokenHash(token)); err != nil {
		t.Fatal(err)
	}
	near := func(got time.Time, want time.Duration) bool { return got.Sub(now.Add(want)).Abs() < time.Minute }
	set(30)
	if got, err := lifetime(member.ID, token); err != nil || !near(got, 240*time.Hour) {
		t.Fatal("own expiry", got, err)
	}
	set(3)
	if got, err := lifetime(member.ID, token); err != nil || !near(got, 24*time.Hour) {
		t.Fatal("workspace duration", got, err)
	}
	set(1)
	if _, err := lifetime(member.ID, token); !errors.Is(err, ErrAuthExpired) {
		t.Fatal("over the workspace duration", err)
	}
	set(30)
	for name, credential := range map[string][2]string{"other user": {f.data.Viewer.ID, token}, "unknown": {member.ID, "absent"}} {
		if _, err := lifetime(credential[0], credential[1]); !errors.Is(err, ErrAuthExpired) {
			t.Fatal(name, err)
		}
	}
}
