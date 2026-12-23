package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"

	"github.com/alicebob/miniredis/v2"
)

// Exercise the shared tier on every query, independent of the admission
// window. Count this reader's cache calls, including hits on empty results.
type searchCoverageCache struct {
	*coordination.Redis
	calls, hits int
}

func (c *searchCoverageCache) SharedCacheSearchReusable(string, string, string, []string) bool {
	return true
}

func (c *searchCoverageCache) SharedCacheDo(ctx context.Context, key string, compute func(context.Context) ([]byte, error)) ([]byte, bool, error) {
	c.calls++
	raw, hit, err := c.Redis.SharedCacheDo(ctx, key, compute)
	if hit {
		c.hits++
	}
	return raw, hit, err
}

func TestSearchMetadataCacheCoverage(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	workspace := f.data.Workspace.URLKey
	project := domain.Project{ID: "search-coverage", Name: "Kestrel01", TeamIDs: []string{f.data.Teams[0].ID}, UpdatedAt: time.Now().UTC()}
	view, policy, access := searchCatalogPageReader(t, f, []domain.Project{project})
	readSearchCopyFixture(t, f, "projects", project.ID).install(t, f, "projects", project.ID)

	// The final stamp check must use the connection held by the fill.
	f.db.SetMaxOpenConns(1)
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Cache: coordination.SharedCacheConfig{OpTimeout: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	defer coordinator.Close()
	cache := &searchCoverageCache{Redis: coordinator}
	view.SetWorkspaceCoordinator(cache)

	check := func(name, interrupt, restore string, args ...any) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			search := func(term string, limit, want int) {
				t.Helper()
				q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: workspace, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{term}, Limit: limit, CredentialID: name}
				got, err := view.SearchMetadata(ctx, policy, q)
				if err != nil {
					t.Fatal(err)
				}
				if len(got.Projects) != want || want == 1 && got.Projects[0].ID != project.ID {
					t.Errorf("term %q limit %d returned %d projects, want %d", term, limit, len(got.Projects), want)
				}
			}
			hits := cache.hits
			for range 2 {
				search(project.Name, 1, 1)
				search("Puffinzz", 1, 0)
			}
			if cache.hits != hits+2 {
				t.Fatal("expected one positive and one negative cache hit")
			}
			calls := cache.calls
			func() {
				if _, err := f.db.ExecContext(ctx, interrupt, args...); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := f.db.ExecContext(t.Context(), restore, args...); err != nil {
						t.Fatal(err)
					}
				}()
				search(project.Name, 1, 0)
				search("Puffinzz", 1, 0)
				// Same term, different key. This transient miss must stay local.
				search(project.Name, 2, 0)
				if cache.calls != calls {
					t.Errorf("lookup or fill during coverage gap: %d calls", cache.calls-calls)
				}
			}()
			search(project.Name, 2, 1)
			hits = cache.hits
			search(project.Name, 2, 1)
			if cache.hits != hits+1 {
				t.Error("cache did not resume after coverage repair")
			}
		})
	}
	check("unrelated-dirty",
		`INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES('search-gap',?,'teams','unrelated','workspace_metadata_records')`,
		`DELETE FROM record_journal_dirty WHERE tx_id='search-gap' AND workspace_key=?`, workspace)
	check("coverage",
		`INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')`,
		`DELETE FROM record_journal_coverage WHERE workspace_key=?`, workspace)
	// Never change global capture state on a shared integration database.
	if f.dialect == "sqlite" && config.URL == "" {
		check("capture-disabled", `UPDATE record_journal_mode SET capturing=0 WHERE id=1`, `UPDATE record_journal_mode SET capturing=1 WHERE id=1`)
		check("inline-dirty",
			`UPDATE record_journal_context SET keys=jsonb_array(jsonb_object('workspace',?,'field','teams','id','unrelated','source','workspace_metadata_records')) WHERE id=1`,
			`UPDATE record_journal_context SET keys='[]' WHERE id=1 AND json_extract(keys,'$[0].workspace')=?`, workspace)
	}
}

// A committed gap can begin after cache admission and end before the
// post-fill stamp. Neither the generation nor any field version changes.
func TestSearchMetadataCacheTransientGap(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	project := domain.Project{ID: "cache-gap-project", Name: "Kestrel01", TeamIDs: []string{f.data.Teams[0].ID}, UpdatedAt: time.Now().UTC()}
	view, policy, access := searchCatalogPageReader(t, f, []domain.Project{project})
	customer := domain.Customer{ID: "cache-gap-customer", Name: "Zephyr"}
	putSearchFixture(t, f, "customers", customer.ID, customer)
	readSearchCopyFixture(t, f, "customers", customer.ID).install(t, f, "customers", customer.ID)
	readSearchCopyFixture(t, f, "projects", project.ID).install(t, f, "projects", project.ID)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(ctx, coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Cache: coordination.SharedCacheConfig{OpTimeout: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	defer coordinator.Close()
	cache := &searchCoverageCache{Redis: coordinator}
	view.SetWorkspaceCoordinator(cache)

	// Reserve an independent writer. All candidate and stamp reads must
	// fit on the other connection, even while the observer writes a marker.
	f.db.SetMaxOpenConns(2)
	writer, err := f.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	for _, kind := range []string{"customer", "project"} {
		t.Run(kind, func(t *testing.T) {
			// A short term avoids batched hits on all three databases.
			// TeamIDs forces a canonical project search without a catalog.
			q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: workspace, Access: &access}, Types: map[string]bool{kind: true}, Terms: []string{"Z"}, Limit: 10}
			if kind == "project" {
				q.Scope.TeamIDs = project.TeamIDs
				q.Terms = []string{"K"}
			}
			search := func(run context.Context, want int) {
				t.Helper()
				got, err := view.SearchMetadata(run, policy, q)
				if err != nil {
					t.Fatal(err)
				}
				if n := len(got.Customers) + len(got.Projects); n != want {
					t.Errorf("got %d %s matches, want %d", n, kind, want)
				}
			}
			exec := func(query string) {
				t.Helper()
				if _, err := writer.ExecContext(ctx, rewriteSQL(query, f.dialect), workspace); err != nil {
					t.Fatal(err)
				}
			}
			const clearGap = `DELETE FROM record_journal_dirty WHERE tx_id='search-transient' AND workspace_key=?`
			inserted, cleared := false, false
			defer func() {
				if inserted && !cleared {
					exec(clearGap)
				}
			}()
			observed := WithSQLStatementObserver(ctx, func(query string) {
				if !inserted && strings.Contains(query, "metadata_search_documents s") {
					exec(`INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES('search-transient',?,'teams','unrelated','workspace_metadata_records')`)
					inserted = true
				}
			})
			observed = WithSearchMetadataTiming(observed, func(phase string, _ time.Duration) {
				if inserted && !cleared && phase == "page_"+kind {
					exec(clearGap)
					cleared = true
				}
			})
			search(observed, 0)
			if !cleared {
				t.Fatal("did not bracket candidate read with the journal gap")
			}
			hits := cache.hits
			search(ctx, 1)
			if cache.hits != hits {
				t.Error("cached transient empty result survived repair")
			}
			search(ctx, 1)
			if cache.hits != hits+1 {
				t.Error("healthy result was not reused")
			}
		})
	}
}
