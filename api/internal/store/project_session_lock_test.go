package store

import (
	"testing"
	"time"
)

func TestProjectSessionLock(t *testing.T) {
	f, _, _ := coldIncrementalFixture(t)
	member, token := rotationMember(t, f, true)
	// Local update to auth_sessions invalidates session reuse.
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.projectSession = &lockedProjectSession{tokenHash(token), member.ID, time.Now().Add(time.Hour)}
	if _, ok := tx.projectSessionExpiry(token, "another"); ok {
		t.Fatal("other actor matched")
	}
	if _, ok := tx.projectSessionExpiry("another", member.ID); ok {
		t.Fatal("other session matched")
	}
	if _, ok := tx.projectSessionExpiry(token, member.ID); !ok {
		t.Fatal("expected session reuse=true before local update")
	}
	if _, err := tx.ExecContext(t.Context(), "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(time.Now().Add(2*time.Hour)), tokenHash(token)); err != nil {
		t.Fatal(err)
	}
	if _, ok := tx.projectSessionExpiry(token, member.ID); ok {
		t.Fatal("expected session reuse=false after local auth_sessions update")
	}
	tx.projectSession = &lockedProjectSession{tokenHash(token), member.ID, time.Now().Add(time.Hour)}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, ok := tx.projectSessionExpiry(token, member.ID); ok {
		t.Fatal("rolled back session lock reused")
	}
}
