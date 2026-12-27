package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// Read-after-write across servers.
//
// Each server keeps workspace metadata (teams, members, settings, API keys…)
// in memory and applies another server's change when its peer event arrives:
// asynchronously, batched per workspace. A request that reached this server
// right after the change was committed elsewhere used to see the old copy
// (a workspace created a moment ago was "not found", a new team "invalid").
//
// SQL revisions, authorization epochs and durable heads are authoritative in
// shadow/on mode. Redis only wakes the consumer. Requests wait for a shared
// install when the copy is behind, and return an error if freshness cannot be
// established. Off retains the Redis version/reload flow, with the same error
// handling and shared background reload lifetime.

type workspaceVersions struct {
	mu        sync.Mutex
	applied   map[string]int64
	loading   map[string]*workspaceReload
	saveRetry map[string]time.Time // next optional refresh after exhaustion
	retries   map[string]*repairRetry
	wakes     sync.Map
	repairs   int
	queued    map[string]bool
	dispatch  sync.Once
	ready     chan struct{}
}

type repairRetry struct {
	timer *serverTimer
	delay time.Duration
}

type workspaceReload struct {
	done    chan struct{}
	started time.Time
	err     error
	// A reader can interrupt the optional attempt and its retry delay.
	cancelSave  context.CancelFunc
	reader      chan struct{}
	progress    *store.RefreshProgress
	saveNow     chan struct{} // A save interrupts the initial key-use delay.
	savePending bool          // another save asked for a refresh during this load
}

func (s *server) forgetSaveRetry(workspace string) {
	v := &s.workspaceVersions
	v.mu.Lock()
	defer v.mu.Unlock()
	// A new owner of this key may already have requested a repair.
	if !s.store.SaveCatchUpPending(workspace) {
		v.clearRetry(workspace)
		delete(v.saveRetry, workspace)
	}
}

var diagnoseWorkspaceReload func(time.Time, time.Duration, store.WorkspaceReloadTrace, error)

// An event can arrive after the candidate was discarded, partially
// installed or displaced. Do not let its notification fill a local gap.
func (s *server) advanceOwn(workspace string, n int64, event domain.RealtimeEvent) {
	v := &s.workspaceVersions
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.applied == nil {
		v.applied = map[string]int64{}
	}
	if v.applied[workspace] != n-1 {
		return
	}
	if (event.Type == "user_settings.updated" || event.Type == "pulse.summary_scheduled" || event.Type == "oauth_authorization.revoked") && s.store != nil && s.store.WorkspaceNeedsRefresh(workspace) {
		return
	}
	if event.Type == "project.updated" && s.store.BoundedMetadataEnabled() && !s.store.InstalledProjectEvent(workspace, event.ID) {
		return
	}
	v.applied[workspace] = n
}

// record notes that this server's copy includes every change up to n.
func (v *workspaceVersions) record(workspace string, n int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.applied == nil {
		v.applied = map[string]int64{}
	}
	if n > v.applied[workspace] {
		v.applied[workspace] = n
	}
}

func (v *workspaceVersions) current(workspace string) int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.applied[workspace]
}

func (s *server) workspaceVersionKey(workspace string) string {
	return s.coordinator.CacheKey(workspace, "statever", "")
}

// bumpWorkspaceVersion marks a committed change to a workspace's state for
// every server. It runs before the change's peer event is published.
func (s *server) bumpWorkspaceVersion(workspace string, event domain.RealtimeEvent) {
	if s.coordinator == nil || workspace == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	n, err := s.coordinator.CacheIncr(ctx, s.workspaceVersionKey(workspace))
	if err != nil {
		log.Printf("Redis workspace version workspace=%s: %v", workspace, err)
		return
	}
	s.advanceOwn(workspace, n, event)
}

// sharedWorkspaceVersion is the newest committed change version in Redis.
func (s *server) sharedWorkspaceVersion(ctx context.Context, workspace string) (int64, error) {
	raw, err := s.coordinator.CacheGet(ctx, s.workspaceVersionKey(workspace))
	if err != nil || len(raw) == 0 {
		return 0, err
	}
	return strconv.ParseInt(string(raw), 10, 64)
}

