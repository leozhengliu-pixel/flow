package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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
	if q != s.db.projectLinkQuery || !strings.Contains(q, "flow_project_resource_keys_v1(") {
		t.Fatalf("expected indexed lookup, got %s", q)
	}
}

func checkProjectLinks(t *testing.T, s *SQLiteStore, tx *sqlTx, ws, id string, want ...string) {
	t.Helper()
	if s.db.projectLinkQuery == "" {
		t.Fatal("expected verified project link index")
	}
	checkProjectQuery(t, s, tx, s.db.projectLinkQuery, ws, id, want...)
}

func checkProjectQuery(t *testing.T, s *SQLiteStore, tx *sqlTx, query, ws, id string, want ...string) {
	t.Helper()
	e := saveLinksEdit(s, ws, domain.Document{ID: id}, copyStamp{})
	defer e.owner.Close()
	var q string
	ctx := WithSQLStatementObserver(t.Context(), func(sql string) { q = sql })
	got, err := e.reverseProjects(ctx, tx)
	if q != query {
		t.Fatalf("unexpected lookup: %s", q)
	}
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
		if query != "" && query == s.db.projectLinkQuery {
			q = query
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
	if !strings.Contains(plan, "project_resource_gin_v1") || strings.Contains(plan, "Seq Scan") || strings.Contains(plan, "workspace_metadata_records_pkey") || strings.Contains(plan, "workspace_metadata_order_idx") {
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
	lookup := func(query string) [][]string {
		t.Helper()
		tx, err := s.db.BeginTx(ctx, s.writeSnapshotOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var all [][]string
		for _, id := range ids {
			e := saveLinksEdit(s, "w", domain.Document{ID: id}, copyStamp{})
			var q string
			got, err := e.reverseProjects(WithSQLStatementObserver(ctx, func(sql string) { q = sql }), tx)
			e.owner.Close()
			if q != query {
				t.Fatalf("unexpected lookup: %s", q)
			}
			if err != nil {
				t.Fatalf("%.40q: %v", id, err)
			}
			all = append(all, got)
		}
		checkProjectQuery(t, s, tx, query, "other", "foreign", "p0")
		checkProjectQuery(t, s, tx, query, "other", "A")
		return all
	}
	want := lookup(postgresProjectScan)
	if err := s.ensureProjectLinkIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if s.db.projectLinkQuery == "" {
		t.Fatal("index unavailable")
	}
	for i, got := range lookup(s.db.projectLinkQuery) {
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
		if s.db.projectLinkQuery == "" {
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
	oid := func(name string) int64 {
		var n int64
		if err := s.db.DB.QueryRowContext(ctx, `SELECT coalesce(to_regclass($1)::oid::bigint,0)`, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	first := oid("project_resource_gin_v1")
	s.Close()
	s = open()
	if oid("project_resource_gin_v1") != first {
		t.Fatal("rebuilt a valid index")
	}
	exec("DROP INDEX project_resource_gin_v1")
	exec(`INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data)
		SELECT 'w','projects','p'||i,i,convert_to('{"resources":[{"id":"doc"}]}','UTF8') FROM generate_series(1,2) i`)
	_, err := s.db.DB.ExecContext(ctx, `CREATE UNIQUE INDEX CONCURRENTLY project_resource_gin_v1 ON workspace_metadata_records(field)`)
	var state interface{ SQLState() string }
	if !errors.As(err, &state) || state.SQLState() != "23505" {
		t.Fatalf("expected duplicate fields, got %v", err)
	}
	var valid bool
	if err := s.db.DB.QueryRowContext(ctx, "SELECT indisvalid FROM pg_index WHERE indexrelid='project_resource_gin_v1'::regclass").Scan(&valid); err != nil || valid {
		t.Fatalf("invalid index setup: valid=%v err=%v", valid, err)
	}
	broken := oid("project_resource_gin_v1")
	// Remove fixture rows before the unrelated startup workspace checks.
	exec("DELETE FROM workspace_metadata_records WHERE workspace_key='w'")
	s.Close()
	s = open()
	if replaced := oid("project_resource_gin_v1"); replaced == 0 || replaced == broken || oid("project_resource_gin_v1_2") != 0 {
		t.Fatal("invalid index was not replaced")
	}
	for i, change := range []string{
		"ALTER INDEX project_resource_gin_v1 SET (fastupdate=on)",
		`CREATE OR REPLACE FUNCTION flow_project_resource_keys_v1_2(workspace text,body bytea) RETURNS bytea[] IMMUTABLE STRICT LANGUAGE plpgsql SET search_path=pg_catalog,pg_temp COST 1000 AS $$ BEGIN RETURN '{}'::bytea[]; END $$`,
	} {
		name := []string{"project_resource_gin_v1", "project_resource_gin_v1_2"}[i]
		old := oid(name)
		exec(change)
		s = open()
		if old == 0 || oid(name) != old || !strings.Contains(s.db.projectLinkQuery, fmt.Sprintf("flow_project_resource_keys_v1_%d(", i+2)) {
			t.Fatalf("expected replacement alongside %s after %q", name, change)
		}
	}
	exec("DROP INDEX project_resource_gin_v1_3")
	s = open()
	if !strings.Contains(s.db.projectLinkQuery, "flow_project_resource_keys_v1_3(") || oid("project_resource_gin_v1_3") == 0 {
		t.Fatal("missing index was not rebuilt")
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
		if r.store.db.projectLinkQuery == "" {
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
		`INSERT INTO workspace_metadata_records VALUES ('w','projects','q',0,convert_to('{"resources":[{"id":"doc"}],','UTF8'))`,
		`INSERT INTO workspace_metadata_records VALUES ('w','projects','r',0,convert_to('{"resources":[null,{"id":"doc"}],"name":"\u0000"}','UTF8'))`,
		"SET ROLE pg_read_all_data",
	} {
		if _, err := s.db.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ensureProjectLinkIndex(ctx); err != nil || s.db.projectLinkQuery != "" {
		t.Fatalf("restricted startup: ready=%v error=%v", s.db.projectLinkQuery != "", err)
	}
	tx, err := s.db.BeginTx(ctx, s.writeSnapshotOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	checkProjectQuery(t, s, tx, postgresProjectScan, "w", "doc", "p", "r")
	checkProjectQuery(t, s, tx, postgresProjectScan, "w", "absent")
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
			if err := s.ensureProjectLinkIndex(ctx); err != nil || s.db.projectLinkQuery == "" {
				t.Fatalf("build: %v", err)
			}
		}
		for i := range bodies {
			var kind string
			err := db.QueryRowContext(ctx, `SELECT CASE
				WHEN keys=ARRAY[decode('00','hex') || sha256(convert_to('w','UTF8'))] THEN 'unreadable'
				WHEN keys=ARRAY[decode('01','hex') || sha256(convert_to('w','UTF8'))] THEN 'broad'
				WHEN keys=ARRAY[sha256(convert_to('1:wdoc','UTF8'))] THEN 'doc'
				ELSE 'unexpected' END
				FROM (SELECT flow_project_resource_keys_v1(workspace_key,data) AS keys, data
					FROM workspace_metadata_records WHERE workspace_key='w' AND field='projects' AND record_key=$1 OFFSET 0) p
				WHERE keys<>flow_project_resource_keys_v1('other',data)`, fmt.Sprint(i)).Scan(&kind)
			want := "unreadable"
			switch i {
			case 2:
				// Nesting may fit the server's parser stack. In that case
				// the only key must be the document's ordinary key.
				t.Logf("deep project indexed as %s", kind)
				if kind == "doc" {
					want = "doc"
				}
			case 3:
				want = "broad"
			case 4:
				want = "doc"
			}
			if err != nil || kind != want {
				t.Fatalf("body %d: got %q, want %q, err=%v", i, kind, want, err)
			}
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

func TestPostgresProjectLinkSchema(t *testing.T) {
	s := projectLinkRecords(t)
	s.db.SetMaxOpenConns(1)
	ctx := t.Context()
	for _, q := range []string{
		`CREATE SCHEMA first_path`, `CREATE SCHEMA "record? data"`,
		`ALTER TABLE workspace_metadata_records SET SCHEMA "record? data"`,
		`ALTER FUNCTION flow_utf8(bytea) SET SCHEMA "record? data"`,
		`SET search_path=first_path,"record? data",public`,
		`CREATE FUNCTION first_path.flow_project_resource_keys_v1(text,bytea) RETURNS bytea[] LANGUAGE sql IMMUTABLE AS $$ SELECT '{}'::bytea[] $$`,
		`CREATE TABLE first_path.other_records(id int)`,
		`CREATE INDEX project_resource_gin_v1 ON first_path.other_records(id)`,
		`INSERT INTO workspace_metadata_records VALUES ('w','projects','p',0,convert_to('{"resources":[{"id":"doc"}]}','UTF8'))`,
	} {
		if _, err := s.db.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	var first int64
	for range 2 {
		if err := s.ensureProjectLinkIndex(ctx); err != nil || !strings.Contains(s.db.projectLinkQuery, `"record? data".flow_project_resource_keys_v1(`) {
			t.Fatalf("schema lookup: %s, %v", s.db.projectLinkQuery, err)
		}
		var oid int64
		if err := s.db.DB.QueryRowContext(ctx, `SELECT '"record? data".project_resource_gin_v1'::regclass::oid::bigint`).Scan(&oid); err != nil || first != 0 && oid != first {
			t.Fatalf("index oid %d, previous %d, %v", oid, first, err)
		}
		first = oid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	checkProjectLinks(t, s, tx, "w", "doc", "p")
}

func TestPostgresProjectLinkUnavailable(t *testing.T) {
	s := projectLinkRecords(t)
	ctx := t.Context()
	s.db.SetMaxOpenConns(2)
	exec := func(q string) {
		t.Helper()
		if _, err := s.db.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ensureProjectLinkIndex(ctx); err != nil || s.db.projectLinkQuery == "" {
		t.Fatalf("initial build: %v", err)
	}
	exec("ALTER INDEX project_resource_gin_v1 SET (fastupdate=on)")
	fallback := func() {
		t.Helper()
		if err := s.ensureProjectLinkIndex(ctx); err != nil || s.db.projectLinkQuery != "" {
			t.Fatalf("expected scan: %v", err)
		}
		var valid bool
		if err := s.db.DB.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid='project_resource_gin_v1'::regclass`).Scan(&valid); err != nil || !valid {
			t.Fatalf("original index: %v, %v", valid, err)
		}
	}
	tx, err := s.db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "LOCK TABLE workspace_metadata_records IN SHARE UPDATE EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{"lock_timeout", "statement_timeout"} {
		exec("SET " + setting + "='250ms'")
		fallback()
		exec("RESET " + setting)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	exec("ALTER FUNCTION flow_project_resource_keys_v1(text,bytea) OWNER TO pg_read_all_data")
	fallback()
}

func TestPostgresProjectLinkCleanup(t *testing.T) {
	s := projectLinkRecords(t)
	ctx := t.Context()
	s.db.SetMaxOpenConns(1)
	exec := func(q string) {
		t.Helper()
		if _, err := s.db.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	start := func(want bool) {
		t.Helper()
		if err := s.ensureProjectLinkIndex(ctx); err != nil || (s.db.projectLinkQuery != "") != want {
			t.Fatalf("want indexed=%v, got %q, err=%v", want, s.db.projectLinkQuery, err)
		}
	}
	start(true)
	exec(`INSERT INTO workspace_metadata_records SELECT 'w','projects',i::text,i,convert_to('{}','UTF8') FROM generate_series(1,2) i`)
	if _, err := s.db.DB.ExecContext(ctx, "CREATE UNIQUE INDEX CONCURRENTLY project_resource_gin_v1_2 ON workspace_metadata_records(field)"); err == nil {
		t.Fatal("expected duplicate fields")
	}
	var broken bool
	if err := s.db.DB.QueryRowContext(ctx, "SELECT NOT indisvalid FROM pg_index WHERE indexrelid='project_resource_gin_v1_2'::regclass").Scan(&broken); err != nil || !broken {
		t.Fatalf("invalid index setup: %v", err)
	}
	exec("SET ROLE pg_read_all_data")
	start(true)
	exec("RESET ROLE")
	s.db.SetMaxOpenConns(2)
	holder, err := s.db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err := holder.ExecContext(ctx, "LOCK TABLE workspace_metadata_records IN SHARE UPDATE EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	exec("SET lock_timeout='250ms'")
	attempt, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	query, err := s.installProjectLinkIndex(attempt)
	if err == nil || query != s.db.projectLinkQuery {
		t.Fatalf("expected verified query alongside failed cleanup, err=%v", err)
	}
	exec("RESET lock_timeout")
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	start(true)
	// A text column renders the predicate without the expected varchar
	// cast. Each attempted replacement must leave the original pair alone.
	exec("ALTER TABLE workspace_metadata_records ALTER COLUMN field TYPE text")
	for range 2 {
		start(false)
		var clean bool
		if err := s.db.DB.QueryRowContext(ctx, `SELECT
			to_regclass('project_resource_gin_v1') IS NOT NULL AND
			to_regprocedure('flow_project_resource_keys_v1(text,bytea)') IS NOT NULL AND
			NOT EXISTS (SELECT FROM pg_class WHERE relname ~ '^project_resource_gin_v1_') AND
			NOT EXISTS (SELECT FROM pg_proc WHERE proname ~ '^flow_project_resource_keys_v1_')`).Scan(&clean); err != nil || !clean {
			t.Fatalf("unexpected project link objects, err=%v", err)
		}
	}
}

// Pause the retry's first snapshot while a peer moves the unreadable row.
// The caller must be able to use the transaction again after the conflict.
func TestPostgresProjectLinkScanConflict(t *testing.T) {
	s := projectLinkRecords(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := s.db.DB
	for _, q := range []string{
		`INSERT INTO workspace_metadata_records VALUES ('w','projects','p',0,convert_to('{"name":"\u0000","resources":[{"id":"doc"}]}','UTF8'))`,
		`CREATE OR REPLACE FUNCTION flow_utf8(d bytea) RETURNS text LANGUAGE plpgsql VOLATILE AS $$
		BEGIN
			IF current_query() LIKE 'DO %' THEN PERFORM pg_advisory_xact_lock(17863,1); END IF;
			RETURN convert_from(d,'UTF8');
		END $$`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	peer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Rollback()
	if _, err := peer.ExecContext(ctx, "SELECT pg_advisory_xact_lock(17863,1)"); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var pid int
	if err := tx.Tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	e := saveLinksEdit(s, "w", domain.Document{ID: "doc"}, copyStamp{})
	done := make(chan error, 1)
	go func() {
		_, err := e.reverseProjects(ctx, tx)
		e.owner.Close()
		done <- err
	}()
	for {
		var waiting bool
		if err := peer.QueryRowContext(ctx, "SELECT pg_backend_pid()=ANY(pg_blocking_pids($1))", pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("scan finished before peer edit: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err := peer.ExecContext(ctx, "UPDATE workspace_metadata_records SET collection_order=1 WHERE record_key='p'"); err != nil {
		t.Fatal(err)
	}
	if err := peer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("expected retry, got %v", err)
	}
	checkProjectQuery(t, s, tx, postgresProjectScan, "w", "doc", "p")
	var open int
	if err := tx.Tx.QueryRowContext(ctx, `SELECT count(*) FROM pg_cursors WHERE name IN ('flow_project_args','flow_project_matches')`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("open cursors=%d, err=%v", open, err)
	}
}
