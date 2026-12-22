package store

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Both replicas write through the ordinary summary/editor routes. The
// second replica has a stale installation and its own certified baseline.
// The issue and comment commits advance the journal but not metadata.
func TestDocumentSaveMixedSource(t *testing.T) {
	for _, mode := range []string{"external", "title", "linked", "alias", "body", "coalesced"} {
		t.Run(mode, func(t *testing.T) {
			f, _, _, ws := completeProjectInsertFixture(t)
			ctx := t.Context()
			const peerDoc = "ci-doc-1"
			const target = "ci-doc-0"
			const peerTitle = "peer title"
			const summary = "new summary"
			issues := issueSearchProjectionIssues(f.data, 1)
			issues[0].Version = 1
			if err := f.ImportIssues(ctx, ws, issues); err != nil {
				t.Fatal(err)
			}
			readDoc := func(id string) domain.Document {
				t.Helper()
				var raw []byte
				if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", ws, id).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var doc domain.Document
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatal(err)
				}
				return doc
			}
			if mode == "linked" {
				p := compactDocumentProject(t, f, summaryProjectID)
				doc := readDoc(peerDoc)
				doc.ProjectIDs = []string{p.ID}
				p.Resources = []domain.ProjectResource{{ID: peerDoc, ProjectID: p.ID, Type: "document", Title: doc.Title, URL: "/document/" + peerDoc, PinnedTeamIDs: []string{}, CreatedAt: doc.CreatedAt}}
				tx := projectSplitTx(t, f)
				journalScalePut(t, tx, ws, "documents", peerDoc, doc)
				if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), nil); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			writer := coldIncrementalReloadedView(t, f, ws)
			view := coldIncrementalReloadedView(t, f, ws)
			save := func(store *SQLiteStore, ref, title string) {
				t.Helper()
				var trace WorkspaceReloadTrace
				write := WithWorkspaceReloadTrace(withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref), &trace)
				write = WithMetadataOutputOwner(write, func(close func()) bool { t.Cleanup(close); return true })
				profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
				out := &residentWriteOutcome{}
				calls := 0
				handled, err := store.writeResidentDocument(write, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
					calls++
					if len(data.Documents) != 1 || data.Documents[0].ID != ref {
						t.Fatal("wrong target")
					}
					doc := &data.Documents[0]
					doc.Title = title
					doc.MarkUpdated(f.data.Viewer, time.Now().UTC())
					doc.Version++
					if mode == "linked" && ref == peerDoc {
						if len(data.Projects) != 1 || len(data.Projects[0].Resources) != 1 {
							t.Fatal("missing resource")
						}
						data.Projects[0].Resources[0].Title = title
					}
					return ref, nil
				}, false, out)
				if err != nil || !handled || !out.written || calls != 1 || trace.FullAttempts != 0 || trace.DeltaAttempts != 0 {
					t.Fatalf("ref=%s handled=%t written=%t calls=%d trace=%+v err=%v", ref, handled, out.written, calls, trace, err)
				}
			}
			if mode == "title" || mode == "linked" {
				save(writer, peerDoc, peerTitle)
			}
			edit := summaryEditContext(ctx, f.data.Viewer)
			if err := editSummary(edit, writer, ws, "peer", nil); err != nil {
				t.Fatal(err)
			}
			issues[0].Title = "issue title"
			issues[0].Version++
			if err := f.ImportIssues(ctx, ws, issues); err != nil {
				t.Fatal(err)
			}
			comment := domain.Comment{ID: "mixed-comment", Body: "mixed", CreatedAt: time.Now().UTC()}
			row, err := contentRecordRowFor(ws, "comment", issues[0].ID, comment)
			if err != nil {
				t.Fatal(err)
			}
			content := projectSplitTx(t, f)
			if err := writeContentRecordRows(ctx, content, []contentRecordRow{row}); err != nil {
				t.Fatal(err)
			}
			if err := content.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := editSummary(edit, view, ws, summary, nil); err != nil {
				t.Fatal(err)
			}
			if mode == "alias" || mode == "body" || mode == "coalesced" {
				doc := readDoc(peerDoc)
				doc.Title = peerTitle
				if mode == "alias" {
					doc.SlugID = target
				}
				if mode == "body" {
					doc.Content = "different content"
				}
				tx := projectSplitTx(t, f)
				journalScalePut(t, tx, ws, "documents", peerDoc, doc)
				if mode == "coalesced" {
					if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data) VALUES(?,'comment','extra','second','',?)", ws, []byte(`{"id":"second"}`)); err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			local, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer local.Release()
			if !local.behind.Load() || local.Stamp().revision >= 0 {
				t.Fatal("expected partial source")
			}
			probe, trace := newMutationTrace(ctx, time.Now())
			before := view.MetadataWorkUsedForTesting()
			source := view.documentSummarySource(probe, ws, f.data.Workspace.ID)
			if source != nil {
				source.Release()
			}
			if view.MetadataWorkUsedForTesting() != before {
				t.Fatal("work leaked")
			}
			if mode == "alias" || mode == "body" || mode == "coalesced" {
				reason := "document-row"
				if mode == "coalesced" {
					reason = "interval"
				}
				if source != nil || !reflect.DeepEqual(trace.attrs, []any{"save_source_skip", reason}) {
					t.Fatalf("unsafe snapshot or wrong refusal: %v", trace.attrs)
				}
				return
			}
			if source == nil {
				t.Fatalf("mixed source refused: %v", trace.attrs)
			}
			save(view, target, "new target")
			if readDoc(target).Title != "new target" {
				t.Fatal("missing committed target")
			}
			fresh := coldIncrementalReloadedView(t, f, ws)
			got := documentSaveInstalledProject(t, view, ws, summaryProjectID)
			if got.Summary != summary || !reflect.DeepEqual(got, documentSaveInstalledProject(t, fresh, ws, summaryProjectID)) {
				t.Fatal("project differs from fresh SQL")
			}
			if mode == "linked" && got.Resources[0].Title != peerTitle {
				t.Fatal("lost resource title")
			}
			a, b := scaleColdTeamNative(t, view, ws), scaleColdTeamNative(t, fresh, ws)
			if !reflect.DeepEqual(a.Documents, b.Documents) {
				t.Fatal("installed documents differ from fresh SQL")
			}
			var count int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.updated' AND aggregate_id=?", f.data.Workspace.ID, target).Scan(&count); err != nil || count != 1 {
				t.Fatalf("events=%d err=%v", count, err)
			}
		})
	}
}

