package store

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A peer recreates the project at a different SQL order and with a new
// resource. The lagging replica must replace the local ordinal by ID. Its
// next edit must see the updated lookup data without certifying the replica.
func TestProjectScopedSummaryPartialIndex(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	field, _, _ := metadataLogicalField("projects")
	local := func() *metadataLogicalSource {
		t.Helper()
		source, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		return source
	}
	original := local()
	defer original.Release()
	index := original.fields[field].documentProjectIndex()
	if index == nil || len(index.projects[summaryProjectID]) != 1 {
		t.Fatal("expected an indexed project before the peer edit")
	}
	ordinal := index.projects[summaryProjectID][0]
	if ordinal == 0 {
		t.Fatal("fixture needs the old ordinal to differ from the new order")
	}
	project := documentPointStoredProject(t, f, summaryProjectID)
	project.Name, project.SlugID = "Peer replacement", "replacement-001122334455"
	project.Resources = []domain.ProjectResource{{ID: "peer-link", ProjectID: project.ID, Type: "link"}}
	tx := beginFenceTx(t, f.SQLiteStore)
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, project.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx = beginFenceTx(t, f.SQLiteStore)
	journalScalePut(t, tx, ws, "projects", project.ID, project) // collection_order = 0
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	for _, summary := range []string{"first", "a longer second summary", "last"} {
		if err := editSummary(summaryEditContext(ctx, f.data.Viewer), view, ws, summary, nil); err != nil {
			t.Fatal(err)
		}
		source := local()
		func() {
			defer source.Release()
			if !source.behind.Load() || source.Stamp().revision >= 0 {
				t.Fatal("partial generation certified as current")
			}
			next := source.fields[field].documentProjectIndex()
			if next == nil || len(next.rows) != len(index.rows) {
				t.Fatalf("lost project index after %q", summary)
			}
			if !slices.Equal(next.projects[project.ID], []int{ordinal}) ||
				!slices.Equal(next.slugs[project.SlugID], []int{ordinal}) ||
				!slices.Equal(next.resources["peer-link"], []int{ordinal}) ||
				next.rows[ordinal].name != project.Name || len(next.slugs[index.rows[ordinal].slug]) != 0 {
				t.Fatalf("stale project, slug or resource lookup after %q", summary)
			}
			for i, prior := range index.rows {
				row := next.rows[i]
				if row.id != prior.id || i != ordinal && !sameDocumentProjectFrame(row.node, prior.node) {
					t.Fatalf("wrong project at local ordinal %d after %q", i, summary)
				}
			}
			v, err := next.rows[ordinal].node.Value(ctx, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			got := v.Interface().(domain.Project)
			if got.ID != project.ID || got.Summary != summary || got.Description != project.Description {
				t.Fatalf("wrong indexed postimage after %q", summary)
			}
			requirePointResources(t, got, "peer-link")
		}()
	}
	stored := documentPointStoredProject(t, f, project.ID)
	if stored.Summary != "last" || stored.Name != project.Name {
		t.Fatal("lost project update in SQL")
	}
	requirePointResources(t, stored, "peer-link")
}

// The first fork starts with an index. Measure subsequent forks separately
// so dropping the index cannot hide behind a cheap first edit. Both sizes
// admit child headers and all edits replace a single existing record.
func TestProjectScopedSummaryPartialIndexReads(t *testing.T) {
	ctx := WithScopedSelectionWrite(t.Context())
	previous := metadataLogicalSpoolCounting.Swap(true)
	defer metadataLogicalSpoolCounting.Store(previous)
	measure := func(n int, appendPeer bool) (reads int64) {
		t.Helper()
		projects := documentPointProjects(n+1, 1, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		stamp := copyStamp{workspaceID: "partial-index", revision: -1}
		source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Projects: projects[:n]}, stamp)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { source.Release() }()
		if index, err := buildDocumentProjectIndex(ctx, source, nil, nil, true); err != nil || index == nil {
			t.Fatalf("initial project index: %v", err)
		}
		targetID := 5
		if appendPeer {
			targetID = n
		}
		for i, target := range []int{targetID, 7, targetID} {
			updated := projects[target]
			updated.Summary = fmt.Sprintf("edit %d", i)
			fence := projectResourceFence{project: projects[target], order: 0}
			a := smallRecordAttempt{source: source, base: copyStamp{workspaceID: stamp.workspaceID, revision: int64(i + 1)}}
			start := metadataLogicalSpoolReadCalls.Load()
			next, err := fence.summaryCandidate(ctx, &a, updated)
			calls := metadataLogicalSpoolReadCalls.Load() - start
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("projects=%d edit=%d spool reads=%d", n, i, calls)
			if i > 0 {
				reads += calls
			}
			source.Release()
			source = next
			field, _, _ := metadataLogicalField("projects")
			idx := source.fields[field].documentProjectIndex()
			if idx == nil || !slices.Equal(idx.projects[projects[targetID].ID], []int{targetID}) || !slices.Equal(idx.resources[projects[targetID].Resources[0].ID], []int{targetID}) || idx.display.Load() != nil {
				t.Fatalf("wrong lookup or display proof after edit %d", i)
			}
		}
		return reads
	}
	for _, appendPeer := range []bool{false, true} {
		t.Logf("peer insertion=%t", appendPeer)
		small, large := measure(40, appendPeer), measure(240, appendPeer)
		// Allow a few additional header or read-ahead calls. Even one
		// extra ID read per unrelated project would add 400 calls.
		if large > small+64 {
			t.Fatalf("unrelated projects increased partial publication reads: small=%d large=%d", small, large)
		}
	}
}

