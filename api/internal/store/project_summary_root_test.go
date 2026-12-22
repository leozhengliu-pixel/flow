package store

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestProjectScopedSummaryRootBoundary(t *testing.T) {
	const left = `{"unknown":{"viewer":{"id":"nested"}},"viewer": `
	const right = `, "extra": [1,2,3]}`
	const viewer = `{"id":"member","name":"quoted \"viewer\""}`
	before, after, id, ok := summaryRootViewer([]byte(left + viewer + right))
	if !ok || id != "member" || string(before) != left || string(after) != right {
		t.Fatalf("unexpected retained root fields %q %q %q", before, after, id)
	}
	for _, raw := range []string{
		`{"viewer":{"id":"one"},"viewer":{"id":"two"}}`,
		`{"viewer":{"id":"one"},"Viewer":{"id":"two"}}`,
		`{"viewer":{"id":"one","id":"two"}}`,
		`{"viewer":{"id":"one","ID":"two"}}`,
		`{"viewer":{"id":"one","name":"A","name":"B"}}`,
		`{"viewer":{"id":"one"},"other":1,"other":2}`,
		`{"viewer":{"id":"one"}`, `{"viewer":null}`, `{"viewer":{}}`, `[]`,
		left + viewer + right + strings.Repeat(" ", summaryRootLimit),
	} {
		if _, _, _, ok := summaryRootViewer([]byte(raw)); ok {
			t.Fatal("ambiguous or out-of-bounds viewer accepted")
		}
	}
	altered := []byte(strings.Replace(left+viewer+right, "1,2,3", "1,2,4", 1))
	_, tail, _, ok := summaryRootViewer(altered)
	if !ok || bytes.Equal(after, tail) {
		t.Fatal("changed unknown field was hidden")
	}
}

func TestProjectScopedSummaryOptionalAdmission(t *testing.T) {
	s := &SQLiteStore{metadataResidency: newMetadataResidency()}
	b := newMetadataWorkBudget(10)
	s.metadataResidency.work = b
	ctx, demand := withMetadataWorkDemand(t.Context())
	parent, release, err := s.admitMetadataWork(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, _, err := s.tryMetadataWork(parent, 9, true); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatalf("unexpected optional admission: %v", err)
	}
	if b.used != 3 || demand.active != 3 || demand.need != 0 {
		t.Fatalf("decline changed demand: used=%d active=%d need=%d", b.used, demand.active, demand.need)
	}
	_, free, err := s.tryMetadataWork(parent, 3, true)
	if err != nil {
		t.Fatal(err)
	}
	if b.used != 6 || demand.active != 6 {
		t.Error("optional allocation was not charged")
	}
	free()
	if b.used != 3 || demand.active != 3 || demand.need != 0 {
		t.Error("optional lease was not released")
	}
}
