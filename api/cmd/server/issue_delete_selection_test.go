package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const deleteSelectionPath = "/api/issues/batch/delete"

func selectionFixture(t *testing.T) parentRelationFixture {
	t.Helper()
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	return parentRelationFixture{initiativeLinkFixture: initiativeLinkFixture{scalePlatformFixture: f, key: f.data.Workspace.URLKey, public: f.data.Teams[0].ID}}
}

func TestIssueDeleteCanceledBeforeCommit(t *testing.T) {
	f := selectionFixture(t)
	parent := f.issue(t, f.admin, "Parent", nil)
	child := f.issue(t, f.admin, "Child", map[string]any{"parentId": parent})
	read := func(id string) domain.Issue {
		t.Helper()
		issue, err := f.repository.IssueRecord(t.Context(), f.key, id)
		if err != nil {
			t.Fatal(err)
		}
		return issue
	}
	before := []domain.Issue{read(parent), read(child)}
	head := issueGoldenHead(t, f.repository, f.key)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.repository.SetWriteCommitForTesting(t, true, func() error {
		cancel()
		return fmt.Errorf("scoped image metadata: %w", ctx.Err())
	}, nil, false)
	r := scaleSmallReadRequest(f.scalePlatformFixture, "/api/issue-records/"+parent).WithContext(ctx)
	r.Method = http.MethodDelete
	w := httptest.NewRecorder()
	logs := captureServerLogs(t)
	f.host.Config.Handler.ServeHTTP(w, r)
	if ctx.Err() != context.Canceled {
		t.Fatal("delete did not reach the pre-commit hook")
	}
	if !reflect.DeepEqual(before, []domain.Issue{read(parent), read(child)}) || issueGoldenHead(t, f.repository, f.key) != head {
		t.Error("canceled delete changed the family or event stream")
	}
	if w.Code != http.StatusRequestTimeout || decodeErrorBody(t, w)["error"] != "Request canceled" {
		t.Errorf("delete returned %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(logs.String(), "internal error response") {
		t.Error("canceled delete logged an internal error")
	}
}

func TestIssueDeleteSelectionAtomic(t *testing.T) {
	f := selectionFixture(t)
	repo := f.repository
	a, b, c := f.issue(t, f.admin, "First", nil), f.issue(t, f.admin, "Second", nil), f.issue(t, f.admin, "Third", nil)
	ids := []string{c, b, a, c}
	seen := domain.IssueVersions{a: f.stored(t, a).Version, b: f.stored(t, b).Version, c: f.stored(t, c).Version}
	body := map[string]any{"issueIds": ids}
	send := func(want int) map[string]json.RawMessage {
		t.Helper()
		return authRequest[map[string]json.RawMessage](t, f.admin, http.MethodPost, f.host.URL+deleteSelectionPath, body, f.key, want)
	}
	for _, invalid := range []any{nil, "bad", map[string]int{}, map[string]int{a: 1, b: 1, c: 0}, map[string]int{a: 1, b: 1, c: 1, "other": 1}} {
		body["expectedVersions"] = invalid
		send(400)
	}
	body["expectedVersions"] = seen
	seen[a]++
	seen[c]++
	before := issueGoldenHead(t, repo, f.key)
	var hooks, live []string
	repo.SetWebhookSink(func(_ string, e domain.DomainEvent) {
		if e.Type == "issue.deleted" {
			hooks = append(hooks, e.AggregateID)
			if string(withoutRealtimeOnlyFields(e.Type, e.Payload)) != `{"id":"`+e.AggregateID+`"}` {
				t.Errorf("unexpected deletion webhook for %s", e.AggregateID)
			}
		}
	})
	repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "issue.deleted" {
			live = append(live, e.AggregateID)
		}
	})
	got := send(409)
	var stale []string
	if string(got["code"]) != `"VERSION_CONFLICT"` || json.Unmarshal(got["staleIds"], &stale) != nil || !slices.Equal(stale, []string{c, a}) {
		t.Fatal("expected both stale IDs in selection order")
	}
	if issueGoldenHead(t, repo, f.key) != before || len(hooks)+len(live) != 0 {
		t.Fatal("conflict produced side effects")
	}
	seen[a]--
	seen[c]--
	send(204)
	send(404)
	if !slices.Equal(hooks, ids[:3]) || !slices.Equal(live, ids[:3]) {
		t.Fatalf("webhooks %v, realtime %v", hooks, live)
	}
	page, err := repo.WorkspaceChanges(t.Context(), f.data.Workspace.ID, before, 10)
	if err != nil || len(page.Records) != 3 {
		t.Fatalf("durable events=%d: %v", len(page.Records), err)
	}
	for i, row := range page.Records {
		if row.Event.Type != "issue.deleted" || row.Event.AggregateID != ids[i] {
			t.Fatalf("unexpected deletion at offset %d", i)
		}
	}
	for _, id := range ids[:3] {
		entries, err := repo.ListAuditEntries(t.Context(), f.data.Workspace.ID, store.AuditQuery{ResourceID: id})
		if err != nil || len(slices.DeleteFunc(entries, func(e domain.AuditLogEntry) bool { return e.Action != "deleted" })) != 1 {
			t.Fatalf("delete audit for %s: %v", id, err)
		}
	}
}

