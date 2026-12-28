package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func indexDeleteTables(t *testing.T, f scaleIssueUpdateFixture) map[string][][]any {
	t.Helper()
	state := map[string][][]any{}
	for table, columns := range map[string]string{
		"issue_search_documents":   "issue_id,content",
		"issue_attachment_records": "issue_id,url_hash",
		"issue_subscriber_records": "issue_id,user_id",
		"issue_permission_records": "issue_id,subject_type,subject_id,role",
		"issue_attribute_records":  "issue_id,field,value",
		"issue_scope_counts":       "scope_type,scope_id,state_id,state_type,priority,archived,total",
		"issue_collection_counts":  "total",
	} {
		state[table] = f.rows(t, "SELECT "+columns+" FROM "+table+" WHERE workspace_key=? ORDER BY "+columns, f.data.Workspace.URLKey)
	}
	// The issue fixture already reads labels, aliases, issue data and field history.
	return state
}

func TestIssueIndexDeleteDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 5)[2:]
	ws := f.data.Workspace
	f.editBaseline = func(d *domain.Bootstrap) {
		pinIssueFixtureAges(false)(d)
		for _, id := range ids {
			row, err := issueByID(d, id)
			personalCheck(t, err)
			row.Labels = []domain.IssueLabel{{ID: "triage-l-public", Name: "Preview crash", Scope: "workspace"}}
		}
	}
	for _, mode := range []string{"commit", "rollback", "refused", "peer"} {
		t.Run(mode, func(t *testing.T) {
			run := func(source string) string {
				t.Helper()
				var head, epoch string
				var eventHead int64
				var peerBody json.RawMessage
				var priorLabels, priorSubscribers [][]any
				versions := map[store.RecordKey]int64{}
				subscribers, labels := 0, 0
				got, started := f.run(t, source, func(s *server) *httptest.ResponseRecorder {
					head = journalHead(t, s.store, ws.ID)
					var err error
					epoch, err = s.store.AuthzEpoch(t.Context(), ws.ID)
					personalCheck(t, err)
					eventHead = issueGoldenHead(t, s.store, ws.URLKey)
					for _, r := range f.rows(t, "SELECT field,record_key,version FROM record_versions WHERE workspace_key=?", ws.URLKey) {
						versions[store.RecordKey{Kind: r[0].(string), ID: r[1].(string)}] = scaleTeamMoveInt(t, r[2])
					}
					before, tables := f.state(t), indexDeleteTables(t, f)
					priorLabels, priorSubscribers = before.IssueLabels, tables["issue_subscriber_records"]
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					expected := map[string]int64{}
					for _, id := range ids {
						expected[id] = 1
					}
					if mode == "refused" {
						expected[ids[0]] = 2
					}
					var peer chan *httptest.ResponseRecorder
					other := f.service
					if mode == "peer" && source == "warm" {
						other = &server{store: openScaleServerTestStore(t, f.reader.config)}
					}
					ctx = store.WithSQLStatementObserver(ctx, func(q string) {
						if strings.HasPrefix(q, "DELETE FROM issue_label_records ") {
							labels++
						}
						if strings.HasPrefix(q, "DELETE FROM issue_subscriber_records ") {
							subscribers++
							if mode == "peer" && peer == nil {
								// The first server already holds every selected issue.
								peer = make(chan *httptest.ResponseRecorder, 1)
								entered := make(chan struct{})
								signal := sync.OnceFunc(func() { close(entered) })
								peerCtx := store.WithSQLStatementObserver(t.Context(), func(string) { signal() })
								go func() {
									defer signal()
									peer <- f.batchRequest(peerCtx, other, f.data.Viewer, nil, ids, map[string]any{"subscriberIds": []string{f.data.Viewer.ID}}, expected, false)
								}()
								<-entered
							}
						}
						if mode == "rollback" && subscribers > 0 && strings.Contains(q, " FROM issue_permission_records ") {
							cancel()
						}
					})
					update := map[string]any{"subscriberIds": []string{}, "labelIds": []string{}}
					w := f.batchRequest(ctx, s, f.data.Viewer, nil, ids, update, expected, false)
					if peer != nil {
						reply := <-peer
						for _, row := range batchConflictRows(t, reply, ids...) {
							if row.Version != 2 || len(row.SubscriberIDs) != 0 {
								t.Fatal("peer did not see committed subscriber removal")
							}
						}
						peerBody = slices.Clone(reply.Body.Bytes())
					}
					if mode == "refused" || mode == "rollback" {
						if mode == "refused" {
							batchConflictRows(t, w, ids[0])
						} else if ctx.Err() == nil || w.Code != 500 {
							t.Fatalf("rollback HTTP %d, context %v", w.Code, ctx.Err())
						}
						if !reflect.DeepEqual(before, f.state(t)) || !reflect.DeepEqual(tables, indexDeleteTables(t, f)) || journalHead(t, s.store, ws.ID) != head {
							t.Fatal("failed edit changed rows or journal")
						}
					} else {
						var issues []domain.Issue
						if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &issues) != nil || len(issues) != len(ids) {
							t.Fatalf("HTTP %d issues=%d", w.Code, len(issues))
						}
						for i, row := range issues {
							if row.ID != ids[i] || row.Version != 2 || len(row.Labels)+len(row.SubscriberIDs) != 0 {
								t.Fatalf("unexpected result for %s", row.ID)
							}
						}
					}
					return w
				})
				want := 1
				if mode == "refused" {
					want = 0
				}
				if subscribers != want || labels != want {
					t.Fatalf("subscriber deletes=%d label deletes=%d want=%d each", subscribers, labels, want)
				}
				page, err := f.repository.ReadCommittedChanges(t.Context(), ws.ID, head, 10, 0)
				if err != nil || page.HasMore || page.ResyncRequired || page.AuthzEpoch != epoch {
					t.Fatalf("journal page: %v", err)
				}
				after := indexDeleteTables(t, f)
				if got.Code == 200 {
					// Compare both physical indexes with the exact selected rows removed.
					check := func(prior, actual [][]any, suffix string) {
						t.Helper()
						want := slices.DeleteFunc(prior, func(row []any) bool {
							return slices.Contains(ids, row[0].(string)) && row[1] == suffix
						})
						if len(prior)-len(want) != len(ids) || !slices.EqualFunc(want, actual, slices.Equal[[]any]) {
							t.Fatalf("unexpected index rows for %s", suffix)
						}
					}
					check(priorLabels, got.State.IssueLabels, "triage-l-public")
					check(priorSubscribers, after["issue_subscriber_records"], f.principals[2].user.ID)
					f.checkIssueGoldenEvents(t, eventHead, got, "issue.batch_updated")
					if len(page.Transactions) != 1 {
						t.Fatalf("journal transactions=%d", len(page.Transactions))
					}
					change := &page.Transactions[0]
					if _, found, err := f.repository.RecordJournalEventSeqForType(t.Context(), ws.ID, change.TxID, "issue.batch_updated"); err != nil || !found {
						t.Fatalf("journal event: %v", err)
					}
					// Compare increments from each reset, including content records.
					if change.AuthzEpoch != epoch || change.Seq != page.Head {
						t.Fatal("unexpected journal epoch or sequence")
					}
					change.TxID, change.Seq, change.AuthzEpoch = "", "", ""
					var changed []string
					for i, delta := range change.Records {
						version, deleted, err := f.repository.RecordVersion(t.Context(), ws.URLKey, delta.Key)
						if err != nil || version != delta.Version || deleted != delta.Deleted {
							t.Fatalf("journal version for %v: %v", delta.Key, err)
						}
						n, err := strconv.ParseInt(version, 10, 64)
						personalCheck(t, err)
						change.Records[i].Version = strconv.FormatInt(n-versions[delta.Key], 10)
						if delta.Key.Kind == "issues" {
							if delta.Deleted || n != versions[delta.Key]+1 {
								t.Fatalf("issue version for %v", delta.Key)
							}
							changed = append(changed, delta.Key.ID)
						}
					}
					slices.Sort(changed)
					if !slices.Equal(changed, ids) {
						t.Fatalf("journal issues=%v", changed)
					}
				} else {
					f.checkIssueGoldenEvents(t, eventHead, got)
					if len(page.Transactions) != 0 {
						t.Fatal("unexpected committed transaction")
					}
				}
				return scaleIssueUpdateNormalize(t, []any{got, after, page.Transactions, peerBody}, started)
			}
			warm, reopened := run("warm"), run("reopened")
			if warm != reopened {
				t.Fatal(policyFirstDifference(warm, reopened))
			}
		})
	}
}