const workspaceFreshnessTimeout = 3 * time.Second

// ensureCurrentWorkspace makes this server's copy of the workspace include
// every change committed by any server before the call (see above).
func (s *server) ensureCurrentWorkspace(ctx context.Context, workspace string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Without authentication a request can leave the workspace out and read
	// the default one. The request itself keeps its empty key: public routes
	// answer it differently from a request that names a workspace.
	if workspace == "" && s.authDisabled && s.store != nil {
		key := s.store.DefaultWorkspaceKey()
		err := s.ensureCurrentNamedWorkspace(ctx, key)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Another server removed or renamed the default workspace. The request
		// named none, so it reads the one that is the default without it.
		if s.store.DefaultWorkspaceKey() == key {
			reload, cancel := context.WithTimeout(ctx, workspaceFreshnessTimeout)
			err = s.store.ReloadAllWorkspaces(reload)
			cancel()
			if err != nil {
				return err
			}
		}
		workspace = s.store.DefaultWorkspaceKey()
	}
	return s.ensureCurrentNamedWorkspace(ctx, workspace)
}

func (s *server) ensureCurrentNamedWorkspace(ctx context.Context, workspace string) error {
	if workspace == "" {
		return nil
	}
	peers := s.coordinator != nil
	unpublished := s.store != nil && s.store.WorkspaceNeedsRefresh(workspace)
	if !peers && !unpublished {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, workspaceFreshnessTimeout)
	defer cancel()
	var first store.PeerWorkspaceState
	if unpublished {
		if peers {
			// A shared install may finish behind SQL. Keep this request's
			// original boundary for both peer modes.
			var err error
			first, err = s.store.WorkspacePeerState(ctx, workspace)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if err := s.refreshUnpublishedWorkspace(ctx, workspace, &first); err != nil {
			return err
		}
	}
	if !peers {
		return nil
	}
	pending := unpublished && s.store.WorkspaceNeedsRefresh(workspace)
	if s.copyFollowsPeers() || pending {
		return s.awaitCoveringCopy(ctx, workspace, first)
	}
	shared, err := s.sharedWorkspaceVersion(ctx, workspace)
	if err != nil {
		// Preserve the legacy Redis outage path: load only missing workspaces.
		shared = 0
	}
	present := s.store.HasWorkspace(workspace)
	applied := s.workspaceVersions.current(workspace)
	if present && shared > applied {
		// A bounded writer can install the exact generation before the
		// legacy Redis version counter is observed here. Confirm that
		// installed state against SQL before accepting it as fresh.
		state, stateErr := s.store.WorkspacePeerState(ctx, workspace)
		if stateErr == nil && state.Current {
			s.workspaceVersions.record(workspace, shared)
			return nil
		}
		if stateErr == nil {
			if s.store.WorkspaceCovers(workspace, first, state) {
				return nil
			}
			first = state
		}
	}
	if present && shared <= applied {
		if shared < applied && err == nil {
			// Redis lost the counter (flushed or replaced): start over from it.
			s.workspaceVersions.mu.Lock()
			s.workspaceVersions.applied[workspace] = shared
			s.workspaceVersions.mu.Unlock()
		}
		return nil
	}
	err = s.reloadWorkspaceDeadlineResult(workspace, shared, s.reloadWorkspaceTo(ctx, workspace, shared))
	if err != nil || ctx.Err() != nil || !s.store.BoundedMetadataEnabled() {
		return err
	}
	return s.awaitCoveringCopy(ctx, workspace, first)
}

// copyFollowsPeers: ensureCurrentWorkspace compares the copy with SQL for every
// request. Otherwise it trusts what this server's own writes installed.
func (s *server) copyFollowsPeers() bool {
	return s.coordinator != nil && s.recordPeerSyncMode() != "off"
}

// awaitCoveringCopy waits until the installed copy is current, or includes
// everything that was committed at this request's first probe while access is
// still what it was then. Under steady commits of other servers a copy is
// rarely current when a refresh ends. That a refresh ended proves nothing by
// itself: it may have read SQL before this request began. If access changed
// meanwhile, the copy has to include that change too.
func (s *server) awaitCoveringCopy(ctx context.Context, workspace string, first store.PeerWorkspaceState) error {
	for {
		state, err := s.store.WorkspacePeerState(ctx, workspace)
		if err != nil {
			return err
		}
		if state.Current || s.store.WorkspaceCovers(workspace, first, state) {
			return nil
		}
		if !first.SameAccess(state) {
			first = state
		}
		current, err := s.waitForPeerRefresh(ctx, workspace)
		if err != nil {
			return err
		}
		if current {
			return nil
		}
	}
}

// refreshUnpublishedWorkspace waits until the copy includes the writes this
// server committed but could not install. Requests share one reload.
func (s *server) refreshUnpublishedWorkspace(ctx context.Context, workspace string, first ...*store.PeerWorkspaceState) error {
	// The first load may predate the request. Its successor cannot.
	for loads := 0; loads < 2 && s.store.WorkspaceNeedsRefresh(workspace); {
		v := &s.workspaceVersions
		v.mu.Lock()
		load := v.loading[workspace]
		joined := load != nil
		if joined {
			load.joinReader()
		} else {
			progress := new(store.RefreshProgress)
			load = s.startPeerRefreshLocked(workspace, func(ctx context.Context, key string) error { return progress.Refresh(ctx, s.store, key) })
			load.progress = progress
		}
		v.mu.Unlock()
		if err := load.wait(ctx); err != nil {
			// A local commit can supersede every snapshot of the first load.
			// Spend the remaining load on a fresh SQL and access check.
			if loads == 0 && load.progress != nil && errors.Is(err, store.ErrWorkspaceReloadRace) && s.store.WorkspaceNeedsRefresh(workspace) {
				loads++
				continue
			}
			return err
		}
		if load.reader == nil { // Joining an optional save can cancel it before it reads.
			if (!joined || loads > 0) && load.progress != nil && load.progress.Covers(s.store, workspace) {
				return nil
			}
			loads++
		}
	}
	// A shared load may predate the latest mark.
	if len(first) > 0 && s.store.WorkspaceNeedsRefresh(workspace) {
		*first[0] = store.PeerWorkspaceState{}
	}
	return nil
}

var errPeerReadAdmitted = errors.New("request admitted to peer snapshot")

// A write's deadline limits only its own wait, whoever started the reload.
func (load *workspaceReload) wait(ctx context.Context) error {
	if choose, _ := ctx.Value(peerReadProbe{}).(func() bool); choose != nil && choose() {
		return errPeerReadAdmitted
	}
	defer telemetry.Begin(ctx, telemetry.WorkspacePeerWait).End()
	write := store.WriteAdmissionFrom(ctx)
	if write != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, write.Deadline())
		defer cancel()
	}
	select {
	case <-load.done:
		return load.err
	case <-ctx.Done():
	}
	// Both channels can be ready. A completed reload decides the result.
	select {
	case <-load.done:
		return load.err
	default:
	}
	if write != nil {
		return store.PreWriteDatabaseError(ctx.Err())
	}
	return ctx.Err()
}

