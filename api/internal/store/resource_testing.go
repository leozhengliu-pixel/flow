package store

import (
	"context"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

type bootstrapSnapshotObserverKey struct{}

// WithBootstrapSnapshotObserverForTesting brackets successful session projections
// so a request can distinguish builds before and inside its SQL snapshot.
func WithBootstrapSnapshotObserverForTesting(ctx context.Context, observe func(context.Context, bool)) context.Context {
	if !testing.Testing() {
		return ctx
	}
	return context.WithValue(ctx, bootstrapSnapshotObserverKey{}, observe)
}

func observeBootstrapSnapshot(ctx context.Context, open bool) {
	if !testing.Testing() {
		return
	}
	if observe, ok := ctx.Value(bootstrapSnapshotObserverKey{}).(func(context.Context, bool)); ok {
		observe(ctx, open)
	}
}

// SetResidentImageWaitCapForTesting changes the shared build wait for a non-parallel test.
func SetResidentImageWaitCapForTesting(t testing.TB, wait time.Duration) {
	if !testing.Testing() {
		panic("resident image wait fixture used outside a test")
	}
	previous := residentImageWaitCap
	residentImageWaitCap = wait
	t.Cleanup(func() { residentImageWaitCap = previous })
}

// HoldWorkspaceCatalogForTesting keeps the catalog busy until release.
func (s *SQLiteStore) HoldWorkspaceCatalogForTesting() func() {
	if !testing.Testing() {
		panic("workspace catalog fixture used outside a test")
	}
	s.mu.Lock()
	return s.mu.Unlock
}

// SetDefaultViewerForTesting selects this test server's viewer until cleanup.
func (s *SQLiteStore) SetDefaultViewerForTesting(t testing.TB, viewer domain.User) {
	if !testing.Testing() {
		panic("default viewer fixture used outside a test")
	}
	t.Helper()
	s.mu.Lock()
	previous := s.viewer
	s.viewer = viewer
	s.mu.Unlock()
	t.Cleanup(func() {
		s.mu.Lock()
		s.viewer = previous
		s.mu.Unlock()
	})
}

func (s *SQLiteStore) ForgetInstalledMetadataRevisionForTesting(workspace string) error {
	if !testing.Testing() || s == nil {
		return ErrBoundedMetadataCoverage
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetCopyRevisionLocked(workspace)
	return nil
}

// ReloadWorkspaceFromSQLForTesting exercises the full serving loader without
// changing the shared revision observed by other stores in a differential.
func (s *SQLiteStore) ReloadWorkspaceFromSQLForTesting(ctx context.Context, workspace string) error {
	if !testing.Testing() || s == nil || !s.BoundedMetadataEnabled() {
		return ErrBoundedMetadataCoverage
	}
	return s.ReloadWorkspace(context.WithValue(ctx, coldReloadFullKey{}, true), workspace)
}

// InstallLegacyDocumentsForTesting uses the pre-migration loader's document
// normalization to reproduce the view of an older replica.
func (s *SQLiteStore) InstallLegacyDocumentsForTesting(ctx context.Context, workspace string) error {
	if !testing.Testing() || s == nil || !s.BoundedMetadataEnabled() {
		return ErrBoundedMetadataCoverage
	}
	data, err := s.coldReceiver().loadWorkspaceState(ctx, workspace)
	if err != nil {
		return err
	}
	return s.EditInstalledMetadataFixtureForTesting(ctx, workspace, []string{"documents"}, func(view *domain.Bootstrap) {
		view.Documents = data.Documents
	})
}

// EditInstalledMetadataFixtureForTesting supplies native shapes that the
// serving SQL format cannot represent. It edits only this replica's fixture.
func (s *SQLiteStore) EditInstalledMetadataFixtureForTesting(ctx context.Context, workspace string, fields []string, edit func(*domain.Bootstrap)) error {
	if !testing.Testing() || s == nil || !s.BoundedMetadataEnabled() {
		return ErrBoundedMetadataCoverage
	}
	source, err := s.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		return err
	}
	defer source.Release()
	data, err := source.Select(ctx, MetadataRecordScope{Fields: fields}, 32<<20)
	if err != nil {
		return err
	}
	edit(&data)
	target := reflect.ValueOf(data)
	next, err := source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if !slices.Contains(fields, name) {
			return metadataAggregateStoredNode{value: node}, false, nil
		}
		index, _, _ := metadataLogicalField(name)
		value := target.Field(index)
		// Preserve User.Via in record slices. Other fields are complete
		// replacements and can include map keys absent from the base.
		if value.Kind() == reflect.Slice && value.Type().Elem().Kind() == reflect.Struct {
			return legacyMetadataWriteNative{base: node, value: value}, true, nil
		}
		return metadataAggregateNativeNode{value: value}, true, nil
	})
	if err != nil {
		return err
	}
	s.installMetadataLogicalSource(workspace, next)
	s.metadataResidency.forgetColdImage(workspace)
	return nil
}

type documentEventWorkKey struct{}

