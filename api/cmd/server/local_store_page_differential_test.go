package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestLocalStorePageDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	enableLocalStoreShadowTest(t)
	p := newSyncChangesPair(t)
	ws, team := p.data.Workspace.URLKey, p.data.Teams[0]
	client, guest := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader-")+"@example.test", "guest", team.ID)
	db := replayLimitDB(t, &scaleDatabase{config: p.config})
	t.Cleanup(func() { db.Close() })
	f := referenceFixture{scalePlatformFixture: p.scalePlatformFixture, db: db, viewer: guest}
	f.admin = client
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer))
	if err := p.repository.MutateWorkspace(ctx, ws, "test.issue_page", "", nil, func(d *domain.Bootstrap) error {
		index := slices.IndexFunc(d.Teams, func(v domain.Team) bool { return v.ID == p.private })
		if index < 0 {
			return errors.New("private team missing")
		}
		for i := range 104 {
			owner := team
			if i == 103 {
				owner = d.Teams[index]
			}
			at := time.Unix(1700000000+int64(i), 0).UTC()
			d.Issues = append(d.Issues, domain.Issue{
				ID: referenceIssue(i), Title: referenceIssue(i), Identifier: fmt.Sprintf("%s-%d", owner.Key, i+1),
				Team: owner, State: d.States[0], Creator: d.Viewer, Version: 1, Number: i + 1, CreatedAt: at, UpdatedAt: at,
				Description: "Full body", ShareToken: "detail-only-" + referenceIssue(i), SuggestionsInputSketch: "private sketch",
			})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if report, err := p.repository.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !p.repository.BoundedMetadataEnabled() || !p.repository.RecordJournalReady() {
		t.Fatalf("metadata not ready: %v", err)
	}
	if err := p.repository.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	authRequest[any](t, p.admin, "DELETE", p.host.URL+"/api/issue-records/"+referenceIssue(101), nil, ws, 204)
	moved := authRequest[domain.Issue](t, p.admin, "PATCH", p.host.URL+"/api/issues/"+referenceIssue(102), map[string]string{"teamId": p.private}, ws, 200)
	if moved.Team.ID != p.private {
		t.Fatal("expected an issue in the private team")
	}
	key := func(i int) store.RecordKey { return store.RecordKey{Kind: "issues", ID: referenceIssue(i)} }
	keys := []store.RecordKey{key(4), key(103), key(102), key(101), key(0), key(4)}
	get := func() *http.Request { return f.request(t, "GET", "/api/sync/records?kind=issues&limit=100", nil) }
	post := func() *http.Request {
		return f.request(t, "POST", "/api/sync/batch", map[string]any{"projection": "summary", "keys": keys})
	}
	const row = " WHERE workspace_key=? AND field='issues' AND record_key=?"
	f.versionSQL(t, "DELETE FROM record_versions"+row, ws, referenceIssue(0))
	before := f.syncState(t)
	old := f.originalPage(t, 100)
	if len(old.Items) != 100 || !old.HasMore || old.Items[0].Version != "0" || old.Items[4].Version == "0" {
		t.Fatal("unexpected individual page")
	}
	next := get()
	query := next.URL.Query()
	query.Set("cursor", old.Next)
	query.Set("revision", old.Revision)
	next.URL.RawQuery = query.Encode()
	tail := f.originalPage(t, 101)
	if len(tail.Items) != 101 || tail.HasMore || tail.Items[100].Key != key(100) {
		t.Fatal("unexpected visible issue set")
	}
	tail.Items = tail.Items[100:]
	want := store.RecordBatch{AuthzEpoch: old.AuthzEpoch, Items: []store.MetadataRecord{
		old.Items[4], {Key: key(103), Missing: true}, {Key: key(102), Missing: true}, {Key: key(101), Missing: true}, old.Items[0], old.Items[4],
	}}
	for _, test := range []struct {
		r      *http.Request
		result any
	}{{get(), old}, {next, tail}, {post(), want}} {
		w := f.serveSync(t, test.r, 200)
		if !bytes.Equal(w.Body.Bytes(), append(mustJSON(t, test.result), '\n')) || bytes.Contains(w.Body.Bytes(), []byte("detail-only")) || bytes.Contains(w.Body.Bytes(), []byte("private sketch")) {
			t.Fatalf("%s differs from individual reads", test.r.Method)
		}
	}
	for _, r := range []*http.Request{get(), post()} {
		q := r.URL.Query()
		q.Set("authzEpoch", "stale")
		r.URL.RawQuery = q.Encode()
		checkLocalStoreRefusal(t, f.host.Config.Handler, r, store.ErrAuthForbidden)
	}
	if !reflect.DeepEqual(before, f.syncState(t)) {
		t.Fatal("guest requests changed issue state")
	}

	// Compare the complete refusal with the error from point reads.
	checkFailure := func(want error) {
		t.Helper()
		before := f.syncState(t)
		_, err := individualIssueRecords(t.Context(), f.repository, ws, []domain.Issue{{ID: referenceIssue(0)}, {ID: referenceIssue(4)}})
		if !errors.Is(err, want) {
			t.Fatalf("individual read: %v, want %v", err, want)
		}
		for _, r := range []*http.Request{get(), post()} {
			checkLocalStoreRefusal(t, f.host.Config.Handler, r, err)
		}
		if !reflect.DeepEqual(before, f.syncState(t)) {
			t.Fatal("refused page changed issue state")
		}
	}
	f.versionSQL(t, "UPDATE record_versions SET deleted=1"+row, ws, referenceIssue(4))
	checkFailure(store.ErrMetadataCursor)
	f.versionSQL(t, "UPDATE record_versions SET deleted=0"+row, ws, referenceIssue(4))
	func() {
		f.versionSQL(t, "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", ws)
		defer f.versionSQL(t, "DELETE FROM record_journal_coverage WHERE workspace_key=?", ws)
		checkFailure(store.ErrRecordJournalCoverage)
	}()

	f.checkLocalStoreRetry(t, get())

	// Delete after the record SELECT. The individual lookup sees a tombstone
	// and the old revision now requires a reset without items or a cursor.
	r := get()
	query = r.URL.Query()
	query.Set("revision", old.Revision)
	query.Set("onStale", "reset")
	r.URL.RawQuery = query.Encode()
	reader := policyDifferentialFixture{scalePlatformFixture: f.scalePlatformFixture}
	deleted := false
	race := store.WithSQLStatementObserver(reader.literalRequest(guest, nil, nil).Context(), func(q string) {
		if !deleted && referenceSQLGroup(q) == "versions" {
			deleted = true
			authRequest[any](t, p.admin, "DELETE", p.host.URL+"/api/issue-records/"+referenceIssue(4), nil, ws, 204)
			before = f.syncState(t)
		}
	})
	w := httptest.NewRecorder()
	f.service.syncRecords(w, r.WithContext(race))
	_, err := individualIssueRecords(t.Context(), f.repository, ws, []domain.Issue{{ID: referenceIssue(4)}})
	if !deleted || !errors.Is(err, store.ErrMetadataCursor) || w.Code != 200 || w.Body.String() != "{\"resyncRequired\":true}\n" || !reflect.DeepEqual(before, f.syncState(t)) {
		t.Fatalf("deletion during page: HTTP %d, point read %v", w.Code, err)
	}

	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	installBrowserPrincipals(t, p)
	p.advanceMetadata(t)
	p.refuseRefresh(t)
	before = f.syncState(t)
	for _, r := range []*http.Request{get(), post()} {
		checkLocalStoreRefusal(t, handler, r, nil)
	}
	p.assertBehind(t)
	if !reflect.DeepEqual(before, f.syncState(t)) {
		t.Fatal("lagging read changed issue state")
	}
}

func checkLocalStoreRefusal(t *testing.T, handler http.Handler, r *http.Request, err error) {
	t.Helper()
	want, got := httptest.NewRecorder(), httptest.NewRecorder()
	apiErrorEnvelope(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err == nil {
			w.Header().Set("Retry-After", "1")
			writeError(w, 503, "Workspace is temporarily unavailable")
			return
		}
		writeSyncError(w, err)
	})).ServeHTTP(want, r)
	handler.ServeHTTP(got, r)
	body := func(w *httptest.ResponseRecorder) map[string]json.RawMessage {
		var v map[string]json.RawMessage
		if json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatalf("invalid %d response", w.Code)
		}
		delete(v, "requestId")
		return v
	}
	if got.Code != want.Code || got.Header().Get("Retry-After") != want.Header().Get("Retry-After") || !reflect.DeepEqual(body(got), body(want)) {
		t.Fatalf("%s refusal differs: HTTP %d, expected %d", r.Method, got.Code, want.Code)
	}
}

