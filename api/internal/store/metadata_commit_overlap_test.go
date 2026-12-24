package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Pause each writer after its final revision read. Distinct shards let the
// next writer commit and publish while the first transaction remains open.
func TestMetadataCommitOverlap(t *testing.T) {
	for _, mode := range []string{"serial", "editors", "title-first", "summary-first", "three", "read-error", "cancel"} {
		t.Run(mode, func(t *testing.T) { checkMetadataCommitOrder(t, mode) })
	}
}

func checkMetadataCommitOrder(t *testing.T, mode string) {
	f, view, workspace := coldIncrementalFixture(t)
	const project, doc = "ci-project-05", "ci-doc-0"
	const title = "Saved title"
	summary := "Saved summary"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ctx = ContextWithActor(ctx, f.data.Viewer)
	// Use existing keys for the UPDATEs, including on a fresh database.
	for _, shard := range []int{3, 11, 6} {
		if _, err := f.db.ExecContext(ctx, "INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,?,?,0) ON CONFLICT(workspace_key,kind,shard) DO NOTHING", workspace, cacheKindMetadata, shard); err != nil {
			t.Fatal(err)
		}
	}
	sqlStamp := func() copyStamp {
		t.Helper()
		stamp, err := readMetadataStamp(ctx, f.db, workspace)
		if err != nil {
			t.Fatal(err)
		}
		return stamp
	}
	type image struct {
		stamp, committed copyStamp
		behind           bool
		title, summary   string
	}
	installed := func() image {
		t.Helper()
		src, err := view.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Release()
		data, err := src.Select(ctx, MetadataRecordScope{Read: []RecordKey{{Kind: "documents", ID: doc}, {Kind: "projects", ID: project}}}, 2<<20)
		if err != nil || len(data.Documents) != 1 || len(data.Projects) != 1 {
			t.Fatalf("installed selection documents=%d projects=%d err=%v", len(data.Documents), len(data.Projects), err)
		}
		return image{src.Stamp(), src.committedStamp(), src.behind.Load(), data.Documents[0].Title, data.Projects[0].Summary}
	}
	base, before := sqlStamp(), installed()
	if before.stamp != base || before.behind || before.title == title || before.summary == summary {
		t.Fatalf("fixture SQL=%+v installed=%+v", base, before)
	}
	locked := false
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
		if locked || key != workspace {
			t.Fatal("unexpected workspace lock")
		}
		locked = true
		defer func() { locked = false }()
		return apply()
	}))
	save := func(ctx context.Context, doc, title string) {
		t.Helper()
		c := WithMutationScope(ctx, MutationScope{Resources: []string{doc}})
		c = WithDocumentUpdateWrite(c, DocumentUpdateWriteRequest{Ref: doc, EditorSave: true})
		c = WithMetadataOutputOwner(c, func(close func()) bool { t.Cleanup(close); return true })
		c, _ = WithPostCommitPlan(c, "document.updated")
		err := view.MutateWorkspace(c, workspace, "document.updated", doc, map[string]string{"title": title}, func(data *domain.Bootstrap) error {
			if len(data.Documents) != 1 || data.Documents[0].ID != doc || doc == "ci-doc-0" && data.Documents[0].Title != before.title {
				t.Fatal("unexpected document preimage")
			}
			d := &data.Documents[0]
			d.Title, d.UpdatedAt = title, time.Now().UTC()
			d.Version++
			data.AuditLog = append([]domain.AuditLogEntry{{ID: idgen.New("audit_"), Actor: data.Viewer, Action: "updated", ResourceType: "document", ResourceID: doc, CreatedAt: d.UpdatedAt}}, data.AuditLog...)
			return nil
		})
		if err != nil {
			t.Fatal("editor save", err)
		}
	}
	edit := func(ctx context.Context) {
		t.Helper()
		c, _ := WithPostCommitPlan(ctx, "project.updated")
		scope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: project}}}
		err := view.MutateWorkspaceScoped(WithScopedSelectionWrite(c), workspace, "project.updated", project, domain.ProjectMutationInput{Summary: &summary}, scope, func(data *domain.Bootstrap) error {
			if len(data.Projects) != 1 || data.Projects[0].ID != project || data.Projects[0].Summary != before.summary {
				t.Fatal("unexpected project preimage")
			}
			data.Projects[0].Summary, data.Projects[0].UpdatedAt = summary, time.Now().UTC()
			return nil
		})
		if err != nil {
			t.Fatal("project edit", err)
		}
	}
	renameView := func(ctx context.Context) {
		t.Helper()
		err := view.smallRecordWrite(ctx, workspace, true, func(ctx context.Context, a *smallRecordAttempt) error {
			const id = "ci-view-0"
			if err := a.lockArrayRecord(ctx, "savedViews", id); err != nil {
				return err
			}
			scope := MetadataRecordScope{Write: []RecordKey{{Kind: "savedViews", ID: id}}}
			old, err := a.source.Select(ctx, scope, 2<<20)
			if err != nil || len(old.SavedViews) != 1 {
				t.Fatal("view preimage", err)
			}
			next := old
			next.SavedViews = append([]domain.SavedView(nil), old.SavedViews...)
			next.SavedViews[0].Name = "Renamed"
			if err := a.patchRecordJSON(ctx, "savedViews", id, []string{"name"}, []any{"Renamed"}); err != nil {
				return err
			}
			a.tx.queueCacheRevision(workspace, cacheKindMetadata)
			candidate, err := a.source.Fork(ctx, old, next, scope, a.base)
			if err != nil {
				return err
			}
			return a.commit(ctx, candidate)
		})
		if err != nil {
			t.Fatal("view edit", err)
		}
	}
	// SQLite executes the same writes serially. Two editor saves also
	// take turns on the workspace queue, even for different documents.
	overlap := f.dialect != "sqlite" && mode != "serial" && mode != "editors"
	order := []string{"summary", "title"}
	switch mode {
	case "summary-first":
		order = []string{"title", "summary"}
	case "three":
		order = append(order, "view")
	case "editors":
		order = []string{"title", "other"}
	}
	one, final := base, base
	one.revision++
	final.revision += int64(len(order))
	captures := make([]*metadataCommitStamp, len(order))
	var run func(int)
	type attempt struct {
		index, count, atCapture, stampReads int
		stop                                context.CancelFunc
		committing                          bool
	}
	var current *attempt
	hooks := &commitHooks{
		metadataShard: func(tx *sqlTx, key string) int {
			if key != workspace {
				t.Fatal("unexpected workspace")
			}
			return []int{3, 11, 6}[current.index]
		},
		beforeCommit: func(tx *sqlTx) {
			if tx.metadataCommitStamps[workspace] != nil {
				current.committing = true
			}
		},
		afterMetadataStamps: func(tx *sqlTx) {
			i := current.index
			cap := tx.metadataCommitStamps[workspace]
			expected := base
			if !overlap {
				expected.revision += int64(i)
			}
			if cap == nil || captures[i] != nil || cap.base == nil || *cap.base != expected || cap.ownAdvance != 1 || cap.ready {
				t.Fatalf("%s missing guarded capture at %+v", order[i], expected)
			}
			expected.revision++
			if cap.value != expected {
				t.Fatalf("capture %v want %v", cap.value, expected)
			}
			captures[i] = cap
			req, isSave := documentUpdateWriteFromContext(tx.context())
			if isSave != (order[i] == "title" || order[i] == "other") || isSave && !req.EditorSave || locked != (order[i] == "summary" || overlap && order[0] == "summary") {
				t.Fatalf("unexpected %s editor=%v lock=%v", order[i], isSave, locked)
			}
			if mode == "editors" {
				if release, free := f.db.documentSaves.tryLock(workspace); free {
					release()
					t.Fatal("editor queue released before commit")
				}
			}
			current.atCapture = current.count
			if overlap && i+1 < len(order) {
				run(i + 1)
				if !captures[i+1].ready || cap.ready {
					t.Fatal("capture publication order")
				}
				if i+2 == len(order) {
					want := image{one, one, false, before.title, before.summary}
					if order[i+1] == "title" {
						want.title = title
					}
					if order[i+1] == "summary" {
						want.summary = summary
					}
					if got := installed(); sqlStamp() != one || got != want {
						t.Fatalf("first install %+v want %+v", got, want)
					}
				}
			}
		},
		beforeMetadataCheck: func(tx *sqlTx, cancel context.CancelFunc) {
			if mode == "read-error" && current.index == 0 {
				cancel()
			}
			if mode == "cancel" {
				current.stop()
			}
		},
		afterCommit: func(tx *sqlTx) {
			if tx.metadataCommitStamps[workspace] == nil {
				return
			}
			extra := 0
			if overlap {
				extra = 1
			}
			current.committing = false
			if added := current.count - current.atCapture; added != extra || current.stampReads != 1+extra {
				t.Errorf("%s: %d extra statements, %d commit stamp reads, want %d and %d", order[current.index], added, current.stampReads, extra, 1+extra)
			}
			if overlap && mode == "cancel" && tx.context().Err() == nil {
				t.Error("request still active")
			}
		},
	}
	prior := f.db.commitHooks.Swap(hooks)
	defer f.db.commitHooks.Store(prior)
	run = func(i int) {
		t.Helper()
		c, stop := context.WithCancel(ctx)
		defer stop()
		a := &attempt{index: i, stop: stop}
		previous := current
		current = a
		defer func() { current = previous }()
		c = WithSQLStatementObserver(c, func(query string) {
			a.count++
			if a.committing && query == "SELECT "+metadataStampColumns+" FROM workspace_states WHERE workspace_key=?" {
				a.stampReads++
			}
		})
		switch order[i] {
		case "title":
			save(c, doc, title)
		case "other":
			save(c, "ci-doc-1", "Other title")
		case "summary":
			edit(c)
		case "view":
			renameView(c)
		}
		if captures[i] == nil || !captures[i].ready {
			t.Fatal("missing committed capture")
		}
		t.Logf("%s %s statements=%d", f.dialect, order[i], a.count)
	}
	run(0)
	if !overlap {
		for i := 1; i < len(order); i++ {
			run(i)
		}
	}
	f.db.commitHooks.Store(prior)
	if sqlStamp() != final {
		t.Fatal("missing revision advances")
	}
	if mode == "editors" {
		summary = before.summary
	}
	var raw []byte
	if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, doc).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored domain.Document
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Title != title || documentPointStoredProject(t, f, project).Summary != summary {
		t.Fatal("both SQL edits must be present")
	}
	got := installed()
	if overlap {
		committed := final
		if mode == "read-error" {
			committed = one
		}
		if !got.behind || got.stamp.revision != -1 || got.committed != committed {
			t.Fatalf("publication %+v want behind at %+v", got, committed)
		}
	} else if got != (image{final, final, false, title, summary}) {
		t.Fatalf("serial install %+v", got)
	}
	if err := view.RefreshInstalledMetadataSource(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	if got := installed(); got != (image{final, final, false, title, summary}) {
		t.Fatalf("next reader %+v", got)
	}
	if mode == "three" || mode == "editors" {
		src, err := view.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Release()
		data, err := src.Select(ctx, MetadataRecordScope{Read: []RecordKey{{Kind: "documents", ID: "ci-doc-1"}, {Kind: "savedViews", ID: "ci-view-0"}}}, 2<<20)
		if err != nil || mode == "three" && (len(data.SavedViews) != 1 || data.SavedViews[0].Name != "Renamed") || mode == "editors" && (len(data.Documents) != 1 || data.Documents[0].Title != "Other title") {
			t.Fatal("missing additional edit", err)
		}
	}
}