func TestDocumentSaveMixedKeys(t *testing.T) {
	for _, kind := range []string{"projects", "documents"} {
		for _, id := range []string{`["resource","id"]`, "bad\xff", "lossy\ufffd"} {
			key := RecordKey{Kind: kind, ID: id}
			before := &coldPublishState{records: map[string]map[string]coldPublishRecord{kind: {id: {version: 1}}}}
			change := projectJournalEntry{CommittedChange: CommittedChange{Records: []RecordDelta{{Key: key, Version: "2"}}}}
			w := documentMixedWindow{versions: map[RecordKey]int64{}}
			if w.accept(before, change) || w.metadata != 0 {
				t.Fatalf("ambiguous key counted as a metadata write: %q", key)
			}
		}
	}
	records := map[string]coldPublishRecord{"z": {order: 0}, "A": {order: 1}, "a": {order: 1}, "é": {order: 1}, "e\u0301": {order: 1}, "blob": {order: 2, physical: true}}
	for i, id := range []string{"z", "A", "a", "e\u0301", "é"} {
		if !mixedDocumentOrdinal(records, id, i) || mixedDocumentOrdinal(records, id, i+1) {
			t.Fatalf("wrong byte order for %q", id)
		}
	}
	if mixedDocumentOrdinal(records, "blob", 5) || mixedDocumentOrdinal(records, "missing", 0) {
		t.Fatal("ambiguous ordinal accepted")
	}
}
