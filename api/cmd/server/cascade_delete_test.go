package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func TestCascadeDeleteStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	rec, err := telemetry.New(telemetry.Options{Enabled: true, Interval: time.Hour})
	personalCheck(t, err)
	rec.Start()
	defer rec.Close(context.Background())
	for _, n := range []int{1, 5, 1000} {
		for _, route := range []string{"drafts", "projects"} {
			t.Run(fmt.Sprintf("%s/%d", route, n), func(t *testing.T) {
				f := newCascadeDeleteFixture(t, 5, 5, 3)
				target, path := "", "/api/drafts"
				if route == "projects" {
					target, path = "target", "/api/projects/target"
				}
				f.seed(t, n, target, nil)
				s := f.measure(t, rec, path, n)
				t.Logf("%s tx=%d statements=%v", f.db.config.Driver, s.tx, s.queries)
				if s.tx == 0 || s.queries["parent"] == 0 || n == 1 && s.queries["parent"] != 1 {
					t.Fatal("unexpected parent delete count or missing transaction")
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
				r := draftRequest(ctx, f.scalePlatformFixture, f.admin, http.MethodDelete, "/api/drafts", tc.body)
				return f.compareDelete(t, r, tc.status, tc.deleted)
			}
			old := run(store.WithPointCascadeForTesting(t.Context()))
			if got := run(t.Context()); got != old {
				t.Fatal(policyFirstDifference(old, got))
			}
		})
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
	before, initial, history, count := versions(), state(), issues(), len(events())
	head := journalHead(t, repo, ws.ID)
	w := httptest.NewRecorder()
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("DELETE %s: HTTP %d, want %d", r.URL.Path, w.Code, status)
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
	return scaleTriageNormalize(t, []any{w.Code, w.Body.String(), final, ev[count:], page.Transactions}, start)
}