func TestProjectScopedSummaryBoundedLenders(t *testing.T) {
	ctx := WithScopedSelectionWrite(t.Context())
	field, _, _ := metadataLogicalField("projects")
	copies, disk := metadataLogicalCopies.Load(), metadataLogicalDiskUsed.Load()
	projects := documentPointProjects(2, 1, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	stamp := copyStamp{workspaceID: "partial-chain", revision: -1}
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Projects: projects}, stamp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		source.Release()
		if metadataLogicalCopies.Load() != copies || metadataLogicalDiskUsed.Load() != disk {
			t.Error("did not return to baseline after final release")
		}
	}()
	if index, err := buildDocumentProjectIndex(ctx, source, nil, nil, true); err != nil || index == nil {
		t.Fatalf("initial index: %v", err)
	}
	for i := 0; i < 96; i++ {
		target := i % 2
		updated := projects[target]
		updated.Summary = fmt.Sprintf("edit %d", i)
		fence := projectResourceFence{project: projects[target], order: target}
		a := smallRecordAttempt{source: source, base: copyStamp{workspaceID: stamp.workspaceID, revision: int64(i + 1)}}
		next, err := fence.summaryCandidate(ctx, &a, updated)
		if err != nil {
			t.Fatal(err)
		}
		source.Release()
		source = next
		projects[target] = updated
		if i != 1 && i != 23 && i != 47 && i != 95 {
			continue
		}
		root := source.fields[field].source
		seen := map[*metadataLogicalStorage]bool{}
		files := 0
		var visit func(*metadataLogicalStorage)
		visit = func(s *metadataLogicalStorage) {
			if seen[s] {
				return
			}
			seen[s] = true
			if s.file != nil {
				files++
			}
			for _, lender := range s.lenders {
				visit(lender)
			}
		}
		visit(root)
		// With two alternating projects the current frame needs only
		// its own bytes and the preceding edit's bytes.
		if len(seen) > 2 || files > 2 {
			t.Errorf("retained obsolete generations at edit %d", i+1)
		}
		t.Logf("edits=%d direct=%d reachable=%d files=%d copies=%d disk=%d", i+1, len(root.lenders), len(seen), files, metadataLogicalCopies.Load()-copies, metadataLogicalDiskUsed.Load()-disk)
		index := source.fields[field].documentProjectIndex()
		if index == nil {
			t.Fatal("lost index")
		}
		for ordinal, expected := range projects {
			v, err := index.rows[ordinal].node.Value(ctx, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			got := v.Interface().(domain.Project)
			if got.ID != expected.ID || got.Summary != expected.Summary {
				t.Fatalf("bad row %d at edit %d", ordinal, i)
			}
		}
	}
}

