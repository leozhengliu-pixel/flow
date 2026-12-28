package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssueReferenceDeletion(t *testing.T) {
	for _, kind := range []string{"project", "cycle", "state"} {
		for _, writer := range []string{"key", "batch"} {
			for _, order := range []string{"write-first", "delete-first"} {
				t.Run(kind+"/"+writer+"/"+order, func(t *testing.T) {
					issueReferenceDeletion(t, kind, writer, order == "delete-first")
				})
			}
		}
	}
}

func TestIssueCallbackProjectDeletion(t *testing.T) {
	for _, writer := range []string{"triage", "template"} {
		for _, order := range []string{"write-first", "delete-first"} {
			t.Run(writer+"/"+order, func(t *testing.T) {
				issueReferenceDeletion(t, "project", writer, order == "delete-first")
			})
		}
	}
}

func TestIssueSessionProjectDeletion(t *testing.T) {
	issueReferenceDeletion(t, "project", "session", false)
}

func TestIssueCallbackCycleRefresh(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	state := authRequest[domain.WorkflowState](t, f.admin, "POST", f.host.URL+"/api/teams/"+team+"/states",
		map[string]string{"name": "Working", "type": "started"}, ws, http.StatusCreated)
	cycle := domain.Cycle{ID: "current-cycle", TeamID: team, Status: "current"}
	ctx := workspaceFixtureContext(t.Context())
	if err := repo.MutateWorkspace(ctx, ws, "cycles.seeded", "", nil, func(data *domain.Bootstrap) error {
		if data.CycleSettings == nil {
			data.CycleSettings = map[string]domain.CycleSettings{}
		}
		data.CycleSettings[team] = domain.CycleSettings{Enabled: true, AutoAddStarted: true}
		data.Cycles = append(data.Cycles, cycle)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer := &server{store: openScaleServerTestStore(t, config)}
	checksOnFirst := 0
	if config.Driver != "sqlite" {
		if err := peer.store.ReloadWorkspace(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		checksOnFirst = 1
	}
	if err := repo.MutateWorkspace(ctx, ws, "cycles.removed", "", nil, func(data *domain.Bootstrap) error {
		data.Cycles = slices.DeleteFunc(data.Cycles, func(c domain.Cycle) bool { return c.ID == cycle.ID })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// SQLite has no callback locks. Exercise both creations on a current copy.
	if config.Driver == "sqlite" {
		if err := peer.store.ReloadWorkspace(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
	}
	for request, want := range []int{checksOnFirst, 0} {
		checks := 0
		ctx := store.WithIssueRecordMutations(store.ContextWithActor(t.Context(), f.data.Viewer))
		ctx = store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "field='cycles' AND record_key=?") && strings.Contains(q, "NOWAIT") {
				checks++
			}
		})
		body := mustJSON(t, map[string]string{"title": "Active", "teamId": team, "stateId": state.ID})
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/issue-records", bytes.NewReader(body))
		r.Header.Set("X-Workspace-Key", ws)
		r.Header.Set("Content-Type", "application/json")
		r, closeReads := beginRequestResourceReads(r)
		w := httptest.NewRecorder()
		peer.createIssue(w, r)
		closeReads()
		issue := decodeRecorder[domain.Issue](t, w, http.StatusCreated)
		if checks != want || issue.CycleID != nil || issue.State.ID != state.ID {
			t.Fatalf("request %d: cycle checks=%d want %d, cycle assigned=%t state=%q", request+1, checks, want, issue.CycleID != nil, issue.State.ID)
		}
	}
}

func issueReferenceDeletion(t *testing.T, kind, writer string, deletingFirst bool) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	api := f.host.URL + "/api"
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	target, replacement := "", ""
	method, path, deleteCode := http.MethodDelete, "", http.StatusNoContent
	var deletion any
	switch kind {
	case "project":
		target = authRequest[domain.Project](t, f.admin, "POST", api+"/projects",
			map[string]any{"name": "Issue destination", "teamIds": []string{team}}, ws, 201).ID
		path = "/api/projects/" + target
	case "cycle":
		// Disabling the parent removes the child's upcoming cycles while
		// the child can still accept a cycle in the preceding generation.
		parent := team
		team = createReferenceTeam(t, f, "SUB", false).ID
		path = "/api/teams/" + parent + "/cycle-settings"
		authRequest[domain.CycleSettings](t, f.admin, "PATCH", f.host.URL+path,
			map[string]any{"enabled": true, "autoCreate": true, "upcomingCount": 2}, ws, 200)
		authRequest[domain.TeamSettings](t, f.admin, "PATCH", api+"/teams/"+team+"/settings",
			map[string]string{"parentTeamId": parent}, ws, 200)
		data, _ := repo.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
		for _, c := range data.Cycles {
			if c.TeamID == team && c.Status == "upcoming" {
				target = c.ID
				break
			}
		}
		method, deleteCode, deletion = "PATCH", 200, map[string]bool{"enabled": false}
	case "state":
		base := "/api/teams/" + team + "/states"
		for _, name := range []string{"Destination", "Replacement"} {
			state := authRequest[domain.WorkflowState](t, f.admin, "POST", f.host.URL+base,
				map[string]string{"name": name, "type": "started"}, ws, 201)
			if target == "" {
				target = state.ID
			} else {
				replacement = state.ID
			}
		}
		path, deletion = base+"/"+target, map[string]string{"replacementStateId": replacement}
	}
	if target == "" {
		t.Fatal("missing reference fixture")
	}
	update := map[string]any{kind + "Id": target}
	input := map[string]any{"title": "Linked issue", "teamId": team, kind + "Id": target}
	route, writeCode, issueID := "/api/issue-records", 201, ""
	if writer == "batch" {
		issueID = authRequest[domain.Issue](t, f.admin, "POST", f.host.URL+route,
			map[string]string{"title": "Batch issue", "teamId": team}, ws, 201).ID
		route, writeCode = route+"/batch", 200
		input = map[string]any{"issueIds": []string{issueID}, "update": update}
	}
	callback := writer == "triage" || writer == "template"
	if callback {
		delete(input, "projectId")
		if writer == "triage" {
			issueID = authRequest[domain.Issue](t, f.admin, "POST", f.host.URL+route, map[string]string{"title": "Review project", "teamId": team}, ws, 201).ID
			route, writeCode, input = route+"/"+issueID+"/suggestions/assign-project/accept", 200, nil
		} else {
			input["templateId"] = "project-template"
		}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.issue_targets", "", nil, func(data *domain.Bootstrap) error {
			now := time.Now().UTC()
			if writer == "triage" {
				if data.WorkspaceSettings.FeatureFlags == nil {
					data.WorkspaceSettings.FeatureFlags = map[string]bool{}
				}
				data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
				data.IssueSuggestions = append(data.IssueSuggestions, domain.IssueSuggestion{ID: "assign-project", IssueID: issueID, State: "active", Type: "project", SuggestedProjectID: target, CreatedAt: now, UpdatedAt: now, StateChangedAt: now})
			} else {
				data.IssueTemplates = append(data.IssueTemplates, domain.IssueTemplate{ID: "project-template", Scope: "team", Name: "Project template", TeamID: team, ProjectID: target, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if writer == "session" {
		states := authRequest[connection[domain.WorkflowState]](t, f.admin, "GET", api+"/workflow-states?teamId="+url.QueryEscape(team)+"&first=100", nil, ws, 200)
		for _, state := range states.Nodes {
			if state.Type == "unstarted" && !state.Reserved {
				input["stateId"] = state.ID
				break
			}
		}
		if input["stateId"] == nil {
			t.Fatal("missing session state")
		}
	}
	request := func(method, path string, body any, key bool) *http.Request {
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequest(method, path, &buf)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", ws)
		if key {
			r.Header.Set("Authorization", "Bearer "+scaleKey(t, f, []string{"read", "write"}, nil))
		} else {
			for _, cookie := range f.admin.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
		}
		return r
	}
	write := request("POST", route, input, writer == "key")
	remove := request(method, path, deletion, false)
	peer := openScaleServerTestStore(t, config)
	service := &server{store: peer, uploadPath: t.TempDir()}
	handler := newTestHandler(t, service)
	if err := service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	db := &scaleDatabase{config: config}
	defer func() {
		if db.reader != nil {
			_ = db.reader.Close()
		}
	}()
	w, d := httptest.NewRecorder(), httptest.NewRecorder()
	runWrite := func(ctx context.Context) { f.host.Config.Handler.ServeHTTP(w, write.WithContext(ctx)) }
	runDelete := func(ctx context.Context) { handler.ServeHTTP(d, remove.WithContext(ctx)) }
	first, second := runWrite, runDelete
	if deletingFirst {
		first, second = second, first
	}
	if config.Driver == "sqlite" {
		first(t.Context())
		if writer == "key" && !deletingFirst {
			// Finish the key's queued activity write before the peer opens
			// its read-then-write transaction on the same SQLite file.
			if err := repo.DrainCredentialActivity(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		// Without a coordinator the second server does not hear of the first
		// commit: give it the current copy.
		stale := peer
		if deletingFirst {
			stale = repo
		}
		if err := stale.ReloadWorkspace(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		second(t.Context())
	} else {
		// The session checks its workflow after holding the epoch. Ordinary
		// writers have locked their targets before persisting the issue.
		pause := func(q string) bool {
			if deletingFirst || callback {
				return strings.HasPrefix(q, "INSERT INTO domain_events(")
			}
			if writer == "session" {
				return strings.Contains(q, "field='states' AND record_key=? FOR SHARE NOWAIT")
			}
			return strings.HasPrefix(q, "INSERT INTO issue_records(") || strings.HasPrefix(q, "UPDATE issue_records SET")
		}
		// A creation answers a conflict while its status is being deleted.
		var refused func() bool
		if deletingFirst && kind == "state" && writer == "key" {
			refused = func() bool { return w.Code == http.StatusConflict }
		}
		var targetLock, recheck atomic.Bool
		observe := func(q string, args []any) {
			if callback && strings.HasPrefix(q, "SELECT record_key,") && strings.Contains(q, "field='projects'") && strings.HasSuffix(q, " FOR SHARE") && len(args) == 2 && args[1] == target {
				targetLock.Store(true)
			}
			if strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records") && strings.HasSuffix(q, " FOR SHARE") &&
				len(args) == 3 && args[1] == kind+"s" && args[2] == target {
				targetLock.Store(true)
			}
			// A creation takes its status and labels together, without waiting.
			if strings.HasPrefix(q, "SELECT field,record_key FROM workspace_metadata_records") && strings.HasSuffix(q, " FOR SHARE NOWAIT") && slices.Contains(args, any(target)) {
				targetLock.Store(true)
			}
			if strings.HasPrefix(q, "SELECT 1 FROM issue_records WHERE workspace_key=? AND project_id=? LIMIT 1") {
				recheck.Store(true)
			}
		}
		holdIssueReferenceWrite(t, db, first, second, pause, observe, refused)
		if targetLock.Load() != (writer != "session") || recheck.Load() != (kind == "project") {
			t.Fatalf("target lock=%t deletion check=%t", targetLock.Load(), recheck.Load())
		}
	}
	if d.Code != deleteCode {
		t.Fatalf("delete status %d, write status %d", d.Code, w.Code)
	}
	if deletingFirst {
		conflict := config.Driver != "sqlite" && writer == "key" && kind == "state" && w.Code == http.StatusConflict
		if w.Code != http.StatusBadRequest && !conflict && !((writer == "key" || config.Driver == "sqlite") && kind != "state" && w.Code == http.StatusForbidden) {
			t.Fatalf("expected missing target refusal, got %d", w.Code)
		}
	} else if w.Code != writeCode {
		t.Fatalf("write status %d", w.Code)
	} else if writer != "batch" && writer != "triage" {
		var created domain.Issue
		if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
			t.Fatalf("creation receipt: %v", err)
		}
		issueID = created.ID
	}
	// Inspect the physical record so a read projection cannot hide a link.
	rows := db.query(t, "SELECT data FROM issue_records WHERE workspace_key=?", ws)
	defer rows.Close()
	found := false
	for rows.Next() {
		var raw []byte
		var issue domain.Issue
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &issue); err != nil {
			t.Fatal(err)
		}
		if issue.Project != nil && issue.Project.ID == target || issue.CycleID != nil && *issue.CycleID == target || issue.State.ID == target {
			t.Fatal("issue still references deleted target")
		}
		if deletingFirst && issue.Title == "Linked issue" {
			t.Fatal("refused creation stored an issue")
		}
		if issue.ID == issueID {
			found = true
			if !deletingFirst && kind == "state" && issue.State.ID != replacement {
				t.Fatal("missing replacement state")
			}
			if !deletingFirst && kind == "project" && (issue.Project != nil || issue.ProjectMilestoneID != nil || issue.ArchivedAt == nil) {
				t.Fatal("incomplete project cascade")
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if issueID != "" && !found {
		t.Fatal("issue missing")
	}
	if kind != "project" || deletingFirst {
		return
	}
	data, _ := peer.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
	for _, entry := range data.Trash {
		if entry.ResourceType != "project" || entry.ResourceID != target {
			continue
		}
		if entry.Links == nil || !slices.ContainsFunc(entry.Links.ProjectIssues, func(link domain.TrashProjectIssue) bool { return link.IssueID == issueID }) {
			t.Fatal("missing project restore link")
		}
		restore := httptest.NewRecorder()
		handler.ServeHTTP(restore, request("POST", "/api/trash/"+entry.ID+"/restore", nil, false))
		issue, err := peer.IssueRecord(t.Context(), ws, issueID)
		if restore.Code != 200 || err != nil || issue.Project == nil || issue.Project.ID != target || issue.ArchivedAt != nil {
			t.Fatalf("restore status %d, issue read %v", restore.Code, err)
		}
		return
	}
	t.Fatal("project missing from trash")
}

// The database wait is the barrier. Release the first transaction even if
// either handler finishes early or the waiter observation fails.
func holdIssueReferenceWrite(t *testing.T, db *scaleDatabase, first, second func(context.Context), pause func(string) bool, observe func(string, []any), refused func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	held, release, done, other := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	identity := "SELECT PS_CURRENT_THREAD_ID()"
	if strings.HasPrefix(db.config.Driver, "postgres") {
		identity = "SELECT pg_backend_pid()"
	}
	// A retry may check out another connection. Identify the transaction
	// itself each time, independently for the two requests.
	watch := func(session *atomic.Int64) context.Context {
		return context.WithValue(ctx, store.SQLWriteTransactionKeyForTesting{}, func(tx *sql.Tx) {
			var id int64
			if err := tx.QueryRowContext(ctx, identity).Scan(&id); err != nil {
				t.Errorf("read transaction session: %v", err)
				cancel()
				return
			}
			session.Store(id)
		})
	}
	var blocker, waiter atomic.Int64
	var paused atomic.Bool
	go func() {
		defer close(done)
		first(store.WithSQLStatementArgsObserverForTesting(watch(&blocker), func(q string, args []any) {
			observe(q, args)
			if pause(q) && paused.CompareAndSwap(false, true) {
				close(held)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		}))
	}()
	select {
	case <-held:
	case <-done:
		t.Fatal("first handler did not reach write barrier")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	go func() {
		defer close(other)
		second(store.WithSQLStatementArgsObserverForTesting(watch(&waiter), observe))
	}()
	defer func() { close(release); <-done; <-other }()
	awaitRowLockWait(t, ctx, db, &blocker, &waiter, other, refused)
}

func awaitRowLockWait(t *testing.T, ctx context.Context, db *scaleDatabase, blocker, waiter *atomic.Int64, other <-chan struct{}, refused func() bool) {
	t.Helper()
	query := `SELECT EXISTS(SELECT 1 FROM performance_schema.data_lock_waits
		WHERE blocking_thread_id=? AND requesting_thread_id=?)`
	if strings.HasPrefix(db.config.Driver, "postgres") {
		query = "SELECT $1::integer = ANY(pg_blocking_pids($2::integer))"
	}
	for {
		select {
		case <-other:
			if refused != nil && refused() {
				return
			}
			t.Fatal("second handler returned before the first commit")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
		first, second := blocker.Load(), waiter.Load()
		if first == 0 || second == 0 {
			continue
		}
		var waiting bool
		if err := db.sqlDB(t).QueryRowContext(ctx, query, first, second).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
	}
}
