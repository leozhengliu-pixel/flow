package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Two sessions of one existing member start from another stored viewer.
// Neither commit should change the stored viewer.
func TestProjectScopedSummaryEqualEditor(t *testing.T) {
	for _, mode := range []string{"distinct", "local", "same", "epoch", "logout", "switch"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			actor, token := rotationMember(t, f, true)
			// Persist both preference maps, retaining the fixture's implicit
			// creator. Otherwise full reloads synthesize different timestamps.
			seed := scaleColdTeamNative(t, coldIncrementalReloadedView(t, f, ws), ws)
			at := time.Date(2026, 11, 15, 2, 3, 4, 567, time.UTC)
			settings := defaultUserSettings(actor.ID)
			settings.UpdatedAt = at
			seed.UserSettings[actor.ID] = settings
			prefs := defaultNotificationPreferences(actor.ID)
			prefs.UpdatedAt = at
			seed.NotificationPreferences[actor.ID] = prefs
			for i := range seed.Initiatives {
				if seed.Initiatives[i].ID == "ci-initiative-0" {
					seed.Initiatives[i].Creator = domain.User{}
				}
			}
			writeFullMetadata(t, f.SQLiteStore, ws, withStoredProjectProgress(t, f.SQLiteStore, ws, seed))
			_, peerToken, err := f.createSession(ctx, actor)
			if err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			initial := scaleColdTeamNative(t, view, ws)
			if !initial.UserSettings[actor.ID].UpdatedAt.Equal(at) || !initial.NotificationPreferences[actor.ID].UpdatedAt.Equal(at) {
				t.Fatal("member preferences not stored")
			}
			peer := view
			if mode != "local" {
				peer = coldIncrementalReloadedView(t, f, ws)
			}
			before := readSummaryRotation(t, f, actor, true, false)
			if before.viewer.ID == actor.ID {
				t.Fatal("expected a distinct default viewer")
			}
			wantWorkspace := ws
			other := "ci-project-08"
			if mode == "same" {
				other = summaryProjectID
			}
			const one, two = "peer value", "outer value"
			calls, published := 0, 0
			var middle summaryRotationState
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.AggregateID == summaryProjectID && e.Type == "project.updated" && e.ActorID == actor.ID {
					published++
				}
			})
			write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
			err = editSummary(write, view, ws, two, func(b *domain.Bootstrap) error {
				calls++
				if !resourceWireEqual(b.Viewer, actor) {
					t.Fatal("wrong editor")
				}
				if calls > 1 {
					if mode == "same" && b.Projects[0].Summary != one {
						t.Fatal("missed newer project")
					}
					return nil
				}
				wc := WithProjectResourceSession(summaryEditContext(ctx, actor), peerToken, allowProjectFixtureMethod)
				scope := MetadataRecordScope{Write: []RecordKey{{"projects", other}}}
				summary := one
				ok, e := peer.TryProjectSummary(wc, ws, f.data.Workspace.ID, other, domain.ProjectMutationInput{Summary: &summary}, scope, func(next *domain.Bootstrap) error {
					next.Projects[0].Summary = one
					next.Projects[0].UpdatedAt = time.Now().UTC()
					return nil
				})
				if !ok || e != nil {
					t.Fatalf("peer handled=%t err=%v", ok, e)
				}
				middle = readSummaryRotation(t, f, actor, true, false)
				if !resourceWireEqual(middle.viewer, before.viewer) || middle.root != before.root || middle.epoch != before.epoch {
					t.Fatal("ordinary edit changed the workspace root")
				}
				var raw []byte
				if e := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); e != nil {
					t.Fatal(e)
				}
				prefix, suffix, id, valid := summaryRootViewer(raw)
				wire, e := json.Marshal(before.viewer)
				if e != nil || !valid || id != before.viewer.ID || !bytes.Equal(raw[len(prefix):len(raw)-len(suffix)], wire) {
					t.Fatal("unexpected viewer encoding")
				}
				switch mode {
				case "epoch":
					_, e = f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID)
					return e
				case "logout":
					return f.Logout(ctx, token)
				case "switch":
					wantWorkspace = selectedExtraWorkspace(t, f, ws+"-selected").Workspace.URLKey
					if err := view.RefreshInstalledMetadataViewForTesting(ctx, f.SQLiteStore, wantWorkspace); err != nil {
						return err
					}
					view.setLastWorkspaceKey(wantWorkspace)
				}
				return nil
			})
			t.Logf("mode=%s calls=%d published=%d denied=%t", mode, calls, published, errors.Is(err, ErrAuthForbidden))
			if mode == "logout" {
				if !errors.Is(err, ErrAuthForbidden) || published != 0 || documentPointStoredProject(t, f, summaryProjectID).Summary == two {
					t.Fatal("logout not honored")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if published != 1 || documentPointStoredProject(t, f, summaryProjectID).Summary != two || other != summaryProjectID && documentPointStoredProject(t, f, other).Summary != one {
				t.Fatal("lost edit or wrong publication count")
			}
			var after summaryRotationState
			if mode != "switch" {
				after = readSummaryRotation(t, f, actor, true, false)
			} else {
				var raw []byte
				if err := f.db.QueryRowContext(ctx, "SELECT "+f.jsonText("data", "viewer")+" FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &after.viewer); err != nil {
					t.Fatal(err)
				}
				for k, version := range map[RecordKey]*int64{
					{"@core", "root"}: &after.root, {"users", actor.ID}: &after.member, {"projects", summaryProjectID}: &after.project,
				} {
					if err := f.db.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field=? AND record_key=? AND deleted=0", ws, k.Kind, k.ID).Scan(version); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !resourceWireEqual(after.viewer, before.viewer) || after.root != middle.root || after.member != middle.member || after.project != middle.project+1 {
				t.Fatal("unexpected root, user or project version")
			}
			var selected string
			if err := f.db.QueryRowContext(ctx, "SELECT last_workspace_key FROM account_state WHERE id=1").Scan(&selected); err != nil || selected != wantWorkspace {
				t.Fatal("lost workspace selection")
			}
			state, err := view.WorkspacePeerState(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			if state.Current {
				coldIncrementalAssertExact(t, f, view, ws, "before catch-up")
			}
			if err := view.RefreshInstalledMetadataSource(ctx, ws); err != nil {
				t.Fatal(err)
			}
			coldIncrementalAssertExact(t, f, view, ws, "after catch-up")
			want := 1
			if mode == "same" || mode == "epoch" {
				want = 2
			}
			if calls != want {
				t.Fatalf("calls=%d want=%d", calls, want)
			}
		})
	}
}
