package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// keptIndexFixture has documents linked to projects that are not the first
// rows of their collections, and one large project that no save changes.
type keptIndexFixture struct {
	scaleFixture
	ws    string
	view  *SQLiteStore
	saves int
}

func newKeptIndexFixture(t *testing.T) *keptIndexFixture {
	t.Helper()
	return seedKeptIndexFixture(t, journalScaleDatabase(t))
}

func seedKeptIndexFixture(t *testing.T, seed scaleFixture) *keptIndexFixture {
	t.Helper()
	f, _, ws := coldIncrementalSeed(t, seed)
	ctx := t.Context()
	const first, second, large = "ci-project-04", summaryProjectID, "ci-project-08"
	links := map[string][]string{"ci-doc-1": {first}, "ci-doc-3": {first, second}, "ci-doc-2": nil}
	projects := map[string]domain.Project{}
	for _, id := range []string{first, second, large} {
		projects[id] = documentPointStoredProject(t, f, id)
	}
	p := projects[large]
	p.Description = strings.Repeat("A long description. ", 10_000)
	projects[large] = p
	tx := projectFixtureTx(t, f)
	defer tx.Rollback()
	for _, ref := range []string{"ci-doc-1", "ci-doc-2", "ci-doc-3"} {
		var raw []byte
		if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", ws, ref).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var doc domain.Document
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		doc.ProjectIDs = links[ref]
		for _, id := range links[ref] {
			p := projects[id]
			p.Resources = append(p.Resources, domain.ProjectResource{ID: ref, ProjectID: id, Type: "document", Title: doc.Title, URL: "/document/" + ref, PinnedTeamIDs: []string{}, CreatedAt: doc.CreatedAt},
				domain.ProjectResource{ID: "link-" + id + ref, ProjectID: id, Type: "link", Title: "other", URL: "https://example.test/" + ref, PinnedTeamIDs: []string{}, CreatedAt: doc.CreatedAt})
			projects[id] = p
		}
		journalScalePut(t, tx, ws, "documents", ref, doc)
	}
	for _, id := range []string{first, second, large} {
		journalScalePut(t, tx, ws, "projects", id, projects[id])
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return &keptIndexFixture{scaleFixture: f, ws: ws, view: coldIncrementalReloadedView(t, f, ws)}
}

// save renames a document in the editor. The title grows, so later rows move.
func (f *keptIndexFixture) save(t *testing.T, ctx context.Context, store *SQLiteStore, ref string, slug bool) {
	t.Helper()
	f.saves++
	if err := f.trySave(t, ctx, store, ref, f.saves, slug, nil, nil); err != nil {
		t.Fatalf("save %d of %s: %v", f.saves, ref, err)
	}
}

// trySave also runs outside the test's goroutine. edit can change more than
// the title, in the projects the save names.
func (f *keptIndexFixture) trySave(t *testing.T, ctx context.Context, store *SQLiteStore, ref string, number int, slug bool, projects []string, edit func(*domain.Bootstrap)) error {
	title := "a longer title number " + strconv.Itoa(number*number*1000)
	write := WithMetadataOutputOwner(withMutationAggregateID(ContextWithActor(ctx, f.data.Viewer), ref), func(close func()) bool { t.Cleanup(close); return true })
	out := &residentWriteOutcome{}
	handled, err := store.writeResidentDocument(write, f.ws, "document.updated", nil, &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true, ProjectIDs: projects}}, func(data *domain.Bootstrap) (string, error) {
		doc := &data.Documents[0]
		doc.Title = title
		if slug {
			doc.PreviousSlugIDs, doc.SlugID = append(doc.PreviousSlugIDs, doc.SlugID), "slug-"+strconv.Itoa(number)
		}
		for i := range data.Projects {
			for j := range data.Projects[i].Resources {
				if data.Projects[i].Resources[j].ID == ref {
					data.Projects[i].Resources[j].Title = title
				}
			}
		}
		if edit != nil {
			edit(data)
		}
		return ref, nil
	}, false, out)
	if err == nil && (!handled || !out.written) {
		err = fmt.Errorf("handled %t written %t", handled, out.written)
	}
	return err
}

