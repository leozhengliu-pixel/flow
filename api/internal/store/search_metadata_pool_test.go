package store

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"

	"github.com/alicebob/miniredis/v2"
)

// Keep the real cache's key construction and flight arbitration. The first
// request searches only documents. Pause its fill after claiming the key,
// before it can borrow a SQL connection. The second request will first fill
// projects, then either join that document flight or finish independently.
type searchPoolCache struct {
	*coordination.Redis
	documentKey string
	claimed     chan struct{}
	release     chan struct{}
	waiting     chan struct{}
}

func (*searchPoolCache) SharedCacheSearchReusable(string, string, string, []string) bool {
	return true
}

func (c *searchPoolCache) SharedCacheDo(ctx context.Context, key string, compute func(context.Context) ([]byte, error)) ([]byte, bool, error) {
	if c.documentKey == "" {
		return c.Redis.SharedCacheDo(ctx, key, func(ctx context.Context) ([]byte, error) {
			c.documentKey = key
			close(c.claimed)
			select {
			case <-c.release:
				return compute(ctx)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	}
	if key == c.documentKey {
		// SharedCache.Do selects on Done while waiting on the leader.
		ctx = &waitingContext{Context: ctx, waiting: c.waiting}
	}
	return c.Redis.SharedCacheDo(ctx, key, compute)
}

func TestSearchMetadataCacheSingleConnection(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	const term = "Kestrel01"
	seed := WithMetadataFields(WithColdWork(t.Context(), "workspace fixture"), "projects", "documents")
	err := f.MutateWorkspace(seed, workspace, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		teams := []string{f.data.Teams[0].ID}
		now := time.Now().UTC()
		data.Projects = append(data.Projects, domain.Project{ID: "pool-project", Name: term, TeamIDs: teams, UpdatedAt: now})
		data.Documents = append(data.Documents, domain.Document{ID: "pool-document", Title: term, Creator: f.data.Viewer, TeamIDs: teams, UpdatedAt: now})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, workspace)
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	policy, access, err := f.IssueQueryAccess(t.Context(), workspace, f.data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	pool := view.db.DB
	if view.db.snapshots != nil {
		pool = view.db.snapshots
	}
	poolLimit := pool.Stats().MaxOpenConnections
	defer pool.SetMaxOpenConns(poolLimit)
	pool.SetMaxOpenConns(1)

	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Cache: coordination.SharedCacheConfig{OpTimeout: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	defer coordinator.Close()
	cache := &searchPoolCache{Redis: coordinator, claimed: make(chan struct{}), release: make(chan struct{}), waiting: make(chan struct{})}
	view.SetWorkspaceCoordinator(cache)

	// The deadline guards test cleanup only. Diagnose the cycle from both
	// waits, without inferring that a query is blocked from elapsed time.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	type result struct {
		data domain.Bootstrap
		err  error
	}
	search := func(ctx context.Context, projects bool) <-chan result {
		done := make(chan result, 1)
		wg.Go(func() {
			q := SearchMetadataQuery{
				Scope: IssueRecordQuery{Workspace: workspace, Access: &access},
				Types: map[string]bool{"document": true, "project": projects},
				Terms: []string{term}, Limit: 5,
			}
			got, err := view.SearchMetadata(ctx, policy, q)
			done <- result{got, err}
		})
		return done
	}
	leader := search(ctx, false)
	select {
	case <-cache.claimed:
	case got := <-leader:
		t.Fatalf("document search bypassed the cold fill: %v", got.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if cache.documentKey == "" || pool.Stats().InUse != 0 {
		t.Fatal("expected a document flight with the only connection free")
	}

	mixed := search(ctx, true)
	var combined result
	select {
	case <-cache.waiting:
		// The document leader is still paused. The only possible owner
		// of the connection is the mixed search now waiting on that leader.
		before := pool.Stats()
		close(cache.release)
		if before.InUse != 0 {
			for pool.Stats().WaitCount == before.WaitCount {
				select {
				case got := <-leader:
					t.Fatalf("leader returned without queuing for the held connection: %v", got.err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				default:
					runtime.Gosched()
				}
			}
			t.Fatal("mixed search waits on document fill while holding the only connection, and the fill is queued for that connection")
		}
		combined = <-mixed
	case combined = <-mixed:
		// A batch may avoid waiting by computing its own document result.
		close(cache.release)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	single := <-leader
	for _, got := range []result{single, combined} {
		if got.err != nil || len(got.data.Documents) != 1 || got.data.Documents[0].ID != "pool-document" {
			t.Fatalf("documents=%d err=%v", len(got.data.Documents), got.err)
		}
	}
	if len(single.data.Projects) != 0 || len(combined.data.Projects) != 1 || combined.data.Projects[0].ID != "pool-project" {
		t.Fatalf("unexpected project counts: single=%d mixed=%d", len(single.data.Projects), len(combined.data.Projects))
	}
}

// Force a collision on the actual key. Only the cache wait uses Done on
// the observed context. The private compute uses the original snapshot.
type pinnedSearchCache struct {
	*coordination.Redis
	keys   []string
	waited bool
}

func (*pinnedSearchCache) SharedCacheSearchReusable(string, string, string, []string) bool {
	return true
}

func (c *pinnedSearchCache) SharedCacheDo(ctx context.Context, key string, compute func(context.Context) ([]byte, error)) ([]byte, bool, error) {
	c.keys = append(c.keys, key)
	return c.Redis.SharedCacheDo(ctx, key, func(context.Context) ([]byte, error) {
		child, cancel := context.WithCancel(ctx)
		defer cancel()
		observed := &waitingContext{Context: child, waiting: make(chan struct{})}
		go func() {
			select {
			case <-observed.waiting:
				cancel()
			case <-child.Done():
			}
		}()
		raw, _, err := c.Redis.SharedCacheDo(observed, key, func(context.Context) ([]byte, error) {
			return compute(ctx)
		})
		c.waited = c.waited || child.Err() != nil
		return raw, err
	})
}

func TestSearchMetadataCachePinnedFill(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	policy, access, err := f.IssueQueryAccess(t.Context(), ws, f.data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Cache: coordination.SharedCacheConfig{Viewer: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer coordinator.Close()
	cache := &pinnedSearchCache{Redis: coordinator}
	view.SetWorkspaceCoordinator(cache)
	defer view.SetWorkspaceCoordinator(nil)
	read, err := view.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	ctx := read.SearchContext()
	_, _, err = view.issueQueryViewer(ctx, ws, f.data.Workspace.ID, f.data.Viewer.ID)
	if err != nil || cache.waited || len(cache.keys) != 1 {
		t.Errorf("viewer fills=%d waited=%t err=%v", len(cache.keys), cache.waited, err)
	}
	cache.keys, cache.waited = nil, false
	_, err = view.SearchMetadata(ctx, policy, SearchMetadataQuery{
		Scope: IssueRecordQuery{Workspace: ws, Access: &access},
		Types: map[string]bool{"project": true}, Terms: []string{"project"},
	})
	if err != nil || cache.waited || len(cache.keys) != 1 {
		t.Errorf("search fills=%d waited=%t err=%v", len(cache.keys), cache.waited, err)
	}
}

func TestSearchViewerMissingMembership(t *testing.T) {
	_, view, ws := coldIncrementalFixture(t)
	redis := miniredis.RunT(t)
	cache, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Cache: coordination.SharedCacheConfig{Viewer: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	defer view.SetWorkspaceCoordinator(nil)
	for _, cached := range []bool{false, true} {
		if cached {
			view.SetWorkspaceCoordinator(cache)
		}
		read, err := view.BeginIssueReadSnapshot(t.Context(), ws)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = view.IssueQueryAccess(read.SearchContext(), ws, "missing-search-viewer")
		read.Close()
		if !errors.Is(err, ErrAuthForbidden) {
			t.Errorf("cache=%t missing membership: %v", cached, err)
		}
	}
}