func TestIssueDeleteSelectionFamily(t *testing.T) {
	f := selectionFixture(t)
	for _, keep := range []bool{false, true} {
		parent := f.issue(t, f.admin, "Parent", nil)
		child := f.issue(t, f.admin, "Child", map[string]any{"parentId": parent})
		grandchild := f.issue(t, f.admin, "Grandchild", map[string]any{"parentId": child})
		other := f.issue(t, f.admin, "Other", nil)
		repo := f.repository
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "selection.fixture", "", nil, func(data *domain.Bootstrap) error {
			for _, id := range []string{parent, other} {
				n := domain.Notification{ID: "notice-" + id, IssueID: id, RecipientID: data.Viewer.ID, SourceType: "issue", SourceID: id, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
				data.Notifications = append(data.Notifications, n)
				data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery-" + id, NotificationID: n.ID, RecipientID: n.RecipientID, CreatedAt: n.CreatedAt})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var roots []string
		repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
			if e.Type == "issue.deleted" {
				roots = append(roots, e.AggregateID)
			}
		})
		body := map[string]any{"issueIds": []string{child, parent, other}, "keepSubIssues": keep}
		body["expectedVersions"] = domain.IssueVersions{child: f.stored(t, child).Version + 1, parent: f.stored(t, parent).Version, other: f.stored(t, other).Version}
		authRequest[any](t, f.admin, "POST", f.host.URL+"/api/issue-records/batch/delete", body, f.key, 409)
		delete(body, "expectedVersions")
		authRequest[any](t, f.admin, "POST", f.host.URL+"/api/issue-records/batch/delete", body, f.key, 204)
		want := []string{parent, other}
		if keep {
			want = []string{child, parent, other}
		}
		if !slices.Equal(roots, want) {
			t.Fatalf("keep=%t roots=%v", keep, roots)
		}
		if err := repo.ReloadWorkspace(t.Context(), f.key); err != nil {
			t.Fatal(err)
		}
		data, _ := repo.BootstrapFor(f.key)
		for _, id := range []string{parent, other} {
			if slices.ContainsFunc(data.Notifications, func(n domain.Notification) bool { return n.ID == "notice-"+id }) || slices.ContainsFunc(data.NotificationDeliveries, func(d domain.NotificationDelivery) bool { return d.ID == "delivery-"+id }) {
				t.Fatal("deleted issue retained its notice or delivery")
			}
		}
		var entry string
		for _, item := range data.Trash {
			if item.ResourceID == parent {
				entry = item.ID
			}
			if !keep && (item.ResourceID == child || item.ResourceID == grandchild) && (item.Links == nil || item.Links.DeletedWithIssueID != parent) {
				t.Fatal("missing family link")
			}
		}
		if keep {
			if f.stored(t, grandchild).ParentID != nil {
				t.Fatal("child still attached")
			}
		} else {
			if issueIndexByID(&data, grandchild) >= 0 {
				t.Fatal("grandchild still present")
			}
			authRequest[any](t, f.admin, "POST", f.host.URL+"/api/trash/"+entry+"/restore", nil, f.key, 200)
			for id, wantParent := range map[string]string{child: parent, grandchild: child} {
				if p := f.stored(t, id).ParentID; p == nil || *p != wantParent {
					t.Fatal("family not restored")
				}
			}
		}
	}
}

func TestIssueDeleteSelectionOverlap(t *testing.T) {
	f := selectionFixture(t)
	a, b, c := f.issue(t, f.admin, "A", nil), f.issue(t, f.admin, "B", nil), f.issue(t, f.admin, "C", nil)
	start := make(chan struct{})
	var result [2]chan int
	for i, ids := range [][]string{{a, b}, {b, c}} {
		result[i] = make(chan int, 1)
		go func() {
			<-start
			result[i] <- authRequestStatus(t, f.admin, "POST", f.host.URL+deleteSelectionPath, map[string]any{"issueIds": ids, "expectedVersions": domain.IssueVersions{ids[0]: 1, ids[1]: 1}}, f.key)
		}()
	}
	close(start)
	left, right := <-result[0], <-result[1]
	if left != 204 {
		left, right = right, left
		a, c = c, a
	}
	if left != 204 || right != 404 && right != 409 {
		t.Fatalf("overlap returned %d and %d", left, right)
	}
	f.stored(t, c)
	for _, id := range []string{a, b} {
		authRequest[any](t, f.admin, "GET", f.host.URL+"/api/issue-records/"+id, nil, f.key, 404)
	}
}

func TestIssueDeleteSelectionPeer(t *testing.T) {
	f := parentRelationFixture{initiativeLinkFixture: newInitiativeLinkFixture(t)}
	a, b := f.issue(t, f.admin, "A", nil), f.issue(t, f.admin, "B", nil)
	body := map[string]any{"issueIds": []string{a, b}, "expectedVersions": domain.IssueVersions{a: f.stored(t, a).Version, b: f.stored(t, b).Version}}
	f.peers.stopListening(0)
	repo := f.peers.stores[0]
	changed := false
	repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
		if !changed {
			changed = true
			authRequest[any](t, f.admin, "PATCH", f.peers.second.URL+"/api/issue-records/"+b, map[string]any{"title": "Peer edit"}, f.key, 200)
		}
		return apply()
	}))
	defer repo.SetWorkspaceCoordinator(nil)
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", deleteSelectionPath, bytes.NewReader(raw))
	r.Header = scaleSmallReadRequest(f.scalePlatformFixture, deleteSelectionPath).Header
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	if !changed || w.Code != 409 || !strings.Contains(w.Body.String(), `"staleIds":["`+b+`"]`) {
		t.Fatalf("peer edit status=%d changed=%t", w.Code, changed)
	}
	f.stored(t, a)
}

