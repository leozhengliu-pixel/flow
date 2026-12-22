package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A catalog page is ordered by updatedAt. Moving a record across the
// boundary must revoke the cursor even when the shared checkpoint survives.
func TestProjectSharedCatalogCursor(t *testing.T) {
	f, view, ws := summaryCompactFixture(t)
	ctx := t.Context()
	for i := 0; i < 10; i++ {
		page, err := view.BackfillMetadataCatalog(ctx, ws, "projects")
		if err != nil {
			t.Fatal(err)
		}
		if page.Complete {
			break
		}
	}
	rawRevision := func() string {
		var raw string
		if err := f.db.QueryRowContext(ctx, "SELECT revision FROM metadata_catalog_collections WHERE workspace_key=? AND field='projects' AND phase=2 AND omissions=0", ws).Scan(&raw); err != nil || raw == "" {
			t.Fatalf("checkpoint: %v", err)
		}
		return raw
	}
	q := PageRequest{Kind: "projects", Order: "updatedAt", Limit: 1}
	before, err := view.ReadMetadataCatalogPage(ctx, ws, q)
	if err != nil || len(before.Items) != 1 || before.Next == "" || before.Items[0].Key.ID == summaryProjectID {
		t.Fatalf("page boundary: %v", err)
	}
	initial := rawRevision()
	if err := editSummary(summaryEditContext(ctx, f.data.Viewer), view, ws, "shared order", nil); err != nil {
		t.Fatal(err)
	}
	if f.dialect != "sqlite" && rawRevision() != initial {
		t.Fatal("project summary still rewrote the collection checkpoint")
	}
	after, err := view.ReadMetadataCatalogPage(ctx, ws, q)
	if err != nil || len(after.Items) != 1 || after.Items[0].Key.ID != summaryProjectID || after.Revision == before.Revision {
		t.Fatalf("missing revision: %v", err)
	}
	status, err := view.MetadataCatalogStatus(ctx, ws, "projects")
	if err != nil || status.Revision != after.Revision {
		t.Fatalf("unmatched status: %v", err)
	}
	q.Cursor = before.Next
	if _, err := view.ReadMetadataCatalogPage(ctx, ws, q); !errors.Is(err, ErrMetadataCursor) {
		t.Fatalf("stale page: %v", err)
	}
}

func TestProjectSharedCatalogParallel(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent writers")
	}
	f, view, ws := summaryCompactFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for i := 0; i < 10; i++ {
		page, err := view.BackfillMetadataCatalog(ctx, ws, "projects")
		if err != nil {
			t.Fatal(err)
		}
		if page.Complete {
			break
		}
	}
	var arrivals atomic.Int32
	ready := make(chan struct{})
	var wg sync.WaitGroup
	ids := [2]string{summaryProjectID, "ci-project-08"}
	var result [2]error
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			met := false
			c := WithSQLStatementArgsObserverForTesting(summaryEditContext(ctx, f.data.Viewer), func(q string, args []any) {
				if !met && strings.Contains(q, "INSERT INTO metadata_catalog(") && len(args) > 2 && args[1] == "projects" && args[2] == id {
					met = true
					if arrivals.Add(1) == 2 {
						close(ready)
					}
					select {
					case <-ready:
					case <-ctx.Done():
						t.Errorf("serialized after checkpoint: %s", id)
					}
				}
			})
			value := "parallel " + id
			ok, err := view.TryProjectSummary(c, ws, f.data.Workspace.ID, id, domain.ProjectMutationInput{Summary: &value}, MetadataRecordScope{Write: []RecordKey{{"projects", id}}}, func(b *domain.Bootstrap) error {
				b.Projects[0].Summary = value
				b.Projects[0].UpdatedAt = time.Now().UTC()
				return nil
			})
			if !ok && err == nil {
				err = errors.New("summary declined")
			}
			if err != nil {
				cancel()
			}
			result[i] = err
		}()
	}
	wg.Wait()
	if arrivals.Load() != 2 || result[0] != nil || result[1] != nil {
		t.Fatalf("arrivals=%d errors=%v", arrivals.Load(), result)
	}
	var revisions, events int
	if err := f.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=? AND kind='projects_catalog'", ws).Scan(&revisions); err != nil || revisions != 2 {
		t.Fatalf("revisions=%d err=%v", revisions, err)
	}
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id IN (?,?)", f.data.Workspace.ID, ids[0], ids[1]).Scan(&events); err != nil || events != 2 {
		t.Fatalf("events=%d err=%v", events, err)
	}
}

func TestProjectSharedCatalogNoUpgrade(t *testing.T) {
	attempt := &projectCatalogAttempt{}
	tx := &sqlTx{projectCatalogAttempt: attempt, sharedProjectCatalog: true}
	if err := tx.deferRecordJournalBudget(); !errors.Is(err, ErrConcurrentWrite) || !attempt.exclusive {
		t.Fatalf("budget must roll back without a lock upgrade: %v", err)
	}
	other := &sqlTx{projectCatalogAttempt: attempt}
	if shared, err := other.shareProjectCatalog(t.Context(), recordJournalDirty{}, &metadataCatalogRow{}); shared || err != nil {
		t.Fatalf("shared retry %v %v", shared, err)
	}
}
