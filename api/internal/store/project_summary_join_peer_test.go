package store

import (
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A peer fills the directory while the first edit is still preparing.
// The retry can publish a partial image until normal writer catch-up.
func TestProjectScopedSummaryJoinPeer(t *testing.T) {
	for _, mode := range []string{"same-member", "directory-sync"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f, _, ws := coldIncrementalFixture(t)
			member, token := rotationMember(t, f, false)
			editor, peerToken := member, token
			if mode == "directory-sync" {
				editor, peerToken = rotationMember(t, f, true)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			peer := coldIncrementalReloadedView(t, f, ws)
			before := readSummaryRotation(t, f, member, false, false)
			published := map[string]domain.RealtimeEvent{}
			for _, replica := range []*SQLiteStore{view, peer} {
				replica.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
					if e.Type == "project.updated" {
						if _, ok := published[e.AggregateID]; ok {
							t.Errorf("published twice for %s", e.AggregateID)
						}
						published[e.AggregateID] = e
					}
				})
			}
			const other = "ci-project-08"
			write := WithProjectResourceSession(summaryEditContext(ctx, member), token, allowProjectFixtureMethod)
			calls := 0
			err := editSummary(write, view, ws, "local edit", func(*domain.Bootstrap) error {
				calls++
				if calls > 1 {
					return nil
				}
				remote := WithProjectResourceSession(summaryEditContext(ctx, editor), peerToken, allowProjectFixtureMethod)
				scope := MetadataRecordScope{Write: []RecordKey{{"projects", other}}}
				summary := "peer edit"
				ok, err := peer.TryProjectSummary(remote, ws, f.data.Workspace.ID, other, domain.ProjectMutationInput{Summary: &summary}, scope, func(data *domain.Bootstrap) error {
					data.Projects[0].Summary = summary
					data.Projects[0].UpdatedAt = time.Now().UTC()
					return nil
				})
				if !ok || err != nil {
					t.Fatalf("peer handled=%t err=%v", ok, err)
				}
				if mode == "directory-sync" {
					if n, err := f.syncMemberDirectory(ctx, ws, member.ID); n != 1 || err != nil {
						t.Fatalf("directory sync added=%d err=%v", n, err)
					}
				}
				return nil
			})
			if err != nil || calls != 2 || len(published) != 2 {
				t.Fatalf("callbacks=%d published=%d err=%v", calls, len(published), err)
			}
			after := readSummaryRotation(t, f, member, true, false)
			wantViewer, wantRoot := before.viewer, before.root
			if !resourceWireEqual(after.viewer, wantViewer) || after.root != wantRoot || after.member != 1 || after.usersField != before.usersField+1 || after.epoch != before.epoch+1 {
				t.Fatal("unexpected default viewer or directory insertion count")
			}
			for _, edit := range []struct{ id, actor, summary string }{{summaryProjectID, member.ID, "local edit"}, {other, editor.ID, "peer edit"}} {
				e := published[edit.id]
				if e.ID == "" || e.ActorID != edit.actor || documentPointStoredProject(t, f, edit.id).Summary != edit.summary {
					t.Fatalf("wrong publication or project for %s", edit.id)
				}
				var total, matching int
				err := f.db.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(CASE WHEN id=? AND actor_id=? THEN 1 END) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?", e.ID, edit.actor, f.data.Workspace.ID, edit.id).Scan(&total, &matching)
				if err != nil || total != 1 || matching != 1 {
					t.Fatalf("%s events=%d matching=%d err=%v", edit.id, total, matching, err)
				}
			}
			state, err := view.WorkspacePeerState(ctx, ws)
			if err != nil || state.Current {
				t.Fatalf("partial image current=%t err=%v", state.Current, err)
			}
			if err := view.RefreshInstalledMetadataSource(ctx, ws); err != nil {
				t.Fatal(err)
			}
			state, err = view.WorkspacePeerState(ctx, ws)
			if err != nil || !state.Current || state.InstalledRevision != state.MetadataRevision {
				t.Fatalf("after catch-up current=%t installed=%d SQL=%d err=%v", state.Current, state.InstalledRevision, state.MetadataRevision, err)
			}
			fresh := coldIncrementalReloadedView(t, f, ws)
			actual, expected := scaleColdTeamNative(t, view, ws), scaleColdTeamNative(t, fresh, ws)
			// No preferences are stored for the added accounts. Each read
			// synthesizes defaults with its own UpdatedAt. Compare every
			// other field, including all persisted timestamps.
			for _, data := range []*domain.Bootstrap{&actual, &expected} {
				for _, id := range []string{member.ID, editor.ID} {
					settings, ok := data.UserSettings[id]
					preferences, found := data.NotificationPreferences[id]
					if !ok || !found {
						t.Fatal("missing new member defaults")
					}
					settings.UpdatedAt, preferences.UpdatedAt = time.Time{}, time.Time{}
					data.UserSettings[id], data.NotificationPreferences[id] = settings, preferences
				}
			}
			policy, ok := view.storedWorkspace(ws)
			wantPolicy, found := fresh.storedWorkspace(ws)
			if !ok || !found || !reflect.DeepEqual(policy, wantPolicy) || !reflect.DeepEqual(actual, expected) {
				t.Fatal("recovered image or policy differs from a fresh SQL reload")
			}
		})
	}
}
