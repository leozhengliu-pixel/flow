package store

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitProgressKeepsComment(t *testing.T) {
	const id = "p21-project"
	project := domain.Project{ID: id, Name: "多字节", Comments: []domain.Comment{{
		ID: "first", Version: 1, Body: "image", BodyData: map[string]any{"width": math.Copysign(0, -1)},
	}}}
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{project}, nil)
	ws, ctx := f.data.Workspace.URLKey, t.Context()
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, ws, issue, true)
	job := claimProjectProgressFixture(t, view, ws)
	enableProjectSplitWrites(t, f)
	before := documentPointStoredProject(t, f, id)
	read := func() map[string]json.RawMessage {
		t.Helper()
		var raw []byte
		var fields map[string]json.RawMessage
		if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}
	old := read()
	if !bytes.Contains(old["comments"], []byte(`"width":-0`)) {
		t.Fatal("missing signed zero in fixture")
	}
	tx := projectSplitTx(t, f)
	if err := f.writeProjectChildRows(ctx, tx, ws, nil, &before); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	writes := 0
	observe := WithSQLStatementObserver(ctx, func(q string) {
		q = strings.ToUpper(q)
		if strings.Contains(q, "UPDATE WORKSPACE_METADATA_RECORDS SET DATA=") {
			writes++
			if !strings.Contains(q, "SUBSTR") {
				t.Error("progress re-encoded the parent object")
			}
		}
	})
	if err := view.RunProjectProgressJob(observe, job); err != nil {
		t.Fatal(err)
	}
	if writes != 1 {
		t.Fatalf("parent updates=%d", writes)
	}
	after := read()
	if !bytes.Equal(old["comments"], after["comments"]) || !bytes.Equal(old["name"], after["name"]) {
		t.Fatal("non-progress fields changed")
	}
	saved := documentPointStoredProject(t, f, id)
	if len(saved.ProgressHistory) == 0 {
		t.Fatal("missing new progress")
	}
	checkProjectChildRows(t, f, saved)
}

func TestProjectSplitProgressRanges(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	for _, raw := range []string{
		`{"id":"a","progressHistory":[],"progressHistory":null}`,
		`{"id":"a","ScopeHistory":[]}`,
		`{"id":"a","scopeHistory":[],"scope\u0048istory":[]}`,
		`{"id":"a"} {}`,
	} {
		var project domain.Project
		var ranges splitProgressRanges
		err := scanProgressFields(ctx, owner, strings.NewReader(raw), int64(len(raw)), &project, &ranges)
		if err == nil && !ranges.invalid {
			t.Fatalf("accepted ambiguous record %s", raw)
		}
	}
	raw := ` { "id":"a", "name":"示例", "progressHistory" : [], "_flowProgressCompact":false, "scopeHistory":null, "nested":{"progressHistory":-0} } `
	var project domain.Project
	var ranges splitProgressRanges
	if err := scanProgressFields(ctx, owner, strings.NewReader(raw), int64(len(raw)), &project, &ranges); err != nil {
		t.Fatal(err)
	}
	if ranges.invalid || ranges.count != 3 || ranges.order[0] != 4 || ranges.order[1] != 5 || ranges.order[2] != 1 || raw[ranges.closeAt] != '}' {
		t.Fatalf("invalid layout %+v", ranges)
	}
	for i, want := range map[int]string{4: "[]", 5: "false", 1: "null"} {
		part := ranges.parts[i]
		if got := raw[part.offset : part.offset+part.size]; got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
}
