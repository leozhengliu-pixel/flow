package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestPostgresProjectLinkStartup(t *testing.T) {
	s := openPreparationDatabase(t, projectLinkDatabase(t))
	defer s.Close()
	tx, err := s.db.BeginTx(t.Context(), metadataReadOptions(s.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	e := saveLinksEdit(s, "w", domain.Document{ID: "doc"}, copyStamp{})
	defer e.owner.Close()
	var q string
	ctx := WithSQLStatementObserver(t.Context(), func(query string) { q = query })
	if _, err := e.reverseProjects(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(q, "flow_project_resource_keys(") {
		t.Fatalf("expected indexed lookup, got %s", q)
	}
}

func checkProjectLinks(t *testing.T, s *SQLiteStore, tx *sqlTx, ws, id string, want ...string) {
	t.Helper()
	e := saveLinksEdit(s, ws, domain.Document{ID: id}, copyStamp{})
	defer e.owner.Close()
	got, err := e.reverseProjects(t.Context(), tx)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("workspace %q document %.40q: got %q, want %q, error %v", ws, id, got, want, err)
	}
}

func TestPostgresProjectLinkTransactions(t *testing.T) {
	f := openJournalScaleDatabase(t, projectLinkDatabase(t))
	s, ws := f.SQLiteStore, f.data.Workspace.URLKey
	ctx := t.Context()
	begin := func(options *sql.TxOptions) *sqlTx {
		tx, err := s.db.BeginTx(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { tx.Rollback() })
		return tx
	}
	write := func(tx *sqlTx, id string) {
		p := domain.Project{ID: "p", Name: "Linked", TeamIDs: []string{f.data.Teams[0].ID}}
		if id != "" {
			p.Resources = []domain.ProjectResource{{ID: id}}
		}
		journalScalePut(t, tx, ws, "projects", "p", p)
	}
	commit := func(tx *sqlTx) {
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := begin(s.writeSnapshotOptions())
	reader := begin(s.recordTxOptions())
	checkProjectLinks(t, s, snapshot, ws, "a")
	writer := begin(nil)
	write(writer, "a")
	checkProjectLinks(t, s, writer, ws, "a", "p")
	checkProjectLinks(t, s, reader, ws, "a")
	commit(writer)
	checkProjectLinks(t, s, reader, ws, "a", "p")
	checkProjectLinks(t, s, snapshot, ws, "a")
	writer = begin(nil)
	write(writer, "b")
	checkProjectLinks(t, s, writer, ws, "a")
	checkProjectLinks(t, s, writer, ws, "b", "p")
	checkProjectLinks(t, s, reader, ws, "a", "p")
	commit(writer)
	checkProjectLinks(t, s, reader, ws, "a")
	checkProjectLinks(t, s, reader, ws, "b", "p")
	writer = begin(nil)
	write(writer, "")
	checkProjectLinks(t, s, writer, ws, "b")
	checkProjectLinks(t, s, reader, ws, "b", "p")
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	checkProjectLinks(t, s, reader, ws, "b", "p")
	writer = begin(nil)
	write(writer, "")
	commit(writer)
	checkProjectLinks(t, s, reader, ws, "b")
}

func TestPostgresProjectLinkRename(t *testing.T) {
	f := openJournalScaleDatabase(t, projectLinkDatabase(t))
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "workspace fixture")
	old := f.data.Workspace
	next := old
	next.URLKey += "-moved"
	p := domain.Project{ID: "linked", Name: "Linked", TeamIDs: []string{f.data.Teams[0].ID},
		Resources: []domain.ProjectResource{{ID: "doc", Type: "document", URL: "/" + old.URLKey + "/document/slug"}}}
	if err := f.MutateWorkspace(ctx, old.URLKey, "project.created", p.ID, nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.UpdateWorkspace(ctx, old.URLKey, next); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.UpdateWorkspace(ctx, next.URLKey, old); err != nil {
			t.Error(err)
		}
	}()
	tx, err := f.db.BeginTx(ctx, f.writeSnapshotOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	checkProjectLinks(t, f.SQLiteStore, tx, old.URLKey, "doc")
	checkProjectLinks(t, f.SQLiteStore, tx, next.URLKey, "doc", p.ID)
}

// Explain the protocol statement executed by preparation. Make the live
// decoder reject a noncandidate whose history contains the target bytes.
func TestPostgresProjectLinkPlan(t *testing.T) {
	s := openPreparationDatabase(t, projectLinkDatabase(t))
	defer s.Close()
	ctx := t.Context()
	db := s.db.DB
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data)
		SELECT 'w','projects','p'||i,i,convert_to(jsonb_build_object(
			'name','contains doc','resources',jsonb_build_array(jsonb_build_object('id','doc'||i)))::text,'UTF8')
		FROM generate_series(1,2000) i`)
	exec(`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES ('w','projects','match',0,convert_to('{"resources":[{"id":"doc"}]}','UTF8'))`)
	exec("ANALYZE workspace_metadata_records")
	exec(`CREATE OR REPLACE FUNCTION flow_utf8(d bytea) RETURNS text LANGUAGE plpgsql STABLE AS $$
	BEGIN
		IF position('contains doc' in convert_from(d,'UTF8')) > 0 THEN
			RAISE EXCEPTION 'decoded unrelated project';
		END IF;
		RETURN convert_from(d,'UTF8');
	END $$`)
	tx, err := s.db.BeginTx(ctx, s.writeSnapshotOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	e := saveLinksEdit(s, "w", domain.Document{ID: "doc"}, copyStamp{})
	defer e.owner.Close()
	var q string
	observed := WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "flow_project_resource_keys(") {
			q = rewriteSQL(query, "postgres")
		}
	})
	got, _, err := e.prepareReverseProjects(observed, tx, nil, nil)
	if err != nil || !slices.Equal(got, []string{"match"}) {
		t.Fatalf("keys=%q err=%v", got, err)
	}
	var execute string
	if err := tx.Tx.QueryRowContext(ctx, `SELECT format('EXECUTE %I(%L,%L,%L)',name,'w','doc','doc')
		FROM pg_prepared_statements WHERE NOT from_sql AND statement=$1`, q).Scan(&execute); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := tx.Tx.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+execute).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	plan := string(raw)
	if !strings.Contains(plan, "project_resource_gin") || strings.Contains(plan, "Seq Scan") || strings.Contains(plan, "workspace_metadata_records_pkey") || strings.Contains(plan, "workspace_metadata_order_idx") {
		t.Fatalf("project lookup plan: %s", plan)
	}
}

func TestPostgresProjectLinkEquality(t *testing.T) {
	s := projectLinkRecords(t)
	ctx := t.Context()
	db := s.db.DB
	put := func(ws, key, body string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data)
			VALUES ($1,'projects',$2,0,$3)`, ws, key, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	long := strings.Repeat("文", 4096)
	for i, body := range []string{
		`{"resources":[{"id":"A","type":"document","url":"/w/document/slug"},{"id":"A"}]}`,
		`{"resources":[{"id":"\u0041","type":"link","url":"https://example.org/w/document/slug"}]}`,
		`{"resources":[{"id":"a"},{"id":"A "},{"id":"文é"},{"id":"a\"b"},{"id":"` + long + `"}]}`,
		`{"resources":[{"id":"old","id":"A"}]}`,
		`{"resources":[{"id":"old"}],"resources":[{"id":"A"}]}`,
		`{"resources":"[{\"id\":\"wrapped\"}]"}`,
		`{}`, `{"resources":null}`, `{"resources":{"id":"A"}}`, `{"resources":["A"]}`,
		`{"resources":[{"id":42},{"id":null},{"url":"/w/document/A"}]}`,
		`{"resources":[{"id":"A\u0000"}]}`,
		`{"resources":[{"id":"A"}],"title":"\u0000"}`,
		`{"resources":[` + strings.Repeat(`{"id":"other"},`, 4096) + `{"id":"A"}]}`,
	} {
		put("w", fmt.Sprintf("p%d", i), body)
	}
	put("other", "p0", `{"resources":[{"id":"foreign"}]}`)
	for i := range 75 {
		var resources []domain.ProjectResource
		for j := range 90 {
			resources = append(resources, domain.ProjectResource{ID: fmt.Sprintf("doc-%d", (j+i)%100), Type: "file"})
		}
		raw, err := json.Marshal(domain.Project{Resources: resources})
		if err != nil {
			t.Fatal(err)
		}
		put("w", fmt.Sprintf("generated-%d", i), string(raw))
	}
	ids := []string{"A", "a", "A ", "A\x00", "old", "文é", `a"b`, long, "wrapped", "42", "absent", "doc-50", "doc-99", "foreign"}
	lookup := func() [][]string {
		t.Helper()
		tx, err := s.db.BeginTx(ctx, s.writeSnapshotOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var all [][]string
		for _, id := range ids {
			e := saveLinksEdit(s, "w", domain.Document{ID: id}, copyStamp{})
			got, err := e.reverseProjects(ctx, tx)
			e.owner.Close()
			if err != nil {
				t.Fatalf("%.40q: %v", id, err)
			}
			all = append(all, got)
		}
		checkProjectLinks(t, s, tx, "other", "foreign", "p0")
		checkProjectLinks(t, s, tx, "other", "A")
		return all
	}
	want := lookup()
	if err := s.ensureProjectLinkIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if !s.db.projectLinkIndex {
		t.Fatal("index unavailable")
	}
	for i, got := range lookup() {
		if !slices.Equal(got, want[i]) {
			t.Errorf("%.40q: got %q, want %q", ids[i], got, want[i])
		}
	}
	for i, n := range []int{6, 1, 1, 1, 0, 1, 1, 1, 1, 0, 0, 65, 65, 0} {
		if len(want[i]) != n {
			t.Errorf("reference %.40q matched %d projects, want %d", ids[i], len(want[i]), n)
		}
	}
}

func TestPostgresProjectLinkRestart(t *testing.T) {
	config := projectLinkDatabase(t)
	ctx := t.Context()
	open := func() *SQLiteStore {
		t.Helper()
		s := openPreparationDatabase(t, config)
		t.Cleanup(func() { s.Close() })
		if !s.db.projectLinkIndex {
			t.Fatal("startup did not verify project links")
		}
		return s
	}
	s := open()
	exec := func(q string) {
		t.Helper()
		if _, err := s.db.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	oid := func() int64 {
		var n int64
		if err := s.db.DB.QueryRowContext(ctx, `SELECT 'project_resource_gin'::regclass::oid::bigint`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	first := oid()
	s.Close()
	s = open()
	if oid() != first {
		t.Fatal("rebuilt a valid index")
	}
	exec("DROP INDEX project_resource_gin")
	exec(`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data)
		SELECT 'w','projects','p'||i,i,convert_to('{"resources":[{"id":"doc"}]}','UTF8') FROM generate_series(1,2) i`)
	_, err := s.db.DB.ExecContext(ctx, `CREATE UNIQUE INDEX CONCURRENTLY project_resource_gin ON workspace_metadata_records(field)`)
	var state interface{ SQLState() string }
	if !errors.As(err, &state) || state.SQLState() != "23505" {
		t.Fatalf("expected duplicate fields, got %v", err)
	}
	var valid bool
	if err := s.db.DB.QueryRowContext(ctx, "SELECT indisvalid FROM pg_index WHERE indexrelid='project_resource_gin'::regclass").Scan(&valid); err != nil || valid {
		t.Fatalf("invalid index setup: valid=%v err=%v", valid, err)
	}
	// Remove fixture rows before the unrelated startup workspace checks.
	exec("DELETE FROM workspace_metadata_records WHERE workspace_key='w'")
	for _, change := range []string{"", "ALTER INDEX project_resource_gin SET (fastupdate=on)",
		`CREATE OR REPLACE FUNCTION flow_project_resource_keys(workspace text,body bytea) RETURNS bytea[] IMMUTABLE STRICT LANGUAGE plpgsql SET search_path=pg_catalog,pg_temp COST 1000 AS $$ BEGIN RETURN '{}'::bytea[]; END $$`,
		"DROP INDEX project_resource_gin"} {
		old := oid()
		if change != "" {
			exec(change)
		}
		s.Close()
		s = open()
		if oid() == old {
			t.Fatalf("index unchanged after %q", change)
		}
	}
}

func TestPostgresProjectLinkConcurrentStartup(t *testing.T) {
	config := projectLinkDatabase(t)
	type result struct {
		store *SQLiteStore
		err   error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			s, err := OpenDatabase(config)
			results <- result{s, err}
		}()
	}
	close(start)
	for range 2 {
		r := <-results
		if r.err != nil {
			t.Error(r.err)
			continue
		}
		defer r.store.Close()
		if !r.store.db.projectLinkIndex {
			t.Error("index unavailable after concurrent startup")
		}
	}
}

func TestPostgresProjectLinkRestricted(t *testing.T) {
	s := projectLinkRecords(t)
	ctx := t.Context()
	s.db.SetMaxOpenConns(1)
	for _, q := range []string{
		`INSERT INTO workspace_metadata_records VALUES ('w','projects','p',0,convert_to('{"resources":[{"id":"doc"}]}','UTF8'))`,
		"SET ROLE pg_read_all_data",
	} {
		if _, err := s.db.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ensureProjectLinkIndex(ctx); err != nil || s.db.projectLinkIndex {
		t.Fatalf("restricted startup: ready=%v error=%v", s.db.projectLinkIndex, err)
	}
	tx, err := s.db.BeginTx(ctx, s.writeSnapshotOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	checkProjectLinks(t, s, tx, "w", "doc", "p")
}

func TestPostgresProjectLinkDamaged(t *testing.T) {
	s := projectLinkRecords(t)
	ctx := t.Context()
	db := s.db.DB
	invalid := string([]byte{0xff})
	large := strings.Repeat("x", 16<<20)
	bodies := []string{
		`{"resources":[{"id":"doc"}],"name":"\u0000"}`,
		`{"resources":"[{\"id\":\"doc\"}]","name":"` + invalid + `"}`,
		`{"resources":[{"id":"doc"}],"extra":` + strings.Repeat("[", 9000) + "0" + strings.Repeat("]", 9000) + "}",
		`{"resources":[` + strings.Repeat(`{"id":42},`, 4096) + `{"id":"doc"}]}`,
		`{"resources":"[{\"id\":\"doc\"}]","name":"` + large + `"}`,
		`{"resources":[{"id":"doc"}],`,
		`{"resources":[null,{"id":42},{"id":"doc","id":null},{"ID":"doc"}],"name":"` + invalid + `"}`,
		`{"resources":[{"id":"doc"}],"resources":{},"name":"\u0000"}`,
		`{"name":"` + large + `\u0000","resources":[{"id":"doc"}],"RESOURCES":[]}`,
		`{"name":"broken",`,
	}
	if s.metadataResidency == nil {
		t.Fatal("missing metadata budget")
	}
	defer s.SetMetadataWorkLimitForTesting(1 << 20)()
	for pass := range 2 {
		for i, body := range bodies {
			if _, err := db.ExecContext(ctx, `INSERT INTO workspace_metadata_records VALUES ('w','projects',$1,0,$2)`, fmt.Sprint(i), []byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		if pass == 0 {
			if err := s.ensureProjectLinkIndex(ctx); err != nil || !s.db.projectLinkIndex {
				t.Fatalf("build: %v", err)
			}
		}
		var marked int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM workspace_metadata_records
			WHERE flow_project_resource_keys(workspace_key,data)=flow_project_resource_keys('w',convert_to('{','UTF8'))
			AND flow_project_resource_keys(workspace_key,data)<>flow_project_resource_keys('other',data)
			AND cardinality(flow_project_resource_keys(workspace_key,data))=1`).Scan(&marked); err != nil || marked != len(bodies)-2 {
			t.Fatalf("marked %d, want %d, err=%v", marked, len(bodies)-2, err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		s.MetadataWorkPeakForTesting()
		checkProjectLinks(t, s, tx, "w", "absent")
		if peak := s.MetadataWorkPeakForTesting(); peak < metadataRecordChunkBytes || s.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("fallback peak=%d retained=%d", peak, s.MetadataWorkUsedForTesting())
		}
		checkProjectLinks(t, s, tx, "w", "doc", "0", "1", "2", "3", "4", "8")
		if _, err := tx.Tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET workspace_key='moved' WHERE workspace_key='w'"); err != nil {
			t.Fatal(err)
		}
		checkProjectLinks(t, s, tx, "w", "doc")
		checkProjectLinks(t, s, tx, "moved", "doc", "0", "1", "2", "3", "4", "8")
		if _, err := tx.Tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records"); err != nil {
			t.Fatal(err)
		}
		checkProjectLinks(t, s, tx, "moved", "doc")
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}
