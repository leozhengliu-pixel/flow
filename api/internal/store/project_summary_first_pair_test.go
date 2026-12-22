package store

import (
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A peer commits after the caller's snapshot but before its final fence.
// The targets, sessions and editors are different. Keep both defaults
// unchanged and vary only whether the peer has a directory entry.
func TestProjectScopedSummaryFirstPair(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		localReady, peerReady bool
	}{
		{"cold", false, false}, {"peer-ready", false, true}, {"local-ready", true, false}, {"both-ready", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			local, lt := rotationMember(t, f, tc.localReady)
			remote, rt := rotationMember(t, f, tc.peerReady)
			view := coldIncrementalReloadedView(t, f, ws)
			peer := coldIncrementalReloadedView(t, f, ws)
			before := readSummaryRotation(t, f, local, tc.localReady, false)
			const other = "ci-project-08"
			localCalls, peerCalls := 0, 0
			ctx := t.Context()
			edit := WithProjectResourceSession(summaryEditContext(ctx, local), lt, allowProjectFixtureMethod)
			err := editSummary(edit, view, ws, "local value", func(b *domain.Bootstrap) error {
				localCalls++
				if b.Viewer.ID != local.ID {
					t.Fatal("wrong local editor")
				}
				if localCalls > 1 {
					return nil
				}
				c := WithProjectResourceSession(summaryEditContext(ctx, remote), rt, allowProjectFixtureMethod)
				scope := MetadataRecordScope{Write: []RecordKey{{"projects", other}}}
				value := "peer value"
				handled, err := peer.TryProjectSummary(c, ws, f.data.Workspace.ID, other, domain.ProjectMutationInput{Summary: &value}, scope, func(b *domain.Bootstrap) error {
					peerCalls++
					if b.Viewer.ID != remote.ID || len(b.Projects) != 1 || b.Projects[0].ID != other {
						t.Fatal("wrong peer input")
					}
					b.Projects[0].Summary = value
					b.Projects[0].UpdatedAt = time.Now().UTC()
					return nil
				})
				if !handled || err != nil {
					t.Fatalf("peer handled=%t err=%v", handled, err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			after := readSummaryRotation(t, f, local, true, false)
			readSummaryRotation(t, f, remote, true, false)
			var additions int64
			for _, ready := range []bool{tc.localReady, tc.peerReady} {
				if !ready {
					additions++
				}
			}
			t.Logf("callbacks=%d/%d root=%d epoch=%d users=%d", localCalls, peerCalls, after.root-before.root, after.epoch-before.epoch, after.usersField-before.usersField)
			if after.root != before.root || after.epoch != before.epoch+additions || after.usersField != before.usersField+additions || !resourceWireEqual(after.viewer, before.viewer) {
				t.Fatal("unexpected workspace or directory change")
			}
			if peerCalls != 1 || localCalls != 1 && tc.peerReady || localCalls != 2 && !tc.peerReady {
				t.Fatal("unexpected cross-project retry")
			}
			for id, actor := range map[string]string{summaryProjectID: local.ID, other: remote.ID} {
				var count, matching int
				if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*), COUNT(CASE WHEN actor_id=? THEN 1 END) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?", actor, f.data.Workspace.ID, id).Scan(&count, &matching); err != nil || count != 1 || matching != 1 {
					t.Fatalf("event count=%d matching=%d err=%v", count, matching, err)
				}
			}
		})
	}
}
