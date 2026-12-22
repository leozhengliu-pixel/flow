package store

import (
	"bytes"
	"testing"

	"flow/api/internal/domain"
)

// A retry rechecks the session and project, but cannot turn an edit of the
// selected workspace into a request to reselect it after a later switch.
func TestProjectScopedSummarySelectionAcrossRetry(t *testing.T) {
	for _, mode := range []string{"member", "viewer", "join", "initial-other", "initial-other-viewer", "initial-other-join"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			member, memberToken := rotationMember(t, f, mode != "join" && mode != "initial-other-join")
			actor, token := member, memberToken
			if mode == "viewer" || mode == "initial-other-viewer" {
				actor = f.data.Viewer
				_, value, err := f.createSession(ctx, actor)
				if err != nil {
					t.Fatal(err)
				}
				token = value
			}
			view := coldIncrementalReloadedView(t, f, ws)
			account := func() (string, []byte) {
				t.Helper()
				var key string
				var user []byte
				if err := f.db.QueryRowContext(ctx, "SELECT last_workspace_key,viewer FROM account_state WHERE id=1").Scan(&key, &user); err != nil {
					t.Fatal(err)
				}
				return key, user
			}
			initial, principal := account()
			if initial != ws {
				t.Fatal("expected the original workspace to be selected")
			}
			switchToOther := func() string {
				t.Helper()
				selected := selectedExtraWorkspace(t, f, ws+"-selected").Workspace.URLKey
				if err := view.RefreshInstalledMetadataViewForTesting(ctx, f.SQLiteStore, selected); err != nil {
					t.Fatal(err)
				}
				view.setLastWorkspaceKey(selected)
				key, _ := account()
				if key != selected {
					t.Fatal("second workspace was not selected in SQL")
				}
				return selected
			}
			want := ws
			initialOther := mode == "initial-other" || mode == "initial-other-viewer" || mode == "initial-other-join"
			if initialOther {
				switchToOther()
			}
			write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
			calls, published := 0, 0
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.Type == "project.updated" && e.ActorID == actor.ID {
					published++
				}
			})
			err := editSummary(write, view, ws, "selected project", func(b *domain.Bootstrap) error {
				if b.Workspace.ID != f.data.Workspace.ID || b.Viewer.ID != actor.ID {
					t.Fatal("project editor changed")
				}
				calls++
				if calls != 1 {
					return nil
				}
				if mode == "viewer" {
					other := WithProjectResourceSession(summaryEditContext(ctx, member), memberToken, allowProjectFixtureMethod)
					if err := editSummary(other, view, ws, "member edit", nil); err != nil {
						return err
					}
				}
				if !initialOther {
					want = switchToOther()
				}
				_, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if published != 1 || documentPointStoredProject(t, f, summaryProjectID).Summary != "selected project" {
				t.Fatalf("expected one committed edit by the requester, published=%d", published)
			}
			if mode == "join" || mode == "initial-other-join" {
				wantViewer := f.data.Viewer.ID
				if initialOther {
					wantViewer = actor.ID
				}
				var viewer string
				if err := f.db.QueryRowContext(ctx, "SELECT "+f.jsonText("data", "viewer.id")+" FROM workspace_states WHERE workspace_key=?", ws).Scan(&viewer); err != nil || viewer != wantViewer {
					t.Fatalf("unexpected default viewer after first edit, switch=%t err=%v", initialOther, err)
				}
			}
			view.mu.RLock()
			local := view.lastWorkspaceKey
			view.mu.RUnlock()
			key, user := account()
			if calls != 2 || local != want || key != want || !bytes.Equal(user, principal) {
				t.Fatalf("selection mismatch: callbacks=%d local=%t stored=%t principal=%t", calls, local == want, key == want, bytes.Equal(user, principal))
			}
		})
	}
}
