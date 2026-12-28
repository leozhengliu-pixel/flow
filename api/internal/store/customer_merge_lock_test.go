package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Both writers select the original workspace again. Hold the summary edit
// at its account write until the database reports the merge waiting on it.
func TestCustomerMergeProjectSummaryLockOrder(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	const source, target, summary = "customer_source", "customer_target", "edited summary"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "merge fixture"), ws, "test.merge_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Customers = append(data.Customers, domain.Customer{ID: source}, domain.Customer{ID: target})
		data.CustomerRequests = append(data.CustomerRequests, domain.CustomerRequest{ID: "request_link", CustomerID: source, ProjectID: summaryProjectID})
		for i := range data.Projects {
			if data.Projects[i].ID == summaryProjectID {
				data.Projects[i].Customers = []string{source}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	actor, token := rotationMember(t, f, true)
	other := selectedExtraWorkspace(t, f, ws+"-selected").Workspace.URLKey
	peer, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), ws, other)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.releaseMetadataLogicalSources)
	peer.metadataResidency.requireCoverage = true

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	merge, mergeTrace := startMutationTrace(WithScopedSelectionWrite(ContextWithActor(ctx, f.data.Viewer)))
	edit, editTrace := startMutationTrace(WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod))
	scope := MetadataRecordScope{
		Read:  []RecordKey{{"workspaceSettings", "featureSettings"}},
		Write: []RecordKey{{"customers", source}, {"customers", target}},
	}
	move := func(data *domain.Bootstrap) error {
		if len(data.Customers) != 2 || len(data.CustomerRequests) != 1 || len(data.Projects) != 1 || data.Projects[0].ID != summaryProjectID {
			return errors.New("unexpected merge selection")
		}
		data.Customers = slices.DeleteFunc(data.Customers, func(c domain.Customer) bool { return c.ID == source })
		data.Customers[0].UpdatedAt = time.Now().UTC()
		data.CustomerRequests[0].CustomerID = target
		data.Projects[0].Customers = []string{target}
		return nil
	}

	waitForPeer := fixtureLockWait(t, ctx, f.SQLiteStore)
	projectLock := make(chan struct{}, 1)
	merge = WithSQLStatementArgsObserverForTesting(merge, func(q string, args []any) {
		if strings.Contains(q, "FROM workspace_metadata_records") && strings.HasSuffix(q, " FOR UPDATE") &&
			len(args) == 3 && args[1] == "projects" && args[2] == summaryProjectID {
			select {
			case projectLock <- struct{}{}:
			default:
			}
		}
	})
	done := make(chan struct{})
	var mergeErr error
	started := false
	edit = WithSQLStatementObserver(edit, func(q string) {
		if started || !strings.HasPrefix(q, "INSERT INTO account_state(") {
			return
		}
		started = true
		go func() {
			defer close(done)
			mergeErr = f.MutateWorkspaceScopedWithFallback(merge, ws, "customer.merged", source, map[string]string{"targetCustomerId": target}, scope, move)
		}()
		select {
		case <-projectLock:
		case <-done:
			t.Fatalf("merge did not lock the linked project: %v", mergeErr)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if !waitForPeer(done) {
			t.Errorf("merge finished before waiting for the project: %v", mergeErr)
		}
	})
	editErr := editSummary(edit, peer, ws, summary, nil)
	if !started || !slices.ContainsFunc(editTrace.stages, func(stage mutationStage) bool { return stage.name == "summary-fenced" }) {
		t.Fatalf("summary did not select the workspace: %v", editErr)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if editErr != nil || mergeErr != nil {
		t.Fatalf("summary: %v, merge: %v", editErr, mergeErr)
	}
	for writer, trace := range map[string]*mutationTrace{"summary": editTrace, "merge": mergeTrace} {
		for _, stage := range trace.stages {
			if stage.name == "deadlock-retry" {
				t.Fatalf("%s needed a deadlock retry", writer)
			}
		}
	}
	p := documentPointStoredProject(t, f, summaryProjectID)
	if p.Summary != summary || !slices.Equal(p.Customers, []string{target}) {
		t.Fatal("stored project must retain both changes")
	}
}
