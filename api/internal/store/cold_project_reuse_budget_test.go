package store

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestColdLabelCacheFirstReaders(t *testing.T) {
	for _, mode := range []string{"empty", "replacement", "generation"} {
		t.Run(mode, func(t *testing.T) {
			r := newMetadataResidency()
			s := &SQLiteStore{metadataResidency: r}
			key := coldLabelCacheKey{r, "ws"}
			defer coldLabelCaches.Delete(key)
			old := &coldPublishState{stamp: copyStamp{"old", 9}, generation: "journal"}
			current := &coldPublishState{stamp: copyStamp{"current", 1}, generation: "journal"}
			if mode == "generation" {
				old.stamp.workspaceID, old.generation = current.stamp.workspaceID, "previous"
			}
			r.logical = map[string]*metadataLogicalSource{"ws": {stamp: old.stamp}}
			if mode != "empty" {
				newColdLabelUses(s, "ws", old)
			}
			r.logical["ws"] = &metadataLogicalSource{stamp: current.stamp}
			if mode == "generation" {
				r.logical["ws"].fenceState.Store(current)
			}

			// Let a second reader finish between the first reader's miss and publication.
			var filled *coldLabelCache
			fill := func(k coldLabelCacheKey) {
				if k != key {
					return
				}
				coldLabelCacheMiss.Store(nil)
				filled = newColdLabelUses(s, "ws", current).cache
				filled.uses["project"] = coldLabelUse{version: 1}
			}
			defer coldLabelCacheMiss.Store(coldLabelCacheMiss.Swap(&fill))
			first := newColdLabelUses(s, "ws", current)
			if first.cache != filled || first.cache.uses["project"].version != 1 {
				t.Fatal("first reader did not reuse the populated cache")
			}
			late := newColdLabelUses(s, "ws", old)
			if got, _ := coldLabelCaches.Load(key); got != filled || late.cache == filled {
				t.Fatal("late snapshot changed the current workspace's cache")
			}
		})
	}
}

func TestColdLabelCacheCatalogRemoval(t *testing.T) {
	r := newMetadataResidency()
	s := &SQLiteStore{metadataResidency: r}
	key := coldLabelCacheKey{r, "ws"}
	defer coldLabelCaches.Delete(key)
	state := &coldPublishState{stamp: copyStamp{"current", 1}, generation: "journal"}
	r.logical = map[string]*metadataLogicalSource{"ws": {stamp: state.stamp}}
	r.stamps["ws"] = state.stamp
	cache := newColdLabelUses(s, "ws", state).cache
	r.mu.Lock()
	defer r.mu.Unlock()
	retireCatalogPublications(r, map[string]*metadataLogicalSource{"ws": {stamp: copyStamp{"old", 9}}}, nil)
	if got, _ := coldLabelCaches.Load(key); got != cache {
		t.Fatal("catalog cleanup removed the replacement's label cache")
	}
	old := r.logical
	r.logical = nil
	delete(r.stamps, "ws")
	retireCatalogPublications(r, old, nil)
	if _, ok := coldLabelCaches.Load(key); ok {
		t.Fatal("removed catalog entry retained its label cache")
	}
}