func TestIssueDeleteSelectionRevoked(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	s := f.reset(t, "warm")
	viewer, id := f.principals[4].user, f.hidden.ID
	ids := []string{f.visible.ID, id}
	r := f.literalRequest(viewer, nil, map[string]any{"issueIds": ids, "expectedVersions": domain.IssueVersions{ids[0]: 99, id: 99}})
	r.URL.Path = "/api/issue-records/batch/delete"
	r, release := beginRequestResourceReads(r)
	defer release()
	if _, err := s.issueRecordAuthorizationData(r); err != nil {
		t.Fatal(err)
	}
	f.triageMemberSnapshotsTeamMember(t, f.private, viewer.ID, false)
	w := httptest.NewRecorder()
	s.issueRecordAlias(s.deleteIssue)(w, r)
	if w.Code != 403 || strings.Contains(w.Body.String(), id) || strings.Contains(w.Body.String(), "staleIds") {
		t.Fatalf("revoked selection status=%d", w.Code)
	}
}

func selectionRows(t *testing.T, f parentRelationFixture, n int) []string {
	t.Helper()
	return selectionRowsWithContent(t, f, n, "", false)
}

func selectionRowsWithContent(t *testing.T, f parentRelationFixture, n int, description string, children bool) []string {
	t.Helper()
	return selectionContentRows(t, f, n, description, children, 0, 1, 1)
}

