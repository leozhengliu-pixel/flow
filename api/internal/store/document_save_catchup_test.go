package store

import (
	"strconv"
	"testing"

	"flow/api/internal/domain"
)

// A summary can commit with a complete SQL preimage and still leave its
// local source uncertified. The editor uses SQL directly even with no
// retained publication or a partially patched installation.
func TestDocumentSaveCatchUp(t *testing.T) {
	f, writer, view, ws := completeProjectInsertFixture(t)
	ctx := t.Context()
	missing := coldIncrementalReloadedView(t, f, ws)
	invalid := coldIncrementalReloadedView(t, f, ws)
	base, reason := view.captureColdPublishBase(ctx, ws)
	if base == nil || !base.exactProjectBase() {
		t.Fatalf("no certified baseline: %s", reason)
	}
	defer base.release()
	initial := base.state.journal.head
	edit := summaryEditContext(ctx, f.data.Viewer)
	for i := range projectJournalWindow {
		if err := editSummary(edit, writer, ws, "other "+strconv.Itoa(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	const summary = "saved on stale replica"
	if err := editSummary(edit, view, ws, summary, nil); err != nil {
		t.Fatal(err)
	}
	tx := projectSplitTx(t, f)
	head, err := residentJournalHead(ctx, tx, f.data.Workspace.ID)
	_ = tx.Rollback()
	if err != nil || head-initial != projectJournalWindow+1 {
		t.Fatalf("journal advanced %d: %v", head-initial, err)
	}
	current, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	if current == base.source || current.Stamp().revision >= 0 || !current.behind.Load() || !base.exactProjectBase() {
		t.Fatal("need an uncertified installation and an independent exact baseline")
	}
	if view.tryRefreshKnownMetadataSource(ctx, ws) {
		t.Fatal("ordinary single-window refresh accepted a second page")
	}
	forgetColdPublications(missing.metadataResidency, ws)
	invalid.metadataResidency.mu.Lock()
	invalid.metadataResidency.logical[ws].behind.Store(true)
	invalid.metadataResidency.mu.Unlock()

	const ref = "ci-doc-0"
	for _, s := range []*SQLiteStore{missing, invalid, view} {
		var trace WorkspaceReloadTrace
		write := WithWorkspaceReloadTrace(withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref), &trace)
		write = WithMetadataOutputOwner(write, func(close func()) bool { t.Cleanup(close); return true })
		profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
		out := &residentWriteOutcome{}
		calls := 0
		handled, err := s.writeResidentDocument(write, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
			calls++
			data.Documents[0].Title += "!"
			return ref, nil
		}, false, out)
		if !handled || !out.written || calls != 1 || err != nil || trace.FullAttempts != 0 || trace.DeltaAttempts != 0 {
			t.Fatalf("handled=%t written=%t calls=%d trace=%+v err=%v", handled, out.written, calls, trace, err)
		}
	}
}
