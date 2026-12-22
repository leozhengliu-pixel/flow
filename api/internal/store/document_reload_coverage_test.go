package store

import "testing"

func TestDocumentReloadCoverage(t *testing.T) {
	const ws = "editor"
	before := copyStamp{workspaceID: "id", revision: 12}
	final := copyStamp{workspaceID: "id", revision: 13}
	makeSource := func(stamp copyStamp, head, version int64) *metadataLogicalSource {
		s := &metadataLogicalSource{stamp: stamp}
		state := &coldPublishState{workspace: ws, stamp: stamp, generation: "gen", projectPhase: projectSplitComplete}
		state.journal = &recordFenceJournal{state: state, stamp: stamp, workspace: ws, generation: "gen", head: head}
		state.records = map[string]map[string]coldPublishRecord{"documents": {"doc": {version: version}}}
		s.fenceState.Store(state)
		s.pinProjectBoundary(state)
		return s
	}
	e := &residentDocumentEdit{
		store:     &SQLiteStore{metadataResidency: &metadataResidency{requireCoverage: true}},
		workspace: ws, eventType: "document.updated", stored: makeSource(before, 8, 4),
		base:      &documentPointBase{selectedID: "doc"},
		changes:   []residentRecordChange{{field: "documents", id: "doc"}},
		saveFence: &documentSaveFence{head: 8, document: 4},
	}
	check := func(label string, current *metadataLogicalSource, policy copyStamp, head int64, want bool) {
		t.Helper()
		if e.coveredByDocumentReload(current, final, policy, head) != want {
			t.Fatalf("%s: expected coverage %t", label, want)
		}
	}
	current := makeSource(final, 9, 5)
	check("complete", current, final, 9, true)
	check("policy behind", current, before, 9, false)
	check("head mismatch", current, final, 10, false)
	check("unchanged head", makeSource(final, 8, 5), final, 8, false)
	check("wrong row", makeSource(final, 9, 4), final, 9, false)
	current.behind.Store(true)
	check("behind", current, final, 9, false)
	current = makeSource(final, 9, 5)
	current.projectBoundary.Store(nil)
	check("missing boundary", current, final, 9, false)
	current = makeSource(final, 9, 5)
	current.fenceState.Load().journal = nil
	check("unsettled", current, final, 9, false)
	current = makeSource(final, 9, 5)
	current.projectBoundary.Load().generation = "new"
	current.projectBoundary.Load().journal.generation = "new"
	check("other generation", current, final, 9, false)
	current = makeSource(final, 9, 5)
	current.projectBoundary.Load().journal.epoch++
	check("different authorization", current, final, 9, false)
	current = makeSource(final, 9, 5)
	e.writesPolicy = true
	check("policy change", current, final, 9, false)
	e.writesPolicy = false
	e.saveFence = nil
	check("missing base version", current, final, 9, false)
}
