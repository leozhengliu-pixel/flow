package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestProjectSummaryLiveSession(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	member, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	var count, joint int
	traced := WithSQLStatementObserver(ctx, func(query string) {
		count++
		if strings.Contains(query, "workspace_authz_epochs") && strings.Contains(query, "auth_sessions") {
			joint++
		}
	})
	// Take the same path as HTTP. An open snapshot must never be used as
	// the final proof, even on SQLite with only one available connection.
	open := func() *IssueReadSnapshot {
		t.Helper()
		read, err := view.BeginIssueReadSnapshot(traced, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if err := read.ValidateSummarySession(token, member.ID); !errors.Is(err, ErrRecordJournalUnavailable) {
			t.Fatalf("validated pinned session: %v", err)
		}
		if _, err = read.End(); err != nil {
			t.Fatal(err)
		}
		return read
	}
	check := func(read *IssueReadSnapshot, credential, id string, want error) {
		t.Helper()
		count, joint = 0, 0
		got := read.ValidateSummarySession(credential, id)
		if !errors.Is(got, want) || count != 1 || joint != 1 {
			t.Fatalf("got %v want %v statements=%d joint=%d", got, want, count, joint)
		}
	}
	read := open()
	check(read, token, member.ID, nil)
	check(read, token, f.data.Viewer.ID, ErrAuthForbidden)
	check(read, "absent", member.ID, ErrAuthForbidden)
	if err := read.ValidateSummarySession("", member.ID); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("absent credential: %v", err)
	}
	stale := *read
	stale.epoch = "earlier-" + read.epoch
	check(&stale, token, member.ID, ErrResourceAccessChanged)
	missing := *read
	missing.workspaceID = "missing-summary-workspace"
	check(&missing, token, member.ID, ErrAuthForbidden)

	_, expiring, err := f.createSession(ctx, member)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(time.Now().Add(-time.Hour)), tokenHash(expiring)); err != nil {
		t.Fatal(err)
	}
	// Use the latest epoch so neither expiry nor logout can be hidden
	// behind an unrelated epoch change.
	check(open(), expiring, member.ID, ErrAuthForbidden)
	read = open()
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	check(read, token, member.ID, ErrResourceAccessChanged)
	if err := f.Logout(ctx, token); err != nil {
		t.Fatal(err)
	}
	check(read, token, member.ID, ErrResourceAccessChanged)
	check(open(), token, member.ID, ErrAuthForbidden)
}