func selectionContentRows(t *testing.T, f parentRelationFixture, n int, description string, children bool, people, subscribers, comments int) []string {
	t.Helper()
	var users []domain.User
	if people > 0 {
		f.repository.SeedAgentBudgetMembersForTesting(t, f.key, f.data.Workspace.ID, people-1)
		members, err := f.repository.ListMembers(t.Context(), f.data.Workspace.ID)
		if err != nil || len(members) != people {
			t.Fatalf("members=%d err=%v", len(members), err)
		}
		for _, member := range members {
			users = append(users, member.User)
		}
	}
	viewers := []string{f.data.Viewer.ID}
	for _, user := range users {
		if user.ID != f.data.Viewer.ID && len(viewers) < subscribers {
			viewers = append(viewers, user.ID)
		}
	}
	label := domain.IssueLabel{ID: "selection-label", Name: "Review", Color: "#123abc"}
	issues := make([]domain.Issue, n)
	ids := make([]string, n)
	at := time.Now().UTC().Add(-time.Hour)
	for i := range issues {
		ids[i] = fmt.Sprintf("issue_%s_%05d", f.key, i+1)
		issues[i] = domain.Issue{ID: ids[i], Number: i + 1, Identifier: fmt.Sprintf("%s-%d", f.data.Teams[0].Key, i+1), Title: "Selection", Version: 1, Team: f.data.Teams[0], State: f.data.States[0], Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at}
		issues[i].Description = description
		issues[i].SubscriberIDs = slices.Clone(viewers[:subscribers])
		issues[i].Labels = []domain.IssueLabel{label}
		if children && i > 0 {
			issues[i].ParentID = &ids[0]
		}
		if people > 0 && i%10 == 1 {
			issues[i].ParentID = &ids[i-1]
			issues[i-1].SubIssueIDs = []string{ids[i]}
		}
		if people > 0 && i%10 == 2 {
			rel := domain.IssueRelation{ID: "link-" + ids[i], IssueID: ids[i], RelatedIssueID: ids[i-1], Type: "related"}
			issues[i].Relations = []domain.IssueRelation{rel}
			rel.IssueID, rel.RelatedIssueID = rel.RelatedIssueID, rel.IssueID
			issues[i-1].Relations = []domain.IssueRelation{rel}
		}
	}
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "selection.fixture", "", nil, func(data *domain.Bootstrap) error {
		if users != nil {
			data.Users = users
		}
		data.Labels = append(data.Labels, label)
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		for _, id := range ids {
			for j := range comments {
				data.Comments[id] = append(data.Comments[id], domain.Comment{ID: fmt.Sprintf("%s-comment-%d", id, j), Body: "Ready for review", Version: 1, User: f.data.Viewer, CreatedAt: at.Add(time.Duration(j) * time.Second)})
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	batch := 1000
	if description != "" {
		batch = 400 // Keep the fixture imports below 16 MiB each.
	}
	for chunk := range slices.Chunk(issues, batch) {
		if err := f.repository.ImportIssues(t.Context(), f.key, chunk); err != nil {
			t.Fatal(err)
		}
	}
	if got, _, err := f.repository.IssueContent(t.Context(), f.key, ids[n-1]); err != nil || len(got) != comments {
		t.Fatalf("fixture comments=%d err=%v", len(got), err)
	}
	return ids
}

func selectionWork(t *testing.T, f parentRelationFixture, ids []string) (*httptest.ResponseRecorder, int) {
	t.Helper()
	versions := domain.IssueVersions{}
	for _, id := range ids {
		versions[id] = 1
	}
	raw, err := json.Marshal(map[string]any{"issueIds": ids, "expectedVersions": versions})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", deleteSelectionPath, bytes.NewReader(raw))
	r.Header = scaleSmallReadRequest(f.scalePlatformFixture, deleteSelectionPath).Header
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	repo := f.repository
	repo.MetadataWorkPeakForTesting()
	var largest, held, request int
	var refused bool
	stop := repo.ObserveMetadataWorkForTesting(func(used, bytes int, denied bool) {
		largest = max(largest, bytes)
		if used+bytes > held+request {
			held, request, refused = used, bytes, denied
		}
	})
	var statements atomic.Int64
	ctx := store.WithSQLStatementObserver(r.Context(), func(string) { statements.Add(1) })
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	stop()
	peak := repo.MetadataWorkPeakForTesting()
	t.Logf("statements=%d", statements.Load())
	t.Logf("issues=%d peak=%d largest=%d highest demand=%d+%d refused=%t limit=%d reserve=%d",
		len(ids), peak, largest, held, request, refused, repo.MetadataWorkLimitForTesting(), repo.MetadataWriteReserveForTesting())
	if largest == 0 || peak > repo.MetadataWorkLimitForTesting() {
		t.Fatal("missing or invalid work count")
	}
	if w.Code == http.StatusNoContent {
		// Allow a complete native issue image and fixed policy scratch in
		// one request. The entire encoded Trash collection must not overlap it.
		// Metadata recovery reserves a fixed 12 MiB for any selection size.
		if largest > max(12<<20, 2<<20+len(ids)*(32<<10)) || peak > 24<<20+len(ids)*(176<<10) {
			t.Fatal("selection work exceeded the row and image allowances")
		}
	}
	return w, peak
}

func TestIssueDeleteSelectionEventWork(t *testing.T) {
	f := selectionFixture(t)
	ids := selectionRows(t, f, 64)
	repo := f.repository
	before := repo.MetadataWorkUsedForTesting()
	var live []string
	repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "issue.deleted" {
			if !bytes.Contains(e.Payload, []byte(`"deleted":true`)) {
				t.Errorf("missing deletion marker for %s", e.AggregateID)
			}
			live = append(live, e.AggregateID)
		}
	})
	// Each short event retains one page each for durable and live JSON.
	retained := 0
	stop := repo.ObserveMetadataWorkForTesting(func(_, bytes int, denied bool) {
		if !denied && bytes == 8192+64 {
			retained++
		}
	})
	raw, _ := json.Marshal(map[string]any{"issueIds": ids})
	r := httptest.NewRequest("POST", deleteSelectionPath, bytes.NewReader(raw))
	r.Header = scaleSmallReadRequest(f.scalePlatformFixture, deleteSelectionPath).Header
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	stop()
	if w.Code != 204 || !slices.Equal(live, ids) || retained < 2*len(ids) || repo.MetadataWorkUsedForTesting() != before {
		t.Fatalf("status=%d live=%d retained=%d outstanding=%d", w.Code, len(live), retained, repo.MetadataWorkUsedForTesting()-before)
	}
}

func TestIssueDeleteSelectionWork(t *testing.T) {
	for _, n := range []int{100, 500, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := selectionFixture(t)
			w, _ := selectionWork(t, f, selectionRows(t, f, n))
			if w.Code != 204 {
				t.Fatalf("delete status=%d: %.200s", w.Code, w.Body.String())
			}
		})
	}
	t.Run("children", func(t *testing.T) {
		f := selectionFixture(t)
		ids := selectionRowsWithContent(t, f, 1000, "", true)
		if w, _ := selectionWork(t, f, ids); w.Code != 204 {
			t.Fatalf("delete family status=%d: %.200s", w.Code, w.Body.String())
		}
		if err := f.repository.ReloadWorkspace(t.Context(), f.key); err != nil {
			t.Fatal(err)
		}
		data, _ := f.repository.BootstrapFor(f.key)
		if len(data.Trash) != len(ids) {
			t.Fatalf("trash entries=%d", len(data.Trash))
		}
		for _, entry := range data.Trash {
			var saved deletedIssuePayload
			if json.Unmarshal(entry.Payload, &saved) != nil || len(saved.Comments) != 1 || len(saved.Issue.Labels) != 1 || !slices.Equal(saved.Issue.SubscriberIDs, []string{f.data.Viewer.ID}) {
				t.Fatalf("incomplete trash entry for %s", entry.ResourceID)
			}
			if entry.ResourceID != ids[0] && (entry.Links == nil || entry.Links.DeletedWithIssueID != ids[0]) {
				t.Fatal("missing parent link")
			}
		}
	})
}

