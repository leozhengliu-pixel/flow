package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func isSaveProjectLookup(q string) bool {
	return (strings.HasPrefix(q, "WITH candidates AS MATERIALIZED") && strings.Contains(q, "flow_project_resource_keys_v1")) || q == postgresProjectScan || strings.Contains(q, "SELECT p.record_key FROM workspace_metadata_records p")
}

// Compare with the original predicate in the very same read transaction.
// Count only the preparation, excluding the independent reference read.
func checkSaveProjectIndex(t *testing.T, view *SQLiteStore, ws string, doc domain.Document, reason string) []string {
	t.Helper()
	return checkSaveProjectSnapshot(t, view, ws, doc, reason, func(*metadataLogicalSource) {})
}

// As in a save, the copy is taken before the snapshot's first read.
func saveLinksEdit(view *SQLiteStore, ws string, doc domain.Document, stamp copyStamp) *residentDocumentEdit {
	return &residentDocumentEdit{
		store: view, workspace: ws, owner: &ResourceRead{store: view},
		profile:   &documentUpdateImageProfile{},
		base:      &documentPointBase{selectedID: doc.ID, documents: []documentPointRecord[domain.Document]{{value: doc}}},
		saveFence: &documentSaveFence{stamp: stamp, versions: make(map[RecordKey]int64)},
	}
}

