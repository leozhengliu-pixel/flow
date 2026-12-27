package store

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
)

func privatePatchIssue(f scaleFixture, team domain.Team, number int) domain.Issue {
	now := time.Now().UTC()
	outsider := domain.User{ID: "patch-outsider"}
	return domain.Issue{ID: fmt.Sprintf("patch-%d", number), Identifier: fmt.Sprintf("%s-%d", team.Key, number),
		Team: team, Number: number, Title: "Private team fixture", State: f.data.States[0], Version: 1,
		Creator: outsider, Assignee: &outsider, SubscriberIDs: []string{outsider.ID}, CreatedAt: now, UpdatedAt: now}
}

func patchTeamPrivate(ctx context.Context, f scaleFixture, id string) error {
	private := true
	ctx = WithMetadataFields(WithColdWork(ctx, "team fixture"), "teams", "teamSettings", "teamMembers", "users")
	return f.MutateWorkspace(ctx, f.data.Workspace.URLKey, "team.updated", id, domain.TeamMutationInput{Private: &private}, func(data *domain.Bootstrap) error {
		i := domain.TeamIndex(data, id)
		if i < 0 {
			return fmt.Errorf("missing team %s", id)
		}
		data.Teams[i].Private = true
		settings := data.TeamSettings[id]
		settings.Access = "private"
		data.TeamSettings[id] = settings
		return nil
	})
}

func TestTeamPatchPrivateIssueRace(t *testing.T) {
	for _, move := range []bool{false, true} {
		t.Run(map[bool]string{false: "create-in-empty-team", true: "move-into-populated-team"}[move], func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, ws := t.Context(), f.data.Workspace.URLKey
			team := domain.Team{ID: "PVT", Name: "PVT", Key: "PVT"}
			createScopedTeam(t, f.SQLiteStore, ws, team.ID)
			late := privatePatchIssue(f, team, 3)
			if move {
				source := privatePatchIssue(f, f.data.Teams[0], 1)
				late.ID, late.Version = source.ID, source.Version+1
				if err := f.ImportIssues(ctx, ws, []domain.Issue{source, privatePatchIssue(f, team, 2)}); err != nil {
					t.Fatal(err)
				}
			}

			// Stage the incoming row on a second connection. Release its sequence
			// lock once the privacy writer has finished selecting candidate IDs.
			peer, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Rollback()
			if err := f.importIssueRecordBatch(ctx, peer, ws, []domain.Issue{late}); err != nil {
				t.Fatal(err)
			}
			if err := writeIssueNumber(ctx, peer, ws, late.Number); err != nil {
				t.Fatal(err)
			}
			committed := false
			commit := func() {
				if err := peer.Commit(); err != nil {
					t.Fatal(err)
				}
				committed = true
			}
			// SQLite serializes writers before the scan.
			if f.dialect == "sqlite" {
				commit()
			}
			scans, rechecks := 0, 0
			locked := false
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if scans > 0 && !committed {
					commit()
				}
				switch {
				case strings.HasPrefix(q, "SELECT id FROM issue_records WHERE workspace_key=? AND team_id IN ("):
					scans++
					locked = false
				case scans > 0 && q == "SELECT last_number FROM issue_number_sequences WHERE workspace_key=?"+f.lockClause():
					locked = true
				case locked && strings.HasPrefix(q, "SELECT id FROM issue_records WHERE workspace_key=? AND team_id=?"):
					rechecks++
				}
			})
			if err := patchTeamPrivate(ctx, f, team.ID); err != nil {
				t.Fatal(err)
			}
			if !committed {
				t.Fatal("candidate scan not observed")
			}
			issue, err := f.IssueRecord(t.Context(), ws, late.ID)
			if err != nil || issue.Team.ID != team.ID || issue.Assignee != nil || len(issue.SubscriberIDs) != 0 {
				t.Fatalf("incoming issue did not receive the privacy edit (scans=%d, err=%v)", scans, err)
			}
			want := 2
			if f.dialect == "sqlite" {
				want = 1
			}
			if scans != want || rechecks != want {
				t.Fatalf("scans=%d rechecks under sequence lock=%d, want %d of each", scans, rechecks, want)
			}
		})
	}
}

type teamPatchCache struct {
	*coordination.Redis
	gets, deletes atomic.Int64
}

func (c *teamPatchCache) CacheGet(ctx context.Context, key string) ([]byte, error) {
	if strings.Contains(key, ":issue:") {
		c.gets.Add(1)
	}
	return c.Redis.CacheGet(ctx, key)
}

func (c *teamPatchCache) CacheDel(ctx context.Context, keys ...string) error {
	for _, key := range keys {
		if strings.Contains(key, ":issue:") {
			c.deletes.Add(1)
			break
		}
	}
	return c.Redis.CacheDel(ctx, keys...)
}

func TestTeamPatchPrivateCacheBatch(t *testing.T) {
	f, peer, cache, redis := projectQueryCacheCached(t)
	ctx, ws, team := t.Context(), f.data.Workspace.URLKey, f.data.Teams[0]
	issues := make([]domain.Issue, 32)
	for i := range issues {
		issues[i] = privatePatchIssue(f, team, i+1)
	}
	if err := f.ImportIssues(ctx, ws, issues); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, issue := range issues {
		if got, err := peer.IssueRecord(ctx, ws, issue.ID); err != nil || got.Assignee == nil {
			t.Fatalf("peer read before patch: %v", err)
		}
		for _, id := range []string{issue.ID, issue.Identifier} {
			key := cache.CacheKey(ws, "issue", id)
			if !redis.Exists(key) {
				t.Fatalf("peer did not populate %s", id)
			}
			keys = append(keys, key)
		}
	}
	// The two cache entries expire independently.
	redis.Del(keys[0])
	probe := &teamPatchCache{Redis: cache}
	f.SetWorkspaceCoordinator(probe)
	defer f.SetWorkspaceCoordinator(cache)
	var published atomic.Bool
	f.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "team.updated" {
			for _, key := range keys {
				if redis.Exists(key) {
					t.Errorf("issue entry still present at publication: %s", key)
				}
			}
			published.Store(true)
		}
	})
	defer f.SetRealtimeSink(nil)
	if err := patchTeamPrivate(ctx, f, team.ID); err != nil {
		t.Fatal(err)
	}
	if !published.Load() || probe.gets.Load() != 0 || probe.deletes.Load() != 1 {
		t.Fatalf("published=%t issue gets=%d deletes=%d", published.Load(), probe.gets.Load(), probe.deletes.Load())
	}
	for _, issue := range issues {
		got, err := peer.IssueRecord(ctx, ws, issue.Identifier)
		if err != nil || got.ID != issue.ID || got.Assignee != nil || len(got.SubscriberIDs) != 0 {
			t.Fatalf("peer read after patch for %s: %v", issue.Identifier, err)
		}
	}
}
