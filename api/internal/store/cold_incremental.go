package store

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// Incremental COLD publication (bounded metadata on).
//
// After a COLD legacy write committed, the parent's installed image of the
// workspace used to be reloaded from SQL in full while the shared write lock
// was held (seconds at scale; HOT writers queued behind it). The image is a
// pure function of the workspace_states root (its inline
// fields and the collection manifest) and the workspace's canonical
// workspace_metadata_records rows, plus the independent project children
// in compact phases (see project_split_incremental.go). Journal triggers
// bump record_versions for every row they change, whoever writes it (this server,
// a peer, an untracked writer), and bounded metadata requires the journal.
//
// So the publication compares two states of those inputs, read under the
// shared write lock:
//
//   - before (coldPublishState, taken when the COLD write took the lock): the
//     stored stamp, the journal generation, the root's occurrences of every
//     field and its manifest, and every canonical row's (order, version);
//   - after (the same, read after the write committed, in the snapshot the
//     publication then reads its records from).
//
// before is taken only when the installed generation is exact at the stored
// stamp (revision known, not behind, equal to SQL's), so the installed image
// is the reload of before. A field whose root occurrences, manifest entry and
// rows (keys, orders, versions) are all unchanged has the same raw value in
// after; when none of its normalization dependencies changed either, its
// installed value is the one a reload of after produces, and the publication
// shares it. Every other field is produced from after by the reload's own
// code: the raw recovery of that field (readRawMetadataLogicalSourcePart) and
// the original normalizer (field), with the normalizer's cross-record index
// built from the raw dependency fields it reads. A field whose own rows are
// all that changed is patched: its unchanged items are copied frame for frame
// from the installed field, its changed rows are decoded, staged and
// normalized exactly as the reload does, in the reload's order.
//
// Anything the comparison cannot show exact falls back to the full reload:
// no exact installed generation when the write took the lock (a peer commit
// since the image's revision, a behind marker, an unknown stamp), a journal
// that is not capturing or changed generation, a changed manifest
// presence, a replaced workspace, a generation the writer installed itself,
// a rename (also keys), and any error. TestColdIncrementalPublication* prove
// the result equals a fresh reload after each of many COLD legacy writers.

// coldPublishRootBytes bounds the root a publication compares (larger roots
// reload in full).
const coldPublishRootBytes = 16 << 20

// coldPublishRecord is one canonical row's state.
type coldPublishRecord struct {
	order    int64
	version  int64 // -1: no record_versions row (never changed while captured)
	physical bool  // SQLite: the key is stored as a BLOB
}

// coldPublishState is one snapshot of a workspace's metadata inputs.
type coldPublishState struct {
	workspace     string
	fieldVersions map[string]int64
	journal       *recordFenceJournal
	projectPhase  int
	stamp         copyStamp
	generation    string
	records       map[string]map[string]coldPublishRecord
	occurrences   map[string][]byte
	manifest      map[string]string
	manifestRows  bool
}

// coldPublishBase is the state the installed generation (source) is exact at.
type coldPublishBase struct {
	workspace    string
	source       *metadataLogicalSource
	state        *coldPublishState
	projectLinks initiativeProjectLinks

	// Set only for an optimistic reload. An independent snapshot can still
	// use its retained base after the live installation changes.
	stillInstalled func() bool
	// Permit bounded journal paging and pending-numbering checks during
	// optimistic catch-up. Only peers may refresh the policy alone.
	boundedCatchUp bool
	repair         bool
	privateBuild   bool
	peerPolicy     bool
	peerRetry      *projectPeerRetry
	projectHistory bool
	historyFloor   copyStamp
	// A previously current directory may become stale in place during a scan.
	watchProjectInvalidation bool
	queuedBoundary           *coldPublishState
}

func (b *coldPublishBase) release() {
	if b != nil && b.source != nil {
		b.source.Release()
		b.source = nil
	}
}

var errColdPublishInexact = errors.New("cold publication cannot be shown exact")
var errColdJournalChanged = coldPublishInexact("journal generation changed")

func coldPublishInexact(reason string) error {
	return fmt.Errorf("%w: %s", errColdPublishInexact, reason)
}

// Publication counters (load measurement).
var (
	coldPublishIncrementals, coldPublishIncrementalNanos atomic.Int64
	coldPublishFulls, coldPublishFullNanos               atomic.Int64
	coldPublishUnchanged                                 atomic.Int64
	coldPublishBaseNanos                                 atomic.Int64
	coldPublishFallbackReasons                           sync.Map // string -> *atomic.Int64
)

func noteColdPublishFallback(reason string) {
	slog.Info("bounded metadata: COLD publication reloads in full", "reason", reason)
	if i := strings.IndexByte(reason, ':'); i > 0 {
		reason = reason[:i]
	}
	counter, _ := coldPublishFallbackReasons.LoadOrStore(reason, new(atomic.Int64))
	counter.(*atomic.Int64).Add(1)
}

// coldPublishFieldPlans counts, per field, the incremental publications that
// patched or rebuilt it (tests).
var coldPublishFieldPlans sync.Map // string -> *[2]atomic.Int64

func noteColdPublishPlan(plan *coldPublishPlan) {
	note := func(name string, which int) {
		counters, _ := coldPublishFieldPlans.LoadOrStore(name, new([2]atomic.Int64))
		counters.(*[2]atomic.Int64)[which].Add(1)
	}
	for name := range plan.patch {
		note(name, 0)
	}
	for name := range plan.rebuild {
		note(name, 1)
	}
}

// ColdPublishFieldPlansForTesting reports per field how many incremental
// publications patched ([0]) or rebuilt ([1]) it.
func ColdPublishFieldPlansForTesting() map[string][2]int64 {
	result := map[string][2]int64{}
	coldPublishFieldPlans.Range(func(key, value any) bool {
		counters := value.(*[2]atomic.Int64)
		result[key.(string)] = [2]int64{counters[0].Load(), counters[1].Load()}
		return true
	})
	return result
}

// ColdPublishFallbacksForTesting reports the full-reload fallbacks of COLD
// publications by reason.
func ColdPublishFallbacksForTesting() map[string]int64 {
	result := map[string]int64{}
	coldPublishFallbackReasons.Range(func(key, value any) bool {
		result[key.(string)] = value.(*atomic.Int64).Load()
		return true
	})
	return result
}

// ColdPublishCountsForTesting reports incremental and full COLD publications.
func ColdPublishCountsForTesting() (incremental, full, unchanged int64) {
	return coldPublishIncrementals.Load(), coldPublishFulls.Load(), coldPublishUnchanged.Load()
}

// coldIncrementalDisabled turns the incremental path off (tests compare it
// with the full reload).
var coldIncrementalDisabled atomic.Bool

// SetColdIncrementalPublicationForTesting enables (the default) or disables
// incremental COLD publication.
func SetColdIncrementalPublicationForTesting(enabled bool) {
	coldIncrementalDisabled.Store(!enabled)
}

var coldPublishFieldNames = sync.OnceValue(func() []string {
	t := reflect.TypeFor[domain.Bootstrap]()
	names := []string{}
	for i := 0; i < t.NumField(); i++ {
		if name := jsonFieldName(t.Field(i)); name != "-" {
			names = append(names, name)
		}
	}
	return names
})

// coldPublishBaseFields are the normalizer's base (newMetadataLogicalNormalizer).
// The base uses workspaceSettings only to normalize workspaceSettings itself,
// so it needs the raw value only when that field is rebuilt.
// The viewer is read only for
// initiatives (normalize defaults an initiative's creator to it, and the
// normalizer's index looks the viewer up among users), a dependency below;
// workspace and viewerRole are read by no other field's normalization.
var coldPublishBaseFields = []string{"workspace", "viewer", "viewerRole"}

// coldPublishDependencies are the raw fields the normalizer's index reads for
// a field's records (metadataLogicalNormalizer.record and missing). "projects"
// is read only for label counts there.
var coldPublishDependencies = map[string][]string{
	"members":                 {"users"},
	"initiatives":             {"users", "viewer"},
	"projectUpdates":          {"users"},
	"initiativeUpdates":       {"users"},
	"comments":                {"users"},
	"activities":              {"users"},
	"notifications":           {"users"},
	"userSettings":            {"users"},
	"notificationPreferences": {"users"},
	"projects":                {"users", "projectStatuses", "issues"},
	"teamSettings":            {"teams", "states"},
	"cycleSettings":           {"teams", "states"},
	"issues":                  {"issues", "labels", "projects", "initiatives"},
	"labels":                  {"projects", "initiatives", "issues"},
}

// coldPublishUnpatchable normalize with the item's ordinal, synthesize missing
// items or keep a stored aggregate: they are rebuilt, never patched.
var coldPublishUnpatchable = map[string]bool{
	"issues": true, "projectStatuses": true, "releasePipelines": true,
	"userSettings": true, "notificationPreferences": true, "teamSettings": true,
	"integrationDeliveries": true, "integrationConnections": true,
}

// captureColdPublishBase reads the state the installed generation of
// workspace is exact at, when it is. The caller holds the write lock. It
// returns nil (and the reason) when the publication must reload in full.
func (s *SQLiteStore) captureColdPublishBase(ctx context.Context, workspace string) (*coldPublishBase, string) {
	if coldIncrementalDisabled.Load() || s.metadataResidency == nil {
		return nil, "disabled"
	}
	started := time.Now()
	defer func() { coldPublishBaseNanos.Add(int64(time.Since(started))) }()
	r := s.metadataResidency
	r.mu.Lock()
	source := r.logical[workspace]
	var err error
	if source == nil {
		err = coldPublishInexact("no installed generation")
	} else {
		err = source.Retain()
	}
	r.mu.Unlock()
	if err != nil {
		return nil, err.Error()
	}
	key := coldLabelCacheKey{r, workspace}
	known, haveKnown := knownColdPublication(key)
	fromKnown := func() *coldPublishBase {
		// A publication's own generation (retained) and the state it was
		// produced from: the next comparison includes every commit since,
		// whatever generations HOT writers installed in between.
		coldPublishBaseKnown.Add(1)
		return &coldPublishBase{workspace: workspace, source: known.source, state: known.state}
	}
	if haveKnown && known.source == source {
		source.Release()
		return fromKnown(), ""
	}
	base := &coldPublishBase{workspace: workspace, source: source}
	stamp := source.Stamp()
	reason := ""
	if stamp.revision < 0 || source.behind.Load() {
		reason = "installed generation not exact"
	} else {
		var tx *sqlTx
		ctx = context.WithoutCancel(ctx)
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err == nil {
			defer tx.Rollback()
			base.state, err = s.readColdPublishState(ctx, tx, workspace)
		}
		switch {
		case err != nil:
			reason = "base read: " + err.Error()
		case base.state.stamp != stamp:
			// A peer (or an untracked writer) committed since the image's revision.
			reason = "installed generation behind"
		}
	}
	if reason == "" {
		if haveKnown {
			known.source.Release()
		}
		return base, ""
	}
	base.release()
	if haveKnown {
		return fromKnown(), ""
	}
	return nil, reason
}

// coldPublishReloadState reads, in the snapshot tx a full reload read source
// from, the state source is exact at (nil when it cannot be compared: the
// incremental path is off, the journal is not capturing, a large root).
func (s *SQLiteStore) coldPublishReloadState(ctx context.Context, tx *sqlTx, workspace string, source *metadataLogicalSource) *coldPublishState {
	if s.metadataResidency == nil || source == nil {
		return nil
	}
	if coldIncrementalDisabled.Load() {
		s.pinRecoveredProjectBoundary(ctx, tx, workspace, source)
		return nil
	}
	started := time.Now()
	defer func() { coldPublishBaseNanos.Add(int64(time.Since(started))) }()
	// Only recovery has proved complete ownership and expanded every
	// compact project. A stamp-only capture cannot introduce this base.
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil || source.Stamp() != stamp {
		return nil
	}
	state, err := s.readColdPublishStateWithStamp(ctx, tx, workspace, stamp, nil, nil)
	if err != nil || state.stamp != source.Stamp() {
		s.pinRecoveredProjectBoundary(ctx, tx, workspace, source)
		if err != nil && !errors.Is(err, errColdPublishInexact) {
			slog.Info("bounded metadata: reloaded generation not kept as the COLD publication base", "workspace", workspace, "error", err)
		}
		return nil
	}
	source.pinProjectBoundary(state)
	return state
}