func checkSaveProjectSnapshot(t *testing.T, view *SQLiteStore, ws string, doc domain.Document, reason string, opened func(*metadataLogicalSource)) []string {
	t.Helper()
	ctx := t.Context()
	source, sourceErr := view.retainMetadataLogicalSource(ctx, ws)
	if sourceErr == nil {
		defer source.Release()
	}
	tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stamp, err := readMetadataStamp(ctx, tx, ws)
	if err != nil {
		t.Fatal(err)
	}
	opened(source)
	edit := saveLinksEdit(view, ws, doc, stamp)
	defer edit.owner.Close()
	want, err := edit.reverseProjects(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	scans, statements := 0, 0
	observed := WithSQLStatementObserver(ctx, func(q string) {
		statements++
		if reason != "hit" && reason != "incomplete" && strings.Contains(q, "record_journal") {
			t.Errorf("journal probe on a known %s miss", reason)
		}
		if isSaveProjectLookup(q) {
			scans++
		}
	})
	// The index can name a project that has no record under this key.
	missing := 0
	if reason == "missing record" {
		reason, missing = "incomplete", 1
	}
	key := "project-index." + reason
	before := ResidentWriteStatsForTesting()[key]
	if err := edit.readSaveLinks(observed, tx, source, sourceErr); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(want, edit.saveFence.reverse) {
		t.Fatalf("%s %s: scan=%q prepared=%q", doc.ID, reason, want, edit.saveFence.reverse)
	}
	expected := 1
	if reason == "hit" {
		expected = 0
	}
	ids := append(slices.Clone(want), doc.ProjectIDs...)
	slices.Sort(ids)
	if scans != expected || statements != 1+missing+expected+len(slices.Compact(ids)) || ResidentWriteStatsForTesting()[key] != before+1 {
		t.Fatalf("%s %s: scans=%d statements=%d counter delta=%d, projects=%q", doc.ID, reason, scans, statements, ResidentWriteStatsForTesting()[key]-before, want)
	}
	return want
}

func TestDocumentSaveProjectIndex(t *testing.T) {
	f, peer, ws := coldIncrementalFixture(t)
	doc := domain.Document{ID: "ci-doc-0"}
	tx := projectFixtureTx(t, f)
	for i, links := range [][]string{{doc.ID, doc.ID}, {doc.ID}, {"CI-doc-0", doc.ID + " "}, {"42"}} {
		id := fmt.Sprintf("ci-project-%02d", i)
		p := domain.Project{ID: id, Name: id}
		for _, link := range links {
			p.Resources = append(p.Resources, domain.ProjectResource{ID: link, ProjectID: id})
		}
		journalScalePut(t, tx, ws, "projects", id, p)
	}
	journalScalePut(t, tx, ws, "projects", "ci-project-04", json.RawMessage(`{"id":"ci-project-04","resources":[{"id":null}]}`))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	doc.ProjectIDs = []string{"ci-project-00"}
	if got := checkSaveProjectIndex(t, view, ws, doc, "hit"); !slices.Equal(got, []string{"ci-project-00", "ci-project-01"}) {
		t.Fatalf("links %q", got)
	}
	checkSaveProjectIndex(t, view, ws, domain.Document{ID: "ci-doc-1"}, "hit")
	checkSaveProjectIndex(t, view, ws, domain.Document{ID: "42"}, "hit")
	checkSaveProjectIndex(t, peer, ws, doc, "other-revision")
	source, err := view.retainMetadataLogicalSource(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	source.behind.Store(true)
	checkSaveProjectIndex(t, view, ws, doc, "behind")
	source.behind.Store(false)
	// The copy can fall behind after the snapshot was opened.
	checkSaveProjectSnapshot(t, view, ws, doc, "behind", func(taken *metadataLogicalSource) { taken.behind.Store(true) })
	source.behind.Store(false)
	source.mu.Lock()
	refs := source.refs
	source.refs = 0
	source.mu.Unlock()
	checkSaveProjectIndex(t, view, ws, doc, "refused")
	source.mu.Lock()
	source.refs = refs
	source.mu.Unlock()
	revision := source.stamp.revision
	source.stamp.revision = -1
	checkSaveProjectIndex(t, view, ws, doc, "other-revision")
	source.stamp.revision = revision
	field, _, _ := metadataLogicalField("projects")
	storage := source.fields[field].source
	index := storage.documentProjects
	if index == nil {
		t.Fatal("fixture missing index")
	}
	index.recordIDs = false
	checkSaveProjectIndex(t, view, ws, doc, "incomplete")
	index.recordIDs = true
	storage.documentProjects = nil
	defer func() { storage.documentProjects = index }()
	checkSaveProjectIndex(t, view, ws, doc, "no-index")
	if storage.documentProjects != nil {
		t.Fatal("lookup built an index")
	}
	view.writeMu.Lock()
	view.dropResidentWorkspace(ws)
	view.writeMu.Unlock()
	checkSaveProjectIndex(t, view, ws, doc, "no-source")
	// A number cannot be decoded as a ProjectResource.ID. The fallback must
	// keep the string link and ignore the numeric value.
	tx = projectFixtureTx(t, f)
	journalScalePut(t, tx, ws, "projects", "ci-project-04", json.RawMessage(`{"id":"ci-project-04","resources":[{"id":42}]}`))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := checkSaveProjectIndex(t, view, ws, domain.Document{ID: "42"}, "no-source"); !slices.Equal(got, []string{"ci-project-03"}) {
		t.Fatalf("numeric resource matched %q", got)
	}
}

// An index with fewer projects than SQL has at the same revision must not
// answer: here it lacks the only project that links the document.
func TestDocumentSaveProjectIndexPartial(t *testing.T) {
	f := newKeptIndexFixture(t)
	doc := domain.Document{ID: "ci-doc-1"}
	want := []string{"ci-project-04"}
	if got := checkSaveProjectIndex(t, f.view, f.ws, doc, "hit"); !slices.Equal(got, want) {
		t.Fatalf("linked project %q", got)
	}
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	checkDocumentSaveSource(t, ctx, f.view, f.ws, doc.ID, true)
	source, err := f.view.retainMetadataLogicalSource(t.Context(), f.ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	field, _, _ := metadataLogicalField("projects")
	storage := source.fields[field].source
	whole := storage.documentProjects
	partial := &documentProjectIndex{frame: whole.frame, present: whole.present, recordIDs: whole.recordIDs, projects: map[string][]int{}, slugs: map[string][]int{}, resources: map[string][]int{}, nextPosition: whole.nextPosition}
	for _, row := range whole.rows {
		if row.id == want[0] {
			continue
		}
		partial.projects[row.id] = []int{len(partial.rows)}
		for _, resource := range row.resources {
			partial.resources[resource] = append(partial.resources[resource], len(partial.rows))
		}
		partial.rows = append(partial.rows, row)
	}
	if len(partial.rows) != len(whole.rows)-1 {
		t.Fatal("the index still has the project")
	}
	storage.documentProjects = partial
	defer func() { storage.documentProjects = whole }()
	checkDocumentSaveSource(t, ctx, f.view, f.ws, doc.ID, false)
	if got := checkSaveProjectIndex(t, f.view, f.ws, doc, "incomplete"); !slices.Equal(got, want) {
		t.Fatalf("a partial index answered: %q", got)
	}
}

// An imported project can have a record key that is not its ID. The index
// knows the ID and SQL the key, so the save must search and fail as before,
// not lose the link.
func TestDocumentSaveProjectIndexRecordKey(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	const doc = "ci-doc-0"
	tx := projectFixtureTx(t, f)
	journalScalePut(t, tx, ws, "projects", "ci-project-key", domain.Project{ID: "ci-project-own", Name: "Imported", Resources: []domain.ProjectResource{{ID: doc}}})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	source, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	read, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	stamp, err := readMetadataStamp(ctx, read, ws)
	if err != nil {
		t.Fatal(err)
	}
	edit := saveLinksEdit(view, ws, domain.Document{ID: doc}, stamp)
	defer edit.owner.Close()
	if ids, _, reason, err := edit.indexedSaveProjects(ctx, source, nil); err != nil || reason != "project-index.hit" || !slices.Equal(ids, []string{"ci-project-own"}) {
		t.Fatalf("the index must name the project by its ID: %q %s %v", ids, reason, err)
	}
	before := ResidentWriteStatsForTesting()
	err = edit.readSaveLinks(ctx, read, source, nil)
	after := ResidentWriteStatsForTesting()
	if !errors.Is(err, ErrRecordJournalCoverage) || !slices.Equal(edit.saveFence.reverse, []string{"ci-project-key"}) {
		t.Fatalf("linked records %q: %v", edit.saveFence.reverse, err)
	}
	if after["project-index.incomplete"] != before["project-index.incomplete"]+1 || after["project-index.hit"] != before["project-index.hit"] {
		t.Fatalf("lookups before %v after %v", before, after)
	}
}

// An index that names a project without a record leads to the search. Nothing
// that the index led to may stay: no reserved work, no version to lock.
func TestDocumentSaveProjectIndexForgotten(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	doc := domain.Document{ID: "ci-doc-0"}
	const linked, other, renamed = "ci-project-00", "ci-project-01", "ci-project-02"
	tx := projectFixtureTx(t, f)
	for id, resources := range map[string][]domain.ProjectResource{linked: {{ID: doc.ID}}, other: nil, renamed: nil} {
		journalScalePut(t, tx, ws, "projects", id, domain.Project{ID: id, Name: id, Resources: resources})
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	source, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	field, _, _ := metadataLogicalField("projects")
	index := source.fields[field].documentProjectIndex()
	if index == nil {
		t.Fatal("no index after the reload")
	}
	index.resources[doc.ID] = []int{index.projects[linked][0], index.projects[other][0], index.projects[renamed][0]}
	index.rows[index.projects[renamed][0]].id = "ci-project-none"
	if view.dialect == "sqlite" {
		// SQLite names several projects only with the records of the reload.
		records := source.fenceState.Load().records["projects"]
		records["ci-project-none"] = records[renamed]
		delete(records, renamed)
	}
	read, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	stamp, err := readMetadataStamp(ctx, read, ws)
	if err != nil {
		t.Fatal(err)
	}
	links := func(source *metadataLogicalSource, reason string) (*residentDocumentEdit, int) {
		t.Helper()
		edit := saveLinksEdit(view, ws, doc, stamp)
		t.Cleanup(edit.owner.Close)
		used, before := view.MetadataWorkUsedForTesting(), ResidentWriteStatsForTesting()
		if err := edit.readSaveLinks(ctx, read, source, nil); err != nil {
			t.Fatal(err)
		}
		after := ResidentWriteStatsForTesting()
		if after[reason] != before[reason]+1 || after["project-index.hit"] != before["project-index.hit"] {
			t.Fatalf("lookups before %v after %v", before, after)
		}
		return edit, view.MetadataWorkUsedForTesting() - used
	}
	want, searched := links(nil, "project-index.no-source")
	got, held := links(source, "project-index.incomplete")
	if !slices.Equal(got.saveFence.reverse, []string{linked}) || !reflect.DeepEqual(got.saveFence, want.saveFence) {
		t.Fatalf("after the search %+v, want %+v", got.saveFence, want.saveFence)
	}
	if !reflect.DeepEqual(got.base.projects, want.base.projects) || !reflect.DeepEqual(got.base.data.Projects, want.base.data.Projects) {
		t.Fatalf("projects %+v, want %+v", got.base.projects, want.base.projects)
	}
	if searched == 0 || held != searched {
		t.Fatalf("the save holds %d bytes of work, a plain search %d", held, searched)
	}
}

// A save takes its copy after BeginTx and before the first read. That is only
// right if the first read opens the snapshot, not BeginTx.
func TestDocumentSaveProjectIndexSnapshotStart(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	if view.dialect == "sqlite" && (view.db.snapshots == nil || !view.db.useSQLiteSnapshots) {
		t.Skip("one connection")
	}
	ctx := t.Context()
	read, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	commit := func(name string) copyStamp {
		t.Helper()
		tx := projectFixtureTx(t, f)
		journalScalePut(t, tx, ws, "projects", "ci-project-00", domain.Project{ID: "ci-project-00", Name: name})
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		stamp, err := readMetadataStamp(ctx, f.db, ws)
		if err != nil {
			t.Fatal(err)
		}
		return stamp
	}
	first := commit("before the first read")
	for _, step := range []string{"first read", "read after another commit"} {
		if got, err := readMetadataStamp(ctx, read, ws); err != nil || got != first {
			t.Fatalf("%s: %+v, want %+v: %v", step, got, first, err)
		}
		if second := commit(step); second == first {
			t.Fatal("the commit did not count")
		}
	}
}

func TestDocumentSaveProjectIndexOrderBudget(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "postgres" {
		t.Skip("PostgreSQL collation")
	}
	f, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	const doc = "ci-doc-0"
	keys := []string{"ci-project-00", "ci-project-01"}
	write := projectFixtureTx(t, f)
	for _, id := range keys {
		journalScalePut(t, write, ws, "projects", id, domain.Project{ID: id, Resources: []domain.ProjectResource{{ID: doc}}})
	}
	if err := write.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	source, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stamp, err := readMetadataStamp(ctx, tx, ws)
	if err != nil {
		t.Fatal(err)
	}
	// There is room for exactly one copy of the result, with no extra
	// allowance for PostgreSQL's sort input and output.
	owner := &ResourceRead{store: view, allowance: &resourceReadAllowance{owners: 1, available: uint64(2 * (32 + len(keys[0])))}}
	defer owner.Close()
	edit := residentDocumentEdit{store: view, workspace: ws, owner: owner, base: &documentPointBase{selectedID: doc}, saveFence: &documentSaveFence{stamp: stamp}}
	budget := view.metadataResidency.work
	defer func(limit int) { budget.limit = limit }(budget.limit)
	budget.limit = 1
	var scans int
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if isSaveProjectLookup(q) {
			scans++
		}
	})
	ids, indexed, err := edit.prepareReverseProjects(ctx, tx, source, nil)
	if err != nil || indexed || scans != 1 || !slices.Equal(ids, keys) || edit.saveFence.projects == 0 {
		t.Fatalf("order fallback ids=%q scans=%d err=%v", ids, scans, err)
	}
}

// chooseMetadataShards creates the first two shards of the revision. The
// result advances one of them for a transaction, in place of its own choice.
func chooseMetadataShards(t *testing.T, f scaleFixture, ws string) func(context.Context, *sqlTx, int) error {
	t.Helper()
	for shard := range 2 {
		if _, err := f.db.ExecContext(t.Context(), "INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,?,?,0) ON CONFLICT(workspace_key,kind,shard) DO NOTHING", ws, cacheKindMetadata, shard); err != nil {
			t.Fatal(err)
		}
	}
	return func(ctx context.Context, tx *sqlTx, shard int) error {
		key := cacheRevisionKey{ws, cacheKindMetadata}
		if !tx.cacheRevisions[key] {
			return errors.New("missing revision advance")
		}
		delete(tx.cacheRevisions, key)
		q := "UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind=? AND shard=?"
		_, err := tx.Tx.ExecContext(ctx, rewriteSQL(q, tx.dialect), ws, cacheKindMetadata, shard)
		return err
	}
}

// The final cancellation check in commitChecked follows the stamp read and
// precedes SQL commit. Only the committing goroutine may inspect the stamp.
type saveCommitWindow struct {
	context.Context
	capture *metadataCommitStamp
	run     func()
}

func (c *saveCommitWindow) Err() error {
	caller, _, _, _ := runtime.Caller(1)
	if !strings.HasSuffix(runtime.FuncForPC(caller).Name(), "(*sqlTx).commitChecked") {
		return c.Context.Err()
	}
	if run := c.run; run != nil && c.capture.value.workspaceID != "" {
		c.run = nil
		run()
	}
	return c.Context.Err()
}

// Two servers can both compute the same next revision. This save's snapshot
// holds the peer's project link and not the local key use. The key use commits
// while the save reads. The original copy stays marked until refreshed.
func TestDocumentSaveProjectIndexShardOrder(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires concurrent SQL writers")
	}
	f, view, ws := coldIncrementalFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const doc = "ci-doc-0"
	project := documentPointStoredProject(t, f, summaryProjectID)
	project.Resources = []domain.ProjectResource{{ID: doc, ProjectID: project.ID, Type: "document", Title: "Before", PinnedTeamIDs: []string{}}}
	base, err := readMetadataStamp(ctx, f.db, ws)
	if err != nil {
		t.Fatal(err)
	}
	advance := chooseMetadataShards(t, f, ws)
	linked, opened, used := make(chan error, 1), make(chan struct{}), make(chan error, 1)
	peerWrite := func() error {
		var advanced error
		f.db.commitHooks.Store(&commitHooks{beforeCommit: func(peer *sqlTx) { advanced = advance(ctx, peer, 1) }})
		defer f.db.commitHooks.Store(nil)
		peer, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			return err
		}
		defer peer.Rollback()
		journalScalePut(t, peer, ws, "projects", project.ID, project)
		return errors.Join(peer.Commit(), advanced)
	}
	hooks := &commitHooks{beforeCommit: func(tx *sqlTx) {
		capture := tx.metadataCommitStamps[ws]
		if err := advance(ctx, tx, 0); err != nil || capture == nil {
			linked <- errors.Join(errors.New("key use cannot be followed"), err)
			return
		}
		tx.ctx = &saveCommitWindow{Context: tx.ctx, capture: capture, run: func() {
			linked <- peerWrite()
			select {
			case <-opened:
			case <-ctx.Done():
			}
		}}
	}}
	defer f.db.commitHooks.Store(f.db.commitHooks.Swap(hooks))
	go func() {
		used <- view.writeAPIKeyUse(ctx, apiKeyUse{workspace: ws, keyID: "ci-key-0", at: time.Now().UTC()})
	}()
	select {
	case err := <-linked:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("the peer did not commit")
	}
	first, installed := false, false
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if !first || installed {
			// Only the snapshot's first read has the stamp and the root's size.
			first = first || strings.Contains(q, metadataStampColumns) && strings.Contains(q, "LENGTH(")
			return
		}
		installed = true
		close(opened)
		if err := <-used; err != nil {
			t.Error(err)
			return
		}
		source, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Error(err)
			return
		}
		defer source.Release()
		field, _, _ := metadataLogicalField("projects")
		if source.Stamp() != base || !view.WorkspaceUnpublished(ws) || source.fields[field].documentProjectIndex() == nil {
			t.Errorf("expected a marked original copy with its index, stamp %v after %v", source.Stamp(), base)
		}
	})
	before := ResidentWriteStatsForTesting()
	kept := &keptIndexFixture{scaleFixture: f, ws: ws, view: view}
	kept.save(t, observed, view, doc, false)
	after := ResidentWriteStatsForTesting()
	if live, err := readMetadataStamp(ctx, f.db, ws); err != nil || !installed || live.revision != base.revision+3 {
		t.Fatalf("installed=%t live=%v base=%v err=%v", installed, live, base, err)
	}
	if after["project-index.other-revision"] != before["project-index.other-revision"]+1 || after["project-index.hit"] != before["project-index.hit"] {
		t.Errorf("the lookup before %v after %v", before, after)
	}
	if got := documentPointStoredProject(t, f, project.ID).Resources; len(got) != 1 || !strings.HasPrefix(got[0].Title, "a longer title") {
		t.Fatalf("the save missed the peer's link: %+v", got)
	}
}

