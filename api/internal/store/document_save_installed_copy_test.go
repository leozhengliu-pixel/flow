package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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
		tx := projectFixtureTx(t, f.scaleFixture)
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

	// The linked project version is read with the document, before the
	// editor callback changes its resource title.
	if err := peer.RefreshInstalledMetadataSource(t.Context(), f.ws); err != nil {
		t.Fatal(err)
	}
	const summary = "peer summary"
	save(f.view, "six", projects, 1, 1, func() {
		if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), peer, f.ws, summary, nil); err != nil {
			t.Fatal(err)
		}
	})
	if got := documentPointStoredProject(t, f.scaleFixture, summaryProjectID).Summary; got != summary {
		t.Errorf("linked project summary %q, want %q", got, summary)
	}
	if got := readFencedAttachment(t, f.scaleFixture, f.ws, "ci-doc-3").Title; got != "six" {
		t.Errorf("saved document title %q, want six", got)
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
	checkDocumentSaveSource(t, ctx, view, ws, "ci-doc-2", false)
}

func checkDocumentSaveSource(t *testing.T, ctx context.Context, view *SQLiteStore, ws, ref string, installed bool) {
	t.Helper()
	stop := errors.New("checked preparation")
	req := DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, InstalledCopy: true}
	req.PrepareEditorSave = func(_ context.Context, _ domain.Bootstrap, copyEpoch string) error {
		if (copyEpoch != "") != installed {
			t.Errorf("copy preparation %t, want %t", copyEpoch != "", installed)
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

func TestDocumentSavePendingEvent(t *testing.T) {
	f := newKeptIndexFixture(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	checkDocumentSaveSource(t, ctx, f.view, f.ws, "ci-doc-2", true)
	event := idgen.New("event")
	if _, err := f.db.ExecContext(ctx, "INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES(?,?,?)", idgen.New("tx"), event, f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.db.ExecContext(ctx, "DELETE FROM record_journal_event_pending WHERE event_id=?", event); err != nil {
			t.Error(err)
		}
	}()
	checkDocumentSaveSource(t, ctx, f.view, f.ws, "ci-doc-2", false)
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

// The selected project matters even when this edit writes only the document.
// A new current slug also wins over a previous slug on an unchanged document.
func TestDocumentSaveMovedDependencies(t *testing.T) {
	for _, mode := range []string{"rename", "unlink", "unrelated", "before row", "slug", "callback"} {
		t.Run(mode, func(t *testing.T) {
			f := newKeptIndexFixture(t)
			const id = "ci-doc-1"
			ref := id
			project := "ci-project-04"
			if mode == "unrelated" || mode == "callback" {
				project = "ci-project-10"
			}
			if mode == "slug" {
				ref = "previous"
				doc := readFencedAttachment(t, f.scaleFixture, f.ws, id)
				doc.PreviousSlugIDs = []string{ref}
				tx := projectFixtureTx(t, f.scaleFixture)
				journalScalePut(t, tx, f.ws, "documents", id, doc)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if err := f.view.ReloadWorkspace(t.Context(), f.ws); err != nil {
					t.Fatal(err)
				}
			}
			changed := false
			peer := func() {
				if changed {
					return
				}
				changed = true
				p := documentPointStoredProject(t, f.scaleFixture, project)
				doc := readFencedAttachment(t, f.scaleFixture, f.ws, "ci-doc-2")
				tx := projectFixtureTx(t, f.scaleFixture)
				defer tx.Rollback()
				if mode == "slug" {
					doc.SlugID = ref
					journalScalePut(t, tx, f.ws, "documents", doc.ID, doc)
				} else {
					if mode == "unlink" {
						p.Resources = slices.DeleteFunc(p.Resources, func(r domain.ProjectResource) bool { return r.ID == id })
					} else {
						p.Name = "Peer"
					}
					journalScalePut(t, tx, f.ws, "projects", p.ID, p)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			ctx := WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(t.Context(), f.data.Viewer), ref), func(close func()) bool { t.Cleanup(close); return true })
			attempts, copies, scans := 0, 0, 0
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if mode == "before row" && strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u") {
					peer()
				}
				if isSaveProjectLookup(q) {
					scans++
				}
			})
			req := DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, InstalledCopy: true}
			req.PrepareEditorSave = func(_ context.Context, _ domain.Bootstrap, epoch string) error {
				attempts++
				if epoch != "" {
					copies++
				}
				if mode == "callback" {
					peer()
				}
				return nil
			}
			if mode != "before row" && mode != "callback" {
				defer SetResidentWriteBeforeCommitForTesting(peer)()
			}
			out := &residentWriteOutcome{}
			var saved string
			handled, err := f.view.writeResidentDocument(ctx, f.ws, "document.updated", nil, &documentUpdateImageProfile{request: req}, func(data *domain.Bootstrap) (string, error) {
				if mode == "callback" && attempts == 1 {
					return "", errors.New("decide again")
				}
				doc := &data.Documents[0]
				saved = doc.ID
				doc.Title = "Edited"
				if mode == "rename" || mode == "before row" {
					doc.Title = data.Projects[0].Name
				}
				if mode == "unlink" && slices.ContainsFunc(data.Projects[0].Resources, func(r domain.ProjectResource) bool { return r.ID == id }) {
					doc.Title = "Linked"
				}
				return ref, nil
			}, false, out)
			wantAttempts, wantCopies, wantID, wantTitle := 2, 1, id, "Edited"
			switch mode {
			case "unrelated":
				wantAttempts = 1
				if scans != 1 {
					t.Errorf("reverse scans %d, want 1", scans)
				}
			case "before row":
				wantAttempts, wantCopies, wantTitle = 1, 0, "Peer"
			case "rename":
				wantTitle = "Peer"
			case "slug":
				wantID = "ci-doc-2"
			}
			if err != nil || !handled || !out.written || !changed || attempts != wantAttempts || copies != wantCopies || saved != wantID {
				t.Fatalf("handled %t written %t changed %t preparations %d copies %d saved %q: %v", handled, out.written, changed, attempts, copies, saved, err)
			}
			if doc := readFencedAttachment(t, f.scaleFixture, f.ws, wantID); doc.Title != wantTitle {
				t.Errorf("title %q, want %q", doc.Title, wantTitle)
			}
		})
	}
}

