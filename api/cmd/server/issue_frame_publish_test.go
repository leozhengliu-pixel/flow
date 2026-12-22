package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestIssueFrameCachePublication(t *testing.T) {
	for _, winner := range []string{"advanced", "exact"} {
		t.Run(winner, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var cache eventSourceCache
				exact := &EventSource{cacheID: "v1", bytes: 20}
				moved := &EventSource{cacheID: "v1", bytes: 20}
				want := exact
				if winner == "advanced" {
					want = moved
				}
				finishOld, finishNew := make(chan struct{}), make(chan struct{})
				type result struct {
					src *EventSource
					err error
				}
				start := func(ctx context.Context, key string, live bool, build func() (*EventSource, error)) <-chan result {
					out := make(chan result, 1)
					go func() {
						source, err := cache.loadVersion(ctx, key, live, build)
						out <- result{source, err}
					}()
					synctest.Wait()
					return out
				}
				old := start(t.Context(), "v0", true, func() (*EventSource, error) {
					<-finishOld
					return moved, nil
				})
				current := start(t.Context(), "v1", false, func() (*EventSource, error) {
					<-finishNew
					return exact, nil
				})
				unexpected := func() (*EventSource, error) {
					t.Error("waiter rebuilt the source")
					return nil, context.Canceled
				}
				strict := start(t.Context(), "v0", false, unexpected)
				live := start(t.Context(), "v0", true, unexpected)
				ctx, cancel := context.WithCancel(t.Context())
				canceled := start(ctx, "v0", true, unexpected)
				cancel()
				synctest.Wait()
				if winner == "advanced" {
					close(finishOld)
					synctest.Wait()
					close(finishNew)
				} else {
					close(finishNew)
					synctest.Wait()
					close(finishOld)
				}
				synctest.Wait()
				if got := <-strict; got.src != nil || !errors.Is(got.err, errRealtimeProjectionStale) {
					t.Fatal("strict waiter received the wrong version", got.err)
				}
				if got := <-canceled; got.src != nil || !errors.Is(got.err, context.Canceled) {
					t.Fatal("lost caller cancellation", got.err)
				}
				for _, ch := range []<-chan result{old, current, live} {
					if got := <-ch; got.src != want || got.err != nil {
						t.Fatal("builder or waiter did not use the published source", got.err)
					}
				}
				if len(cache.building) != 0 || len(cache.entries) != 1 || cache.entries["v1"] != want ||
					len(cache.order) != 1 || cache.order[0] != "v1" || cache.bytes != want.bytes {
					t.Fatal("duplicated or miskeyed publication")
				}
			})
		})
	}
}
