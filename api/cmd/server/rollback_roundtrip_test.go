package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const rtWorkspace = "test-workspace"

type rtStack struct {
	t       *testing.T
	repo    *store.SQLiteStore
	svc     *server
	host    *httptest.Server
	admin   *http.Client
	bounded bool
}

func rtConfig(path string) store.DatabaseConfig {
	return store.DatabaseConfig{Driver: "sqlite", Path: path, FixtureProfile: "test", FixturePassword: "test-password", MaxOpenConns: 8, MaxIdleConns: 8}
}

func rtOpenDatabase(t *testing.T, config store.DatabaseConfig, admin *http.Client) *rtStack {
	t.Helper()
	repo, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
		t.Fatal("workspace opened without metadata and journal readiness")
	}
	svc := &server{store: repo, uploadPath: t.TempDir(), coordinationContext: t.Context()}
	// Loop runs queue for a worker (none claims them) instead of calling a model.
	svc.agent.Enabled, svc.agent.WorkerSecret, svc.agent.Runtime = true, testWorkerSecret, appconfig.AgentRuntimeWorker
	host := httptest.NewServer(newTestHandler(t, svc))
	t.Cleanup(host.Close)
	if admin == nil {
		admin = rtLogin(t, host.URL, "admin@example.test", "test-password")
	}
	return &rtStack{t: t, repo: repo, svc: svc, host: host, admin: admin, bounded: repo.BoundedMetadataEnabled()}
}

func rtLogin(t *testing.T, base, email, password string) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	authRequest[map[string]any](t, client, "POST", base+"/api/auth/login", map[string]string{"email": email, "password": password}, "", 200)
	return client
}

func (st *rtStack) close() {
	st.t.Helper()
	st.host.Close()
	if err := st.repo.Close(); err != nil {
		st.t.Fatal(err)
	}
}

func rtCopy(t *testing.T, from, to string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		raw, err := os.ReadFile(from + suffix)
		if os.IsNotExist(err) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to+suffix, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func rtSeed(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "seed.db")
	repo, err := store.OpenDatabaseContext(t.Context(), rtConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

var (
	rtTimes = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:?\d{2})?`)
	rtIDs   = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|[a-z0-9_-]+-[0-9a-f]{16,}|[a-z0-9]*_?\d{16,}_[a-z0-9]+|\b\d{13,}\b`)
	// Random secrets: hashes, salts, tokens, api key material.
	rtRuns    = regexp.MustCompile(`run_[0-9a-f]{20,}`)
	rtSlugs   = regexp.MustCompile(`<id>-[a-z0-9]{10}\b`)
	rtSecrets = regexp.MustCompile(`\b(?:app|oauth_app|oauth)_[0-9a-f]{32}\b|flow_(?:api|oauth)_[A-Za-z0-9_-]{8}|-[0-9a-f]{12}\b|\$[a-z0-9]+\$[^"|\s]+|[A-Za-z0-9+/_=-]{40,}|\b[0-9a-f]{32,}\b|\b(?:flow|sk|fk|lin|tok)_[A-Za-z0-9_-]{16,}`)
)

var rtDerivedNoise = regexp.MustCompile(`body_bytes=\d+|(relation=slugSuffix \| [^|]*\| value=)[0-9a-f]+`)

func rtMask(line string) string {
	line = rtDerivedNoise.ReplaceAllString(line, "${1}<n>")
	line = rtTimes.ReplaceAllString(line, "<time>")
	line = rtIDs.ReplaceAllString(line, "<id>")
	line = rtSecrets.ReplaceAllString(line, "<secret>")
	line = rtSlugs.ReplaceAllString(line, "<id>-<slug>")
	line = rtRuns.ReplaceAllString(line, "<run>")
	return line
}