// Reloads of the installed generation (peer commits, a writer's stale base,
// a COLD publication's fallback): incremental from the known publication, or
// in full.
var (
	residentReloadIncrementals, residentReloadIncrementalNanos atomic.Int64
	residentReloadFulls, residentReloadFullNanos               atomic.Int64
)

// coldReloadFullKey marks a reload whose caller already tried the known
// publication (a COLD publication's fallback).
type coldReloadFullKey struct{}

// A foreground retry can share the incremental reload without starting a
// full workspace recovery when there is no usable publication base.
func (s *SQLiteStore) tryRefreshKnownMetadataSource(ctx context.Context, workspace string) bool {
	if s.metadataResidency == nil || !s.metadataResidency.requireCoverage {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	installed, _ := s.reloadKnownPublication(ctx, workspace)
	return installed
}

// refreshWithoutWaitKey marks a refresh that must not queue for a lock
// (tryRefreshKnownMetadataSourceNow).
type refreshWithoutWaitKey struct{}

// tryRefreshKnownMetadataSourceNow is tryRefreshKnownMetadataSource for a
// reader that must not wait behind writers: it refreshes only while no
// writer and no other refresh holds the lock, and installs only if the write
// lock is still free when its delta is ready. It never queues, so it does not
// change the order in which queued writers and reloads take the lock.
func (s *SQLiteStore) tryRefreshKnownMetadataSourceNow(ctx context.Context, workspace string) error {
	if s.metadataResidency == nil || !s.metadataResidency.requireCoverage {
		return errMutationCopyStale
	}
	// Writers hold the lock: the delta could not be installed now.
	if !s.writeMu.TryLock() {
		return errMutationCopyStale
	}
	s.writeMu.Unlock()
	return s.reloadPublication(context.WithValue(ctx, refreshWithoutWaitKey{}, true), workspace, false)
}

// reloadKnownPublication prepares the peer's delta without holding writeMu.
// Concurrent local installs or a newer peer stamp invalidate the result.
func (s *SQLiteStore) reloadKnownPublication(ctx context.Context, workspace string) (installed, raced bool) {
	err := s.reloadPublication(ctx, workspace, false)
	return err == nil, errors.Is(err, errResidentReloadRace)
}

// Keep the reason a preparation failed. A writer must propagate SQL, budget
// and admission errors and cannot turn an install race into a full recovery.
func (s *SQLiteStore) reloadPublication(ctx context.Context, workspace string, writer bool) error {
	r := s.metadataResidency
	if coldIncrementalDisabled.Load() || ctx.Value(coldReloadFullKey{}) != nil {
		return errMutationCopyStale
	}
	role := "incremental"
	if writer {
		role = reloadBuildRole(ctx, "writer")
	} else if ctx.Value(documentSaveCatchUpKey{}) == workspace {
		role = "document"
	}
	var unlock func()
	if ctx.Value(refreshWithoutWaitKey{}) != nil {
		var free bool
		if ctx, unlock, free = r.reloadBuilds.tryReload(ctx, workspace, role); !free {
			return errMutationCopyStale
		}
	} else {
		var err error
		trace := workspaceReloadTrace(ctx)
		var queued time.Time
		if trace != nil {
			queued = time.Now()
		}
		ctx, unlock, err = r.reloadBuilds.acquireReload(ctx, workspace, role)
		if trace != nil {
			trace.BuildWait += time.Since(queued)
		}
		if err != nil {
			return err
		}
	}
	defer unlock()
	return s.reloadPublicationInSlot(ctx, workspace, writer, false)
}

// The caller owns the workspace's build slot, not writeMu.
func (s *SQLiteStore) reloadPublicationInSlot(ctx context.Context, workspace string, writer, peer bool) error {
	attempts := 2
	if peer {
		// Use the third attempt here, still in the same build slot, so no
		// directory scan needs the writer lock.
		attempts++
	}
	if ctx.Value(refreshWithoutWaitKey{}) != nil {
		attempts = 1
	}
	// A writer can invalidate a prepared delta while it waits to install.
	// Writer refreshes never fall through to the locked reload.
	trace := workspaceReloadTrace(ctx)
	var retry *projectPeerRetry
	if peer && attempts > 1 {
		retry = &projectPeerRetry{}
	}
	for attempt := range attempts {
		if peer && attempt == attempts-1 {
			ctx = withLastPeerBuild(ctx)
		}
		err := s.prepareAndInstallRetry(ctx, workspace, peer, writer, retry)
		if writer && errors.Is(err, errColdJournalChanged) {
			// A new journal generation invalidates every old record version.
			// Only a validated, optimistic snapshot can bridge that gap.
			if handled, fullErr := s.reloadResidentWorkspaceOptimistic(ctx, workspace); handled {
				err = fullErr
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.Is(err, errResidentReloadRace) {
			return err
		}
		if ctx.Value(queuedReloadKey{}) == true {
			ctx = context.WithValue(ctx, queuedReloadKey{}, false)
		}
		if trace != nil {
			trace.DeltaRaces++
		}
	}
	return errResidentReloadRace
}

func (s *SQLiteStore) tryReloadKnownPublication(ctx context.Context, workspace string, peer bool) error {
	return s.prepareAndInstallKnown(ctx, workspace, peer, false)
}

// Set only at initialization in load-test builds.
var observeDeltaRefusal func(err error, peer, writer bool)

func (s *SQLiteStore) prepareAndInstallKnown(ctx context.Context, workspace string, peer, writer bool) error {
	return s.prepareAndInstallRetry(ctx, workspace, peer, writer, nil)
}

func (s *SQLiteStore) prepareAndInstallRetry(ctx context.Context, workspace string, peer, writer bool, retry *projectPeerRetry) error {
	r := s.metadataResidency
	known, ok := knownColdPublication(coldLabelCacheKey{r, workspace})
	if !ok {
		return errMutationCopyStale
	}
	defer known.source.Release()
	return s.installFromPublication(ctx, workspace, peer, writer, retry, known, nil)
}

func (s *SQLiteStore) installFromPublication(ctx context.Context, workspace string, peer, writer bool, retry *projectPeerRetry, known coldPublishKnown, full *fullReloadRetry) error {
	r := s.metadataResidency
	r.mu.Lock()
	base := r.logical[workspace]
	if base == nil || base.Retain() != nil {
		r.mu.Unlock()
		return errMutationCopyStale
	}
	baseStamp, baseHead, baseBehind := r.stamps[workspace], r.applied[workspace], base.behind.Load()
	r.mu.Unlock()
	defer base.Release()
	stillInstalled := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.logical[workspace] == base && r.stamps[workspace] == baseStamp && r.applied[workspace] == baseHead &&
			(full == nil || base.behind.Load() == baseBehind)
	}
	trace := workspaceReloadTrace(ctx)
	started := time.Now()
	// An editor can also prove a paged interval from the last certified
	// source. A repair can retain that prefix without using peer policy.
	editor := ctx.Value(documentSaveCatchUpKey{}) == workspace
	repair := editor && ctx.Value(refreshWithoutWaitKey{}) != nil
	b := &coldPublishBase{
		workspace: workspace, source: known.source, state: known.state, stillInstalled: stillInstalled,
		boundedCatchUp: peer || writer || editor, peerPolicy: peer, peerRetry: retry,
		repair: repair, privateBuild: known.buildOnly,
	}
	if full != nil {
		if base != full.base || baseStamp != full.stamp || baseHead != full.head || baseBehind != full.behind {
			return errMutationCopyStale
		}
		b.historyFloor = full.floor
	}
	// Only a peer that owns the optimistic build slot may derive a
	// replacement from stale history. A direct policy check cannot.
	peerRefresh := peer && !writer && retry != nil && peerInstall(ctx)
	watchWriter := writer && !peer && full == nil && ctx.Value(archiveCheckpointKey{}) == nil
	if (writer && !peer && baseBehind || watchWriter || peerRefresh) && !editor && r.requireCoverage && !known.buildOnly &&
		ctx.Value(refreshWithoutWaitKey{}) == nil && ctx.Value(authorizationSnapshotKey{}) == nil &&
		ctx.Value(metadataRecordScopeKey{}) == nil && !workspaceReadPinned(ctx) {
		if baseBehind {
			b.allowProjectHistory(base, baseStamp, baseHead)
			if b.projectHistory {
				// Require a strictly newer, complete image. Neither a policy-only
				// update nor a cursor from a prior peer attempt can certify it.
				b.peerPolicy, b.peerRetry = false, nil
			}
		} else if base == known.source && known.state.projectPhase == projectSplitComplete && (peerRefresh || b.exactProjectBase()) {
			b.watchProjectInvalidation = full == nil && ctx.Value(archiveCheckpointKey{}) == nil
			// A missed install can invalidate the same directory in place.
			// Discard this scan and let the next bounded attempt prove the
			// history in a fresh transaction. Keep the install checks intact.
			b.stillInstalled = func() bool { return stillInstalled() && !base.behind.Load() }
		}
	}
	if ctx.Value(queuedReloadKey{}) == true && full == nil && !known.buildOnly && base == known.source &&
		!baseBehind && r.requireCoverage && (peerRefresh || watchWriter || editor && !peer && !writer) {
		b.queuedBoundary = s.queuedProjectBoundary(ctx, b, baseStamp, baseHead)
	}
	markBuildPhase(ctx, "delta.prepare")
	prepared, err := s.prepareColdPublication(ctx, b)
	if trace != nil {
		trace.DeltaAttempts++
		trace.DeltaBuild += time.Since(started)
	}
	if err != nil || prepared == nil {
		if repair && errors.Is(err, errColdPublishInexact) && !stillInstalled() {
			return errResidentReloadRace
		}
		if err != nil && observeDeltaRefusal != nil {
			observeDeltaRefusal(err, peer, writer)
		}
		return err
	}
	defer prepared.close()
	if repair && trace != nil && !trace.RepairAdvanced {
		// A successful swap can also discard a displaced candidate. Count
		// only this build becoming the installed or private derivation base.
		defer func() {
			coldPublishKnownMu.Lock()
			now := coldPublishKnownStates[coldLabelCacheKey{r, workspace}]
			trace.RepairAdvanced = now != known && now.state == prepared.state
			coldPublishKnownMu.Unlock()
		}()
	}
	if hook := residentReloadBeforeInstall.Load(); hook != nil {
		(*hook)()
	}
	// The completed peer snapshot may still be useful for derivation.
	// Never wait for the install lock to save a private prefix.
	checkpoint := ctx.Value(archiveCheckpointKey{}) != nil
	if (peer || repair) && full == nil && !checkpoint && prepared.previousBoundary == nil && prepared.state.projectPhase >= projectSplitCompact && !stillInstalled() {
		err := s.retainRacedProjectPrefix(ctx, coldLabelCacheKey{r, workspace}, known, prepared)
		if trace != nil && errors.Is(err, errResidentReloadRace) {
			trace.RaceInstall++
		}
		return err
	}
	var stamp copyStamp
	var head int64
	var generation string
	// A repair probes off lock. A local handoff during the probe also
	// limits it to private progress, even if the lock is free again.
	releases := s.writeMu.releases.Load()
	if repair {
		stamp, head, generation, err = s.readPublicationStamp(ctx, workspace, prepared.state.stamp.workspaceID, prepared)
		if err != nil {
			return err
		}
	}
	markBuildPhase(ctx, "delta.install-wait")
	started = time.Now()
	if ctx.Value(refreshWithoutWaitKey{}) != nil {
		locked := s.writeMu.TryLock()
		if !locked || repair && releases != s.writeMu.releases.Load() {
			if locked {
				s.writeMu.Unlock()
			}
			state := prepared.state
			prefix := coldPublishBase{workspace: workspace, source: prepared.source, state: state}
			if repair && !checkpoint && full == nil && prepared.previousBoundary == nil && ctx.Err() == nil &&
				generation != "" && generation == state.generation && head >= prepared.head &&
				stamp.workspaceID == state.stamp.workspaceID && stamp.revision >= state.stamp.revision &&
				(state.projectPhase < projectSplitCompact || prefix.exactProjectBase() && state.journal.head == prepared.head) {
				advanceColdBuildBase(coldLabelCacheKey{r, workspace}, known, prepared)
			}
			return errMutationCopyStale
		}
	} else if err := s.writeMu.LockInstall(ctx, reloadInstallKey{workspace, prepared.state.stamp}); err != nil {
		return err
	}
	markBuildPhase(ctx, "delta.install")
	defer s.writeMu.Unlock()
	if trace != nil {
		trace.InstallWait += time.Since(started)
	}
	if !stillInstalled() {
		if trace != nil {
			trace.RaceInstall++
		}
		return errResidentReloadRace
	}
	if !repair {
		stamp, head, generation, err = s.readPublicationStamp(ctx, workspace, prepared.state.stamp.workspaceID, prepared)
		if err != nil {
			return err
		}
	}
	if generation == "" || generation != prepared.state.generation || head < prepared.head {
		if trace != nil {
			trace.RaceBoundary++
		}
		return errResidentReloadRace
	}
	older := stamp != prepared.state.stamp && s.canInstallOlderBuild(ctx, workspace, base, baseBehind, prepared.state, prepared.head, stamp)
	if stamp != prepared.state.stamp && !older {
		if trace != nil {
			trace.RaceRevision++
		}
		if full == nil && !checkpoint && prepared.previousBoundary == nil && ctx.Err() == nil && stamp.workspaceID == prepared.state.stamp.workspaceID && stamp.revision > prepared.state.stamp.revision {
			key := coldLabelCacheKey{r, workspace}
			if peer || repair {
				advanceColdBuildBase(key, known, prepared)
			} else if writer && !editor {
				retainWriterProjectPrefix(ctx, key, known, prepared, base, baseStamp, baseHead, baseBehind)
			}
		}
		return errResidentReloadRace
	}
	// The SQL stamp certifies the prepared metadata. The journal may have
	// sequenced other records meanwhile. Keep the head we actually captured.
	prepared.journalAdvanced = head > prepared.head
	if err := ctx.Err(); err != nil {
		return err
	}
	if prior := prepared.previousBoundary; prior != nil {
		if older || base.projectBoundary.Load() != prior || base.behind.Load() || base.Stamp() != stamp || head != prepared.head {
			if trace != nil {
				trace.RaceInstall++
			}
			return errResidentReloadRace
		}
		if err := s.installResidentPolicy(workspace, prepared.policy, stamp, head, prepared.cost); err != nil {
			return err
		}
		base.projectBoundary.CompareAndSwap(prior, prepared.state)
	} else if err := prepared.install(s, workspace); err != nil {
		return err
	}
	if older {
		s.keepMissedCommit(workspace, base)
	}
	residentReloadIncrementals.Add(1)
	residentReloadIncrementalNanos.Add(int64(time.Since(prepared.started)))
	return nil
}

var residentReloadBeforeInstall atomic.Pointer[func()]

// A later SQL revision invalidates installation but leaves the writer's
// verified snapshot usable as a private input to a new interval proof.
// A local commit may have installed during the final SQL probe.
func retainWriterProjectPrefix(ctx context.Context, key coldLabelCacheKey, known coldPublishKnown, p *preparedColdPublication, base *metadataLogicalSource, stamp copyStamp, head int64, behind bool) {
	r := key.residency
	if !r.requireCoverage || ctx.Value(refreshWithoutWaitKey{}) != nil || ctx.Value(authorizationSnapshotKey{}) != nil ||
		workspaceReadPinned(ctx) || ctx.Value(metadataRecordScopeKey{}) != nil {
		return
	}
	// A point write can install an incomplete source. Only the known
	// directory and its successor prove the contents of this prefix.
	prior := coldPublishBase{workspace: key.workspace, source: known.source, state: known.state}
	prefix := coldPublishBase{workspace: key.workspace, source: p.source, state: p.state}
	if !prefix.exactProjectBase() || p.state.journal.head != p.head || p.state.stamp.workspaceID == "" ||
		base.Stamp().workspaceID != p.state.stamp.workspaceID || !metadataStampPrecedes(known.state.stamp, p.state.stamp) ||
		known.state.generation != p.state.generation {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.logical[key.workspace] != base || r.stamps[key.workspace] != stamp || r.applied[key.workspace] != head ||
		base.behind.Load() != behind || !prior.exactProjectBase() || ctx.Err() != nil {
		return
	}
	advanceColdBuildBase(key, known, p)
}

// reloadResidentWorkspaceFromKnown brings the installed generation of
// workspace to SQL's state from its known publication (the generation and the
// state it is exact at) and the records changed since, as an incremental COLD
// publication does. It reports whether it did (or found the generation
// exact); otherwise the caller reloads in full. The caller holds the write
// lock.
func (s *SQLiteStore) reloadResidentWorkspaceFromKnown(ctx context.Context, workspace string) bool {
	if coldIncrementalDisabled.Load() || s.metadataResidency == nil || ctx.Value(coldReloadFullKey{}) != nil {
		return false
	}
	known, ok := knownColdPublication(coldLabelCacheKey{s.metadataResidency, workspace})
	if !ok {
		return false
	}
	started := time.Now()
	base := &coldPublishBase{workspace: workspace, source: known.source, state: known.state}
	defer base.release()
	unchanged, err := s.publishColdIncrementalLocked(ctx, base)
	if err != nil {
		reason := err.Error()
		if !errors.Is(err, errColdPublishInexact) {
			slog.Warn("bounded metadata: incremental reload failed; reloading in full", "workspace", workspace, "error", err)
			reason = "error"
		} else {
			reason = strings.TrimPrefix(reason, errColdPublishInexact.Error()+": ")
		}
		noteColdPublishFallback("reload " + reason)
		return false
	}
	if !unchanged {
		residentReloadIncrementals.Add(1)
		residentReloadIncrementalNanos.Add(int64(time.Since(started)))
	}
	return true
}

// coldPublishKnown retains an exact snapshot for incremental derivations.
// It need not be the installed generation.
type coldPublishKnown struct {
	source    *metadataLogicalSource
	state     *coldPublishState
	buildOnly bool
}

// A newer peer commit invalidates installation without invalidating the
// repeatable snapshot we just derived. Reuse its directory on the next
// attempt. Never change the visible source, policy or journal head here.
func advanceColdBuildBase(key coldLabelCacheKey, previous coldPublishKnown, p *preparedColdPublication) {
	if p.state.stamp.revision <= previous.state.stamp.revision {
		return
	}
	coldPublishKnownMu.Lock()
	if coldPublishKnownStates[key] != previous || p.source.Retain() != nil {
		coldPublishKnownMu.Unlock()
		return
	}
	coldPublishKnownStates[key] = coldPublishKnown{source: p.source, state: p.state, buildOnly: true}
	coldPublishKnownMu.Unlock()
	// Drop the map reference. The caller still owns its own reference
	// through the end of installation, after writeMu is released.
	previous.source.Release()
}

var (
	coldPublishKnownMu     sync.Mutex
	coldPublishKnownStates = map[coldLabelCacheKey]coldPublishKnown{}
)

// A successful SQL commit can finish installation after a newer local
// writer. A rejected candidate is consumed too, so neither its lifetime
// nor its ownership of the installed slot can be inferred from a nil error.
func rememberInstalledPublication(key coldLabelCacheKey, source *metadataLogicalSource, state *coldPublishState) {
	r := key.residency
	r.mu.Lock()
	if r.logical[key.workspace] != source {
		r.mu.Unlock()
		return
	}
	previous := replaceKnownPublication(key, source, state)
	r.mu.Unlock()
	if previous != nil {
		previous.Release()
	}
}

// The caller releases the displaced reference outside the install locks.
// Retention failure never invalidates another publisher's known snapshot.
func replaceKnownPublication(key coldLabelCacheKey, source *metadataLogicalSource, state *coldPublishState) *metadataLogicalSource {
	if source.Retain() != nil {
		return nil
	}
	source.pinFenceState(key.workspace, state)
	coldPublishKnownMu.Lock()
	previous := coldPublishKnownStates[key]
	coldPublishKnownStates[key] = coldPublishKnown{source: source, state: state}
	coldPublishKnownMu.Unlock()
	return previous.source
}

// knownColdPublication returns workspace's known publication with its
// source retained for the caller.
func knownColdPublication(key coldLabelCacheKey) (coldPublishKnown, bool) {
	coldPublishKnownMu.Lock()
	defer coldPublishKnownMu.Unlock()
	// (A known generation is exact at its state whatever was committed
	// since: it need not be the installed one, nor current.)
	known, ok := coldPublishKnownStates[key]
	if !ok || known.source.Retain() != nil {
		return coldPublishKnown{}, false
	}
	return known, true
}

// coldPublicationKnown reports whether workspace (the last workspace when
// empty) has a known publication, so a COLD write can publish incrementally.
func (s *SQLiteStore) coldPublicationKnown(workspace string) bool {
	if coldIncrementalDisabled.Load() || s.metadataResidency == nil {
		return false
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	coldPublishKnownMu.Lock()
	defer coldPublishKnownMu.Unlock()
	_, ok := coldPublishKnownStates[coldLabelCacheKey{s.metadataResidency, workspace}]
	return ok
}

// forgetColdPublications drops the known publications of residency (of one
// workspace, or all when workspace is empty).
func forgetColdPublications(residency *metadataResidency, workspace string) {
	coldPublishKnownMu.Lock()
	var released []*metadataLogicalSource
	for key, known := range coldPublishKnownStates {
		if key.residency == residency && (workspace == "" || key.workspace == workspace) {
			released = append(released, known.source)
			delete(coldPublishKnownStates, key)
		}
	}
	coldPublishKnownMu.Unlock()
	for _, source := range released {
		source.Release()
	}
}

// coldPublishBaseKnown counts bases taken from a publication's own state.
var coldPublishBaseKnown atomic.Int64

// readColdPublishState reads workspace's metadata inputs in tx's snapshot.
func (s *SQLiteStore) readColdPublishState(ctx context.Context, tx *sqlTx, workspace string) (*coldPublishState, error) {
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return nil, err
	}
	if err := s.checkColdProjectReuse(ctx, tx, stamp); err != nil {
		return nil, err
	}
	return s.readColdPublishStateWithStamp(ctx, tx, workspace, stamp, nil, nil)
}

// readColdPublishStateWithStamp requires a stamp read for workspace in tx's snapshot.
func (s *SQLiteStore) readColdPublishStateWithStamp(ctx context.Context, tx *sqlTx, workspace string, stamp copyStamp, reuseRoot *[]byte, base *coldPublishBase) (*coldPublishState, error) {
	phase, err := s.coldProjectPhase(ctx, tx, stamp)
	if err != nil {
		return nil, err
	}
	state := &coldPublishState{projectPhase: phase, stamp: stamp, records: map[string]map[string]coldPublishRecord{}, occurrences: map[string][]byte{}, manifest: map[string]string{}}
	var enabled, capturing int
	if err := tx.QueryRowContext(ctx, `SELECT enabled,capturing,generation FROM record_journal_mode WHERE id=1`).Scan(&enabled, &capturing, &state.generation); err != nil {
		return nil, err
	}
	if enabled != 1 || capturing != 1 {
		return nil, coldPublishInexact("record journal not capturing")
	}
	if err := state.readFieldVersions(ctx, tx, workspace); err != nil {
		return nil, err
	}
	if phase >= projectSplitCompact {
		if state.journal == nil {
			if base != nil && base.boundedCatchUp && tx.dialect != "sqlite" {
				waiting, err := base.projectNumberingPending(ctx, tx, state)
				if err != nil {
					return nil, err
				}
				if waiting {
					if trace := workspaceReloadTrace(ctx); trace != nil {
						trace.RaceNumbering++
					}
					return nil, errResidentReloadRace
				}
			}
			return nil, coldPublishInexact("unsettled project journal")
		}
		if err := state.checkProjectBoundary(ctx, tx, state.journal.head); err != nil {
			return nil, err
		}
	}
	rootLength := "LENGTH(data)"
	if s.dialect == "sqlite" {
		rootLength = "LENGTH(CAST(data AS BLOB))"
	}
	var size int64
	var root []byte
	if err := tx.QueryRowContext(ctx, `SELECT `+rootLength+`,CASE WHEN `+rootLength+`<=? THEN data ELSE NULL END FROM workspace_states WHERE workspace_key=?`, coldPublishRootBytes, workspace).Scan(&size, &root); err != nil {
		return nil, err
	}
	if size > coldPublishRootBytes || root == nil {
		return nil, coldPublishInexact("root size")
	}
	if err := state.readRoot(root); err != nil {
		return nil, coldPublishInexact("root: " + err.Error())
	}
	// Small roots fit the caller's parser lease alongside its read windows.
	// Keep them only for the publication build in this same SQL snapshot.
	if reuseRoot != nil && len(root) <= 256<<10 {
		*reuseRoot = root
	}
	// Skip the directory scan if we already lost this installation.
	// Preserve the usual generation, identity and layout errors below.
	if base != nil && base.stillInstalled != nil && state.generation == base.state.generation &&
		stamp.workspaceID == base.state.stamp.workspaceID && state.manifestRows == base.state.manifestRows &&
		!base.stillInstalled() {
		if trace := workspaceReloadTrace(ctx); trace != nil {
			trace.RaceScan++
		}
		return nil, errResidentReloadRace
	}
	physical, live := "0", ""
	if phase >= projectSplitCompact {
		if state.manifest["projects"] != "array" || !state.fenceableCollection("projects") {
			return nil, coldPublishInexact("noncanonical project layout")
		}
		live = " AND v.deleted=0"
	}
	if s.dialect == "sqlite" {
		physical = "CASE WHEN typeof(r.record_key)='blob' THEN 1 ELSE 0 END"
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.field,r.record_key,r.collection_order,COALESCE(v.version,-1),`+physical+` FROM workspace_metadata_records r LEFT JOIN record_versions v ON v.workspace_key=r.workspace_key AND v.field=r.field AND v.record_key=r.record_key`+live+` WHERE r.workspace_key=?`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var field string
		var key []byte
		var record coldPublishRecord
		var blob int
		if err := rows.Scan(&field, &key, &record.order, &record.version, &blob); err != nil {
			return nil, err
		}
		record.physical = blob == 1
		if phase >= projectSplitCompact && (field == "projects" || field == projectMilestoneField) &&
			(record.physical || record.version <= 0 || !validProjectChildID(string(key))) {
			return nil, coldPublishInexact("invalid project directory")
		}
		records := state.records[field]
		if records == nil {
			records = map[string]coldPublishRecord{}
			state.records[field] = records
		}
		if _, duplicate := records[string(key)]; duplicate {
			// A text and a BLOB key with the same bytes: their order is the
			// database's, not the comparison's.
			return nil, coldPublishInexact("ambiguous record key")
		}
		records[string(key)] = record
	}
	return state, rows.Err()
}

// readRoot records the root's occurrences of every field (in root order, as
// recovery reads them) and its manifest (readManifest's semantics).
func (state *coldPublishState) readRoot(root []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(root))
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token == nil {
		return nil
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return errors.New("root is not an object")
	}
	names := coldPublishFieldNames()
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("root key")
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return err
		}
		if strings.EqualFold(key, metadataCollectionsKey) {
			if err := state.readManifest(raw); err != nil {
				return err
			}
		}
		for _, name := range names {
			if strings.EqualFold(key, name) {
				var size [8]byte
				binary.LittleEndian.PutUint64(size[:], uint64(len(raw)))
				state.occurrences[name] = append(append(state.occurrences[name], size[:]...), raw...)
			}
		}
	}
	_, err = decoder.Token()
	return err
}

func (state *coldPublishState) readManifest(raw json.RawMessage) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		clear(state.manifest)
		state.manifestRows = false
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return errors.New("manifest is not an object")
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		name, ok := token.(string)
		if !ok {
			return errors.New("manifest key")
		}
		var shape string
		if err := decoder.Decode(&shape); err != nil {
			return err
		}
		state.manifestRows = true
		if _, _, recognized := metadataLogicalField(name); recognized {
			state.manifest[name] = shape
		}
	}
	_, err = decoder.Token()
	return err
}

// coldPublishChange is how one field's inputs changed between two states.
type coldPublishChange struct {
	root, manifest bool
	keys           []string // changed, inserted or removed rows
}

// diffColdPublishStates returns the changed fields.
func diffColdPublishStates(before, after *coldPublishState) map[string]*coldPublishChange {
	changes := map[string]*coldPublishChange{}
	get := func(name string) *coldPublishChange {
		if changes[name] == nil {
			changes[name] = &coldPublishChange{}
		}
		return changes[name]
	}
	for _, name := range coldPublishFieldNames() {
		if !bytes.Equal(before.occurrences[name], after.occurrences[name]) {
			get(name).root = true
		}
		shapeBefore, inBefore := before.manifest[name]
		shapeAfter, inAfter := after.manifest[name]
		if inBefore != inAfter || shapeBefore != shapeAfter {
			get(name).manifest = true
		}
		if !after.manifestRows || !inBefore && !inAfter {
			// Recovery reads no canonical row of this field.
			continue
		}
		old, current := before.records[name], after.records[name]
		for key, record := range current {
			if previous, ok := old[key]; !ok || previous != record {
				get(name).keys = append(get(name).keys, key)
			}
		}
		for key := range old {
			if _, ok := current[key]; !ok {
				get(name).keys = append(get(name).keys, key)
			}
		}
	}
	for _, change := range changes {
		slices.Sort(change.keys)
	}
	return changes
}

// publishColdIncrementalLocked installs the image of workspace after a COLD
// legacy write from base and the records the write changed. The caller holds
// the write lock. It returns errColdPublishInexact (or another error) when
// the caller must reload in full; nothing was installed then.
func (s *SQLiteStore) publishColdIncrementalLocked(ctx context.Context, base *coldPublishBase) (bool, error) {
	prepared, err := s.prepareColdPublication(ctx, base)
	if err != nil || prepared == nil {
		return err == nil, err
	}
	defer prepared.close()
	if err := prepared.checkProjectInstall(ctx, s); err != nil {
		return false, err
	}
	return false, prepared.install(s, base.workspace)
}

type preparedColdPublication struct {
	source           *metadataLogicalSource
	owner            *ResourceRead
	state            *coldPublishState
	policy           domain.Bootstrap
	head             int64
	cost             int
	plan             *coldPublishPlan
	changes          map[string]*coldPublishChange
	started          time.Time
	journalAdvanced  bool
	previousBoundary *coldPublishState
	reuseBoundary    *coldPublishState
}

func (p *preparedColdPublication) close() {
	p.owner.Close()
	if p.source != nil {
		p.source.Release()
	}
}

// install is called under the workspace writer's lock after the caller has
// established that this publication can replace the installed source.
func (p *preparedColdPublication) install(s *SQLiteStore, workspace string) error {
	if err := s.swapResidentPolicy(workspace, p.policy, p.state.stamp, p.head, p.cost, false, true, nil, p.source); err != nil {
		return err
	}
	rememberInstalledPublication(coldLabelCacheKey{s.metadataResidency, workspace}, p.source, p.state)
	p.source = nil
	noteColdPublishPlan(p.plan)
	slog.Info("bounded metadata: COLD publication", "workspace", workspace, "patched", slices.Sorted(maps.Keys(p.plan.patch)),
		"rebuilt", slices.Sorted(maps.Keys(p.plan.rebuild)), "recovered", slices.Sorted(maps.Keys(p.plan.part)), "labelCounts", len(p.plan.supplied) != 0,
		"changes", describeColdPublishChanges(p.changes), "fieldMs", describeColdPublishTimings(p.plan.timings), "ms", time.Since(p.started).Milliseconds(), "journalAdvanced", p.journalAdvanced)
	return nil
}

// prepareColdPublication derives the new source from a repeatable SQL
// snapshot. A nil result means the installed source already has its stamp.
func (s *SQLiteStore) prepareColdPublication(ctx context.Context, base *coldPublishBase) (_ *preparedColdPublication, err error) {
	prepared := &preparedColdPublication{owner: &ResourceRead{store: s}, started: time.Now()}
	keep := false
	defer func() {
		if !keep {
			prepared.close()
		}
	}()
	workspace := base.workspace
	r := s.metadataResidency
	ctx = metadataLogicalUnpinnedContext(ctx)
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	markBuildPhase(ctx, "delta.admit")
	ctx, releaseParser, err := s.admitPublicationWork(ctx, 2<<20)
	if err != nil {
		return nil, err
	}
	defer releaseParser()
	if boundary := base.queuedBoundary; boundary != nil {
		markBuildPhase(ctx, "delta.probe")
		err := s.db.probeQueuedBoundary(ctx, boundary)
		if err != nil && !errors.Is(err, errColdPublishInexact) {
			return nil, err
		}
		if err == nil && s.queuedProjectStillInstalled(base, boundary) {
			markBuildPhase(ctx, "delta.current")
			return nil, ctx.Err()
		}
	}
	markBuildPhase(ctx, "delta.begin")
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	markBuildPhase(ctx, "delta.check")
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return nil, err
	}
	if floor := base.historyFloor; floor.workspaceID != "" && (stamp.workspaceID != floor.workspaceID || stamp.revision < floor.revision) {
		return nil, coldPublishInexact("project baseline changed")
	}
	r.mu.Lock()
	current := r.logical[workspace]
	currentMatches := current != nil && current.Stamp() == stamp && !current.behind.Load()
	r.mu.Unlock()
	// A HOT publication can match the SQL revision without a certified
	// child boundary. Derive from the last verified directory when it
	// predates that revision, even if the live installation has its stamp.
	if currentMatches && !(base.state.projectPhase >= projectSplitCompact && base.state.stamp.revision < stamp.revision) {
		// On a peer reload the installed project image may still be
		// exact after a team grant or revocation. Prove the interval and
		// refresh policy without replacing the source's record versions.
		if base.peerPolicy && base.state.projectPhase >= projectSplitCompact && base.source == current && base.exactProjectBase() {
			prior := current.projectBoundary.Load()
			if prior == nil || prior.stamp != stamp || prior.workspace != workspace || prior.generation != base.state.generation || prior.projectPhase != base.state.projectPhase {
				return nil, coldPublishInexact("unverified peer boundary")
			}
			head, err := residentJournalHead(ctx, tx, stamp.workspaceID)
			if err != nil {
				return nil, err
			}
			old := coldPublishBase{state: prior, workspace: workspace, source: current, peerPolicy: true, peerRetry: base.peerRetry}
			candidate, err := old.nextProjectBoundary(ctx, tx, head, s)
			if err != nil {
				return nil, err
			}
			if candidate == prior {
				return nil, tx.Commit()
			}
			data, cost, err := s.projectLogicalPolicy(ctx, current, func(n uint64) error { return prepared.owner.reserve(ctx, n) })
			if err != nil {
				return nil, err
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			prepared.previousBoundary, prepared.state, prepared.head = prior, candidate, head
			prepared.policy, prepared.cost = data, cost
			keep = true
			return prepared, nil
		}
		if err := s.checkKnownProjectReuse(ctx, tx, stamp, base, current); err != nil {
			if err == errUnverifiedCompactSource || err == errProjectBoundaryChanged {
				return nil, &currentProjectReuseError{err}
			}
			return nil, err
		}
		// The installed generation is exact at the stored stamp: the write
		// committed no metadata change, or published an exact image itself
		// (reloadResidentWorkspace keeps it the same way).
		return nil, tx.Commit()
	}
	// A private build has already proved its directory. Certify the exact
	// head or prove the same-revision suffix before reusing that source.
	if base.repair && base.privateBuild && base.state.stamp == stamp && base.exactProjectBase() {
		head, err := residentJournalHead(ctx, tx, stamp.workspaceID)
		if err != nil {
			return nil, err
		}
		boundary, err := base.nextProjectBoundary(ctx, tx, head, s)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		if err := base.source.Retain(); err != nil {
			return nil, err
		}
		prepared.source, prepared.state, prepared.head = base.source, base.state, head
		prepared.reuseBoundary, prepared.plan = boundary, &coldPublishPlan{}
		prepared.policy, prepared.cost, err = s.projectLogicalPolicy(ctx, base.source, func(n uint64) error { return prepared.owner.reserve(ctx, n) })
		if err != nil {
			return nil, err
		}
		keep = true
		return prepared, nil
	}
	// Once the last frame has been copied, normalization only touches
	// private storage. Release the connection before waiting for its work
	// allowance: a holder of that allowance may need the same pool.
	finishRead := func() error {
		head, err := residentJournalHead(ctx, tx, stamp.workspaceID)
		if err != nil {
			return err
		}
		prepared.head = head
		return tx.Commit()
	}
	markBuildPhase(ctx, "delta.derive")
	source, after, plan, changes, err := s.deriveColdPublicationWithFinish(ctx, tx, base, stamp, prepared.owner, finishRead)
	if err != nil {
		return nil, err
	}
	prepared.source = source
	markBuildPhase(ctx, "delta.policy")
	data, cost, err := s.metadataLogicalPolicyFromBase(ctx, source, base.source, func(size uint64) error {
		return prepared.owner.reserve(ctx, size)
	})
	if err != nil {
		return nil, err
	}
	prepared.state, prepared.policy, prepared.cost = after, data, cost
	plan.rows, plan.order, plan.before, plan.shared = nil, nil, nil, nil
	// Keep only the counts and timings needed for publication reporting.
	for field := range plan.supplied {
		plan.supplied[field] = reflect.Value{}
	}
	prepared.plan, prepared.changes = plan, changes
	keep = true
	return prepared, nil
}

// deriveColdPublication builds the generation exact at tx's snapshot, whose
// stamp is stamp (read in tx), from base: the fields whose inputs did not
// change since base.state keep base's nodes, and only the changed rows are
// read. The caller owns the returned source.
func (s *SQLiteStore) deriveColdPublication(ctx context.Context, tx *sqlTx, base *coldPublishBase, stamp copyStamp, owner *ResourceRead) (*metadataLogicalSource, *coldPublishState, *coldPublishPlan, map[string]*coldPublishChange, error) {
	// A borrowed transaction must remain open for subsequent reads.
	return s.deriveColdPublicationWithFinish(ctx, tx, base, stamp, owner, nil)
}

func (s *SQLiteStore) deriveColdPublicationWithFinish(ctx context.Context, tx *sqlTx, base *coldPublishBase, stamp copyStamp, owner *ResourceRead, finishRead func() error) (*metadataLogicalSource, *coldPublishState, *coldPublishPlan, map[string]*coldPublishChange, error) {
	workspace := base.workspace
	// The retained base is exact at before. The derived source is exact at
	// after, even when another writer installs a generation during this read.
	installed := base.source
	var root []byte
	markBuildPhase(ctx, "delta.scan")
	after, err := s.readColdPublishStateWithStamp(ctx, tx, workspace, stamp, &root, base)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	markBuildPhase(ctx, "delta.derive")
	before := base.state
	if after.generation != before.generation {
		return nil, nil, nil, nil, errColdJournalChanged
	}
	if after.stamp.workspaceID != before.stamp.workspaceID {
		return nil, nil, nil, nil, coldPublishInexact("workspace replaced")
	}
	if after.manifestRows != before.manifestRows {
		return nil, nil, nil, nil, coldPublishInexact("manifest presence changed")
	}
	// A local publisher may also have won during the scan. Retry from a
	// fresh snapshot before loading bodies. This cannot certify a winner.
	if base.stillInstalled != nil && !base.stillInstalled() {
		if trace := workspaceReloadTrace(ctx); trace != nil {
			trace.RaceScan++
		}
		return nil, nil, nil, nil, errResidentReloadRace
	}
	changes := diffColdPublishStates(before, after)
	if before.projectPhase >= projectSplitCompact || after.projectPhase >= projectSplitCompact {
		if err := base.verifyProjectChanges(ctx, tx, after, owner); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	markBuildPhase(ctx, "delta.plan")
	plan, err := s.planColdPublish(ctx, tx, workspace, installed, before, after, changes, base.projectLinks, owner)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if trace := workspaceReloadTrace(ctx); trace != nil && plan.part["projects"] {
		// Record before recovery: races and cancellations also occupy the pool.
		trace.ProjectRecoveries++
		for i, present := range [...]bool{
			plan.rebuild["projects"], changes["users"] != nil, changes["issues"] != nil,
			changes["projectStatuses"] != nil, changes["projects"] != nil,
			len(plan.keys["projects"])*2 > len(after.records["projects"])+1,
			!coldPublishPatchShape("projects", installed, before),
		} {
			if present {
				trace.ProjectReasons |= 1 << i
			}
		}
	}
	markBuildPhase(ctx, "delta.raw")
	source, err := s.buildColdPublication(ctx, tx, workspace, installed, after, plan, root, finishRead)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	source.pinFenceState(workspace, after)
	source.pinProjectBoundary(after)
	return source, after, plan, changes, nil
}

// Snapshot recoveries (recoverDirectorySourceAlone): derived from the known
// publication, or read from the snapshot's rows in full.
var snapshotRecoveryDerived, snapshotRecoveryFullReads atomic.Int64

// SnapshotRecoveryStatsForTesting reports the snapshot recovery counters.
func SnapshotRecoveryStatsForTesting() map[string]int64 {
	return map[string]int64{"derived": snapshotRecoveryDerived.Load(), "fullReads": snapshotRecoveryFullReads.Load()}
}

// snapshotSourceFromKnown is the generation of workspace exact at the
// reader's SQL snapshot tx, whose stored stamp is stamp, derived from the
// known publication as an incremental reload derives it, but for this reader
// alone: nothing is installed, so it neither takes nor waits for the write
// lock, and concurrent writers cannot invalidate it. ok is false when there
// is no known publication older than the snapshot or the derivation cannot be
// shown exact; the caller then reads the snapshot's rows in full. The caller
// owns the returned source.
func (s *SQLiteStore) snapshotSourceFromKnown(ctx context.Context, tx *sqlTx, key snapshotRecoveryKey, owner *ResourceRead) (_ *metadataLogicalSource, ok bool, err error) {
	workspace, stamp := key.workspace, key.stamp
	if coldIncrementalDisabled.Load() || s.metadataResidency == nil || stamp.workspaceID == "" || stamp.revision < 0 {
		return nil, false, nil
	}
	known, found := knownColdPublication(coldLabelCacheKey{s.metadataResidency, workspace})
	if !found {
		return nil, false, nil
	}
	base := &coldPublishBase{workspace: workspace, source: known.source, state: known.state}
	defer base.release()
	if known.source.behind.Load() || known.state.stamp.workspaceID != stamp.workspaceID || known.state.stamp.revision > stamp.revision {
		return nil, false, nil
	}
	if key.projectGeneration != "" && (known.state.generation != key.projectGeneration || known.state.stamp.revision < 0 || known.source.Stamp() != known.state.stamp) {
		return nil, false, nil
	}
	// The derivation reads the rows of tx's snapshot, so stamp must be its.
	if current, err := readMetadataStamp(ctx, tx, workspace); err != nil {
		return nil, false, err
	} else if current != stamp {
		return nil, false, nil
	}
	if known.state.stamp == stamp {
		// Never lend an uninstalled build directly to a reader.
		if known.buildOnly {
			return nil, false, nil
		}
		if err := s.checkKnownProjectReuse(ctx, tx, stamp, base, known.source); err != nil {
			if errors.Is(err, errColdPublishInexact) {
				return nil, false, nil
			}
			return nil, false, err
		}
		if err := known.source.Retain(); err != nil {
			return nil, false, nil
		}
		return known.source, true, nil
	}
	source, _, _, _, err := s.deriveColdPublication(metadataLogicalUnpinnedContext(ctx), tx, base, stamp, owner)
	if errors.Is(err, errColdPublishInexact) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return source, true, nil
}

// coldPublishPlan says how each field of the publication is produced.
type coldPublishPlan struct {
	changes map[string]*coldPublishChange
	// rebuild: recovered and normalized in full; patch: installed items
	// copied, changed rows normalized.
	rebuild, patch map[string]bool
	// part: the raw fields recovered (rebuild fields and the normalizer's
	// base and dependencies); supplied: raw fields given instead (label
	// uses of every project).
	part     map[string]bool
	supplied map[string]reflect.Value
	shared   map[string]metadataLogicalNode
	// rows: the decoded changed rows of patched fields, by key.
	rows map[string]map[string]reflect.Value
	// order, before: the rows of patched fields in recovery order, after
	// and before the write.
	order, before map[string][]string
	// timings: how long each rewritten field took (the log).
	timings map[string]time.Duration
	// keys: the rows each patched field normalizes (its changed rows, and
	// the rows holding a changed user), sorted.
	keys         map[string][]string
	projectLinks initiativeProjectLinks
}

// describeColdPublishChanges formats changed fields for the log:
// name[+root][+manifest][:rows].
func describeColdPublishChanges(changes map[string]*coldPublishChange) string {
	parts := []string{}
	for _, name := range slices.Sorted(maps.Keys(changes)) {
		change := changes[name]
		part := name
		if change.root {
			part += "+root"
		}
		if change.manifest {
			part += "+manifest"
		}
		if len(change.keys) > 0 {
			part += fmt.Sprintf(":%d", len(change.keys))
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " ")
}

// describeColdPublishTimings formats the rewritten fields that took 10 ms or
// more, slowest first.
func describeColdPublishTimings(timings map[string]time.Duration) string {
	names := slices.Collect(maps.Keys(timings))
	slices.SortFunc(names, func(a, b string) int { return int(timings[b] - timings[a]) })
	parts := []string{}
	for _, name := range names {
		if timings[name] >= 10*time.Millisecond {
			parts = append(parts, fmt.Sprintf("%s=%d", name, timings[name].Milliseconds()))
		}
	}
	return strings.Join(parts, " ")
}

func (p *coldPublishPlan) close() {}

// planColdPublish decides each field's production. Fields whose inputs and
// dependencies are unchanged keep their installed node.
func (s *SQLiteStore) planColdPublish(ctx context.Context, tx *sqlTx, workspace string, installed *metadataLogicalSource, before, after *coldPublishState, changes map[string]*coldPublishChange, links initiativeProjectLinks, owner *ResourceRead) (*coldPublishPlan, error) {
	plan := &coldPublishPlan{changes: changes, rebuild: map[string]bool{}, patch: map[string]bool{}, part: map[string]bool{},
		supplied: map[string]reflect.Value{}, rows: map[string]map[string]reflect.Value{}, order: map[string][]string{}, before: map[string][]string{},
		timings: map[string]time.Duration{}, keys: map[string][]string{}}
	labels := newColdLabelUses(s, workspace, after)
	// A project change reaches labels and issues only through label counts:
	// when every changed project uses the same labels as before, it does not.
	countNeutral := after.projectPhase < projectSplitCompact && links.matches(changes["projects"], before, after)
	if countNeutral {
		labels.cache.mu.Lock()
		if labels.cache.generation == after.generation && labels.cache.identity == after.stamp.workspaceID {
			for key, link := range links {
				labels.cache.uses[key] = coldLabelUse{version: after.records["projects"][key].version, project: link.labelUse}
			}
		}
		labels.cache.mu.Unlock()
		if changes["users"] == nil && changes["projectStatuses"] == nil && changes["issues"] == nil {
			plan.projectLinks = links
		}
	} else if change := changes["projects"]; change != nil && !change.root && !change.manifest {
		// With no other input changes, the label decision cannot alter the
		// project patch or its keys. Only keep rows this plan already needs.
		var patch *coldProjectPatch
		// The physical compact row is sufficient for label counts. It
		// cannot supply the independent children of a logical patch.
		if after.projectPhase < projectSplitCompact && len(changes) == 1 && s.coldPublishPatchable("projects", installed, before, after, changes, "", len(change.keys)) {
			patch = &coldProjectPatch{plan: plan, budget: newMetadataHydrationBudget()}
			defer patch.close()
		}
		neutral, err := labels.unchanged(ctx, tx, installed, before, after, change.keys, patch, plan)
		if err != nil {
			return nil, err
		}
		countNeutral = neutral
	}
	// A change of user rows alone reaches the fields that look users up only
	// in the items that hold a changed user's ID (users below).
	users, err := s.coldPublishUserChange(ctx, tx, workspace, installed, before, after, changes, plan)
	if err != nil {
		return nil, err
	}
	affected := map[string]bool{}
	for name := range changes {
		affected[name] = true
	}
	viaUsers := map[string]bool{}
	for _, name := range coldPublishFieldNames() {
		for _, dependency := range coldPublishDependencies[name] {
			if changes[dependency] == nil || dependency == name {
				continue
			}
			if dependency == "projects" && countNeutral {
				continue
			}
			if dependency == "users" && users != nil {
				if name == "userSettings" || name == "notificationPreferences" {
					// They read the users' keys only (missing defaults).
					if users.bodyOnly {
						continue
					}
				} else if coldPublishUserReaders[name] && (name != "initiatives" || !users.viewer) {
					viaUsers[name] = true
					continue
				}
			}
			affected[name] = true
		}
	}
	for name := range viaUsers {
		if affected[name] && !coldPublishOnlyUsersChanged(name, changes) {
			// Another dependency changed: rebuilt (or patched) as before.
			delete(viaUsers, name)
			continue
		}
		_, field, _ := metadataLogicalField(name)
		empty := "[]"
		if field.Type.Kind() == reflect.Map {
			empty = "{}"
		}
		if !coldPublishRootEmpty(after.occurrences[name], empty) {
			// The row scan cannot prove that inline records keep their
			// display references after the directory changes.
			affected[name] = true
			delete(viaUsers, name)
			continue
		}
		var readers []string
		if name == "projects" && after.projectPhase >= projectSplitCompact {
			var exact bool
			readers, exact, err = compactProjectUserReadersWithOrder(ctx, installed, before, after, changes, plan)
			if err == nil && !exact {
				affected[name] = true
				delete(viaUsers, name)
				continue
			}
		} else {
			readers, err = s.coldPublishUserReaderRows(ctx, tx, workspace, name, users)
		}
		if err != nil {
			return nil, err
		}
		keys := readers
		if change := changes[name]; change != nil {
			keys = append(slices.Clone(change.keys), readers...)
			slices.Sort(keys)
			keys = slices.Compact(keys)
		}
		if len(keys) == 0 {
			// No item of name holds a changed user: its installed node stays.
			delete(viaUsers, name)
			continue
		}
		affected[name] = true
		plan.keys[name] = keys
	}
	for name := range affected {
		ignore := ""
		if viaUsers[name] {
			ignore = "users"
		} else if change := changes[name]; change != nil {
			plan.keys[name] = change.keys
		}
		if name == "projects" && plan.projectLinks != nil || s.coldPublishPatchable(name, installed, before, after, changes, ignore, len(plan.keys[name])) {
			plan.patch[name] = true
			if viaUsers[name] {
				coldPublishUserReaderPatches.Add(1)
			}
		} else {
			plan.rebuild[name] = true
		}
	}
	for _, name := range coldPublishBaseFields {
		plan.part[name] = true
	}
	needsLabelCounts := false
	for name := range affected {
		if name == "projects" && plan.projectLinks != nil {
			continue
		}
		if plan.rebuild[name] {
			plan.part[name] = true
		}
		for _, dependency := range coldPublishDependencies[name] {
			if dependency == "projects" {
				needsLabelCounts = true
				continue
			}
			plan.part[dependency] = true
		}
	}
	if needsLabelCounts && !plan.part["projects"] {
		if !coldPublishRootEmpty(after.occurrences["projects"], "[]") {
			// Inline root projects are recovered with their rows.
			plan.part["projects"] = true
		} else {
			projects, err := labels.all(ctx, tx, after)
			if err != nil {
				return nil, err
			}
			plan.supplied["projects"] = projects
		}
	}
	// Core values and users are unchanged by normalization. The status
	// index already applies the same color, ordinal and empty defaults as
	// the installed status field. Reuse these exact inputs when unchanged.
	for _, name := range []string{"workspace", "viewer", "viewerRole", "users", "projectStatuses"} {
		if plan.part[name] && !plan.rebuild[name] && changes[name] == nil {
			if plan.shared == nil {
				plan.shared = map[string]metadataLogicalNode{}
			}
			index, _, _ := metadataLogicalField(name)
			plan.shared[name] = installed.fields[index]
			delete(plan.part, name)
		}
	}
	if !plan.rebuild["issues"] && len(after.records["issues"]) == 0 && coldPublishRootEmpty(after.occurrences["issues"], "[]") {
		// Neither issue counts nor label counts need an empty raw input.
		delete(plan.part, "issues")
	}
	for name := range plan.patch {
		if name == "projects" && plan.projectLinks != nil {
			plan.order[name] = plan.arrayOrder(before, name)
			continue
		}
		if err := s.readColdPublishRows(ctx, tx, workspace, name, before, after, plan.keys[name], plan, owner); err != nil {
			return nil, err
		}
	}
	// The preliminary label and user checks can inspect unpatched fields.
	for _, name := range []string{"users", "projects"} {
		if !plan.patch[name] {
			delete(plan.before, name)
		}
	}
	return plan, nil
}

// coldPublishPatchable reports whether field name can be patched: only its
// own canonical rows changed (no root occurrence, the same manifest shape, no
// dependency change but ignore), it is a collection of structured items
// normalized one by one, and the installed field holds exactly the before
// rows. keys is how many rows the patch normalizes.
func (s *SQLiteStore) coldPublishPatchable(name string, installed *metadataLogicalSource, before, after *coldPublishState, changes map[string]*coldPublishChange, ignore string, keys int) bool {
	change := changes[name]
	if change == nil && ignore == "" || change != nil && (change.root || change.manifest) || coldPublishUnpatchable[name] {
		return false
	}
	for _, dependency := range coldPublishDependencies[name] {
		if dependency != name && dependency != ignore && changes[dependency] != nil {
			return false
		}
	}
	rows, current := len(before.records[name]), len(after.records[name])
	// Empty collections take the normalizer's default branch. Rebuilding
	// also costs less when most of the rows need to be rewritten.
	return rows != 0 && current != 0 && keys*2 <= current+1 && coldPublishPatchShape(name, installed, before)
}

// coldPublishPatchShape proves the installed collection contains only
// canonical rows, independently of whether a full rewrite would be cheaper.
func coldPublishPatchShape(name string, installed *metadataLogicalSource, before *coldPublishState) bool {
	index, field, ok := metadataLogicalField(name)
	if !ok {
		return false
	}
	shape := before.manifest[name]
	switch {
	case field.Type.Kind() == reflect.Slice && field.Type.Elem().Kind() == reflect.Struct:
		if shape != "array" || !coldPublishRootEmpty(before.occurrences[name], "[]") {
			return false
		}
		if id, ok := field.Type.Elem().FieldByName("ID"); !ok || id.Type.Kind() != reflect.String {
			return false
		}
	case field.Type.Kind() == reflect.Map && field.Type.Key().Kind() == reflect.String && field.Type.Elem().Kind() != reflect.Slice:
		if shape != "map" || !coldPublishRootEmpty(before.occurrences[name], "{}") {
			return false
		}
	default:
		return false
	}
	node := installed.fields[index]
	return node.typ == field.Type && !node.blocked && !node.generic
}

// coldPublishUserReaders look users up by the IDs their items hold
// (metadataLogicalNormalizer.record): an item's normalized value depends on
// the rows of exactly those users (and, for an initiative without a creator,
// the viewer's).
var coldPublishUserReaders = map[string]bool{"members": true, "initiatives": true, "projectUpdates": true, "initiativeUpdates": true,
	"comments": true, "activities": true, "notifications": true, "projects": true}

// coldPublishUserReaderPatches counts user-reading fields patched in the
// items that hold a changed user (tests).
var coldPublishUserReaderPatches atomic.Int64

// ColdPublishUserReaderPatchesForTesting reports coldPublishUserReaderPatches.
func ColdPublishUserReaderPatchesForTesting() int64 { return coldPublishUserReaderPatches.Load() }

// coldPublishUsers is a change of user rows alone: the changed users' IDs
// (their row keys).
type coldPublishUsers struct {
	ids   [][]byte
	runes map[rune]bool
	// bodyOnly: no user row was inserted or removed.
	bodyOnly bool
	// viewer: the viewer's ID is among them.
	viewer bool
}

// coldPublishOnlyUsersChanged reports whether users is the only dependency
// of name that changed.
func coldPublishOnlyUsersChanged(name string, changes map[string]*coldPublishChange) bool {
	for _, dependency := range coldPublishDependencies[name] {
		if dependency != name && dependency != "users" && changes[dependency] != nil {
			return false
		}
	}
	return true
}

// coldPublishUserChange describes a change of user rows alone (nil when users
// did not change that way): no root occurrence or manifest change, users
// entirely canonical, each changed row's key is the ID of its user before (the
// installed item) and after (the stored row), and each ID is plain enough to
// be found in a stored row's bytes (coldPublishUsers.referenced).
func (s *SQLiteStore) coldPublishUserChange(ctx context.Context, tx *sqlTx, workspace string, installed *metadataLogicalSource, before, after *coldPublishState, changes map[string]*coldPublishChange, plan *coldPublishPlan) (*coldPublishUsers, error) {
	change := changes["users"]
	oldRows, newRows := before.records["users"], after.records["users"]
	if change == nil || change.root || change.manifest || len(change.keys) == 0 ||
		len(oldRows) == 0 || len(newRows) == 0 || !coldPublishPatchShape("users", installed, before) {
		return nil, nil
	}
	users := &coldPublishUsers{runes: map[rune]bool{}, bodyOnly: true}
	for _, key := range change.keys {
		if !coldPublishPlainID(key) {
			return nil, nil
		}
		users.ids = append(users.ids, []byte(key))
		for _, r := range key {
			users.runes[r] = true
		}
		_, inBefore := oldRows[key]
		record, inAfter := newRows[key]
		users.bodyOnly = users.bodyOnly && inBefore && inAfter
		if !inAfter {
			continue
		}
		raw, err := s.readColdPublishRow(ctx, tx, workspace, "users", key, record, nil)
		if err != nil {
			return nil, err
		}
		var user struct {
			ID *string `json:"id"`
		}
		if err := json.Unmarshal(raw, &user); err != nil || user.ID == nil || *user.ID != key {
			// (The row is decoded as recovery decodes it: domain.User's id.)
			return nil, nil
		}
	}
	index, _, _ := metadataLogicalField("users")
	items := []metadataLogicalNode{}
	if err := installed.fields[index].Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
		items = append(items, item)
		return nil
	}); err != nil {
		return nil, err
	}
	order := plan.arrayOrder(before, "users")
	if len(items) != len(order) {
		return nil, nil
	}
	for position, key := range order {
		if _, changed := slices.BinarySearch(change.keys, key); !changed {
			continue
		}
		if match, err := coldPublishItemID(ctx, items[position], key); err != nil || !match {
			return nil, err
		}
	}
	viewerIndex, _, _ := metadataLogicalField("viewer")
	viewer, err := issueHotField(ctx, installed.fields[viewerIndex], "ID")
	if err != nil {
		return nil, nil
	}
	for _, key := range change.keys {
		same, err := viewer.StringEqual(ctx, key)
		if err != nil {
			return nil, nil
		}
		users.viewer = users.viewer || same
	}
	return users, nil
}

// coldPublishPlainID reports whether id is non-empty valid UTF-8 of
// printable characters of the Basic Multilingual Plane that JSON writes
// either as themselves or as one \uXXXX escape (no '"', '\\', '/', control
// characters, U+FFFD or surrogate pairs), so a stored row that holds id holds its
// bytes or such an escape of one of its characters.
func coldPublishPlainID(id string) bool {
	if id == "" || !utf8.ValidString(id) {
		return false
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' || r == '/' || r == utf8.RuneError || r > 0xffff || r >= 0xd800 && r <= 0xdfff {
			return false
		}
	}
	return true
}

// referenced reports whether a stored row may hold one of the changed users'
// IDs: it contains one's bytes, or a \uXXXX escape of a character of one.
// (A superset: a row with neither holds none of them.)
func (u *coldPublishUsers) referenced(raw []byte) bool {
	for _, id := range u.ids {
		if bytes.Contains(raw, id) {
			return true
		}
	}
	for offset := 0; ; {
		i := bytes.Index(raw[offset:], []byte(`\u`))
		if i < 0 {
			return false
		}
		at := offset + i
		if at+6 <= len(raw) {
			if code, err := strconv.ParseUint(string(raw[at+2:at+6]), 16, 16); err == nil && u.runes[rune(code)] {
				return true
			}
		}
		offset = at + 2
	}
}

// coldPublishUserReaderRows returns the keys of the stored rows of field name
// that may hold a changed user's ID (coldPublishUsers.referenced), sorted.
func (s *SQLiteStore) coldPublishUserReaderRows(ctx context.Context, tx *sqlTx, workspace, name string, users *coldPublishUsers) ([]string, error) {
	data := "data"
	if s.dialect == "sqlite" {
		data = "CAST(data AS BLOB)"
	}
	rows, err := tx.QueryContext(ctx, `SELECT record_key,`+data+` FROM workspace_metadata_records WHERE workspace_key=? AND field=?`, workspace, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []string{}
	for rows.Next() {
		var key, raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		if users.referenced(raw) {
			keys = append(keys, string(key))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(keys)
	return slices.Compact(keys), nil
}

// coldPublishRootEmpty reports whether every root occurrence of a split
// collection (the length-prefixed list readRoot records) is null or empty
// (empty: "[]" or "{}", whitespace aside), so the collection's items are its
// canonical rows only. (The occurrences are unchanged by the caller's check.)
func coldPublishRootEmpty(occurrences []byte, empty string) bool {
	for len(occurrences) > 0 {
		if len(occurrences) < 8 {
			return false
		}
		size := binary.LittleEndian.Uint64(occurrences[:8])
		occurrences = occurrences[8:]
		if uint64(len(occurrences)) < size {
			return false
		}
		raw := bytes.TrimSpace(occurrences[:size])
		occurrences = occurrences[size:]
		if bytes.Equal(raw, []byte("null")) {
			continue
		}
		if len(raw) < 2 || raw[0] != empty[0] || raw[len(raw)-1] != empty[1] || len(bytes.TrimSpace(raw[1:len(raw)-1])) != 0 {
			return false
		}
	}
	return true
}

// readColdPublishRows decodes the changed rows of patched field name as
// recovery decodes them, and records the rows' recovery order.
func (s *SQLiteStore) readColdPublishRows(ctx context.Context, tx *sqlTx, workspace, name string, before, after *coldPublishState, keys []string, plan *coldPublishPlan, owner *ResourceRead) error {
	_, field, _ := metadataLogicalField(name)
	plan.before[name], plan.order[name] = coldPublishOrdersFrom(plan.before[name], before.records[name], after.records[name], field.Type.Kind() == reflect.Map)
	records := after.records[name]
	decoded := plan.rows[name]
	if decoded == nil {
		decoded = map[string]reflect.Value{}
	}
	for _, key := range keys {
		record, present := records[key]
		if !present || decoded[key].IsValid() {
			continue
		}
		if name == "projects" && after.projectPhase >= projectSplitCompact {
			value, err := owner.readCompactProjectPatch(ctx, tx, workspace, key, after.projectPhase)
			if err != nil {
				return err
			}
			// The simple-insert proof accepts only the progress delta.
			// Check the actual expanded row too, in case a child delta
			// is missing even though the parent and its children agree.
			if _, existed := before.records[name][key]; !existed {
				p := value.Interface().(domain.Project)
				if len(p.Comments) != 0 || len(p.DescriptionRevisions) != 0 || len(p.Milestones) != 0 {
					return coldPublishInexact("unreported project children")
				}
			}
			decoded[key] = value
			continue
		}
		raw, err := s.readColdPublishRow(ctx, tx, workspace, name, key, record, owner)
		if err != nil {
			return err
		}
		value, err := decodeColdPublishRow(raw, field.Type.Elem())
		if err != nil {
			return err
		}
		decoded[key] = value
	}
	plan.rows[name] = decoded
	return nil
}

// arrayOrder is local to one plan and its immutable before snapshot. Only
// the users and projects arrays are inspected before the patch decision.
func (plan *coldPublishPlan) arrayOrder(before *coldPublishState, name string) []string {
	if plan == nil {
		return coldPublishRecoveryOrder(before.records[name], false)
	}
	if order, ok := plan.before[name]; ok {
		return order
	}
	order := coldPublishRecoveryOrder(before.records[name], false)
	plan.before[name] = order
	return order
}

// Point updates preserve recovery order when every key survives and the
// array ordering inputs match. Both slices are read-only after planning.
func coldPublishOrders(before, after map[string]coldPublishRecord, isMap bool) ([]string, []string) {
	return coldPublishOrdersFrom(nil, before, after, isMap)
}

func coldPublishOrdersFrom(old []string, before, after map[string]coldPublishRecord, isMap bool) ([]string, []string) {
	if old == nil {
		old = coldPublishRecoveryOrder(before, isMap)
	}
	if len(before) == len(after) {
		same := true
		for key, record := range before {
			if next, ok := after[key]; !ok || !isMap && next.order != record.order {
				same = false
				break
			}
		}
		if same {
			return old, old
		}
	}
	return old, coldPublishRecoveryOrder(after, isMap)
}

// coldPublishRecoveryOrder orders a field's rows as recovery appends them:
// arrays by collection order, then key bytes; maps by key bytes.
func coldPublishRecoveryOrder(records map[string]coldPublishRecord, isMap bool) []string {
	order := make([]string, 0, len(records))
	for key := range records {
		order = append(order, key)
	}
	slices.SortFunc(order, func(a, b string) int {
		if !isMap && records[a].order != records[b].order {
			if records[a].order < records[b].order {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	return order
}

// readColdPublishRow reads a canonical body with document markers resolved,
// matching logical recovery.
func (s *SQLiteStore) readColdPublishRow(ctx context.Context, tx *sqlTx, workspace, name, key string, record coldPublishRecord, owner *ResourceRead) ([]byte, error) {
	data, length := "data", "LENGTH(data)"
	if s.dialect == "sqlite" {
		data, length = "CAST(data AS BLOB)", "LENGTH(CAST(data AS BLOB))"
	}
	var recordKey any = key
	if record.physical || s.dialect == "mysql" {
		recordKey = []byte(key)
	}
	var size int64
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT `+length+`,CASE WHEN `+length+`<=? THEN `+data+` ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`,
		metadataRecoveryRecordBytes(), workspace, name, recordKey).Scan(&size, &raw); err != nil {
		return nil, err
	}
	if size > metadataRecoveryRecordBytes() || int64(len(raw)) != size {
		return nil, ErrMetadataWorkBudget
	}
	row := []metadataCacheRow{{Field: name, Key: key, Data: raw}}
	if err := s.inlineOffloadedRows(ctx, workspace, tx, row, owner); err != nil {
		return nil, err
	}
	if int64(len(row[0].Data)) > metadataRecoveryRecordBytes() {
		return nil, ErrMetadataWorkBudget
	}
	return row[0].Data, nil
}

// decodeColdPublishRow decodes one row into a fresh item (recovery's
// decodeBytes).
func decodeColdPublishRow(raw []byte, typ reflect.Type) (reflect.Value, error) {
	budget := metadataHydrationBudget{bytes: int(metadataRecoveryRecordBytes()), work: metadataWorkBytes() - 128<<10}
	if err := budget.consume(raw); err != nil {
		return reflect.Value{}, err
	}
	value := reflect.New(typ).Elem()
	if err := json.Unmarshal(raw, value.Addr().Interface()); err != nil {
		return reflect.Value{}, err
	}
	return value, nil
}

// Test barrier between the last input and local normalization.
var coldBeforeNormalize atomic.Pointer[func()]

// buildColdPublication produces the new generation: unchanged fields share
// the installed nodes, rebuilt fields are recovered and normalized from tx,
// patched fields copy their unchanged items.
func (s *SQLiteStore) buildColdPublication(ctx context.Context, tx *sqlTx, workspace string, installed *metadataLogicalSource, after *coldPublishState, plan *coldPublishPlan, root []byte, finishRead func() error) (_ *metadataLogicalSource, err error) {
	if err := installed.Retain(); err != nil {
		return nil, err
	}
	defer installed.Release()
	scratch := metadataLogicalSourceScratchContext(ctx, installed)
	rawStarted := time.Now()
	var raw *metadataLogicalSource
	if root != nil {
		read := &MetadataCollectionRead{ctx: scratch, rootBytes: root, rootSize: int64(len(root))}
		raw, err = s.recoverRawMetadataLogicalSource(scratch, tx, workspace, read, after.stamp, true, plan.part, plan.supplied, plan.shared)
	} else {
		raw, err = s.readRawMetadataLogicalSourcePart(scratch, tx, workspace, true, plan.part, plan.supplied, plan.shared)
	}
	if err != nil {
		return nil, err
	}
	defer raw.Release()
	if raw.Stamp() != after.stamp {
		return nil, coldPublishInexact("stamp moved")
	}
	if err := validateMetadataLogicalRootIdentity(scratch, raw); err != nil {
		return nil, err
	}
	if finishRead != nil {
		if err := finishRead(); err != nil {
			return nil, err
		}
	}
	markBuildPhase(ctx, "delta.normalize")
	normalizeCtx := context.WithValue(scratch, metadataWorkLeaseKey{}, nil)
	if hook := coldBeforeNormalize.Load(); hook != nil {
		(*hook)()
	}
	n, normalizeCtx, done, err := s.newMetadataLogicalNormalizer(normalizeCtx, raw)
	if err != nil {
		return nil, err
	}
	defer done()
	plan.timings["(raw+index)"] = time.Since(rawStarted)
	patched := map[string]map[string]reflect.Value{}
	for name := range plan.patch {
		if name == "projects" && plan.projectLinks != nil {
			continue
		}
		values, err := s.normalizeColdPublishRows(normalizeCtx, n, name, plan)
		if err != nil {
			return nil, err
		}
		patched[name] = values
	}
	markBuildPhase(ctx, "delta.encode")
	b, err := newMetadataLogicalBuilderIn(normalizeCtx, installed.spoolGroup())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			b.source.Release()
		}
	}()
	err = installed.VisitFields(normalizeCtx, func(name string, node metadataLogicalNode) error {
		index, _, ok := metadataLogicalField(name)
		if !ok || name == "-" {
			return nil
		}
		if !plan.rebuild[name] && !plan.patch[name] {
			return b.shareField(index, node)
		}
		// Each rewritten field has its own registry (as Fork): copied frames
		// keep the installed storage's dynamic type and time IDs.
		if err := b.startPart(normalizeCtx); err != nil {
			return err
		}
		b.storage.types, b.storage.times = slices.Clone(node.source.types), slices.Clone(node.source.times)
		if err := b.inheritLocations(node.source); err != nil {
			return err
		}
		if err := b.inheritTimestampInputs(normalizeCtx); err != nil {
			return err
		}
		defer func(started time.Time) { plan.timings[name] = time.Since(started) }(time.Now())
		if plan.rebuild[name] {
			return n.field(normalizeCtx, b, name, raw.fields[index])
		}
		return s.patchColdPublicationField(normalizeCtx, b, name, node, plan, patched[name])
	})
	if err != nil {
		return nil, err
	}
	return b.Finish(after.stamp)
}

// normalizeColdPublishRows passes each freshly decoded row through recovery's
// typed codec. Each point row is unique, so it can normalize that frame
// directly without recovery's second pass that assembles a whole field.
func (s *SQLiteStore) normalizeColdPublishRows(ctx context.Context, n *metadataLogicalNormalizer, name string, plan *coldPublishPlan) (map[string]reflect.Value, error) {
	result := map[string]reflect.Value{}
	rows := plan.rows[name]
	if len(rows) == 0 {
		return result, nil
	}
	index, field, _ := metadataLogicalField(name)
	keys := make([]string, 0, len(rows))
	ordinals := make([]int, 0, len(rows))
	for ordinal, key := range plan.order[name] {
		if _, ok := rows[key]; ok {
			keys = append(keys, key)
			ordinals = append(ordinals, ordinal)
		}
	}
	isMap := field.Type.Kind() == reflect.Map
	builder, err := newMetadataLogicalBuilder(ctx)
	if err != nil {
		return nil, err
	}
	defer builder.Close()
	if err := builder.BeginCollection(name, false); err != nil {
		return nil, err
	}
	for _, id := range keys {
		value := rows[id]
		if err := builder.auditJSONLocations(value); err != nil {
			return nil, err
		}
		var key reflect.Value
		if isMap {
			key = reflect.ValueOf(id).Convert(field.Type.Key())
		}
		if err := builder.Append(key, value); err != nil {
			return nil, err
		}
	}
	if err := builder.EndCollection(); err != nil {
		return nil, err
	}
	position := 0
	err = builder.source.fields[index].Children(ctx, func(key reflect.Value, item metadataLogicalNode) error {
		id, ordinal := keys[position], ordinals[position]
		position++
		if !isMap {
			key = reflect.Value{}
		}
		normalized, done, err := n.item(ctx, name, key, item, ordinal)
		if err != nil {
			return err
		}
		// The value is the caller's own memory; only its work allowance ends.
		done()
		result[id] = normalized
		return nil
	})
	if err == nil && position != len(keys) {
		err = coldPublishInexact("staged rows")
	}
	return result, err
}

// patchColdPublicationField writes field name in recovery order: unchanged
// rows copy the installed item's frames, changed rows their normalized value.
func (s *SQLiteStore) patchColdPublicationField(ctx context.Context, b *metadataLogicalBuilder, name string, node metadataLogicalNode, plan *coldPublishPlan, normalized map[string]reflect.Value) error {
	changed := map[string]bool{}
	for _, key := range plan.keys[name] {
		changed[key] = true
	}
	if err := b.BeginCollection(name, false); err != nil {
		return err
	}
	before := plan.before[name]
	if node.typ.Kind() == reflect.Slice {
		// The installed array is the before rows in recovery order (the
		// installed generation is exact at before). Each copied item's ID
		// must be its row's key.
		items := []metadataLogicalNode{}
		if err := node.Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
			items = append(items, item)
			return nil
		}); err != nil {
			return err
		}
		if len(items) != len(before) {
			return coldPublishInexact("installed items")
		}
		order := plan.order[name]
		var position map[string]int
		if len(before) != len(order) || len(order) > 0 && &before[0] != &order[0] {
			position = make(map[string]int, len(before))
			for index, key := range before {
				position[key] = index
			}
		}
		// A successful display check has walked the entire project row.
		// Use its key only on the same immutable frame and exact child.
		var verified *documentProjectIndex
		if name == "projects" {
			if prior := node.documentProjectIndex(); prior != nil && prior.recordIDs && len(prior.rows) == len(items) {
				if display := prior.display.Load(); display != nil && display.current {
					verified = prior
				}
			}
		}
		run := metadataLogicalCopyRun{b: b}
		defer run.abandon()
		for ordinal, key := range order {
			index, ok := ordinal, true
			if position != nil {
				index, ok = position[key]
			}
			if link, patched := plan.projectLinks[key]; name == "projects" && patched {
				if !ok {
					return coldPublishInexact("installed items")
				}
				if err := run.flush(); err != nil {
					return err
				}
				if err := appendColdProjectLink(ctx, b, items[index], key, link.ids); err != nil {
					return err
				}
				continue
			}
			if changed[key] {
				if err := run.flush(); err != nil {
					return err
				}
				value, ok := normalized[key]
				if !ok {
					return coldPublishInexact("missing normalized row")
				}
				if err := b.auditJSONLocations(value); err != nil {
					return err
				}
				if err := b.Append(reflect.Value{}, value); err != nil {
					return err
				}
				continue
			}
			if !ok {
				return coldPublishInexact("installed items")
			}
			item := items[index]
			if err := ctx.Err(); err != nil {
				return err
			}
			if verified == nil || verified.rows[index].id != key || verified.rows[index].node != item {
				if match, err := coldPublishItemID(ctx, item, key); err != nil {
					return err
				} else if !match {
					return coldPublishInexact("installed item key")
				}
			}
			copied, batched, err := run.add(item)
			if err != nil {
				return err
			}
			if !batched {
				if err := run.flush(); err != nil {
					return err
				}
				copied, err = b.copyNode(item)
				if err != nil {
					return err
				}
			}
			b.collectionIndex.add(copied)
			b.cost += copied.cost + uint64(item.typ.Size())*2
			b.unavailable = b.unavailable || copied.unavailable
			b.count++
		}
		if err := run.flush(); err != nil {
			return err
		}
		return b.EndCollection()
	}
	type entry struct{ key, value metadataLogicalNode }
	entries := map[string]entry{}
	if err := node.MapEntries(ctx, func(key, item metadataLogicalNode) error {
		decoded, err := key.Value(ctx, 4096)
		if err != nil {
			return err
		}
		if _, duplicate := entries[decoded.String()]; duplicate {
			return coldPublishInexact("duplicate installed key")
		}
		entries[decoded.String()] = entry{key, item}
		return nil
	}); err != nil {
		return err
	}
	if len(entries) != len(before) {
		return coldPublishInexact("installed entries")
	}
	for _, key := range before {
		if _, ok := entries[key]; !ok {
			return coldPublishInexact("installed entries")
		}
	}
	for _, key := range plan.order[name] {
		if changed[key] {
			value, ok := normalized[key]
			if !ok {
				return coldPublishInexact("missing normalized row")
			}
			if err := b.auditJSONLocations(value); err != nil {
				return err
			}
			if err := b.Append(reflect.ValueOf(key).Convert(node.typ.Key()), value); err != nil {
				return err
			}
			continue
		}
		installed, ok := entries[key]
		if !ok {
			return coldPublishInexact("installed entries")
		}
		copiedKey, err := b.copyNode(installed.key)
		if err != nil {
			return err
		}
		copiedValue, err := b.copyNode(installed.value)
		if err != nil {
			return err
		}
		b.cost += copiedKey.cost + copiedValue.cost + uint64(installed.value.typ.Size())*2 + 128
		b.unavailable = b.unavailable || copiedKey.unavailable || copiedValue.unavailable
		b.count++
	}
	return b.EndCollection()
}

