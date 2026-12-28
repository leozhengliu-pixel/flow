package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The previous projection, including the point read before each encoding.
func individualIssueRecords(ctx context.Context, repo *store.SQLiteStore, ws string, issues []domain.Issue) ([]store.MetadataRecord, error) {
	items := make([]store.MetadataRecord, 0, len(issues))
	for _, issue := range issues {
		key := store.RecordKey{Kind: "issues", ID: issue.ID}
		version, deleted, err := repo.RecordVersion(ctx, ws, key)
		if err != nil {
			return nil, err
		}
		if deleted {
			return nil, store.ErrMetadataCursor
		}
		if version == "" {
			version = "0"
		}
		issue.Permissions, issue.Attachments = nil, nil
		issue.ShareToken, issue.SuggestionsInputSketch = "", ""
		raw, err := json.Marshal(struct {
			domain.Issue
			Description string `json:"description,omitempty"`
		}{Issue: issue})
		if err != nil {
			return nil, err
		}
		items = append(items, store.MetadataRecord{Key: key, Version: version, Data: raw})
	}
	return items, nil
}

func (f referenceFixture) versionSQL(t *testing.T, q string, args ...any) {
	t.Helper()
	result, err := f.db.Exec(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("expected one fixture row, got %d: %v", n, err)
	}
}

type referenceSyncState struct {
	Issues, Versions, History, CollectionCounts, ScopeCounts, Events [][]any
}

func (f referenceFixture) syncState(t *testing.T) referenceSyncState {
	t.Helper()
	reader := &scaleTriageWriterFixture{reader: &scaleDatabase{config: store.DatabaseConfig{Driver: f.db.driver}, reader: f.db.DB}}
	ws := f.data.Workspace
	return referenceSyncState{
		Issues:           reader.rows(t, "SELECT id,version,data FROM issue_records WHERE workspace_key=? ORDER BY id", ws.URLKey),
		Versions:         reader.rows(t, "SELECT record_key,version,deleted FROM record_versions WHERE workspace_key=? AND field='issues' ORDER BY record_key", ws.URLKey),
		History:          reader.rows(t, "SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' ORDER BY resource_id", ws.URLKey),
		CollectionCounts: reader.rows(t, "SELECT total FROM issue_collection_counts WHERE workspace_key=?", ws.URLKey),
		ScopeCounts:      reader.rows(t, "SELECT scope_type,scope_id,state_id,state_type,priority,archived,total FROM issue_scope_counts WHERE workspace_key=? ORDER BY scope_type,scope_id,state_id,state_type,priority,archived", ws.URLKey),
		Events:           reader.rows(t, "SELECT id,event_type,aggregate_id,payload FROM domain_events WHERE workspace_id=? ORDER BY id", ws.ID),
	}
}

func (f referenceFixture) originalPage(t *testing.T, n int) store.RecordPage {
	t.Helper()
	p := policyDifferentialFixture{scalePlatformFixture: f.scalePlatformFixture}
	r := p.literalRequest(f.viewer, nil, nil)
	r.Method, r.URL.Path = "GET", "/api/sync/records"
	r, closeReads := beginRequestResourceReads(r)
	defer closeReads()
	a, err := f.service.resolveSyncAccess(r)
	if err != nil {
		t.Fatal(err)
	}
	page, err := f.service.readLocalStoreIssues(r, a, store.IssueRecordQuery{Limit: n, Sort: "createdAt", Direction: "asc"})
	if err != nil {
		t.Fatal(err)
	}
	items, err := individualIssueRecords(r.Context(), f.repository, f.data.Workspace.URLKey, page.Items)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.validateLocalStoreIssueRead(r, a); err != nil {
		t.Fatal(err)
	}
	return store.RecordPage{Items: items, Next: page.NextCursor, HasMore: page.HasMore, Revision: localStoreIssueRevision(a), AuthzEpoch: a.AuthzEpoch}
}

func (f referenceFixture) serveSync(t *testing.T, r *http.Request, want int) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	if w.Code != want || want != 200 && strings.Contains(w.Body.String(), `"items"`) {
		t.Fatalf("%s got HTTP %d, want %d without partial results", r.URL.Path, w.Code, want)
	}
	return w
}

