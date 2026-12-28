package main

import (
	"context"
	"encoding/json"
	"errors"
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
func textLookup(q string) string {
	var pcs [64]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		switch {
		case strings.HasSuffix(frame.Function, ".ReadAgentPromptRecords"):
			if strings.Contains(q, "JOIN auth_users u") {
				return "members"
			}
			if strings.Contains(q, "workspace_metadata_records") && strings.Contains(q, "_flowProgressCompact") {
				if strings.Contains(q, "collection_order") && strings.Contains(strings.ToLower(q), "length(") {
					return "lengths"
				}
				return "projects"
			}
		case strings.HasSuffix(frame.Function, ".mentionReferencedIssues"), strings.HasSuffix(frame.Function, ".loopInstructionReferences"):
			if strings.Contains(q, "FROM issue_records") {
				if strings.HasPrefix(q, "SELECT id FROM issue_records WHERE workspace_key=? AND id=") {
					return "id probes"
				}
				return "issues"
			}
			if strings.Contains(q, "workspace_metadata_records") {
				return "decoration"
			}
		}
		if !more {
			return "other"
		}
	}
}

// These reads use immutable fixture rows. Replay outside the measured request
// to count actual matches, including the misses on the point path.
type textLookupRead struct {
	group, query string
	args         []any
}

