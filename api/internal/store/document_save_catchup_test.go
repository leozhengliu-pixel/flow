package store

import (
	"errors"
	"strconv"
	"testing"

	"flow/api/internal/domain"
)

// A summary can commit with a complete SQL preimage and still leave its
// local source uncertified. The editor must derive from the older proved
// publication, never from the partially patched installation.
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
	const title = "after verified catch-up"
	save := func(s *SQLiteStore, allowed bool) {
		t.Helper()
		var trace WorkspaceReloadTrace
		write := WithWorkspaceReloadTrace(withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref), &trace)
		write = WithMetadataOutputOwner(write, func(close func()) bool { t.Cleanup(close); return true })
		profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
		out := &residentWriteOutcome{}
		calls := 0
		handled, err := s.writeResidentDocument(write, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
			calls++
			if !allowed || len(data.Documents) != 1 || data.Documents[0].ID != ref {
				t.Fatal("callback used an unproved input")
			}
			data.Documents[0].Title = title
			return ref, nil
		}, false, out)
		if !handled || trace.FullAttempts != 0 || out.written != allowed {
			t.Fatalf("handled=%t written=%t allowed=%t trace=%+v err=%v", handled, out.written, allowed, trace, err)
		}
		if !allowed {
			if calls != 0 || !errors.Is(err, ErrDocumentSaveSourceBehind) {
				t.Fatalf("uncertified base: calls=%d err=%v", calls, err)
			}
		} else if err != nil || calls != 1 || trace.DeltaAttempts != 1 {
			t.Fatalf("verified base: calls=%d trace=%+v err=%v", calls, trace, err)
		}
	}
	save(missing, false)
	save(invalid, false)
	save(view, true)
	data := scaleColdTeamNative(t, view, ws)
	var docOK, projectOK bool
	for _, d := range data.Documents {
		if d.ID == ref {
			docOK = d.Title == title
		}
	}
	for _, p := range data.Projects {
		if p.ID == summaryProjectID {
			projectOK = p.Summary == summary
		}
	}
	if !docOK || !projectOK || compactDocumentProject(t, f, summaryProjectID).Summary != summary {
		t.Fatal("lost document or project update")
	}
}
