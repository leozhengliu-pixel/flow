package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitLabelDeletion(t *testing.T) {
	const label = "split-label"
	p := domain.Project{ID: "split-label-project", LabelIDs: []string{label, "keep"}, ScopeHistory: []domain.ProjectProgressHistoryPoint{}, Comments: []domain.Comment{{ID: "first", Body: "first"}}}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "labels", label, domain.IssueLabel{ID: label, Name: "Gone", Scope: "Workspace", ResourceType: "project"})
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, struct {
		domain.Project
		Scope     []domain.ProjectProgressHistoryPoint `json:"scopeHistory"`
		Completed []domain.ProjectProgressHistoryPoint `json:"completedScopeHistory"`
		Extra     string                               `json:"extra"`
	}{p, p.ScopeHistory, nil, "opaque"})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1); err != nil || page.completed != 1 {
		t.Fatalf("backfill %+v: %v", page, err)
	}
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
		t.Fatal(err)
	}
	read := func() []byte {
		t.Helper()
		var raw []byte
		if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, p.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := read()
	view := coldIncrementalReloadedView(t, f, w.URLKey)
	if err := view.MutateLabelDeletion(ctx, w.URLKey, "label.deleted", label, false, removeTestLabel(label)); err != nil {
		t.Fatal(err)
	}
	after := read()
	var got domain.Project
	if err := json.Unmarshal(after, &got); err != nil || !slices.Equal(got.LabelIDs, []string{"keep"}) {
		t.Fatalf("label projection: %v", err)
	}
	if !bytes.Equal(after, bytes.Replace(before, []byte(`"labelIds":["split-label","keep"]`), []byte(`"labelIds":["keep"]`), 1)) {
		t.Error("label removal rewrote unrelated project fields")
	}
	if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
		t.Fatalf("label deletion invalidated project children: %v", err)
	}
}

func TestProjectSplitLabelPatch(t *testing.T) {
	removed := map[string]bool{"gone": true, "gone2": true}
	patch := func(ctx context.Context, input string, keep ...string) (string, error) {
		raw, err := projectLabelRemoval(ctx, nil, "p", []byte(input), []domain.Project{{ID: "p", LabelIDs: keep}}, removed)
		return string(raw), err
	}
	const prefix = `{"id":"p","name":"gone","nested":{"labelIds":["gone"]},"lab\u0065lIds": `
	const suffix = ` ,"scopeHistory":[]}`
	const input = prefix + `["gone","keep","gone2","gone"]` + suffix
	if out, err := patch(t.Context(), input, "keep"); err != nil || out != prefix+`["keep"]`+suffix {
		t.Fatalf("group deletion %s: %v", out, err)
	}
	for _, raw := range []string{`{"name":"gone"}`, `{"labelIds":null}`, `{"labelIds":   [  ] }`} {
		if out, err := patch(t.Context(), raw); err != nil || out != raw {
			t.Fatalf("changed unrelated data %s: %v", out, err)
		}
	}
	for _, raw := range []string{input, `{"labelIds":[],"LABELIDS":["gone"]}`, `{"labelIds":0}`} {
		if _, err := patch(t.Context(), raw); err == nil {
			t.Fatalf("accepted ambiguous or inconsistent input %s", raw)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := patch(ctx, input, "keep"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
