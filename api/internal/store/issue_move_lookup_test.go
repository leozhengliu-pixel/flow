package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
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
		{ID: "a", IssueID: "many", Title: "second attachment"},
	}
	data := domain.Bootstrap{Documents: docs, Projects: []domain.Project{{ID: "p"}}}
	src := logicalCloneSource(t, data)
	field, _, _ := metadataLogicalField("documents")
	points, err := buildDocumentPointIndex(ctx, src.fields[field], nil, nil)
	if err != nil || points == nil {
		t.Fatal("points", err)
	}
	selectDocs := func(src *metadataLogicalSource, issue string, points *documentPointIndex) domain.Bootstrap {
		t.Helper()
		if err := src.Retain(); err != nil {
			t.Fatal(err)
		}
		read := &issueHotInputs{store: new(SQLiteStore), source: src}
		defer read.close()
		if err := read.loadMoveDocuments(ctx, map[string]bool{issue: true}, points); err != nil {
			t.Fatal(err)
		}
		return read.data
	}
	src.prepareIssueRows(ctx, "documents")
	for _, issue := range []string{"none", "", "many", "empty", "other"} {
		walk := selectDocs(src, issue, nil)
		got := selectDocs(src, issue, points)
		if !reflect.DeepEqual(got, walk) {
			t.Fatalf("%q selected %+v, walk %+v", issue, got.Documents, walk.Documents)
		}
	}
	docs[1].IssueID = "changed"
	changed := logicalCloneSource(t, data)
	if got := selectDocs(changed, "changed", points); !reflect.DeepEqual(got.Documents, []domain.Document{docs[1], docs[5]}) {
		t.Fatalf("stale lookup %+v", got.Documents)
	}
	changed.prepareIssueRows(ctx, "documents")
	if got := selectDocs(changed, "changed", points); !reflect.DeepEqual(got.Documents, []domain.Document{docs[1], docs[5]}) {
		t.Fatalf("stale point index %+v", got.Documents)
	}
	fill := documentPointIndexLimit - documentPointIndexBytes.Load()
	if !reserveMetadataLogicalBytes(&documentPointIndexBytes, fill, documentPointIndexLimit) {
		t.Fatal("point budget")
	}
	defer documentPointIndexBytes.Add(-fill)
	unavailable, err := buildDocumentPointIndex(ctx, changed.fields[field], nil, nil)
	if err != nil || unavailable != nil {
		t.Fatal("point budget fallback", err)
	}
	if got := selectDocs(changed, "changed", unavailable); !reflect.DeepEqual(got.Documents, []domain.Document{docs[1], docs[5]}) {
		t.Fatalf("point fallback %+v", got.Documents)
	}
}

func TestIssueMoveSelectionBudget(t *testing.T) {
	ctx := t.Context()
	src := logicalCloneSource(t, domain.Bootstrap{Documents: []domain.Document{
		{ID: "a", IssueID: "target"}, {ID: "a", IssueID: "other"}, {ID: "a", IssueID: "target"},
	}})
	field, _, _ := metadataLogicalField("documents")
	points, err := buildDocumentPointIndex(ctx, src.fields[field], nil, nil)
	if err != nil || points == nil {
		t.Fatal("points", err)
	}
	src.prepareIssueRows(ctx, "documents")
	entry := int(reflect.TypeFor[metadataLogicalIndexed]().Size())
	for _, limit := range []int{2*entry - 1, 2*entry + 1024 + 8 + 3*entry - 1} {
		store := &SQLiteStore{metadataResidency: newMetadataResidency()}
		t.Cleanup(store.SetMetadataWorkLimitForTesting(limit))
		var refused []int
		observe := func(_ context.Context, cost int, denied bool) {
			if denied {
				refused = append(refused, cost)
			}
		}
		store.metadataResidency.work.observeAdmission = &observe
		if err := src.Retain(); err != nil {
			t.Fatal(err)
		}
		read := &issueHotInputs{store: store, source: src}
		err := read.loadMoveDocuments(ctx, map[string]bool{"target": true}, points)
		read.close()
		if err != ErrMetadataWorkBudget || store.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("limit %d: %v, held %d", limit, err, store.MetadataWorkUsedForTesting())
		}
		if limit < 2*entry {
			// The directory declines, then the walk asks for the first document header.
			if len(refused) != 2 || refused[0] != 2*entry || refused[1] < 4096 {
				t.Fatalf("attached rows and walk: %v", refused)
			}
		} else if !slices.Equal(refused, []int{3 * entry}) {
			t.Fatalf("all positions of the distinct document ID: %v", refused)
		}
	}
}