func TestLocalStoreIssueVersionsDifferential(t *testing.T) {
	f := seedReferenceLists(t, 12, 2, 4)
	ws := f.data.Workspace.URLKey
	const page = "/api/sync/records?kind=issues&limit=5"
	key := func(i int) store.RecordKey { return store.RecordKey{Kind: "issues", ID: referenceIssue(i)} }
	keys := []store.RecordKey{key(4), key(0), key(2), key(0), key(99)}
	batch := func() *http.Request {
		return f.request(t, "POST", "/api/sync/batch", map[string]any{"keys": keys, "projection": "summary"})
	}
	const row = " WHERE workspace_key=? AND field='issues' AND record_key=?"
	f.versionSQL(t, "DELETE FROM record_versions"+row, ws, referenceIssue(2))
	f.versionSQL(t, "UPDATE record_versions SET version=version+11"+row, ws, referenceIssue(4))
	before := f.syncState(t)
	old := f.originalPage(t, 5)
	w := f.serveSync(t, f.request(t, "GET", page, nil), 200)
	var got store.RecordPage
	if json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got.Items) != 5 || !reflect.DeepEqual(old, got) || got.Items[2].Version != "0" || got.Items[4].Version == got.Items[0].Version {
		t.Fatal("page differs from individual versions")
	}
	want := store.RecordBatch{AuthzEpoch: old.AuthzEpoch, Items: []store.MetadataRecord{old.Items[4], old.Items[0], old.Items[2], old.Items[0], {Key: key(99), Missing: true}}}
	var result store.RecordBatch
	w = f.serveSync(t, batch(), 200)
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || !reflect.DeepEqual(want, result) {
		t.Fatal("ordered batch differs from individual versions")
	}
	for _, r := range []*http.Request{f.request(t, "GET", page, nil), batch()} {
		q := r.URL.Query()
		q.Set("authzEpoch", "stale")
		r.URL.RawQuery = q.Encode()
		f.serveSync(t, r, 403)
	}
	if !reflect.DeepEqual(before, f.syncState(t)) {
		t.Fatal("read changed issue state")
	}
	issues := []domain.Issue{{ID: referenceIssue(0)}, {ID: referenceIssue(4)}}
	checkError := func(want error) {
		t.Helper()
		before := f.syncState(t)
		previous, err := individualIssueRecords(t.Context(), f.repository, ws, issues)
		got, now := f.service.localStoreIssueRecords(t.Context(), ws, issues)
		if !errors.Is(err, want) || !errors.Is(now, want) || got != nil || previous != nil {
			t.Fatalf("expected %v, previous=%v current=%v", want, err, now)
		}
		status := httptest.NewRecorder()
		writeSyncError(status, err)
		f.serveSync(t, f.request(t, "GET", page, nil), status.Code)
		f.serveSync(t, batch(), status.Code)
		if !reflect.DeepEqual(before, f.syncState(t)) {
			t.Fatal("refused read changed issue state")
		}
	}
	f.versionSQL(t, "UPDATE record_versions SET deleted=1"+row, ws, referenceIssue(4))
	checkError(store.ErrMetadataCursor)
	f.versionSQL(t, "UPDATE record_versions SET deleted=0"+row, ws, referenceIssue(4))
	f.versionSQL(t, "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", ws)
	defer f.versionSQL(t, "DELETE FROM record_journal_coverage WHERE workspace_key=?", ws)
	checkError(store.ErrRecordJournalCoverage)
	empty, err := f.service.localStoreIssueRecords(t.Context(), ws, nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty page: %v", err)
	}
}