func TestColdIncrementalPublicationLabelCacheKeyReuse(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	const project = "shared-project"
	snapshot := func(label string) (*sqlTx, *coldPublishState, *coldLabelUses) {
		t.Helper()
		write := beginFenceTx(t, f.SQLiteStore)
		journalScalePut(t, write, ws, "projects", project, domain.Project{ID: project, LabelIDs: []string{label}})
		if err := write.Commit(); err != nil {
			t.Fatal(err)
		}
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		state, err := f.readColdPublishState(ctx, tx, ws)
		if err != nil {
			t.Fatal(err)
		}
		return tx, state, newColdLabelUses(f.SQLiteStore, ws, state)
	}

	oldTx, old, first := snapshot("first")
	if err := f.DeleteWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	key := coldLabelCacheKey{f.metadataResidency, ws}
	if _, ok := coldLabelCaches.Load(key); ok {
		t.Error("deleted workspace retained its label cache")
	}
	newColdLabelUses(f.SQLiteStore, ws, old)
	if _, ok := coldLabelCaches.Load(key); ok {
		t.Error("late snapshot published a cache for a deleted workspace")
	}
	if _, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Replacement", ws, "us"); err != nil {
		t.Fatal(err)
	}
	newTx, current, second := snapshot("second")
	version := old.records["projects"][project].version
	if old.stamp.workspaceID == current.stamp.workspaceID || old.generation != current.generation ||
		version <= 0 || version != current.records["projects"][project].version {
		t.Fatal("expected two workspaces with the same project key and version")
	}

	// Finish the first snapshot's row read after the replacement starts counting.
	if got, err := first.use(ctx, oldTx, old, project, nil); err != nil || !slices.Equal(got.LabelIDs, []string{"first"}) {
		t.Fatalf("first snapshot labels %v, err %v", got.LabelIDs, err)
	}
	if got, err := second.use(ctx, newTx, current, project, nil); err != nil || !slices.Equal(got.LabelIDs, []string{"second"}) {
		t.Fatalf("replacement labels %v, err %v", got.LabelIDs, err)
	}
}

func TestColdIncrementalPublicationProjectRowBudget(t *testing.T) {
	s := &SQLiteStore{metadataResidency: newMetadataResidency()}
	for _, tc := range []struct {
		name  string
		limit int
		keep  bool
	}{{"declined", 1 << 20, false}, {"admitted", 8 << 20, true}} {
		t.Run(tc.name, func(t *testing.T) {
			b := newMetadataWorkBudget(tc.limit)
			s.metadataResidency.work = b
			ctx, demand := withMetadataWorkDemand(t.Context())
			plan := &coldPublishPlan{rows: map[string]map[string]reflect.Value{}}
			p := &coldProjectPatch{plan: plan, budget: newMetadataHydrationBudget()}
			value := reflect.ValueOf(domain.Project{ID: "p"})
			if p.keep(ctx, s, "too-large", make([]byte, MetadataRecordPageMaxBytes+1), value) || b.used != 0 {
				t.Fatal("oversized row retained or charged")
			}
			raw := []byte(`{"id":"p"}`)
			if p.keep(ctx, s, "p", raw, value) != tc.keep || plan.rows["projects"]["p"].IsValid() != tc.keep {
				t.Fatalf("unexpected optional admission for limit %d", tc.limit)
			}
			if tc.keep {
				if b.used != 2<<20 || demand.active != b.used {
					t.Fatalf("missing reservation: used=%d active=%d", b.used, demand.active)
				}
				if p.keep(ctx, s, "over-page", make([]byte, MetadataRecordPageMaxBytes), value) || len(plan.rows["projects"]) != 1 {
					t.Fatal("retained more than one page")
				}
			}
			p.close()
			if b.used != 0 || demand.active != 0 || demand.need != 0 {
				t.Fatalf("after release: used=%d active=%d need=%d", b.used, demand.active, demand.need)
			}
		})
	}
}

