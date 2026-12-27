package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"slices"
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

func checkCycleGroups(t *testing.T, f automationCycleScheduleFixture, ids []string) {
	t.Helper()
	data, ok := f.repository.WorkspaceMetadataFields(f.data.Workspace.URLKey, "cycles")
	if !ok {
		t.Fatal("missing cycles")
	}
	for _, id := range ids {
		current := currentCycle(&data, id)
		if current == nil || current.Number != 2 || countUpcomingCycles(&data, id) != 2 {
			t.Fatalf("team %s did not advance exactly once", id)
		}
	}
}

func TestCycleScheduleFirstWeekday(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	now := day("2026-11-02").Add(12 * time.Hour)
	automationCycleScheduleSeed(t, f, automationCycleScheduleCase{schedule: "empty", minimal: true, stableHistory: true}, now, false)
	repo, key := f.repository, f.data.Workspace.URLKey
	err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		settings := data.CycleSettings[f.team]
		settings.StartsOn = int(time.Wednesday)
		data.CycleSettings[f.team] = settings
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&server{store: repo}).maintainCycleSchedule(t.Context(), key, now); err != nil {
		t.Fatal(err)
	}
	data, ok := repo.WorkspaceMetadataFields(key, "cycles")
	first := earliestUpcomingCycle(&data, f.team)
	if !ok || first == nil || first.Number != 1 {
		t.Fatal("missing first upcoming cycle")
	}
	expectCycle(t, &data, first.ID, "upcoming", "2026-11-04", "2026-11-17")
}

func TestCycleScheduleManyDueTeams(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	now := time.Now().UTC()
	ids := seedCycleGroups(t, f, now, 500, 72, true)
	repo, key := f.repository, f.data.Workspace.URLKey
	settings := func() []metadataRow {
		return slices.DeleteFunc(automationCycleScheduleMetadata(t, f), func(row metadataRow) bool {
			return row.Field != "cycleSettings" && row.Field != "teamSettings"
		})
	}
	before := settings()
	if !slices.ContainsFunc(before, func(row metadataRow) bool { return row.Field == "cycleSettings" && row.Key == f.other }) {
		t.Fatal("missing inactive team's settings")
	}
	defer repo.SetMetadataWorkLimitForTesting(min(repo.MetadataWorkLimitForTesting(), 256<<20))()
	if err := singleCycleGroup(t.Context(), f, now); !errors.Is(err, store.ErrMetadataWorkBudget) {
		t.Fatalf("single group admission = %v", err)
	}
	s := &server{store: repo}
	if err := s.maintainCycleSchedule(t.Context(), key, now); err != nil {
		t.Fatal(err)
	}
	checkCycleGroups(t, f, ids)
	if !reflect.DeepEqual(before, settings()) {
		t.Fatal("split rollover changed stored team or cycle settings")
	}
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

func TestCycleScheduleStopsOnWriteError(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	now := time.Now().UTC()
	seedCycleGroups(t, f, now, 17, 16, false)
	repo, key := f.repository, f.data.Workspace.URLKey

	// Use a real temporary admission refusal at the same point as the SQL failures.
	release := holdLoadErrorsWork(t, repo, 0)
	ctx, _ := repo.WithMetadataReadDemand(t.Context())
	read, _, contended := repo.BeginCycleScheduleRead(ctx, key)
	read.Close()
	release()
	if !store.MetadataWorkContended(contended) {
		t.Fatalf("expected temporary work refusal, got %v", contended)
	}

	for _, tc := range []struct {
		name    string
		splits  int64
		failure error
	}{
		{"lock", 0, store.ErrDatabaseWriteBusy},
		{"connection", 0, driver.ErrBadConn},
		{"contention", 0, contended},
		{"connection-after-split", 2, driver.ErrBadConn},
		{"connection-after-oversized-team", 5, driver.ErrBadConn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int64
			repo.SetWriteCommitForTesting(t, true, func() error {
				if attempts.Add(1) <= tc.splits {
					return store.ErrMetadataWorkBudget
				}
				return tc.failure
			}, nil, false)
			err := (&server{store: repo}).maintainCycleSchedule(t.Context(), key, now)
			if !errors.Is(err, tc.failure) || attempts.Load() != tc.splits+1 {
				t.Fatalf("attempts=%d after %d size refusals, error=%v", attempts.Load(), tc.splits, err)
			}
			if errors.Is(err, driver.ErrBadConn) && errors.Is(err, store.ErrMetadataWorkBudget) {
				t.Fatalf("connection error includes a size refusal: %v", err)
			}
		})
	}
}