func TestIssueRowWriteMoveLookup(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "lookup-move", 9181, nil)
	f.seedAttachedDoc(t, "move-first", issue.ID, "")
	f.seedAttachedDoc(t, "move-other", "other", "")
	f.seedAttachedDoc(t, "move-last", issue.ID, "")
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "move documents"), f.workspace, "test.documents", "", nil, func(data *domain.Bootstrap) error {
		for i := range 512 {
			id := fmt.Sprintf("other-doc-%d", i)
			data.Documents = append(data.Documents, domain.Document{ID: id, SlugID: id, Title: id})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.reloadView(t)
	save := &keptIndexFixture{scaleFixture: f.scaleFixture, ws: f.workspace, view: f.view}
	save.save(t, t.Context(), f.view, "ci-doc-2", false)
	src, err := f.view.retainMetadataLogicalSource(t.Context(), f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Release()
	index, _, _ := metadataLogicalField("documents")
	frame := src.fields[index]
	if src.fenceState.Load() != nil || frame.documentPointIndex() == nil {
		t.Fatal("expected saved document frame with point index only")
	}
	walk := &issueHotInputs{store: f.view, source: src}
	if err := src.Retain(); err != nil {
		t.Fatal(err)
	}
	defer walk.close()
	baseline := &issueReadCounter{Context: t.Context()}
	if err := walk.loadIssueDocuments(baseline, map[string]bool{issue.ID: true}); err != nil {
		t.Fatal(err)
	}
	if len(walk.data.Documents) != 2 {
		t.Fatalf("walk selected %d", len(walk.data.Documents))
	}
	expected := slices.Clone(walk.data.Documents)
	for i := range expected {
		expected[i].IssueTeamID = f.teamB.ID
		expected[i].InheritedTeamIDs = []string{f.teamA.ID, f.teamB.ID}
	}
	var obs issueRowSQLObserver
	counter := &issueReadCounter{Context: f.authCtx(t)}
	var ready bool
	ctx := WithSQLStatementObserver(counter, func(query string) {
		obs.record(query)
		if strings.HasPrefix(query, "SELECT id,data FROM issue_records") {
			_, ready = frame.issueRows(t.Context(), nil, nil)
			counter.checks.Store(0)
		}
	})
	got, err := f.view.UpdateIssueRecord(ctx, f.workspace, issue.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{TeamID: &f.teamB.ID}}, func(data *domain.Bootstrap, item *domain.Issue) error {
		if !ready || counter.checks.Load() == 0 || counter.checks.Load() >= baseline.checks.Load()/2 {
			return fmt.Errorf("ready before lock %t, checks %d vs walk %d", ready, counter.checks.Load(), baseline.checks.Load())
		}
		if !reflect.DeepEqual(data.Documents, walk.data.Documents) {
			return fmt.Errorf("move documents %+v, walk %+v", data.Documents, walk.data.Documents)
		}
		item.Team, item.State = f.teamB, f.stateB1
		for i := range data.Documents {
			data.Documents[i].IssueTeamID = f.teamB.ID
			data.Documents[i].InheritedTeamIDs = []string{f.teamA.ID, f.teamB.ID}
		}
		return nil
	})
	if err != nil || got.Team.ID != f.teamB.ID || obs.snapshot().rootBody != 0 {
		t.Fatalf("move team %q, err %v", got.Team.ID, err)
	}
	for _, want := range expected {
		var raw []byte
		if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`, f.workspace, want.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var doc domain.Document
		if err := json.Unmarshal(raw, &doc); err != nil || doc.IssueTeamID != want.IssueTeamID || !slices.Equal(doc.InheritedTeamIDs, want.InheritedTeamIDs) {
			t.Fatalf("scope %q: %v %v %v", want.ID, doc.IssueTeamID, doc.InheritedTeamIDs, err)
		}
	}
}
