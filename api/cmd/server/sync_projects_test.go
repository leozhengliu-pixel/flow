package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestSyncProjectIssueSummaries(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := newScaleFixture(t, repo)
			member := f.principals[2]
			workspace := f.data.Workspace.URLKey
			head, err := repo.RecordJournalHead(t.Context(), f.data.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			edit := func(issue domain.Issue, patch map[string]any) {
				authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issue-records/"+issue.ID, patch, workspace, http.StatusOK)
			}
			read := func(surface string) (syncV2ChangesResponse, int64) {
				t.Helper()
				r := member.request(workspace)
				r.URL.Path = "/api/sync/changes"
				r.URL.RawQuery += "&after=" + head + "&surface=" + surface
				var statements atomic.Int64
				r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { statements.Add(1) }))
				w := httptest.NewRecorder()
				f.service.syncChanges(w, r)
				var page syncV2ChangesResponse
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.ResyncRequired || page.Next == head || page.HasMore {
					t.Fatalf("change page: %d %s", w.Code, w.Body)
				}
				if strings.Contains(w.Body.String(), f.secret.ID) || strings.Contains(w.Body.String(), "Private title") || strings.Contains(w.Body.String(), f.private) {
					t.Fatal("unexpected private team data in member page")
				}
				return page, statements.Load()
			}
			edit(f.open, map[string]any{"title": "Live title", "assigneeId": member.user.ID})
			// Warm the same viewer's access and event source for each projection.
			// An unscoped page refetches the change and reads no issue source.
			read("")
			read("projects-page")
			legacy, old := read("")
			if len(legacy.Transactions) != 1 || !slices.Contains(legacy.Transactions[0].Invalidations, syncIssueHistoryKind) {
				t.Fatal("unscoped history invalidation missing")
			}
			page, current := read("projects-page")
			t.Logf("SQL per viewer for an issue edit: unscoped=%d projects=%d", old, current)
			if current > old {
				t.Errorf("summary statements %d exceed %d", current, old)
			}
			if len(page.Transactions) != 1 || len(page.Transactions[0].Upserts) != 1 || len(page.Transactions[0].Invalidations) != 0 {
				t.Fatalf("expected one summary, got %+v", page.Transactions)
			}
			upsert := page.Transactions[0].Upserts[0]
			if upsert.Key != (syncV2Key{"issues", f.open.ID}) || !upsert.DetailStale || !strings.Contains(string(upsert.Data), "Live title") {
				t.Fatal("issue summary missing")
			}
			// Count only the rows that can change a query window, including
			// when a write also removes history or sends many notifications.
			change := store.CommittedChange{TxID: "fanout", Seq: page.Next, Records: []store.RecordDelta{syncV2ScaleIssueDelta(t, f)}}
			for i := range 51 {
				change.Records = append(change.Records, store.RecordDelta{Key: store.RecordKey{Kind: "notificationDeliveries"}, Deleted: i == 0})
			}
			readBatch := func() syncV2Transaction {
				t.Helper()
				journal := scaleJournalFunc(func(context.Context, string, string, int, int) (store.CommittedPage, error) {
					return store.CommittedPage{Next: page.Next, Head: page.Head, AuthzEpoch: page.AuthzEpoch, Transactions: []store.CommittedChange{change}}, nil
				})
				r := member.request(workspace)
				r.URL.RawQuery += "&surface=initiatives-page&after=" + head
				w := httptest.NewRecorder()
				f.service.syncChangesWithJournal(w, r, journal)
				var batch syncV2ChangesResponse
				if json.Unmarshal(w.Body.Bytes(), &batch) != nil || len(batch.Transactions) != 1 {
					t.Fatal("expected one projected transaction")
				}
				return batch.Transactions[0]
			}
			if tx := readBatch(); len(tx.Upserts) != 1 || len(tx.Invalidations) != 0 {
				t.Fatal("delivery rows counted against summary limit")
			}
			change.Records = append(change.Records, store.RecordDelta{Key: store.RecordKey{Kind: "projects", ID: "deleted"}, Version: "1", Deleted: true})
			if tx := readBatch(); len(tx.Upserts) != 0 || !slices.Contains(tx.Invalidations, "projects") {
				t.Fatal("missing project deletion invalidation")
			}
			change.Records = slices.Repeat(change.Records[:1], 51)
			if tx := readBatch(); len(tx.Upserts) != 0 || !slices.Contains(tx.Invalidations, "issues") {
				t.Fatal("expected large batch invalidation")
			}
			head = page.Next
			edit(f.secret, map[string]any{"title": "Private title"})
			hidden, _ := read("projects-page")
			if len(hidden.Transactions) != 0 {
				t.Fatal("unexpected private transaction")
			}
		})
	}
}
