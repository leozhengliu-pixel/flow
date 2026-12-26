package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// issueUpdatePeers is a replica that installed the workspace before any of
// the records below existed and can never refresh it.
type issueUpdatePeers struct {
	scalePlatformFixture
	workspace string
	writer    *store.SQLiteStore
	peer      http.Handler
	refreshes atomic.Int64
	edited    sync.Map // Issue ID to the arguments of its event insert.
	statement func(string, []any)
	config    store.DatabaseConfig
	column    string    // The status of seeded issues, "todo" when empty.
	createdAt time.Time // Optional creation time for seeded issues.
	agent     string    // A user who takes delegated issues.
	installed *store.SQLiteStore
}

func newIssueUpdatePeers(t *testing.T) *issueUpdatePeers {
	t.Helper()
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	p := &issueUpdatePeers{scalePlatformFixture: resourceAccessScaleFixture(t, writer), writer: writer, config: config}
	p.workspace = p.data.Workspace.URLKey
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("issue-lag"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir(),
		reloadWorkspaceFn: func(context.Context, string) error {
			p.refreshes.Add(1)
			return errors.New("issue update waited for a workspace refresh")
		},
	}
	peer.coordinationStarted.Store(true)
	p.peer, p.installed = newTestHandler(t, peer), peer.store
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := writer.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.issue_update_fixture", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		for i, team := range []domain.Team{{ID: "edit-team", Key: "EDT", Name: "Edits"}, {ID: "edit-next", Key: "NXT", Name: "Next"}, {ID: "edit-private", Key: "PRV", Name: "Private", Private: true}} {
			data.Teams = append(data.Teams, team)
			access := "public"
			if team.Private {
				access = "private"
			}
			data.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, Access: access, AutoCloseParents: true, AutoCloseSubIssues: true}
			data.States = append(data.States,
				domain.WorkflowState{ID: team.ID + "-backlog", TeamID: team.ID, Name: "Backlog", Type: "backlog", Position: float64(i*4 + 1)},
				domain.WorkflowState{ID: team.ID + "-todo", TeamID: team.ID, Name: "Todo", Type: "unstarted", Position: float64(i*4 + 2), Default: true},
				domain.WorkflowState{ID: team.ID + "-doing", TeamID: team.ID, Name: "Doing", Type: "started", Position: float64(i*4 + 3)},
				domain.WorkflowState{ID: team.ID + "-done", TeamID: team.ID, Name: "Done", Type: "completed", Position: float64(i*4 + 4)})
			data.Labels = append(data.Labels, domain.IssueLabel{ID: team.ID + "-label", Name: "Area", Scope: team.ID})
		}
		if data.CycleSettings == nil {
			data.CycleSettings = map[string]domain.CycleSettings{}
		}
		data.CycleSettings["edit-team"] = domain.CycleSettings{Enabled: true, DurationWeeks: 1, StartsOn: 1, AutoAddActive: true, AutoAddCompleted: true, AutoAddDueDate: true}
		data.Labels = append(data.Labels, domain.IssueLabel{ID: "edit-label", Name: "Shared", Scope: "workspace"})
		data.Projects = append(data.Projects,
			domain.Project{ID: "edit-project", Name: "Edit project", TeamIDs: []string{"edit-team", "edit-next"}, Milestones: []domain.ProjectMilestone{{ID: "edit-milestone", ProjectID: "edit-project", Name: "First", CreatedAt: now, UpdatedAt: now}}},
			domain.Project{ID: "edit-other-project", Name: "Other project", TeamIDs: []string{"edit-team"}})
		data.Cycles = append(data.Cycles, domain.Cycle{ID: "edit-cycle", Number: 1, TeamID: "edit-team", Name: "Cycle", Status: "current", StartsAt: now.Add(-48 * time.Hour), EndsAt: now.Add(48 * time.Hour)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, team := range []string{"edit-team", "edit-next", "edit-private"} {
		if err := writer.SetTeamMembership(t.Context(), p.data.Workspace.ID, team, p.data.Viewer.ID, "member", true); err != nil {
			t.Fatal(err)
		}
	}
	agent, err := writer.InstallApplication(t.Context(), p.workspace, domain.ApplicationInstallation{ClientID: "edit-agent", Name: "Edit agent", Active: true, InstalledBy: p.data.Viewer.ID,
		Scopes: []string{"read", "write", "app:assignable"}, TeamIDs: []string{"edit-team", "edit-next"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	p.agent = agent.UserID
	return p
}

// seed adds issues of one team, each a child of the parent named with it.
func (p *issueUpdatePeers) seed(t *testing.T, team string, issues ...[2]string) {
	t.Helper()
	if err := p.writer.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.issue_update_issues", "", nil, func(data *domain.Bootstrap) error {
		owner := data.Teams[slices.IndexFunc(data.Teams, func(item domain.Team) bool { return item.ID == team })]
		state := data.States[slices.IndexFunc(data.States, func(item domain.WorkflowState) bool { return item.ID == team+"-"+cmp.Or(p.column, "todo") })]
		label := data.Labels[slices.IndexFunc(data.Labels, func(item domain.IssueLabel) bool { return item.ID == team+"-label" })]
		now := cmp.Or(p.createdAt, time.Now().UTC())
		for _, item := range issues {
			number := data.NextIssueNumber
			data.NextIssueNumber++
			issue := domain.Issue{ID: item[0], Identifier: owner.Key + "-" + item[0], Number: number, Title: "Original", Team: owner, State: state, Creator: data.Viewer,
				Project: &domain.ProjectSummary{ID: "edit-project", Name: "Edit project"}, Labels: []domain.IssueLabel{label}, SubscriberIDs: []string{data.Viewer.ID}, CreatedAt: now, UpdatedAt: now}
			if item[1] != "" {
				issue.ParentID = &item[1]
			}
			data.Issues = append(data.Issues, issue)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (p *issueUpdatePeers) patch(t *testing.T, handler http.Handler, client *http.Client, id, body string, observe func(string)) *httptest.ResponseRecorder {
	return p.send(t.Context(), handler, client, "/api/issue-records/", id, body, observe)
}

func (p *issueUpdatePeers) send(ctx context.Context, handler http.Handler, client *http.Client, path, id, body string, observe func(string)) *httptest.ResponseRecorder {
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		if observe != nil {
			observe(query)
		}
		if p.statement != nil {
			p.statement(query, args)
		}
		if strings.Contains(query, "INSERT INTO domain_events(") && len(args) > 4 && args[1] == "issue.updated" {
			p.edited.Store(id, args)
		}
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodPatch, p.host.URL+path+id, strings.NewReader(body))
	r.Header.Set("X-Workspace-Key", p.workspace)
	r.Header.Set("Content-Type", "application/json")
	for _, cookie := range client.Jar.Cookies(r.URL) {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

// comparable drops what differs between any two issues edited one after the
// other, and names the pair's records alike.
func comparableEdit(t *testing.T, side string, raw []byte) any {
	t.Helper()
	var value any
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(string(raw), "-"+side, "-side")), &value); err != nil {
		t.Fatalf("%v in %s", err, raw)
	}
	var strip func(any)
	strip = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			for name, field := range value {
				if name == "issueCount" {
					value[name] = true // The seeded pairs share their labels.
					continue
				}
				if strings.HasSuffix(name, "At") || name == "requestId" || name == "number" || name == "identifier" || name == "previousIdentifiers" || name == "branchName" || name == "url" {
					delete(value, name)
					continue
				}
				if text, ok := field.(string); ok && name == "id" && strings.HasPrefix(text, "act") {
					delete(value, name)
				} else if ok && name == "id" && strings.HasPrefix(text, "document_content_collab_") {
					value[name] = "document_content_collab" // Followed by a random part.
				} else if ok && strings.HasPrefix(text, "agent_task_") {
					value[name] = "agent_task"
				}
				strip(field)
			}
		case []any:
			for _, item := range value {
				strip(item)
			}
		}
	}
	strip(value)
	return value
}

func editDifferences(path string, got, want any) []string {
	if reflect.DeepEqual(got, want) {
		return nil
	}
	a, object := got.(map[string]any)
	b, both := want.(map[string]any)
	if object && both {
		var found []string
		names := map[string]bool{}
		for name := range a {
			names[name] = true
		}
		for name := range b {
			names[name] = true
		}
		for _, name := range slices.Sorted(maps.Keys(names)) {
			found = append(found, editDifferences(path+"."+name, a[name], b[name])...)
		}
		return found
	}
	c, list := got.([]any)
	d, lists := want.([]any)
	if list && lists && len(c) == len(d) {
		var found []string
		for i := range c {
			found = append(found, editDifferences(fmt.Sprintf("%s[%d]", path, i), c[i], d[i])...)
		}
		return found
	}
	left, _ := json.Marshal(got)
	right, _ := json.Marshal(want)
	return []string{fmt.Sprintf("%s got %.200s want %.200s", path, left, right)}
}

// What the comparison ignores does not hide a different text, or other labels
// or another order of them.
func TestComparableEditKeepsDifferences(t *testing.T) {
	const edit = `{"id":"x-a","description":"One","documentContent":{"id":"document_content_collab_1_aa","content":"One"},"labels":[{"id":"l1","issueCount":1},{"id":"l2"}]}`
	for _, change := range []struct{ from, to, want string }{
		{"_1_aa", "_2_bb", ""},
		{`"issueCount":1`, `"issueCount":2`, ""},
		{`"description":"One"`, `"description":"Two"`, ".description "},
		{`"content":"One"`, `"content":"Two"`, ".documentContent.content "},
		{`"id":"document_content_collab_1_aa"`, `"id":"document_content_x"`, ".documentContent.id "},
		{`{"id":"l1","issueCount":1},{"id":"l2"}`, `{"id":"l2"},{"id":"l1","issueCount":1}`, ".labels[0].id "},
		{`,{"id":"l2"}`, ``, ".labels "},
	} {
		changed := strings.Replace(edit, change.from, change.to, 1)
		found := strings.Join(editDifferences("", comparableEdit(t, "a", []byte(edit)), comparableEdit(t, "a", []byte(changed))), "; ")
		if change.want == "" && found != "" || !strings.Contains(found, change.want) {
			t.Errorf("%s to %s: %q, want %q", change.from, change.to, found, change.want)
		}
	}
}

func argumentBytes(value any) []byte {
	switch value := value.(type) {
	case []byte:
		return value
	case json.RawMessage:
		return value
	case string:
		return []byte(value)
	}
	return nil
}

// Every field the web client edits is written by a replica that has never
// seen the team, its states, labels, projects or issues, without a reload.
// Response, event and stored family equal those of the installed writer.
func TestIssueUpdateOnLaggingReplica(t *testing.T) {
	p := newIssueUpdatePeers(t)
	// The labels the edits choose are in use, so each side finds them counted.
	p.seed(t, "edit-next", [2]string{"edit-next-first"})
	if w := p.patch(t, p.host.Config.Handler, p.admin, "edit-next-first", `{"labelIds":["edit-label","edit-next-label"]}`, nil); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	today := time.Now().UTC().Format(time.DateOnly)
	for _, test := range []struct{ name, body string }{
		{"title", `{"title":"Renamed"}`},
		{"description", `{"description":"Plain text"}`},
		{"state", `{"stateId":"edit-team-done"}`},
		{"priority", `{"priority":2}`},
		{"assignee", `{"assigneeId":"` + p.data.Viewer.ID + `"}`},
		{"labels", `{"labelIds":["edit-label","edit-team-label"]}`},
		{"project", `{"projectId":"edit-other-project"}`},
		{"project-none", `{"projectId":""}`},
		{"milestone", `{"projectMilestoneId":"edit-milestone"}`},
		{"cycle", `{"cycleId":"edit-cycle"}`},
		{"estimate", `{"estimate":3}`},
		{"due", `{"dueDate":"2030-01-02"}`},
		{"subscribers", `{"subscriberIds":[]}`},
		{"icon", `{"icon":"Rocket"}`},
		{"sla", `{"priority":1,"slaBreachesAt":"2030-01-02T00:00:00Z","slaType":"all"}`},
		{"snooze", `{"snoozedUntil":"2030-01-02T00:00:00Z"}`},
		{"recurrence", `{"recurrence":"weekly"}`},
		// The team's current cycle takes issues by due date and by status.
		{"due-in-cycle", `{"dueDate":"` + today + `"}`},
		{"title-doing", `{"title":"Renamed"}`},
		{"title-done", `{"title":"Renamed"}`},
		// These choose a status without naming one.
		{"cycle-backlog", `{"cycleId":"edit-cycle"}`},
		{"assign-agent", `{"assigneeId":"` + p.agent + `"}`},
		{"delegate-agent", `{"delegateId":"` + p.agent + `"}`},
		{"parent", `{"parentId":"SIDE-uncle"}`},
		{"parent-none", `{"parentId":""}`},
		{"sort", `{"sortOrder":12.5}`},
		{"move", `{"teamId":"edit-next"}`},
		{"move-state", `{"teamId":"edit-next","stateId":"edit-next-done"}`},
		{"unchanged", `{"title":"Original"}`},
		{"archive", `{"archived":true}`},
		{"missing-state", `{"stateId":"edit-no-state"}`},
		{"missing-label", `{"labelIds":["edit-no-label"]}`},
		{"foreign-project", `{"projectId":"edit-no-project"}`},
		{"foreign-cycle", `{"cycleId":"edit-no-cycle"}`},
		{"stale-version", `{"title":"Late","expectedVersion":99}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			p.column = map[string]string{"title-doing": "doing", "title-done": "done", "cycle-backlog": "backlog"}[test.name]
			defer func() { p.column = "" }()
			type outcome struct {
				status                  int
				response, event, before any
				stored                  []any
			}
			run := func(side string, handler http.Handler) outcome {
				id := test.name + "-" + side
				p.seed(t, "edit-team", [2]string{id + "-top"}, [2]string{id + "-uncle"}, [2]string{id, id + "-top"}, [2]string{id + "-child", id})
				w := p.patch(t, handler, p.admin, id, strings.ReplaceAll(test.body, "SIDE", id), nil)
				got := outcome{status: w.Code, response: comparableEdit(t, side, w.Body.Bytes())}
				if args, found := p.edited.Load(id); found {
					got.event = comparableEdit(t, side, argumentBytes(args.([]any)[3]))
					got.before = comparableEdit(t, side, argumentBytes(args.([]any)[4]))
				}
				for _, suffix := range []string{"", "-top", "-uncle", "-child"} {
					read := resourceAccessScaleRead(t, p.scalePlatformFixture, p.admin, "", http.MethodGet, "/api/issue-records/"+id+suffix, p.workspace)
					if read.Code != http.StatusOK {
						t.Fatalf("read %s%s: %d %s", id, suffix, read.Code, read.Body)
					}
					got.stored = append(got.stored, comparableEdit(t, side, read.Body.Bytes()))
				}
				return got
			}
			want := run("installed", p.host.Config.Handler)
			refused := strings.HasPrefix(test.name, "missing-") || strings.HasPrefix(test.name, "foreign-") || test.name == "stale-version"
			if refused != (want.status >= http.StatusBadRequest) || !refused && want.status != http.StatusOK {
				t.Fatalf("the installed writer answers %d %v", want.status, want.response)
			}
			before := p.refreshes.Load()
			got := run("snapshot", p.peer)
			if p.refreshes.Load() != before {
				t.Errorf("the edit asked for %d refreshes", p.refreshes.Load()-before)
			}
			if want.status == http.StatusOK && strings.Contains(test.body, "stateId") {
				// Both enter at the top of the column, the later one above.
				first, second := want.response.(map[string]any), got.response.(map[string]any)
				if above, below := second["sortOrder"].(float64), first["sortOrder"].(float64); above >= below {
					t.Errorf("entered the column at %v, below %v", above, below)
				}
				for _, side := range []outcome{want, got} {
					delete(side.response.(map[string]any), "sortOrder")
					delete(side.stored[0].(map[string]any), "sortOrder")
				}
			}
			answer, _ := want.response.(map[string]any)
			if cycle := map[string]bool{"cycle": true, "cycle-backlog": true, "due-in-cycle": true, "title-doing": true, "title-done": true, "state": true, "assign-agent": true, "delegate-agent": true}[test.name]; cycle != (answer["cycleId"] == "edit-cycle") {
				t.Errorf("the installed writer leaves the issue in cycle %v", answer["cycleId"])
			}
			for _, part := range []struct {
				name      string
				got, want any
			}{{"status", got.status, want.status}, {"response", got.response, want.response}, {"event", got.event, want.event}, {"previous values", got.before, want.before}, {"stored issues", got.stored, want.stored}} {
				if !reflect.DeepEqual(part.got, part.want) {
					t.Errorf("%s: %s", part.name, strings.Join(editDifferences("", part.got, part.want), "; "))
				}
			}
			if changes := want.status == http.StatusOK && test.name != "unchanged"; changes != (got.event != nil) {
				t.Errorf("status %d, event %v", got.status, got.event)
			}
		})
	}
}

// The policy can move after the admission and before the write commits. The
// request is then authorized again: it writes once, or not at all.
func TestIssueUpdateAdmissionRace(t *testing.T) {
	p := newIssueUpdatePeers(t)
	member, actor := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Issue editor", idgen.New("issue-editor-")+"@example.test", "member", "edit-private")
	_, other := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Other editor", idgen.New("issue-other-")+"@example.test", "member", "edit-team")
	p.seed(t, "edit-private", [2]string{"race-unrelated"}, [2]string{"race-revoked"})
	for _, test := range []struct {
		name   string
		status int
		change func() error
	}{
		{"unrelated", http.StatusOK, func() error {
			return p.writer.UpdateMemberRole(t.Context(), p.data.Workspace.ID, other.ID, "admin")
		}},
		{"revoked", http.StatusForbidden, func() error {
			return p.writer.SetTeamMembership(t.Context(), p.data.Workspace.ID, "edit-private", actor.ID, "", false)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var checked, changed atomic.Bool
			id := "race-" + test.name
			w := p.patch(t, p.peer, member, id, `{"title":"After the change"}`, func(query string) {
				if strings.Contains(query, "FROM workspace_states w CROSS JOIN record_journal_mode m") && strings.Contains(query, "LEFT JOIN auth_sessions s") {
					checked.Store(true)
				} else if checked.Load() && changed.CompareAndSwap(false, true) {
					// The admission is complete and the transaction has not begun.
					if err := test.change(); err != nil {
						t.Error(err)
					}
				}
			})
			_, written := p.edited.Load(id)
			if w.Code != test.status || !changed.Load() || p.refreshes.Load() != 0 {
				t.Fatalf("status=%d changed=%t refreshes=%d body=%s", w.Code, changed.Load(), p.refreshes.Load(), w.Body)
			}
			title := authRequest[domain.Issue](t, p.admin, http.MethodGet, p.host.URL+"/api/issue-records/"+id, nil, p.workspace, http.StatusOK).Title
			if written != (test.status == http.StatusOK) || (title == "After the change") != written || strings.Contains(w.Body.String(), "Original") {
				t.Fatalf("written=%t title=%q body=%s", written, title, w.Body)
			}
		})
	}
}

// A policy that moves during every attempt never turns into a denial: the
// caller is still permitted, so the answer asks to try again.
func TestIssueUpdateRestartsUsedUp(t *testing.T) {
	p := newIssueUpdatePeers(t)
	member, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Issue editor", idgen.New("issue-editor-")+"@example.test", "member", "edit-team")
	_, other := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Other editor", idgen.New("issue-other-")+"@example.test", "member", "edit-team")
	p.seed(t, "edit-team", [2]string{"restless"})
	var admitted atomic.Bool
	var changes atomic.Int64
	w := p.patch(t, p.peer, member, "restless", `{"title":"After the change"}`, func(query string) {
		if strings.Contains(query, "FROM workspace_states w CROSS JOIN record_journal_mode m") && strings.Contains(query, "LEFT JOIN auth_sessions s") {
			admitted.Store(true)
		} else if admitted.CompareAndSwap(true, false) {
			role := []string{"member", "admin"}[changes.Add(1)%2]
			if err := p.writer.UpdateMemberRole(t.Context(), p.data.Workspace.ID, other.ID, role); err != nil {
				t.Error(err)
			}
		}
	})
	assertRetryableOutage(t, w)
	if got := strings.Join(w.Header().Values("Server-Timing"), ", "); !strings.Contains(got, `write-refused;desc="authorization access_changed"`) {
		t.Errorf("refusal is not counted as a policy change: %s", got)
	}
	if _, written := p.edited.Load("restless"); written || changes.Load() != 6 {
		t.Fatalf("written=%t after %d attempts", written, changes.Load())
	}
}

// Only a failed commit with an unknown outcome is an internal error. Every
// other refusal says whether to try again or what is wrong with the edit.
func TestIssueUpdateRefusalStatus(t *testing.T) {
	r := httptest.NewRequest(http.MethodPatch, "/api/issue-records/issue", nil)
	for _, test := range []struct {
		err    error
		status int
	}{
		{store.ErrResourceAccessChanged, http.StatusServiceUnavailable},
		{store.ErrDatabaseWriteBusy, http.StatusServiceUnavailable},
		{store.ErrMetadataWorkBudget, http.StatusServiceUnavailable},
		{store.ErrRecordJournalUnavailable, http.StatusServiceUnavailable},
		{errors.Join(store.ErrDatabaseUnavailable, sql.ErrNoRows), http.StatusServiceUnavailable},
		{errors.Join(store.ErrDatabaseUnavailable, store.ErrAuthForbidden), http.StatusServiceUnavailable},
		{store.ErrAuthForbidden, http.StatusForbidden},
		{sql.ErrNoRows, http.StatusNotFound},
		{store.ErrConcurrentWrite, http.StatusConflict},
		{store.ErrIssueQuery, http.StatusBadRequest},
		{fmt.Errorf("%w: issue ancestor limit exceeded", store.ErrInvalidValue), http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		err := fmt.Errorf("update: %w", test.err)
		if !answerIssueUpdateRefusal(w, r, err) {
			respondMutation(w, err, http.StatusOK, nil)
		}
		if w.Code != test.status || (w.Header().Get("Retry-After") != "") != (test.status == http.StatusServiceUnavailable) {
			t.Errorf("%v: %d, retry after %q", test.err, w.Code, w.Header().Get("Retry-After"))
		}
	}
}

// Closing the last two sub-issues at the same time closes their parent: the
// second writer waits for the family and sees the first one's result.
func TestIssueUpdateConcurrentSiblings(t *testing.T) {
	p := newIssueUpdatePeers(t)
	for round := range 5 {
		id := "family-" + string(rune('a'+round))
		p.seed(t, "edit-team", [2]string{id}, [2]string{id + "-1", id}, [2]string{id + "-2", id})
		var wait sync.WaitGroup
		for _, child := range []string{id + "-1", id + "-2"} {
			wait.Go(func() {
				if w := p.patch(t, p.peer, p.admin, child, `{"stateId":"edit-team-done"}`, nil); w.Code != http.StatusOK {
					t.Errorf("%s: %d %s", child, w.Code, w.Body)
				}
			})
		}
		wait.Wait()
		if parent := authRequest[domain.Issue](t, p.admin, http.MethodGet, p.host.URL+"/api/issue-records/"+id, nil, p.workspace, http.StatusOK); parent.State.Type != "completed" {
			t.Fatalf("round %d left the parent %s", round, parent.State.Type)
		}
	}
	if p.refreshes.Load() != 0 {
		t.Fatalf("%d refreshes", p.refreshes.Load())
	}
}

// failingDatabase is a request whose database stops answering on demand.
type failingDatabase struct {
	context.Context
	done chan struct{}
}

func (c *failingDatabase) Done() <-chan struct{} { return c.done }

func (c *failingDatabase) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// Wherever the database fails during an issue update, from the credential
// read to the commit, the client may try again and nothing was written.
func TestIssueUpdateDatabaseOutage(t *testing.T) {
	p := newIssueUpdatePeers(t)
	p.seed(t, "edit-team", [2]string{"outage-top"}, [2]string{"outage", "outage-top"}, [2]string{"4711"})
	for _, test := range []struct{ name, id, path, body string }{
		{"title", "outage", "outage", `{"title":"VALUE"}`},
		{"parent-title", "outage", "outage", `{"parentId":"","title":"VALUE"}`},
		{"new-parent", "outage", "outage", `{"parentId":"outage-top","title":"VALUE"}`},
		{"identifier", "4711", "EDT-4711", `{"title":"VALUE"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := func() any {
				read := resourceAccessScaleRead(t, p.scalePlatformFixture, p.admin, "", http.MethodGet, "/api/issue-records/"+test.id, p.workspace)
				var record map[string]any
				if err := json.Unmarshal(read.Body.Bytes(), &record); err != nil || read.Code != http.StatusOK {
					t.Fatalf("read: %d %v %s", read.Code, err, read.Body)
				}
				return record["title"]
			}
			current, refused := value(), 0
			for at := 1; ; at++ {
				if at > 400 {
					t.Fatal("the request never finished")
				}
				ctx := &failingDatabase{Context: t.Context(), done: make(chan struct{})}
				var statements atomic.Int64
				next := fmt.Sprintf("%s %d", test.name, at)
				w := p.send(ctx, p.peer, p.admin, "/api/issue-records/", test.path, strings.ReplaceAll(test.body, "VALUE", next), func(string) {
					if statements.Add(1) == int64(at) {
						close(ctx.done)
						time.Sleep(2 * time.Millisecond) // Let derived contexts end.
					}
				})
				stored := value()
				switch w.Code {
				case http.StatusOK:
					if stored != next {
						t.Fatalf("statement %d: answered 200 and stored %v", at, stored)
					}
					current = stored
				default:
					refused++
					assertRetryableOutage(t, w)
					if stored != current {
						t.Fatalf("statement %d: answered %d and stored %v", at, w.Code, stored)
					}
				}
				if t.Failed() || statements.Load() < int64(at) {
					break
				}
			}
			if refused < 5 {
				t.Fatalf("only %d outages were refused", refused)
			}
		})
	}
}

// An issue takes its documents along to another team. The server that wrote
// them has not installed them, and its next reader must know: the version
// counter already includes the server's own event.
func TestIssueMoveMarksDocumentsUnpublished(t *testing.T) {
	p := newIssueUpdatePeers(t)
	p.seed(t, "edit-team", [2]string{"with-document"})
	if err := p.writer.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.issue_update_document", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		data.Documents = append(data.Documents, domain.Document{ID: "edit-document", SlugID: "edit-document", Title: "Attached", Creator: data.Viewer, ProjectIDs: []string{}, TeamIDs: []string{}, IssueID: "with-document", IssueTeamID: "edit-team", CreatedAt: now, UpdatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []struct {
		body   string
		marked bool
	}{{`{"title":"Renamed"}`, false}, {`{"teamId":"edit-next"}`, true}} {
		if w := p.patch(t, p.peer, p.admin, "with-document", edit.body, nil); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", edit.body, w.Code, w.Body)
		}
		if marked := p.installed.WorkspaceUnpublished(p.workspace); marked != edit.marked {
			t.Errorf("%s: marked %t", edit.body, marked)
		}
	}
	var raw []byte
	if err := openOutageVerificationDB(t, p.config).QueryRowContext(t.Context(), fmt.Sprintf(`SELECT data FROM workspace_metadata_records WHERE workspace_key='%s' AND field='documents' AND record_key='edit-document'`, p.workspace)).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored domain.Document
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.IssueTeamID != "edit-next" || !slices.Equal(stored.InheritedTeamIDs, []string{"edit-next"}) {
		t.Errorf("stored document belongs to %q and inherits %v", stored.IssueTeamID, stored.InheritedTeamIDs)
	}
	if err := p.installed.RefreshUnpublishedWorkspace(t.Context(), p.workspace); err != nil || p.installed.WorkspaceUnpublished(p.workspace) {
		t.Errorf("refresh: %v, still marked %t", err, p.installed.WorkspaceUnpublished(p.workspace))
	}
}

type editRead struct {
	runs, rows int
	bytes      int64
	took       time.Duration // The slowest run, on a warm cache.
}

// measure runs one edit and then every SELECT of it again, to count what the
// database returned for each.
func (p *issueUpdatePeers) measure(t *testing.T, db *sql.DB, id, body string) map[string]editRead {
	t.Helper()
	type statement struct {
		query string
		args  []any
	}
	var ran []statement
	var mu sync.Mutex
	p.statement = func(query string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		ran = append(ran, statement{query, slices.Clone(args)})
	}
	w := p.patch(t, p.peer, p.admin, id, body, nil)
	p.statement = nil
	if w.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", body, w.Code, w.Body)
	}
	reads := map[string]editRead{}
	for _, item := range ran {
		read := reads[item.query]
		read.runs++
		if text := strings.TrimSpace(item.query); strings.HasPrefix(text, "SELECT") || strings.HasPrefix(text, "WITH") && !strings.Contains(text, "INSERT INTO") {
			query := item.query
			if p.config.Driver == "postgres" || p.config.Driver == "postgresql" {
				for n := 1; strings.Contains(query, "?"); n++ {
					query = strings.Replace(query, "?", fmt.Sprintf("$%d", n), 1)
				}
			}
			started := time.Now()
			rows, err := db.QueryContext(t.Context(), query, item.args...)
			if err != nil {
				t.Fatalf("%v in %.300s", err, query)
			}
			columns, err := rows.Columns()
			if err != nil {
				t.Fatal(err)
			}
			values, targets := make([]sql.RawBytes, len(columns)), make([]any, len(columns))
			for i := range values {
				targets[i] = &values[i]
			}
			for rows.Next() {
				if err := rows.Scan(targets...); err != nil {
					t.Fatal(err)
				}
				read.rows++
				for _, value := range values {
					read.bytes += int64(len(value))
				}
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				t.Fatal(err)
			}
			read.took = max(read.took, time.Since(started))
		}
		reads[item.query] = read
	}
	return reads
}

