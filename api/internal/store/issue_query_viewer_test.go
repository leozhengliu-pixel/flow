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
	wantCount := 1
	if s.dialect == "sqlite" {
		wantCount = 2
	}
	if count != wantCount {
		t.Errorf("viewer statements = %d, want %d", count, wantCount)
	}
}

func TestJoinedViewerRoleChange(t *testing.T) {
	f := journalScaleDatabase(t)
	member, _ := rotationMember(t, f, true)
	workspace := f.data.Workspace
	count := 0
	ctx := WithSQLStatementObserver(t.Context(), func(string) { count++ })
	for _, want := range []string{"member", "guest"} {
		if want == "guest" {
			if err := f.UpdateMemberRole(t.Context(), workspace.ID, member.ID, want); err != nil {
				t.Fatal(err)
			}
		}
		_, membership, err := f.issueQueryViewer(ctx, workspace.URLKey, workspace.ID, member.ID)
		if err != nil || membership.Role != want {
			t.Fatalf("viewer role %q, want %q: %v", membership.Role, want, err)
		}
	}
	wantCount := 2
	if f.dialect == "sqlite" {
		wantCount = 6
	}
	if count != wantCount {
		t.Fatalf("two evaluations ran %d statements, want %d", count, wantCount)
	}
}