func (f referenceFixture) checkLocalStoreRetry(t *testing.T, r *http.Request) {
	t.Helper()
	q := r.URL.Query()
	q.Set("maxBytes", "8192")
	r.URL.RawQuery = q.Encode()
	p := policyDifferentialFixture{scalePlatformFixture: f.scalePlatformFixture}
	const change = "UPDATE record_versions SET version=version+1 WHERE workspace_key=? AND field='issues' AND record_key=?"
	var order []string
	before := f.syncState(t)
	ctx := store.WithSQLStatementObserver(p.literalRequest(f.viewer, nil, nil).Context(), func(q string) {
		if strings.Contains(q, "SELECT COALESCE(i.list_data,i.data)") {
			order = append(order, "records")
		}
		if group := referenceSQLGroup(q); group == "coverage" || group == "versions" {
			order = append(order, group)
			if group == "versions" {
				// Change a returned key after each record read, including retries.
				f.versionSQL(t, change, f.data.Workspace.URLKey, referenceIssue(1))
			}
		}
	})
	w := httptest.NewRecorder()
	f.service.syncRecords(w, r.WithContext(ctx))
	page := decodeRecorder[store.RecordPage](t, w, 200)
	if len(page.Items) < 2 || len(page.Items) >= 100 || w.Body.Len() > 8192 || !page.HasMore || page.Next == "" {
		t.Fatal("expected a smaller page with a continuation")
	}
	var expected []string
	for n := 100; ; n /= 2 {
		expected = append(expected, "records", "coverage", "versions")
		old := f.originalPage(t, n)
		raw := append(mustJSON(t, old), '\n')
		if len(raw) <= 8192 || n == 1 {
			if !bytes.Equal(w.Body.Bytes(), raw) || !slices.Equal(order, expected) {
				t.Fatalf("retry differs from individual reads: %v, want %v", order, expected)
			}
			break
		}
	}
	f.versionSQL(t, "UPDATE record_versions SET version=version-? WHERE workspace_key=? AND field='issues' AND record_key=?", len(expected)/3, f.data.Workspace.URLKey, referenceIssue(1))
	if !reflect.DeepEqual(before, f.syncState(t)) {
		t.Fatal("retry changed issue state")
	}
}
