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

func renameMetadataRecord(t *testing.T, ctx context.Context, view *SQLiteStore, ws, field, id string, fenced bool) {
	t.Helper()
	err := view.smallRecordWrite(ctx, ws, true, func(ctx context.Context, a *smallRecordAttempt) error {
		if err := a.lockArrayRecord(ctx, field, id); err != nil {
			return err
		}
		scope := MetadataRecordScope{Write: []RecordKey{{Kind: field, ID: id}}}
		old, err := a.source.Select(ctx, scope, 2<<20)
		if err != nil {
			t.Fatal("record preimage", err)
		}
		next := old
		switch field {
		case "savedViews":
			if len(old.SavedViews) != 1 || old.SavedViews[0].ID != id {
				t.Fatal("missing view", id)
			}
			next.SavedViews = slices.Clone(old.SavedViews)
			next.SavedViews[0].Name = "Renamed"
		case "apiKeys":
			if len(old.APIKeys) != 1 || old.APIKeys[0].ID != id {
				t.Fatal("missing key", id)
			}
			next.APIKeys = slices.Clone(old.APIKeys)
			next.APIKeys[0].Name = "Renamed"
		default:
			t.Fatal("unexpected collection", field)
		}
		if err := a.patchRecordJSON(ctx, field, id, []string{"name"}, []any{"Renamed"}); err != nil {
			return err
		}
		a.tx.queueCacheRevision(ws, cacheKindMetadata)
		a.recordFenced = fenced
		candidate, err := a.source.Fork(ctx, old, next, scope, a.base)
		if err != nil {
			return err
		}
		return a.commit(ctx, candidate)
	})
	if err != nil {
		t.Fatal("record edit", field, id, err)
	}
}

