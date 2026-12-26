package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// countIssueReads counts the reads of stored issue bodies made for a request.
func countIssueReads(r *http.Request) (*http.Request, *atomic.Int64) {
	reads := &atomic.Int64{}
	return r.WithContext(store.WithSQLStatementObserver(r.Context(), func(query string) {
		if strings.Contains(query, "LENGTH(data)") && strings.Contains(query, "issue_records") {
			reads.Add(1)
		}
	})), reads
}

type undeliverableChangeFixture struct {
	eventSourceScaleFixture
	issue, project store.RecordDelta
}

func newUndeliverableChangeFixture(t *testing.T, repo *store.SQLiteStore) undeliverableChangeFixture {
	t.Helper()
	f := undeliverableChangeFixture{eventSourceScaleFixture: newScaleFixture(t, repo)}
	f.issue = syncV2ScaleIssueDelta(t, f.eventSourceScaleFixture)
	f.project = store.RecordDelta{Key: store.RecordKey{Kind: "projects", ID: "p12-open"}}
	version, err := repo.RealtimeMetadataVersion(t.Context(), f.data.Workspace.URLKey, f.project.Key)
	if err != nil || version == "" {
		t.Fatalf("fixture project has no committed version: %v", err)
	}
	f.project.Version = version
	return f
}

// journal serves one change. committed runs after the page was read, before
// anything in it is projected.
func (f undeliverableChangeFixture) journal(t *testing.T, principal scalePrincipal, change store.CommittedChange, committed func()) committedChangeReader {
	t.Helper()
	access, err := f.repository.ResolveEventAccess(t.Context(), f.data.Workspace.URLKey, principal.user.ID, principal.key)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	return scaleJournalFunc(func(context.Context, string, string, int, int) (store.CommittedPage, error) {
		if reads++; reads == 1 && committed != nil {
			committed()
		}
		return store.CommittedPage{Next: change.Seq, Head: change.Seq, AuthzEpoch: access.AuthzEpoch, Transactions: []store.CommittedChange{change}}, nil
	})
}

func (f undeliverableChangeFixture) read(t *testing.T, principal scalePrincipal, change store.CommittedChange, committed func()) (*httptest.ResponseRecorder, int64) {
	t.Helper()
	journal := f.journal(t, principal, change, committed)
	r, reads := countIssueReads(principal.request(f.data.Workspace.URLKey))
	query := r.URL.Query()
	query.Set("after", "0")
	r.URL.RawQuery = query.Encode()
	w := httptest.NewRecorder()
	f.service.syncChangesWithJournal(w, r, journal)
	return w, reads.Load()
}