func (s *server) startSaveCatchUp(workspace string) {
	v := &s.workspaceVersions
	// A publisher can hold both store locks. Readers take them under
	// v.mu, so hand contention to a single dispatcher for this server.
	if v.mu.TryLock() {
		s.startPeerRefreshLocked(workspace, nil)
		v.mu.Unlock()
		return
	}
	v.dispatch.Do(func() {
		v.ready = make(chan struct{}, 1)
		s.goBackground(func(ctx context.Context) {
			for {
				select {
				case <-ctx.Done():
					return
				case <-v.ready:
					v.wakes.Range(func(key, _ any) bool {
						v.wakes.Delete(key)
						s.startPeerRefresh(key.(string), nil)
						return true
					})
				}
			}
		})
	})
	v.wakes.Store(workspace, true)
	select {
	case v.ready <- struct{}{}:
	default:
	}
}

// Each attempt releases the build slot before the next delay. Readers
// recheck the mark after joining and can start the normal recovery then.
func (s *server) catchUpSave(ctx context.Context, workspace string, load *workspaceReload) error {
	saveNow := load.saveNow
	delays := [...]time.Duration{0, 2 * time.Millisecond, 8 * time.Millisecond, 32 * time.Millisecond}
	if saveNow != nil {
		delays = [...]time.Duration{0, 50 * time.Millisecond, 200 * time.Millisecond, 800 * time.Millisecond}
	}
	for _, delay := range delays {
		if delay == 0 && saveNow != nil {
			continue
		}
		if delay != 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-load.reader:
				timer.Stop()
				return nil
			case <-saveNow:
				timer.Stop()
			case <-timer.C:
			}
			saveNow = nil
		}
		s.workspaceVersions.mu.Lock()
		// The timer and reader can become ready together. Give the reader
		// priority before entering the build slot, including on attempt one.
		select {
		case <-load.reader:
			s.workspaceVersions.mu.Unlock()
			return nil
		default:
		}
		attempt, cancel := context.WithCancel(ctx)
		load.cancelSave = cancel
		s.workspaceVersions.mu.Unlock()
		s.store.TrySaveCatchUp(attempt, workspace)
		interrupted := attempt.Err() != nil
		cancel()
		if interrupted || !s.store.SaveCatchUpPending(workspace) {
			return ctx.Err()
		}
	}
	return ctx.Err()
}

