package store

import (
	"context"
	"errors"
	"testing"
)

func TestReloadTraceInterruptedBuild(t *testing.T) {
	_, view, ws := coldIncrementalFixture(t)
	forgetColdPublications(view.metadataResidency, ws)
	var trace WorkspaceReloadTrace
	ctx, cancel := context.WithCancel(WithWorkspaceReloadTrace(t.Context(), &trace))
	defer cancel()
	var began bool
	ctx = WithSQLStatementObserver(ctx, func(string) {
		if !began {
			began = true
			cancel()
		}
	})
	handled, err := view.reloadResidentWorkspaceOptimistic(ctx, ws)
	if !handled || !began || !errors.Is(err, context.Canceled) {
		t.Fatalf("handled=%v began=%v err=%v", handled, began, err)
	}
	if trace.FullAttempts != 1 || trace.FullBuild <= 0 || trace.InstallWait != 0 {
		t.Fatalf("interrupted build missing from trace: %+v", trace)
	}
}