// A change with a record that sync cannot deliver only tells the client to
// refetch. Its issues must not be read first.
func TestSyncUndeliverableChangeReadsNoIssue(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := newUndeliverableChangeFixture(t, repo)
			activity := store.RecordDelta{Key: store.RecordKey{Kind: "activities", ID: "activity-1"}, Version: "1"}
			history := store.RecordDelta{Key: store.RecordKey{Kind: syncIssueHistoryKind, ID: "history-1"}, Version: "1"}
			unnamed, deletedProject, deletedIssue := f.issue, f.project, f.issue
			unnamed.Key.ID, deletedProject.Deleted, deletedIssue.Deleted = "", true, true
			for i, tc := range []struct {
				name          string
				records       []store.RecordDelta
				also          []string
				invalidations []string // the whole transaction when set
				upserts       []store.RecordKey
			}{
				{name: "issue, activity", records: []store.RecordDelta{f.issue, activity}, invalidations: []string{"activities", "issues"}},
				{name: "activity, issue", records: []store.RecordDelta{activity, f.issue}, invalidations: []string{"activities", "issues"}},
				{name: "issue, field history", records: []store.RecordDelta{f.issue, history}, invalidations: []string{syncIssueHistoryKind, "issues"}},
				{name: "issue, project, activity", records: []store.RecordDelta{f.issue, f.project, activity}, invalidations: []string{"activities", "issues", "projects"}},
				{name: "issue, deleted issue, activity", records: []store.RecordDelta{f.issue, deletedIssue, activity}, invalidations: []string{"activities", "issues"}},
				{name: "own invalidations", records: []store.RecordDelta{f.issue, activity}, also: []string{"documents"}, invalidations: []string{"activities", "documents", "issues"}},
				{name: "issue, deleted project", records: []store.RecordDelta{f.issue, deletedProject}, invalidations: []string{"issues", "projects"}},
				{name: "more than 50 records", records: slices.Repeat([]store.RecordDelta{f.issue}, 51), invalidations: []string{"issues"}},
				{name: "invalid key", records: []store.RecordDelta{f.issue, unnamed}, invalidations: []string{"issues"}},
				{name: "activity, invalid key", records: []store.RecordDelta{f.issue, activity, unnamed}, invalidations: []string{"activities", "issues"}},
				{name: "issue", records: []store.RecordDelta{f.issue}, upserts: []store.RecordKey{f.issue.Key}},
				{name: "issue, visible project", records: []store.RecordDelta{f.issue, f.project}, upserts: []store.RecordKey{f.issue.Key, f.project.Key}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					change := store.CommittedChange{TxID: "undeliverable-" + strconv.Itoa(i), Seq: strconv.Itoa(i + 1), Records: tc.records, Invalidations: tc.also}
					w, reads := f.read(t, f.principals[0], change, nil)
					var page syncV2ChangesResponse
					if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.Next != change.Seq || page.ResyncRequired || len(page.Transactions) != 1 {
						t.Fatalf("status %d: %s", w.Code, w.Body)
					}
					got := page.Transactions[0]
					if tc.invalidations != nil {
						want := emptySyncTransaction(change.TxID, change.Seq)
						want.Invalidations = tc.invalidations
						if !reflect.DeepEqual(got, want) {
							t.Errorf("transaction %+v, want %+v", got, want)
						}
						if reads != 0 {
							t.Errorf("read %d issues for a transaction without records", reads)
						}
						return
					}
					keys := []store.RecordKey{}
					for _, upsert := range got.Upserts {
						keys = append(keys, store.RecordKey(upsert.Key))
					}
					if !slices.Equal(keys, tc.upserts) || len(got.Removals) != 0 || len(got.Invalidations) != 0 || reads == 0 {
						t.Errorf("delivered %v after %d issue reads, invalidations %v", keys, reads, got.Invalidations)
					}
				})
			}
		})
	}
}

// Access can end while a page is being built. The answer must not depend on
// whether the page had to read an issue.
func TestSyncUndeliverableChangeAfterRevokedAccess(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := newUndeliverableChangeFixture(t, repo)
			member := f.principals[2]
			activity := store.RecordDelta{Key: store.RecordKey{Kind: "activities", ID: "activity-1"}, Version: "1"}
			codes := map[string]int{}
			for name, records := range map[string][]store.RecordDelta{"issue": {f.issue}, "undeliverable": {f.issue, activity}} {
				w, _ := f.read(t, member, store.CommittedChange{TxID: "revoked-" + name, Seq: "1", Records: records}, func() {
					if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, member.user.ID); err != nil {
						t.Fatal(err)
					}
				})
				codes[name] = w.Code
				if w.Code < http.StatusBadRequest || strings.Contains(w.Body.String(), "transactions") || w.Header().Get("X-Flow-Sync") != "" {
					t.Errorf("%s change after the suspension: %d %s", name, w.Code, w.Body)
				}
				if err := repo.ResumeMember(t.Context(), f.data.Workspace.ID, member.user.ID); err != nil {
					t.Fatal(err)
				}
			}
			if codes["issue"] != codes["undeliverable"] {
				t.Errorf("refusals differ: %v", codes)
			}
		})
	}
}

