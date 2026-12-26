package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	"flow/api/internal/domain"

	"github.com/jackc/pgx/v5/pgconn"
)

// Use ordinary writers. Only their order, and the failure immediately
// before COMMIT in the lifetime cases, are controlled here.
func TestSavePredecessor(t *testing.T) {
	testSavePredecessor(t, "before", "during", "after", "resources", "twice", "peer", "after-pin", "after-commit", "access", "same-document", "linked-project", "external", "no-proof", "rollback", "retry", "cancel", "panic")
}

func TestSaveTentativeRevision(t *testing.T) {
	testSavePredecessor(t, "after-pin", "tentative")
}

func TestSavePredecessorEligibility(t *testing.T) {
	testSavePredecessor(t, "eligible", "marked")
	if journalScaleDatabaseConfig(t).Driver == "mysql" {
		testSavePredecessor(t, "application")
	}
}

// The peer runs an entire write while the save holds its transaction.
// Keep both writers and their SQL pools on one test clock, from open through
// cleanup. The save still uses its normal deadline and cancellation path.
func withSavePeerClock(overlap bool, run func(*testing.T)) func(*testing.T) {
	return func(t *testing.T) {
		if !overlap || journalScaleDatabaseConfig(t).Driver == "sqlite" {
			run(t)
			return
		}
		synctest.Test(t, run)
	}
}