// Called under workspaceVersions.mu. Only optional work is interruptible.
// The reader waits for cleanup before it can own the shared slot.
func (load *workspaceReload) joinReader() {
	if load.reader != nil {
		if load.cancelSave != nil {
			load.cancelSave()
		}
		select {
		case <-load.reader:
		default:
			close(load.reader)
		}
	}
}

// A request's deadline stops its wait, not the shared install. Otherwise a
// large fallback snapshot can be decoded and discarded on every retry.
func (s *server) startWorkspacePeerRefresh(workspace string) *workspaceReload {
	return s.startPeerRefresh(workspace, s.syncPeerWorkspace)
}

// A nil callback requests only the optional incremental save refresh.
func (s *server) startPeerRefresh(workspace string, syncPeer func(context.Context, string) error) *workspaceReload {
	s.workspaceVersions.mu.Lock()
	defer s.workspaceVersions.mu.Unlock()
	return s.startPeerRefreshLocked(workspace, syncPeer)
}

func (s *server) startPeerRefreshLocked(workspace string, syncPeer func(context.Context, string) error) *workspaceReload {
	versions := &s.workspaceVersions
	if syncPeer == nil {
		if !s.store.SaveCatchUpPending(workspace) {
			versions.clearRetry(workspace)
			if load := versions.loading[workspace]; load != nil {
				load.joinReader()
			}
			return nil
		}
		if time.Now().Before(versions.saveRetry[workspace]) {
			return nil
		}
	}
	if versions.loading == nil {
		versions.loading = map[string]*workspaceReload{}
	}
	load := versions.loading[workspace]
	if load != nil {
		if syncPeer == nil {
			load.savePending = true
			// Senders hold versions.mu, so a single buffered wake suffices.
			if load.saveNow != nil && len(load.saveNow) == 0 && !s.store.OnlyKeyUsePending(workspace) {
				load.saveNow <- struct{}{}
			}
		} else {
			load.joinReader()
		}
	} else {
		// Leave the workspace slot free for a reader until a worker is available.
		if syncPeer == nil && versions.repairs >= 2 {
			if versions.queued == nil {
				versions.queued = make(map[string]bool)
			}
			versions.queued[workspace] = true
			return nil
		}
		load = &workspaceReload{done: make(chan struct{}), started: time.Now(), savePending: versions.queued[workspace]}
		delete(versions.queued, workspace)
		if syncPeer == nil {
			versions.repairs++
			load.reader = make(chan struct{}, 1)
			if s.store.OnlyKeyUsePending(workspace) {
				load.saveNow = make(chan struct{}, 1)
			}
			syncPeer = func(ctx context.Context, ws string) error { return s.catchUpSave(ctx, ws, load) }
		}
		versions.loading[workspace] = load
		if !s.goBackground(func(context.Context) {
			// Like the Redis listener, this worker installs peer commits.
			// Keep the catch-up policy off the waiting requests.
			workerCtx, cancel := context.WithTimeout(store.WithPeerInstall(s.workerContext()), workspaceReloadTimeout)
			defer cancel()
			var trace store.WorkspaceReloadTrace
			if load.reader != nil || diagnoseWorkspaceReload != nil {
				workerCtx = store.WithWorkspaceReloadTrace(workerCtx, &trace)
			}
			err := syncPeer(workerCtx, workspace)
			if diagnoseWorkspaceReload != nil {
				diagnoseWorkspaceReload(load.started, 0, trace, err)
			}
			versions.mu.Lock()
			// An optional timeout never becomes a request error.
			if load.reader == nil {
				load.err = err
			}
			delete(versions.loading, workspace)
			s.retryRepairLocked(workspace, load, trace.RepairAdvanced)
			if load.reader != nil {
				versions.repairs--
				for key := range versions.queued {
					delete(versions.queued, key)
					s.startPeerRefreshLocked(key, nil)
					if versions.repairs == 2 {
						break
					}
				}
			}
			close(load.done)
			versions.mu.Unlock()
		}) {
			load.err = context.Canceled
			if load.reader != nil {
				versions.repairs--
			}
			delete(versions.loading, workspace)
			close(load.done)
		}
	}
	return load
}

