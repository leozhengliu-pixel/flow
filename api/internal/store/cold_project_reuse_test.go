package store

import (
	"maps"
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
		reads, trace := refreshColdProjectRows(t, view, ws)
		got := coldIncrementalAssertExact(t, peer, view, ws, summary)
		if got.Projects[3].Summary != summary || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 || trace.LockedReload != 0 {
			t.Fatalf("unexpected refresh for %q: %+v", summary, trace)
		}
		if reads != 1 {
			t.Errorf("%s: project body reads = %d, want 1", summary, reads)
		}
	}
}

func refreshColdProjectRows(t *testing.T, view *SQLiteStore, ws string) (int, WorkspaceReloadTrace) {
	t.Helper()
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
	return reads, trace
}

func TestColdProjectLabelReuse(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	changeLabel := func(description string, recoveries int) {
		t.Helper()
		ctx := WithMetadataFields(WithColdWork(t.Context(), "peer label edit"), "labels")
		if err := peer.MutateWorkspace(ctx, ws, "label.updated", "", nil, func(data *domain.Bootstrap) error {
			data.Labels[0].Description = description
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_, trace := refreshColdProjectRows(t, view, ws)
		if trace.DeltaAttempts != 1 || trace.FullAttempts != 0 || trace.ProjectRecoveries != recoveries {
			t.Fatalf("%s: unexpected label refresh %+v", description, trace)
		}
	}
	edit := func(step, label string) {
		t.Helper()
		ctx := WithMetadataFields(WithColdWork(t.Context(), "peer project edit"), "projects")
		if err := peer.MutateWorkspace(ctx, ws, "project.updated", "", nil, func(data *domain.Bootstrap) error {
			data.Projects[3].LabelIDs = []string{"ci-label-3", label}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		reads, trace := refreshColdProjectRows(t, view, ws)
		if reads != 1 || trace.DeltaAttempts != 1 || trace.ProjectRecoveries != 0 || trace.FullAttempts != 0 || trace.LockedReload != 0 {
			t.Fatalf("%s: project body reads = %d, want 1, trace %+v", step, reads, trace)
		}
		coldIncrementalAssertExact(t, peer, view, ws, step)
	}

	changeLabel("warm label counts", 0)
	edit("after label change", "ci-label-0")
	if err := view.ReloadAllWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	edit("after catalog reload", "ci-label-1")

	// Model a prior root with an equivalent empty projects array. Rebuilding
	// the field preserves the versions of its canonical project rows.
	key := coldLabelCacheKey{view.metadataResidency, ws}
	known, ok := knownColdPublication(key)
	if !ok {
		t.Fatal("missing installed publication")
	}
	defer known.source.Release()
	prior := *known.state
	prior.occurrences = maps.Clone(prior.occurrences)
	delete(prior.occurrences, "projects")
	if err := prior.readRoot([]byte(`{"projects":[ ]}`)); err != nil {
		t.Fatal(err)
	}
	rememberInstalledPublication(key, known.source, &prior)
	changeLabel("rebuild project field", 1)
	edit("after project field rebuild", "ci-label-2")
}
