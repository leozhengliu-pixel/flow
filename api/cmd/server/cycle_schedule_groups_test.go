package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func seedCycleGroups(t *testing.T, f automationCycleScheduleFixture, now time.Time, total, due int, shared bool) []string {
	t.Helper()
	automationCycleScheduleSeed(t, f, automationCycleScheduleCase{schedule: "immediate", minimal: true, stableHistory: true}, now, false)
	ids := []string{f.team}
	err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		for i := 1; i < total-1; i++ {
			key := fmt.Sprintf("G%03d", i)
			id := f.prefix + key
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: key, Name: key})
			if i >= due {
				continue
			}
			ids = append(ids, id)
			data.CycleSettings[id] = data.CycleSettings[f.team]
			current := data.Cycles[0]
			current.ID, current.TeamID = id+"-current", id
			if shared && i == due-1 {
				// The first team moves the open issues before the last team runs.
				current.ID = data.Cycles[0].ID
			}
			data.Cycles = append(data.Cycles, current)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// Run the original single transaction as a control on the same database.
func singleCycleGroup(ctx context.Context, f automationCycleScheduleFixture, now time.Time) error {
	ctx, closeOutputs := beginIndependentMetadataOutputReads(ctx)
	defer closeOutputs()
	key := f.data.Workspace.URLKey
	read, found, err := f.repository.BeginCycleScheduleRead(ctx, key)
	if err != nil || !found {
		return fmt.Errorf("cycle preflight found=%t: %v", found, err)
	}
	read.Close()
	ctx = store.ContextWithCycleScheduleMaintenance(ctx, now)
	ctx = store.WithMutationScope(ctx, store.MutationScope{Resolve: func(data domain.Bootstrap) store.MutationScope {
		scope, _ := cycleScheduleScope(data, now)
		return scope
	}})
	return f.repository.MutateWorkspace(ctx, key, "cycles.automatically_maintained", "cycles", nil, func(data *domain.Bootstrap) error {
		for _, team := range data.Teams {
			if cycleScheduleDue(data, team.ID, now) {
				advanceCycleSchedule(data, team.ID, now)
			}
		}
		return nil
	})
}

func checkCycleGroups(t *testing.T, f automationCycleScheduleFixture, ids []string, failed string) {
	t.Helper()
	data, ok := f.repository.WorkspaceMetadataFields(f.data.Workspace.URLKey, "cycles")
	if !ok {
		t.Fatal("missing cycles")
	}
	for _, id := range ids {
		current := currentCycle(&data, id)
		if id == failed {
			if current == nil || current.Number != 1 {
				t.Fatalf("failed team %s advanced", id)
			}
		} else if current == nil || current.Number != 2 || countUpcomingCycles(&data, id) != 2 {
			t.Fatalf("team %s did not advance exactly once", id)
		}
	}
}

func TestCycleScheduleManyDueTeams(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	now := time.Now().UTC()
	ids := seedCycleGroups(t, f, now, 500, 72, true)
	repo, key := f.repository, f.data.Workspace.URLKey
	defer repo.SetMetadataWorkLimitForTesting(min(repo.MetadataWorkLimitForTesting(), 256<<20))()
	if err := singleCycleGroup(t.Context(), f, now); !errors.Is(err, store.ErrMetadataWorkBudget) {
		t.Fatalf("single group admission = %v", err)
	}
	s := &server{store: repo}
	if err := s.maintainCycleSchedule(t.Context(), key, now); err != nil {
		t.Fatal(err)
	}
	checkCycleGroups(t, f, ids, "")
	rows := discussionWriteSql(t, f.notificationsFixture)
	automationCycleScheduleHistory(t, f, automationCycleScheduleRun{After: rows}, automationCycleScheduleCase{stableHistory: true})
	metadata, events := automationCycleScheduleMetadata(t, f), automationCycleScheduleEvents(t, f)
	groups := 0
	for _, event := range events {
		if event.Type == "cycles.automatically_maintained" && event.AggregateID == "cycles" {
			groups++
		}
	}
	if groups < 2 || repo.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("expected independent, released cycle groups", groups, repo.MetadataWorkUsedForTesting())
	}
	if err := s.maintainCycleSchedule(t.Context(), key, now); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(metadata, automationCycleScheduleMetadata(t, f)) || !reflect.DeepEqual(events, automationCycleScheduleEvents(t, f)) ||
		!reflect.DeepEqual(rows, discussionWriteSql(t, f.notificationsFixture)) {
		t.Fatal("second pass changed metadata, events, issues or history")
	}
}

func TestCycleScheduleTeamFailure(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	now := time.Now().UTC()
	ids := seedCycleGroups(t, f, now, 5, 4, false)
	key := f.data.Workspace.URLKey
	failure := errors.New("cycle write refused")
	var selected atomic.Bool
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
		if strings.Contains(query, "cycle_id IN (") {
			selected.Store(slices.Contains(args, any(ids[1]+"-current")))
		}
	})
	f.repository.SetWriteCommitForTesting(t, true, func() error {
		if selected.Swap(false) {
			return failure
		}
		return nil
	}, nil, false)
	s := &server{store: f.repository}
	if err := s.maintainCycleSchedule(ctx, key, now); !errors.Is(err, failure) {
		t.Fatalf("team failure = %v", err)
	}
	checkCycleGroups(t, f, ids, ids[1])
	if err := s.maintainCycleSchedule(t.Context(), key, now); err != nil {
		t.Fatal(err)
	}
	checkCycleGroups(t, f, ids, "")
}

func TestCycleScheduleUnknownCommit(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	now := time.Now().UTC()
	ids := seedCycleGroups(t, f, now, 4, 3, false)
	s := &server{store: f.repository}
	key := f.data.Workspace.URLKey
	var attempts atomic.Int64
	f.repository.SetWriteCommitForTesting(t, true, nil, func(tx *sql.Tx) error {
		if attempts.Add(1) == 1 {
			if err := tx.Rollback(); err != nil {
				return err
			}
			return driver.ErrBadConn
		}
		return tx.Commit()
	}, false)
	if err := s.maintainCycleSchedule(t.Context(), key, now); !errors.Is(err, store.ErrCommitOutcomeUnknown) || attempts.Load() != 1 {
		t.Fatalf("commit attempts=%d error=%v", attempts.Load(), err)
	}
	if err := s.maintainCycleSchedule(t.Context(), key, now); err != nil {
		t.Fatal(err)
	}
	checkCycleGroups(t, f, ids, "")
}

func TestCycleScheduleSmallGroupStatements(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	now := time.Now().UTC()
	count := func(run func(context.Context) error) int64 {
		t.Helper()
		ids := seedCycleGroups(t, f, now, 4, 3, false)
		var statements atomic.Int64
		ctx := store.WithSQLStatementObserver(t.Context(), func(string) { statements.Add(1) })
		if err := run(ctx); err != nil {
			t.Fatal(err)
		}
		checkCycleGroups(t, f, ids, "")
		return statements.Load()
	}
	want := count(func(ctx context.Context) error { return singleCycleGroup(ctx, f, now) })
	got := count(func(ctx context.Context) error {
		return (&server{store: f.repository}).maintainCycleSchedule(ctx, f.data.Workspace.URLKey, now)
	})
	if want == 0 || got != want {
		t.Fatalf("statements = %d, single group = %d", got, want)
	}
}