// check compares the installed indexes, row by row and lookup by lookup,
// with ones built from the same generation without any earlier index.
func (f *keptIndexFixture) check(t *testing.T, step string, wantProjects, wantDocuments bool) {
	t.Helper()
	ctx := t.Context()
	source, err := f.view.retainMetadataLogicalSource(ctx, f.ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	field, _, _ := metadataLogicalField("projects")
	projects := source.fields[field]
	field, _, _ = metadataLogicalField("documents")
	documents := source.fields[field]
	projects.window, documents.window = nil, nil
	keptProjects, keptDocuments := projects.documentProjectIndex(), documents.documentPointIndex()
	if (keptProjects != nil) != wantProjects || (keptDocuments != nil) != wantDocuments {
		t.Fatalf("%s: project index %t, document index %t", step, keptProjects != nil, keptDocuments != nil)
	}
	if keptProjects != nil {
		swap := func(index *documentProjectIndex) {
			projects.source.memoMu.Lock()
			projects.source.documentProjects = index
			projects.source.memoMu.Unlock()
		}
		swap(nil)
		fresh, err := buildDocumentProjectIndex(ctx, source, nil, nil, false)
		if err != nil || fresh == nil || fresh == keptProjects {
			t.Fatalf("%s: no fresh project index: %v", step, err)
		}
		swap(keptProjects)
		documentProjectIndexBytes.Add(-fresh.bytes)
		if len(fresh.rows) != len(keptProjects.rows) || fresh.present != keptProjects.present || fresh.recordIDs != keptProjects.recordIDs || fresh.nextPosition != keptProjects.nextPosition {
			t.Fatalf("%s: project index %d rows, want %d", step, len(keptProjects.rows), len(fresh.rows))
		}
		for i, a := range fresh.rows {
			b := keptProjects.rows[i]
			if a.node.source != b.node.source || a.node.offset != b.node.offset || a.node.size != b.node.size || a.node.typ != b.node.typ || a.id != b.id || a.name != b.name || a.slug != b.slug || !slices.Equal(a.previous, b.previous) || !slices.Equal(a.resources, b.resources) || a.position != b.position || b.noDisplay && !a.noDisplay {
				t.Errorf("%s: project %d\nfresh %s %q %q at %d\nkept  %s %q %q at %d", step, i, a.id, a.name, a.resources, a.node.offset, b.id, b.name, b.resources, b.node.offset)
			}
		}
		if !reflect.DeepEqual(fresh.projects, keptProjects.projects) || !reflect.DeepEqual(fresh.slugs, keptProjects.slugs) || !reflect.DeepEqual(fresh.resources, keptProjects.resources) {
			t.Errorf("%s: project lookups differ", step)
		}
	}
	if keptDocuments != nil {
		swap := func(index *documentPointIndex) {
			documents.source.memoMu.Lock()
			documents.source.documentPoints = index
			documents.source.memoMu.Unlock()
		}
		swap(nil)
		fresh, err := buildDocumentPointIndex(ctx, documents, nil, nil)
		if err != nil || fresh == nil || fresh == keptDocuments {
			t.Fatalf("%s: no fresh document index: %v", step, err)
		}
		swap(keptDocuments)
		documentPointIndexBytes.Add(-fresh.bytes)
		if len(fresh.rows) != len(keptDocuments.rows) || fresh.present != keptDocuments.present {
			t.Fatalf("%s: document index %d rows, want %d", step, len(keptDocuments.rows), len(fresh.rows))
		}
		for i, a := range fresh.rows {
			b := keptDocuments.rows[i]
			if a.node.source != b.node.source || a.node.offset != b.node.offset || a.node.size != b.node.size || a.id != b.id || a.slug != b.slug || !slices.Equal(a.previousSlugs, b.previousSlugs) {
				t.Errorf("%s: document %d\nfresh %s %s %q at %d\nkept  %s %s %q at %d", step, i, a.id, a.slug, a.previousSlugs, a.node.offset, b.id, b.slug, b.previousSlugs, b.node.offset)
			}
		}
		if !reflect.DeepEqual(fresh.byID, keptDocuments.byID) || !reflect.DeepEqual(fresh.current, keptDocuments.current) || !reflect.DeepEqual(fresh.aliases, keptDocuments.aliases) {
			t.Errorf("%s: document lookups differ", step)
		}
	}
}

// severalLinks is how a save finds two linked projects after another save.
// SQLite needs the order of the records from a full reload and scans.
func (f *keptIndexFixture) severalLinks() string {
	if f.view.dialect == "sqlite" {
		return "incomplete"
	}
	return "hit"
}

func TestDocumentSaveKeepsIndexes(t *testing.T) {
	f := newKeptIndexFixture(t)
	ctx := t.Context()
	f.check(t, "after the reload", true, true)
	for i, ref := range []string{"ci-doc-1", "ci-doc-3", "ci-doc-2", "ci-doc-3", "ci-doc-1", "ci-doc-1"} {
		f.save(t, ctx, f.view, ref, i%2 == 1)
		f.check(t, "save "+strconv.Itoa(i+1)+" of "+ref, true, true)
	}
	if err := editSummary(summaryEditContext(ctx, f.data.Viewer), f.view, f.ws, "a new and longer summary", nil); err != nil {
		t.Fatal(err)
	}
	f.check(t, "project write", true, true)
	f.save(t, ctx, f.view, "ci-doc-3", true)
	f.check(t, "save after the project write", true, true)
	got := checkSaveProjectIndex(t, f.view, f.ws, domain.Document{ID: "ci-doc-3"}, f.severalLinks())
	if !slices.Equal(got, []string{"ci-project-04", summaryProjectID}) {
		t.Fatalf("linked projects %q", got)
	}
	if got := checkSaveProjectIndex(t, f.view, f.ws, domain.Document{ID: "ci-doc-1"}, "hit"); !slices.Equal(got, []string{"ci-project-04"}) {
		t.Fatalf("linked project %q", got)
	}
	// A new document moves the others and a deleted one leaves a gap. The
	// next save has to read the document headers once, then keeps them.
	at := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	projectLinkWrite(t, projectLinkCreate(f.view, f.ws, "created-between-saves", nil, at))
	f.save(t, ctx, f.view, "ci-doc-1", false)
	f.check(t, "save after a new document", true, true)
	projectLinkWrite(t, projectLinkDelete(f.view, f.ws, "created-between-saves", at))
	f.save(t, ctx, f.view, "ci-doc-1", true)
	f.check(t, "save after a deleted document", true, true)
}

// A document with two linked projects, saved again after another save. MySQL
// and PostgreSQL answer from the kept index. SQLite falls back to the scan
// and finds the same projects.
func TestDocumentSaveSeveralProjectsAfterSave(t *testing.T) {
	f := newKeptIndexFixture(t)
	want := map[string]string{"mysql": "hit", "postgres": "hit", "sqlite": "incomplete"}[f.view.dialect]
	if want == "" || want != f.severalLinks() {
		t.Fatalf("no expectation for %s", f.view.dialect)
	}
	for _, ref := range []string{"ci-doc-2", "ci-doc-3"} {
		f.save(t, t.Context(), f.view, ref, false)
		got := checkSaveProjectIndex(t, f.view, f.ws, domain.Document{ID: "ci-doc-3"}, want)
		if !slices.Equal(got, []string{"ci-project-04", summaryProjectID}) {
			t.Fatalf("after the save of %s: linked projects %q", ref, got)
		}
	}
}

// Another server links the document to a project no local index has under it.
func TestDocumentSaveIndexesAfterPeerWrite(t *testing.T) {
	f := newKeptIndexFixture(t)
	ctx := t.Context()
	peer := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	f.save(t, ctx, f.view, "ci-doc-2", false)
	if err := peer.RefreshInstalledMetadataSource(ctx, f.ws); err != nil {
		t.Fatal(err)
	}
	tx := projectFixtureTx(t, f.scaleFixture)
	defer tx.Rollback()
	p := documentPointStoredProject(t, f.scaleFixture, "ci-project-10")
	p.Resources = append(p.Resources, domain.ProjectResource{ID: "ci-doc-2", ProjectID: p.ID, Type: "document", Title: "Doc 2", PinnedTeamIDs: []string{}})
	journalScalePut(t, tx, f.ws, "projects", p.ID, p)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	doc := domain.Document{ID: "ci-doc-2"}
	if got := checkSaveProjectIndex(t, f.view, f.ws, doc, "other-revision"); !slices.Equal(got, []string{p.ID}) {
		t.Fatalf("before the refresh: %q", got)
	}
	if err := f.view.RefreshInstalledMetadataSource(ctx, f.ws); err != nil {
		t.Fatal(err)
	}
	f.check(t, "refresh", true, true)
	for i := range 2 {
		f.save(t, ctx, f.view, "ci-doc-2", i == 1)
		f.check(t, "save after the refresh", true, true)
		if got := checkSaveProjectIndex(t, f.view, f.ws, doc, "hit"); !slices.Equal(got, []string{p.ID}) {
			t.Fatalf("after the refresh: %q", got)
		}
	}
	f.save(t, ctx, peer, "ci-doc-1", true)
	if err := f.view.RefreshInstalledMetadataSource(ctx, f.ws); err != nil {
		t.Fatal(err)
	}
	f.save(t, ctx, f.view, "ci-doc-1", false)
	f.check(t, "save after the peer's save of the same document", true, true)
}

// The request ends right after its commit: the acknowledged row is stored,
// the installed generation is not replaced and must not answer for it.
func TestDocumentSaveIndexesWhenRequestEndsAfterCommit(t *testing.T) {
	f := newKeptIndexFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	old := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[f.ws] != nil {
			cancel()
		}
	}})
	f.save(t, ctx, f.view, "ci-doc-3", true)
	f.db.commitHooks.Store(old)
	if ctx.Err() == nil {
		t.Fatal("the request did not end")
	}
	checkSaveProjectIndex(t, f.view, f.ws, domain.Document{ID: "ci-doc-3"}, "other-revision")
	if err := f.view.RefreshInstalledMetadataSource(t.Context(), f.ws); err != nil {
		t.Fatal(err)
	}
	f.save(t, t.Context(), f.view, "ci-doc-3", false)
	f.check(t, "save after the refresh", true, true)
	checkSaveProjectIndex(t, f.view, f.ws, domain.Document{ID: "ci-doc-3"}, f.severalLinks())
}

