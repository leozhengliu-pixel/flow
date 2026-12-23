package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Compare with the original predicate in the very same read transaction.
// Count only the preparation, excluding the independent reference read.
func checkSaveProjectIndex(t *testing.T, view *SQLiteStore, ws string, doc domain.Document, reason string) []string {
	t.Helper()
	ctx := t.Context()
	tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stamp, err := readMetadataStamp(ctx, tx, ws)
	if err != nil {
		t.Fatal(err)
	}
	return checkSaveProjectSnapshot(t, view, ws, doc, reason, tx, stamp)
}

func checkSaveProjectSnapshot(t *testing.T, view *SQLiteStore, ws string, doc domain.Document, reason string, tx *sqlTx, stamp copyStamp) []string {
	t.Helper()
	ctx := t.Context()
	edit := residentDocumentEdit{
		store: view, workspace: ws, owner: &ResourceRead{store: view},
		profile:   &documentUpdateImageProfile{},
		base:      &documentPointBase{selectedID: doc.ID, documents: []documentPointRecord[domain.Document]{{value: doc}}},
		saveFence: &documentSaveFence{stamp: stamp, versions: make(map[RecordKey]int64)},
	}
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
		if strings.Contains(q, "SELECT p.record_key FROM workspace_metadata_records p") {
			scans++
		}
	})
	key := "project-index." + reason
	before := ResidentWriteStatsForTesting()[key]
	if err := edit.readSaveLinks(observed, tx); err != nil {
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
	if scans != expected || statements != 1+expected+len(slices.Compact(ids)) || ResidentWriteStatsForTesting()[key] != before+1 {
		t.Fatalf("%s %s: scans=%d statements=%d counter delta=%d, projects=%q", doc.ID, reason, scans, statements, ResidentWriteStatsForTesting()[key]-before, want)
	}
	return want
}

func TestDocumentSaveProjectIndex(t *testing.T) {
	f, peer, ws := coldIncrementalFixture(t)
	doc := domain.Document{ID: "ci-doc-0"}
	tx := projectSplitTx(t, f)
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
	tx = projectSplitTx(t, f)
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
	if got := checkSaveProjectIndex(t, f.view, f.ws, doc, "incomplete"); !slices.Equal(got, want) {
		t.Fatalf("a partial index answered: %q", got)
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
	write := projectSplitTx(t, f)
	for _, id := range keys {
		journalScalePut(t, write, ws, "projects", id, domain.Project{ID: id, Resources: []domain.ProjectResource{{ID: doc}}})
	}
	if err := write.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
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
		if strings.Contains(q, "SELECT p.record_key FROM workspace_metadata_records p") {
			scans++
		}
	})
	ids, err := edit.prepareReverseProjects(ctx, tx)
	if err != nil || scans != 1 || !slices.Equal(ids, keys) || edit.saveFence.projects == 0 {
		t.Fatalf("order fallback ids=%q scans=%d err=%v", ids, scans, err)
	}
}

func TestDocumentSaveProjectIndexConfirmation(t *testing.T) {
	for _, cancelRead := range []bool{false, true} {
		f, view, ws := coldIncrementalFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		committed, reads := false, 0
		old := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
			if tx.metadataCommitStamps[ws] != nil {
				committed = true
			}
		}})
		defer f.db.commitHooks.Store(old)
		ctx = WithSQLStatementObserver(ctx, func(q string) {
			if !committed || !strings.HasPrefix(q, "SELECT "+metadataStampColumns) {
				return
			}
			reads++
			if !view.writeMu.TryLock() {
				t.Error("confirmation held writeMu")
				return
			}
			view.writeMu.Unlock()
			source, err := view.retainMetadataLogicalSource(t.Context(), ws)
			if err != nil {
				t.Error(err)
				return
			}
			defer source.Release()
			policy, _, _ := view.residentStamp(ws)
			if source.Stamp().revision >= 0 || !source.behind.Load() || policy.revision >= 0 {
				t.Error("publication was exact before confirmation")
			}
			if cancelRead {
				cancel()
			}
		})
		actor := f.data.Viewer
		err := view.MutateUserSettings(ContextWithActor(ctx, actor), ws, actor.ID, map[string]string{"language": "fr"}, func(data *domain.Bootstrap) error {
			v := data.UserSettings[actor.ID]
			v.UserID, v.Language = actor.ID, "fr"
			data.UserSettings[actor.ID] = v
			return nil
		})
		if err != nil || !committed {
			t.Fatal("settings commit", err)
		}
		live, err := readMetadataStamp(t.Context(), f.db, ws)
		if err != nil {
			t.Fatal(err)
		}
		source, err := view.retainMetadataLogicalSource(t.Context(), ws)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Release()
		policy, _, _ := view.residentStamp(ws)
		want := 1
		if f.dialect == "sqlite" {
			want = 0
		}
		failed := cancelRead && want != 0
		if reads != want || source.committedStamp() != live || source.behind.Load() != failed || (source.Stamp() == live) == failed || (policy == live) == failed {
			t.Fatalf("cancel=%v reads=%d source=%v policy=%v live=%v behind=%v", cancelRead, reads, source.Stamp(), policy, live, source.behind.Load())
		}
	}
}

