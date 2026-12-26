package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectEventSmallRow(t *testing.T) {
	repo, _, _ := coldIncrementalFixture(t)
	p := domain.Project{ID: "proof-1", Name: "name", MemberIDs: []string{}, TeamIDs: []string{"team"}}
	encode := func(p domain.Project) []byte {
		t.Helper()
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	raw := encode(p)
	check := func(b []byte, want bool) {
		t.Helper()
		var got domain.Project
		ok, err := repo.decodeProjectEvent(t.Context(), b, p.ID, &got)
		if err != nil || ok != want {
			t.Fatalf("ok=%t want=%t err=%v", ok, want, err)
		}
		if ok && (!bytes.Equal(encode(got), raw) || got.MemberIDs == nil || got.DependencyIDs != nil) {
			t.Fatal("array or null shape changed")
		}
		if !ok && got.ID != "" {
			t.Fatal("unverified value returned")
		}
	}
	check(raw, true)
	check(append([]byte(" "), raw...), true)
	// Native JSON patches may change object order, escaping and separators.
	var indented bytes.Buffer
	if err := json.Indent(&indented, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	check(indented.Bytes(), true)
	reordered := bytes.Replace(raw, []byte(`"id":"proof-1","name":"name"`), []byte(`"name": "name", "id": "proof-1"`), 1)
	if bytes.Equal(raw, reordered) {
		t.Fatal("key order control did not move")
	}
	check(reordered, true)
	check(bytes.Replace(reordered, []byte(`"name": "name"`), []byte(`"name": "n\u0061me"`), 1), true)
	check(bytes.Replace(reordered, []byte(`"name": "name"`), []byte(`"name": "name", "name": "name"`), 1), false)
	check(bytes.Replace(reordered, []byte(`"name": "name"`), []byte(`"Name": "name"`), 1), false)
	check(bytes.Replace(reordered, []byte(`"name": "name"`), []byte(`"n\u0061me": "name", "name": "name"`), 1), false)
	check(bytes.Replace(reordered, []byte(`"priority":0`), []byte(`"priority":null`), 1), false)
	check(bytes.Replace(reordered, []byte(`"summary":"",`), nil, 1), false)
	check(append([]byte(`{"extra":null,`), raw[1:]...), false)
	check(append([]byte(`{"name":"other",`), raw[1:]...), false)
	for _, change := range []func(*domain.Project){
		func(x *domain.Project) { x.ID = "wrong" },
		func(x *domain.Project) { x.DescriptionOmitted = true },
		func(x *domain.Project) { x.ProgressHistoryCompact = true },
	} {
		x := p
		change(&x)
		check(encode(x), false)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var got domain.Project
	if ok, err := repo.decodeProjectEvent(ctx, raw, p.ID, &got); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read ok=%t err=%v", ok, err)
	}
}

func TestProjectEventJSONComparison(t *testing.T) {
	repo, _, _ := coldIncrementalFixture(t)
	ctx := t.Context()
	before := repo.MetadataWorkUsedForTesting()
	const body = `{"name":"a\u003cb","position":10,"tags":[{"id":1,"a":true},null,"x"]}`
	for _, tt := range []struct {
		name, raw string
		want      bool
	}{
		{"different-spacing", ` { "tags": [ { "a": true, "id": 1 }, null, "x" ], "position": 10.00, "name": "a<b" } `, true},
		{"duplicate-nested", `{"name":"a<b","position":10,"tags":[{"id":1,"a":true,"a":true},null,"x"]}`, false},
		{"order", `{"name":"a<b","position":10,"tags":[null,{"id":1,"a":true},"x"]}`, false},
		{"short", `{"name":"a<b","position":10,"tags":[{"id":1,"a":true},null]}`, false},
		{"long", `{"name":"a<b","position":10,"tags":[{"id":1,"a":true},null,"x","x"]}`, false},
		{"rounded", `{"name":"a<b","position":10.00000000000000001,"tags":[{"id":1,"a":true},null,"x"]}`, false},
		{"different-string", `{"name":"a>b","position":10,"tags":[{"id":1,"a":true},null,"x"]}`, false},
		{"escaped-key", `{"n\u0061me":"a<b","position":10,"tags":[{"id":1,"a":true},null,"x"]}`, false},
		{"invalid", body + "[]", false},
		{"large", string(bytes.Repeat([]byte(" "), ProjectEventProofBytes)) + body, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := repo.projectEventJSONEqual(ctx, []byte(tt.raw), []byte(body))
			if err != nil || got != tt.want || repo.MetadataWorkUsedForTesting() != before {
				t.Fatalf("same=%v err=%v work=%d", got, err, repo.MetadataWorkUsedForTesting())
			}
		})
	}
	budget := repo.metadataResidency.work
	old := budget.limit
	defer func() { budget.limit = old }()
	budget.limit = 1
	if got, err := repo.projectEventJSONEqual(ctx, []byte(body), []byte(body)); !got || err != nil {
		t.Fatal("exact bytes required additional work", err)
	}
	if got, err := repo.projectEventJSONEqual(ctx, []byte(" "+body), []byte(body)); got || !errors.Is(err, ErrMetadataWorkBudget) || repo.MetadataWorkUsedForTesting() != before {
		t.Fatalf("work refusal same=%v err=%v", got, err)
	}
}

func TestProjectEventDependencyBounds(t *testing.T) {
	repo, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	before := repo.MetadataWorkUsedForTesting()
	calls := 0
	measured := WithSQLStatementObserver(ctx, func(string) { calls++ })
	for _, ids := range [][]string{nil, {""}, {"root"}, {"a", "a"}, {string(bytes.Repeat([]byte("x"), 192))}, {"1", "2", "3", "4", "5", "6", "7", "8", "9"}} {
		if _, _, ok, err := repo.readProjectEventDependencies(measured, ws, "root", ids); ok || err != nil || calls != 0 {
			t.Fatalf("bad reference list ok=%v err=%v SQL=%d", ok, err, calls)
		}
	}
	if _, _, ok, err := repo.readProjectEventDependencies(measured, ws, "root", []string{"missing-a", "missing-b"}); ok || err != nil || calls != 1 {
		t.Fatalf("missing references ok=%v err=%v SQL=%d", ok, err, calls)
	}
	canceled, cancel := context.WithCancel(measured)
	cancel()
	if _, _, ok, err := repo.readProjectEventDependencies(canceled, ws, "root", []string{"a"}); ok || !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("canceled references ok=%v err=%v SQL=%d", ok, err, calls)
	}
	if repo.MetadataWorkUsedForTesting() != before {
		t.Fatal("dependency read retained scratch")
	}
}