func TestProjectScopedSummaryExactIndex(t *testing.T) {
	ctx := WithScopedSelectionWrite(t.Context())
	start := documentProjectIndexBytes.Load()
	defer func() {
		if documentProjectIndexBytes.Load() != start {
			t.Error("project index charge leaked")
		}
	}()
	field, _, _ := metadataLogicalField("projects")
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	projects := documentPointProjects(48, 1, clock)
	first := &projects[0]
	first.SlugID = "current-slug"
	first.PreviousSlugIDs = []string{"old-slug"}
	lead := domain.User{ID: "lead", Name: "Lead"}
	first.Lead = &lead
	data := domain.Bootstrap{Users: []domain.User{lead}, Projects: projects}
	base, err := captureMetadataLogicalSource(ctx, data, copyStamp{workspaceID: "summary-index", revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer base.Release()
	original, err := buildDocumentProjectIndex(ctx, base, nil, nil, true)
	if err != nil || original == nil || original.display.Load() == nil || !original.display.Load().current {
		t.Fatalf("missing original index or display proof: %v", err)
	}
	edit := func(from *metadataLogicalSource, summary string) *metadataLogicalSource {
		t.Helper()
		updated := *first
		updated.Summary, updated.UpdatedAt = summary, clock.Add(time.Second)
		a := smallRecordAttempt{source: from, base: from.Stamp()}
		fence := projectResourceFence{project: *first}
		next, err := fence.summaryCandidate(ctx, &a, updated)
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	check := func(source *metadataLogicalSource, summary string) {
		t.Helper()
		frame := source.fields[field]
		index := frame.documentProjectIndex()
		if index == nil || index.frame != frame || len(index.rows) != len(projects) {
			t.Fatal("missing index on current frame")
		}
		for i, row := range index.rows {
			if row.node.source != frame.source || row.node.window != nil {
				t.Fatalf("project %d retains an older frame", i)
			}
			v, err := row.node.Value(ctx, int(row.node.cost))
			if err != nil {
				t.Fatal(err)
			}
			got := v.Interface().(domain.Project)
			if got.ID != projects[i].ID || i == 0 && got.Summary != summary {
				t.Fatalf("wrong project at %d, id=%s summary=%s", i, got.ID, got.Summary)
			}
		}
	}
	large := "longer summary shifting the rest of the projects"
	middle := edit(base, large)
	defer middle.Release()
	last := edit(middle, "x")
	defer last.Release()
	check(base, "")
	check(middle, large)
	check(last, "x")
	for _, source := range []*metadataLogicalSource{middle, last} {
		idx := source.fields[field].documentProjectIndex()
		if idx.bytes != original.bytes || idx.display.Load() == nil || !idx.display.Load().current ||
			&idx.projects[first.ID][0] != &original.projects[first.ID][0] ||
			&idx.slugs[first.SlugID][0] != &original.slugs[first.SlugID][0] ||
			&idx.resources[first.Resources[0].ID][0] != &original.resources[first.Resources[0].ID][0] {
			t.Fatal("summary rebuilt immutable lookups or lost their charge or display proof")
		}
	}
	if documentProjectIndexBytes.Load() != start+3*original.bytes {
		t.Fatal("live frames do not each own a full index charge")
	}
	middle.Release()
	if documentProjectIndexBytes.Load() != start+2*original.bytes {
		t.Fatal("middle frame retained index charge")
	}
	check(last, "x")

	// The users can be replaced while the projects and their memo survive.
	// A mismatch must never carry over the prior directory's positive proof.
	data.Users[0].Name = "Renamed"
	changed, err := metadataLogicalReplaceFields(ctx, last, data, []string{"users"})
	if err != nil {
		t.Fatal(err)
	}
	defer changed.Release()
	edited := edit(changed, "after rename")
	defer edited.Release()
	users, _, _ := metadataLogicalField("users")
	want, ok := coldFrameKeyOf(edited.fields[users])
	idx := edited.fields[field].documentProjectIndex()
	if !ok || idx == nil || !idx.checkedDisplay(want) || idx.display.Load().current {
		t.Fatal("carried display proof across directory change")
	}
}

// Adjacent publications own independent frames but can share the
// immutable resource IDs of a project copied from the previous frame.
func TestColdPublishProjectIndexReuse(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	writer := coldIncrementalReloadedView(t, f, ws)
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
	if len(before.resources) != 1 || len(after.resources) != 1 || &before.resources[0] != &after.resources[0] {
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
func TestColdPublishProjectIndexReads(t *testing.T) {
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

func TestProjectDisplayDirectoryReads(t *testing.T) {
	ctx := t.Context()
	previous := metadataLogicalSpoolCounting.Swap(true)
	defer metadataLogicalSpoolCounting.Store(previous)
	measure := func(count int) int64 {
		t.Helper()
		user := domain.User{ID: "member", Name: "old"}
		projects := documentPointProjects(count, 1, time.Unix(1234, 0).UTC())
		projects[0].CreatorID = user.ID
		projects[1].Comments = []domain.Comment{{User: user}}
		data := domain.Bootstrap{Projects: projects, Users: []domain.User{user}}
		base, err := captureMetadataLogicalSource(ctx, data, copyStamp{})
		if err != nil {
			t.Fatal(err)
		}
		defer base.Release()
		index, err := buildDocumentProjectIndex(ctx, base, nil, nil, true)
		if err != nil || index == nil {
			t.Fatal("missing index", err)
		}
		data.Users[0].Name = "new"
		next, err := metadataLogicalReplaceFields(ctx, base, data, []string{"users"})
		if err != nil {
			t.Fatal(err)
		}
		defer next.Release()
		field, _, _ := metadataLogicalField("users")
		want, ok := coldFrameKeyOf(next.fields[field])
		if !ok || index.checkedDisplay(want) {
			t.Fatal("expected a new user directory")
		}
		start := metadataLogicalSpoolReadCalls.Load()
		updated, err := buildDocumentProjectIndex(ctx, next, nil, nil, true)
		display := metadataLogicalSpoolReadCalls.Load() - start
		if err != nil || updated != index || !updated.checkedDisplay(want) || !updated.display.Load().current {
			t.Fatal("missing proof for new user directory", err)
		}
		return display
	}
	if small, large := measure(40), measure(240); large > small+64 {
		t.Fatalf("directory change reread unrelated projects: small=%d large=%d", small, large)
	}
}
