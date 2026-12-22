package store

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

// Inline statuses force the same pure summary PATCH onto the selection writer.
// The editor is still the event actor, never a new workspace default.
func TestProjectScopedSummaryStoredViewer(t *testing.T) {
	for _, name := range []string{"current", "join", "switch-after-preparation", "profile", "logout"} {
		change := name == "switch-after-preparation"
		t.Run(name, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			actor, token := rotationMember(t, f, name != "join")
			ctx := t.Context()
			if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "test.inline_status", "", nil, func(b *domain.Bootstrap) error {
				b.ProjectStatuses = append(b.ProjectStatuses, domain.ProjectStatus{ID: "inline", Name: "first", Type: "planned"}, domain.ProjectStatus{ID: "inline", Name: "second", Type: "planned"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			before := readSummaryRotation(t, f, actor, name != "join", false)
			account := func() (string, []byte) {
				var key string
				var user []byte
				if err := f.db.QueryRowContext(ctx, "SELECT last_workspace_key,viewer FROM account_state WHERE id=1").Scan(&key, &user); err != nil {
					t.Fatal(err)
				}
				return key, user
			}
			want, principal := account()
			locks := 0
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				if locks == 1 {
					switch name {
					case "profile":
						if _, err := f.UpdateProfile(ctx, actor.ID, "new display", "newusername", ""); err != nil {
							return err
						}
					case "logout":
						if err := f.Logout(ctx, token); err != nil {
							return err
						}
					}
				}
				if change && locks == 1 {
					want = selectedExtraWorkspace(t, f, ws+"-selected").Workspace.URLKey
					if err := view.RefreshInstalledMetadataViewForTesting(ctx, f.SQLiteStore, want); err != nil {
						return err
					}
					view.setLastWorkspaceKey(want)
					key, p := account()
					if key != want {
						t.Fatal("fixture failed to switch workspace")
					}
					principal = p
				}
				return apply()
			}))
			write, trace := startMutationTrace(WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod))
			const summary = "general path"
			var events []domain.RealtimeEvent
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events = append(events, e) })
			err := editSummary(write, view, ws, summary, func(data *domain.Bootstrap) error {
				if !resourceWireEqual(data.Viewer, actor) || data.ViewerRole != "member" {
					t.Fatal("incorrect scoped actor")
				}
				return nil
			})
			if name == "profile" || name == "logout" {
				expected := ErrAuthForbidden
				if name == "profile" {
					expected = ErrResourceAccessChanged
				}
				if locks == 0 || !errors.Is(err, expected) || len(events) != 0 || documentPointStoredProject(t, f, summaryProjectID).Summary == summary {
					t.Fatalf("stale %s: result=%v locks=%d events=%d", name, err, locks, len(events))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if locks == 0 || !slices.ContainsFunc(trace.stages, func(stage mutationStage) bool { return stage.name == "summary-fallback-inline" }) {
				t.Fatal("expected fallback before the edit callback")
			}
			key, current := account()
			view.mu.RLock()
			local := view.lastWorkspaceKey
			view.mu.RUnlock()
			if key != want || local != want || !bytes.Equal(current, principal) {
				t.Fatal("summary changed the workspace selection")
			}
			if !change {
				after := readSummaryRotation(t, f, actor, true, false)
				var added int64
				if name == "join" {
					added = 1
				}
				if !resourceWireEqual(after.viewer, before.viewer) || !resourceWireEqual(after.account, before.account) || after.root != before.root || after.project != before.project+1 || after.usersField != before.usersField+added || after.epoch != before.epoch+added {
					t.Fatalf("unexpected scoped changes: root=%d project=%d users=%d epoch=%d", after.root-before.root, after.project-before.project, after.usersField-before.usersField, after.epoch-before.epoch)
				}
			}
			if len(events) != 1 || events[0].ActorID != actor.ID || events[0].AggregateID != summaryProjectID || documentPointStoredProject(t, f, summaryProjectID).Summary != summary {
				t.Fatal("missing scoped edit or wrong actor")
			}
			for _, v := range []*SQLiteStore{view, coldIncrementalReloadedView(t, f, ws)} {
				policy, ok := v.storedWorkspace(ws)
				if !ok || !resourceWireEqual(policy.Viewer, before.viewer) {
					t.Fatal("default viewer changed on install or reload")
				}
			}
		})
	}
}
