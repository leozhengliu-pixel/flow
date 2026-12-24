package store

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func compactDocumentProject(t *testing.T, f scaleFixture, id string) domain.Project {
	t.Helper()
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	work := &ResourceRead{store: f.SQLiteStore}
	defer work.Close()
	state, err := readProjectSplitState(t.Context(), tx, f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := work.writeExpandedProject(t.Context(), tx, f.data.Workspace.URLKey, id, state.phase, &buf); err != nil {
		t.Fatal(err)
	}
	var p domain.Project
	if err := json.Unmarshal(buf.Bytes(), &p); err != nil || p.ID != id {
		t.Fatalf("expanded project: %v", err)
	}
	return p
}

// The cold facade intentionally omits progress. Read the installed
// source directly to compare its complete logical record with SQL.
func documentSaveInstalledProject(t *testing.T, view *SQLiteStore, ws, id string) domain.Project {
	t.Helper()
	source, err := view.retainMetadataLogicalSource(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	installed, err := source.Select(t.Context(), MetadataRecordScope{Fields: []string{"projects"}}, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	idx := slices.IndexFunc(installed.Projects, func(item domain.Project) bool { return item.ID == id })
	if idx < 0 {
		t.Fatal("project missing")
	}
	return installed.Projects[idx]
}

func TestDocumentSaveCompactLinked(t *testing.T) {
	for _, mode := range []string{"progress-only", "children", "same-length", "complete", "resources"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := summaryCompactFixture(t)
			ctx := t.Context()
			const ref = "ci-doc-0"
			const title = "new title"
			p := compactDocumentProject(t, f, summaryProjectID)
			if mode == "progress-only" {
				// Deleting a last item must distinguish an empty list from
				// a projection which omitted it.
				p.Comments = []domain.Comment{}
				p.DescriptionRevisions = []domain.ProjectDescriptionRevision{}
				p.Milestones = []domain.ProjectMilestone{}
			}
			var raw []byte
			if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", ws, ref).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var doc domain.Document
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			doc.ProjectIDs = []string{p.ID}
			p.Resources = []domain.ProjectResource{{ID: ref, ProjectID: p.ID, Type: "document", Title: doc.Title, URL: "/document/" + ref, PinnedTeamIDs: []string{}, CreatedAt: doc.CreatedAt}}
			tx := projectSplitTx(t, f)
			journalScalePut(t, tx, ws, "documents", ref, doc)
			if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, p), nil); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			before := compactDocumentProject(t, f, p.ID)
			if mode == "complete" {
				pass, err := f.runProjectCompactPass(ctx, ws, f.data.Workspace.ID, 64, time.Nanosecond)
				if err != nil || !pass.exhausted {
					t.Fatalf("compact: %+v %v", pass, err)
				}
				splitDetailCompactPhase(t, f, projectSplitComplete)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			wantCalls := 1
			if mode == "same-length" {
				wantCalls = 2
				interleaved := false
				defer SetResidentWriteBeforeCommitForTesting(func() {
					if interleaved {
						return
					}
					interleaved = true
					old := projectCompactData(t, f, p.ID)
					before.Comments[0].Body = "modified"
					writer := projectSplitTx(t, f)
					if err := writeMetadataRecordRow(ctx, writer, ws, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, before), nil); err != nil {
						t.Fatal(err)
					}
					if err := writer.Commit(); err != nil {
						t.Fatal(err)
					}
					if next := projectCompactData(t, f, p.ID); len(next) != len(old) || bytes.Equal(next, old) {
						t.Fatal("expected a new serial with the same physical length")
					}
					if err := view.ReloadWorkspace(ctx, ws); err != nil {
						t.Fatal(err)
					}
				})()
			}
			write := WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref), func(close func()) bool { t.Cleanup(close); return true })
			profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
			out := &residentWriteOutcome{}
			commits := 0
			if mode == "resources" {
				defer SetResidentWriteBeforeCommitForTesting(func() { commits++ })()
				wantCalls = 2
				profile.request.InstalledCopy = true
				profile.request.PrepareEditorSave = func(_ context.Context, _ domain.Bootstrap, epoch string) error {
					if epoch != "" {
						before.Resources = append(before.Resources, domain.ProjectResource{ID: "peer", Type: "link", ProjectID: p.ID, Title: "Peer", URL: "https://example.test/peer", PinnedTeamIDs: []string{}})
						writer := projectSplitTx(t, f)
						defer writer.Rollback()
						if err := writeMetadataRecordRow(ctx, writer, ws, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, before), nil); err != nil {
							t.Fatal(err)
						}
						if err := writer.Commit(); err != nil {
							t.Fatal(err)
						}
						if err := view.ReloadWorkspace(ctx, ws); err != nil {
							t.Fatal(err)
						}
					}
					return nil
				}
			}
			calls := 0
			handled, err := view.writeResidentDocument(write, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
				calls++
				wantResources := 1
				if mode == "resources" && calls == 2 {
					wantResources++
				}
				if len(data.Documents) != 1 || data.Documents[0].ID != ref || len(data.Projects) != 1 || data.Projects[0].ID != p.ID || len(data.Projects[0].Resources) != wantResources {
					t.Fatal("missing document link")
				}
				data.Documents[0].Title = title
				data.Projects[0].Resources[0].Title = title
				return ref, nil
			}, false, out)
			if mode == "resources" && commits != 1 {
				t.Errorf("reached commit %d times, want 1", commits)
			}
			if err != nil || !handled || !out.written || calls != wantCalls {
				t.Fatalf("handled=%t written=%t calls=%d err=%v", handled, out.written, calls, err)
			}
			assert := func(label string, after domain.Project) {
				t.Helper()
				if !sameSplitProgress(&before, &after) || !reflect.DeepEqual(before.Comments, after.Comments) || !reflect.DeepEqual(before.DescriptionRevisions, after.DescriptionRevisions) || !reflect.DeepEqual(before.Milestones, after.Milestones) {
					t.Fatalf("%s children changed, progress %d -> %d", label, len(before.ProgressHistory), len(after.ProgressHistory))
				}
				if len(after.Resources) != len(before.Resources) || after.Resources[0].ID != ref || after.Resources[0].Title != title || !reflect.DeepEqual(after.Resources[1:], before.Resources[1:]) {
					t.Fatalf("%s missing title", label)
				}
			}
			var events int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='document.updated' AND aggregate_id=?", f.data.Workspace.ID, ref).Scan(&events); err != nil || events != 1 {
				t.Fatalf("published %d updates: %v", events, err)
			}
			assert("SQL", compactDocumentProject(t, f, p.ID))
			assert("installed", documentSaveInstalledProject(t, view, ws, p.ID))
		})
	}
}

