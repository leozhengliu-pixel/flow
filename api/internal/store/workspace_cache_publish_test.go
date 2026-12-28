package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func replaceCacheWorkspace(t *testing.T, f scaleFixture) domain.Bootstrap {
	t.Helper()
	ctx := t.Context()
	key := f.data.Workspace.URLKey
	if err := f.DeleteWorkspace(ctx, key); err != nil {
		t.Fatal(err)
	}
	data, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Replacement", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	if data.Workspace.ID == f.data.Workspace.ID {
		t.Fatal("expected a new workspace identity")
	}
	return data
}

func TestChatSnapshotFlagPublication(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	record := chatIntegrationFixtureRecord()
	record.WorkspaceKey, record.ConnectionID, record.AppID = key, idgen.New("chat-"), idgen.New("app-")
	f.forgetChatSnapshotFlag(key)
	// Run the write after the query has closed its rows and before the cache fill.
	ctx := context.WithValue(t.Context(), cachePublishHookKey{}, func() {
		if err := f.PutChatIntegration(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	})
	if f.chatSnapshotFlag(ctx, key) || !f.chatSnapshotFlag(t.Context(), key) {
		t.Fatal("expected the next read to see the connected application")
	}
	f.forgetChatSnapshotFlag(key)
	ctx = context.WithValue(t.Context(), cachePublishHookKey{}, func() {
		replaceCacheWorkspace(t, f)
	})
	if !f.chatSnapshotFlag(ctx, key) || f.chatSnapshotFlag(t.Context(), key) {
		t.Fatal("expected the replacement workspace to have no connected application")
	}
}

func TestResidentImageVerdictPublication(t *testing.T) {
	for _, mode := range []string{"whole", "bootstrap", "stripped"} {
		t.Run(mode, func(t *testing.T) {
			f, view, key := coldIncrementalFixture(t)
			source, err := view.retainMetadataLogicalSource(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "1")
			r := view.metadataResidency
			replaced := false
			ctx := context.WithValue(t.Context(), cachePublishHookKey{}, func() {
				replaced = true
				replacement := replaceCacheWorkspace(t, f)
				if err := view.ReloadWorkspace(t.Context(), key); err != nil {
					t.Fatal(err)
				}
				if view.MustWorkspaceID(key) != replacement.Workspace.ID {
					t.Fatal("replacement not installed")
				}
			})
			budgetKey := residentImageBudgetKey{workspace: key, bootstrap: mode != "whole", stripped: mode == "stripped"}
			if mode == "whole" {
				defer source.Release()
				image, shared, err := r.residentImageBuild(ctx, key, source)
				if err != nil || shared || image == nil || image.bytes <= coldDecodeCacheBudget() {
					t.Fatalf("expected an oversized private image, shared=%t err=%v", shared, err)
				}
			} else {
				// The flight takes the retained reference and releases it on completion.
				flight := &residentImageFlight{done: make(chan struct{})}
				r.runResidentFlight(ctx, key, residentImageRequest{source: source, scope: residentImageBootstrap, stripped: budgetKey.stripped}, flight)
				if !flight.outcome.oversize || flight.outcome.err != nil {
					t.Fatalf("expected an oversized projection, got %v", flight.outcome.err)
				}
			}
			if !replaced {
				t.Fatal("build missed publication barrier")
			}
			r.residentBuilds.mu.Lock()
			verdict := r.residentBuilds.verdicts[budgetKey]
			r.residentBuilds.mu.Unlock()
			if verdict != nil {
				t.Fatal("replacement inherited a size estimate")
			}
		})
	}
}

func (s *SQLiteStore) issueCountRevision(ctx context.Context, workspace string) (int64, error) {
	stamp, err := s.issueProjectionStamp(ctx, workspace)
	return stamp.revision, err
}

func TestIssueGroupCountPublication(t *testing.T) {
	checkIssueGroupCountPublication(t, journalScaleDatabase(t))
}

func TestIssueGroupCountSharedPublication(t *testing.T) {
	f, peer, _, _ := projectQueryCacheCached(t)
	checkIssueGroupCountPublication(t, f)
	ctx := context.WithValue(t.Context(), cachePublishHookKey{}, func() {
		t.Fatal("peer missed the replacement's shared counts")
	})
	groups, err := peer.QueryIssueGroups(ctx, IssueRecordQuery{Workspace: f.data.Workspace.URLKey, GroupBy: "priority"})
	if err != nil || len(groups) != 1 || groups[0].Value != "2" || groups[0].Count != 1 {
		t.Fatalf("peer expected one issue with priority 2, got %v, %v", groups, err)
	}
}

func TestIssuePageSharedPublication(t *testing.T) {
	f, peer, cache, _ := projectQueryCacheCached(t)
	replace := issueCacheReplacement(t, f)
	query := IssueRecordQuery{Workspace: f.data.Workspace.URLKey}
	read := func(s *SQLiteStore, priority, statements int) IssueRecordPage {
		t.Helper()
		count := 0
		ctx := WithSQLStatementObserver(t.Context(), func(string) { count++ })
		page, err := s.QueryIssueRecords(ctx, query)
		if err != nil || len(page.Items) != 1 || page.Items[0].Priority != priority {
			t.Fatalf("expected one issue with priority %d, got %v, %v", priority, page.Items, err)
		}
		// Both paths read the revision and references. Only a miss reads the page.
		if count != statements {
			t.Fatalf("page statements = %d, want %d", count, statements)
		}
		return page
	}
	_, key, hit := f.cacheGetIssueQuery(t.Context(), query)
	if hit || key == "" {
		t.Fatal("expected a shared cache miss")
	}
	first := read(f.SQLiteStore, 1, 3)
	read(peer, 1, 2)
	replace()
	read(peer, 2, 3)
	// A reader that started before the replacement finishes publishing.
	f.cacheSetIssueQuery(t.Context(), key, first)
	read(f.SQLiteStore, 2, 2)
	if strings.HasPrefix(key, cache.CacheKey(query.Workspace, "iq", "")+":") {
		t.Fatal("expected separate page keys during a rolling upgrade")
	}
}

func issueCacheReplacement(t *testing.T, f scaleFixture) func() {
	t.Helper()
	key := f.data.Workspace.URLKey
	seed := func(priority int) int64 {
		t.Helper()
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), key, "test.group_counts", "", nil, func(data *domain.Bootstrap) error {
			now := time.Now().UTC()
			data.Issues = append(data.Issues, domain.Issue{
				ID: idgen.New("issue-"), Number: 1, Version: 1, Title: "Group count", Priority: priority,
				Identifier: data.Teams[0].Key + "-1", Team: data.Teams[0], State: data.States[0],
				Creator: data.Viewer, CreatedAt: now, UpdatedAt: now,
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		revision, err := f.issueCountRevision(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		return revision
	}
	revision := seed(1)
	generation := f.cacheGeneration(t.Context(), f.issueQueryGenKey(key))
	return func() {
		replaceCacheWorkspace(t, f)
		if next := seed(2); next != revision {
			t.Fatalf("expected the same issue revision, got %d then %d", revision, next)
		}
		if next := f.cacheGeneration(t.Context(), f.issueQueryGenKey(key)); next != generation {
			t.Fatalf("expected the same shared generation, got %d then %d", generation, next)
		}
	}
}

func checkIssueGroupCountPublication(t *testing.T, f scaleFixture) {
	t.Helper()
	query := IssueRecordQuery{Workspace: f.data.Workspace.URLKey, GroupBy: "priority"}
	ctx := context.WithValue(t.Context(), cachePublishHookKey{}, issueCacheReplacement(t, f))
	for _, read := range []struct {
		ctx  context.Context
		want string
	}{{ctx, "1"}, {t.Context(), "2"}} {
		groups, err := f.QueryIssueGroups(read.ctx, query)
		if err != nil || len(groups) != 1 || groups[0].Value != read.want || groups[0].Count != 1 {
			t.Fatalf("expected one issue with priority %s, got %v, %v", read.want, groups, err)
		}
	}
}
