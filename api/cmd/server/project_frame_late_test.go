package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestProjectFrameAfterBuild(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := apiKeyScopeFixture(t, repo)
	ws := f.data.Workspace.URLKey
	const p = "scope-allowed-project"
	const q = "scope-hidden-project"
	s := &server{store: repo, realtime: newRealtimeHub()}
	ctx := t.Context()
	rename := func(id, name string) {
		t.Helper()
		got := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+id, map[string]string{"name": name}, ws, http.StatusOK)
		if got.Name != name || got.ID != id {
			t.Fatal("rename failed")
		}
	}
	for _, n := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("writes-%d", n), func(t *testing.T) {
			a, err := s.readEventAuthority(ctx, ws)
			if err != nil || a.epoch == "" {
				t.Fatalf("authority: %v", err)
			}
			policy, err := s.sharedEventPolicy(ctx, ws, a.version)
			if err != nil {
				t.Fatal(err)
			}
			access, err := s.cachedEventAccess(ctx, policy, a, f.data.Viewer.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			event := domain.RealtimeEvent{ID: fmt.Sprintf("late-%d", n), Type: "project.updated", AggregateID: p, Payload: json.RawMessage("{}")}
			src, err := s.eventSourceForDelivery(ctx, ws, event, a, policy)
			if err != nil {
				t.Fatal(err)
			}
			if src.projectProof || src.pulseBehind || src.recordVersion == "" {
				t.Fatal("expected current installed image without an independent proof")
			}
			frame, err := ProjectEvent(ctx, src, access)
			defer frame.Close()
			if err != nil || !frame.Visible() {
				t.Fatalf("frame: %v", err)
			}
			if n > 0 {
				rename(q, fmt.Sprintf("unrelated-%d", n))
			}
			rebuilds, writes, sql := 0, 0, 0
			observed := store.WithSQLStatementArgsObserverForTesting(ctx, func(stmt string, args []any) {
				sql++
				oldRead := strings.Contains(stmt, "SELECT version,deleted FROM record_versions") && len(args) == 3 && args[2] == p
				if oldRead {
					rebuilds++
				}
				proofRead := strings.Contains(stmt, "SELECT w.workspace_key,w.workspace_id,m.generation,COALESCE(a.epoch,0),v.version,") && len(args) > 0 && args[len(args)-1] == p
				if (oldRead || proofRead) && n == 2 && writes == 0 {
					writes++
					rename(q, "second unrelated change")
				}
			})
			result := frame.Validate(observed)
			now, err := s.readEventAuthority(ctx, ws)
			if err != nil || now.epoch != a.epoch || now.version.WorkspaceID != a.version.WorkspaceID || now.version.Metadata-a.version.Metadata != int64(min(1, n)+writes) {
				t.Fatalf("unexpected revision movement: %v", err)
			}
			v, d, err := repo.RecordVersion(ctx, ws, store.RecordKey{Kind: "projects", ID: p})
			if err != nil || d || v != src.recordVersion {
				t.Fatal("target version changed")
			}
			t.Logf("validation SQL=%d rebuilds=%d concurrent changes=%d result=%v", sql, rebuilds, writes, result)
			if result != nil || rebuilds != 0 || sql != 1+min(n, 1) || writes != max(0, n-1) {
				t.Errorf("unrelated edit forced a source rebuild or stopped delivery")
			}
			if n == 1 {
				const viewers = 100
				var statements, failures atomic.Int64
				retained := s.realtime.budget.used.Load()
				batch := context.WithValue(ctx, eventDeliveryKey{}, eventDelivery{id: event.ID, ready: viewers, viewers: viewers})
				batch = store.WithSQLStatementObserver(batch, func(string) { statements.Add(1) })
				var g sync.WaitGroup
				start := make(chan struct{})
				for range viewers {
					g.Go(func() {
						<-start
						if err := frame.Validate(batch); err != nil {
							failures.Add(1)
						}
					})
				}
				close(start)
				g.Wait()
				t.Logf("late validation viewers=%d SQL=%d", viewers, statements.Load())
				if failures.Load() != 0 || statements.Load() != 2 || s.realtime.budget.used.Load() != retained {
					t.Fatalf("validation failures=%d SQL=%d", failures.Load(), statements.Load())
				}
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				if err := frame.Validate(cancelled); !errors.Is(err, context.Canceled) {
					t.Fatal("canceled validation", err)
				}
				free := s.realtime.budget.limit - retained
				if !s.realtime.budget.acquire(free) {
					t.Fatal("budget setup")
				}
				err = frame.Validate(ctx)
				s.realtime.budget.release(free)
				if !errors.Is(err, store.ErrEventSourceBudget) || s.realtime.budget.used.Load() != retained {
					t.Fatal("capacity exhausted", err)
				}
				if err := frame.Validate(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if n == 2 {
				rename(p, "target changed after construction")
				if err := frame.Validate(ctx); !errors.Is(err, errRealtimeProjectionStale) {
					t.Fatal("retained stale project still visible")
				}
				w := httptest.NewRecorder()
				if frame.WriteSSE(w, "") || w.Body.Len() != 0 {
					t.Fatal("old project reached the stream")
				}
			}
		})
	}
}
