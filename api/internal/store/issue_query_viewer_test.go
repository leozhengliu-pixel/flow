package store

import (
	"reflect"
	"testing"
)

func TestIssueViewerStatementCount(t *testing.T) {
	f := journalScaleDatabase(t)
	s := prepareLabelBurstView(t, f)
	ws, id, user := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer.ID
	want, members, err := s.issueQueryViewer(t.Context(), ws, id, user)
	if err != nil {
		t.Fatal(err)
	}
	read, err := s.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	count := 0
	got, actual, err := s.issueQueryViewer(WithSQLStatementObserver(read.Context(), func(string) { count++ }), ws, id, user)
	if err != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(members, actual) {
		t.Fatalf("viewer or memberships changed: %v", err)
	}
	if count != 2 {
		t.Errorf("viewer statements = %d, want 2", count)
	}
}