func TestColdIncrementalPublicationProjectRowOwnership(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var key string
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "archive project"), ws, "project.archived", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			if data.Projects[i].ID == "ci-project-03" {
				key = data.Projects[i].ID
				data.Projects[i].ArchivedAt = &at
				data.Projects[i].Summary = "private patch body"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	after, err := view.readColdPublishState(ctx, tx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.records["projects"][key]; !ok || key == "" {
		t.Fatal("missing archived project")
	}
	labels := newColdLabelUses(view, ws, after)
	plan := &coldPublishPlan{rows: map[string]map[string]reflect.Value{}}
	p := &coldProjectPatch{plan: plan, budget: newMetadataHydrationBudget()}
	defer p.close()
	if _, err := labels.use(ctx, tx, after, key, p); err != nil {
		t.Fatal(err)
	}
	row := plan.rows["projects"][key]
	if !row.IsValid() {
		t.Fatal("patch row was not retained")
	}
	project := row.Interface().(domain.Project)
	if project.Summary != "private patch body" || project.ArchivedAt == nil || len(project.LabelIDs) != 1 {
		t.Fatal("missing project patch input")
	}
	label := project.LabelIDs[0]
	project.LabelIDs[0] = "mutated"
	*project.ArchivedAt = time.Time{}
	cached, err := labels.use(ctx, tx, after, key, nil)
	if err != nil || cached.Summary != "" || cached.ArchivedAt == nil || !cached.ArchivedAt.Equal(at) || len(cached.LabelIDs) != 1 || cached.LabelIDs[0] != label {
		t.Fatalf("patch storage leaked to the label cache: %v", err)
	}
}

func TestColdIncrementalPublicationProjectRowRace(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	edit := func(text string) {
		t.Helper()
		if err := peer.MutateWorkspace(WithColdWork(t.Context(), "peer edits"), ws, "project.updated", "", nil, func(data *domain.Bootstrap) error {
			data.Projects[3].Summary = text
			data.Projects[4].Summary = text
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	edit("earlier")
	hook := func() {
		residentReloadBeforeInstall.Store(nil)
		edit("later")
	}
	residentReloadBeforeInstall.Store(&hook)
	defer residentReloadBeforeInstall.Store(nil)
	var trace WorkspaceReloadTrace
	reads := 0
	ctx := WithSQLStatementArgsObserverForTesting(WithWorkspaceReloadTrace(t.Context(), &trace), func(query string, args []any) {
		if len(args) == 4 && args[1] == ws && args[2] == "projects" &&
			strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?") {
			reads++
		}
	})
	if err := view.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	got := coldIncrementalAssertExact(t, peer, view, ws, "newer peer project rows")
	if got.Projects[3].Summary != "later" || got.Projects[4].Summary != "later" ||
		trace.DeltaRaces != 1 || trace.DeltaAttempts != 2 || reads != 4 {
		t.Fatalf("project rows must be read once each per snapshot: reads=%d trace=%+v", reads, trace)
	}
}

func TestColdLabelCacheLifetime(t *testing.T) {
	if size := reflect.TypeFor[coldLabelUse]().Size(); size > 64 {
		t.Errorf("project label entry takes %d bytes", size)
	}
	r := newMetadataResidency()
	s := &SQLiteStore{metadataResidency: r}
	key := coldLabelCacheKey{r, "ws"}
	defer coldLabelCaches.Delete(key)
	before := &coldPublishState{stamp: copyStamp{"current", 1}, generation: "journal",
		records: map[string]map[string]coldPublishRecord{"projects": {"gone": {version: 1}, "live": {version: 1}}}}
	after := &coldPublishState{stamp: copyStamp{"current", 2}, generation: "journal",
		records: map[string]map[string]coldPublishRecord{"projects": {"live": {version: 1}}}}
	r.logical = map[string]*metadataLogicalSource{"ws": {stamp: before.stamp}}
	labels := newColdLabelUses(s, "ws", before)
	for id := range before.records["projects"] {
		labels.cache.uses[id] = coldLabelUse{version: 1}
	}
	neutral, err := labels.unchanged(t.Context(), nil, r.logical["ws"], before, after, "projects", []string{"gone"}, nil, nil)
	if err != nil || !neutral || len(labels.cache.uses) != 1 || labels.cache.uses["live"].version != 1 {
		t.Errorf("label-neutral removal retained %d projects, neutral=%v err=%v", len(labels.cache.uses), neutral, err)
	}
	if shared, _ := coldLabelCaches.Load(key); shared != labels.cache {
		t.Fatal("missing shared cache before release")
	}
	s.releaseMetadataLogicalSources()
	if _, ok := coldLabelCaches.Load(key); ok {
		t.Error("released owner retained label cache")
	}
}