// Saves that add and remove a project link one after the other: every kept
// index has the new link at once and loses the old one.
func TestDocumentSaveKeepsIndexesAcrossLinkChanges(t *testing.T) {
	f := newKeptIndexFixture(t)
	const doc, first, second = "ci-doc-2", "ci-project-04", "ci-project-10"
	link := func(ids ...string) {
		t.Helper()
		f.saves++
		err := f.trySave(t, t.Context(), f.view, doc, f.saves, false, []string{first, second}, func(data *domain.Bootstrap) {
			data.Documents[0].ProjectIDs = ids
			for i := range data.Projects {
				p := &data.Projects[i]
				p.Resources = slices.DeleteFunc(slices.Clone(p.Resources), func(r domain.ProjectResource) bool { return r.ID == doc })
				if slices.Contains(ids, p.ID) {
					p.Resources = append(p.Resources, domain.ProjectResource{ID: doc, ProjectID: p.ID, Type: "document", Title: data.Documents[0].Title, PinnedTeamIDs: []string{}, CreatedAt: data.Documents[0].CreatedAt})
				}
			}
		})
		if err != nil {
			t.Fatalf("link %q: %v", ids, err)
		}
	}
	for i, ids := range [][]string{{first}, {first, second}, {second}, nil, {second}, {first}} {
		link(ids...)
		step := fmt.Sprintf("change %d, links %q", i+1, ids)
		f.check(t, step, true, true)
		reason := "hit"
		if len(ids) > 1 {
			reason = f.severalLinks()
		}
		if got := checkSaveProjectIndex(t, f.view, f.ws, domain.Document{ID: doc}, reason); !slices.Equal(got, ids) {
			t.Fatalf("%s: the save finds %q", step, got)
		}
		// A title edit of another document hands the same links on.
		f.save(t, t.Context(), f.view, "ci-doc-1", false)
		f.check(t, step+", then another document", true, true)
		if got := checkSaveProjectIndex(t, f.view, f.ws, domain.Document{ID: doc}, reason); !slices.Equal(got, ids) {
			t.Fatalf("%s, then another document: the save finds %q", step, got)
		}
	}
}

