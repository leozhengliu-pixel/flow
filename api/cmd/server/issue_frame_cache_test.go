package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssueFrameCacheSharesActualVersion(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	issues := f.host.URL + "/api/issue-records"
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, issues, map[string]any{
		"teamId": f.data.Teams[0].ID, "title": "Frame source cache", "priority": 2,
	}, ws, http.StatusCreated)
	s := &server{store: repo, realtime: newRealtimeHub()}
	before, err := s.readEventAuthority(t.Context(), ws)
	if err != nil || before.epoch == "" {
		t.Fatal("initial authority", err)
	}
	authRequest[domain.Issue](t, f.admin, http.MethodPatch, issues+"/"+issue.ID, map[string]int{"priority": 1}, ws, http.StatusOK)
	now, err := s.readEventAuthority(t.Context(), ws)
	if err != nil || now.epoch != before.epoch || now.version.WorkspaceID != before.version.WorkspaceID ||
		now.version.Metadata != before.version.Metadata || now.version.Issues <= before.version.Issues {
		t.Fatalf("expected only Issues to advance: before=%+v now=%+v err=%v", before, now, err)
	}

	for _, kind := range []string{"issue.updated", "comment.created"} {
		event := domain.RealtimeEvent{Type: kind, AggregateID: issue.ID, Payload: json.RawMessage("{}")}
		if kind == "comment.created" {
			event.Payload = json.RawMessage(`{"commentId":"cache-comment"}`)
		}
		for _, tc := range []struct {
			name  string
			start eventAuthority
		}{{"exact", now}, {"advanced", before}} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				event.ID = "cache-" + kind + "-" + tc.name
				ctx := t.Context()
				live, err := s.deliverySource(ctx, ws, event, tc.start, nil, true)
				if err != nil || live == nil || live.version != now.version || live.authzEpoch != now.epoch {
					t.Fatalf("live build did not return current authority: err=%v", err)
				}
				replay := context.WithValue(ctx, eventDeliverySuppressKey{}, true)
				for _, hit := range []struct {
					ctx  context.Context
					live bool
				}{{ctx, false}, {replay, false}, {ctx, true}} {
					reads := 0
					measured := store.WithSQLStatementObserver(hit.ctx, func(string) { reads++ })
					got, err := s.deliverySource(measured, ws, event, now, nil, hit.live)
					if err != nil || got != live || reads != 0 {
						t.Fatalf("current version not reused: live=%t replay=%t same=%t SQL=%d err=%v",
							hit.live, durableEventReplay(hit.ctx), got == live, reads, err)
					}
				}
				if tc.start == before {
					for _, strict := range []context.Context{ctx, replay} {
						got, err := s.eventSourceForAuthority(strict, ws, event, before)
						if got != nil || !errors.Is(err, errRealtimeProjectionStale) {
							t.Fatalf("old version accepted: replay=%t err=%v", durableEventReplay(strict), err)
						}
					}
				}
			})
		}
	}

	t.Run("overlap", func(t *testing.T) {
		event := domain.RealtimeEvent{ID: "cache-overlap", Type: "issue.updated", AggregateID: issue.ID, Payload: json.RawMessage("{}")}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		reads := 0
		waiter := eventAccessWaiting{store.WithSQLStatementObserver(ctx, func(string) { reads++ }), make(chan struct{}, 1)}
		var strict *EventSource
		var strictErr error
		done := make(chan struct{})
		// Pause the live builder at its first SQL statement until the strict
		// caller reaches the cache wait. Neither caller needs a timing delay.
		started := false
		lead := store.WithSQLStatementObserver(ctx, func(string) {
			if started {
				return
			}
			started = true
			go func() {
				defer close(done)
				strict, strictErr = s.eventSourceForAuthority(waiter, ws, event, now)
			}()
			select {
			case <-waiter.waiting:
			case <-done:
				t.Error("strict caller finished before the live build")
			case <-ctx.Done():
				t.Error(ctx.Err())
			}
		})
		live, err := s.deliverySource(lead, ws, event, now, nil, true)
		if !started {
			t.Fatal("missing cold build", err)
		}
		<-done
		if err != nil || strictErr != nil || live == nil || strict != live || reads != 0 {
			t.Fatalf("overlapping cold build: same=%t strict SQL=%d live=%v strict=%v", strict == live, reads, err, strictErr)
		}
	})
}
