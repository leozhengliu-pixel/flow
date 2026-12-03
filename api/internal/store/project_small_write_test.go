package store

import (
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

func TestSmallProjectWritePositionAfterDocumentLink(t *testing.T) {
	ctx := t.Context()
	project := domain.Project{ID: "project", Position: 40}
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Projects: []domain.Project{project}}, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	index, err := buildDocumentProjectIndex(ctx, source, nil, nil, false)
	if err != nil || index == nil {
		t.Fatalf("initial project index: %v", err)
	}
	partial := domain.Project{ID: project.ID, Resources: []domain.ProjectResource{{ID: "document"}}}
	a := &smallRecordAttempt{source: source}
	updated, err := a.replaceFields(ctx, "projects", 0, map[string]reflect.Value{"Resources": reflect.ValueOf(partial.Resources)})
	if err != nil {
		t.Fatal(err)
	}
	defer updated.Release()
	next, err := buildDocumentProjectIndex(ctx, updated, index, []residentRecordChange{{field: "projects", ordinal: 0, after: partial}}, false)
	if err != nil || next == nil || next.nextPosition != 41 {
		t.Fatalf("project position was lost in the resource edit: %v", err)
	}
}
