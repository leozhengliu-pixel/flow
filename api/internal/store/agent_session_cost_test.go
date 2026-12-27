package store

import (
	"cmp"
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/telemetry"
)

// Compare the same writer and peer with and without the installed frame's
// layout. Discard only this test view's session entry, before timing starts.
func forgetReplyLayout(t *testing.T, view *SQLiteStore, ws string) {
	t.Helper()
	installedReplyFrame(t, view, ws, func(frame metadataLogicalNode) {
		storage := frame.source
		storage.memoMu.Lock()
		defer storage.memoMu.Unlock()
		key := directoryIndexKey{frame.offset, "session-rows"}
		entry := storage.directoryIndexes[key]
		if entry == nil || entry.ready != nil {
			t.Fatal("missing control layout")
		}
		delete(storage.directoryIndexes, key)
		directoryIndexBytes.Add(-entry.bytes)
	})
}

type replyCostSample struct {
	elapsed, begin, commit, wait, server time.Duration
	statements                           int
	groups                               [5]time.Duration
}

// The statement observer runs before execution. Charge completed SQL to
// the preceding statement. Scanning and scheduling remain in server time.
func measureReplyCost(t *testing.T, rec *telemetry.Recorder, run func(context.Context) error) replyCostSample {
	t.Helper()
	ctx := rec.BeginRequest(t.Context(), "/api/agent/sessions", "PATCH")
	defer rec.EndRequest(ctx, 200, false, 0)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	total := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	type point struct {
		query string
		sql   time.Duration
	}
	points := make([]point, 0, 128)
	ctx = WithSQLStatementObserver(ctx, func(q string) { points = append(points, point{q, total(telemetry.SQL)}) })
	var trace WorkspaceReloadTrace
	ctx = WithWorkspaceReloadTrace(ctx, &trace)
	start := time.Now()
	err := run(ctx)
	sample := replyCostSample{elapsed: time.Since(start), statements: len(points)}
	if err != nil {
		t.Fatal(err)
	}
	sql := total(telemetry.SQL)
	if sql <= 0 || len(points) == 0 {
		t.Fatal("missing SQL observations")
	}
	sample.begin, sample.commit = total(telemetry.SQLBegin), total(telemetry.CommitSQL)
	sample.wait = total(telemetry.WriteWorkWait) + total(telemetry.WriteLockWait) + trace.BuildWait
	sample.server = sample.elapsed - sql - sample.begin - sample.commit - sample.wait
	points = append(points, point{sql: sql})
	sample.groups[4] = points[0].sql
	for i, p := range points[:len(points)-1] {
		group := 4
		switch {
		case strings.Contains(p.query, "workspace_metadata_records"):
			group = 0
		case strings.Contains(p.query, "workspace_states"):
			group = 1
		case strings.Contains(p.query, "journal") || strings.Contains(p.query, "record_versions"):
			group = 2
		case strings.Contains(p.query, "domain_events"):
			group = 3
		}
		sample.groups[group] += points[i+1].sql - p.sql
	}
	return sample
}

func TestAgentSessionReplyCosts(t *testing.T) {
	rec, err := telemetry.New(telemetry.Options{Enabled: true, Interval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	defer rec.Close(context.Background())
	for _, n := range []int{30, 3000} {
		for _, indexed := range []bool{false, true} {
			t.Run(fmt.Sprintf("chats-%d/layout-%t", n, indexed), func(t *testing.T) {
				f := sessionPointFixture(t, n, false)
				ws := f.data.Workspace.URLKey
				a, b := coldIncrementalReloadedView(t, f, ws), coldIncrementalReloadedView(t, f, ws)
				if !indexed {
					forgetReplyLayout(t, a, ws)
					forgetReplyLayout(t, b, ws)
				}
				report := func(label string, samples []replyCostSample) {
					t.Helper()
					slices.SortFunc(samples, func(a, b replyCostSample) int { return cmp.Compare(a.elapsed, b.elapsed) })
					p := samples[len(samples)/2]
					t.Logf("%s n=%d p50=%s statements=%d SQL records=%s root=%s journal=%s events=%s other=%s begin=%s commit=%s wait=%s server=%s", label, len(samples), p.elapsed, p.statements, p.groups[0], p.groups[1], p.groups[2], p.groups[3], p.groups[4], p.begin, p.commit, p.wait, p.server)
				}
				for _, label := range []string{"first", "last", "after creation"} {
					id := "agent_session_000"
					switch label {
					case "last":
						id = fmt.Sprintf("agent_session_%03d", n-1)
					case "after creation":
						id = "agent_session_new"
						if err := createReplySession(t.Context(), f, a, id, "new"); err != nil {
							t.Fatal(err)
						}
						if err := b.ReloadWorkspace(WithPeerInstall(t.Context()), ws); err != nil {
							t.Fatal(err)
						}
						if !indexed {
							forgetReplyLayout(t, b, ws)
						}
						label = fmt.Sprintf("after creation (%d chats)", n+1)
					}
					headers := 0
					ctx := context.WithValue(t.Context(), sessionHeaderObserverKey{}, func(metadataLogicalNode) { headers++ })
					read, found, err := a.BeginAgentSessionRead(ctx, ws)
					if err != nil || !found {
						t.Fatalf("read %t %v", found, err)
					}
					message, found, err := read.FirstMessage(ctx, id, f.data.Viewer.ID, "reply")
					message.Close()
					read.Close()
					t.Logf("%s exact message headers=%d", label, headers)
					if err != nil || !found || headers == 0 || indexed && headers > 2 {
						t.Fatalf("message %t headers=%d err=%v", found, headers, err)
					}
					var saves, reloads []replyCostSample
					for i := range 9 {
						text := fmt.Sprintf("%s %d", label, i)
						before := legacyMetadataPointPlans.Load()
						saves = append(saves, measureReplyCost(t, rec, func(ctx context.Context) error { return writeReplySession(ctx, f, a, id, text) }))
						if (legacyMetadataPointPlans.Load() == before+1) != indexed {
							t.Fatal("unexpected reply plan")
						}
						start := residentReloadIncrementals.Load()
						reloads = append(reloads, measureReplyCost(t, rec, func(ctx context.Context) error { return b.ReloadWorkspace(WithPeerInstall(ctx), ws) }))
						if residentReloadIncrementals.Load() != start+1 {
							t.Fatal("expected incremental catch-up")
						}
						if !indexed {
							forgetReplyLayout(t, b, ws)
						}
						installedReplyFrame(t, b, ws, func(frame metadataLogicalNode) {
							if (frame.sessionLayout() != nil) != indexed {
								t.Fatal("unexpected catch-up layout")
							}
						})
					}
					report(label+" reply", saves)
					report(label+" catch-up", reloads)
				}
			})
		}
	}
}
