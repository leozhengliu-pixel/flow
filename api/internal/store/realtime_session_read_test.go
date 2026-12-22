package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRealtimeSessionLiveMember(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	member, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	read, err := view.BeginIssueReadSnapshot(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	validate := func(ctx context.Context, r *IssueReadSnapshot, key, cookie, id string, want error) {
		t.Helper()
		if got := r.ValidateRealtimeSession(ctx, key, cookie, id); !errors.Is(got, want) {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	validate(ctx, read, ws, token, member.ID, ErrPeerSnapshotRequired)
	if _, err := read.End(); err != nil {
		t.Fatal(err)
	}
	t.Run("one session point read", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		// Hold the only ordinary connection. Network stores must use the
		// session pool even when other readers have exhausted the main pool.
		if view.dialect != "sqlite" {
			maxOpen := view.db.Stats().MaxOpenConnections
			view.db.SetMaxOpenConns(1)
			defer view.db.SetMaxOpenConns(maxOpen)
			conn, err := view.db.DB.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
		}
		var calls int
		traced := WithSQLStatementObserver(ctx, func(q string) {
			calls++
			if !strings.Contains(q, "auth_sessions") || !strings.Contains(q, "workspace_memberships") ||
				!strings.Contains(q, "workspace_authz_epochs") || strings.Contains(q, "workspace_record_journal_heads") {
				t.Error("unexpected handshake query")
			}
		})
		if err := read.ValidateRealtimeSession(traced, ws, token, member.ID); err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Errorf("got %d statements, want one", calls)
		}
	})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	validate(canceled, read, ws, token, member.ID, context.Canceled)
	validate(ctx, read, ws, token, f.data.Viewer.ID, ErrAuthForbidden)
	validate(ctx, read, ws, token, "app_example", ErrAuthForbidden)
	validate(ctx, read, ws, "", member.ID, ErrAuthForbidden)
	validate(ctx, read, "missing-workspace", token, member.ID, ErrAuthForbidden)
	replaced := *read
	replaced.workspaceID = "replaced-workspace"
	validate(ctx, &replaced, ws, token, member.ID, ErrAuthForbidden)
	changed := *read
	changed.epoch = "older-" + read.epoch
	validate(ctx, &changed, ws, token, member.ID, ErrResourceAccessChanged)

	// A policy edit alone calls for reauthorization. A concurrent denial
	// must still take precedence, even though the snapshot is now stale.
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", read.workspaceID)
	check := func(want error) {
		t.Helper()
		validate(ctx, read, ws, token, member.ID, want)
	}
	check(ErrResourceAccessChanged)
	exec("UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", read.workspaceID, member.ID)
	check(ErrAuthForbidden)
	exec("UPDATE workspace_memberships SET status='active' WHERE workspace_id=? AND user_id=?", read.workspaceID, member.ID)
	check(ErrResourceAccessChanged)
	exec("UPDATE auth_users SET active=0 WHERE id=?", member.ID)
	check(ErrAuthForbidden)
	exec("UPDATE auth_users SET active=1 WHERE id=?", member.ID)
	check(ErrResourceAccessChanged)
	exec("UPDATE auth_users SET deleted_at=? WHERE id=?", formatStoredTime(time.Now()), member.ID)
	check(ErrAuthForbidden)
	exec("UPDATE auth_users SET deleted_at=NULL WHERE id=?", member.ID)
	check(ErrResourceAccessChanged)
	exec("UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(time.Now().Add(-time.Hour)), tokenHash(token))
	check(ErrAuthForbidden)
	exec("UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(time.Now().Add(time.Hour)), tokenHash(token))
	check(ErrResourceAccessChanged)
	if err := f.Logout(ctx, token); err != nil {
		t.Fatal(err)
	}
	check(ErrAuthForbidden)
	read.Close()
	check(ErrPeerSnapshotRequired)
}

func TestRealtimeSessionInstalledSources(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	probe := scaleResidentProbe(f.SQLiteStore)
	ctx := t.Context()
	if err := probe.loadResidentWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
	stamp, _, ok := probe.residentStamp(workspace)
	if !ok {
		t.Fatal("missing policy")
	}
	data, ok := f.WorkspaceMetadata(workspace)
	if !ok {
		t.Fatal("missing metadata")
	}
	source, err := captureMetadataLogicalSource(ctx, data, stamp)
	if err != nil {
		t.Fatal(err)
	}
	probe.installMetadataLogicalSource(workspace, source)
	check := func(id string, want error) {
		t.Helper()
		version, epoch, err := probe.InstalledEventVersion(ctx, workspace, id)
		if !errors.Is(err, want) || err == nil && (version.WorkspaceID != stamp.workspaceID || epoch == "") {
			t.Fatalf("invalid authority: %v want %v", err, want)
		}
	}
	check(stamp.workspaceID, nil)
	check("different-workspace", ErrAuthForbidden)
	m := probe.metadataResidency
	m.mu.Lock()
	original := m.logical[workspace]
	m.stamps[workspace] = copyStamp{workspaceID: stamp.workspaceID, revision: stamp.revision - 1}
	m.mu.Unlock()
	check(stamp.workspaceID, ErrEventAccessStale)
	m.mu.Lock()
	m.stamps[workspace] = stamp
	original.behind.Store(true)
	m.mu.Unlock()
	defer original.behind.Store(false)
	check(stamp.workspaceID, ErrEventAccessStale)
}
