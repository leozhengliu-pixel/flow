package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func userDraftsFixture(t *testing.T) (scaleFixture, AccessContext) {
	t.Helper()
	f := journalScaleDatabase(t)
	workspace, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	journalScalePut(t, tx, workspace, "drafts", "draft-own", domain.Draft{ID: "draft-own", UserID: viewer, Type: "issue", Title: "Mine"})
	journalScalePut(t, tx, workspace, "drafts", "draft-other", domain.Draft{ID: "draft-other", UserID: "someone-else", Type: "issue", Title: "Theirs"})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	access, err := f.ResolveAccess(t.Context(), workspace, viewer, nil)
	if err != nil {
		t.Fatal(err)
	}
	return f, access
}

// The access check after the read uses the same pool as the read. With one
// connection it can only finish once the read has given its connection back.
func TestUserDraftsSingleConnection(t *testing.T) {
	f, access := userDraftsFixture(t)
	limit := f.db.Stats().MaxOpenConnections
	f.db.SetMaxOpenConns(1)
	defer f.db.SetMaxOpenConns(limit)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	drafts, _, err := f.UserDraftPage(ctx, access, "")
	if err != nil {
		t.Fatal("draft read waited for its own connection", err)
	}
	if len(drafts) != 1 || drafts[0].ID != "draft-own" {
		t.Fatalf("drafts=%+v", drafts)
	}
}

// A policy change while the drafts are read still refuses them.
func TestUserDraftsPolicyMovedDuringRead(t *testing.T) {
	f, access := userDraftsFixture(t)
	moved := false
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if moved || !strings.Contains(query, "field='drafts'") {
			return
		}
		moved = true
		if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
			t.Error(err)
		}
	})
	drafts, _, err := f.UserDraftPage(ctx, access, "")
	if !moved || !errors.Is(err, ErrAccessPolicyMoved) || drafts != nil {
		t.Fatalf("moved=%v drafts=%d err=%v", moved, len(drafts), err)
	}
}
