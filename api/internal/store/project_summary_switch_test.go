package store

import (
	"bytes"
	"testing"

	"flow/api/internal/domain"
)

// Editing the selected project must not undo another workspace selection
// that completed after the callback read its account and released SQL.
func TestProjectScopedSummaryInterveningSelection(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	actor, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	account := func() (string, []byte) {
		t.Helper()
		var key string
		var user []byte
		if err := f.db.QueryRowContext(ctx, "SELECT last_workspace_key,viewer FROM account_state WHERE id=1").Scan(&key, &user); err != nil {
			t.Fatal(err)
		}
		return key, user
	}
	if key, _ := account(); key != ws {
		t.Fatal("expected the original workspace to be selected")
	}
	var selected string
	var principal []byte
	write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
	calls := 0
	err := editSummary(write, view, ws, "selected project", func(b *domain.Bootstrap) error {
		if b.Workspace.ID != f.data.Workspace.ID || b.Viewer.ID != actor.ID {
			t.Fatal("project editor changed")
		}
		calls++
		if calls == 1 {
			selected = selectedExtraWorkspace(t, f, ws+"-selected").Workspace.URLKey
			if err := view.RefreshInstalledMetadataViewForTesting(ctx, f.SQLiteStore, selected); err != nil {
				return err
			}
			view.setLastWorkspaceKey(selected)
			key, user := account()
			if key != selected {
				t.Fatal("second workspace was not selected in SQL")
			}
			principal = user
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	view.mu.RLock()
	local := view.lastWorkspaceKey
	view.mu.RUnlock()
	key, user := account()
	if calls != 1 || local != selected || key != selected || !bytes.Equal(user, principal) {
		t.Fatalf("selection overwritten: callbacks=%d local=%t stored=%t principal=%t", calls, local == selected, key == selected, bytes.Equal(user, principal))
	}
	if documentPointStoredProject(t, f, summaryProjectID).Summary != "selected project" {
		t.Fatal("edit did not reach the original project")
	}
}
