package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A title save prepared from the installed copy stores what one prepared from
// the records stores, also when a peer commits before the save's transaction.
func TestDocumentSaveFromTheInstalledCopy(t *testing.T) {
	f := newKeptIndexFixture(t)
	peer := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	const linkedLater = "ci-project-10"
	followed := false
	save := func(view *SQLiteStore, title string, projects []string, used, moved int64, between func()) {
		t.Helper()
		before, attempts := ResidentWriteStatsForTesting(), 0
		request := DocumentUpdateWriteRequest{Ref: "ci-doc-3", EditorSave: true, InstalledCopy: true, CopyFollowed: followed}
		request.PrepareEditorSave = func(context.Context, domain.Bootstrap, string) error {
			if attempts++; attempts == 1 && between != nil {
				between()
			}
			return nil
		}
		ctx := WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(t.Context(), f.data.Viewer), "ci-doc-3"), func(close func()) bool { t.Cleanup(close); return true })
		out := &residentWriteOutcome{}
		handled, err := view.writeResidentDocument(ctx, f.ws, "document.updated", nil, &documentUpdateImageProfile{request: request}, func(data *domain.Bootstrap) (string, error) {
			data.Documents[0].Title = title
			for _, project := range data.Projects {
				for i := range project.Resources {
					if project.Resources[i].ID == "ci-doc-3" {
						project.Resources[i].Title = title
					}
				}
			}
			return "ci-doc-3", nil
		}, false, out)
		if err != nil || !handled || !out.written {
			t.Fatalf("%s: handled %t written %t: %v", title, handled, out.written, err)
		}
		after := ResidentWriteStatsForTesting()
		if a, b := after["installed-copy.used"]-before["installed-copy.used"], after["installed-copy.moved"]-before["installed-copy.moved"]; a != used || b != moved || attempts != 1+int(moved) {
			t.Errorf("%s: %d attempts, %d prepared from the copy, %d moved", title, attempts, a, b)
		}
		for _, id := range projects {
			project := documentPointStoredProject(t, f.scaleFixture, id)
			if !slices.ContainsFunc(project.Resources, func(r domain.ProjectResource) bool { return r.ID == "ci-doc-3" && r.Title == title }) {
				t.Errorf("%s: not stored in %s", title, id)
			}
		}
	}
	projects := []string{"ci-project-04", summaryProjectID}
	save(f.view, "one", projects, 1, 0, nil)
	f.check(t, "save from the copy", true, true)
	save(f.view, "two", projects, 1, 0, nil)
	save(peer, "from a server that is behind", projects, 0, 0, nil)
	if err := f.view.RefreshInstalledMetadataSource(t.Context(), f.ws); err != nil {
		t.Fatal(err)
	}
	projects = append(projects, linkedLater)
	save(f.view, "three", projects, 1, 1, func() {
		tx := projectSplitTx(t, f.scaleFixture)
		defer tx.Rollback()
		p := documentPointStoredProject(t, f.scaleFixture, linkedLater)
		p.Resources = append(p.Resources, domain.ProjectResource{ID: "ci-doc-3", ProjectID: p.ID, Type: "document", Title: "Doc 3", PinnedTeamIDs: []string{}})
		journalScalePut(t, tx, f.ws, "projects", p.ID, p)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
	// A save that cannot replace the copy marks it, unless something else
	// updates the copy or the installed one already holds the save.
	if err := f.view.RefreshUnpublishedWorkspace(t.Context(), f.ws); err != nil {
		t.Fatal(err)
	}
	if f.view.WorkspaceUnpublished(f.ws) {
		t.Fatal("a refreshed copy is marked")
	}
	refused := func(title string) {
		t.Helper()
		locked := false
		restore := SetResidentWriteBeforeCommitForTesting(func() { f.view.writeMu.Lock(); locked = true })
		save(f.view, title, projects, 1, 0, nil)
		restore()
		if locked {
			f.view.writeMu.Unlock()
		}
	}
	for _, followed = range []bool{true, false} {
		before := ResidentWriteStatsForTesting()["save-unpublished.lock"]
		refused(map[bool]string{true: "four", false: "five"}[followed])
		if marked, counted := f.view.WorkspaceUnpublished(f.ws), ResidentWriteStatsForTesting()["save-unpublished.lock"]-before; marked == followed || (counted == 1) == followed {
			t.Errorf("followed %t: marked %t, counted %d", followed, marked, counted)
		}
		if err := f.view.RefreshUnpublishedWorkspace(t.Context(), f.ws); err != nil {
			t.Fatal(err)
		}
	}
	stamp, err := readMetadataStamp(t.Context(), f.view.db, f.ws)
	if err != nil {
		t.Fatal(err)
	}
	if f.view.installedLacksSave(t.Context(), f.ws, &metadataCommitStamp{value: stamp, ready: true}) {
		t.Error("the refreshed copy holds the save")
	}
}

// A standalone editor can request copy preparation without a route grant.
// A historical inline project can have a valid ID and a complete lookup index.
func TestDocumentSaveInlineProjects(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'", ws); err != nil {
		t.Fatal(err)
	}
	rootCollection(t, f.SQLiteStore, ws, "projects", []byte(`[{"id":"inline","name":"Inline"}]`))
	view := coldIncrementalReloadedView(t, f, ws)
	if inline, err := metadataFieldStoredInline(ctx, f.db, f.dialect, ws, "projects"); err != nil || !inline {
		t.Fatalf("inline projects %t: %v", inline, err)
	}
	stop := errors.New("checked preparation")
	req := DocumentUpdateWriteRequest{Ref: "ci-doc-2", EditorSave: true, InstalledCopy: true}
	req.PrepareEditorSave = func(_ context.Context, _ domain.Bootstrap, copyEpoch string) error {
		if copyEpoch != "" {
			t.Error("prepared a save from the copy with inline projects")
		}
		return stop
	}
	edit := residentDocumentEdit{store: view, workspace: ws, eventType: "document.updated",
		owner: &ResourceRead{store: view}, profile: &documentUpdateImageProfile{request: req}}
	defer edit.owner.Close()
	if err := edit.prepareSQL(ctx, nil, nil, false); !errors.Is(err, stop) {
		t.Fatalf("save preparation: %v", err)
	}
}