func TestDocumentSaveProjectIndexSQLiteKeys(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite storage classes")
	}
	f, _, ws := coldIncrementalFixture(t)
	doc := domain.Document{ID: "ci-doc-0"}
	tx := projectFixtureTx(t, f)
	for _, id := range []string{"ci-project-00", "ci-project-01"} {
		journalScalePut(t, tx, ws, "projects", id, domain.Project{ID: id, Resources: []domain.ProjectResource{{ID: doc.ID}}})
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Model a pre-existing BLOB key without sending it through the JSON trigger.
	f.db.SetMaxOpenConns(1)
	for _, table := range []string{"workspace_metadata_records", "record_versions"} {
		if _, err := f.db.ExecContext(t.Context(), "CREATE TEMP TABLE "+table+" AS SELECT * FROM main."+table); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := f.db.ExecContext(t.Context(), "DROP TABLE temp."+table); err != nil {
				t.Error(err)
			}
		}()
		if _, err := f.db.ExecContext(t.Context(), "UPDATE temp."+table+" SET record_key=CAST(record_key AS BLOB) WHERE field='projects' AND record_key='ci-project-00'"); err != nil {
			t.Fatal(err)
		}
	}
	view := coldIncrementalReloadedView(t, f, ws)
	// A lookup by the text key does not find the BLOB key.
	if got := checkSaveProjectIndex(t, view, ws, doc, "missing record"); !slices.Equal(got, []string{"ci-project-01", "ci-project-00"}) {
		t.Fatalf("SQLite order %q", got)
	}
}

