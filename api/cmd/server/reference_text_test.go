package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// Only count the lookups inside the two reference readers and prompt selection.
// Each fixture key has one row. Identifier probes against internal IDs have none.
func textLookup(q string, args []any, keys map[string]bool) (string, int) {
	var pcs [64]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		switch {
		case strings.HasSuffix(frame.Function, ".ReadAgentPromptRecords"):
			if strings.Contains(q, "JOIN auth_users u") {
				return "members", textKeyCount(args, keys)
			}
			if strings.Contains(q, "workspace_metadata_records") && strings.Contains(q, "_flowProgressCompact") {
				if strings.Contains(q, "collection_order") && strings.Contains(strings.ToLower(q), "length(") {
					return "lengths", textKeyCount(args, keys)
				}
				return "projects", textKeyCount(args, keys)
			}
		case strings.HasSuffix(frame.Function, ".mentionReferencedIssues"), strings.HasSuffix(frame.Function, ".loopInstructionReferences"):
			if strings.Contains(q, "FROM issue_records") {
				if strings.HasPrefix(q, "SELECT id FROM issue_records WHERE workspace_key=? AND id=") {
					return "id probes", 0
				}
				if strings.Contains(q, "i.id=? LIMIT 1") {
					return "issues", 1
				}
				return "issues", textKeyCount(args, keys)
			}
			if strings.Contains(q, "workspace_metadata_records") {
				return "decoration", 0
			}
		}
		if !more {
			return "other", 0
		}
	}
}

func textKeyCount(args []any, keys map[string]bool) int {
	seen := map[string]bool{}
	for _, arg := range args {
		id := fmt.Sprint(arg)
		if keys[id] {
			seen[id] = true
		}
	}
	return len(seen)
}

func measureReferenceText(t *testing.T, rec *telemetry.Recorder, name string, keys map[string]bool, runs int, run func(context.Context) func()) map[string]int {
	t.Helper()
	counts, rows := map[string]int{}, map[string]int{}
	var wall, held, sqlHeld []time.Duration
	for i := 0; i <= runs; i++ {
		ctx := rec.BeginRequest(t.Context(), name, http.MethodPost)
		stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
		elapsed := func(stage telemetry.Stage) time.Duration {
			return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
		}
		ctx, _ = store.StartMutationTrace(ctx, time.Now())
		trace := reflect.ValueOf(ctx).Elem().FieldByName("val").Elem().Elem()
		var tx atomic.Int64
		var mu sync.Mutex
		driver := map[string]time.Duration{}
		group, last := "other", time.Duration(0)
		split := func() { next := elapsed(telemetry.SQL); driver[group] += next - last; last = next }
		if i == 0 {
			ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
			ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				mu.Lock()
				defer mu.Unlock()
				split()
				var n int
				group, n = textLookup(q, args, keys)
				counts[group]++
				if group != "other" && group != "decoration" {
					rows[group] += n
				}
			})
		}
		start := time.Now()
		check := run(ctx)
		took := time.Since(start)
		rec.EndRequest(ctx, http.StatusCreated, false, 0)
		check()
		if i == 0 {
			mu.Lock()
			split()
			wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
			t.Logf("%s size=%d transactions=%d statements=%v matchedRows=%v driverSQL=%v admissionWait=%s serverLessSQLAndWait=%s observedWall=%s", name, len(keys), tx.Load(), counts, rows, driver, wait, took-last-wait, took)
			mu.Unlock()
		} else {
			wall = append(wall, took)
			held = append(held, time.Duration(trace.FieldByName("lockHeld").Int()))
			sqlHeld = append(sqlHeld, elapsed(telemetry.SQLWriteLockHold))
		}
	}
	if runs > 0 {
		slices.Sort(wall)
		slices.Sort(held)
		slices.Sort(sqlHeld)
		t.Logf("%s size=%d n=%d p50 request=%s workspaceLockHeld=%s instrumentedSQLLocksHeld=%s", name, len(keys), runs, wall[runs/2], held[runs/2], sqlHeld[runs/2])
	}
	return counts
}