// ObserveDocumentEventWorkForTesting reports the last revision offload
// admission for this document. Both callbacks run under the budget mutex.
func (s *SQLiteStore) ObserveDocumentEventWorkForTesting(documentID string) func() (requested int, refused bool) {
	if !testing.Testing() || s.metadataResidency == nil {
		return func() (int, bool) { return 0, false }
	}
	b := s.metadataResidency.work
	var requested int
	var refused bool
	observe := func(ctx context.Context, bytes int, denied bool) {
		if ctx.Value(documentEventWorkKey{}) == documentID {
			requested, refused = bytes, denied
		}
	}
	b.mu.Lock()
	b.observeAdmission = &observe
	b.mu.Unlock()
	return func() (int, bool) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.observeAdmission == &observe {
			b.observeAdmission = nil
		}
		return requested, refused
	}
}

// FillDirectoryIndexForTesting reserves the remaining space before a frame is first read.
func FillDirectoryIndexForTesting(t testing.TB) func() {
	fill := directoryIndexLimit - directoryIndexBytes.Load()
	if !testing.Testing() || !reserveMetadataLogicalBytes(&directoryIndexBytes, fill, directoryIndexLimit) {
		t.Fatal("could not fill the directory index")
	}
	return func() { directoryIndexBytes.Add(-fill) }
}

// ObserveMetadataWorkForTesting reports snapshot requests under the budget
// mutex, before admission. Stop observing before reading the collected counts.
func (s *SQLiteStore) ObserveMetadataWorkForTesting(visit func(held, requested int, refused bool)) func() {
	if !testing.Testing() || s.metadataResidency == nil {
		return func() {}
	}
	b := s.metadataResidency.work
	observe := func(_ context.Context, bytes int, denied bool) { visit(b.used, bytes, denied) }
	b.mu.Lock()
	previous := b.observeAdmission
	b.observeAdmission = &observe
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.observeAdmission == &observe {
			b.observeAdmission = previous
		}
	}
}

func (s *SQLiteStore) MetadataWorkUsedForTesting() int {
	if !testing.Testing() || s == nil || s.metadataResidency == nil {
		return 0
	}
	work := s.metadataResidency.work
	work.mu.Lock()
	defer work.mu.Unlock()
	return work.used
}

// MetadataWorkPeakForTesting returns the highest admitted metadata work
// since the previous call and restarts the measurement from the current use.
func (s *SQLiteStore) MetadataWorkPeakForTesting() int {
	if !testing.Testing() || s == nil || s.metadataResidency == nil {
		return 0
	}
	work := s.metadataResidency.work
	work.mu.Lock()
	defer work.mu.Unlock()
	peak := work.peak
	work.peak = work.used
	return peak
}

// LowerMetadataOperationWorkForTesting models a smaller per-record limit
// without changing the shared admission pool or rewriting existing records.
func LowerMetadataOperationWorkForTesting(t testing.TB, limit int) {
	if !testing.Testing() || limit <= 0 || limit >= metadataWorkBytes() {
		panic("invalid metadata operation limit fixture")
	}
	previous := metadataOperationWorkBytes.Swap(int64(limit))
	t.Cleanup(func() { metadataOperationWorkBytes.Store(previous) })
}

// SetMetadataWorkLimitForTesting replaces the metadata work limit until the
// returned restore runs.
func (s *SQLiteStore) SetMetadataWorkLimitForTesting(limit int) func() {
	if !testing.Testing() || s == nil || s.metadataResidency == nil {
		return func() {}
	}
	work := s.metadataResidency.work
	work.mu.Lock()
	previous := work.limit
	work.limit = limit
	work.mu.Unlock()
	return func() {
		work.mu.Lock()
		work.limit = previous
		work.mu.Unlock()
	}
}

func (r *ResourceRead) SourceRetainedForTesting() bool {
	if !testing.Testing() || r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.closed && r.source != nil
}

// SetReloadBeforeInstallForTesting pauses a prepared reload before its final check.
func SetReloadBeforeInstallForTesting(t testing.TB, hook func()) {
	if !testing.Testing() {
		panic("reload fixture outside a test")
	}
	old := residentReloadBeforeInstall.Swap(&hook)
	t.Cleanup(func() { residentReloadBeforeInstall.Store(old) })
}

var refreshWaitObserver atomic.Pointer[func(context.Context)]

// ObserveRefreshWaitForTesting reports a refresh that has released the build slot.
func ObserveRefreshWaitForTesting(t testing.TB) <-chan context.Context {
	if !testing.Testing() {
		panic("refresh fixture outside a test")
	}
	wait := make(chan context.Context, 1)
	hook := func(ctx context.Context) {
		select {
		case wait <- ctx:
		default:
		}
	}
	old := refreshWaitObserver.Swap(&hook)
	t.Cleanup(func() { refreshWaitObserver.Store(old) })
	return wait
}

type pointCascadeKey struct{}

// WithPointCascadeForTesting keeps the single-record SQL for comparison.
func WithPointCascadeForTesting(ctx context.Context) context.Context {
	if !testing.Testing() {
		return ctx
	}
	return context.WithValue(ctx, pointCascadeKey{}, true)
}

type labelPointReadsKey struct{}

// WithLabelPointReadsForTesting selects the original per-record reference reads.
func WithLabelPointReadsForTesting(ctx context.Context) context.Context {
	return context.WithValue(ctx, labelPointReadsKey{}, testing.Testing())
}
