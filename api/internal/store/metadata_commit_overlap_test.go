package store

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Pause each writer after its final revision read. Distinct shards let the
// next writer commit and publish while the first transaction remains open.
func TestMetadataCommitOverlap(t *testing.T) {
	ordinary := map[string]int{}
	for _, mode := range []string{"serial", "editors", "title-first", "summary-first", "reload", "flags", "three", "read-error", "cancel"} {
		t.Run(mode, func(t *testing.T) { checkMetadataCommitOrder(t, mode, ordinary) })
	}
}

func checkMetadataCommitOrder(t *testing.T, mode string, ordinary map[string]int) {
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
	// A failed or interrupted check must leave the next ordinary commit alone.
	if mode == "serial" {
		for _, interrupt := range []bool{false, true} {
			func() {
				tx, err := f.db.BeginTx(ctx, view.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				tx.queueCacheRevision(workspace, cacheKindMetadata)
				if interrupt {
					defer func() {
						if recover() != ErrConcurrentWrite {
							t.Fatal("missing interrupted check")
						}
					}()
				}
				err = tx.commitChecked(nil, func() error {
					if interrupt {
						panic(ErrConcurrentWrite)
					}
					return ErrConcurrentWrite
				})
				if err != ErrConcurrentWrite {
					t.Fatal("commit check", err)
				}
			}()
		}
		if sqlStamp() != base {
			t.Fatal("failed check advanced revision")
		}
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
	if mode == "flags" {
		checkColdFlagPublication(t, ctx, view, workspace, base, mode, func() { save(ctx, doc, title) })
		return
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
	case "reload":
		if overlap {
			order = []string{"title", "summary"}
		}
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
	reloaded := false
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
			if mode == "reload" && order[current.index] == "title" {
				if err := view.ReloadWorkspace(ctx, workspace); err != nil {
					t.Fatal(err)
				}
				if got := installed(); got != (image{final, final, false, title, summary}) {
					t.Fatalf("reload before editor publication: %+v", got)
				}
				reloaded = true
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
		// Compare complete writes from the same initial fixture. The commit
		// assertions above also apply when running just one subtest.
		name := order[i]
		t.Logf("%s %s statements=%d", f.dialect, name, a.count)
		if i == 0 && (mode == "serial" || mode == "editors") {
			ordinary[name] = a.count
		}
		if baseline, ok := ordinary[name]; ok && (mode == "title-first" || mode == "summary-first") && (overlap || i == 0) {
			want := baseline
			if overlap {
				want++
			}
			if a.count != want {
				t.Errorf("%s statements=%d, want %d (ordinary %d)", name, a.count, want, baseline)
			}
		}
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
	if mode == "reload" {
		read, found, err := view.BeginInstalledMetadataRead(ctx, workspace)
		if err != nil || !found {
			t.Fatal("installed read", err)
		}
		defer read.Close()
		selected, err := read.Select(ctx, MetadataRecordScope{Read: []RecordKey{{Kind: "documents", ID: doc}, {Kind: "projects", ID: project}}})
		if err != nil {
			t.Fatal(err)
		}
		defer selected.Close()
		data := selected.Data
		if !reloaded || len(data.Documents) != 1 || data.Documents[0].Title != title || len(data.Projects) != 1 || data.Projects[0].Summary != summary || read.source.Stamp() != final || read.source.behind.Load() != overlap {
			t.Fatal("installed read must retain both edits at the reloaded revision")
		}
		if err := view.RefreshInstalledMetadataSource(ctx, workspace); err != nil {
			t.Fatal(err)
		}
		if got := installed(); got != (image{final, final, false, title, summary}) {
			t.Fatalf("same-revision refresh: %+v", got)
		}
		return
	}
	got := installed()
	if overlap && mode == "read-error" {
		if got != (image{one, one, true, title, before.summary}) {
			t.Fatalf("expected the editor copy marked for refresh: %+v", got)
		}
	} else if overlap {
		if !got.behind || got.stamp.revision != -1 || got.committed != final {
			t.Fatalf("publication %+v want behind at %+v", got, final)
		}
	} else if got != (image{final, final, false, title, summary}) {
		t.Fatalf("serial install %+v", got)
	}
	// Read through the normal list path before any explicit refresh.
	read, err := view.BeginSnapshotRead(ctx, workspace, "", true)
	if err != nil {
		t.Fatal(err)
	}
	data := read.Snapshot.Data
	titleOK := slices.ContainsFunc(data.Documents, func(d domain.Document) bool { return d.ID == doc && d.Title == title })
	summaryOK := slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return p.ID == project && p.Summary == summary })
	otherOK := mode != "editors" || slices.ContainsFunc(data.Documents, func(d domain.Document) bool { return d.ID == "ci-doc-1" && d.Title == "Other title" })
	viewOK := mode != "three" || slices.ContainsFunc(data.SavedViews, func(v domain.SavedView) bool { return v.ID == "ci-view-0" && v.Name == "Renamed" })
	read.Close()
	if !titleOK || !summaryOK || !otherOK || !viewOK {
		t.Fatalf("snapshot title=%v summary=%v second document=%v view=%v", titleOK, summaryOK, otherOK, viewOK)
	}
	if err := view.RefreshInstalledMetadataSource(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	if got := installed(); got != (image{final, final, false, title, summary}) {
		t.Fatalf("next reader %+v", got)
	}
	if mode == "read-error" {
		checkColdFlagPublication(t, ctx, view, workspace, final, mode, func() { save(ctx, "ci-doc-1", "Other title") })
	}
}

func TestMetadataCommitWorkspaceIdentity(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	live, err := readMetadataStamp(ctx, f.db, workspace)
	if err != nil {
		t.Fatal(err)
	}
	captured := copyStamp{workspaceID: idgen.New("workspace-"), revision: live.revision + 1}
	capture := &metadataCommitStamp{value: captured}
	tx := &sqlTx{database: f.db, ctx: ctx}
	tx.checkCommittedMetadata(workspace, capture)
	if capture.value != captured || !capture.behind {
		t.Fatalf("capture changed workspace: %+v", capture)
	}
}

// Both writers read the same final sum. Publish the editor first, varying
// which transaction commits first.
func checkColdFlagPublication(t *testing.T, ctx context.Context, view *SQLiteStore, workspace string, base copyStamp, mode string, save func()) {
	t.Helper()
	const flag = "list-test"
	forgetColdPublications(view.metadataResidency, workspace)
	change := func() error {
		payload := map[string]any{"featureFlags": map[string]bool{flag: true}}
		return view.withColdMutation(withMutationAggregateID(ctx, "workspace"), workspace, "workspace_preferences.updated", payload, func(data *domain.Bootstrap) (string, error) {
			if data.WorkspaceSettings.FeatureFlags == nil {
				data.WorkspaceSettings.FeatureFlags = map[string]bool{}
			}
			data.WorkspaceSettings.FeatureFlags[flag] = true
			return "workspace", nil
		})
	}
	final := base
	final.revision += 2
	shard := func(tx *sqlTx, _ string) int {
		if _, editor := documentUpdateWriteFromContext(tx.context()); editor {
			return 11
		}
		return 3
	}
	if view.dialect == "sqlite" {
		if err := change(); err != nil {
			t.Fatal(err)
		}
		save()
	} else if mode == "read-error" {
		hooks := &commitHooks{metadataShard: shard}
		hooks.afterMetadataStamps = func(tx *sqlTx) {
			if c := tx.metadataCommitStamps[workspace]; c != nil && c.base == nil {
				if c.value.revision != base.revision+1 {
					t.Fatal("expected one flag advance")
				}
				save()
			}
		}
		hooks.beforeMetadataCheck = func(tx *sqlTx, cancel context.CancelFunc) {
			if c := tx.metadataCommitStamps[workspace]; c != nil && c.base == nil {
				cancel()
			}
		}
		prior := view.db.commitHooks.Swap(hooks)
		defer view.db.commitHooks.Store(prior)
		if err := change(); err != nil {
			t.Fatal(err)
		}
		first := base
		first.revision++
		src, err := view.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Release()
		if !src.behind.Load() || src.Stamp() != first || src.committedStamp() != first {
			t.Fatal("expected the first editor commit marked for refresh")
		}
		if err := view.RefreshInstalledMetadataSource(ctx, workspace); err != nil {
			t.Fatal(err)
		}
	} else {
		prepared, commit := make(chan struct{}), make(chan struct{})
		committed, publish := make(chan struct{}), make(chan struct{})
		done := make(chan struct{})
		var flagErr error
		wait := func(ch chan struct{}) {
			select {
			case <-ch:
			case <-publish:
			case <-ctx.Done():
			}
		}
		hooks := &commitHooks{
			metadataShard: shard,
			afterMetadataStamps: func(tx *sqlTx) {
				capture := tx.metadataCommitStamps[workspace]
				if capture == nil || capture.value.revision != base.revision+1 {
					t.Error("expected one advance from the shared base")
				}
				if _, editor := documentUpdateWriteFromContext(tx.context()); editor {
					close(commit)
					wait(committed)
				} else {
					close(prepared)
					wait(commit)
				}
			},
			afterCommit: func(tx *sqlTx) {
				if c := tx.metadataCommitStamps[workspace]; c != nil && c.base == nil {
					if c.behind || c.value.revision != base.revision+1 {
						t.Error("expected first commit to confirm its revision")
					}
					close(committed)
					select {
					case <-publish:
					case <-ctx.Done():
					}
				}
			},
		}
		prior := view.db.commitHooks.Swap(hooks)
		defer view.db.commitHooks.Store(prior)
		go func() {
			defer close(done)
			flagErr = change()
		}()
		func() {
			defer func() {
				close(publish)
				<-done
			}()
			select {
			case <-prepared:
			case <-done:
				t.Fatal("flag preparation", flagErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			save()
			src, err := view.retainMetadataLogicalSource(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Release()
			if !src.behind.Load() || src.committedStamp() != final {
				t.Fatal("expected editor publication ahead of the flags")
			}
		}()
		if flagErr != nil {
			t.Fatal(flagErr)
		}
	}
	policy, found := view.WorkspaceSettingsMetadata(workspace)
	if !found || !policy.WorkspaceSettings.FeatureFlags[flag] {
		t.Fatal("installed policy missing committed flag")
	}
	src, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Release()
	data, err := src.Select(ctx, MetadataRecordScope{Fields: []string{"workspaceSettings"}}, 2<<20)
	if err != nil || !data.WorkspaceSettings.FeatureFlags[flag] || src.committedStamp() != final {
		t.Fatal("installed source missing committed flag or revision", err)
	}
	if mode == "read-error" && (src.behind.Load() || src.Stamp() != final) {
		t.Fatal("flag refresh must install both commits")
	}
	if mode == "flags" && view.dialect != "sqlite" && (!src.behind.Load() || src.Stamp().revision != -1) {
		t.Fatal("partial flag publication must require refresh")
	}
}

func TestMetadataCommitPolicyOrder(t *testing.T) {
	_, view, workspace := coldIncrementalFixture(t)
	ctx := t.Context()
	exact, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer exact.Release()
	stamp := exact.Stamp()
	partial := func(order copyStamp, behind bool) *metadataLogicalSource {
		t.Helper()
		candidate, err := exact.Transform(ctx, func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			return metadataAggregateStoredNode{node}, false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		candidate.stampCommitted(order, false, behind)
		return candidate
	}
	candidate := partial(stamp, false)
	policy, cost, err := view.metadataLogicalPolicy(ctx, candidate)
	if err != nil {
		candidate.Release()
		t.Fatal(err)
	}
	if err := view.installResidentPolicy(workspace, policy, stamp, 0, cost, candidate); err != nil {
		candidate.Release()
		t.Fatal(err)
	}
	if current, _, ok := view.residentStamp(workspace); !ok || current != stamp || view.metadataResidency.logical[workspace] != exact || !exact.behind.Load() {
		t.Error("equal partial policy must preserve the exact generation and request refresh")
	}
	// Exercise the locked fallback without an incremental base.
	forgetColdPublications(view.metadataResidency, workspace)
	view.writeMu.Lock()
	check := view.checkResidentMutationCopy(ctx, workspace)
	err = view.reloadResidentWorkspace(ctx, workspace)
	view.writeMu.Unlock()
	if check != errMutationCopyStale || err != nil || !view.residentPeerSourceCurrent(workspace, stamp) {
		t.Fatal("writer must refresh the marked revision", check, err)
	}
	stamp.revision++
	view.installMetadataLogicalSource(workspace, partial(stamp, false))
	second := partial(stamp, true)
	view.installMetadataLogicalSource(workspace, second)
	if view.metadataResidency.logical[workspace] != second {
		t.Fatal("equal partial sources must still swap")
	}
	conflict := &metadataConflictError{keys: []metadataRecordKey{{field: "integrationDeliveries", key: "absent-delivery"}}}
	if err := view.refreshIntegrationDeliveryConflict(ctx, workspace)(conflict); err != nil {
		t.Fatal(err)
	}
	if got := view.metadataResidency.logical[workspace]; got == second || !got.behind.Load() {
		t.Fatal("partial delivery refresh must carry the source's refresh requirement")
	}
}
