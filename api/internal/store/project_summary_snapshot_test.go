package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A peer edits a project after we read the versioned header and before
// we read its full contents. Each callback needs its own consistent image.
func TestProjectScopedSummaryPreparationSnapshot(t *testing.T) {
	for _, which := range []string{"distinct", "same"} {
		t.Run(which, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			first, token := rotationMember(t, f, true)
			second, otherToken := rotationMember(t, f, true)
			local := coldIncrementalReloadedView(t, f, ws)
			peer := coldIncrementalReloadedView(t, f, ws)
			target := "ci-project-08"
			if which == "same" {
				target = summaryProjectID
			}
			initial := documentPointStoredProject(t, f, summaryProjectID).Summary
			const one, two = "separate edit by peer", "final edit by local"
			if initial == one || initial == two {
				t.Fatal("fixture summaries overlap")
			}
			var sawHeader, interleaved bool
			var observed []string
			var peerEvents, localEvents, locked int
			peer.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.Type == "project.updated" && e.AggregateID == target && e.ActorID == second.ID {
					peerEvents++
				}
			})
			local.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.Type == "project.updated" && e.AggregateID == summaryProjectID && e.ActorID == first.ID {
					localEvents++
				}
			})
			write, trace := startMutationTrace(WithProjectResourceSession(summaryEditContext(ctx, first), token, allowProjectFixtureMethod))
			write = WithSQLStatementObserver(write, func(q string) {
				if trace.holdsLock() {
					locked++
				}
				if interleaved {
					return
				}
				if strings.Contains(q, "SELECT m.generation,b.version,e.epoch,") {
					sawHeader = true
				}
				if !sawHeader || !strings.Contains(q, "SELECT role,status FROM workspace_memberships WHERE") {
					return
				}
				interleaved = true
				remote := WithProjectResourceSession(summaryEditContext(ctx, second), otherToken, allowProjectFixtureMethod)
				value := one
				scope := MetadataRecordScope{Write: []RecordKey{{"projects", target}}}
				handled, err := peer.TryProjectSummary(remote, ws, f.data.Workspace.ID, target, domain.ProjectMutationInput{Summary: &value}, scope, func(data *domain.Bootstrap) error {
					data.Projects[0].Summary = one
					data.Projects[0].UpdatedAt = time.Now().UTC()
					return nil
				})
				if !handled || err != nil {
					t.Fatalf("peer handled=%t err=%v", handled, err)
				}
			})
			err := editSummary(write, local, ws, two, func(data *domain.Bootstrap) error {
				if !interleaved || data.Viewer.ID != first.ID {
					t.Fatal("unexpected callback order or editor")
				}
				observed = append(observed, data.Projects[0].Summary)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if !interleaved || localEvents != 1 || peerEvents != 1 || locked != 0 {
				t.Fatalf("interleaved=%t events=%d/%d locked=%d", interleaved, localEvents, peerEvents, locked)
			}
			if documentPointStoredProject(t, f, summaryProjectID).Summary != two || which == "distinct" && documentPointStoredProject(t, f, target).Summary != one {
				t.Fatal("lost committed edit")
			}
			want := 1
			if which == "same" {
				want = 2
			}
			t.Logf("dialect=%s callbacks=%d firstMatchesHeader=%t events=%d/%d locked=%d", f.dialect, len(observed), len(observed) > 0 && observed[0] == initial, localEvents, peerEvents, locked)
			if len(observed) != want || observed[0] != initial || which == "same" && observed[1] != one {
				t.Fatal("inconsistent preparation snapshot or unnecessary callback replay")
			}
		})
	}
}