// The live stream and its catch-up pages use the same projection.
func TestSyncStreamUndeliverableChangeReadsNoIssue(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := newUndeliverableChangeFixture(t, repo)
			admin := f.principals[0]
			activity := store.RecordDelta{Key: store.RecordKey{Kind: "activities", ID: "activity-1"}, Version: "1"}
			for _, tc := range []struct {
				name    string
				records []store.RecordDelta
				read    bool
			}{{"undeliverable", []store.RecordDelta{f.issue, activity}, false}, {"issue", []store.RecordDelta{f.issue}, true}} {
				change := store.CommittedChange{TxID: "stream-" + tc.name, Seq: "7", Records: tc.records}
				r, reads := countIssueReads(admin.request(f.data.Workspace.URLKey))
				w := httptest.NewRecorder()
				next, more, ok := f.service.writeSyncJournalPage(w, r, f.journal(t, admin, change, nil), 0, false)
				if next != 7 || more || !ok || !strings.Contains(w.Body.String(), change.TxID) {
					t.Fatalf("%s: next=%d more=%t ok=%t %s", tc.name, next, more, ok, w.Body)
				}
				if delivered := strings.Contains(w.Body.String(), f.issue.Key.ID); delivered != tc.read || (reads.Load() > 0) != tc.read {
					t.Errorf("%s: %d issue reads, record delivered=%t", tc.name, reads.Load(), delivered)
				}
			}
		})
	}
}

// A real field edit journals its issue with a history record. The snapshot route
// must drop it without reading the issue and still check access at delivery.
func TestSyncChangesSnapshotUndeliverableEdit(t *testing.T) {
	p := newSyncChangesPair(t)
	workspace := p.data.Workspace.URLKey
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Sync reader", idgen.New("sync-reader-")+"@example.test", "member", p.data.Teams[0].ID, p.private)
	issue := authRequest[domain.Issue](t, p.admin, http.MethodPost, p.host.URL+"/api/issue-records",
		map[string]string{"title": "Edited issue", "teamId": p.private}, workspace, http.StatusCreated)
	pinCreatedIssueAges(t, p.repository, workspace, true, issue.ID)
	start := p.head(t)
	authRequest[domain.Issue](t, p.admin, http.MethodPatch, p.host.URL+"/api/issue-records/"+issue.ID,
		map[string]any{"title": "Edited title", "expectedVersion": issue.Version}, workspace, http.StatusOK)
	journal, err := p.repository.ReadCommittedChanges(t.Context(), p.data.Workspace.ID, start, 1, syncV2DeltaBytes)
	if err != nil || len(journal.Transactions) != 1 {
		t.Fatalf("journal transactions=%d err=%v", len(journal.Transactions), err)
	}
	change := journal.Transactions[0]
	kinds := map[string]bool{}
	for _, record := range change.Records {
		kinds[record.Key.Kind] = true
	}
	if !kinds["issues"] || !kinds[syncIssueHistoryKind] {
		t.Fatalf("a field edit journaled %v", kinds)
	}
	p.refuseRefresh(t)
	query := "limit=1&after=" + start
	var reads *atomic.Int64
	count := func(r *http.Request) {
		var counted *http.Request
		counted, reads = countIssueReads(r)
		*r = *counted
	}
	page := decodeRecorder[syncV2ChangesResponse](t, p.read(t, member, "", query, 1, count), http.StatusOK)
	if len(page.Transactions) != 1 || !reflect.DeepEqual(page.Transactions[0], invalidateCommittedChange(change)) || page.Next != change.Seq {
		t.Errorf("edit was delivered as %+v", page)
	}
	if reads.Load() != 0 {
		t.Errorf("read %d issues for a transaction without records", reads.Load())
	}
	// Access that ends before delivery discards the page.
	left := p.read(t, member, "", query, 2, func(*http.Request) {
		if err := p.repository.SetTeamMembership(t.Context(), p.data.Workspace.ID, p.private, user.ID, "member", false); err != nil {
			t.Fatal(err)
		}
	})
	if left.Code != http.StatusOK || strings.Contains(left.Body.String(), issue.ID) {
		t.Errorf("after leaving the team: %d %s", left.Code, left.Body)
	}
	suspended := p.read(t, member, "", query, 1, func(*http.Request) {
		if err := p.repository.SuspendMember(t.Context(), p.data.Workspace.ID, user.ID); err != nil {
			t.Fatal(err)
		}
	})
	if suspended.Code != http.StatusForbidden || suspended.Header().Get("X-Flow-Sync") != "" || strings.Contains(suspended.Body.String(), "transactions") {
		t.Errorf("after the suspension: %d %s", suspended.Code, suspended.Body)
	}
}