func TestDocumentSaveCallbackRefusal(t *testing.T) {
	f := newKeptIndexFixture(t)
	const ref = "ci-doc-2"
	ctx := WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(t.Context(), f.data.Viewer), ref), func(close func()) bool { t.Cleanup(close); return true })
	for _, refusal := range []error{ErrAuthForbidden, errors.New("missing document"), ErrInvalidValue} {
		var sources []bool
		req := DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, InstalledCopy: true}
		req.PrepareEditorSave = func(_ context.Context, _ domain.Bootstrap, epoch string) error {
			sources = append(sources, epoch != "")
			return nil
		}
		out := &residentWriteOutcome{}
		final := errors.New("SQL decision")
		handled, err := f.view.writeResidentDocument(ctx, f.ws, "document.updated", nil, &documentUpdateImageProfile{request: req}, func(*domain.Bootstrap) (string, error) {
			if sources[len(sources)-1] {
				return "", refusal
			}
			return "", final
		}, false, out)
		if !handled || out.written || !errors.Is(err, final) || !slices.Equal(sources, []bool{true, false}) {
			t.Errorf("%v: copy attempts %v, handled %t, written %t: %v", refusal, sources, handled, out.written, err)
		}
	}
}

// Current slugs take precedence over earlier aliases in collection order.
func TestDocumentSaveSlugBytes(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	entries := []struct{ id, slug string }{
		{"ci-doc-0", "Spec-a"},
		{"ci-doc-1", "spec-a "},
		{"ci-doc-2", "spec-a"},
		{"ci-doc-3", "null"},
	}
	tx := projectFixtureTx(t, f)
	for i, entry := range entries {
		doc := readFencedAttachment(t, f, ws, entry.id)
		doc.SlugID = entry.slug
		if i == 0 {
			doc.PreviousSlugIDs = []string{"spec-a", "prior"}
		}
		journalScalePut(t, tx, ws, "documents", doc.ID, doc)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	for _, entry := range entries {
		if err := view.RegisterDocumentBodyGeneration(ctx, ws, entry.id, entry.id, nil); err != nil {
			t.Fatal(err)
		}
	}
	source, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	field, _, _ := metadataLogicalField("documents")
	index, err := buildDocumentPointIndex(ctx, source.fields[field], nil, nil)
	if err != nil || index == nil {
		t.Fatal("document index", err)
	}
	reader, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	check := func(ref, want string) {
		t.Helper()
		var copied string
		if best, _ := index.resolve(ref); best >= 0 {
			copied = index.rows[best].id
		}
		got, err := view.documentSaveTarget(ctx, reader, ws, ref)
		if err != nil || got != want || copied != want {
			t.Errorf("ref %q: copy %q, SQL %q, want %q: %v", ref, copied, got, want, err)
		}
		generation, err := view.DocumentBodyGenerationForRef(ctx, ws, ref)
		if err != nil || generation.RecordID != want {
			t.Errorf("ref %q: joined document %q, want %q: %v", ref, generation.RecordID, want, err)
		}
	}
	for _, entry := range entries {
		check(entry.slug, entry.id)
	}
	check("prior", "ci-doc-0")
	check("PRIOR", "")
	check("SPEC-A", "")
	check("spec-a  ", "")
	check("\xff", "")
}

func TestDocumentSaveInstalledCommitBudget(t *testing.T) {
	f := newKeptIndexFixture(t)
	const ref = "ci-doc-2"
	ctx := WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(t.Context(), f.data.Viewer), ref), func(close func()) bool { t.Cleanup(close); return true })
	var sources []bool
	request := DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, InstalledCopy: true}
	request.PrepareEditorSave = func(_ context.Context, _ domain.Bootstrap, epoch string) error {
		sources = append(sources, epoch != "")
		return nil
	}
	var refused bool
	f.view.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if mutationAggregateID(tx.context()) == ref && !refused && len(sources) == 1 {
			refused = true
			tx.writeErr = ErrMetadataWorkBudget
		}
	}})
	defer f.view.db.commitHooks.Store(nil)
	out := &residentWriteOutcome{}
	handled, err := f.view.writeResidentDocument(ctx, f.ws, "document.updated", nil, &documentUpdateImageProfile{request: request}, func(data *domain.Bootstrap) (string, error) {
		data.Documents[0].Title = "Saved with SQL"
		return ref, nil
	}, false, out)
	if err != nil || !handled || !refused || !out.written || !slices.Equal(sources, []bool{true, false}) {
		t.Fatalf("sources=%v refused=%t written=%t handled=%t err=%v", sources, refused, out.written, handled, err)
	}
	var n int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='document.updated'", f.data.Workspace.ID, ref).Scan(&n); err != nil || n != 1 {
		t.Fatalf("events=%d err=%v", n, err)
	}
}

func TestDocumentSaveExhaustedContention(t *testing.T) {
	f := newKeptIndexFixture(t)
	const ref = "ci-doc-2"
	ctx := WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(t.Context(), f.data.Viewer), ref), func(close func()) bool { t.Cleanup(close); return true })
	attempts := 0
	request := DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}
	request.PrepareEditorSave = func(context.Context, domain.Bootstrap, string) error { attempts++; return ErrConcurrentWrite }
	out := &residentWriteOutcome{}
	handled, err := f.view.writeResidentDocument(ctx, f.ws, "document.updated", nil, &documentUpdateImageProfile{request: request}, func(*domain.Bootstrap) (string, error) { t.Fatal("unexpected edit"); return "", nil }, false, out)
	if !handled || attempts < 2 || out.written || !errors.Is(err, ErrDatabaseWriteBusy) {
		t.Fatalf("after %d attempts, handled=%t written=%t error=%v", attempts, handled, out.written, err)
	}
}