func TestDocumentSaveProjectIndexRepair(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	base, err := readMetadataStamp(ctx, f.db, ws)
	if err != nil {
		t.Fatal(err)
	}
	doc := domain.Document{ID: "ci-doc-0"}
	p := documentPointStoredProject(t, f, summaryProjectID)
	p.Resources = []domain.ProjectResource{{ID: doc.ID, ProjectID: p.ID}}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	// Bypass the application writer, then schedule the documented repair.
	if _, err := f.db.DB.ExecContext(ctx, rewriteSQL("UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?", f.dialect), raw, ws, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ScheduleRecordJournalResync(ctx, ws); err != nil {
		t.Fatal(err)
	}
	assertLink := func(reason string) {
		t.Helper()
		if got := checkSaveProjectIndex(t, view, ws, doc, reason); !slices.Equal(got, []string{p.ID}) {
			t.Fatalf("missing repaired link %q", got)
		}
	}
	// Triggers can make the source stale before the coverage check.
	current, err := readMetadataStamp(ctx, f.db, ws)
	if err != nil {
		t.Fatal(err)
	}
	if current != base {
		assertLink("other-revision")
	} else {
		assertLink("incomplete")
	}
	repairCaptureWorkspace(t, f.SQLiteStore, f.data.Workspace.ID)
	assertLink("other-revision")
	if err := view.ReloadWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	assertLink("hit")
	// The installed source now matches the revision on every dialect.
	if _, err := f.ScheduleRecordJournalResync(ctx, ws); err != nil {
		t.Fatal(err)
	}
	assertLink("incomplete")
	checkDocumentSaveSource(t, ContextWithActor(ctx, f.data.Viewer), view, ws, doc.ID, false)
	repairCaptureWorkspace(t, f.SQLiteStore, f.data.Workspace.ID)
}

func TestDocumentSaveProjectIndexRandom(t *testing.T) {
	f, first, ws := coldIncrementalFixture(t)
	views := []*SQLiteStore{first, coldIncrementalReloadedView(t, f, ws)}
	rng := rand.New(rand.NewPCG(41, 79))
	doc := domain.Document{ID: "ci-doc-0"}
	trash := map[string]domain.Project{}
	for step := range 240 {
		writer := rng.IntN(2)
		id := fmt.Sprintf("ci-project-%02d", rng.IntN(8))
		p, deleted := trash[id]
		action := rng.IntN(4)
		if !deleted {
			p = documentPointStoredProject(t, f, id)
		}
		tx, err := views[writer].db.BeginTx(t.Context(), views[writer].recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		if deleted {
			delete(trash, id)
			journalScalePut(t, tx, ws, "projects", id, p)
		} else if action == 2 {
			trash[id] = p
			if _, err := tx.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, id); err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
		} else {
			switch action {
			case 0:
				p.Resources = append(p.Resources, domain.ProjectResource{ID: doc.ID, ProjectID: id})
			case 1:
				p.Resources = nil
			case 3:
				p.Resources = []domain.ProjectResource{{ID: doc.ID, ProjectID: "imported"}, {ID: "other"}}
			}
			journalScalePut(t, tx, ws, "projects", id, p)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		reader := views[1-writer]
		if err := reader.ReloadWorkspace(t.Context(), ws); err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		checkSaveProjectIndex(t, reader, ws, doc, "hit")
	}
}
