package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// This fixture supplies callback-native dropped fields that ordinary persisted
// capture correctly zeros already. Its bodies still use stored typed frames.
type nativeView struct {
	base  metadataLogicalNode
	value reflect.Value
}

func (n nativeView) nodeType() reflect.Type           { return n.base.typ }
func (n nativeView) logicalBase() metadataLogicalNode { return n.base }
func (n nativeView) nodeValue(context.Context, int) (reflect.Value, error) {
	return reflect.Value{}, ErrBoundedMetadataCoverage
}
func (n nativeView) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	return n.base.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		var native reflect.Value
		switch n.value.Kind() {
		case reflect.Struct:
			field, found := n.value.Type().FieldByName(key.String())
			if !found {
				return ErrMetadataRecordQuery
			}
			native = n.value.FieldByIndex(field.Index)
			if field.Tag.Get("json") == "-" && field.PkgPath == "" {
				return visit(key, metadataAggregateNativeNode{value: native})
			}
		case reflect.Pointer, reflect.Interface:
			native = n.value.Elem()
		case reflect.Slice, reflect.Array:
			native = n.value.Index(int(key.Int()))
		default:
			return ErrMetadataRecordQuery
		}
		return visit(key, nativeNode(child, native))
	})
}
func (n nativeView) logicalMapEntries(ctx context.Context, visit func(metadataAggregateNode, metadataAggregateNode) error) error {
	return n.base.MapEntries(ctx, func(key, child metadataLogicalNode) error {
		nativeKey, err := key.Value(ctx, 2<<20)
		if err != nil {
			return err
		}
		native := n.value.MapIndex(nativeKey)
		if !native.IsValid() {
			return ErrMetadataRecordQuery
		}
		return visit(metadataAggregateStoredNode{value: key}, nativeNode(child, native))
	})
}

func nativeNode(base metadataLogicalNode, value reflect.Value) metadataAggregateNode {
	if value.Type() == reflect.TypeFor[time.Time]() {
		return metadataAggregateStoredNode{value: base}
	}
	switch value.Kind() {
	case reflect.Struct, reflect.Map, reflect.Slice, reflect.Array, reflect.Interface, reflect.Pointer:
		if value.Kind() == reflect.Slice && value.Type().Elem().Kind() == reflect.Uint8 {
			return metadataAggregateStoredNode{value: base}
		}
		return nativeView{base: base, value: value}
	default:
		return metadataAggregateStoredNode{value: base}
	}
}