// An edit reads the records it names. What the database returns, over the
// whole request, does not depend on how many others the workspace has.
func TestIssueUpdateReadsByKey(t *testing.T) {
	p := newIssueUpdatePeers(t)
	db := openOutageVerificationDB(t, p.config)
	size := 0
	grow := func(to int) {
		for size < to {
			from := size
			size = min(to, size+1650)
			if err := p.writer.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.issue_update_growth", "", nil, func(data *domain.Bootstrap) error {
				now := time.Now().UTC().Truncate(time.Second)
				for i := from; i < size; i++ {
					name := fmt.Sprintf("Extra %04d", i)
					data.Users = append(data.Users, domain.User{ID: fmt.Sprintf("extra-user-%04d", i), Name: name, DisplayName: name, Email: fmt.Sprintf("extra%04d@example.test", i), Active: true})
					data.Labels = append(data.Labels, domain.IssueLabel{ID: fmt.Sprintf("extra-label-%04d", i), Name: name, Scope: "workspace"})
					data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("extra-project-%04d", i), Name: name, TeamIDs: []string{"edit-team"}, CreatedAt: now, UpdatedAt: now})
					data.Cycles = append(data.Cycles, domain.Cycle{ID: fmt.Sprintf("extra-cycle-%04d", i), Number: i + 10, TeamID: "edit-private", Name: name, Status: "completed", StartsAt: now, EndsAt: now})
					data.States = append(data.States, domain.WorkflowState{ID: fmt.Sprintf("extra-state-%04d", i), TeamID: "edit-private", Name: name, Type: "started", Position: float64(i + 10)})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Only an edit that can choose a status reads the workflow, and only one
	// that can enter the current cycle looks for it.
	workflow, cycle := []string{"state", "agent", "cycle", "move"}, []string{"state", "agent", "due"}
	edits := []struct{ name, body string }{
		{"title", `{"title":"Renamed"}`},
		{"due", `{"dueDate":"` + time.Now().UTC().Format(time.DateOnly) + `"}`},
		{"agent", `{"assigneeId":"` + p.agent + `"}`},
		{"estimate", `{"estimate":3}`},
		{"sort", `{"sortOrder":12.5}`},
		{"mention", `{"description":"For @extra0007@example.test to read"}`},
		{"state", `{"stateId":"edit-team-done"}`},
		{"priority", `{"priority":2}`},
		{"assignee", `{"assigneeId":"` + p.data.Viewer.ID + `"}`},
		{"labels", `{"labelIds":["edit-label","extra-label-0003"]}`},
		{"project", `{"projectId":"extra-project-0004"}`},
		{"milestone", `{"projectMilestoneId":"edit-milestone"}`},
		{"cycle", `{"cycleId":"edit-cycle"}`},
		{"parent", `{"parentId":"SIDE-uncle"}`},
		{"move", `{"teamId":"edit-next"}`},
	}
	// The first edits read settings that are then cached, and give the Done
	// column the top and bottom issue that a state change looks up.
	p.seed(t, "edit-team", [2]string{"warm-first"}, [2]string{"warm-second"})
	for _, id := range []string{"warm-first", "warm-second"} {
		if w := p.patch(t, p.peer, p.admin, id, `{"stateId":"edit-team-done"}`, nil); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	// Both sizes edit issues outside the creator's three-minute activity
	// window, regardless of how long growing the workspace takes.
	p.createdAt = time.Now().UTC().Add(-24 * time.Hour)
	for _, edit := range edits {
		for _, side := range []string{"small", "large"} {
			id := edit.name + "-" + side
			p.seed(t, "edit-team", [2]string{id + "-top"}, [2]string{id + "-uncle"}, [2]string{id, id + "-top"}, [2]string{id + "-child", id})
		}
	}
	reads := map[string]map[string]editRead{}
	for _, side := range []string{"small", "large"} {
		grow(map[string]int{"small": 50, "large": 5000}[side])
		// The session notes at most once a minute that it was used.
		if w := p.patch(t, p.peer, p.admin, "warm-first", `{"title":"Before `+side+`"}`, nil); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		for _, edit := range edits {
			id := edit.name + "-" + side
			reads[id] = p.measure(t, db, id, strings.ReplaceAll(edit.body, "SIDE", id))
		}
	}
	for _, edit := range edits {
		t.Run(edit.name, func(t *testing.T) {
			small, large := reads[edit.name+"-small"], reads[edit.name+"-large"]
			var runs, rows, bytes, moreBytes int64
			for query := range maps.Keys(large) {
				a, b := small[query], large[query]
				runs, rows, bytes, moreBytes = runs+int64(b.runs), rows+int64(b.rows), bytes+a.bytes, moreBytes+b.bytes
				// Record names and timestamps differ by a few bytes.
				if a.runs != b.runs || a.rows != b.rows || b.bytes-a.bytes > 64*int64(b.rows+1) {
					t.Errorf("runs %d to %d, rows %d to %d, bytes %d to %d: %.400s", a.runs, b.runs, a.rows, b.rows, a.bytes, b.bytes, query)
				}
			}
			for query, a := range small {
				if _, found := large[query]; !found {
					t.Errorf("runs %d to 0: %.400s", a.runs, query)
				}
			}
			for part, names := range map[string][]string{"field='states' AND COALESCE(": workflow, "field='cycles' AND ": cycle} {
				if reads := slices.ContainsFunc(slices.Collect(maps.Keys(large)), func(query string) bool { return strings.Contains(query, part) }); reads != slices.Contains(names, edit.name) {
					t.Errorf("%s read: %t", part, reads)
				}
			}
			t.Logf("%d statements, %d rows, %d and %d bytes", runs, rows, bytes, moreBytes)
			slowest := slices.SortedFunc(maps.Keys(large), func(a, b string) int { return cmp.Compare(large[b].took, large[a].took) })
			for _, query := range slowest[:min(4, len(slowest))] {
				t.Logf("%v, %v before: %.300s", large[query].took, small[query].took, strings.Join(strings.Fields(query), " "))
			}
		})
	}
	if p.refreshes.Load() != 0 {
		t.Fatalf("%d refreshes", p.refreshes.Load())
	}
}

func TestIssueUpdateInlineReferences(t *testing.T) {
	p := newIssueUpdatePeers(t)
	p.seed(t, "edit-team", [2]string{"inline-label"}, [2]string{"inline-project"})
	labelID, projectID := strings.Repeat("é", 96), strings.Repeat("界", 64)
	if err := p.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), p.workspace, "test.inline_refs", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, domain.IssueLabel{ID: labelID, Name: "Inline", Scope: "edit-team"})
		data.Projects = append(data.Projects, domain.Project{ID: projectID, Name: "Inline", TeamIDs: []string{"edit-team"},
			Milestones: []domain.ProjectMilestone{{ID: "inline-first", ProjectID: projectID, Name: "First"}}})
		for i := range data.Issues {
			if data.Issues[i].ID == "inline-project" {
				data.Issues[i].Project = &domain.ProjectSummary{ID: projectID, Name: "Inline"}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.installed.ReloadWorkspace(t.Context(), p.workspace); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, body string }{
		{"inline-label", fmt.Sprintf(`{"labelIds":[%q]}`, labelID)},
		{"inline-project", `{"projectMilestoneId":"inline-first"}`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			locked, fallback := false, false
			w := p.patch(t, p.peer, p.admin, tc.id, tc.body, func(query string) {
				if strings.HasPrefix(query, "SELECT id,data FROM issue_records") {
					locked = true
				}
				if locked && strings.Contains(query, "THEN data ELSE NULL END FROM workspace_states") {
					fallback = true
				}
			})
			if w.Code != http.StatusOK || !fallback {
				t.Fatalf("PATCH status=%d locked=%t fallback=%t", w.Code, locked, fallback)
			}
			got, err := p.writer.IssueRecord(t.Context(), p.workspace, tc.id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.id == "inline-label" {
				if len(got.Labels) != 1 || got.Labels[0].ID != labelID {
					t.Fatal("label was not saved")
				}
			} else if got.ProjectMilestoneID == nil || *got.ProjectMilestoneID != "inline-first" {
				t.Fatal("milestone was not saved")
			}
		})
	}
}

func TestIssueUpdateInstalledCycleAutomation(t *testing.T) {
	p := newIssueUpdatePeers(t)
	p.seed(t, "edit-team", [2]string{"auto-cycle"})
	if err := p.installed.ReloadWorkspace(t.Context(), p.workspace); err != nil {
		t.Fatal(err)
	}
	locks, checks, reads := 0, 0, 0
	w := p.patch(t, p.peer, p.admin, "auto-cycle", `{"stateId":"edit-team-doing"}`, func(query string) {
		if strings.HasPrefix(query, "SELECT id,data FROM issue_records") {
			locks++
		}
		if locks > 0 && strings.Contains(query, "record_journal_coverage") && strings.Contains(query, "workspace_cache_revisions") {
			checks++
		}
		if locks > 0 && strings.Contains(query, "THEN data ELSE NULL END FROM workspace_states") {
			reads++
		}
	})
	got := decodeRecorder[domain.Issue](t, w, http.StatusOK)
	if got.CycleID == nil || *got.CycleID != "edit-cycle" || checks < 2 || reads != 0 {
		t.Fatalf("cycle=%v locks=%d stamp checks=%d SQL fallbacks=%d", got.CycleID, locks, checks, reads)
	}
}

func TestIssueUpdateRecurringMoveCycle(t *testing.T) {
	p := newIssueUpdatePeers(t)
	const id = "legacy-recurring"
	p.seed(t, "edit-next", [2]string{id})
	if err := p.writer.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.issue_schedule", id, nil, func(data *domain.Bootstrap) error {
		next := time.Now().UTC().Add(12 * time.Hour)
		issue := &data.Issues[slices.IndexFunc(data.Issues, func(i domain.Issue) bool { return i.ID == id })]
		issue.Recurrence, issue.NextOccurrenceAt = "weekly", &next
		settings := data.CycleSettings["edit-team"]
		settings.AutoAddActive, settings.AutoAddCompleted = false, false
		data.CycleSettings["edit-team"] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := p.patch(t, p.peer, p.admin, id, `{"teamId":"edit-team"}`, nil)
	got := decodeRecorder[domain.Issue](t, w, http.StatusOK)
	if got.DueDate == nil || optionalID(got.CycleID) != "edit-cycle" || p.refreshes.Load() != 0 {
		t.Fatalf("due=%q cycle=%q refreshes=%d", optionalID(got.DueDate), optionalID(got.CycleID), p.refreshes.Load())
	}
}

func TestIssueUpdateNoopAfterTeamChange(t *testing.T) {
	p := newIssueUpdatePeers(t)
	member, actor := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Editor", idgen.New("editor-")+"@example.test", "member", "edit-private")
	const id = "unchanged-private"
	p.seed(t, "edit-private", [2]string{id})
	if w := p.patch(t, p.peer, member, id, "{}", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Original") {
		t.Fatalf("unchanged edit before team change: %d", w.Code)
	}
	changed := false
	w := p.patch(t, p.peer, member, id, "{}", func(query string) {
		if !changed && strings.Contains(query, "FROM workspace_states w CROSS JOIN record_journal_mode m") && strings.Contains(query, "LEFT JOIN auth_sessions s") {
			changed = true
			if err := p.writer.SetTeamMembership(t.Context(), p.data.Workspace.ID, "edit-private", actor.ID, "", false); err != nil {
				t.Fatal(err)
			}
		}
	})
	if !changed || w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "Original") {
		t.Fatalf("team changed=%t, unchanged edit status=%d", changed, w.Code)
	}
}