func referenceTextRequests(t *testing.T, runs int, check func(string, int, map[string]int)) {
	useProductionAggregateLookups(t)
	issues, projects, members := 51, 26, 30
	if runs > 0 {
		issues, projects, members = 20_000, 2_500, 800
	}
	f := seedReferenceLists(t, issues, projects, members)
	t.Logf("%s issues=%d projects=%d members=%d", f.db.driver, issues, projects, members)
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	post := func(path string, input any, keys map[string]bool, verify func([]byte)) {
		requests := make([]*http.Request, runs+1)
		for i := range requests {
			requests[i] = f.request(t, http.MethodPost, path, input)
		}
		counts := measureReferenceText(t, rec, path, keys, runs, func(ctx context.Context) func() {
			w := httptest.NewRecorder()
			r := requests[0]
			requests = requests[1:]
			f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
			return func() {
				if w.Code != http.StatusCreated {
					t.Fatalf("%s HTTP %d", path, w.Code)
				}
				verify(w.Body.Bytes())
			}
		})
		check(path, len(keys), counts)
	}
	for _, n := range []int{1, 50} {
		identifiers := make([]string, n)
		keys := map[string]bool{}
		for j := range identifiers {
			identifiers[j] = fmt.Sprintf("%s-%d", f.data.Teams[0].Key, n-j)
			keys[identifiers[j]] = true
		}
		var loop domain.Loop
		post("/api/loops", map[string]string{"name": "Review issues", "instructions": strings.Join(identifiers, " ")}, keys, func(raw []byte) {
			if err := json.Unmarshal(raw, &loop); err != nil {
				t.Fatal(err)
			}
			mentions := loopMentionsIn(loop.InstructionsData)
			if len(mentions) != n {
				t.Fatalf("got %d mentions, want %d", len(mentions), n)
			}
			for j, m := range mentions {
				if m["id"] != referenceIssue(n-j-1) {
					t.Fatalf("wrong mention %d", j)
				}
			}
		})
		lc := loopRunContext{s: f.service, workspace: f.data.Workspace.URLKey, data: f.data, loop: loop, rec: &loopRunRecorder{}, scope: &loopScope{}}
		lc.data.Viewer, lc.data.ViewerRole = f.viewer, "member"
		keys = map[string]bool{}
		for j := range n {
			keys[referenceIssue(j)] = true
		}
		counts := measureReferenceText(t, rec, "loop prompt", keys, runs, func(ctx context.Context) func() {
			prompt, err := lc.systemPrompt(ctx)
			return func() {
				if err != nil {
					t.Fatal(err)
				}
				for id := range keys {
					if !strings.Contains(prompt, "(id "+id+")") {
						t.Fatalf("missing %s", id)
					}
				}
			}
		})
		check("loop prompt", n, counts)
	}
	provider, _ := promptCapturingProvider(t)
	f.service.agent.Enabled, f.service.agent.BaseURL, f.service.agent.Model = true, provider.URL, "flow-test"
	f.service.agentClient = provider.Client()
	f.service.agentAutoTitle = false
	for _, n := range []int{1, 50} {
		input := agentSessionInput{Message: "Summarize these", UserIDs: f.people[:n/2]}
		keys := map[string]bool{}
		for _, id := range input.UserIDs {
			keys[id] = true
		}
		for j := range n - len(input.UserIDs) {
			id := fmt.Sprintf("reference-project-%04d", j)
			input.ProjectIDs = append(input.ProjectIDs, id)
			keys[id] = true
		}
		post("/api/agent/sessions", input, keys, func(raw []byte) {
			var session domain.AgentSession
			if json.Unmarshal(raw, &session) != nil || !slices.Equal(session.ProjectIDs, input.ProjectIDs) || !slices.Equal(session.UserIDs, input.UserIDs) {
				t.Fatal("unexpected chat references")
			}
		})
	}
}

func TestReferenceTextCost(t *testing.T) {
	runs := 0
	if flag.Lookup("test.run").Value.String() == "^"+t.Name()+"$" {
		runs = 7
	}
	referenceTextRequests(t, runs, func(string, int, map[string]int) {})
}
