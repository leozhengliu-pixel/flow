package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/store"
)

func metadataUpgradeServer(t *testing.T, repo *store.SQLiteStore) *server {
	t.Helper()
	s := &server{store: repo, uploadPath: t.TempDir()}
	s.socketAccessSweepStarted.Store(true)
	s.workflowSchedulerStarted.Store(true)
	s.deliverySchedulerStarted.Store(true)
	s.loopReconcilerStarted.Store(true)
	s.agentRunReconcilerStarted.Store(true)
	s.agentLiveSweepStarted.Store(true)
	s.coordinationStarted.Store(true)
	return s
}

// seedStartupRepair leaves the canonical rows intact and reproduces a dump
// made without journal authority or completed catalog checkpoints.
func seedStartupRepair(t *testing.T, config store.DatabaseConfig) {
	t.Helper()
	db := rtSQL(t, config)
	defer db.Close()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`UPDATE record_journal_mode SET enabled=0 WHERE id=1`,
		`UPDATE metadata_catalog_collections SET last_record_key='',started=0,phase=0,omissions=0,digest='',revision=''`,
	} {
		if _, err := tx.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestStartupUpgradePreservesWorkspaceOutcomes(t *testing.T) {
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("s", 32))))
	config := metadataPrepareDatabase(t)
	config.FixtureProfile, config.FixturePassword = "test", "test-password"
	old, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if old != nil {
			_ = old.Close()
		}
	}()
	if !old.BoundedMetadataEnabled() || !old.RecordJournalReady() {
		t.Fatal("fixture startup did not admit the workspace")
	}
	_, token, err := old.Login(t.Context(), "admin@example.test", config.FixturePassword)
	if err != nil {
		t.Fatal(err)
	}
	fixture := old.Bootstrap()
	sweep := &routeSweepSweep{workspace: fixture.Workspace.URLKey}
	owner := &routeSweepPrincipal{name: "owner", token: token}
	handler := func(repo *store.SQLiteStore) http.Handler {
		return newHandler(metadataUpgradeServer(t, repo))
	}
	before := handler(old)
	call := func(h http.Handler, method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w, timeout := sweep.call(h, method, path, body, owner, false)
		if timeout || w.Code != want {
			t.Fatalf("%s %s returned %d, want %d (timed out=%t)", method, path, w.Code, want, timeout)
		}
		return w
	}
	create := func(path string, body map[string]any) string {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := call(before, http.MethodPost, path, string(raw), http.StatusCreated)
		var value struct{ ID string }
		if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil || value.ID == "" {
			t.Fatal("upgrade fixture response has no record ID")
		}
		return value.ID
	}
	team := fixture.Teams[0].ID
	project := create("/api/projects", map[string]any{"name": "Existing project", "description": "Project body \u65e7", "teamIds": []string{team}})
	issue := create("/api/issue-records", map[string]any{"title": "Before upgrade", "description": "Existing issue", "teamId": team, "projectId": project})
	document := create("/api/documents", map[string]any{"title": "Existing document", "content": "Document body", "projectId": project})
	create("/api/issue-records/"+issue+"/comments", map[string]any{"body": "Existing issue comment"})
	create("/api/projects/"+project+"/comments", map[string]any{"body": "Existing project comment"})
	create("/api/documents/"+document+"/comments", map[string]any{"body": "Existing document comment"})
	call(before, http.MethodPut, "/api/documents/"+document+"/permissions", `{"permissions":[{"subjectType":"workspace","role":"editor"}]}`, http.StatusOK)
	call(before, http.MethodPatch, "/api/account/settings", `{"homeView":"inbox"}`, http.StatusOK)
	call(before, http.MethodPatch, "/api/notification-preferences", `{"emailFormat":"immediate"}`, http.StatusOK)
	// Record the outcomes of the original API fixture on a current snapshot.
	if err := old.ReloadWorkspace(t.Context(), sweep.workspace); err != nil {
		t.Fatal(err)
	}
	paths := []string{
		"/api/bootstrap", "/api/issue-records/bootstrap", "/api/account/settings", "/api/notification-preferences", "/api/notifications",
		"/api/issue-records", "/api/issue-records?limit=1&includeTotal=true",
		"/api/issues?q=Before+upgrade&limit=1", "/api/issues?filter=" + url.QueryEscape(`{"field":"title","operator":"contains","value":"Before upgrade"}`),
		"/api/issue-records/" + issue, "/api/issue-records/" + issue + "/history", "/api/comments?issueId=" + issue,
		"/api/projects", "/api/projects?includeTotal=true&q=Existing",
		"/api/projects/" + project, "/api/projects/" + project + "/history", "/api/comments?projectId=" + project,
		"/api/documents", "/api/documents/" + document, "/api/documents/" + document + "/permissions", "/api/documents/" + document + "/comments",
		"/api/teams/" + team + "/resources", "/api/reviews",
	}
	read := func(h http.Handler, index int, path string) routeSweepOutcome {
		t.Helper()
		started := time.Now()
		w, timedOut := sweep.call(h, http.MethodGet, path, "", owner, false)
		if timedOut || w.Code != http.StatusOK {
			t.Fatalf("upgrade read %d returned %d (timed out=%t)", index, w.Code, timedOut)
		}
		body := w.Body.Bytes()
		if !json.Valid(body) {
			t.Fatal("upgrade read did not return JSON")
		}
		return routeSweepOutcome{
			Status: w.Code,
			Body:   routeSweepNormalize(canonicalJSON(body), started),
			Header: map[string]string{"Content-Type": w.Header().Get("Content-Type")},
		}
	}
	want := make([]routeSweepOutcome, len(paths))
	for i, path := range paths {
		want[i] = read(before, i, path)
		switch path {
		case "/api/account/settings":
			if !strings.Contains(want[i].Body, `"homeView":"inbox"`) {
				t.Fatal("account setting did not survive reload")
			}
		case "/api/notification-preferences":
			if !strings.Contains(want[i].Body, `"emailFormat":"immediate"`) {
				t.Fatal("notification preference did not survive reload")
			}
		default:
			if strings.Contains(path, "/comments") && !strings.Contains(want[i].Body, "Existing ") {
				t.Fatalf("comments read %q lost its body", path)
			}
			if strings.HasSuffix(path, "/permissions") && !strings.Contains(want[i].Body, `"role":"editor"`) {
				t.Fatalf("permissions read %q lost its grant", path)
			}
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	old = nil
	seedStartupRepair(t, config)

	// The first replica prepares the original database when enabled. The
	// second must reuse completed checkpoints while admitting its own state.
	type opened struct {
		repo *store.SQLiteStore
		err  error
	}
	results := make(chan opened, 2)
	for range 2 {
		go func() {
			repo, err := store.OpenDatabase(config)
			results <- opened{repo, err}
		}()
	}
	var replicas []*store.SQLiteStore
	t.Cleanup(func() {
		for _, repo := range replicas {
			_ = repo.Close()
		}
	})
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Errorf("open with defaults: %v", result.err)
			continue
		}
		replicas = append(replicas, result.repo)
	}
	if t.Failed() {
		t.FailNow()
	}
	syncAfter := ""
	for _, repo := range replicas {
		if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
			t.Fatal("startup chose the wrong metadata or journal mode")
		}
		catalogs, err := repo.MetadataCatalogCompleteness(t.Context())
		if err != nil || len(catalogs) == 0 {
			t.Fatalf("catalog incomplete after startup: %v", err)
		}
		for _, catalog := range catalogs {
			if catalog.Incomplete != 0 {
				t.Errorf("catalog has %d incomplete collections after startup", catalog.Incomplete)
			}
		}
		after := handler(repo)
		for i, path := range paths {
			got := read(after, i, path)
			if kind, _, _ := routeSweepDifferences(want[i], got); kind != "" {
				// Paths contain record IDs. Report the stable fixture ordinal.
				t.Errorf("read %d changed %s after repair", i, kind)
			}
		}
		manifestPage := call(after, http.MethodGet, "/api/sync/manifest", "", http.StatusOK)
		var manifest syncManifestResponse
		if err := json.Unmarshal(manifestPage.Body.Bytes(), &manifest); err != nil || manifest.Schema != 2 ||
			manifest.WorkspaceID != fixture.Workspace.ID || manifest.ViewerID != fixture.Viewer.ID || manifest.Head == "" {
			t.Fatal("upgraded workspace did not provide its Sync V2 manifest")
		}
		syncPage := call(after, http.MethodGet, "/api/sync/changes?after=0", "", http.StatusOK)
		var syncResult syncV2ChangesResponse
		if err := json.Unmarshal(syncPage.Body.Bytes(), &syncResult); err != nil || syncResult.Head == "" {
			t.Fatalf("upgraded Sync V2 read has no head: %s", syncPage.Body)
		}
		if syncAfter == "" {
			syncAfter = syncResult.Head
		} else if syncResult.Head != syncAfter {
			t.Fatalf("replicas disagree about repaired head: %q and %q", syncAfter, syncResult.Head)
		}
	}

	// The surviving data is writable through the same APIs and a second
	// replica can load the canonical results without another preparation.
	writer, reader := replicas[0], replicas[1]
	write := handler(writer)
	edits := []struct {
		path, field, value string
	}{
		{"/api/issue-records/" + issue, "title", "Issue after upgrade"},
		{"/api/projects/" + project, "name", "Project after upgrade"},
		{"/api/documents/" + document, "title", "Document after upgrade"},
	}
	for _, edit := range edits {
		raw, err := json.Marshal(map[string]string{edit.field: edit.value})
		if err != nil {
			t.Fatal(err)
		}
		call(write, http.MethodPatch, edit.path, string(raw), http.StatusOK)
	}
	syncPage := call(write, http.MethodGet, "/api/sync/changes?after="+url.QueryEscape(syncAfter), "", http.StatusOK)
	var syncResult syncV2ChangesResponse
	if err := json.Unmarshal(syncPage.Body.Bytes(), &syncResult); err != nil || syncResult.Head == "" || len(syncResult.Transactions) == 0 {
		t.Fatalf("Sync V2 did not return upgraded writes: %s", syncPage.Body)
	}
	expectedSyncKeys := map[syncV2Key]bool{
		{Kind: "projects", ID: project}:   false,
		{Kind: "documents", ID: document}: false,
	}
	issueSyncSeen := false
	last, err := strconv.ParseInt(syncAfter, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	for _, transaction := range syncResult.Transactions {
		seq, err := strconv.ParseInt(transaction.Seq, 10, 64)
		if err != nil || seq <= last {
			t.Fatalf("replayed cursor %q after %d", transaction.Seq, last)
		}
		last = seq
		for _, upsert := range transaction.Upserts {
			if _, ok := expectedSyncKeys[upsert.Key]; ok {
				expectedSyncKeys[upsert.Key] = true
			}
			if upsert.Key == (syncV2Key{Kind: "issues", ID: issue}) {
				issueSyncSeen = true
			}
		}
		for _, invalidation := range transaction.Invalidations {
			if invalidation == "issues" {
				issueSyncSeen = true
			}
		}
	}
	if !issueSyncSeen {
		t.Errorf("Sync V2 omitted upgraded issue %s", issue)
	}
	for key, seen := range expectedSyncKeys {
		if !seen {
			t.Errorf("Sync V2 omitted upgraded %s/%s", key.Kind, key.ID)
		}
	}
	if err := reader.ReloadWorkspace(t.Context(), sweep.workspace); err != nil {
		t.Fatal("second replica could not load the updated workspace")
	}
	peer := handler(reader)
	for index, edit := range edits {
		want, got := read(write, index, edit.path), read(peer, index, edit.path)
		var body map[string]any
		if err := json.Unmarshal([]byte(got.Body), &body); err != nil || body[edit.field] != edit.value {
			t.Errorf("upgraded write %d was not visible to the second replica", index)
		}
		if kind, _, _ := routeSweepDifferences(want, got); kind != "" {
			t.Errorf("upgraded read %d changed %s across replicas", index, kind)
		}
	}

	for _, repo := range replicas {
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}
	}
	replicas = nil
	reopened, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if head, err := reopened.RecordJournalHead(t.Context(), fixture.Workspace.ID); err != nil || head != syncResult.Head {
		t.Fatalf("head after restart = %q, want %q (%v)", head, syncResult.Head, err)
	}
	restarted := handler(reopened)
	for index, edit := range edits {
		var body map[string]any
		got := read(restarted, index, edit.path)
		if err := json.Unmarshal([]byte(got.Body), &body); err != nil || body[edit.field] != edit.value {
			t.Errorf("restarted store lost edit %d", index)
		}
	}
}