func TestIssueMoveUnicodeLabel(t *testing.T) {
	p := newIssueUpdatePeers(t)
	if err := p.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), p.workspace, "test.label_names", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Labels {
			switch data.Labels[i].ID {
			case "edit-team-label":
				data.Labels[i].Name = "über"
			case "edit-next-label":
				data.Labels[i].Name = "ÜBER"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const id = "unicode-label"
	p.seed(t, "edit-team", [2]string{id})
	var byName, byLength bool
	w := p.patch(t, p.peer, p.admin, id, `{"teamId":"edit-next"}`, func(query string) {
		if strings.Contains(query, "field='labels' AND LOWER(") {
			byName = true
		}
		if strings.Contains(query, "field='labels' AND LENGTH(") {
			byLength = true
		}
	})
	if w.Code != http.StatusOK || !byName || byLength != (p.config.Driver != "mysql") || p.refreshes.Load() != 0 {
		t.Fatalf("move status=%d name=%t length=%t refreshes=%d", w.Code, byName, byLength, p.refreshes.Load())
	}
	got, err := p.writer.IssueRecord(t.Context(), p.workspace, id)
	if err != nil || got.Team.ID != "edit-next" || len(got.Labels) != 1 || got.Labels[0].ID != "edit-next-label" {
		t.Fatalf("stored team=%s labels=%v err=%v", got.Team.ID, labelIDs(got.Labels), err)
	}
}

func TestAutoCloseAggregatesFamilyInbox(t *testing.T) {
	p := newIssueUpdatePeers(t)
	editor, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Issue editor", idgen.New("family-editor-")+"@example.test", "member", "edit-team")
	p.createdAt = time.Now().UTC().Add(-time.Hour)
	for _, related := range []string{"parent", "child"} {
		t.Run(related, func(t *testing.T) {
			parent, child := related+"-root", related+"-sub"
			p.seed(t, "edit-team", [2]string{parent}, [2]string{child, parent})
			automatic, manual := parent, child
			if related == "child" {
				p.seed(t, "edit-team", [2]string{"second-child", parent})
				automatic, manual = child, parent
			}
			edit := func(id, state string) {
				t.Helper()
				var family, deliveries int
				observe := func(q string) {
					if strings.Contains(q, "kind='notification' AND resource_id IN (") && strings.Contains(q, "status='unread'") && strings.Contains(q, "statusChanges") {
						family++
					}
					if strings.Contains(q, "kind='delivery' AND parent_id IN (") {
						deliveries++
					}
				}
				if w := p.patch(t, p.peer, editor, id, `{"stateId":"edit-team-`+state+`"}`, observe); w.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", id, w.Code, w.Body)
				}
				if state == "done" && (family != 1 || deliveries != 1) {
					t.Fatalf("expected one family query and one delivery query, got %d and %d", family, deliveries)
				}
			}
			notice := func() domain.Notification {
				t.Helper()
				page := authRequest[domain.NotificationList](t, p.admin, "GET", p.host.URL+"/api/notifications", nil, p.workspace, 200)
				var matches []domain.Notification
				for _, n := range page.Notifications {
					if n.IssueID == automatic && n.Category == "statusChanges" && n.ReadAt == nil {
						matches = append(matches, n)
					}
				}
				if len(matches) != 1 {
					t.Fatalf("got %d unread status notifications for %s", len(matches), automatic)
				}
				return matches[0]
			}
			edit(automatic, "doing")
			first := notice()
			edit(manual, "done")
			if got := notice(); got.ID != first.ID || got.OccurrenceCount != 2 {
				t.Fatalf("expected second occurrence of %s, got %s count %d", first.ID, got.ID, got.OccurrenceCount)
			}
		})
	}
}
