package store

import (
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueReleaseProjectIndex(t *testing.T) {
	data := domain.Bootstrap{
		Projects: []domain.Project{{ID: "a", TeamIDs: []string{"one"}}, {ID: "other"}, {ID: "b", TeamIDs: []string{"two"}}},
		Releases: []domain.Release{{ID: "release", IssueIDs: []string{"issue"}, ProjectIDs: []string{"b", "missing", "a"}}},
	}
	view, source := bootstrapBodyProjectionSource(t, data)
	ctx, links := WithReleaseLinkRead(t.Context())
	index, err := buildDocumentProjectIndex(ctx, source, nil, nil, false)
	if err != nil || index == nil {
		t.Fatalf("building project index: %v", err)
	}
	frame := index.frame
	if _, ok := frame.source.userIndex(frame); ok {
		t.Fatal("expected just the project index before the write")
	}
	inputs, err := view.loadIssueReleaseInputs(ctx, source, &domain.Bootstrap{}, "issue", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer inputs.close()
	if !reflect.DeepEqual(links.projects, []domain.Project{data.Projects[0], data.Projects[2]}) {
		t.Fatalf("wrong linked projects or teams: %v", links.projects)
	}
	if _, ok := frame.source.userIndex(frame); ok {
		t.Fatal("issue edit indexed the projects again")
	}
}