func (v *workspaceVersions) clearRetry(workspace string) {
	delete(v.queued, workspace)
	if retry := v.retries[workspace]; retry != nil {
		if retry.timer != nil {
			retry.timer.Stop()
		}
		delete(v.retries, workspace)
		delete(v.saveRetry, workspace)
	}
}

// Called with the slot locked. A new mark cannot shorten a refusal's
// pause, and a timer never owns the slot while a reader needs it.
func (s *server) retryRepairLocked(workspace string, load *workspaceReload, advanced bool) {
	v := &s.workspaceVersions
	retry := v.retries[workspace]
	if load.reader == nil && !load.savePending && retry == nil {
		return
	}
	if !s.store.SaveCatchUpPending(workspace) {
		v.clearRetry(workspace)
		return
	}
	if retry != nil && retry.timer != nil {
		return
	}
	if v.retries == nil {
		v.retries = make(map[string]*repairRetry)
		v.saveRetry = make(map[string]time.Time)
	}
	if retry == nil {
		retry = &repairRetry{}
		v.retries[workspace] = retry
	}
	// A mark during an ordinary reader gets its first attempt promptly.
	// Four attempts take at least 42 ms. Progress resets the pause even
	// if another commit has already requested the next round.
	delay := 2 * time.Millisecond
	select {
	case <-load.reader: // Keep a short wake if the reader leaves.
	default:
		if advanced {
			retry.delay = 0
		} else if load.reader != nil {
			delay = min(time.Second, max(100*time.Millisecond, 2*retry.delay))
			retry.delay = delay
		}
		v.saveRetry[workspace] = time.Now().Add(delay)
	}
	retry.timer = s.backgroundWork().afterFunc(delay, func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		if v.retries[workspace] == retry {
			retry.timer = nil
			s.startPeerRefreshLocked(workspace, nil)
		}
	})
}