func rtSQL(t *testing.T, config store.DatabaseConfig) *sql.DB {
	t.Helper()
	driver, dsn := "sqlite", config.Path
	switch config.Driver {
	case "postgres", "postgresql":
		driver, dsn = "pgx", config.URL
	case "mysql":
		driver, dsn = "mysql", config.URL
		if strings.Contains(dsn, "://") {
			_, config := workspaceTestMySQLConfig(t, dsn)
			dsn = config.FormatDSN()
		}
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func rtClip(s string) string {
	if len(s) > 1500 {
		return s[:1500] + "..."
	}
	return s
}

// rtRun drives requests and records a masked transcript.
type rtRun struct {
	t      *testing.T
	st     *rtStack
	labels map[string]string
	log    []string
	failed []string
	member *http.Client
	apiKey string
}

func (r *rtRun) name(label, id string) string {
	if id != "" {
		r.labels[id] = label
	}
	return id
}

func (r *rtRun) norm(s string) string {
	ids := make([]string, 0, len(r.labels))
	for id := range r.labels {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return len(ids[i]) > len(ids[j]) })
	for _, id := range ids {
		s = strings.ReplaceAll(s, id, "<"+r.labels[id]+">")
	}
	return rtMask(s)
}

func (r *rtRun) do(client *http.Client, token, method, path string, body any) (int, []byte) {
	r.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	request, err := http.NewRequest(method, r.st.host.URL+path, reader)
	if err != nil {
		r.t.Fatal(err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("X-Workspace-Key", rtWorkspace)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(request)
	if err != nil {
		r.t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return response.StatusCode, raw
}

// write performs a state-changing request, expects want, logs it and returns
// the decoded object.
func (r *rtRun) write(label string, client *http.Client, method, path string, body any, want int) map[string]any {
	r.t.Helper()
	status, raw := r.do(client, "", method, path, body)
	r.log = append(r.log, fmt.Sprintf("%s %s %s -> %d", label, method, r.norm(path), status))
	if status != want {
		r.failed = append(r.failed, fmt.Sprintf("%s: %s %s status %d want %d: %s", label, method, path, status, want, rtClip(string(raw))))
		return map[string]any{}
	}
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out
}

func rtID(m map[string]any) string {
	id, _ := m["id"].(string)
	return id
}

func rtString(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func (st *rtStack) waitLoopContract(events <-chan domain.RealtimeEvent, loopID, step string) {
	st.t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case event, ok := <-events:
			if !ok {
				st.t.Fatalf("%s: realtime closed before the loop contract was published", step)
			}
			if event.Type != "loop.output_contract" || event.AggregateID != loopID {
				continue
			}
			journal, err := st.repo.RecordJournalEventSeq(st.t.Context(), event.ID)
			if event.Seq <= 0 || journal == "" || journal == "0" || err != nil {
				st.t.Fatalf("%s: loop contract event needs both cursors; event=%d journal=%q: %v", step, event.Seq, journal, err)
			}
			st.t.Logf("%s: loop.output_contract <loop> event=%d journal=%s", step, event.Seq, journal)
			return
		case <-timer.C:
			st.t.Fatalf("%s: loop contract was not published", step)
		}
	}
}

// rtWrites is the mixed write set. Every step logs the status; a step whose
// status is not the expected one is recorded (not fatal) so that the same
// script reports the same failures in every run.
func rtWrites(r *rtRun) {
	admin := r.st.admin
	t := r.t
	// A second member, for notifications, mentions and assignment.
	user, token, err := r.st.repo.Register(t.Context(), "RT member", "rt-member@example.test", "rt-member-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.st.repo.VerifyEmail(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	r.name("memberUser", user.ID)
	boot := rtBootstrap(r)
	teamID := ""
	if teams, _ := boot["teams"].([]any); len(teams) > 0 {
		teamID = rtString(teams[0].(map[string]any), "id")
	}
	r.name("team", teamID)
	invites := r.writeList("invite", admin, "POST", "/api/workspaces/"+rtWorkspace+"/invitations", map[string]any{"emails": []string{user.Email}, "role": "member", "teamIds": []string{teamID}}, 201)
	if len(invites) > 0 {
		r.member = rtLogin(t, r.st.host.URL, user.Email, "rt-member-password")
		r.write("accept", r.member, "POST", "/api/invitations/accept", map[string]string{"token": rtString(invites[0], "token")}, 200)
	}

	// Labels.
	label := r.write("label-create", admin, "POST", "/api/labels", map[string]any{"name": "RT label", "color": "#4cb782", "description": "round trip"}, 201)
	r.name("label", rtID(label))
	r.write("label-update", admin, "PATCH", "/api/labels/"+rtID(label), map[string]any{"name": "RT label renamed", "color": "#5e6ad2"}, 200)
	spare := r.write("label-spare", admin, "POST", "/api/labels", map[string]any{"name": "RT spare label", "color": "#f2c94c"}, 201)
	r.name("spareLabel", rtID(spare))
	r.write("label-delete", admin, "DELETE", "/api/labels/"+rtID(spare), nil, 204)

	// Team settings.
	r.write("team-settings", admin, "PATCH", "/api/teams/"+teamID+"/settings", map[string]any{"description": "RT team", "detailedHistory": true, "agentGuidance": "be brief"}, 200)
	r.write("team-cycles", admin, "PATCH", "/api/teams/"+teamID+"/cycle-settings", map[string]any{"enabled": true, "autoCreate": true, "autoMigrate": true, "upcomingCount": 2}, 200)

	// Projects.
	project := r.write("project-create", admin, "POST", "/api/projects", map[string]any{"name": "RT project", "teamIds": []string{teamID}}, 201)
	r.name("project", rtID(project))
	r.write("project-update", admin, "PATCH", "/api/projects/"+rtID(project), map[string]any{"name": "RT project renamed", "description": "round trip project"}, 200)

	// Issues.
	issue := r.write("issue-create", admin, "POST", "/api/issue-records", map[string]any{"title": "RT issue", "description": "first", "teamId": teamID, "projectId": rtID(project), "labelIds": []string{rtID(label)}, "assigneeId": user.ID}, 201)
	r.name("issue", rtID(issue))
	if id := rtID(issue); id != "" {
		pinCreatedIssueAges(t, r.st.repo, rtWorkspace, r.st.bounded, id)
	}
	r.write("issue-update", admin, "PATCH", "/api/issue-records/"+rtID(issue), map[string]any{"priority": 2, "title": "RT issue edited"}, 200)
	comment := r.write("comment-create", admin, "POST", "/api/issue-records/"+rtID(issue)+"/comments", map[string]any{"body": "first comment"}, 201)
	r.name("comment", rtID(comment))
	r.write("comment-update", admin, "PATCH", "/api/issue-records/"+rtID(issue)+"/comments/"+rtID(comment), map[string]any{"body": "edited comment"}, 200)
	if r.member != nil {
		r.write("comment-member", r.member, "POST", "/api/issue-records/"+rtID(issue)+"/comments", map[string]any{"body": "member reply"}, 201)
	}
	doomed := r.write("issue-doomed", admin, "POST", "/api/issue-records", map[string]any{"title": "RT doomed issue", "teamId": teamID}, 201)
	r.name("doomedIssue", rtID(doomed))
	r.write("issue-delete", admin, "DELETE", "/api/issue-records/"+rtID(doomed), nil, 204)

	// Documents.
	doc := r.write("document-create", admin, "POST", "/api/documents", map[string]any{"title": "RT document", "content": "# body\nfirst", "teamIds": []string{teamID}}, 201)
	r.name("document", rtID(doc))
	r.write("document-update", admin, "PATCH", "/api/documents/"+rtID(doc), map[string]any{"title": "RT document v2", "content": "# body\nsecond"}, 200)
	doc2 := r.write("document-create-2", admin, "POST", "/api/documents", map[string]any{"title": "RT trashed document", "content": "gone", "teamIds": []string{teamID}}, 201)
	r.name("document2", rtID(doc2))

	// Views.
	view := r.write("view-create", admin, "POST", "/api/views", map[string]any{"name": "RT view", "resource": "issues", "scope": "workspace"}, 201)
	r.name("view", rtID(view))
	r.write("view-update", admin, "PATCH", "/api/views/"+rtID(view), map[string]any{"name": "RT view renamed"}, 200)

	// Workflow definition and run.
	workflow := r.write("workflow-create", admin, "POST", "/api/workflows", map[string]any{"name": "RT workflow", "trigger": "manual", "actions": []map[string]any{{"type": "notify", "config": map[string]string{}}}, "maxAttempts": 3}, 201)
	r.name("workflow", rtID(workflow))
	r.write("workflow-update", admin, "PATCH", "/api/workflows/"+rtID(workflow), map[string]any{"name": "RT workflow renamed", "trigger": "manual", "actions": []map[string]any{{"type": "notify", "config": map[string]string{}}}, "maxAttempts": 2}, 200)
	run := r.write("workflow-run", admin, "POST", "/api/workflows/"+rtID(workflow)+"/run", nil, 202)
	r.name("workflowRun", rtID(run))

	// Loop and loop run.
	loopEvents, stopLoopEvents := r.st.svc.realtime.subscribe(rtWorkspace)
	defer stopLoopEvents()
	loop := r.write("loop-create", admin, "POST", "/api/loops", map[string]any{"name": "RT loop", "status": "published", "instructions": "Read the team list, then call finish_run with a one-line summary."}, 201)
	loopID := r.name("loop", rtID(loop))
	// The rename supersedes the create's background extraction. Let each
	// fallback commit before moving on so all modes exercise the same writes.
	r.st.waitLoopContract(loopEvents, loopID, "loop-create")
	r.write("loop-update", admin, "PATCH", "/api/loops/"+loopID, map[string]any{"name": "RT loop renamed"}, 200)
	r.st.waitLoopContract(loopEvents, loopID, "loop-update")
	loopRun := r.write("loop-run", admin, "POST", "/api/loops/"+loopID+"/runs", nil, 202)
	r.name("loopRun", rtID(loopRun))

	// API key create and use.
	key := r.write("apikey-create", admin, "POST", "/api/api-keys", map[string]any{"name": "RT key", "scopes": []string{"read", "write"}}, 201)
	secret := rtString(key, "secret")
	r.apiKey = secret
	if k, ok := key["key"].(map[string]any); ok {
		r.name("apiKey", rtID(k))
	}
	r.name("apiKeyTop", rtID(key))
	status, _ := r.do(http.DefaultClient, secret, "GET", "/api/issue-records?limit=5", nil)
	r.log = append(r.log, fmt.Sprintf("apikey-use GET issue-records -> %d", status))
	if status != http.StatusOK {
		r.failed = append(r.failed, fmt.Sprintf("apikey-use GET issue-records status %d want 200", status))
	}
	status, _ = r.do(http.DefaultClient, secret, "POST", "/api/issue-records/"+rtID(issue)+"/comments", map[string]any{"body": "via api key"})
	r.log = append(r.log, fmt.Sprintf("apikey-use POST comment -> %d", status))
	if status != http.StatusCreated {
		r.failed = append(r.failed, fmt.Sprintf("apikey-use POST comment status %d want 201", status))
	}

	// OAuth application install and use of its token.
	app := r.write("oauth-create", admin, "POST", "/api/oauth-applications", map[string]any{"name": "RT agent", "scopes": []string{"read", "write", "app:assignable", "app:mentionable"}, "redirectUris": []string{"https://rt.example.test/callback"}}, 201)
	r.name("app", rtID(app))
	dev := r.write("oauth-install", admin, "POST", "/api/oauth-applications/"+rtID(app)+"/developer-token", map[string]any{"actor": "app", "scopes": []string{"read", "write", "app:assignable", "app:mentionable"}}, 200)
	r.name("appUser", rtString(dev, "subject_user_id"))
	if tok := rtString(dev, "access_token"); tok != "" {
		status, _ := r.do(http.DefaultClient, tok, "POST", "/api/issue-records/"+rtID(issue)+"/comments", map[string]any{"body": "from the app"})
		r.log = append(r.log, fmt.Sprintf("oauth-use POST comment -> %d", status))
		if status != http.StatusCreated {
			r.failed = append(r.failed, fmt.Sprintf("oauth-use POST comment status %d want 201", status))
		}
	} else {
		r.failed = append(r.failed, "oauth-install: no access token in the response")
	}
	r.write("oauth-update", admin, "PATCH", "/api/oauth-applications/"+rtID(app), map[string]any{"name": "RT agent renamed"}, 200)

	// Trash and restore.
	r.write("document-trash", admin, "DELETE", "/api/documents/"+rtID(doc2), nil, 204)
	boot = rtBootstrap(r)
	if trash, _ := boot["trash"].([]any); len(trash) > 0 {
		for i, entry := range trash {
			id := rtID(entry.(map[string]any))
			r.name(fmt.Sprintf("trash%d", i), id)
		}
		first := trash[0].(map[string]any)
		r.write("trash-restore", admin, "POST", "/api/trash/"+rtID(first)+"/restore", nil, 200)
	} else {
		r.failed = append(r.failed, "trash-restore: bootstrap lists no trash entry after a delete")
	}

	// Notifications: the app's comment notified the admin.
	status, raw := r.do(admin, "", "GET", "/api/notifications", nil)
	r.log = append(r.log, fmt.Sprintf("notifications-list -> %d", status))
	var list struct {
		Notifications []map[string]any `json:"notifications"`
		Items         []map[string]any `json:"items"`
	}
	var plain []map[string]any
	if json.Unmarshal(raw, &list) != nil {
		_ = json.Unmarshal(raw, &plain)
	}
	items := slices.Concat(list.Notifications, list.Items, plain)
	for i, n := range items {
		r.name(fmt.Sprintf("notification%d", i), rtID(n))
	}
	if len(items) > 0 {
		r.write("notification-read", admin, "PATCH", "/api/notifications/"+rtID(items[0]), map[string]any{"read": true}, 200)
	} else {
		r.failed = append(r.failed, "notification-read: no notification listed: "+rtClip(string(raw)))
	}
}

func (r *rtRun) writeList(label string, client *http.Client, method, path string, body any, want int) []map[string]any {
	r.t.Helper()
	status, raw := r.do(client, "", method, path, body)
	r.log = append(r.log, fmt.Sprintf("%s %s %s -> %d", label, method, r.norm(path), status))
	if status != want {
		r.failed = append(r.failed, fmt.Sprintf("%s: %s %s status %d want %d: %s", label, method, path, status, want, rtClip(string(raw))))
		return nil
	}
	var out []map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func rtBootstrap(r *rtRun) map[string]any {
	status, raw := r.do(r.st.admin, "", "GET", "/api/bootstrap", nil)
	out := map[string]any{}
	if status == 200 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

// rtReads is the GET set compared after the reopen. Responses are masked and
// keys sorted by json decoding.
func rtReads(r *rtRun) map[string]string {
	ids := map[string]string{}
	for id, label := range r.labels {
		ids[label] = id
	}
	paths := []string{
		"/api/bootstrap",
		"/api/issue-records?limit=50",
		"/api/issue-records/" + ids["issue"],
		"/api/issue-records/" + ids["issue"] + "/history",
		"/api/issue-records/" + ids["doomedIssue"],
		"/api/documents",
		"/api/documents/" + ids["document"],
		"/api/documents/" + ids["document2"],
		"/api/projects",
		"/api/labels",
		"/api/teams/" + ids["team"] + "/settings",
		"/api/teams/" + ids["team"] + "/states",
		"/api/teams/" + ids["team"] + "/labels",
		"/api/views",
		"/api/workflows",
		"/api/loops",
		"/api/loops/" + ids["loop"],
		"/api/loops/" + ids["loop"] + "/runs",
		"/api/api-keys",
		"/api/oauth-applications",
		"/api/application-installations",
		"/api/notifications",
		"/api/notifications/state",
	}
	out := map[string]string{}
	for _, path := range paths {
		clients := []*http.Client{r.st.admin}
		for _, client := range clients {
			status, raw := r.do(client, "", "GET", path, nil)
			body := rtCanonical(raw)
			out[r.norm(path)] = fmt.Sprintf("%d %s", status, r.norm(body))
		}
	}
	if r.member != nil {
		for _, path := range []string{"/api/bootstrap", "/api/notifications", "/api/issue-records?limit=50"} {
			status, raw := r.do(r.member, "", "GET", path, nil)
			out["member "+r.norm(path)] = fmt.Sprintf("%d %s", status, r.norm(rtCanonical(raw)))
		}
	}
	return out
}

// rtCanonical re-encodes JSON with sorted keys; the responses are maps, whose
// encoding sorts keys.
func rtCanonical(raw []byte) string {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return string(raw)
	}
	out, _ := json.Marshal(value)
	return string(out)
}

func rtDiffReads(a, b map[string]string, nameA, nameB string) []string {
	var out []string
	paths := map[string]bool{}
	for path := range a {
		paths[path] = true
	}
	for path := range b {
		paths[path] = true
	}
	names := make([]string, 0, len(paths))
	for path := range paths {
		names = append(names, path)
	}
	sort.Strings(names)
	for _, path := range names {
		if a[path] == b[path] {
			continue
		}
		left, right := rtSplit(a[path]), rtSplit(b[path])
		out = append(out, fmt.Sprintf("GET %s differs (status %s vs %s):", path, left[0], right[0]))
		var x, y any
		if json.Unmarshal([]byte(left[1]), &x) == nil && json.Unmarshal([]byte(right[1]), &y) == nil {
			diffs := []string{}
			rtJSONDiff("", x, y, nameA, nameB, &diffs)
			if len(diffs) > 12 {
				diffs = append(diffs[:12], fmt.Sprintf("... %d more", len(diffs)-12))
			}
			for _, d := range diffs {
				out = append(out, "    "+d)
			}
		} else {
			out = append(out, "    "+nameA+": "+rtClip(left[1]), "    "+nameB+": "+rtClip(right[1]))
		}
	}
	return out
}

func rtSplit(s string) [2]string {
	status, body, _ := strings.Cut(s, " ")
	return [2]string{status, body}
}

func rtJSONDiff(path string, a, b any, nameA, nameB string, out *[]string) {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			break
		}
		keys := map[string]bool{}
		for k := range x {
			keys[k] = true
		}
		for k := range y {
			keys[k] = true
		}
		names := []string{}
		for k := range keys {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			xv, xok := x[k]
			yv, yok := y[k]
			switch {
			case !xok:
				*out = append(*out, fmt.Sprintf("%s.%s only in %s: %s", path, k, nameB, rtClip(fmt.Sprint(yv))))
			case !yok:
				*out = append(*out, fmt.Sprintf("%s.%s only in %s: %s", path, k, nameA, rtClip(fmt.Sprint(xv))))
			default:
				rtJSONDiff(path+"."+k, xv, yv, nameA, nameB, out)
			}
		}
		return
	case []any:
		y, ok := b.([]any)
		if !ok {
			break
		}
		if len(x) != len(y) {
			*out = append(*out, fmt.Sprintf("%s length %s=%d %s=%d", path, nameA, len(x), nameB, len(y)))
			return
		}
		for i := range x {
			rtJSONDiff(fmt.Sprintf("%s[%d]", path, i), x[i], y[i], nameA, nameB, out)
		}
		return
	}
	if fmt.Sprint(a) != fmt.Sprint(b) {
		*out = append(*out, fmt.Sprintf("%s: %s=%s %s=%s", path, nameA, rtClip(fmt.Sprint(a)), nameB, rtClip(fmt.Sprint(b))))
	}
}

func TestWorkspaceRoundTripJournalGolden(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	config := metadataPrepareDatabase(t)
	config.FixtureProfile, config.FixturePassword = "test", "test-password"
	run := &rtRun{t: t, st: rtOpenDatabase(t, config, nil), labels: map[string]string{}}
	ctx := t.Context()
	workspaceID, err := run.st.repo.WorkspaceIDForKey(ctx, rtWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := run.st.repo.RecordJournalHead(ctx, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	rtWrites(run)
	if len(run.failed) > 0 {
		t.Fatalf("fixture writes failed:\n%s", strings.Join(run.failed, "\n"))
	}
	ids := map[string]string{}
	for id, label := range run.labels {
		ids[label] = id
	}
	assertRead := func(path string, client *http.Client, token string, want int, fragments ...string) {
		t.Helper()
		status, raw := run.do(client, token, http.MethodGet, path, nil)
		if status != want {
			t.Fatalf("GET %s = %d, want %d", run.norm(path), status, want)
		}
		for _, fragment := range fragments {
			if !strings.Contains(string(raw), fragment) {
				t.Errorf("GET %s lost %q", run.norm(path), fragment)
			}
		}
	}
	if run.apiKey == "" || ids["apiKey"] == "" {
		t.Fatal("API key fixture did not return its credentials")
	}
	assertRead("/api/issue-records?limit=5", http.DefaultClient, run.apiKey, http.StatusOK)
	beforeRevoke, err := run.st.repo.AuthzEpoch(ctx, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	run.write("apikey-revoke", run.st.admin, http.MethodDelete, "/api/api-keys/"+ids["apiKey"], nil, http.StatusNoContent)
	if len(run.failed) != 0 {
		t.Fatal("API key revocation failed")
	}
	epoch, err := run.st.repo.AuthzEpoch(ctx, workspaceID)
	if err != nil || epoch == beforeRevoke {
		t.Fatalf("revocation did not advance the authorization epoch: %q (%v)", epoch, err)
	}
	checkViews := func() {
		t.Helper()
		assertRead("/api/issue-records/"+ids["issue"], run.st.admin, "", 200, `"title":"RT issue edited"`, `"priority":2`)
		assertRead("/api/issue-records/"+ids["doomedIssue"], run.st.admin, "", 404)
		assertRead("/api/documents/"+ids["document"], run.st.admin, "", 200, `"title":"RT document v2"`)
		assertRead("/api/documents/"+ids["document2"], run.st.admin, "", 200, `"title":"RT trashed document"`)
		assertRead("/api/projects", run.st.admin, "", 200, "RT project renamed")
		assertRead("/api/labels", run.st.admin, "", 200, "RT label renamed")
		assertRead("/api/issue-records?limit=5", http.DefaultClient, run.apiKey, http.StatusUnauthorized)
	}
	checkViews()
	// Project progress follows the issue writes in durable jobs. Run them as
	// a serving worker does, so the reopened database has nothing to rebuild.
	drainPostCommitJobs(t, run.st.svc)
	warm := rtReads(run)
	status, body := run.do(run.st.admin, "", http.MethodGet, "/api/sync/changes?after="+url.QueryEscape(initial), nil)
	var page syncV2ChangesResponse
	if err := json.Unmarshal(body, &page); err != nil || status != http.StatusOK || page.ResyncRequired || len(page.Transactions) == 0 {
		t.Fatalf("committed writes did not replay from the initial cursor (status %d, decode %v)", status, err)
	}
	var previous int64
	for _, change := range page.Transactions {
		seq, err := strconv.ParseInt(change.Seq, 10, 64)
		if err != nil || seq <= previous {
			t.Fatalf("journal cursor %q followed %d", change.Seq, previous)
		}
		previous = seq
	}
	head, err := run.st.repo.RecordJournalHead(ctx, workspaceID)
	if err != nil || head == initial {
		t.Fatalf("journal head = %q, initial %q, %v", head, initial, err)
	}
	run.st.close()
	run.st = rtOpenDatabase(t, config, run.st.admin)
	defer run.st.close()
	checkViews()
	if got, err := run.st.repo.RecordJournalHead(ctx, workspaceID); err != nil || got != head {
		t.Fatalf("journal head changed across reopen: %q to %q (%v)", head, got, err)
	}
	if got, err := run.st.repo.AuthzEpoch(ctx, workspaceID); err != nil || got != epoch {
		t.Fatalf("authorization epoch changed across reopen: %q to %q (%v)", epoch, got, err)
	}
	if diff := rtDiffReads(warm, rtReads(run), "warm", "reopened"); len(diff) > 0 {
		t.Errorf("GET outcomes changed across reopen:\n%s", strings.Join(diff, "\n"))
	}

	db := rtSQL(t, config)
	defer db.Close()
	query := `SELECT data FROM issue_records WHERE id=?`
	if config.Driver == "postgres" {
		query = `SELECT data FROM issue_records WHERE id=$1`
	}
	var raw []byte
	var issue domain.Issue
	if err := db.QueryRowContext(ctx, query, ids["issue"]).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &issue); err != nil || issue.Title != "RT issue edited" ||
		issue.Project == nil || issue.Project.ID != ids["project"] || issue.Assignee == nil || issue.Assignee.ID != ids["memberUser"] {
		t.Fatalf("persisted issue fields were lost on reopen: %v", err)
	}
}

// A server can stop before the worker stores a project's progress history.
// The next start may write it once. Later starts and the late job must find
// nothing left to write.
func TestPendingProjectProgressIsStoredOnceAcrossRestarts(t *testing.T) {
	config := metadataPrepareDatabase(t)
	config.FixtureProfile, config.FixturePassword = "test", "test-password"
	run := &rtRun{t: t, st: rtOpenDatabase(t, config, nil), labels: map[string]string{}}
	defer func() { run.st.close() }()
	request := func(method, path string, body any, want int, result any) {
		t.Helper()
		status, raw := run.do(run.st.admin, "", method, path, body)
		if status != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, status, want, raw)
		}
		if err := json.Unmarshal(raw, result); err != nil {
			t.Fatal(err)
		}
	}
	var boot domain.Bootstrap
	request(http.MethodGet, "/api/bootstrap", nil, http.StatusOK, &boot)
	if len(boot.Teams) == 0 {
		t.Fatal("team fixture missing")
	}
	var project domain.Project
	request(http.MethodPost, "/api/projects", map[string]any{"name": "Pending progress", "teamIds": []string{boot.Teams[0].ID}}, http.StatusCreated, &project)
	drainPostCommitJobs(t, run.st.svc)
	var issue domain.Issue
	request(http.MethodPost, "/api/issue-records", map[string]any{"title": "Pending", "teamId": boot.Teams[0].ID, "projectId": project.ID}, http.StatusCreated, &issue)
	head := func() int64 {
		t.Helper()
		raw, err := run.st.repo.RecordJournalHead(t.Context(), boot.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	reopen := func() {
		t.Helper()
		run.st.close()
		run.st = rtOpenDatabase(t, config, run.st.admin)
	}
	stopped := head()
	reopen()
	started := head()
	if started > stopped+1 {
		t.Fatalf("the first start wrote %d changes for one pending project", started-stopped)
	}
	reopen()
	if got := head(); got != started {
		t.Fatalf("the second start moved the journal from %d to %d", started, got)
	}
	drainPostCommitJobs(t, run.st.svc)
	settled := head()
	if settled > stopped+1 {
		t.Fatalf("startup and the late job wrote %d changes for one pending project", settled-stopped)
	}
	reopen()
	if got := head(); got != settled {
		t.Fatalf("a start after the job moved the journal from %d to %d", settled, got)
	}
}

func TestStartupRepairsCatalogBeforeServingLateWrites(t *testing.T) {
	config := metadataPrepareDatabase(t)
	config.FixtureProfile, config.FixturePassword = "test", "test-password"
	run := &rtRun{t: t, st: rtOpenDatabase(t, config, nil), labels: map[string]string{}}
	var boot domain.Bootstrap
	status, raw := run.do(run.st.admin, "", http.MethodGet, "/api/bootstrap", nil)
	if err := json.Unmarshal(raw, &boot); status != http.StatusOK || err != nil || len(boot.Teams) == 0 {
		t.Fatalf("late writes fixture has no team: HTTP %d, %v", status, err)
	}
	label := rtID(run.write("late-label", run.st.admin, http.MethodPost, "/api/labels", map[string]any{"name": "Late label", "color": "#000000"}, http.StatusCreated))
	issue := rtID(run.write("late-issue", run.st.admin, http.MethodPost, "/api/issue-records", map[string]any{"title": "Late issue", "teamId": boot.Teams[0].ID, "labelIds": []string{label}}, http.StatusCreated))
	if label == "" || issue == "" || len(run.failed) > 0 {
		t.Fatalf("late writes failed: %v", run.failed)
	}
	check := func() {
		t.Helper()
		for path, text := range map[string]string{
			"/api/bootstrap":              label,
			"/api/labels":                 `"name":"Late label"`,
			"/api/issue-records/" + issue: `"title":"Late issue"`,
			"/api/issue-records?limit=50": issue,
		} {
			status, raw := run.do(run.st.admin, "", http.MethodGet, path, nil)
			if status != http.StatusOK || !bytes.Contains(raw, []byte(text)) {
				t.Errorf("late write missing from %s (HTTP %d)", path, status)
			}
		}
	}
	check()
	run.st.close()
	seedStartupRepair(t, config)
	run.st = rtOpenDatabase(t, config, run.st.admin)
	defer run.st.close()
	check()
	if status, err := run.st.repo.MetadataCatalogStatus(t.Context(), rtWorkspace, "labels"); err != nil || !status.Complete {
		t.Fatalf("startup left the label catalog incomplete: %v", err)
	}
}