func TestProjectEventDependencyBatch(t *testing.T) {
	repo, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	before := repo.MetadataWorkUsedForTesting()
	calls := 0
	measured := WithSQLStatementObserver(ctx, func(string) { calls++ })
	ids := []string{"ci-project-07", "ci-project-03", "ci-project-01", "ci-project-04", "ci-project-06", "ci-project-02", "ci-project-00", "ci-project-05"}
	projects, refs, ok, err := repo.readProjectEventDependencies(measured, ws, "ci-project-08", ids)
	if !ok || err != nil || calls != 1 || len(projects) != len(ids) || len(refs) != len(ids) {
		t.Fatalf("batch ok=%v err=%v SQL=%d", ok, err, calls)
	}
	for i, id := range ids {
		if refs[i].ID != id || projects[i].ID != id || projects[i].Name != "" || len(projects[i].DependencyIDs) != 0 {
			t.Fatal("batch order or field selection")
		}
	}
	if repo.MetadataWorkUsedForTesting() != before {
		t.Fatal("batch retained scratch")
	}
}

// A live project update finds its records by their keys. MySQL compares the
// journal's keys as bytes, which alone would read every record of every
// workspace for each update.
func TestProjectEventReadsByKey(t *testing.T) {
	repo, _, ws := coldIncrementalFixture(t)
	if repo.dialect != "mysql" {
		t.Skip("only MySQL stores the journal's keys in another type")
	}
	ctx := t.Context()
	workspaceID, err := repo.WorkspaceIDForKey(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	stamp, epoch, err := repo.accessStampAndEpoch(ctx, ws)
	if err != nil || stamp.workspaceID != workspaceID {
		t.Fatalf("stamp %+v: %v", stamp, err)
	}
	type statement struct {
		query string
		args  []any
	}
	var reads []statement
	watched := WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		if strings.Contains(query, "JOIN workspace_metadata_records p") {
			reads = append(reads, statement{query, slices.Clone(args)})
		}
	})
	if item, _, _, version, err := repo.ReadLiveProjectEvent(watched, ws, workspaceID, epoch, "ci-project-08"); err != nil || version == "" || item.ID != "ci-project-08" {
		t.Fatalf("live project %q version %q: %v", item.ID, version, err)
	}
	if _, _, ok, err := repo.readProjectEventDependencies(watched, ws, "ci-project-08", []string{"ci-project-01", "ci-project-02"}); !ok || err != nil {
		t.Fatalf("dependencies ok=%t: %v", ok, err)
	}
	if len(reads) != 2 {
		t.Fatalf("%d reads of project records, want 2", len(reads))
	}
	for _, read := range reads {
		rows, err := repo.db.QueryContext(ctx, "EXPLAIN "+read.query, read.args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		names, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values, dest := make([]sql.NullString, len(names)), make([]any, len(names))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			column := func(name string) string { return values[slices.Index(names, name)].String }
			if table := column("table"); (table == "p" || table == "v") && (column("key") != "PRIMARY" || column("type") == "ALL" || column("type") == "index") {
				t.Errorf("%s is read by %s with key %q in %s", table, column("type"), column("key"), read.query)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
}