// waitForPeerRefresh returns current when an authoritative probe completed
// after the request deadline. The caller must not reuse the expired context
// after that result.
func (s *server) waitForPeerRefresh(ctx context.Context, workspace string) (current bool, err error) {
	load := s.startWorkspacePeerRefresh(workspace)
	err = load.wait(ctx)
	if err == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = ctx.Err()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		return false, err
	}
	// Probe an expired waiter only. Preserve the worker's own failure.
	select {
	case <-load.done:
		if load.err != nil {
			return false, load.err
		}
	default:
	}
	if s.probeWorkspaceCurrent(workspace) {
		return true, nil
	}
	return false, err
}

func (s *server) probeWorkspaceCurrent(workspace string) bool {
	probeCtx, cancel := context.WithTimeout(s.store.WorkerContext(), workspaceFreshnessProbeTimeout)
	defer cancel()
	state, err := s.store.WorkspacePeerState(probeCtx, workspace)
	return err == nil && state.Current
}

func (s *server) reloadWorkspaceDeadlineResult(workspace string, target int64, err error) error {
	if !errors.Is(err, context.DeadlineExceeded) || !s.probeWorkspaceCurrent(workspace) {
		return err
	}
	if target > 0 {
		s.workspaceVersions.record(workspace, target)
	}
	return nil
}

// Keep the coordinated server's unknown-workspace response even when
// the account request needs only the existence of the supplied key.
func (s *server) requireKnownWorkspace(w http.ResponseWriter, r *http.Request, workspace string) bool {
	if s.coordinator == nil || workspace == "" {
		return s.workspaceCheckResult(w, r, workspace, workspaceCheckStart(), r.Context().Err())
	}
	started := workspaceCheckStart()
	ctx, cancel := context.WithTimeout(r.Context(), workspaceFreshnessTimeout)
	defer cancel()
	_, err := s.store.WorkspaceIDForKey(ctx, workspace)
	if errors.Is(err, store.ErrAuthForbidden) {
		err = sql.ErrNoRows
	}
	return s.workspaceCheckResult(w, r, workspace, started, err)
}

func (s *server) requireCurrentWorkspace(w http.ResponseWriter, r *http.Request, workspace string) bool {
	started := workspaceCheckStart()
	timing := telemetry.Begin(r.Context(), telemetry.WorkspaceFreshness)
	err := s.ensureCurrentWorkspace(r.Context(), workspace)
	timing.End()
	return s.workspaceCheckResult(w, r, workspace, started, err)
}

func (s *server) workspaceCheckResult(w http.ResponseWriter, r *http.Request, workspace string, started time.Time, err error) bool {
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "workspace not found")
		} else {
			diagnoseWorkspaceRefusal(s, r, workspace, err, started)
			if isPublicDirectoryRequest(r) {
				logDirectoryRefusal(r, "workspace", directoryRefusalCause(err), workBudgetLogAttrs(err)...)
			}
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusServiceUnavailable, "Workspace is temporarily unavailable")
		}
		return false
	}
	return true
}

// reloadWorkspaceTo reloads the workspace unless a reload in flight or done
// meanwhile already brought it to version target.
func (s *server) reloadWorkspaceTo(ctx context.Context, workspace string, target int64) error {
	return s.reloadWorkspaceTarget(ctx, workspace, target, nil)
}