func TestDocumentSaveInstalledFallback(t *testing.T) {
	for _, mode := range []string{"prepare budget", "callback budget", "stamp moved"} {
		t.Run(mode, func(t *testing.T) {
			f := newKeptIndexFixture(t)
			const ref = "ci-doc-2"
			ctx := WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(t.Context(), f.data.Viewer), ref), func(close func()) bool { t.Cleanup(close); return true })
			request := DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, InstalledCopy: true}
			copies, snapshots := 0, 0
			request.PrepareEditorSave = func(_ context.Context, _ domain.Bootstrap, copyEpoch string) error {
				if copyEpoch != "" {
					copies++
					switch mode {
					case "prepare budget":
						return ErrMetadataWorkBudget
					case "stamp moved":
						return residentFallback(residentStampMoved)
					}
					return nil
				}
				snapshots++
				if mode == "stamp moved" && snapshots < minimumDocumentSaveAttempts {
					// Expire the retry window before the last guaranteed SQL attempt.
					if snapshots == minimumDocumentSaveAttempts-1 {
						window := documentSaveRetryWindow
						if f.view.dialect == "mysql" {
							window = mysqlDocumentSaveRetryWindow
						}
						<-time.After(window)
					}
					return ErrConcurrentWrite
				}
				return nil
			}
			out := &residentWriteOutcome{}
			handled, err := f.view.writeResidentDocument(ctx, f.ws, "document.updated", nil, &documentUpdateImageProfile{request: request}, func(data *domain.Bootstrap) (string, error) {
				if snapshots == 0 {
					return "", ErrMetadataWorkBudget
				}
				data.Documents[0].Title = "Prepared with SQL"
				return ref, nil
			}, false, out)
			want := 1
			if mode == "stamp moved" {
				want = minimumDocumentSaveAttempts
			}
			if err != nil || !handled || !out.written || copies != 1 || snapshots != want {
				t.Fatalf("copies %d, snapshots %d (want %d), handled %t, written %t: %v", copies, snapshots, want, handled, out.written, err)
			}
		})
	}
}