func TestIssueDeleteSelectionContentPeak(t *testing.T) {
	var table strings.Builder
	table.WriteString("1,000 issues with three comments each\nPeople  Subscribers  Peak MiB  Status\n")
	for _, people := range []int{1000, 5000} {
		for _, subscribers := range []int{0, 1, 5} {
			t.Run(fmt.Sprintf("people%d/subscribers%d", people, subscribers), func(t *testing.T) {
				f := selectionFixture(t)
				ids := selectionContentRows(t, f, 1000, "", false, people, subscribers, 3)
				w, peak := selectionWork(t, f, ids)
				fmt.Fprintf(&table, "%6d  %11d  %8.2f  %6d\n", people, subscribers, float64(peak)/(1<<20), w.Code)
				if w.Code != 204 {
					t.Fatalf("delete status=%d: %.200s", w.Code, w.Body.String())
				}
			})
		}
	}
	t.Logf("\n%s", table.String())
}

func TestIssueDeleteSelectionLongDescriptions(t *testing.T) {
	f := selectionFixture(t)
	ids := selectionRowsWithContent(t, f, 1000, strings.Repeat("x", 36000), false)
	before := issueGoldenHead(t, f.repository, f.key)
	w, _ := selectionWork(t, f, ids)
	if w.Code != 413 || w.Header().Get("Retry-After") != "" || !strings.Contains(w.Body.String(), "smaller selection") {
		t.Fatalf("large selection status=%d: %.200s", w.Code, w.Body.String())
	}
	if issueGoldenHead(t, f.repository, f.key) != before {
		t.Fatal("refused selection changed the event head")
	}
	f.stored(t, ids[0])
	f.stored(t, ids[len(ids)-1])
}