func TestCycleScheduleOversizedTeam(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	now := time.Now().UTC()
	ids := seedCycleGroups(t, f, now, 17, 16, false)
	key := f.data.Workspace.URLKey
	// Sixteen teams halve to the first one, which is refused alone. The
	// other fifteen then finish in groups of one, two, four and eight.
	var attempts atomic.Int64
	f.repository.SetWriteCommitForTesting(t, true, func() error {
		if attempts.Add(1) <= 5 {
			return store.ErrMetadataWorkBudget
		}
		return nil
	}, nil, false)
	err := (&server{store: f.repository}).maintainCycleSchedule(t.Context(), key, now)
	if !errors.Is(err, store.ErrMetadataWorkBudget) || attempts.Load() != 9 {
		t.Fatalf("attempts=%d, error=%v", attempts.Load(), err)
	}
	data, ok := f.repository.WorkspaceMetadataFields(key, "cycles")
	if !ok {
		t.Fatal("missing cycles")
	}
	advanced := 0
	for _, id := range ids {
		if current := currentCycle(&data, id); current != nil && current.Number == 2 {
			advanced++
		}
	}
	if advanced != 15 {
		t.Fatalf("advanced %d of 15 teams", advanced)
	}
}

func TestCycleScheduleTwoServers(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	now := time.Now().UTC()
	ids := seedCycleGroups(t, f, now, 17, 16, false)
	first, second := &server{store: f.repository}, &server{store: reopenRecurringFixture(t, f)}
	key := f.data.Workspace.URLKey

	// Interleave two passes after the first half commits. The peer still
	// has the original schedule, and the first server still has work queued.
	var split atomic.Bool
	first.store.SetWriteCommitForTesting(t, true, func() error {
		if !split.Swap(true) {
			return store.ErrMetadataWorkBudget
		}
		return nil
	}, nil, false)
	ready, resume := make(chan struct{}), make(chan struct{})
	var local, peer atomic.Int64
	first.store.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
		if workspace == key && event.Type == "cycles.automatically_maintained" && local.Add(1) == 1 {
			close(ready)
			<-resume
		}
	})
	defer first.store.SetRealtimeSink(nil)
	second.store.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
		if workspace == key && event.Type == "cycles.automatically_maintained" {
			peer.Add(1)
		}
	})
	defer second.store.SetRealtimeSink(nil)
	done := make(chan error, 1)
	go func() { done <- first.maintainCycleSchedule(t.Context(), key, now) }()
	select {
	case err := <-done:
		t.Fatalf("first pass ended before publishing its first group: %v", err)
	case <-ready:
	}
	peerErr := second.maintainCycleSchedule(t.Context(), key, now)
	close(resume)
	if err := <-done; err != nil || peerErr != nil {
		t.Fatalf("first pass=%v peer=%v", err, peerErr)
	}
	events := slices.DeleteFunc(automationCycleScheduleEvents(t, f), func(event domain.DomainEvent) bool {
		return event.Type != "cycles.automatically_maintained"
	})
	if local.Load() != 1 || peer.Load() != 1 || len(events) != 2 {
		t.Fatalf("published first=%d peer=%d stored=%d", local.Load(), peer.Load(), len(events))
	}
	if err := first.store.ReloadWorkspaceFromSQLForTesting(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	checkCycleGroups(t, f, ids)
	rows := discussionWriteSql(t, f.notificationsFixture)
	automationCycleScheduleHistory(t, f, automationCycleScheduleRun{After: rows}, automationCycleScheduleCase{stableHistory: true})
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
	checkCycleGroups(t, f, ids)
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
		checkCycleGroups(t, f, ids)
		return statements.Load()
	}
	single := func(ctx context.Context) error { return singleCycleGroup(ctx, f, now) }
	count(single) // The first pass can also fill caches.
	want := count(single)
	got := count(func(ctx context.Context) error {
		return (&server{store: f.repository}).maintainCycleSchedule(ctx, f.data.Workspace.URLKey, now)
	})
	if got == 0 || got > want {
		t.Fatalf("statements = %d, single group = %d", got, want)
	}
}
