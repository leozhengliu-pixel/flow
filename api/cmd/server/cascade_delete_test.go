package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestCascadeDeleteStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	for _, n := range []int{1, 5, 1000} {
		for _, route := range []string{"drafts", "projects"} {
			t.Run(fmt.Sprintf("%s/%d", route, n), func(t *testing.T) {
				f := newCascadeDeleteFixture(t, 5, 5, 3)
				target, path := "", "/api/drafts"
				if route == "projects" {
					target, path = "target", "/api/projects/target"
				}
				f.seed(t, n, target, nil)
				s := f.measure(t, path, n, true)
				t.Logf("%s tx=%d statements=%v", f.db.config.Driver, s.tx, s.queries)
				want := n
				if route == "projects" {
					want = (n + 31) / 32
				}
				if s.tx == 0 || s.queries["parent"] != want {
					t.Errorf("draft deletes=%d, want %d", s.queries["parent"], want)
				}
				// SQLite can finish small commits in its SQL trigger.
				if f.db.config.Driver == "sqlite" && n <= 5 && s.queries["omitted"] == 0 {
					if s.queries["revision"] != 0 {
						t.Error("unexpected Go checkpoint update")
					}
					return
				}
				if got := s.queries["revision"]; got != 1 {
					t.Errorf("draft revision updates=%d, want 1", got)
				}
				for _, group := range []string{"omitted", "catalog", "relations"} {
					if got := s.queries[group]; got != n {
						t.Errorf("%s statements=%d, want %d", group, got, n)
					}
				}
			})
		}
	}
}

func TestCascadeDeleteDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	for _, tc := range []struct {
		name, body      string
		status, deleted int
	}{
		{"clear", "", 204, 145},
		{"selected", `{"revisions":{"draft-0002":"2026-01-01T00:00:00Z","draft-0005":"2026-01-01T00:00:00Z","keep":"old"}}`, 204, 2},
		{"conflict", `{"revisions":{"draft-0002":"2026-01-01T00:00:00Z","draft-0005":"old"}}`, 409, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCascadeDeleteFixture(t, 5, 5, 3)
			run := func(ctx context.Context) string {
				f.seed(t, 145, "", nil)
				if tc.name == "clear" {
					// Include an omitted key on each side of the journal page boundary.
					for _, q := range []string{
						"UPDATE metadata_catalog SET omitted=1 WHERE workspace_key=? AND field='drafts' AND record_key IN ('draft-0001','draft-0145')",
						"UPDATE metadata_catalog_collections SET omissions=2 WHERE workspace_key=? AND field='drafts'",
					} {
						_, err := f.db.sqlDB(t).ExecContext(t.Context(), pinnedRequestRebind(f.db.config.Driver, q), f.data.Workspace.URLKey)
						personalCheck(t, err)
					}
				}
				r := draftRequest(ctx, f.scalePlatformFixture, f.admin, http.MethodDelete, "/api/drafts", tc.body)
				answer := f.compareDelete(t, r, tc.status, tc.deleted)
				if tc.name == "clear" {
					rows := f.db.query(t, "SELECT omissions FROM metadata_catalog_collections WHERE workspace_key=? AND field='drafts'", f.data.Workspace.URLKey)
					defer rows.Close()
					var n int
					if !rows.Next() || rows.Scan(&n) != nil || n != 0 {
						t.Fatalf("remaining draft omissions=%d: %v", n, rows.Err())
					}
				}
				return answer
			}
			old := run(store.WithPointCascadeForTesting(t.Context()))
			if got := run(t.Context()); got != old {
				t.Fatal(policyFirstDifference(old, got))
			}
		})
	}
	for _, kind := range []string{"project", "initiative"} {
		for _, mode := range []string{"delete", "rollback", "unauthenticated"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				f := newCascadeDeleteFixture(t, 5, 5, 3)
				run := func(point bool) string {
					ctx := t.Context()
					if point {
						ctx = store.WithPointCascadeForTesting(ctx)
					}
					target := ""
					if kind == "project" {
						target = "target"
					}
					f.seed(t, 67, target, func(d *domain.Bootstrap) {
						d.Trash = []domain.TrashEntry{}
						if kind == "initiative" {
							d.Initiatives = []domain.Initiative{{ID: "target", Name: "Target", LeadTeamID: f.data.Teams[0].ID}, {ID: "child", Name: "Child", LeadTeamID: f.data.Teams[0].ID, ParentInitiativeIDs: []string{"target"}}}
							d.Projects[0].Initiatives = []string{"target"}
						} else {
							d.Projects[0].DependencyIDs = []string{"target"}
						}
						for i := 1; i < len(d.Drafts); i++ {
							d.Drafts[i].Type, d.Drafts[i].ResourceID = kind, "target"
						}
						d.Favorites = nil
						d.Subscriptions = nil
						d.ProjectRelations = nil
						d.InitiativeRelations = nil
						for i := range 3 {
							user := f.data.Viewer.ID
							if i > 0 {
								user = fmt.Sprintf("%s-member%d", f.data.Workspace.URLKey, i-1)
							}
							id := fmt.Sprint(i)
							d.Favorites = append(d.Favorites, domain.Favorite{ID: "favorite-" + id, UserID: user, ResourceType: kind, ResourceID: "target"})
							d.Subscriptions = append(d.Subscriptions, domain.Subscription{ID: "subscription-" + id, UserID: user, ResourceType: kind, ResourceID: "target"})
							if kind == "project" {
								d.ProjectRelations = append(d.ProjectRelations, domain.ProjectRelation{ID: "relation-" + id, ProjectID: "target", RelatedProjectID: d.Projects[i].ID, Type: "related"})
							} else {
								other := "peer-" + id
								d.Initiatives = append(d.Initiatives, domain.Initiative{ID: other, Name: other, LeadTeamID: f.data.Teams[0].ID})
								d.InitiativeRelations = append(d.InitiativeRelations, domain.InitiativeRelation{ID: "relation-" + id, InitiativeID: other, RelatedInitiativeID: "target", Type: "related"})
							}
						}
					})
					var mu sync.Mutex
					deletes := map[string]int{}
					ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
						if !strings.HasPrefix(q, "DELETE FROM workspace_metadata_records ") || len(args) < 3 {
							return
						}
						field, _ := args[1].(string)
						mu.Lock()
						defer mu.Unlock()
						deletes[field]++
					})
					var pages []int
					ctx = store.WithProjectRecordPageObserver(ctx, func(field string, page int) error {
						if field == "drafts" {
							pages = append(pages, page)
							if mode == "rollback" && page == 2 {
								return errors.New("stop on second draft page")
							}
						}
						return nil
					})
					r := draftRequest(ctx, f.scalePlatformFixture, f.admin, http.MethodDelete, "/api/"+kind+"s/target", "")
					want, status, drops := []int{1, 2, 3}, 204, 67
					switch mode {
					case "rollback":
						want, status, drops = []int{1, 2}, 500, 0
					case "unauthenticated":
						r.Header.Del("Cookie")
						want, status, drops = nil, 401, 0
					}
					answer := f.compareDelete(t, r, status, drops)
					if !reflect.DeepEqual(pages, want) {
						t.Fatalf("draft pages %v, want %v", pages, want)
					}
					if mode == "delete" {
						mu.Lock()
						defer mu.Unlock()
						for field, rows := range map[string]int{"drafts": 67, "favorites": 3, "subscriptions": 3, kind + "Relations": 3} {
							expected := rows
							if !point {
								expected = (rows + 31) / 32
							}
							if deletes[field] != expected {
								t.Errorf("point=%t %s deletes=%d, want %d", point, field, deletes[field], expected)
							}
						}
					}
					return answer
				}
				old := run(true)
				if got := run(false); got != old {
					t.Fatal(policyFirstDifference(old, got))
				}
			})
		}
	}
}