func TestIssueDeleteSelectionConcurrentLimit(t *testing.T) {
	f := selectionFixture(t)
	ids := selectionRows(t, f, 2000)
	start := make(chan struct{})
	type result struct {
		ids    []string
		status int
		retry  string
	}
	results := make(chan result, 2)
	for part := range slices.Chunk(ids, 1000) {
		go func() {
			<-start
			code, retry := authRequestStatusAndRetryAfter(t, f.admin, "POST", f.host.URL+deleteSelectionPath, map[string]any{"issueIds": part}, f.key)
			results <- result{part, code, retry}
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a.status != 204 {
		a, b = b, a
	}
	if a.status != 204 || b.status != 204 && (b.status != 503 || b.retry == "") {
		t.Fatalf("concurrent selections returned %d and %d", a.status, b.status)
	}
	if b.status == 503 {
		f.stored(t, b.ids[0])
		authRequest[any](t, f.admin, "POST", f.host.URL+deleteSelectionPath, map[string]any{"issueIds": b.ids}, f.key, 204)
	}
	if err := f.repository.ReloadWorkspace(t.Context(), f.key); err != nil {
		t.Fatal(err)
	}
	data, _ := f.repository.BootstrapFor(f.key)
	if len(data.Trash) != len(ids) {
		t.Fatalf("trash entries=%d", len(data.Trash))
	}
}

func TestIssueDeleteSelectionLimit(t *testing.T) {
	f := selectionFixture(t)
	ids := selectionRows(t, f, 1001)
	body := map[string]any{"issueIds": ids}
	url := f.host.URL + deleteSelectionPath
	authRequest[any](t, f.admin, "POST", url, body, f.key, 413)
	f.stored(t, ids[0])
	parent := f.issue(t, f.admin, "Parent", nil)
	child := f.issue(t, f.admin, "Child", map[string]any{"parentId": parent})
	body["issueIds"] = append(slices.Clone(ids[:999]), parent)
	authRequest[any](t, f.admin, "POST", url, body, f.key, 413)
	f.stored(t, child)
	f.stored(t, parent)
	body["issueIds"] = ids[:1000]
	authRequest[any](t, f.admin, "POST", url, body, f.key, 204)
	f.stored(t, ids[1000])
}

func TestIssueDeleteSelectionStatements(t *testing.T) {
	count := func(checked, single bool) (int64, int64) {
		t.Helper()
		f := selectionFixture(t)
		ids := selectionRows(t, f, 100)
		f.repository.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
		defer f.repository.SetWorkspaceCoordinator(nil)
		var total, point atomic.Int64
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			total.Add(1)
			if strings.Contains(q, "SELECT 1 FROM issue_permission_records WHERE workspace_key=? AND issue_id=? LIMIT 1") {
				point.Add(1)
			}
		})
		do := func(r *http.Request) {
			t.Helper()
			r.Header = scaleSmallReadRequest(f.scalePlatformFixture, r.URL.Path).Header
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
			if w.Code != 204 {
				t.Fatalf("delete status=%d: %.200s", w.Code, w.Body.String())
			}
		}
		if single {
			base := "/api/issues/"
			if checked {
				base = "/api/issue-records/"
			}
			do(httptest.NewRequest("DELETE", base+ids[0], nil))
			first := total.Load()
			if point.Load() != 1 {
				t.Fatalf("single delete permission probes=%d", point.Load())
			}
			if !checked {
				for _, id := range ids[1:] {
					do(httptest.NewRequest("DELETE", base+id, nil))
				}
			}
			return total.Load(), first
		}
		body := map[string]any{"issueIds": ids}
		if checked {
			versions := domain.IssueVersions{}
			for _, id := range ids {
				versions[id] = 1
			}
			body["expectedVersions"] = versions
		}
		raw, _ := json.Marshal(body)
		do(httptest.NewRequest("POST", deleteSelectionPath, bytes.NewReader(raw)))
		if point.Load() != 0 {
			t.Fatal("selection entered single session path")
		}
		return total.Load(), 0
	}
	singles, first := count(false, true)
	_, alias := count(true, true)
	checked, _ := count(true, false)
	unchecked, _ := count(false, false)
	t.Logf("SQL single=%d alias=%d 100 singles=%d selection=%d unchecked=%d", first, alias, singles, checked, unchecked)
	if first == 0 || first != alias || checked == 0 || checked != unchecked || checked >= singles {
		t.Fatal("unexpected delete statement counts")
	}
}

