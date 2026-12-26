package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/store"
)

type exportDeleteFailure struct {
	*uploadCommitStorage
	err error
}

func (o exportDeleteFailure) Delete(_ context.Context, key string) error {
	if o.beforeDelete != nil {
		o.beforeDelete(key)
	}
	return o.err
}

func TestPersonalDataExportCleanup(t *testing.T) {
	s, objects := uploadCommitServer(t)
	for _, order := range []string{"finish-first", "finish-first-retry", "expire-first", "expire-first-retry", "maintenance", "after-list", "peer-first", "shutdown-retry"} {
		t.Run(order, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			user, _, err := s.store.Register(ctx, "Export", order+"@example.test", "fixture-password")
			if err != nil {
				t.Fatal(err)
			}
			people := []string{user.ID}
			if order == "after-list" {
				if n, err := s.expirePersonalDataExports(ctx, people, false, nil); err != nil || n != 0 {
					t.Fatal("initial cleanup", n, err)
				}
			}
			now := time.Now().UTC()
			item, created, err := s.store.CreatePersonalDataExport(ctx, user.ID, now.Add(-48*time.Hour), personalDataExportWindow, personalDataExportLimit)
			if err != nil || !created {
				t.Fatal("queue export", created, err)
			}
			objects.key, objects.afterPut, objects.unbounded = "", nil, false
			s.objectStore = objects
			failure := errors.New("archive removal failed")
			if strings.HasSuffix(order, "-retry") {
				s.objectStore = exportDeleteFailure{objects, failure}
			}
			build := func() {
				t.Helper()
				s.buildPersonalDataExport(item.ID, user.ID)
				if objects.key == "" {
					t.Fatal("worker did not write the archive")
				}
				if objects.afterPut == nil {
					got, err := s.store.PersonalDataExport(ctx, user.ID, item.ID)
					if err != nil || got.Status != store.PersonalDataExportCompleted || got.ObjectKey != objects.key {
						t.Fatal("worker did not finish before expiry", got.Status, err)
					}
				}
			}
			expire := func() {
				t.Helper()
				if removed, err := s.expirePersonalDataExports(ctx, people, false, nil); err != nil || removed != 0 {
					t.Fatal("expire before completion", removed, err)
				}
				if err := s.store.EraseAccount(ctx, user.ID); err != nil {
					t.Fatal(err)
				}
			}
			// Finish after the list has closed, just before its first expiry.
			observed := store.WithSQLStatementObserver(ctx, func(q string) {
				if objects.key == "" && strings.HasPrefix(q, "UPDATE personal_data_exports") {
					build()
				}
			})
			switch order {
			case "maintenance":
				if n, err := s.purgeExpiredPersonalDataExports(observed, now); err != nil || n != 0 {
					t.Fatal("new download counted as expired", n, err)
				}
				got, err := s.store.PersonalDataExport(ctx, user.ID, item.ID)
				if err != nil || got.Status != store.PersonalDataExportCompleted || got.ObjectKey != objects.key {
					t.Fatal("new download changed", got.Status, err)
				}
				objects.check(t, objects.key, true)
				return
			case "peer-first":
				build()
				objects.beforeDelete = func(string) {
					objects.beforeDelete = nil
					if n, err := s.expirePersonalDataExports(ctx, people, false, nil); err != nil || n != 1 {
						t.Fatal("peer removal", n, err)
					}
				}
				if n, err := s.expirePersonalDataExports(ctx, people, false, nil); err != nil || n != 0 {
					t.Fatal("counted an archive already cleared by a peer", n, err)
				}
			case "expire-first", "expire-first-retry", "shutdown-retry":
				objects.afterPut = expire
				if order == "shutdown-retry" {
					objects.beforeDelete = func(string) {
						objects.beforeDelete = nil
						s.backgroundWork().stop()
					}
				}
				build()
				if order != "expire-first" {
					objects.check(t, objects.key, true)
				}
			case "after-list":
				build()
				if err := s.store.EraseAccount(ctx, user.ID); err != nil {
					t.Fatal(err)
				}
			default:
				n, err := s.expirePersonalDataExports(observed, people, false, nil)
				if order == "finish-first-retry" {
					if !errors.Is(err, failure) || n != 0 {
						t.Fatal("failed removal", n, err)
					}
					got, err := s.store.PersonalDataExport(ctx, user.ID, item.ID)
					if err != nil || got.ObjectKey != objects.key {
						t.Fatal("retry key missing", err)
					}
					objects.check(t, objects.key, true)
					s.objectStore = objects
					n, err = s.expirePersonalDataExports(ctx, people, false, nil)
				}
				if err != nil || n != 1 {
					t.Fatal("archive removal", n, err)
				}
				got, err := s.store.PersonalDataExport(ctx, user.ID, item.ID)
				if err != nil || got.Status != store.PersonalDataExportExpired || got.ObjectKey != "" {
					t.Fatal("expected expired job without an archive", got.Status, err)
				}
			}
			if order == "expire-first-retry" || order == "shutdown-retry" || order == "after-list" {
				s.objectStore = objects
				if n, err := s.purgeExpiredPersonalDataExports(ctx, now); err != nil || n != 1 {
					t.Fatal("recover archive after account deletion", n, err)
				}
			}
			objects.check(t, objects.key, false)
		})
	}
}

func TestSearchHistoryAfterErasure(t *testing.T) {
	repo := selectedFixtureStore(t)
	ctx := t.Context()
	user, _, err := repo.Register(ctx, "Search", "search-cleanup@example.test", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	ws := repo.Bootstrap().Workspace
	if err := repo.EnsureWorkspaceMembership(ctx, ws.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	record := func(query string) {
		t.Helper()
		reads := 0
		var starts atomic.Int64
		observed := store.WithSQLTransactionCountForTesting(ctx, &starts)
		observed = store.WithSQLStatementObserver(observed, func(q string) {
			if strings.HasPrefix(strings.TrimSpace(q), "SELECT") {
				reads++
			}
		})
		if err := repo.RecordSearch(observed, ws.ID, user.ID, query); err != nil || reads > 1 {
			t.Fatalf("record %q: %d reads, %v", query, reads, err)
		}
		if starts.Load() != 1 {
			t.Errorf("record %q used %d transactions", query, starts.Load())
		}
	}
	check := func(want int) {
		t.Helper()
		got, err := repo.SearchHistory(ctx, ws.ID, user.ID, 8)
		if err != nil || len(got) != want {
			t.Errorf("history = %v, want %d entries, err %v", got, want, err)
		}
	}
	record("before")
	check(1)
	if err := repo.ErasePersonFromWorkspace(ctx, ws.URLKey, user.ID); err != nil {
		t.Fatal(err)
	}
	check(0)
	// Resume the history writes of requests admitted with the same viewer.
	record("after workspace cleanup")
	check(0)
	if err := repo.EraseAccount(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	check(0)
	record("after account cleanup")
	check(0)
}