// Pause each writer after its final revision read. Distinct shards let the
// next writer commit and publish while the first transaction remains open.
func TestMetadataCommitOverlap(t *testing.T) {
	t.Run("reload-two", checkTwoDelayedMetadataInstalls)
	ordinary := map[string]int{}
	for _, mode := range []string{"serial", "editors", "title-first", "summary-first", "reload", "flags", "three", "read-error", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "read-error" {
				t.Run("editor-first", func(t *testing.T) { checkMetadataCommitOrder(t, mode, ordinary) })
				t.Run("editor-last", func(t *testing.T) { checkMetadataCommitOrder(t, "read-error-last", ordinary) })
				return
			}
			checkMetadataCommitOrder(t, mode, ordinary)
		})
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
	prepareMetadataShards(t, ctx, f.db, workspace)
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
	save := func(ctx context.Context, doc, title string) error {
		t.Helper()
		c := WithMutationScope(ctx, MutationScope{Resources: []string{doc}})
		c = WithDocumentUpdateWrite(c, DocumentUpdateWriteRequest{Ref: doc, EditorSave: true})
		c = WithMetadataOutputOwner(c, func(close func()) bool { t.Cleanup(close); return true })
		c, _ = WithPostCommitPlan(c, "document.updated")
		return view.MutateWorkspace(c, workspace, "document.updated", doc, map[string]string{"title": title}, func(data *domain.Bootstrap) error {
			if len(data.Documents) != 1 || data.Documents[0].ID != doc || doc == "ci-doc-0" && data.Documents[0].Title != before.title {
				t.Error("unexpected document preimage")
				return ErrBoundedMetadataCoverage
			}
			d := &data.Documents[0]
			d.Title, d.UpdatedAt = title, time.Now().UTC()
			d.Version++
			data.AuditLog = append([]domain.AuditLogEntry{{ID: idgen.New("audit_"), Actor: data.Viewer, Action: "updated", ResourceType: "document", ResourceID: doc, CreatedAt: d.UpdatedAt}}, data.AuditLog...)
			return nil
		})
	}
	if mode == "flags" {
		checkColdFlagPublication(t, ctx, f, view, workspace, base, mode, func() error { return save(ctx, doc, title) })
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
		renameMetadataRecord(t, ctx, view, workspace, "savedViews", "ci-view-0", false)
	}
	// SQLite runs serially. Use sequential saves as the editor baseline.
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
			if isSave != (order[i] == "title" || order[i] == "other") || isSave && !req.EditorSave || locked {
				t.Fatalf("unexpected %s editor=%v lock=%v", order[i], isSave, locked)
			}
			if mode == "editors" {
				if !view.writeMu.TryLock() {
					t.Fatal("editor held the installation lock at commit")
				}
				view.writeMu.Unlock()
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
					if mode == "cancel" {
						// A cancelled save leaves the predecessor for catch-up.
						want = before
						if !view.WorkspaceUnpublished(workspace) {
							t.Fatal("cancelled editor did not mark the missed install")
						}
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
			if err := save(c, doc, title); err != nil {
				t.Fatal("editor save", err)
			}
		case "other":
			if err := save(c, "ci-doc-1", "Other title"); err != nil {
				t.Fatal("other editor save", err)
			}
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
			// The overlap check replaces the ordinary live stamp read.
			// Both writes still check once after commit.
			if a.count != want {
				t.Errorf("%s statements=%d, want %d (ordinary %d)", name, a.count, want, baseline)
			}
		}
	}
	unknown := copyStamp{workspaceID: base.workspaceID, revision: -1}
	if overlap && mode == "read-error-last" {
		f.db.commitHooks.Store(prior)
		checkFailedMetadataInstall(t, ctx, view, workspace, one, true, func() error { return save(ctx, doc, title) }, func() { edit(ctx) }, func() {
			if got := installed(); got != (image{unknown, one, true, before.title, summary}) {
				t.Fatalf("summary before delayed editor: %+v", got)
			}
		})
	} else {
		run(0)
	}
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
		if !reloaded || len(data.Documents) != 1 || data.Documents[0].Title != title || len(data.Projects) != 1 || data.Projects[0].Summary != summary || read.source.Stamp() != final || read.source.behind.Load() {
			t.Fatal("installed read must retain both edits at the reloaded revision")
		}
		return
	}
	got := installed()
	if overlap {
		// Fenced installs keep the winner when their predecessor changed.
		// A missed editor install also requires refresh on a standalone store.
		if !view.WorkspaceUnpublished(workspace) {
			t.Fatal("missing publication mark")
		}
		want := image{one, one, true, title, before.summary}
		switch mode {
		case "summary-first":
			want = image{one, one, false, before.title, summary}
		case "three":
			want = image{one, one, true, before.title, before.summary}
		case "cancel":
			want = image{unknown, final, true, before.title, summary}
		case "read-error-last":
			want = image{unknown, one, true, before.title, summary}
		}
		if got != want {
			t.Fatalf("publication %+v want %+v", got, want)
		}
		if mode != "read-error" && mode != "read-error-last" && (!captures[0].confirmed || !captures[0].behind || captures[0].value != final) {
			t.Fatal("expected the last commit to confirm the combined revision")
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
	if mode == "read-error" || mode == "read-error-last" {
		// Start the next pair without the first pair's publication mark.
		if err := view.RefreshUnpublishedWorkspace(ctx, workspace); err != nil || view.WorkspaceUnpublished(workspace) {
			t.Fatal("refresh before flag update", err)
		}
		checkColdFlagPublication(t, ctx, f, view, workspace, final, mode, func() error { return save(ctx, "ci-doc-1", "Other title") })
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
	if capture.value != captured || !capture.behind || capture.confirmed {
		t.Fatalf("capture changed workspace: %+v", capture)
	}
}

// Commit the editor first. Its install can run on either side of the
// publication whose post-commit read fails.
func checkFailedMetadataInstall(t *testing.T, ctx context.Context, view *SQLiteStore, workspace string, one copyStamp, delay bool, save func() error, change, check func()) {
	t.Helper()
	committed, publish, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	started := false
	var saveErr error
	editor := func(tx *sqlTx) bool {
		_, ok := documentUpdateWriteFromContext(tx.context())
		return ok
	}
	hooks := &commitHooks{
		metadataShard: func(tx *sqlTx, _ string) int {
			if editor(tx) {
				return 11
			}
			return 3
		},
		afterMetadataStamps: func(tx *sqlTx) {
			if c := tx.metadataCommitStamps[workspace]; c == nil || c.value != one {
				t.Error("expected one advance from the shared base")
			}
			if editor(tx) {
				return
			}
			started = true
			go func() {
				defer close(done)
				saveErr = save()
			}()
			select {
			case <-committed:
			case <-done:
				if delay || saveErr != nil {
					t.Fatal("editor before publication", saveErr)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		},
		beforeMetadataCheck: func(tx *sqlTx, cancel context.CancelFunc) {
			if !editor(tx) {
				cancel()
			}
		},
		afterCommit: func(tx *sqlTx) {
			c := tx.metadataCommitStamps[workspace]
			if c == nil {
				return
			}
			if c.value != one || c.confirmed != editor(tx) || c.behind == editor(tx) {
				t.Error("unexpected confirmation after commit")
			}
			if editor(tx) && delay {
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
	defer func() {
		close(publish)
		if started {
			select {
			case <-done:
				if saveErr != nil {
					t.Error("editor save", saveErr)
				}
			case <-ctx.Done():
				t.Error("editor publication", ctx.Err())
			}
		}
	}()
	change()
	check()
}

func checkColdFlagPublication(t *testing.T, ctx context.Context, scale scaleFixture, view *SQLiteStore, workspace string, base copyStamp, mode string, save func() error) {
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
	if view.dialect == "sqlite" {
		if err := change(); err != nil {
			t.Fatal(err)
		}
		if err := save(); err != nil {
			t.Fatal(err)
		}
	} else {
		first := base
		first.revision++
		var editor, flags *metadataCommitStamp
		hooks := &commitHooks{
			metadataShard: func(tx *sqlTx, _ string) int {
				if _, ok := documentUpdateWriteFromContext(tx.context()); ok {
					return 11
				}
				return 3
			},
			beforeMetadataCheck: func(tx *sqlTx, cancel context.CancelFunc) {
				if _, ok := documentUpdateWriteFromContext(tx.context()); !ok && mode != "flags" {
					cancel()
				}
			},
			afterCommit: func(tx *sqlTx) {
				c := tx.metadataCommitStamps[workspace]
				if c == nil {
					return
				}
				if _, ok := documentUpdateWriteFromContext(tx.context()); ok {
					editor = c
					if mode == "read-error-last" {
						if err := change(); err != nil {
							t.Fatal("flag update before editor install", err)
						}
					}
				} else {
					flags = c
					if mode == "flags" {
						if err := save(); err != nil {
							t.Fatal(err)
						}
						src := view.metadataResidency.logical[workspace]
						if src.Stamp() != base || !view.WorkspaceUnpublished(workspace) {
							t.Fatal("editor must leave the predecessor marked while the policy install is busy")
						}
					}
				}
			},
		}
		prior := view.db.commitHooks.Swap(hooks)
		defer view.db.commitHooks.Store(prior)
		func() {
			// Hold just the overlap interval. Both writers must check their
			// stamps after COMMIT, with no third transaction holding rows.
			slots := &view.db.metadataCommits
			slot := &slots[uint32(sequencingLockKey(workspace))%uint32(len(slots))]
			interval := metadataCommitInterval{workspace, slot, slot.Add(1)}
			defer interval.finish()
			if mode == "flags" {
				if err := change(); err != nil {
					t.Fatal("flag update", err)
				}
				return
			}
			if err := save(); err != nil {
				t.Fatal("editor save", err)
			}
			if mode == "read-error" {
				if err := change(); err != nil {
					t.Fatal("flag update after editor install", err)
				}
			}
		}()
		view.db.commitHooks.Store(prior)
		if editor == nil || flags == nil || !editor.confirmed || editor.behind {
			t.Fatal("missing committed editor or policy", editor, flags)
		}
		if mode == "flags" {
			if flags.value != first || !flags.confirmed || flags.behind || editor.value != final {
				t.Fatal("expected policy before editor")
			}
		} else {
			src := view.metadataResidency.logical[workspace]
			if editor.value != first || flags.value != final || flags.confirmed || !flags.behind || !src.behind.Load() || src.confirmed || src.Stamp().revision != -1 || src.committedStamp() != final || !view.WorkspaceUnpublished(workspace) {
				t.Fatal("expected a marked partial flag publication after the editor")
			}
			policy, found := view.WorkspaceSettingsMetadata(workspace)
			if !found || !policy.WorkspaceSettings.FeatureFlags[flag] {
				t.Fatal("missing flag before refresh")
			}
			// We discarded the incremental base before the flag write. Let
			// the marked workspace reload in full before the writer checks it.
			if err := view.RefreshUnpublishedWorkspace(ctx, workspace); err != nil || view.WorkspaceUnpublished(workspace) {
				t.Fatal("refresh after flag update", err)
			}
			if err := view.RefreshInstalledMetadataSource(ctx, workspace); err != nil {
				t.Fatal("writer after flag refresh", err)
			}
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
	want := final
	if mode == "flags" && view.dialect != "sqlite" {
		want.revision--
	}
	if err != nil || !data.WorkspaceSettings.FeatureFlags[flag] || src.committedStamp() != want {
		t.Fatal("installed source missing committed flag or revision", err)
	}
	if mode == "read-error" || mode == "read-error-last" {
		docs, err := src.Select(ctx, MetadataRecordScope{Read: []RecordKey{{Kind: "documents", ID: "ci-doc-1"}}}, 2<<20)
		if err != nil || len(docs.Documents) != 1 || docs.Documents[0].Title != "Other title" || src.behind.Load() || src.Stamp() != final {
			t.Fatal("flag refresh must install both commits", err)
		}
	}
	if mode == "flags" && view.dialect != "sqlite" {
		if !view.WorkspaceUnpublished(workspace) || !src.confirmed || src.Stamp() != want {
			t.Fatal("first policy commit must keep the later editor's mark")
		}
		if err := view.RefreshUnpublishedWorkspace(ctx, workspace); err != nil {
			t.Fatal(err)
		}
		got := coldIncrementalAssertExact(t, scale, view, workspace, "overlapping flag and editor commits")
		if !got.WorkspaceSettings.FeatureFlags[flag] || !slices.ContainsFunc(got.Documents, func(d domain.Document) bool { return d.ID == "ci-doc-0" && d.Title == "Saved title" }) {
			t.Fatal("missing flag or title after refresh")
		}
	}
}

// A patch installed after the flag commit can be ahead of the prepared
// policy. Keep the flag visible and refresh the two changes together.
func checkPartialBeforePolicy(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	want := view.metadataResidency.logical[ws].Stamp()
	want.revision += 2
	var latest copyStamp
	SetColdInstallHookForTesting(func() {
		// The flag writer still owns the cold slot. Commit the peer record
		// through the journal without acquiring another slot.
		if _, err := f.db.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-1'`,
			[]byte(`{"id":"ci-key-1","name":"Peer","prefix":"flw_1","scopes":["read"],"teamIds":[]}`), ws); err != nil {
			t.Fatal(err)
		}
		var err error
		latest, err = readMetadataStamp(ctx, f.db, ws)
		if err != nil || latest != want {
			t.Fatal("expected flag and peer commits", latest, want, err)
		}
		source := view.metadataResidency.logical[ws]
		patch, err := source.Transform(ctx, func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			return metadataAggregateStoredNode{node}, false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		patch.stampCommitted(latest, false, true, true)
		view.installLogicalCandidate(ws, patch, source, nil)
	})
	defer SetColdInstallHookForTesting(nil)
	payload := map[string]any{"featureFlags": map[string]bool{"list-test": true}}
	err := view.withColdMutation(withMutationAggregateID(ctx, "workspace"), ws, "workspace_preferences.updated", payload, func(data *domain.Bootstrap) (string, error) {
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags["list-test"] = true
		return "workspace", nil
	})
	SetColdInstallHookForTesting(nil)
	if err != nil {
		t.Fatal(err)
	}
	current := view.metadataResidency.logical[ws]
	policy, ok := view.WorkspaceSettingsMetadata(ws)
	if !ok || !policy.WorkspaceSettings.FeatureFlags["list-test"] || current.committedStamp() != latest || !current.behind.Load() || current.confirmed || current.Stamp().revision != -1 || !view.WorkspaceUnpublished(ws) {
		t.Fatal("expected marked flag publication at the later revision")
	}
	if err := view.RefreshUnpublishedWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	got := coldIncrementalAssertExact(t, f, view, ws, "policy after partial publication")
	if !got.WorkspaceSettings.FeatureFlags["list-test"] || !slices.ContainsFunc(got.APIKeys, func(k domain.APIKey) bool { return k.ID == "ci-key-1" && k.Name == "Peer" }) {
		t.Fatal("missing flag or peer edit after refresh")
	}
}

func TestMetadataCommitPolicyOrder(t *testing.T) {
	t.Run("partial-before-policy", checkPartialBeforePolicy)
	_, view, workspace := coldIncrementalFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	exact, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer exact.Release()
	stamp := exact.Stamp()
	partial := func(order copyStamp, behind, confirmed bool) *metadataLogicalSource {
		t.Helper()
		candidate, err := exact.Transform(ctx, func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			return metadataAggregateStoredNode{node}, false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		candidate.stampCommitted(order, false, behind, confirmed)
		return candidate
	}
	candidate := partial(stamp, false, true)
	policy, cost, err := view.metadataLogicalPolicy(ctx, candidate)
	if err != nil {
		candidate.Release()
		t.Fatal(err)
	}
	if err := view.installResidentPolicy(workspace, policy, stamp, 0, cost, candidate); err != nil {
		candidate.Release()
		t.Fatal(err)
	}
	if current, _, ok := view.residentStamp(workspace); !ok || current != stamp || view.metadataResidency.logical[workspace] != exact || exact.behind.Load() {
		t.Fatal("confirmed partial policy must preserve the unmarked exact generation")
	}
	exact.behind.Store(true)
	view.installMetadataLogicalSource(workspace, partial(stamp, true, true))
	if view.metadataResidency.logical[workspace] != exact || !exact.behind.Load() {
		t.Fatal("confirmed tie must preserve an existing mark")
	}
	exact.behind.Store(false)
	unconfirmed := partial(stamp, true, false)
	if err := view.installResidentPolicy(workspace, policy, stamp, 0, cost, unconfirmed); err != nil {
		unconfirmed.Release()
		t.Fatal(err)
	}
	if view.metadataResidency.logical[workspace] != unconfirmed || !unconfirmed.behind.Load() {
		t.Fatal("unconfirmed partial policy must install at a tie")
	}
	stamp.revision++
	view.installMetadataLogicalSource(workspace, partial(stamp, false, false))
	second := partial(stamp, true, true)
	view.installMetadataLogicalSource(workspace, second)
	if view.metadataResidency.logical[workspace] != second {
		t.Fatal("equal partial sources must still swap")
	}
	conflict := &metadataConflictError{keys: []metadataRecordKey{{field: "integrationDeliveries", key: "absent-delivery"}}}
	if err := view.refreshIntegrationDeliveryConflict(ctx, workspace)(conflict); err != nil {
		t.Fatal(err)
	}
	if got := view.metadataResidency.logical[workspace]; got == second || !got.behind.Load() || got.confirmed {
		t.Fatal("partial delivery refresh must carry the source's refresh requirement")
	}
}

func prepareMetadataShards(t *testing.T, ctx context.Context, db *sqlDatabase, workspace string) {
	t.Helper()
	// Use existing keys for the UPDATEs, including on a fresh database.
	for _, shard := range []int{3, 11, 6} {
		if _, err := db.ExecContext(ctx, "INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,?,?,0) ON CONFLICT(workspace_key,kind,shard) DO NOTHING", workspace, cacheKindMetadata, shard); err != nil {
			t.Fatal(err)
		}
	}
}

// Both commits finish before either check. Reload once before allowing
// either partial candidate to install.
func checkTwoDelayedMetadataInstalls(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, actor := f.data.Workspace.URLKey, f.data.Viewer
	ctx, cancel := context.WithTimeout(ContextWithActor(t.Context(), actor), 30*time.Second)
	defer cancel()
	const project, session = "project_resource", "agent_session_owned"
	at := time.Date(2026, 11, 10, 6, 0, 0, 0, time.UTC)
	if err := f.MutateWorkspace(WithColdWork(ctx, "read fixture"), workspace, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Resources", SlugID: "resources-000000000001", CreatedAt: at, UpdatedAt: at})
		data.AgentSessions = []domain.AgentSession{{ID: session, SlugID: "owned", UserID: actor.ID, CreatedAt: at, UpdatedAt: at, LastReadAt: &at}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, workspace)
	f.db.boundedCatalog.Store(true)
	t.Cleanup(func() { f.db.boundedCatalog.Store(false) })
	view := coldIncrementalReloadedView(t, f, workspace)
	prepareMetadataShards(t, ctx, f.db, workspace)
	base, err := readMetadataStamp(ctx, f.db, workspace)
	if err != nil {
		t.Fatal(err)
	}
	final := base
	final.revision += 2
	mark := at.Add(time.Hour)
	link := domain.ProjectResource{ID: "resource", ProjectID: project, Type: "link", URL: "https://example.test/resource"}
	type shardKey struct{}
	add := func() error {
		return view.AddProjectResource(context.WithValue(ctx, shardKey{}, 3), workspace, project, domain.ProjectResourceMutationInput{URL: &link.URL}, func(data *domain.Bootstrap) error {
			if len(data.Projects) != 1 {
				return ErrBoundedMetadataCoverage
			}
			data.Projects[0].Resources, data.Projects[0].UpdatedAt = []domain.ProjectResource{link}, mark
			return nil
		})
	}
	read := func() error {
		output := &ResourceRead{store: view}
		defer output.Close()
		return view.MarkAgentSessionRead(output.metadataOutputContext(context.WithValue(ctx, shardKey{}, 11)), workspace, session, func(data *domain.Bootstrap) error {
			if len(data.AgentSessions) != 1 {
				return ErrBoundedMetadataCoverage
			}
			data.AgentSessions[0].LastReadAt = &mark
			return nil
		})
	}
	var reloaded *metadataLogicalSource
	if f.dialect == "sqlite" {
		for _, write := range []func() error{add, read} {
			if err := write(); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		arrived := make(chan chan struct{})
		pause := func(resume chan struct{}) {
			select {
			case arrived <- resume:
			case <-ctx.Done():
				return
			}
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
		commit, check, publish := make(chan struct{}), make(chan struct{}), make(chan struct{})
		hooks := &commitHooks{
			metadataShard: func(tx *sqlTx, _ string) int { return tx.context().Value(shardKey{}).(int) },
			afterMetadataStamps: func(tx *sqlTx) {
				if c := tx.metadataCommitStamps[workspace]; c == nil || c.value.revision != base.revision+1 {
					t.Error("expected a shared captured revision")
				}
				pause(commit)
			},
			beforeMetadataCheck: func(*sqlTx, context.CancelFunc) { pause(check) },
			afterCommit: func(tx *sqlTx) {
				if c := tx.metadataCommitStamps[workspace]; c != nil {
					if c.value != final || !c.confirmed || !c.behind {
						t.Error("expected both checks to observe both commits")
					}
					pause(publish)
				}
			},
		}
		prior := f.db.commitHooks.Swap(hooks)
		defer f.db.commitHooks.Store(prior)
		done := make(chan error, 2)
		go func() { done <- add() }()
		go func() { done <- read() }()
		pending := 2
		defer func() {
			cancel()
			timeout := time.After(5 * time.Second)
			for range pending {
				select {
				case <-done:
				case <-timeout:
					t.Error("writers did not stop after cancellation")
					return
				}
			}
		}()
		for _, resume := range []chan struct{}{commit, check, publish} {
			for range 2 {
				select {
				case stage := <-arrived:
					if stage != resume {
						t.Fatal("unexpected commit stage")
					}
				case err := <-done:
					pending--
					t.Fatal("writer finished before publication", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if resume == publish {
				if err := view.ReloadWorkspace(ctx, workspace); err != nil {
					t.Fatal(err)
				}
				reloaded, err = view.retainMetadataLogicalSource(ctx, workspace)
				if err != nil {
					t.Fatal(err)
				}
				defer reloaded.Release()
			}
			close(resume)
		}
		for pending > 0 {
			select {
			case err := <-done:
				pending--
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("writer publication", ctx.Err())
			}
		}
	}
	src, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Release()
	data, err := src.Select(ctx, MetadataRecordScope{Read: []RecordKey{{Kind: "projects", ID: project}, {Kind: "agentSessions", ID: session}}}, 2<<20)
	if err != nil || len(data.Projects) != 1 || len(data.Projects[0].Resources) != 1 || data.Projects[0].Resources[0].ID != link.ID ||
		len(data.AgentSessions) != 1 || data.AgentSessions[0].LastReadAt == nil || !data.AgentSessions[0].LastReadAt.Equal(mark) ||
		src.Stamp() != final || src.behind.Load() || reloaded != nil && src != reloaded {
		t.Fatal("expected both edits in the complete installed copy", err)
	}
}