// Two saves race for the installation. Whichever copy is installed, its kept
// indexes are the ones of a fresh build, and it only answers for its revision.
func TestDocumentSaveKeepsIndexesWhenSavesRace(t *testing.T) {
	f := newKeptIndexFixture(t)
	refs := []string{"ci-doc-1", "ci-doc-2"}
	for round := range 12 {
		var hooks *commitHooks
		if round%2 == 1 {
			// Both commits are stored before either copy is installed.
			var arrived atomic.Int32
			both := make(chan struct{})
			hooks = &commitHooks{afterCommit: func(tx *sqlTx) {
				if tx.metadataCommitStamps[f.ws] == nil {
					return
				}
				if arrived.Add(1) == 2 {
					close(both)
				}
				select {
				case <-both:
				case <-time.After(5 * time.Second):
				}
			}}
		}
		old := f.db.commitHooks.Swap(hooks)
		errs := make([]error, len(refs))
		var saves sync.WaitGroup
		for i, ref := range refs {
			f.saves++
			number := f.saves
			saves.Go(func() { errs[i] = f.trySave(t, t.Context(), f.view, ref, number, false, nil, nil) })
		}
		saves.Wait()
		f.db.commitHooks.Store(old)
		if err := errors.Join(errs...); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		live, err := readMetadataStamp(t.Context(), f.db, f.ws)
		if err != nil {
			t.Fatal(err)
		}
		source, err := f.view.retainMetadataLogicalSource(t.Context(), f.ws)
		if err != nil {
			t.Fatal(err)
		}
		stamp, behind := source.Stamp(), source.behind.Load()
		source.Release()
		reason := "hit"
		if behind {
			reason = "behind"
		} else if stamp != live {
			reason = "other-revision"
		}
		t.Logf("round %d: %s", round, reason)
		f.check(t, "race "+strconv.Itoa(round), true, true)
		for ref, want := range map[string][]string{"ci-doc-1": {"ci-project-04"}, "ci-doc-2": {}} {
			if got := checkSaveProjectIndex(t, f.view, f.ws, domain.Document{ID: ref}, reason); !slices.Equal(got, want) {
				t.Fatalf("round %d %s: %q", round, ref, got)
			}
		}
		if err := f.view.RefreshInstalledMetadataSource(t.Context(), f.ws); err != nil {
			t.Fatal(err)
		}
		f.save(t, t.Context(), f.view, "ci-doc-3", false)
		f.check(t, "save after the race "+strconv.Itoa(round), true, true)
	}
}