// coldPublishItemID reports whether a struct item's ID is id.
func coldPublishItemID(ctx context.Context, item metadataLogicalNode, id string) (bool, error) {
	match := false
	err := item.Children(ctx, func(field reflect.Value, child metadataLogicalNode) error {
		if field.String() != "ID" {
			return nil
		}
		equal, err := child.StringEqual(ctx, id)
		match = equal
		return err
	})
	return match, err
}

// Label uses of projects, by row version: the normalizer's label counts read
// each project's labels (unless archived). A project row with the same
// version (in the same journal generation) has the same body, so its use is
// cached across publications.
type coldLabelUse struct {
	version int64
	project domain.Project // ID, LabelIDs and ArchivedAt only
}

type coldLabelCache struct {
	mu         sync.Mutex
	generation string
	identity   string
	uses       map[string]coldLabelUse
}

type coldLabelCacheKey struct {
	residency *metadataResidency
	workspace string
}

var coldLabelCaches sync.Map // coldLabelCacheKey -> *coldLabelCache

type coldLabelUses struct {
	store     *SQLiteStore
	workspace string
	cache     *coldLabelCache
}

func newColdLabelUses(s *SQLiteStore, workspace string, after *coldPublishState) *coldLabelUses {
	value, _ := coldLabelCaches.LoadOrStore(coldLabelCacheKey{s.metadataResidency, workspace}, &coldLabelCache{})
	cache := value.(*coldLabelCache)
	cache.mu.Lock()
	if cache.generation != after.generation || cache.identity != after.stamp.workspaceID {
		cache.generation, cache.identity, cache.uses = after.generation, after.stamp.workspaceID, map[string]coldLabelUse{}
	}
	cache.mu.Unlock()
	return &coldLabelUses{store: s, workspace: workspace, cache: cache}
}

