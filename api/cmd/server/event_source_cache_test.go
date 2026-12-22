package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestEventSourceCacheConcurrentBuilds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var cache eventSourceCache
		warm := &EventSource{bytes: 1}
		if _, err := cache.load(ctx, "warm", func() (*EventSource, error) { return warm, nil }); err != nil {
			t.Fatal(err)
		}
		type result struct {
			source *EventSource
			err    error
		}
		load := func(ctx context.Context, key string, build func() (*EventSource, error)) <-chan result {
			out := make(chan result, 1)
			go func() {
				source, err := cache.load(ctx, key, build)
				out <- result{source, err}
			}()
			return out
		}
		requireResult := func(out <-chan result, source *EventSource, err error) {
			t.Helper()
			select {
			case got := <-out:
				if got.source != source || !errors.Is(got.err, err) {
					t.Fatalf("load returned source %p and %v, want %p and %v", got.source, got.err, source, err)
				}
			default:
				t.Fatal("load is still waiting")
			}
		}
		unexpectedBuild := func() (*EventSource, error) {
			return nil, errors.New("unexpected build")
		}
		hold, entered := make(chan struct{}), make(chan struct{}, eventSourceCacheBuilds)
		defer func() {
			if hold != nil {
				close(hold)
			}
		}()
		sources := make([]*EventSource, eventSourceCacheBuilds)
		outs := make([]<-chan result, eventSourceCacheBuilds)
		start := func(key string, source *EventSource, release <-chan struct{}) <-chan result {
			return load(ctx, key, func() (*EventSource, error) {
				entered <- struct{}{}
				<-release
				return source, nil
			})
		}
		sources[0] = &EventSource{bytes: 1}
		outs[0] = start("k0", sources[0], hold)
		synctest.Wait()
		duplicate := load(ctx, "k0", unexpectedBuild)
		for i := 1; i < eventSourceCacheBuilds; i++ {
			sources[i] = &EventSource{bytes: 1}
			outs[i] = start("k"+string(rune('0'+i)), sources[i], hold)
		}
		hit := load(ctx, "warm", unexpectedBuild)
		synctest.Wait()
		if len(entered) != eventSourceCacheBuilds {
			t.Fatalf("distinct builds started=%d, want %d", len(entered), eventSourceCacheBuilds)
		}
		requireResult(hit, warm, nil)

		waitingCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		excess := load(waitingCtx, "excess", unexpectedBuild)
		sameKeyWait := load(waitingCtx, "k1", unexpectedBuild)
		synctest.Wait()
		cancel()
		synctest.Wait()
		requireResult(excess, nil, context.Canceled)
		requireResult(sameKeyWait, nil, context.Canceled)

		close(hold)
		hold = nil
		synctest.Wait()
		requireResult(duplicate, sources[0], nil)
		for i := range eventSourceCacheBuilds {
			requireResult(outs[i], sources[i], nil)
		}
	})
}

// TestEventSourceCacheBurstThroughput demonstrates the cost of the old
// 2-build cap under a burst of 8 distinct concurrent edits (200 readers):
// at builds=2, 8 × 20ms SQL builds serialize into 4 waves (80ms); at builds=8,
// all 8 build in one concurrent wave (20ms) with singleflight deduplication.
func TestEventSourceCacheBurstThroughput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var cache eventSourceCache
		const distinctEvents = 8
		const viewersPerEvent = 25 // 200 concurrent readers total
		const sqlLatency = 20 * time.Millisecond

		var sqlBuilds atomic.Int32
		var inFlight atomic.Int32
		var peakInFlight atomic.Int32

		start := time.Now()
		done := make(chan error, distinctEvents*viewersPerEvent)
		for e := range distinctEvents {
			key := "burst-event-" + string(rune('a'+e))
			src := &EventSource{bytes: 1024}
			for range viewersPerEvent {
				go func() {
					got, err := cache.load(ctx, key, func() (*EventSource, error) {
						cur := inFlight.Add(1)
						for {
							peak := peakInFlight.Load()
							if cur <= peak || peakInFlight.CompareAndSwap(peak, cur) {
								break
							}
						}
						defer inFlight.Add(-1)
						sqlBuilds.Add(1)
						time.Sleep(sqlLatency)
						return src, nil
					})
					if err == nil && got != src {
						err = errors.New("wrong source returned")
					}
					done <- err
				}()
			}
		}
		for range distinctEvents * viewersPerEvent {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		elapsed := time.Since(start)
		if builds := sqlBuilds.Load(); builds != distinctEvents {
			t.Fatalf("expected %d singleflight SQL builds for 200 readers, got %d", distinctEvents, builds)
		}
		if peak := peakInFlight.Load(); peak != distinctEvents {
			t.Fatalf("expected peak concurrent builds=%d (would be capped at 2 before), got %d", distinctEvents, peak)
		}
		if elapsed >= 2*sqlLatency {
			t.Fatalf("8 distinct concurrent builds serialized: elapsed=%v (at builds=2 takes 4 waves = %v)", elapsed, 4*sqlLatency)
		}
	})
}

func TestEventSourceCacheSharesOnlyStaleBuilds(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		err   error
		calls int32
	}{
		{"obsolete live source", errLiveEventSourceStale, 1},
		{"journal source mismatch", errJournalProofMismatch, 1},
		{"other unsupported event", errEventSourceUnsupported, 2},
		{"legacy snapshot mismatch", errRealtimeProjectionStale, 2},
		{"builder canceled", context.Canceled, 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var cache eventSourceCache
				var calls atomic.Int32
				var allowFresh atomic.Bool
				release := make(chan struct{})
				fresh := &EventSource{bytes: 1}
				build := func() (*EventSource, error) {
					if calls.Add(1) == 1 {
						<-release
						return nil, scenario.err
					}
					if scenario.calls == 1 && !allowFresh.Load() {
						return nil, scenario.err
					}
					return fresh, nil
				}
				load := func(wantSource *EventSource, wantErr error) {
					source, err := cache.load(t.Context(), "key", build)
					if source != wantSource || !errors.Is(err, wantErr) {
						t.Errorf("source=%p err=%v, want source=%p err=%v", source, err, wantSource, wantErr)
					}
				}
				go load(nil, scenario.err)
				synctest.Wait()
				for range 24 {
					if scenario.calls == 1 {
						go load(nil, scenario.err)
					} else {
						go load(fresh, nil)
					}
				}
				synctest.Wait()
				close(release)
				synctest.Wait()
				if count := calls.Load(); count != scenario.calls {
					t.Errorf("started %d builds, want %d", count, scenario.calls)
				}
				// A later caller can build after a rejected flight.
				allowFresh.Store(true)
				load(fresh, nil)
			})
		})
	}
}