// The database stores the save, but its answer to COMMIT is lost. The client
// gets an error and the old copy stays. It must not answer for the next save.
func TestDocumentSaveIndexesAfterUnknownCommitOutcome(t *testing.T) {
	f := newKeptIndexFixture(t)
	const doc, linked = "ci-doc-2", "ci-project-10"
	f.view.SetSaveCatchUpSink(func(string) { t.Error("unknown save outcome started a worker") }, nil)
	hooks := &commitHooks{beforeCommit: func(tx *sqlTx) {
		capture := tx.metadataCommitStamps[f.ws]
		if capture == nil {
			return
		}
		f.db.commitHooks.Store(nil)
		tx.ctx = &saveCommitWindow{Context: tx.ctx, capture: capture, run: func() {
			if err := tx.Tx.Commit(); err != nil {
				t.Errorf("the row was not stored: %v", err)
			}
		}}
	}}
	old := f.db.commitHooks.Swap(hooks)
	f.saves++
	err := f.trySave(t, t.Context(), f.view, doc, f.saves, false, []string{linked}, func(data *domain.Bootstrap) {
		data.Documents[0].ProjectIDs = []string{linked}
		p := &data.Projects[0]
		p.Resources = append(slices.Clone(p.Resources), domain.ProjectResource{ID: doc, ProjectID: p.ID, Type: "document", Title: data.Documents[0].Title, PinnedTeamIDs: []string{}, CreatedAt: data.Documents[0].CreatedAt})
	})
	f.db.commitHooks.Store(old)
	if err == nil {
		t.Fatal("the lost answer was reported as a success")
	}
	if !f.view.WorkspaceUnpublished(f.ws) {
		t.Fatal("missing passive save mark")
	}
	f.view.SetSaveCatchUpSink(nil, nil)
	if got := checkSaveProjectIndex(t, f.view, f.ws, domain.Document{ID: doc}, "other-revision"); !slices.Equal(got, []string{linked}) {
		t.Fatalf("the next save finds %q", got)
	}
	f.save(t, t.Context(), f.view, doc, false)
	f.check(t, "save after the unknown outcome", true, true)
	if got := documentPointStoredProject(t, f.scaleFixture, linked).Resources; !slices.ContainsFunc(got, func(r domain.ProjectResource) bool {
		return r.ID == doc && r.Title == "a longer title number "+strconv.Itoa(f.saves*f.saves*1000)
	}) {
		t.Fatalf("the next save missed the stored link: %+v", got)
	}
	if err := f.view.RefreshInstalledMetadataSource(t.Context(), f.ws); err != nil {
		t.Fatal(err)
	}
	f.save(t, t.Context(), f.view, doc, false)
	f.check(t, "save after the refresh", true, true)
	if got := checkSaveProjectIndex(t, f.view, f.ws, domain.Document{ID: doc}, "hit"); !slices.Equal(got, []string{linked}) {
		t.Fatalf("after the refresh: %q", got)
	}
}

