package store

import (
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Exercise the real compact publication. Two adjacent generations must keep
// independent frame owners even when they share an immutable resource list.
func TestProjectSplitIndexReuse(t *testing.T) {
	f, writer, view, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	add := func(id, link string) {
		t.Helper()
		if err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), writer, ws, id, link, nil); err != nil {
			t.Fatal(err)
		}
		if err := view.tryReloadKnownPublication(ctx, ws, true); err != nil {
			t.Fatal(err)
		}
	}
	field, _, _ := metadataLogicalField("projects")
	get := func() *documentProjectIndex {
		t.Helper()
		source, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(source.Release)
		index := source.fields[field].documentProjectIndex()
		if index == nil {
			t.Fatal("expected project lookup index")
		}
		return index
	}
	const a, b = "ci-project-05", "ci-project-06"
	add(a, "first-link")
	old := get()
	add(b, "second-link")
	next := get()
	if old == next || len(old.resources["first-link"]) != 1 || len(next.resources["second-link"]) != 1 {
		t.Fatal("missing independent lookup indexes")
	}
	i := old.resources["first-link"][0]
	before, after := old.rows[i], next.rows[i]
	if !sameDocumentProjectFrame(before.node, after.node) || before.node.source == after.node.source {
		t.Fatal("fixture did not copy the unchanged project")
	}
	if len(after.resources) != 1 || &before.resources[0] != &after.resources[0] {
		t.Fatal("unchanged row's resource list decoded again")
	}
	add(a, "third-link")
	last := get()
	if !slices.Equal(last.resources["third-link"], []int{i}) || !slices.Equal(last.rows[i].resources, []string{"first-link", "third-link"}) ||
		!slices.Equal(old.rows[i].resources, []string{"first-link"}) || sameDocumentProjectFrame(last.rows[i].node, after.node) {
		t.Fatal("changed row reused old resource proof or mutated a retained frame")
	}
	coldIncrementalAssertExact(t, f, view, ws, "incremental project index")
}

// Compare exactly the same candidate with and without a prior lookup,
// counting reads only during policy and index construction.
func TestProjectSplitIndexReads(t *testing.T) {
	ctx := WithScopedSelectionWrite(t.Context())
	previous := metadataLogicalSpoolCounting.Swap(true)
	defer metadataLogicalSpoolCounting.Store(previous)
	s := &SQLiteStore{metadataResidency: &metadataResidency{policyLimit: metadataPolicyBytes}}
	field, _, _ := metadataLogicalField("projects")
	measure := func(n int) int64 {
		t.Helper()
		projects := documentPointProjects(n, 1, time.Unix(123456, 0).UTC())
		stamp := copyStamp{workspaceID: "index-fixture", revision: 1}
		base, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Projects: projects}, stamp)
		if err != nil {
			t.Fatal(err)
		}
		defer base.Release()
		if index, err := buildDocumentProjectIndex(ctx, base, nil, nil, true); err != nil || index == nil {
			t.Fatalf("base index: %v", err)
		}
		edit := projects[4]
		edit.Name, edit.SlugID = "new name", "new-slug"
		edit.PreviousSlugIDs = []string{"alias"}
		edit.Resources = []domain.ProjectResource{{ID: "replacement", ProjectID: edit.ID}}
		before := domain.Bootstrap{Projects: projects[4:5]}
		after := domain.Bootstrap{Projects: []domain.Project{edit}}
		scope := MetadataRecordScope{Write: []RecordKey{{"projects", edit.ID}}}
		stamp.revision++
		run := func(prior *metadataLogicalSource) int64 {
			t.Helper()
			next, err := base.Fork(ctx, before, after, scope, stamp)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Release()
			start := metadataLogicalSpoolReadCalls.Load()
			if _, _, err := s.metadataLogicalPolicyFromBase(ctx, next, prior, nil); err != nil {
				t.Fatal(err)
			}
			reads := metadataLogicalSpoolReadCalls.Load() - start
			index := next.fields[field].documentProjectIndex()
			if index == nil || len(index.rows) != n || index.rows[4].name != edit.Name ||
				!slices.Equal(index.slugs[edit.SlugID], []int{4}) || !slices.Equal(index.rows[4].previous, edit.PreviousSlugIDs) ||
				!slices.Equal(index.resources["replacement"], []int{4}) || len(index.resources[projects[4].Resources[0].ID]) != 0 {
				t.Fatal("incorrect lookup after replacing an existing row")
			}
			return reads
		}
		all, shared := run(nil), run(base)
		t.Logf("projects=%d rebuild=%d reused=%d", n, all, shared)
		if all <= shared {
			t.Fatalf("old index saved no reads: %d vs %d", all, shared)
		}
		return shared
	}
	if small, large := measure(40), measure(240); large > small+64 {
		t.Fatalf("unrelated projects reread: small=%d large=%d", small, large)
	}
}