func testSavePredecessor(t *testing.T, modes ...string) {
	t.Helper()
	for _, mode := range modes {
		t.Run(mode, withSavePeerClock(mode != "same-document", func(t *testing.T) {
			var f *keptIndexFixture
			if mode == "application" {
				config := journalScaleDatabaseConfig(t)
				repo := openCaptureStore(t, config, RecordJournalCaptureApplication)
				if repo.db.captureTriggers.Load() {
					t.Cleanup(func() { openCaptureStore(t, config, RecordJournalCaptureTriggers).Close() })
				}
				f = seedKeptIndexFixture(t, seedJournalScaleDatabase(t, repo))
				if f.view.RecordJournalCapture() != RecordJournalCaptureApplication {
					t.Fatal("expected application capture")
				}
			} else {
				f = newKeptIndexFixture(t)
			}
			ctx, view, ws := t.Context(), f.view, f.ws
			conflict := mode == "linked-project" || mode == "same-document"
			if view.dialect == "sqlite" && !conflict && mode != "before" {
				t.Skip("SQLite serializes writers after the document lock")
			}
			restricted := mode == "marked" || mode == "application" || mode == "eligible" && view.RecordJournalCapture() != RecordJournalCaptureTriggers
			ref := "ci-doc-2"
			switch mode {
			case "resources":
				ref = "ci-doc-1"
			case "linked-project":
				ref = "ci-doc-3"
			}
			peer := coldIncrementalReloadedView(t, f.scaleFixture, ws)
			prepareMetadataShards(t, ctx, f.db, ws)
			initial := view.metadataResidency.logical[ws]
			start := initial.Stamp()
			write, cancel := context.WithCancel(ctx)
			defer cancel()
			var outputs []func()
			write = WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(write, f.data.Viewer), ref), func(close func()) bool { outputs = append(outputs, close); return true })
			closeOutputs := func() {
				for _, close := range outputs {
					close()
				}
				outputs = nil
			}
			defer closeOutputs()
			refs := func(s *metadataLogicalSource) int { s.mu.Lock(); defer s.mu.Unlock(); return s.refs }
			var summaries []*metadataLogicalSource
			var counts []int
			var attempts []*metadataCommitStamp
			var calls, edits int
			var editing, late, lockedConflict bool
			title := "first summary"
			edit := func() {
				if editing || edits != 0 && !(mode == "retry" && edits == 1 && len(attempts) == 1) {
					return
				}
				editing = true
				defer func() { editing = false }()
				edits++
				if mode == "same-document" {
					f.save(t, ctx, view, ref, false)
					return
				}
				target := view
				if mode == "peer" {
					target = peer
				}
				if edits == 2 {
					title = "summary on retry"
				}
				if err := editSummary(summaryEditContext(ctx, f.data.Viewer), target, ws, title, nil); err != nil {
					t.Fatal(err)
				}
				source := target.metadataResidency.logical[ws]
				summaries = append(summaries, source)
				counts = append(counts, refs(source))
				switch mode {
				case "twice":
					if err := editSummary(summaryEditContext(ctx, f.data.Viewer), view, ws, "second summary", nil); err != nil {
						t.Fatal(err)
					}
				case "marked":
					view.markUnpublished(ws)
				case "no-proof":
					if initial.nextSummary.Swap(nil) == nil {
						t.Fatal("missing summary receipt before withdrawal")
					}
				}
			}

			// The statement observer runs before the query. The next statement
			// follows Scan. The row hook covers the interval between those two.
			beforeLock := mode == "same-document" || view.dialect == "sqlite"
			if beforeLock {
				defer SetResidentWriteBeforeCommitForTesting(edit)()
			}
			if mode == "during" {
				write = context.WithValue(write, saveStampRowHook{}, edit)
			}
			read := false
			write = WithSQLStatementArgsObserverForTesting(write, func(q string, args []any) {
				if calls == 0 {
					return
				}
				if read && !beforeLock && mode != "during" && mode != "before" {
					read = false
					edit()
				}
				if strings.HasPrefix(q, "SELECT "+metadataStampColumns+", (") {
					read = true
					if !beforeLock && mode == "before" {
						edit()
					}
				}
				if conflict && calls == 1 && edits == 1 && strings.HasPrefix(q, "SELECT field,record_key,version,deleted FROM record_versions WHERE ") && len(args) >= 3 {
					lockedConflict = lockedConflict || mode == "same-document" && args[1] == "documents" && args[2] == ref || mode == "linked-project" && args[1] == "projects" && args[2] == summaryProjectID
				}
			})
			hooks := &commitHooks{metadataShard: func(tx *sqlTx, _ string) int {
				if tx.checkEditorDeadline == nil {
					return 11
				}
				return 3
			}}
			var cancelled bool
			hooks.beforeMetadataCheck = func(tx *sqlTx, cancel context.CancelFunc) {
				if mode == "tentative" && tx.checkEditorDeadline != nil {
					cancelled = true
					cancel()
				}
			}
			stop := errors.New("stop after pin")
			hooks.afterMetadataStamps = func(tx *sqlTx) {
				if tx.checkEditorDeadline == nil || editing {
					return
				}
				c := tx.metadataCommitStamps[ws]
				attempts = append(attempts, c)
				if c.base == nil || c.base.workspaceID != start.workspaceID || c.ownAdvance != 1 || c.editor == nil {
					t.Fatal("missing save stamp")
				}
				if conflict || mode == "before" {
					if c.predecessor != nil || c.missedPeer || c.base.revision != start.revision+1 {
						t.Fatal("save did not use the updated base")
					}
					return
				}
				if !c.editor.saveFence.installed || !c.missedPeer || c.base.revision != start.revision+int64(len(attempts)-1) {
					t.Fatal("did not cross the summary on the installed input")
				}
				if mode == "twice" {
					if c.value.revision != c.base.revision+3 || c.predecessor != nil {
						t.Fatal("expected two foreign advances")
					}
					return
				}
				if c.value.revision != c.base.revision+2 {
					t.Fatal("expected one foreign advance")
				}
				if restricted {
					if initial.nextSummary.Load() == nil || c.predecessor != nil || view.WorkspaceUnpublished(ws) != (mode == "marked") {
						t.Fatal("expected a summary receipt without a retained predecessor")
					}
					return
				}
				if mode == "peer" || mode == "no-proof" {
					if c.predecessor != nil || initial.nextSummary.Load() != nil {
						t.Fatal("unexpected local receipt")
					}
					if mode == "peer" && (view.metadataResidency.logical[ws] != initial || peer.metadataResidency.logical[ws].Stamp().revision != start.revision+1) {
						t.Fatal("missing peer advance")
					}
					return
				}
				i := len(attempts) - 1
				if len(summaries) != i+1 || c.predecessor == nil || c.predecessor != summaries[i] || refs(c.predecessor) != counts[i]+1 {
					t.Fatal("save did not retain its own predecessor")
				}
				if i > 0 {
					if attempts[0].predecessor != nil || summaries[0] == summaries[i] || c.editor.owner.source != summaries[0] {
						t.Fatal("retry did not start from the first summary")
					}
					return
				}
				switch mode {
				case "after-pin", "tentative":
					if err := editSummary(summaryEditContext(ctx, f.data.Viewer), view, ws, "later summary", nil); err != nil {
						t.Fatal(err)
					}
					if view.metadataResidency.logical[ws].Stamp() != c.value {
						t.Fatal("second shard did not reach the provisional sum")
					}
					late = true
				case "rollback":
					tx.checkEditorDeadline = func() error { return stop }
				case "retry":
					tx.checkEditorDeadline = func() error { return &pgconn.PgError{Code: "40P01"} }
				case "cancel":
					cancel()
				case "panic":
					panic(stop)
				}
			}
			hooks.afterCommit = func(tx *sqlTx) {
				if tx.checkEditorDeadline == nil || editing {
					return
				}
				switch mode {
				case "after-commit":
					if err := editSummary(summaryEditContext(ctx, f.data.Viewer), peer, ws, "later summary", nil); err != nil {
						t.Fatal(err)
					}
					late = true
				case "access":
					advanceCommentEpoch(t, ctx, f.scaleFixture)
					late = true
				case "external":
					p := documentPointStoredProject(t, f.scaleFixture, summaryProjectID)
					p.Summary = "external change"
					raw, err := json.Marshal(p)
					if err != nil {
						t.Fatal(err)
					}
					var data any = string(raw)
					if view.dialect == "postgres" {
						data = raw
					}
					if _, err = f.db.DB.ExecContext(ctx, rewriteSQL("UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?", view.dialect), data, ws, p.ID); err != nil {
						t.Fatal(err)
					}
					late = true
				}
			}
			defer f.db.commitHooks.Store(f.db.commitHooks.Swap(hooks))
			out := &residentWriteOutcome{}
			request := DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, InstalledCopy: true}
			var handled bool
			var err error
			func() {
				defer func() {
					if v := recover(); v != nil {
						if mode != "panic" || v != stop {
							panic(v)
						}
						err = stop
					}
				}()
				handled, err = view.writeResidentDocument(write, ws, "document.updated", nil, &documentUpdateImageProfile{request: request}, func(data *domain.Bootstrap) (string, error) {
					calls++
					data.Documents[0].Title = "title after summary"
					for _, p := range data.Projects {
						for i, r := range p.Resources {
							if r.ID == ref {
								p.Resources[i].Title = data.Documents[0].Title
							}
						}
					}
					return ref, nil
				}, false, out)
			}()
			closeOutputs()
			want := 1
			if mode == "retry" {
				want = 2
			}
			if edits != want || len(attempts) != want {
				t.Fatalf("edits=%d commits=%d error=%v", edits, len(attempts), err)
			}
			for _, c := range attempts {
				if c.predecessor != nil || c.editor != nil {
					t.Fatal("attempt retained save state")
				}
			}
			if mode == "rollback" || mode == "panic" || mode == "cancel" {
				if mode == "cancel" {
					stop = context.Canceled
				}
				if !errors.Is(err, stop) || out.written || refs(summaries[0]) != counts[0] {
					t.Fatalf("rollback error=%v written=%t refs=%d want %d", err, out.written, refs(summaries[0]), counts[0])
				}
				coldIncrementalAssertExact(t, f.scaleFixture, view, ws, mode)
				return
			}
			if err != nil || !handled || !out.written {
				t.Fatalf("save handled=%t written=%t err=%v", handled, out.written, err)
			}
			if conflict && (!lockedConflict || calls != 2) {
				t.Fatalf("version lock=%t callbacks=%d", lockedConflict, calls)
			}
			c := attempts[len(attempts)-1]
			switch mode {
			case "after-pin", "tentative", "after-commit", "access", "external":
				if !late || !c.behind {
					t.Fatal("live check did not refuse the late change")
				}
				live, epoch, gaps := savePredecessorLive(t, view, ws)
				if mode == "tentative" && (!cancelled || c.confirmed || c.value != view.metadataResidency.logical[ws].Stamp() || live.revision != c.value.revision+1) {
					t.Fatal("expected an unconfirmed stamp matching the installed summary one revision behind SQL")
				}
				if mode == "access" && (live != c.value || epoch == summaries[0].summary.epoch || gaps != 0) {
					t.Fatal("expected an epoch change only")
				}
				if (mode == "after-commit" || mode == "after-pin") && live.revision != start.revision+3 {
					t.Fatal("expected another committed advance")
				}
				if mode == "external" && gaps == 0 {
					t.Fatal("missing external edit coverage gap")
				}
			}
			marked := view.WorkspaceUnpublished(ws)
			if marked != (restricted || late || mode == "twice" || mode == "peer" || mode == "no-proof") {
				t.Fatalf("unexpected unpublished state %t", marked)
			}
			if mode == "external" {
				for remaining := true; remaining; {
					if remaining, err = view.RepairRecordJournal(ctx, f.data.Workspace.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			if marked {
				if err := view.RefreshUnpublishedWorkspace(ctx, ws); err != nil {
					t.Fatal(err)
				}
			}
			if !marked && c.missedPeer {
				if !c.confirmed || c.behind || !view.metadataResidency.logical[ws].certifiesSplitSave(c.value) {
					t.Fatal("missing exact successor")
				}
				for _, s := range summaries {
					if refs(s) != 0 {
						t.Fatal("retired summary reference")
					}
				}
				checkSavedSummary(t, f, ref, title)
			} else {
				coldIncrementalAssertExact(t, f.scaleFixture, view, ws, mode)
			}
		}))
	}
}

func savePredecessorLive(t *testing.T, view *SQLiteStore, ws string) (copyStamp, string, int) {
	t.Helper()
	var gaps int
	live, epoch, err := view.readAccessStamp(t.Context(), view.db, ws, &gaps)
	if err != nil {
		t.Fatal(err)
	}
	return live, epoch, gaps
}

func checkSavedSummary(t *testing.T, f *keptIndexFixture, ref, summary string) {
	t.Helper()
	coldIncrementalAssertExact(t, f.scaleFixture, f.view, f.ws, "summary and document")
	sql := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	doc, ok := f.view.DocumentByID(f.ws, ref)
	wantDoc, exists := sql.DocumentByID(f.ws, ref)
	if !ok || !exists || doc.Title != "title after summary" || !reflect.DeepEqual(doc, wantDoc) {
		t.Fatal("document read differs from SQL reload")
	}
	project, ok := f.view.ProjectByID(f.ws, summaryProjectID)
	wantProject, exists := sql.ProjectByID(f.ws, summaryProjectID)
	if !ok || !exists || project.Summary != summary || !reflect.DeepEqual(project, wantProject) {
		t.Fatal("project read differs from SQL reload")
	}
}