func TestLocalStoreIssueVersionRetry(t *testing.T) {
	f := seedReferenceLists(t, 101, 2, 4)
	ws := f.data.Workspace.URLKey
	original := f.originalPage(t, 100)
	r := f.request(t, "GET", "/api/sync/records?kind=issues&limit=100&maxBytes=8192", nil)
	// Use the live handler without an outer peer snapshot, so the second
	// attempt can see the new version while the issue ordering stays fixed.
	p := policyDifferentialFixture{scalePlatformFixture: f.scalePlatformFixture}
	r = r.WithContext(p.literalRequest(f.viewer, nil, nil).Context())
	var coverage int
	var widths []int
	ctx := store.WithSQLStatementArgsObserverForTesting(r.Context(), func(q string, args []any) {
		switch referenceSQLGroup(q) {
		case "coverage":
			coverage++
			if coverage == 2 {
				f.versionSQL(t, "UPDATE record_versions SET version=version+7 WHERE workspace_key=? AND field='issues' AND record_key=?", ws, referenceIssue(0))
			}
		case "versions":
			width := 0
			for _, arg := range args {
				if id, ok := arg.(string); ok && strings.HasPrefix(id, "reference-") {
					width++
				}
			}
			widths = append(widths, width)
		}
	})
	w := httptest.NewRecorder()
	f.service.syncRecords(w, r.WithContext(ctx))
	var page store.RecordPage
	if w.Code != 200 || w.Body.Len() > 8192 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) == 0 || len(page.Items) >= 100 || !page.HasMore || page.Next == "" {
		t.Fatalf("shrunken page HTTP %d items=%d", w.Code, len(page.Items))
	}
	var expected []int
	for n := 100; n >= len(page.Items); n /= 2 {
		expected = append(expected, n)
	}
	if len(expected) < 2 || coverage != len(expected) || !slices.Equal(widths, expected) {
		t.Fatalf("coverage=%d version query widths=%v want %v", coverage, widths, expected)
	}
	if page.Items[0].Version == original.Items[0].Version || !reflect.DeepEqual(page, f.originalPage(t, len(page.Items))) {
		t.Fatal("retry did not match fresh point reads")
	}
	next := f.request(t, "GET", fmt.Sprintf("/api/sync/records?kind=issues&limit=%d", len(page.Items)), nil)
	q := next.URL.Query()
	q.Set("cursor", page.Next)
	q.Set("revision", page.Revision)
	next.URL.RawQuery = q.Encode()
	w = f.serveSync(t, next, 200)
	var continued store.RecordPage
	if json.Unmarshal(w.Body.Bytes(), &continued) != nil || !reflect.DeepEqual(continued.Items, original.Items[len(page.Items):2*len(page.Items)]) {
		t.Fatal("continuation changed the page boundary")
	}
}

func TestLocalStoreIssueVersionRaces(t *testing.T) {
	f := seedReferenceLists(t, 12, 2, 4)
	ws := f.data.Workspace
	p := policyDifferentialFixture{scalePlatformFixture: f.scalePlatformFixture}
	race := func(r *http.Request, change func()) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		ran := false
		ctx := store.WithSQLStatementObserver(p.literalRequest(f.viewer, nil, nil).Context(), func(q string) {
			if !ran && referenceSQLGroup(q) == "versions" {
				ran = true
				change()
			}
		})
		if r.Method == "GET" {
			f.service.syncRecords(w, r.WithContext(ctx))
		} else {
			f.service.syncBatch(w, r.WithContext(ctx))
		}
		if !ran {
			t.Fatalf("did not reach version read: HTTP %d", w.Code)
		}
		return w
	}
	old := f.originalPage(t, 5)
	r := f.request(t, "GET", "/api/sync/records?kind=issues&limit=5&onStale=reset", nil)
	q := r.URL.Query()
	q.Set("revision", old.Revision)
	r.URL.RawQuery = q.Encode()
	w := race(r, func() {
		authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/issue-records/"+old.Items[3].Key.ID, nil, ws.URLKey, http.StatusNoContent)
	})
	var reset map[string]any
	_, deleted, err := f.repository.RecordVersion(t.Context(), ws.URLKey, old.Items[3].Key)
	if err != nil || !deleted || w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reset) != nil || len(reset) != 1 || reset["resyncRequired"] != true {
		t.Fatalf("tombstone reset HTTP %d deleted=%t err=%v", w.Code, deleted, err)
	}
	keys := []store.RecordKey{old.Items[1].Key, old.Items[0].Key}
	r = f.request(t, "POST", "/api/sync/batch", map[string]any{"keys": keys, "projection": "summary"})
	w = race(r, func() {
		if err := f.repository.SetTeamMembership(t.Context(), ws.ID, f.data.Teams[0].ID, f.viewer.ID, "member", false); err != nil {
			t.Fatal(err)
		}
	})
	if w.Code != 403 && w.Code != 503 || strings.Contains(w.Body.String(), `"items"`) {
		t.Fatalf("stale batch HTTP %d", w.Code)
	}
}