func TestIssueDeleteSelectionInheritedAudience(t *testing.T) {
	f := newParentRelationFixture(t)
	for _, reverse := range []bool{false, true} {
		parent := f.issue(t, f.admin, "Parent", map[string]any{"teamId": f.private})
		child := f.issue(t, f.admin, "Child", map[string]any{"teamId": f.private, "parentId": parent})
		f.share(t, parent, "viewer")
		ids := []string{parent, child}
		if reverse {
			slices.Reverse(ids)
		}
		var events []domain.RealtimeEvent
		f.repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
			if event.Type == "issue.deleted" {
				events = append(events, event)
			}
		})
		authRequest[any](t, f.admin, "POST", f.host.URL+deleteSelectionPath, map[string]any{"issueIds": ids, "keepSubIssues": true}, f.key, 204)
		req := httptest.NewRequest("GET", "/api/realtime/events?workspace="+f.key, nil)
		req = req.WithContext(context.WithValue(req.Context(), authUserContextKey{}, f.user))
		var got []string
		for _, event := range events {
			projected, visible, err := f.service.pagedRealtimeEvent(req, event)
			if err != nil || !visible {
				t.Fatalf("reverse=%v event=%s visible=%v: %v", reverse, event.AggregateID, visible, err)
			}
			got = append(got, projected.AggregateID)
		}
		if !slices.Equal(got, ids) {
			t.Fatalf("delivered %v, want %v", got, ids)
		}
	}
}