// The final cancellation check in commitChecked follows the stamp read and
// precedes SQL commit. Only the committing goroutine uses this wrapper.
type saveCommitWindow struct {
	context.Context
	capture *metadataCommitStamp
	run     func()
}

func (c *saveCommitWindow) Err() error {
	if run := c.run; run != nil && c.capture.value.workspaceID != "" {
		c.run = nil
		run()
	}
	return c.Context.Err()
}

func TestDocumentSaveProjectIndexShardOrder(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires concurrent SQL writers")
	}
	f, view, ws := coldIncrementalFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	doc := domain.Document{ID: "ci-doc-0"}
	project := documentPointStoredProject(t, f, summaryProjectID)
	project.Resources = []domain.ProjectResource{{ID: doc.ID, ProjectID: project.ID}}
	base, err := readMetadataStamp(ctx, f.db, ws)
	if err != nil {
		t.Fatal(err)
	}
	for shard := range 2 {
		if _, err := f.db.ExecContext(ctx, "INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,?,?,0) ON CONFLICT(workspace_key,kind,shard) DO NOTHING", ws, cacheKindMetadata, shard); err != nil {
			t.Fatal(err)
		}
	}
	// Select the two shards explicitly as in TestMetadataShardPrefixCollision.
	advance := func(tx *sqlTx, shard int) {
		t.Helper()
		key := cacheRevisionKey{ws, cacheKindMetadata}
		if !tx.cacheRevisions[key] {
			t.Fatal("missing revision advance")
		}
		delete(tx.cacheRevisions, key)
		q := "UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind=? AND shard=?"
		if _, err := tx.Tx.ExecContext(ctx, rewriteSQL(q, tx.dialect), ws, cacheKindMetadata, shard); err != nil {
			t.Fatal(err)
		}
	}
	var snapshot *sqlTx
	var stamp copyStamp
	defer func() {
		if snapshot != nil {
			snapshot.Rollback()
		}
	}()
	hooks := &commitHooks{}
	hooks.beforeCommit = func(tx *sqlTx) {
		advance(tx, 0)
		capture := tx.metadataCommitStamps[ws]
		if capture == nil {
			t.Fatal("missing use capture")
		}
		tx.ctx = &saveCommitWindow{Context: tx.ctx, capture: capture, run: func() {
			f.db.commitHooks.Store(&commitHooks{beforeCommit: func(peer *sqlTx) { advance(peer, 1) }})
			peer, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Rollback()
			journalScalePut(t, peer, ws, "projects", project.ID, project)
			if err := peer.Commit(); err != nil {
				t.Fatal(err)
			}
			f.db.commitHooks.Store(nil)
			snapshot, err = f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
			if err != nil {
				t.Fatal(err)
			}
			stamp, err = readMetadataStamp(ctx, snapshot, ws)
			if err != nil || stamp != capture.value || stamp.revision != base.revision+1 {
				t.Fatalf("save=%v use=%v base=%v err=%v", stamp, capture.value, base, err)
			}
		}}
	}
	defer f.db.commitHooks.Store(f.db.commitHooks.Swap(hooks))
	if err := view.writeAPIKeyUse(ctx, apiKeyUse{workspace: ws, keyID: "ci-key-0", at: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if live, err := readMetadataStamp(ctx, f.db, ws); err != nil || snapshot == nil || live.revision != base.revision+2 {
		t.Fatalf("live=%v base=%v err=%v", live, base, err)
	}
	if got := checkSaveProjectSnapshot(t, view, ws, doc, "behind", snapshot, stamp); !slices.Equal(got, []string{project.ID}) {
		t.Fatalf("expected project in save, got %q", got)
	}
}

func TestDocumentSaveProjectIndexSQLiteKeys(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite storage classes")
	}
	f, _, ws := coldIncrementalFixture(t)
	doc := domain.Document{ID: "ci-doc-0"}
	tx := projectSplitTx(t, f)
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
	if got := checkSaveProjectIndex(t, view, ws, doc, "hit"); !slices.Equal(got, []string{"ci-project-01", "ci-project-00"}) {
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