// The compact parent can change nil to [] without inserting or removing
// a single child. A projects-only journal does not prove a summary edit.
func TestDocumentSaveCompactIndependent(t *testing.T) {
	f, _, ws := summaryCompactFixture(t)
	ctx := t.Context()
	const id = "ci-project-00"
	const ref = "ci-doc-0"
	p := compactDocumentProject(t, f, id)
	if p.Comments != nil || !bytes.Contains(projectCompactData(t, f, id), []byte(projectSplitCompactKey)) {
		t.Fatal("expected a compact parent with nil comments")
	}
	view := coldIncrementalReloadedView(t, f, ws)
	interleaved := false
	defer SetResidentWriteBeforeCommitForTesting(func() {
		if interleaved {
			return
		}
		interleaved = true
		p.Comments = []domain.Comment{}
		writer := projectSplitTx(t, f)
		var order int
		if err := writer.QueryRowContext(ctx, "SELECT collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, id).Scan(&order); err != nil {
			t.Fatal(err)
		}
		record := splitWriteRecord(t, p)
		record.order = order
		if err := writeMetadataRecordRow(ctx, writer, ws, metadataRecordKey{"projects", id}, record, nil); err != nil {
			t.Fatal(err)
		}
		if err := writer.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := view.ReloadWorkspace(ctx, ws); err != nil {
			t.Fatal(err)
		}
	})()
	write := WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref), func(close func()) bool { t.Cleanup(close); return true })
	profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
	out := &residentWriteOutcome{}
	calls := 0
	handled, err := view.writeResidentDocument(write, ws, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
		calls++
		data.Documents[0].Title = "changed"
		return ref, nil
	}, false, out)
	if err != nil || !handled || !out.written || calls != 1 {
		t.Fatalf("handled=%t written=%t calls=%d err=%v", handled, out.written, calls, err)
	}
	installed := documentSaveInstalledProject(t, view, ws, id)
	if installed.Comments == nil || len(installed.Comments) != 0 {
		t.Fatal("lost nil to empty change")
	}
}