func TestCascadeDeleteMixedProjectRollback(t *testing.T) {
	useProductionAggregateLookups(t)
	f := newCascadeDeleteFixture(t, 0, 5, 3)
	const target = "cascade-project-0000"
	f.seedIssues(t, 33, &domain.ProjectSummary{ID: target, Name: target})
	f.seed(t, 67, target, nil)

	// compareDelete covers canonical rows, trash, issue history, counts,
	// versions and journal entries. Also compare the full catalog and
	// pending work with the seed, including opaque revisions.
	ws := f.data.Workspace
	read := (&scaleTriageWriterFixture{reader: f.db}).rows
	snapshot := func() map[string][][]any {
		return map[string][][]any{
			"dirty rows":     read(t, "SELECT tx_id,field,record_key,source FROM record_journal_dirty WHERE workspace_key=? ORDER BY tx_id,field,record_key", ws.URLKey),
			"catalog":        read(t, "SELECT * FROM metadata_catalog WHERE workspace_key=? ORDER BY field,record_key", ws.URLKey),
			"relations":      read(t, "SELECT * FROM metadata_catalog_relations WHERE workspace_key=? ORDER BY field,record_key,relation,value_hash", ws.URLKey),
			"checkpoints":    read(t, "SELECT * FROM metadata_catalog_collections WHERE workspace_key=? ORDER BY field", ws.URLKey),
			"events":         read(t, "SELECT id,event_type,aggregate_id,payload,previous_values FROM domain_events WHERE workspace_id=? ORDER BY id", ws.ID),
			"pending events": read(t, "SELECT tx_id,event_id FROM record_journal_event_pending WHERE workspace_id=? ORDER BY event_id", ws.ID),
		}
	}
	before := snapshot()
	for _, point := range []bool{true, false} {
		ctx := t.Context()
		wantDeletes := int32(2)
		if point {
			ctx = store.WithPointCascadeForTesting(ctx)
			wantDeletes = 64
		}
		var deletes atomic.Int32
		ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, "DELETE FROM workspace_metadata_records ") && len(args) >= 3 && args[1] == "drafts" {
				deletes.Add(1)
			}
		})
		var pages []string
		ctx = store.WithProjectRecordPageObserver(ctx, func(field string, page int) error {
			if field == "issues" || field == "drafts" {
				pages = append(pages, fmt.Sprintf("%s/%d", field, page))
			}
			if field == "drafts" && page == 2 {
				return errors.New("stop after second draft page")
			}
			return nil
		})
		r := draftRequest(ctx, f.scalePlatformFixture, f.admin, http.MethodDelete, "/api/projects/"+target, "")
		f.compareDelete(t, r, http.StatusInternalServerError, 0)
		if !reflect.DeepEqual(pages, []string{"issues/1", "issues/2", "drafts/1", "drafts/2"}) || deletes.Load() != wantDeletes {
			t.Fatalf("point=%t pages=%v draft deletes=%d, want %d", point, pages, deletes.Load(), wantDeletes)
		}
		for name, rows := range snapshot() {
			if !reflect.DeepEqual(before[name], rows) {
				t.Fatalf("point=%t rollback changed %s", point, name)
			}
		}
	}
}

