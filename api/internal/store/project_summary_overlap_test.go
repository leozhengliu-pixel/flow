package store

import (
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Existing editors preserve the viewer. A first-time editor also appends
// a directory row. A conflicting project or directory change must retry.
func TestProjectScopedSummaryExistingEditors(t *testing.T) {
	for _, mode := range []string{"different", "same", "local", "joining", "joining-local", "joining-same", "joining-sync"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			joining := strings.HasPrefix(mode, "joining")
			local := mode == "local" || mode == "joining-local"
			same := mode == "same" || mode == "joining-same"
			first, firstToken := rotationMember(t, f, !joining)
			second, secondToken := rotationMember(t, f, true)
			if first.ID == second.ID || first.ID == f.data.Viewer.ID || second.ID == f.data.Viewer.ID {
				t.Fatal("fixture needs three distinct editors")
			}
			view := coldIncrementalReloadedView(t, f, ws)
			peer := view
			if !local {
				peer = coldIncrementalReloadedView(t, f, ws)
			}
			other := "ci-project-08"
			wantCalls := 1
			if same {
				other = summaryProjectID
				wantCalls = 2
			}
			before := readSummaryRotation(t, f, first, !joining, false)
			if mode == "joining-sync" {
				wantCalls = 2
			}
			write := WithProjectResourceSession(summaryEditContext(t.Context(), first), firstToken, allowProjectFixtureMethod)
			var calls, published int
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if local && e.AggregateID == other && e.ActorID == second.ID {
					return
				}
				published++
				if e.ActorID != first.ID || e.AggregateID != summaryProjectID {
					t.Errorf("wrong event author or project")
				}
			})
			err := editSummary(write, view, ws, "first wins", func(data *domain.Bootstrap) error {
				calls++
				if data.Viewer.ID != first.ID {
					t.Fatal("callback received a different actor")
				}
				if calls > 1 {
					if same && data.Projects[0].Summary != "second edit" {
						t.Error("retry did not see the newer project")
					}
					return nil
				}
				ctx := WithProjectResourceSession(summaryEditContext(t.Context(), second), secondToken, allowProjectFixtureMethod)
				scope := MetadataRecordScope{Write: []RecordKey{{"projects", other}}}
				summary := "second edit"
				ok, err := peer.TryProjectSummary(ctx, ws, f.data.Workspace.ID, other, domain.ProjectMutationInput{Summary: &summary}, scope, func(otherData *domain.Bootstrap) error {
					otherData.Projects[0].Summary = summary
					otherData.Projects[0].UpdatedAt = time.Now().UTC()
					return nil
				})
				if !ok {
					t.Fatal("peer bypassed the summary writer")
				}
				if err == nil && mode == "joining-sync" {
					if n, e := f.syncMemberDirectory(t.Context(), ws, first.ID); e != nil || n != 1 {
						t.Fatalf("sync added %d: %v", n, e)
					}
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if documentPointStoredProject(t, f, summaryProjectID).Summary != "first wins" {
				t.Error("missing final project")
			}
			if !same && documentPointStoredProject(t, f, other).Summary != "second edit" {
				t.Error("lost peer edit")
			}
			wantViewer, wantRoot := before.viewer, before.root
			if local {
				policy, found := view.storedWorkspace(ws)
				if !found || !resourceWireEqual(policy.Viewer, wantViewer) {
					t.Error("local policy has the wrong default viewer")
				}
				source, err := view.retainMetadataLogicalSource(t.Context(), ws)
				if err != nil {
					t.Fatal(err)
				}
				defer source.Release()
				if !source.behind.Load() {
					t.Error("overlapping write was certified as current")
				}
				for _, item := range []struct{ id, summary string }{{summaryProjectID, "first wins"}, {other, "second edit"}} {
					data, err := source.Select(t.Context(), MetadataRecordScope{Read: []RecordKey{{"projects", item.id}}}, metadataWorkBytes())
					if err != nil || len(data.Projects) != 1 || data.Projects[0].Summary != item.summary || data.Viewer.ID != wantViewer.ID {
						t.Errorf("installed project or editor mismatch for %s: %v", item.id, err)
					}
				}
			}
			state := readSummaryRotation(t, f, first, true, false)
			if joining && (state.member != 1 || state.usersField != before.usersField+1 || state.epoch != before.epoch+1) {
				t.Fatalf("expected a single directory insertion, member=%d users delta=%d epoch delta=%d", state.member, state.usersField-before.usersField, state.epoch-before.epoch)
			}
			if !resourceWireEqual(state.viewer, wantViewer) || state.root != wantRoot {
				t.Error("SQL viewer is stale")
			}
			for _, e := range []struct{ id, actor string }{{summaryProjectID, first.ID}, {other, second.ID}} {
				var n int
				if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=? AND actor_id=?", f.data.Workspace.ID, e.id, e.actor).Scan(&n); err != nil || n != 1 {
					t.Fatalf("persisted events=%d err=%v", n, err)
				}
			}
			if calls != wantCalls || published != 1 {
				t.Fatalf("callbacks=%d want=%d published=%d", calls, wantCalls, published)
			}
		})
	}
}