func coldLabelUseOf(project domain.Project) []string {
	if project.ArchivedAt != nil {
		return nil
	}
	ids := []string{}
	for _, id := range project.LabelIDs {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// A label miss already decoded this patch row in the same read snapshot.
// Bound the earlier lifetime to one optional page. A rejected or oversized
// value follows the ordinary patch read, without changing writer admission.
type coldProjectPatch struct {
	plan    *coldPublishPlan
	budget  metadataHydrationBudget
	release func()
}

func (p *coldProjectPatch) close() {
	if p.release != nil {
		p.release()
	}
}

func (p *coldProjectPatch) keep(ctx context.Context, s *SQLiteStore, key string, raw []byte, value reflect.Value) bool {
	if p == nil || p.budget.work < 4096 {
		return false
	}
	next := p.budget
	next.work -= 4096
	if next.consume(raw) != nil {
		return false
	}
	if p.release == nil {
		_, release, err := s.tryMetadataWork(ctx, 2<<20, true)
		if err != nil {
			p.budget.work = 0
			return false
		}
		p.release = release
		p.plan.rows["projects"] = make(map[string]reflect.Value)
	}
	p.budget = next
	p.plan.rows["projects"][key] = value
	return true
}

// use returns the label use of project row key at its after version.
func (u *coldLabelUses) use(ctx context.Context, tx *sqlTx, after *coldPublishState, key string, patch *coldProjectPatch) (domain.Project, error) {
	record := after.records["projects"][key]
	u.cache.mu.Lock()
	cached, ok := u.cache.uses[key]
	u.cache.mu.Unlock()
	if ok && cached.version == record.version {
		return cached.project, nil
	}
	raw, err := u.store.readColdPublishRow(ctx, tx, u.workspace, "projects", key, record, nil)
	if err != nil {
		return domain.Project{}, err
	}
	value, err := decodeColdPublishRow(raw, reflect.TypeFor[domain.Project]())
	if err != nil {
		return domain.Project{}, err
	}
	project := value.Interface().(domain.Project)
	project = domain.Project{ID: project.ID, LabelIDs: project.LabelIDs, ArchivedAt: project.ArchivedAt}
	if patch.keep(ctx, u.store, key, raw, value) {
		// Do not give the shared cache mutable aliases into patch input.
		project.LabelIDs = slices.Clone(project.LabelIDs)
		if project.ArchivedAt != nil {
			at := *project.ArchivedAt
			project.ArchivedAt = &at
		}
	}
	u.cache.mu.Lock()
	u.cache.uses[key] = coldLabelUse{version: record.version, project: project}
	u.cache.mu.Unlock()
	return project, nil
}

// unchanged reports whether the changed project rows use the same labels
// before and after. Use the exact installed collection for a cache miss if
// its rows can be matched to the old canonical records.
func (u *coldLabelUses) unchanged(ctx context.Context, tx *sqlTx, installed *metadataLogicalSource, before, after *coldPublishState, keys []string, patch *coldProjectPatch, plan *coldPublishPlan) (bool, error) {
	previousUses := map[string][]string{}
	var missing int
	for _, key := range keys {
		record, ok := before.records["projects"][key]
		if !ok {
			previousUses[key] = nil
			continue
		}
		u.cache.mu.Lock()
		cached, known := u.cache.uses[key]
		u.cache.mu.Unlock()
		if known && cached.version == record.version {
			previousUses[key] = coldLabelUseOf(cached.project)
		} else {
			missing++
		}
	}
	if missing != 0 && coldPublishPatchShape("projects", installed, before) {
		index, _, _ := metadataLogicalField("projects")
		order := plan.arrayOrder(before, "projects")
		owner := &ResourceRead{store: u.store}
		defer owner.Close()
		// Recovery preserves project IDs, label IDs and archive state through
		// normalization, in canonical row order.
		count := 0
		err := installed.fields[index].Children(ctx, func(ordinal reflect.Value, item metadataLogicalNode) error {
			position := int(ordinal.Int())
			count++
			if position >= len(order) {
				return nil
			}
			key := order[position]
			if _, changed := slices.BinarySearch(keys, key); !changed {
				return nil
			}
			if _, known := previousUses[key]; known {
				return nil
			}
			raw, err := owner.projectNode(ctx, item, "ID", "LabelIDs", "ArchivedAt")
			if err != nil {
				return err
			}
			project := raw.Interface().(domain.Project)
			if project.ID == key {
				previousUses[key] = coldLabelUseOf(project)
			}
			return nil
		})
		if errors.Is(err, ErrMetadataWorkBudget) || errors.Is(err, errMetadataWorkContended) {
			// A full work budget only means the previous uses stay unknown; the
			// publication still patches, without treating label counts as unchanged.
			return false, nil
		}
		if err != nil || count != len(order) {
			return false, err
		}
	}
	for _, key := range keys {
		previous, known := previousUses[key]
		if !known {
			return false, nil
		}
		var current []string
		if _, ok := after.records["projects"][key]; ok {
			project, err := u.use(ctx, tx, after, key, patch)
			if err != nil {
				return false, err
			}
			current = coldLabelUseOf(project)
		}
		if !slices.Equal(previous, current) {
			return false, nil
		}
	}
	return true, nil
}

// all returns the label uses of every project row after, as the raw projects
// field the normalizer's index counts labels from.
func (u *coldLabelUses) all(ctx context.Context, tx *sqlTx, after *coldPublishState) (reflect.Value, error) {
	keys := make([]string, 0, len(after.records["projects"]))
	for key := range after.records["projects"] {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	projects := make([]domain.Project, 0, len(keys))
	for _, key := range keys {
		project, err := u.use(ctx, tx, after, key, nil)
		if err != nil {
			return reflect.Value{}, err
		}
		projects = append(projects, project)
	}
	u.cache.mu.Lock()
	for key := range u.cache.uses {
		if _, ok := after.records["projects"][key]; !ok {
			delete(u.cache.uses, key)
		}
	}
	u.cache.mu.Unlock()
	return reflect.ValueOf(projects), nil
}

// publishColdLegacyWriteIncremental tries the incremental publication of
// base; it reports whether it installed the image (or found it exact).
func (s *SQLiteStore) publishColdLegacyWriteIncremental(ctx context.Context, base *coldPublishBase) bool {
	started := time.Now()
	unchanged, err := s.publishColdIncrementalLocked(ctx, base)
	if err != nil {
		reason := err.Error()
		if !errors.Is(err, errColdPublishInexact) {
			slog.Warn("bounded metadata: incremental COLD publication failed; reloading", "workspace", base.workspace, "error", err)
			reason = "error"
		} else {
			reason = strings.TrimPrefix(reason, errColdPublishInexact.Error()+": ")
		}
		noteColdPublishFallback(reason)
		return false
	}
	if unchanged {
		coldPublishUnchanged.Add(1)
		return true
	}
	coldPublishIncrementals.Add(1)
	coldPublishIncrementalNanos.Add(int64(time.Since(started)))
	return true
}