// No room for another index: the save is stored and installed all the same,
// and the next one searches the projects in SQL.
func TestDocumentSaveWithoutRoomForIndexes(t *testing.T) {
	f := newKeptIndexFixture(t)
	projects := documentProjectIndexLimit - documentProjectIndexBytes.Load()
	documents := documentPointIndexLimit - documentPointIndexBytes.Load()
	documentProjectIndexBytes.Add(projects)
	documentPointIndexBytes.Add(documents)
	f.save(t, t.Context(), f.view, "ci-doc-3", true)
	documentProjectIndexBytes.Add(-projects)
	documentPointIndexBytes.Add(-documents)
	f.check(t, "save without room", false, false)
	checkSaveProjectIndex(t, f.view, f.ws, domain.Document{ID: "ci-doc-3"}, "no-index")
	f.save(t, t.Context(), f.view, "ci-doc-3", false)
	f.check(t, "save with room again", true, true)
}

// Older generations stay alive for the rows they lend, without their indexes.
func TestDocumentSavesReleaseOldIndexes(t *testing.T) {
	f := newKeptIndexFixture(t)
	refs := []string{"ci-doc-1", "ci-doc-2", "ci-doc-3"}
	f.save(t, t.Context(), f.view, refs[0], false)
	projects, documents := documentProjectIndexBytes.Load(), documentPointIndexBytes.Load()
	borrowed := metadataLogicalBorrowedBytes.Load()
	for i := range 60 {
		f.save(t, t.Context(), f.view, refs[i%len(refs)], false)
	}
	if metadataLogicalBorrowedBytes.Load() == borrowed {
		t.Fatal("the saves borrowed nothing from older generations")
	}
	f.check(t, "after 60 saves", true, true)
	if p, d := documentProjectIndexBytes.Load(), documentPointIndexBytes.Load(); 2*p > 3*projects || 2*d > 3*documents {
		t.Fatalf("indexes use %d and %d bytes after 60 saves, %d and %d after the first", p, d, projects, documents)
	}
}
