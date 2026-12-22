package store

import (
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// A summary change needs the new row both for label counts and for the
// project patch. Compare the complete installed image to an independent
// reload and count only point reads from this writer's refresh transaction.
func TestColdIncrementalPublicationProjectRowReuse(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	for _, summary := range []string{"first edit", "second edit"} {
		if err := peer.MutateWorkspace(WithColdWork(t.Context(), "peer project edit"), ws, "project.updated", "", nil, func(data *domain.Bootstrap) error {
			data.Projects[3].Summary = summary
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		reads := 0
		var trace WorkspaceReloadTrace
		ctx := WithSQLStatementArgsObserverForTesting(WithWorkspaceReloadTrace(t.Context(), &trace), func(query string, args []any) {
			if len(args) == 4 && args[1] == ws && args[2] == "projects" &&
				strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?") {
				reads++
			}
		})
		if err := view.RefreshInstalledMetadataSource(ctx, ws); err != nil {
			t.Fatal(err)
		}
		got := coldIncrementalAssertExact(t, peer, view, ws, summary)
		if got.Projects[3].Summary != summary || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 || trace.LockedReload != 0 {
			t.Fatalf("unexpected refresh for %q: %+v", summary, trace)
		}
		if reads != 1 {
			t.Errorf("%s: project body reads = %d, want 1", summary, reads)
		}
	}
}
