package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

// An edit of an unrelated field may normalize the parent through SQL
// JSON. A repeated map field merges in Go but can lose the first value in
// the database. Comparing the rows to the Go projection alone misses it.
func TestProjectSplitCutoverDuplicateChild(t *testing.T) {
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "c", BodyData: map[string]any{"a": 1, "b": 2}}}}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	ambiguous := bytes.Replace(raw, []byte(`"bodyData":{"a":1,"b":2}`), []byte(`"bodyData":{"a":1},"bodyD\u0061ta":{"b":2}`), 1)
	if bytes.Equal(raw, ambiguous) {
		t.Fatal("fixture did not introduce a duplicate field")
	}
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, json.RawMessage(ambiguous))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	d := &testProjectDeployment{id: w.ID}
	if err := f.switchProjectSplitReads(ctx, w.URLKey, w.ID, d); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("accepted ambiguous child: %v", err)
	}
	if got, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || got != (projectSplitState{projectSplitBackfill, p.ID}) || d.released != 1 {
		t.Fatalf("state %+v releases %d: %v", got, d.released, err)
	}
}

func TestProjectSplitChildKeys(t *testing.T) {
	f := journalScaleDatabase(t)
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	for _, tc := range []struct {
		raw       string
		typ       reflect.Type
		duplicate bool
	}{
		{`{"user":{"id":"a","ID":"b"}}`, reflect.TypeFor[domain.Comment](), true},
		{`{"body":"first","Body":"second"}`, reflect.TypeFor[domain.Comment](), true},
		{`{"bodyData":{"note":{"a":1,"\u0061":2}}}`, reflect.TypeFor[domain.Comment](), true},
		{`{"bodyData":{"note":{"a":1,"A":2},"other":{"a":1}}}`, reflect.TypeFor[domain.Comment](), false},
		{`[{"id":"a"},{"id":"b"}]`, reflect.TypeFor[[]domain.Comment](), false},
		{`[{"value":1,"VALUE":2}]`, reflect.TypeFor[[]domain.ProjectProgressHistoryPoint](), true},
		{`{"descriptionRevisions":[{"author":{"id":"a","id":"b"}}]}`, reflect.TypeFor[domain.ProjectMilestone](), true},
	} {
		if !json.Valid([]byte(tc.raw)) {
			t.Fatal("invalid fixture")
		}
		err := projectSplitChildKeys(t.Context(), owner, []byte(tc.raw), tc.typ)
		if tc.duplicate && !errors.Is(err, errProjectSplitMismatch) || !tc.duplicate && err != nil {
			t.Fatalf("%s: %v", tc.raw, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := projectSplitChildKeys(ctx, owner, []byte("{}"), reflect.TypeFor[domain.Comment]()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