func TestIssueDeleteSelectionGrandparentAudience(t *testing.T) {
	f := newParentRelationFixture(t)
	grandparent := f.issue(t, f.admin, "Grandparent", map[string]any{"teamId": f.private})
	parent := f.issue(t, f.admin, "Parent", map[string]any{"teamId": f.private, "parentId": grandparent})
	f.share(t, grandparent, "viewer")
	req := httptest.NewRequest("GET", "/api/realtime/events?workspace="+f.key, nil)
	req = req.WithContext(context.WithValue(req.Context(), authUserContextKey{}, f.user))
	for _, single := range []bool{false, true} {
		child := f.issue(t, f.admin, "Child", map[string]any{"teamId": f.private, "parentId": parent})
		other := f.issue(t, f.admin, "Other", map[string]any{"teamId": f.private})
		head := issueGoldenHead(t, f.repository, f.key)
		var live []domain.RealtimeEvent
		f.repository.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
			if e.Type == "issue.deleted" {
				live = append(live, e)
			}
		})
		if single {
			authRequest[any](t, f.admin, "DELETE", f.host.URL+"/api/issues/"+child, nil, f.key, 204)
		} else {
			authRequest[any](t, f.admin, "POST", f.host.URL+deleteSelectionPath, map[string]any{"issueIds": []string{other, child}}, f.key, 204)
		}
		page, err := f.repository.WorkspaceChanges(t.Context(), f.data.Workspace.ID, head, 10)
		if err != nil {
			t.Fatal(err)
		}
		var replay []domain.RealtimeEvent
		for _, row := range page.Records {
			e := row.Event
			replay = append(replay, domain.RealtimeEvent{ID: e.ID, Type: e.Type, AggregateID: e.AggregateID, Payload: e.Payload})
		}
		for _, events := range [][]domain.RealtimeEvent{live, replay} {
			var got []string
			for _, event := range events {
				projected, visible, err := f.service.pagedRealtimeEvent(req, event)
				if err != nil {
					t.Fatal(err)
				}
				if visible {
					got = append(got, projected.AggregateID)
				}
			}
			if !slices.Equal(got, []string{child}) {
				t.Fatalf("single=%t delivered %v, want only %s", single, got, child)
			}
		}
	}
}

func TestIssueDeleteSelectionAncestorLimit(t *testing.T) {
	f := newParentRelationFixture(t)
	ids := selectionRows(t, f, 63)
	parent := f.issue(t, f.admin, "Parent", map[string]any{"teamId": f.open})
	child := f.issue(t, f.admin, "Child", map[string]any{"teamId": f.open, "parentId": parent})
	f.share(t, parent, "editor")
	authRequest[domain.Issue](t, f.admin, "PATCH", f.host.URL+"/api/issue-records/"+child, map[string]any{"sortOrder": 10000}, f.key, 200)
	send := func(ids []string, status int) {
		t.Helper()
		authRequest[any](t, f.person.client, "POST", f.host.URL+deleteSelectionPath, map[string]any{"issueIds": ids}, f.key, status)
	}
	send(append(ids, child), 413)
	f.stored(t, ids[0])
	f.stored(t, child)
	send([]string{child}, 204)
}