// Both runs use the same workspace. Compare increments from each seed,
// retaining record order, tombstones and the event-to-journal association.
func (f cascadeDeleteFixture) compareDelete(t *testing.T, r *http.Request, status, deleted int) string {
	t.Helper()
	ctx, ws, repo := t.Context(), f.data.Workspace, f.repository
	read := (&scaleTriageWriterFixture{reader: f.db}).rows
	versions := func() map[store.RecordKey][2]int64 {
		rows := f.db.query(t, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=?", ws.URLKey)
		defer rows.Close()
		out := make(map[store.RecordKey][2]int64)
		for rows.Next() {
			var k store.RecordKey
			var v, d int64
			personalCheck(t, rows.Scan(&k.Kind, &k.ID, &v, &d))
			out[k] = [2]int64{v, d}
		}
		personalCheck(t, rows.Err())
		return out
	}
	state := func() any {
		return []any{
			read(t, `SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('drafts','projects','initiatives','favorites','subscriptions','projectRelations','initiativeRelations','trash') ORDER BY field,collection_order,record_key`, ws.URLKey),
			read(t, `SELECT field,record_key,omitted FROM metadata_catalog WHERE workspace_key=? AND field IN ('drafts','projects','initiatives','favorites','subscriptions','projectRelations','initiativeRelations','trash') ORDER BY field,record_key`, ws.URLKey),
			read(t, `SELECT field,phase,omissions FROM metadata_catalog_collections WHERE workspace_key=? AND field IN ('drafts','projects','initiatives','favorites','subscriptions','projectRelations','initiativeRelations','trash') ORDER BY field`, ws.URLKey),
		}
	}
	issues := func() any {
		return []any{
			read(t, "SELECT id,data FROM issue_records WHERE workspace_key=? ORDER BY id", ws.URLKey),
			read(t, "SELECT kind,resource_id,id,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id", ws.URLKey),
			read(t, "SELECT scope_type,scope_id,state_id,state_type,priority,archived,total FROM issue_scope_counts WHERE workspace_key=? ORDER BY scope_type,scope_id,state_id,state_type,priority,archived", ws.URLKey),
		}
	}
	events := func() [][]any {
		return read(t, `SELECT id,event_type,aggregate_id,payload,previous_values FROM domain_events WHERE workspace_id=? AND event_type IN ('drafts.deleted','project.deleted','initiative.deleted') ORDER BY created_at,id`, ws.ID)
	}
	q := store.PageRequest{Kind: "drafts", Limit: 1}
	first, err := repo.ReadMetadataCatalogPage(ctx, ws.URLKey, q)
	if err != nil || first.Revision == "" || first.Next == "" {
		t.Fatalf("missing initial draft revision or cursor: %v", err)
	}
	q.Cursor = first.Next
	second, err := repo.ReadMetadataCatalogPage(ctx, ws.URLKey, q)
	personalCheck(t, err)
	before, initial, history, count := versions(), state(), issues(), len(events())
	head := journalHead(t, repo, ws.ID)
	r.Header.Set("X-Request-ID", "cascade-delete-comparison")
	w := httptest.NewRecorder()
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("DELETE %s: HTTP %d, want %d", r.URL.Path, w.Code, status)
	}
	next, err := repo.ReadMetadataCatalogPage(ctx, ws.URLKey, q)
	if deleted > 0 {
		if !errors.Is(err, store.ErrMetadataCursor) {
			t.Fatalf("expected a stale draft cursor: %v", err)
		}
		q.Cursor = ""
		current, err := repo.ReadMetadataCatalogPage(ctx, ws.URLKey, q)
		if err != nil || current.Revision == "" || current.Revision == first.Revision {
			t.Fatalf("expected a new draft revision: %v", err)
		}
	} else if err != nil || next.Revision != first.Revision || !reflect.DeepEqual(next, second) {
		t.Fatalf("draft revision or continuation changed: %v", err)
	}
	page, err := repo.ReadCommittedChanges(ctx, ws.ID, head, 100, 0)
	personalCheck(t, err)
	after, final, ev := versions(), state(), events()
	if page.ResyncRequired || page.HasMore || !reflect.DeepEqual(history, issues()) {
		t.Fatal("incomplete journal or changed unrelated issues, history or counts")
	}
	if status != 204 {
		if len(ev) != count || len(page.Transactions) != 0 || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(initial, final) {
			t.Fatal("refusal persisted changes")
		}
	} else {
		if len(ev) != count+1 || len(page.Transactions) != 1 {
			t.Fatalf("new events=%d journal entries=%d", len(ev)-count, len(page.Transactions))
		}
		change := &page.Transactions[0]
		seq, err := repo.RecordJournalEventSeq(ctx, ev[count][0].(string))
		personalCheck(t, err)
		epoch, err := repo.AuthzEpoch(ctx, ws.ID)
		personalCheck(t, err)
		if seq != change.Seq || epoch != change.AuthzEpoch {
			t.Fatal("journal event or authorization epoch mismatch")
		}
		change.Seq, change.TxID, change.AuthzEpoch = "", "", ""
		drops := 0
		for i := range change.Records {
			d := &change.Records[i]
			got := after[d.Key]
			if got[0] <= before[d.Key][0] || d.Version != strconv.FormatInt(got[0], 10) || d.Deleted != (got[1] != 0) {
				t.Fatalf("version mismatch for %v", d.Key)
			}
			if d.Key.Kind == "drafts" && d.Deleted {
				drops++
			}
			d.Version = strconv.FormatInt(got[0]-before[d.Key][0], 10)
			before[d.Key] = got
		}
		if drops != deleted || !reflect.DeepEqual(before, after) {
			t.Fatalf("journal differs from stored versions, draft deletes=%d want %d", drops, deleted)
		}
	}
	if deleted > 0 && strings.HasSuffix(r.URL.Path, "/target") {
		rows := read(t, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='trash'", ws.URLKey)
		var entry domain.TrashEntry
		if len(rows) != 1 {
			t.Fatalf("trash rows=%d", len(rows))
		}
		personalCheck(t, json.Unmarshal([]byte(rows[0][0].(string)), &entry))
		links := entry.Links
		if links == nil || len(links.Drafts) != deleted || len(links.Favorites) != 3 || len(links.Subscriptions) != 3 || len(links.ProjectRelations)+len(links.InitiativeRelations) != 3 {
			t.Fatal("incomplete restore links")
		}
		for i, d := range links.Drafts {
			if d.ID != fmt.Sprintf("draft-%04d", deleted-i) {
				t.Fatalf("restore draft %d=%s", i, d.ID)
			}
		}
	}
	return scaleTriageNormalize(t, []any{w.Code, w.Body.String(), final, ev[count:], page.Transactions}, start)
}