// A request waiting for an older install can prove the newer target
// without rebuilding. A Redis batch has separate event coverage rules.
func (s *server) reloadWorkspaceTarget(ctx context.Context, workspace string, target int64, batch []domain.RealtimeEvent) error {
	request := batch == nil
	joined := false
	versions := &s.workspaceVersions
	bounded := s.store != nil && s.store.BoundedMetadataEnabled()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		versions.mu.Lock()
		if versions.applied == nil {
			versions.applied = map[string]int64{}
		}
		if versions.loading == nil {
			versions.loading = map[string]*workspaceReload{}
		}
		if target > 0 && versions.applied[workspace] >= target && s.store.HasWorkspace(workspace) {
			versions.mu.Unlock()
			return nil
		}
		if inFlight := versions.loading[workspace]; inFlight != nil {
			inFlight.joinReader()
			versions.mu.Unlock()
			if err := inFlight.wait(ctx); err != nil {
				return err
			}
			if inFlight.reader != nil {
				// The batch version was sampled before joining. Recheck
				// its event head against the newly installed snapshot.
				if batch != nil && s.installedLegacyProjectBatch(ctx, workspace, batch) {
					return nil
				}
			} else if target <= 0 || !bounded {
				return nil
			}
			// A reload shared with the peer worker can have captured a
			// lower version. Recheck the target before serving this read.
			joined = true
			continue
		}
		load := &workspaceReload{done: make(chan struct{}), started: time.Now()}
		versions.loading[workspace] = load
		versions.mu.Unlock()

		// The reload outlives the request that started it. A large workspace
		// can take longer to decode than a request waits (3s); cancelling it
		// then threw the decoded copy away without recording the version, so
		// the next request decoded the whole workspace again, and again, while
		// the server was already short of memory. The requester still stops
		// waiting at its own deadline and returns an error. It does
		// not outlive the store: closing it (shutdown) ends the reload, which
		// then decodes nothing more.
		if !s.goBackground(func(context.Context) {
			parent, stop := s.detachedContext(ctx)
			defer stop()
			// It installs other servers' commits: its install goes ahead of
			// writers queued on this server (store.WithPeerInstall).
			reloadCtx, cancel := context.WithTimeout(store.WithPeerInstall(parent), workspaceReloadTimeout)
			defer cancel()
			var (
				version     int64
				versionErr  error
				err         error
				versionWait time.Duration
				trace       store.WorkspaceReloadTrace
			)
			defer func() {
				if recover() != nil {
					err = errors.New("workspace reload failed")
				}
				if diagnoseWorkspaceReload != nil {
					diagnoseWorkspaceReload(load.started, versionWait, trace, err)
				}
				if elapsed := time.Since(load.started); err != nil {
					log.Printf("Reload workspace failed after %s", elapsed.Round(time.Millisecond))
				} else if elapsed > time.Second {
					log.Printf("Reload workspace took %s", elapsed.Round(time.Millisecond))
				}
				versions.mu.Lock()
				delete(versions.loading, workspace)
				load.err = err
				if err == nil && versionErr == nil && version > versions.applied[workspace] {
					versions.applied[workspace] = version
				}
				s.retryRepairLocked(workspace, load, false)
				close(load.done)
				versions.mu.Unlock()
			}()
			// Read the version first: the reload then includes every change it
			// counts (a writer commits before it bumps the version).
			version, versionErr = s.sharedWorkspaceVersion(reloadCtx, workspace)
			if diagnoseWorkspaceReload != nil {
				versionWait = time.Since(load.started)
			}
			// Only the elected successor probes, after sampling its own
			// target. An older worker's snapshot cannot prove this version.
			if request && joined && versionErr == nil && version >= target && s.store.HasWorkspace(workspace) &&
				s.store.InstalledWorkspaceCurrent(reloadCtx, workspace) {
				return
			}
			reload := s.store.ReloadPeerWorkspace
			if s.reloadWorkspaceFn != nil {
				reload = s.reloadWorkspaceFn
			}
			if diagnoseWorkspaceReload != nil {
				reloadCtx = store.WithWorkspaceReloadTrace(reloadCtx, &trace)
			}
			err = reload(reloadCtx, workspace)
		}) {
			versions.mu.Lock()
			load.err = context.Canceled
			delete(versions.loading, workspace)
			close(load.done)
			versions.mu.Unlock()
		}
		return load.wait(ctx)
	}
}

// workspaceReloadTimeout bounds one shared reload of a workspace's metadata.
const workspaceReloadTimeout = 2 * time.Minute

// A request can race the shared refresh completing just after its own
// freshness deadline. A short authoritative probe avoids returning 503 in
// that narrow window without allowing stale metadata through.
const workspaceFreshnessProbeTimeout = 50 * time.Millisecond
