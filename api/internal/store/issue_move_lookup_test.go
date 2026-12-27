package store

import (
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueMoveDocumentSelection(t *testing.T) {
	ctx := t.Context()
	docs := []domain.Document{
		{ID: "b", IssueID: "other", Title: "unattached duplicate"},
		{ID: "a", IssueID: "many", ProjectIDs: []string{"p"}},
		{ID: "", IssueID: "empty"},
		{ID: "b", IssueID: "many", Title: "attached"},
		{ID: "one", IssueID: ""},
	}
	data := domain.Bootstrap{Documents: docs, Projects: []domain.Project{{ID: "p"}}}
	src := logicalCloneSource(t, data)
	field, _, _ := metadataLogicalField("documents")
	points, err := buildDocumentPointIndex(ctx, src.fields[field], nil, nil)
	if err != nil || points == nil {
		t.Fatal("points", err)
	}
	state := &coldPublishState{stamp: src.Stamp(), manifest: map[string]string{"documents": "array"}, records: map[string]map[string]coldPublishRecord{"documents": {}}}
	for _, id := range []string{"a", "b", "original", "", "one"} {
		state.records["documents"][id] = coldPublishRecord{}
	}
	src.pinFenceState("", state)
	rows := &issueRowInputs{issueHotInputs: issueHotInputs{store: new(SQLiteStore)}, rows: map[RecordKey]metadataCacheRow{}}
	defer rows.close()
	for _, tc := range []struct {
		issue string
		ids   []string
	}{
		{"none", nil}, {"", []string{"one"}}, {"many", []string{"a", "b", "b"}}, {"empty", []string{""}},
	} {
		var keys []RecordKey
		for _, id := range tc.ids {
			k := RecordKey{"documents", id}
			keys = append(keys, k)
			rows.rows[k] = metadataCacheRow{}
		}
		walk := &issueHotInputs{store: rows.store, source: src}
		if err := src.Retain(); err != nil {
			t.Fatal(err)
		}
		defer walk.close()
		if err := walk.loadIssueDocuments(ctx, map[string]bool{tc.issue: true}); err != nil {
			t.Fatal(err)
		}
		selected := rows.checkedDocuments(ctx, src, points, tc.issue, keys)
		if selected == nil {
			t.Fatalf("unexpected walk on %q", tc.issue)
		}
		read := &issueHotInputs{store: rows.store, source: src}
		if err := src.Retain(); err != nil {
			t.Fatal(err)
		}
		defer read.close()
		if err := read.appendSelected(ctx, field, selected); err != nil {
			t.Fatal(err)
		}
		if err := read.loadDocumentProjects(ctx); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(read.data, walk.data) {
			t.Fatalf("%q selected %+v, walk %+v", tc.issue, read.data.Documents, walk.data.Documents)
		}
	}
	keys := []RecordKey{{"documents", "a"}}
	if rows.checkedDocuments(ctx, src, points, "other", keys) != nil {
		t.Fatal("unattached key")
	}
	delete(rows.rows, keys[0])
	if rows.checkedDocuments(ctx, src, points, "many", keys) != nil {
		t.Fatal("missing refresh")
	}
	rows.rows[keys[0]] = metadataCacheRow{}
	docs[1].IssueID = "changed"
	changed := logicalCloneSource(t, data)
	changed.pinFenceState("", state)
	if rows.checkedDocuments(ctx, changed, points, "many", keys) != nil {
		t.Fatal("stale frame")
	}
	inline := *state
	inline.occurrences = map[string][]byte{"documents": []byte("inline")}
	src.fenceState.Store(&inline)
	if rows.checkedDocuments(ctx, src, points, "many", keys) != nil {
		t.Fatal("inline membership")
	}
	src.fenceState.Store(nil)
	if rows.checkedDocuments(ctx, src, points, "many", keys) != nil {
		t.Fatal("uncertified membership")
	}
	fill := documentPointIndexLimit - documentPointIndexBytes.Load()
	if !reserveMetadataLogicalBytes(&documentPointIndexBytes, fill, documentPointIndexLimit) {
		t.Fatal("point budget")
	}
	defer documentPointIndexBytes.Add(-fill)
	unavailable, err := buildDocumentPointIndex(ctx, changed.fields[field], nil, nil)
	if err != nil || unavailable != nil || rows.checkedDocuments(ctx, changed, unavailable, "changed", keys) != nil {
		t.Fatal("point budget fallback", err)
	}
}

func TestIssueRowWriteMoveLookup(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "lookup-move", 9181, nil)
	f.seedAttachedDoc(t, "move-attached", issue.ID, "")
	f.seedAttachedDoc(t, "move-other", "other", "")
	f.reloadView(t)
	src, err := f.view.retainMetadataLogicalSource(t.Context(), f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Release()
	index, _, _ := metadataLogicalField("documents")
	key := RecordKey{"documents", "move-attached"}
	rows := &issueRowInputs{issueHotInputs: issueHotInputs{store: f.view}, rows: map[RecordKey]metadataCacheRow{key: {}}}
	defer rows.close()
	if selected := rows.checkedDocuments(t.Context(), src, src.fields[index].documentPointIndex(), issue.ID, []RecordKey{key}); len(selected) != 1 {
		t.Fatal("expected installed attachment")
	}
	var obs issueRowSQLObserver
	got, err := f.view.UpdateIssueRecord(obs.observe(f.authCtx(t)), f.workspace, issue.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{TeamID: &f.teamB.ID}}, func(data *domain.Bootstrap, item *domain.Issue) error {
		if len(data.Documents) != 1 || data.Documents[0].ID != key.ID {
			t.Fatalf("move documents %+v", data.Documents)
		}
		item.Team, item.State = f.teamB, f.stateB1
		data.Documents[0].IssueTeamID = f.teamB.ID
		data.Documents[0].InheritedTeamIDs = []string{f.teamA.ID, f.teamB.ID}
		return nil
	})
	if err != nil || got.Team.ID != f.teamB.ID || obs.snapshot().rootBody != 0 {
		t.Fatalf("move team %q, err %v", got.Team.ID, err)
	}
}