func logicalCloneSource(t *testing.T, data domain.Bootstrap) *metadataLogicalSource {
	t.Helper()
	base, err := captureMetadataLogicalSource(t.Context(), data, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer base.Release()
	value := reflect.ValueOf(data)
	source, err := base.Transform(t.Context(), func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		index, _, found := metadataLogicalField(name)
		if !found {
			return nil, false, ErrMetadataRecordQuery
		}
		return nativeNode(node, value.Field(index)), true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(source.Release)
	return source
}

func logicalCloneValue(t *testing.T, source *metadataLogicalSource) domain.Bootstrap {
	t.Helper()
	var data domain.Bootstrap
	target := reflect.ValueOf(&data).Elem()
	err := source.VisitFields(t.Context(), func(name string, node metadataLogicalNode) error {
		if name == "-" {
			return nil
		}
		index, _, found := metadataLogicalField(name)
		if !found {
			return ErrMetadataRecordQuery
		}
		value, err := node.Value(t.Context(), 32<<20)
		if err != nil {
			return err
		}
		target.Field(index).Set(value)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestLogicalCloneLiteral(t *testing.T) {
	type key struct {
		ID      string
		Ignored string `json:"-"`
	}
	type value struct {
		User    domain.User
		Dropped string `json:"-"`
		Kept    string `json:"-,omitempty"`
	}
	at := time.Now()
	via := &domain.ActorBot{ID: "native-via", Type: domain.ActorBotTypeOAuthApplication, Name: "Native actor", OnBehalfOfID: "person"}
	user := domain.User{ID: "native-user", Name: "Native\x00name", Via: via}
	native := value{User: user, Dropped: "drop me", Kept: "keep exact tag semantics"}
	keyValue := key{ID: "map-key", Ignored: "key must survive"}
	data := domain.Bootstrap{
		Viewer:    user,
		Users:     []domain.User{user, {ID: "", Via: via}, {ID: "nil"}},
		Documents: []domain.Document{{ID: "document", Creator: user, ContentData: map[string]any{"user": user}}},
		Settings: map[string]any{
			"direct":              user,
			"pointer":             &user,
			"slice":               []domain.User{user, {ID: "other", Via: via}},
			"array":               [2]domain.User{user, {ID: "other", Via: via}},
			"array-interface":     [2]any{native, map[string]any{"nested": []any{&user}}},
			"map":                 map[string]domain.User{"native": user},
			"native-keys":         map[key]value{keyValue: native},
			"struct":              native,
			"native-time":         at,
			"native-time-pointer": &at,
			"native-times-array":  [2]time.Time{at, at.Add(time.Second)},
			"nil":                 nil,
			"nil-slice":           []domain.User(nil),
			"empty-slice":         []domain.User{},
			"nil-map":             map[string]domain.User(nil),
			"empty-map":           map[string]domain.User{},
		},
	}
	disk, descriptors := metadataLogicalDiskUsed.Load(), metadataLogicalDescriptorsUsed.Load()
	source := logicalCloneSource(t, data)
	before := logicalCloneValue(t, source)
	if !reflect.DeepEqual(before, data) {
		t.Fatal("native fixture lost a dropped field before the clone boundary")
	}
	cloned, err := cloneMetadataLogicalSnapshot(t.Context(), source)
	if err != nil {
		source.Release()
		t.Fatal(err)
	}
	source.Release()
	got := logicalCloneValue(t, cloned)
	want := cloneBootstrap(data)
	if !reflect.DeepEqual(got, want) || got.Viewer.Via != nil || got.Users[0].Via != nil {
		cloned.Release()
		t.Fatal("logical clone differs from literal cloneBootstrap")
	}
	if !reflect.DeepEqual(got.Settings["native-keys"], want.Settings["native-keys"]) {
		cloned.Release()
		t.Fatal("struct map key was cloned as a value")
	}
	if got.Settings["native-time"].(time.Time) != at || *got.Settings["native-time-pointer"].(*time.Time) != at {
		cloned.Release()
		t.Fatal("native timestamp identity or monotonic data changed")
	}
	got.Documents[0].ContentData["user"] = "caller mutation"
	got.Users[0].Name = "caller mutation"
	again := logicalCloneValue(t, cloned)
	if !reflect.DeepEqual(again, want) {
		cloned.Release()
		t.Fatal("materialized clone aliased another selection")
	}
	cloned.Release()
	if metadataLogicalDiskUsed.Load() != disk || metadataLogicalDescriptorsUsed.Load() != descriptors {
		t.Fatal("clone/source release retained a frame owner")
	}
}

func TestLogicalCloneNativeTimeCoverage(t *testing.T) {
	type droppedTime struct {
		At   time.Time `json:"-"`
		Kept string
	}
	unknown := time.Date(2026, 11, 14, 1, 2, 3, 4, time.FixedZone("unknown native producer", 7*3600+123))
	known := time.Now()
	via := &domain.ActorBot{ID: "via"}
	data := domain.Bootstrap{Settings: map[string]any{
		"unknown":      unknown,
		"known":        known,
		"user":         domain.User{ID: "native", Via: via},
		"dropped-time": droppedTime{At: unknown, Kept: "retained"},
	}}
	source := logicalCloneSource(t, data)
	defer source.Release()
	index, _, _ := metadataLogicalField("settings")
	before := source.fields[index]
	cloned, err := cloneMetadataLogicalSnapshot(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	defer cloned.Release()
	after := cloned.fields[index]
	if !slices.Equal(before.source.types, after.source.types) ||
		!slices.Equal(before.source.times, after.source.times) ||
		!slices.Equal(before.source.locations, after.source.locations) {
		t.Fatal("rewritten field replaced native registries")
	}
	lookup := func(root metadataLogicalNode, name string) metadataLogicalNode {
		t.Helper()
		var selected metadataLogicalNode
		if err := root.MapEntries(t.Context(), func(key, value metadataLogicalNode) error {
			match, err := key.StringEqual(t.Context(), name)
			if err == nil && match {
				selected = value
			}
			return err
		}); err != nil || selected.typ == nil {
			t.Fatal("missing time", name, err)
		}
		return selected
	}
	oldTime, newTime := lookup(before, "unknown"), lookup(after, "unknown")
	_, oldErr := oldTime.Value(t.Context(), 4096)
	_, newErr := newTime.Value(t.Context(), 4096)
	if !errors.Is(oldErr, ErrBoundedMetadataCoverage) || !errors.Is(newErr, ErrBoundedMetadataCoverage) {
		t.Fatal("unknown native time gained or lost availability", oldErr, newErr)
	}
	oldWire, oldErr := oldTime.WireValue(t.Context(), 4096)
	newWire, newErr := newTime.WireValue(t.Context(), 4096)
	if oldErr != nil || newErr != nil || !reflect.DeepEqual(oldWire.Interface(), newWire.Interface()) {
		t.Fatal("unknown time's existing wire receipt changed", oldErr, newErr)
	}
	dropped, err := lookup(after, "dropped-time").Value(t.Context(), 4096)
	if err != nil || !reflect.DeepEqual(dropped.Interface(), droppedTime{Kept: "retained"}) {
		t.Fatal("dropping an unknown native time retained its unavailable flag", err)
	}
}

type logicalCloneCancelContext struct {
	context.Context
	cancel context.CancelFunc
	calls  atomic.Int64
	after  int64
}

func (ctx *logicalCloneCancelContext) Err() error {
	if ctx.calls.Add(1) >= ctx.after {
		ctx.cancel()
	}
	return ctx.Context.Err()
}

func TestLogicalCloneCancellationAndLargeBodies(t *testing.T) {
	var retainedDescriptors int64
	for _, scale := range []int{1, 10} {
		body := strings.Repeat("large native body\x00", scale*100000)
		via := &domain.ActorBot{ID: "via"}
		data := domain.Bootstrap{
			Viewer:    domain.User{ID: "native", Name: body, Via: via},
			Documents: []domain.Document{{ID: "untouched", Content: body}},
			Settings: map[string]any{
				"array":     [1]domain.User{{ID: "native", Name: body, Via: via}},
				"interface": map[string]any{"native": domain.User{ID: "native", Name: body, Via: via}},
			},
		}
		disk, descriptors := metadataLogicalDiskUsed.Load(), metadataLogicalDescriptorsUsed.Load()
		source := logicalCloneSource(t, data)
		beforeDisk, beforeDescriptors := metadataLogicalDiskUsed.Load(), metadataLogicalDescriptorsUsed.Load()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if clone, err := cloneMetadataLogicalSnapshot(ctx, source); clone != nil || !errors.Is(err, context.Canceled) ||
			metadataLogicalDiskUsed.Load() != beforeDisk || metadataLogicalDescriptorsUsed.Load() != beforeDescriptors {
			source.Release()
			t.Fatal("pre-canceled clone allocated or retained a source", err)
		}
		parent, cancel := context.WithCancel(t.Context())
		mid := &logicalCloneCancelContext{Context: parent, cancel: cancel, after: 100}
		if clone, err := cloneMetadataLogicalSnapshot(mid, source); clone != nil || !errors.Is(err, context.Canceled) ||
			metadataLogicalDiskUsed.Load() != beforeDisk || metadataLogicalDescriptorsUsed.Load() != beforeDescriptors {
			cancel()
			source.Release()
			t.Fatal("mid-transform cancellation retained partial frames", err)
		}
		cancel()
		cloned, err := cloneMetadataLogicalSnapshot(t.Context(), source)
		if err != nil {
			source.Release()
			t.Fatal(err)
		}
		held := metadataLogicalDescriptorsUsed.Load() - beforeDescriptors
		if retainedDescriptors == 0 {
			retainedDescriptors = held
		}
		if held != retainedDescriptors {
			t.Fatal("10x body growth changed clone descriptor work", held, retainedDescriptors)
		}
		documentIndex, _, _ := metadataLogicalField("documents")
		if cloned.fields[documentIndex] != source.fields[documentIndex] {
			t.Fatal("body with no dropped descendants lost its shared owner")
		}
		viewerIndex, _, _ := metadataLogicalField("viewer")
		name, err := issueHotField(t.Context(), cloned.fields[viewerIndex], "Name")
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.New()
		if err := name.StreamBytes(t.Context(), func(input io.Reader) error {
			_, err := io.Copy(hash, input)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		expected := sha256.New()
		if _, err := io.Copy(expected, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(hash.Sum(nil), expected.Sum(nil)) {
			t.Fatal("rewritten native body bytes changed")
		}
		dropped, err := issueHotField(t.Context(), cloned.fields[viewerIndex], "Via")
		if err != nil {
			t.Fatal(err)
		}
		value, err := dropped.Value(t.Context(), 4096)
		if err != nil || !value.IsNil() {
			t.Fatal("huge native record retained Via", err)
		}
		source.Release()
		if err := name.StreamBytes(t.Context(), func(input io.Reader) error {
			_, err := io.Copy(io.Discard, input)
			return err
		}); err != nil {
			t.Fatal("clone lost retained native storage", err)
		}
		cloned.Release()
		if metadataLogicalDiskUsed.Load() != disk || metadataLogicalDescriptorsUsed.Load() != descriptors {
			t.Fatal("large clone retained storage after release")
		}
		t.Logf("body_scale=%d retained_clone_descriptors=%d", scale, held)
	}
	if clone, err := cloneMetadataLogicalSnapshot(t.Context(), nil); clone != nil || !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatal("nil clone source accepted", err)
	}
	closed, err := captureMetadataLogicalSource(t.Context(), domain.Bootstrap{}, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	closed.Release()
	if clone, err := cloneMetadataLogicalSnapshot(t.Context(), closed); clone != nil || !errors.Is(err, errMetadataLogicalClosed) {
		t.Fatal("closed clone source accepted", err)
	}
}

func TestLogicalCloneWarmReload(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	for _, reload := range []bool{false, true} {
		if reload {
			if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
		}
		if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), f.SQLiteStore, workspace); err != nil {
			t.Fatal(err)
		}
		parent, _, err := view.BeginInstalledMetadataRead(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		actor := f.data.Viewer
		actor.Via = &domain.ActorBot{ID: "application", Type: domain.ActorBotTypeOAuthApplication, Name: "Native attribution"}
		image, err := view.prepareLegacyActorImage(t.Context(), parent.source, &actor)
		parent.Close()
		if err != nil {
			t.Fatal(err)
		}
		want := cloneBootstrap(logicalCloneValue(t, image.Source()))
		cloned, err := cloneMetadataLogicalSnapshot(t.Context(), image.Source())
		image.Close()
		if err != nil {
			t.Fatal(err)
		}
		got := logicalCloneValue(t, cloned)
		cloned.Release()
		if !reflect.DeepEqual(got, want) || got.Viewer.Via != nil || view.MetadataWorkUsedForTesting() != 0 || view.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("warm/reloaded logical clone changed literal values or leaked")
		}
	}
}

// A snapshot clone remembers, per installed frame, whether it needed the
// rewrite: a second clone of the same generation reads none of its large
// collections again and decodes the same, and a write over a frame drops what
// was remembered of it.
func TestScaleLogicalCloneCheckMemo(t *testing.T) {
	data := domain.Bootstrap{Workspace: domain.Workspace{ID: "memo", URLKey: "memo", Name: "Memo"}}
	for i := range 400 {
		lead := domain.User{ID: "user-" + strings.Repeat("u", i%5), Name: "Lead"}
		data.Projects = append(data.Projects, domain.Project{ID: "project-" + strings.Repeat("p", i%7) + string(rune('a'+i%26)), Name: strings.Repeat("n", 100), Lead: &lead})
	}
	source, err := captureMetadataLogicalSource(t.Context(), data, copyStamp{workspaceID: "memo", revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	// What the writer remembered (TestScaleLogicalCloneOfLoadedGeneration)
	// is forgotten: the first clone walks.
	forgetLogicalCloneChecks(source)
	metadataLogicalSpoolCounting.Store(true)
	defer metadataLogicalSpoolCounting.Store(false)
	clone := func() (domain.Bootstrap, int64) {
		t.Helper()
		before := metadataLogicalSpoolReadBytes.Load()
		cloned, err := cloneMetadataLogicalSnapshot(t.Context(), source)
		if err != nil {
			t.Fatal(err)
		}
		read := metadataLogicalSpoolReadBytes.Load() - before
		defer cloned.Release()
		got, err := cloned.Select(t.Context(), MetadataRecordScope{Fields: []string{"projects"}}, 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		return got, read
	}
	first, firstRead := clone()
	second, secondRead := clone()
	if !reflect.DeepEqual(first.Projects, data.Projects) || !reflect.DeepEqual(second.Projects, data.Projects) {
		t.Fatal("a remembered clone check changed the clone")
	}
	index, _, _ := metadataLogicalField("projects")
	node := source.fields[index]
	if secondRead >= firstRead || node.size < metadataLogicalCloneMemoBytes {
		t.Fatalf("second clone read %d spool bytes, first %d (projects %d bytes)", secondRead, firstRead, node.size)
	}
	if _, found := node.source.cloneCheck(node); !found {
		t.Fatal("the projects frame's clone check was not remembered")
	}
	node.source.dropFrameMemo(node.offset+node.size-1, node.offset+node.size)
	if _, found := node.source.cloneCheck(node); found {
		t.Fatal("a write over the frame kept its clone check")
	}
}

// copiedRecords rewrites a collection whose records are all copied verbatim.
type copiedRecords struct{ base metadataLogicalNode }

func (n copiedRecords) nodeType() reflect.Type           { return n.base.typ }
func (n copiedRecords) logicalBase() metadataLogicalNode { return n.base }
func (n copiedRecords) nodeValue(ctx context.Context, limit int) (reflect.Value, error) {
	return metadataAggregateMaterializeChildren(ctx, n, limit)
}
func (n copiedRecords) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	return n.base.Children(ctx, func(index reflect.Value, child metadataLogicalNode) error {
		return visit(index, metadataAggregateStoredNode{child})
	})
}

// A new generation copies unchanged frames into its own spool, as a whole
// field or record by record. A snapshot clone of it takes their clone checks
// from the frames they were copied from instead of walking them again: a
// workflow run after each peer commit walked a 111 MB projects field for
// about 3.4 s under the write lock.
func TestScaleLogicalCloneCheckFollowsCopies(t *testing.T) {
	data := domain.Bootstrap{Workspace: domain.Workspace{ID: "copies", URLKey: "copies", Name: "Copies"}}
	for i := range 200 {
		lead := domain.User{ID: "user-" + strings.Repeat("u", i%5), Name: "Lead"}
		data.Projects = append(data.Projects, domain.Project{ID: "project-" + strings.Repeat("p", i%7) + string(rune('a'+i%26)), Name: strings.Repeat("n", 100), Description: strings.Repeat("d", 5000), Lead: &lead})
	}
	source, err := captureMetadataLogicalSource(t.Context(), data, copyStamp{workspaceID: "copies", revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	forgetLogicalCloneChecks(source)
	metadataLogicalSpoolCounting.Store(true)
	defer metadataLogicalSpoolCounting.Store(false)
	clone := func(source *metadataLogicalSource) (domain.Bootstrap, int64) {
		t.Helper()
		before := metadataLogicalSpoolReadBytes.Load()
		cloned, err := cloneMetadataLogicalSnapshot(t.Context(), source)
		if err != nil {
			t.Fatal(err)
		}
		read := metadataLogicalSpoolReadBytes.Load() - before
		defer cloned.Release()
		got, err := cloned.Select(t.Context(), MetadataRecordScope{Fields: []string{"projects"}}, 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		return got, read
	}
	first, firstRead := clone(source)
	index, _, _ := metadataLogicalField("projects")
	for _, generation := range []struct {
		name string
		node func(metadataLogicalNode) metadataAggregateNode
	}{
		{"field", func(node metadataLogicalNode) metadataAggregateNode { return metadataAggregateStoredNode{node} }},
		{"records", func(node metadataLogicalNode) metadataAggregateNode { return copiedRecords{node} }},
	} {
		next, err := source.Transform(t.Context(), func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			if name != "projects" {
				return metadataAggregateStoredNode{node}, false, nil
			}
			return generation.node(node), true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if next.fields[index].source == source.fields[index].source {
			next.Release()
			t.Fatalf("%s: the projects field was not copied", generation.name)
		}
		got, read := clone(next)
		next.Release()
		if !reflect.DeepEqual(got.Projects, first.Projects) || !reflect.DeepEqual(got.Projects, data.Projects) {
			t.Fatalf("%s: a copied clone check changed the clone", generation.name)
		}
		t.Logf("%s copy: clone read %d spool bytes, first clone %d", generation.name, read, firstRead)
		if read*4 > firstRead {
			t.Fatalf("%s copy: clone read %d spool bytes, the original's first clone %d", generation.name, read, firstRead)
		}
	}
}

// forgetLogicalCloneChecks drops the clone checks the writers of source's
// storages remembered, as if no clone had run.
func forgetLogicalCloneChecks(source *metadataLogicalSource) {
	for _, storage := range source.stores {
		storage.memoMu.Lock()
		storage.clones = nil
		storage.cloneRanges.reset()
		storage.memoMu.Unlock()
	}
}

// The first snapshot clone in a newly started replica found nothing
// remembered of the generation it loaded from SQL and walked every record of
// every collection under the write lock: the load fixture's 111 MB projects
// field took 2.3-4.4 s in the first workflow run of each replica. The
// generation's writer (the normalizer's writeValue) never writes a dropped
// value, so it remembers the checks as it writes: the first clone reads no
// record, and clones the same as a walk.
func TestScaleLogicalCloneOfLoadedGenerationReadsNoRecords(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.clone_seeded", "", nil, func(data *domain.Bootstrap) error {
		lead := data.Viewer
		for i := range 200 {
			data.Projects = append(data.Projects, domain.Project{ID: "project_clone_" + strings.Repeat("p", i%7) + string(rune('a'+i%26)) + string(rune('a'+i/26)),
				Name: "Clone", Description: strings.Repeat("d", 5000), Lead: &lead})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := &SQLiteStore{db: f.db, dialect: f.dialect, maxStateBytes: f.maxStateBytes, metadataResidency: newMetadataResidency()}
	view.metadataResidency.requireCoverage = false
	ctx, release, err := view.admitMetadataWork(t.Context(), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, _, _, source, err := view.readMetadataLogicalWorkspace(ctx, tx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	index, _, _ := metadataLogicalField("projects")
	if size := source.fields[index].size; size < 1<<20 {
		t.Fatalf("projects field %d bytes", size)
	}
	metadataLogicalSpoolCounting.Store(true)
	defer metadataLogicalSpoolCounting.Store(false)
	clone := func() (*metadataLogicalSource, int64) {
		t.Helper()
		before := metadataLogicalSpoolReadBytes.Load()
		cloned, err := cloneMetadataLogicalSnapshot(t.Context(), source)
		if err != nil {
			t.Fatal(err)
		}
		return cloned, metadataLogicalSpoolReadBytes.Load() - before
	}
	first, read := clone()
	defer first.Release()
	forgetLogicalCloneChecks(source)
	walked, walkRead := clone()
	defer walked.Release()
	t.Logf("first clone of the loaded generation read %d spool bytes, a clone that walks %d", read, walkRead)
	if read >= 16<<10 || walkRead < 100<<10 {
		t.Fatalf("first clone read %d spool bytes (walk %d)", read, walkRead)
	}
	got, err := first.Select(t.Context(), MetadataRecordScope{Fields: []string{"projects", "users", "workspace"}}, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	want, err := walked.Select(t.Context(), MetadataRecordScope{Fields: []string{"projects", "users", "workspace"}}, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Projects) < 200 || !reflect.DeepEqual(got, want) {
		t.Fatal("remembered clone checks changed the clone")
	}
	if metadataLogicalMemoRebuilds.Load() != 0 {
		t.Fatal("written clone checks left the memo ranges out of step")
	}
}