func (read textLookupRead) count(t *testing.T, db scaleDB) int {
	t.Helper()
	if !strings.HasPrefix(read.query, "SELECT ") && !strings.HasPrefix(read.query, "WITH RECURSIVE ") {
		t.Fatalf("unexpected %s statement", read.group)
	}
	rows, err := db.Query(read.query, read.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return count
}

func measureReferenceText(t *testing.T, db scaleDB, name string, size int, runs int, run func(context.Context) func()) map[string]int {
	t.Helper()
	counts, rows := map[string]int{}, map[string]int{}
	var wall []time.Duration
	for i := 0; i <= runs; i++ {
		if i > 0 {
			ctx := t.Context()
			start := time.Now()
			check := run(ctx)
			wall = append(wall, time.Since(start))
			check()
			continue
		}
		rec, err := telemetry.New(telemetry.Options{Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		rec.Start()
		ctx := rec.BeginRequest(t.Context(), name, http.MethodPost)
		stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
		elapsed := func(stage telemetry.Stage) time.Duration {
			return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
		}
		ctx, _ = store.StartMutationTrace(ctx, time.Now())
		trace := reflect.ValueOf(ctx).Elem().FieldByName("val").Elem().Elem()
		var tx atomic.Int64
		var reads []textLookupRead
		var mu sync.Mutex
		driver := map[string]time.Duration{}
		group, last := "other", time.Duration(0)
		split := func() { next := elapsed(telemetry.SQL); driver[group] += next - last; last = next }
		ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
		ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			mu.Lock()
			defer mu.Unlock()
			split()
			group = textLookup(q)
			counts[group]++
			if group != "other" && group != "decoration" {
				reads = append(reads, textLookupRead{group, q, slices.Clone(args)})
			}
		})
		start := time.Now()
		check := run(ctx)
		took := time.Since(start)
		rec.EndRequest(ctx, http.StatusCreated, false, 0)
		rec.Close(context.Background())
		check()
		mu.Lock()
		split()
		for _, read := range reads {
			rows[read.group] += read.count(t, db)
		}
		wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
		t.Logf("%s size=%d transactions=%d statements=%v matchedRows=%v driverSQL=%v admissionWait=%s serverLessSQLAndWait=%s observedWall=%s", name, size, tx.Load(), counts, rows, driver, wait, took-last-wait, took)
		mu.Unlock()
		t.Logf("%s size=%d observedWorkspaceLockHeld=%s observedSQLLocksHeld=%s", name, size, time.Duration(trace.FieldByName("lockHeld").Int()), elapsed(telemetry.SQLWriteLockHold))
	}
	if runs > 0 {
		slices.Sort(wall)
		t.Logf("%s size=%d n=%d p50 request=%s", name, size, runs, wall[runs/2])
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
	post := func(path string, input any, keys map[string]bool, verify func([]byte)) {
		requests := make([]*http.Request, runs+1)
		for i := range requests {
			requests[i] = f.request(t, http.MethodPost, path, input)
		}
		counts := measureReferenceText(t, f.db, path, len(keys), runs, func(ctx context.Context) func() {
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
		counts := measureReferenceText(t, f.db, "loop prompt", len(keys), runs, func(ctx context.Context) func() {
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
	provider, lastPrompt := promptCapturingProvider(t)
	f.service.agent.Enabled, f.service.agent.BaseURL, f.service.agent.Model = true, provider.URL, "flow-test"
	f.service.agentClient = provider.Client()
	f.service.agentAutoTitle = false
	for _, n := range []int{1, 50} {
		input := agentSessionInput{Message: "Summarize these", UserIDs: slices.Clone(f.people[:n/2])}
		slices.Reverse(input.UserIDs)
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
			var messages []agentProviderMessage
			if json.Unmarshal([]byte(lastPrompt()), &messages) != nil || len(messages) == 0 || messages[0].Role != "system" {
				t.Fatal("missing chat system prompt")
			}
			_, resources, found := strings.Cut(messages[0].Content, "Resources the user mentioned:\n")
			if !found {
				t.Fatal("missing resource list in chat prompt")
			}
			for _, id := range input.ProjectIDs {
				line, rest, _ := strings.Cut(resources, "\n")
				if !strings.HasPrefix(line, fmt.Sprintf("- Project %q (id %s, status ", id, id)) {
					t.Fatalf("expected project %s next in chat prompt", id)
				}
				resources = rest
			}
			for _, id := range input.UserIDs {
				line, rest, _ := strings.Cut(resources, "\n")
				if !strings.HasPrefix(line, "- Person ") || !strings.HasSuffix(line, ", id "+id+")") {
					t.Fatalf("expected person %s next in chat prompt", id)
				}
				resources = rest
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

func TestReferenceTextStatements(t *testing.T) {
	referenceTextRequests(t, 0, func(name string, n int, counts map[string]int) {
		switch name {
		case "loop prompt":
			if counts["issues"] != 1 {
				t.Errorf("%s size=%d statements=%v", name, n, counts)
			}
		case "/api/loops":
			if n == 50 && (counts["issues"] != 1 || counts["id probes"] != 0) || n == 1 && (counts["issues"] > 2 || counts["id probes"] > 1) {
				t.Errorf("%s size=%d statements=%v", name, n, counts)
			}
		case "/api/agent/sessions":
			// Message validation and prompt building each select the references afresh.
			wantMembers := 0
			if n > 1 {
				wantMembers = 2
			}
			if counts["members"] != wantMembers || counts["lengths"] != 2 || counts["projects"] != 2 {
				t.Errorf("%s size=%d statements=%v", name, n, counts)
			}
		}
	})
}

func TestReferenceTextDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	f := seedReferenceLists(t, 52, 4, 8)
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	ws, team := f.data.Workspace, f.data.Teams[0]
	label := func(n int) string { return fmt.Sprintf("%s-%d", team.Key, n) }
	hidden := domain.Team{ID: "text-private", Key: "HID", Private: true}
	at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	extra := []domain.Issue{
		{ID: label(3), Identifier: label(53), Number: 53, Team: hidden, Title: "Shadow"},
		{ID: "text-moved", Identifier: label(54), PreviousIdentifiers: []string{label(99)}, Number: 54, Team: team, Title: "Moved"},
		{ID: "text-large", Identifier: label(55), Number: 55, Team: team, Title: "Wide", Description: strings.Repeat("w", store.MetadataRecordPageMaxBytes+1)},
		{ID: "text-archived", Identifier: label(56), Number: 56, Team: team, Title: "Archived", ArchivedAt: &at},
	}
	for i := range extra {
		item := &extra[i]
		item.Version, item.State, item.Creator, item.CreatedAt, item.UpdatedAt = 5, f.data.States[0], f.data.Viewer, at, at
	}
	if err := f.repository.ImportIssues(ctx, ws.URLKey, extra); err != nil {
		t.Fatal(err)
	}
	if report, err := f.repository.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("prepare: %v", err)
	}
	if err := f.repository.RefreshInstalledMetadataSource(ctx, ws.URLKey); err != nil {
		t.Fatal(err)
	}
	snapshot := func() []string {
		var result []string
		for _, query := range []string{
			"SELECT id,version FROM issue_records WHERE workspace_key=? ORDER BY id",
			"SELECT id,data FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' ORDER BY id",
			"SELECT record_key,version FROM record_versions WHERE workspace_key=? AND field='issues' ORDER BY record_key",
			"SELECT scope_id,total FROM issue_scope_counts WHERE workspace_key=? ORDER BY scope_type,scope_id,state_id,state_type,priority,archived",
			"SELECT id,event_type FROM domain_events WHERE workspace_id=? ORDER BY id",
		} {
			key := ws.URLKey
			if strings.Contains(query, "domain_events") {
				key = ws.ID
			}
			rows, err := f.db.Query(query, key)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var key, value string
				if err := rows.Scan(&key, &value); err != nil {
					t.Fatal(err)
				}
				result = append(result, key, value)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	before := snapshot()
	defer func() {
		if !slices.Equal(snapshot(), before) {
			t.Error("reference reads changed issue versions, history, counts or events")
		}
	}()
	policy := f.data
	policy.Viewer, policy.ViewerRole = f.viewer, "guest"
	policy.Users, policy.Projects = nil, nil
	policy.TeamMembers = []domain.TeamMember{{TeamID: policy.Teams[0].ID, UserID: f.viewer.ID, Role: "member"}}
	read := func(sel store.AgentPromptSelection) (domain.Bootstrap, int) {
		t.Helper()
		before := f.repository.MetadataWorkUsedForTesting()
		r, err := f.repository.ReadAgentPromptRecords(t.Context(), policy, sel)
		if err != nil {
			t.Fatal(err)
		}
		held := f.repository.MetadataWorkUsedForTesting() - before
		data := r.Data
		r.Close()
		if f.repository.MetadataWorkUsedForTesting() != before {
			t.Fatal("prompt retained work")
		}
		return data, held
	}
	for _, sel := range []store.AgentPromptSelection{
		{}, {Unrestricted: true}, {AllowedTeams: []string{}},
	} {
		_, base := read(sel)
		ids := append(slices.Clone(f.people), "missing", f.viewer.ID)
		slices.Reverse(ids)
		var users []domain.User
		for _, id := range ids {
			sel.Users = []string{id}
			d, _ := read(sel)
			users = append(users, d.Users...)
		}
		sel.Users = ids
		d, _ := read(sel)
		if !reflect.DeepEqual(d.Users, users) {
			t.Fatal("member visibility, order or duplicates differ from point reads")
		}
		sel.Users = nil
		var projects []domain.Project
		wantBytes := base
		for _, id := range []string{"reference-project-0000", "reference-project-0001", "reference-project-0003"} {
			sel.Projects = []string{id}
			d, size := read(sel)
			wantBytes += size - base
			projects = append(projects, d.Projects...)
		}
		sel.Projects = []string{"reference-project-0003", "missing", "reference-project-0001", "bad\x00key", "reference-project-0000"}
		d, size := read(sel)
		if !reflect.DeepEqual(d.Projects, projects) || size != wantBytes {
			t.Fatalf("project projection or admission differs from points, held %d want %d", size, wantBytes)
		}
		for _, short := range []int{0, 1} {
			release, err := f.repository.HoldMetadataReadWorkForTesting(f.repository.MetadataWorkReadRoomForTesting() - wantBytes + short)
			if err != nil {
				t.Fatal(err)
			}
			result, err := f.repository.ReadAgentPromptRecords(t.Context(), policy, sel)
			if result != nil {
				result.Close()
			}
			release()
			if short == 0 && err != nil || short == 1 && !errors.Is(err, store.ErrMetadataWorkBudget) {
				t.Fatalf("room %d, point total %d, error %v", wantBytes-short, wantBytes, err)
			}
		}
		sel.Projects = append(sel.Projects, sel.Projects[0])
		again, _ := read(sel)
		if !reflect.DeepEqual(again.Projects, projects) {
			t.Fatal("duplicate project changed the result")
		}
	}

	f.service.agent.Enabled = true
	for _, kind := range []string{"project", "user"} {
		var prior string
		for _, n := range []int{1, 3} {
			ids := []string{"missing"}
			for i := 0; i < n-1; i++ {
				if kind == "project" {
					ids = append(ids, fmt.Sprintf("reference-project-%04d", i))
				} else {
					ids = append(ids, f.people[i])
				}
			}
			w := httptest.NewRecorder()
			r := f.request(t, http.MethodPost, "/api/agent/sessions", map[string]any{"message": "Summarize", kind + "Ids": ids})
			r.Header.Set("X-Request-ID", "reference-refusal-comparison")
			f.host.Config.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusBadRequest || n > 1 && w.Body.String() != prior {
				t.Fatalf("different refusal for %s, HTTP %d", kind, w.Code)
			}
			prior = w.Body.String()
		}
	}
	query := store.IssueRecordQuery{Workspace: ws.URLKey, Access: &store.IssueRecordAccess{WorkspaceID: ws.ID, UserID: f.viewer.ID, VisibleTeamIDs: []string{team.ID}}, TeamIDs: []string{"ignored"}, Archived: "false"}
	known := []domain.Issue{{Identifier: label(4)}}
	many := make([]string, 52)
	for i := range many {
		many[i] = label(52 - i)
	}
	for _, teams := range [][]string{nil, {}, {team.ID}} {
		query.AllowedTeamIDs = teams
		for _, body := range []string{"ordinary", label(1), strings.Join(many, " "), strings.Join([]string{label(4), label(54), strings.ToLower(label(1)), label(99), label(3), label(2), label(53), label(56), label(55), label(1), "/issue/" + label(88)}, " ")} {
			want := []domain.Issue{}
			for _, key := range mentionIssueReferences(&policy, body) {
				if strings.EqualFold(key, label(4)) {
					continue
				}
				if item, err := f.repository.AuthorizedIssueRecord(ctx, query, key); err == nil && strings.EqualFold(item.Identifier, key) {
					want = append(want, item)
				}
			}
			got := f.service.mentionReferencedIssues(ctx, query, &policy, known, body)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("markdown matches differ, got %d want %d", len(got), len(want))
			}
			if body == strings.Join(many, " ") && teams == nil && len(got) != 48 {
				t.Fatalf("unexpected cap, known or shadowed keys: %d", len(got))
			}
		}
	}

	// Compare each chip's point path to the same chips in one instruction document.
	chip := func(kind, id, label string) any {
		return map[string]any{"type": "mention", "attrs": map[string]any{"mentionType": kind, "id": id, "label": label}}
	}
	render := func(nodes ...any) string {
		return f.service.loopInstructionReferences(ctx, ws.URLKey, policy, domain.Loop{InstructionsData: map[string]any{"type": "doc", "content": nodes}})
	}
	nodes := []any{
		chip("issue", referenceIssue(1), label(2)),
		chip("project", "missing", "Roadmap"),
		chip("issue", label(3), "Restricted"),
		chip("issue", "missing", strings.ToLower(label(1))),
		chip("issue", label(99), "Old identifier"),
		chip("issue", "missing-old", label(99)),
		chip("issue", "text-large", label(55)),
		chip("issue", "text-archived", label(56)),
		chip("issue", "text-moved", label(54)),
	}
	for _, role := range []string{"guest", "admin", "guest"} {
		policy.ViewerRole = role
		var want strings.Builder
		for _, node := range nodes {
			want.WriteString(render(node))
		}
		got := render(append(slices.Clone(nodes), nodes[0])...)
		if got != want.String() || strings.Contains(got, "Shadow") != (role == "admin") || !strings.Contains(got, "(id text-moved)") || !strings.Contains(got, "(id "+referenceIssue(0)+")") {
			t.Fatalf("loop references differ for %s: %s", role, got)
		}
	}
	nodes = nil
	var want strings.Builder
	for j := range 52 {
		node := chip("issue", referenceIssue(j), label(j+1))
		nodes = append(nodes, node)
		if j < 50 {
			want.WriteString(render(node))
		}
	}
	if render(nodes...) != want.String() {
		t.Fatal("loop reference order or limit changed")
	}
}

func TestLoopInstructionReferenceBudget(t *testing.T) {
	useProductionAggregateLookups(t)
	// Each reference page fits on its own. The current descriptions across
	// both pages exceed the allowance even though the stored issues fit.
	const count, perIssue = 12, 6
	label := func(i int) string { return fmt.Sprintf("loop-label-%03d", i) }
	f := seedReferenceRows(t, count, 1, 4, referenceSeedOptions{
		seedWorkspace: func(d *domain.Bootstrap, _ domain.User, _ []string) {
			for i := range count * perIssue {
				d.Labels = append(d.Labels, domain.IssueLabel{ID: label(i), Name: label(i), Description: strings.Repeat("d", 4096)})
			}
		},
		editIssue: func(i int, issue *domain.Issue, _ []domain.User) {
			for j := range perIssue {
				issue.Labels = append(issue.Labels, domain.IssueLabel{ID: label(i*perIssue + j)})
			}
		},
	})
	ws := f.data.Workspace.URLKey
	policy := f.data
	policy.ViewerRole = "admin"
	render := func(ctx context.Context, ids ...string) string {
		var nodes []any
		for _, id := range ids {
			nodes = append(nodes, map[string]any{"type": "mention", "attrs": map[string]any{"mentionType": "issue", "id": id}})
		}
		return f.service.loopInstructionReferences(ctx, ws, policy, domain.Loop{InstructionsData: map[string]any{"type": "doc", "content": nodes}})
	}
	ids := make([]string, count)
	for i := range ids {
		ids[i] = referenceIssue(count - 1 - i)
	}
	check := func(keys, wantPoints []string) string {
		t.Helper()
		var want strings.Builder
		for _, id := range keys {
			want.WriteString(render(t.Context(), id))
		}
		var points []string
		var pages []textLookupRead
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if len(args) == 2 && strings.Contains(q, " FROM issue_records WHERE workspace_key=? AND id=?") {
				points = append(points, args[1].(string))
			}
			if len(points) == 0 && strings.Contains(q, " AS page_bytes") {
				pages = append(pages, textLookupRead{"decoration", q, slices.Clone(args)})
			}
		})
		got := render(ctx, keys...)
		if got != want.String() || !slices.Equal(points, wantPoints) || len(pages) == 0 {
			t.Fatalf("pages=%d point order=%v want=%v text matches=%v", len(pages), points, wantPoints, got == want.String())
		}
		// Replay every row, including those after the first omitted body.
		const budget = 248 << 10
		total, largestOmitted := 0, 0
		for i, page := range pages {
			rows, err := f.db.Query(page.query, page.args...)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var field, key string
				var size int
				var body []byte
				if err := rows.Scan(&field, &key, &size, &body); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				total += len(body)
				if i == 1 && field == "labels" && body == nil {
					largestOmitted = max(largestOmitted, size)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
		}
		if total > budget {
			t.Fatalf("grouped queries returned %d body bytes, budget %d", total, budget)
		}
		if len(keys) >= count && (len(pages) != 2 || largestOmitted <= budget-total) {
			t.Fatalf("expected a NULL label body on page two, pages=%d largest omitted=%d remaining=%d", len(pages), largestOmitted, budget-total)
		}
		return got
	}
	check(ids[:2], nil)
	if got := check(ids, ids); strings.Count(got, "(id ") != count {
		t.Fatal("expected all named issues")
	}
	missing := append([]string{"missing"}, ids...)
	check(missing, missing)
	if _, err := f.db.Exec("UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='labels' AND record_key=?", []byte(`{"description":false}`), ws, label(0)); err != nil {
		t.Fatal(err)
	}
	last := ids[count-2:]
	if got := check(last, last); !strings.HasSuffix(got, "- Issue "+referenceIssue(0)+"\n") {
		t.Fatal("expected the point fallback for a reference decoding error")
	}
}
