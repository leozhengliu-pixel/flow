package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type eventAuthority struct {
	version store.EventSourceVersion
	epoch   string
}

type eventAuthorityRead struct {
	done              chan struct{}
	value             eventAuthority
	err               error
	ready             chan struct{}
	arrived, expected int
}

type eventDeliveryKey struct{}
type eventDeliverySuppressKey struct{}
type eventAccessRefreshKey struct{}
type eventDelivery struct {
	id             string
	viewers, ready int
}

// Keep projection selection independent of how many streams can join now.
type eventViewers struct {
	total, ready int
	departed     *atomic.Int32
}

// Only the scheduling hint changes. Projection selection stays fixed for
// this event. A late reader must still open a new cohort after SQL starts.
func (v eventViewers) remaining() eventViewers {
	if v.departed != nil {
		v.ready -= int(v.departed.Load())
	}
	return v
}

type eventDeliveryCounts struct {
	mu     sync.Mutex
	counts map[string]eventViewers
	order  []string
}

func (h *realtimeHub) eventDeliveryViewers(workspace, identity string, resource bool, queued ...realtimeEventKey) eventViewers {
	cache := &h.rules.deliveries
	key := workspace + "|" + identity
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if viewers, exists := cache.counts[key]; exists {
		return viewers.remaining()
	}
	h.mu.Lock()
	var viewers eventViewers
	for _, subscriber := range h.subscribers[workspace] {
		subscriber.mu.Lock()
		// A connection reading its head or replaying old changes cannot
		// join a live projection yet. Do not wait for it to arrive.
		if !subscriber.closed && (!resource || !subscriber.syncV2) {
			viewers.total++
			// A transport registered after publication, or one that already
			// released this event, cannot join its next SQL read. Count it
			// for projection selection, but do not wait for it. Direct readers
			// do not acknowledge frames, so keep their original estimate.
			if !subscriber.handshaking {
				if !subscriber.managed || len(queued) == 0 {
					viewers.ready++
				} else if hold, ok := subscriber.held[queued[0]]; ok {
					// Register while holding subscriber.mu. A concurrent release can
					// only occur before the lookup or after the counter is attached.
					if viewers.departed == nil {
						viewers.departed = new(atomic.Int32)
					}
					hold.departed = viewers.departed
					subscriber.held[queued[0]] = hold
					viewers.ready++
				}
			}
		}
		subscriber.mu.Unlock()
	}
	h.mu.Unlock()
	if cache.counts == nil {
		cache.counts = map[string]eventViewers{}
	}
	if len(cache.order) == eventSourceCacheEntries {
		delete(cache.counts, cache.order[0])
		cache.order = cache.order[1:]
	}
	cache.counts[key] = viewers
	cache.order = append(cache.order, key)
	return viewers.remaining()
}

func (s *server) eventDeliveryRequest(r *http.Request, event domain.RealtimeEvent) *http.Request {
	if s.realtime == nil || r.URL.Path != "/api/realtime/events" || event.ID == "" {
		return r
	}
	if suppressed, _ := r.Context().Value(eventDeliverySuppressKey{}).(bool); suppressed {
		return r
	}
	identity := (&EventSource{event: event}).cacheKey()
	viewers := s.realtime.eventDeliveryViewers(workspaceKey(r), identity, syncResourceEvent(event.Type), eventKey(event))
	if viewers.total == 0 {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), eventDeliveryKey{}, eventDelivery{id: identity, viewers: min(viewers.total, eventAccessCacheEntries), ready: min(viewers.ready, eventAccessCacheEntries)}))
}

func eventAuthorityKey(ctx context.Context, workspace, phase string) string {
	delivery, _ := ctx.Value(eventDeliveryKey{}).(eventDelivery)
	return fmt.Sprintf("%s|%s|%s", workspace, phase, delivery.id)
}

// Seal each cohort before reading authority. A caller arriving after the SQL
// starts must not inherit a proof that could predate its delivery boundary.
type eventAuthorityReads struct {
	mu      sync.Mutex
	pending map[string]*eventAuthorityRead
}

func (s *server) readEventAuthority(ctx context.Context, workspace string) (eventAuthority, error) {
	return s.readEventAuthorityForPhase(ctx, workspace, "validate")
}

func (s *server) readEventProjectionAuthority(ctx context.Context, workspace string) (eventAuthority, error) {
	return s.readEventAuthorityForPhase(ctx, workspace, "refresh")
}

func (s *server) readEventAuthorityForPhase(ctx context.Context, workspace, phase string) (eventAuthority, error) {
	read := func(readCtx context.Context) (eventAuthority, error) {
		version, epoch, err := s.store.RealtimeSourceVersionAndEpoch(readCtx, workspace)
		return eventAuthority{version, epoch}, err
	}
	if s.realtime == nil || !s.store.RealtimeEpochsReady() {
		return read(ctx)
	}
	return s.realtime.rules.authority.load(ctx, eventAuthorityKey(ctx, workspace, phase), read)
}

func (s *server) readLiveEventEpoch(ctx context.Context, workspace, phase string) (eventAuthority, error) {
	read := func(readCtx context.Context) (eventAuthority, error) {
		workspaceID, epoch, err := s.store.LiveAuthzEpoch(readCtx, workspace)
		return eventAuthority{version: store.EventSourceVersion{WorkspaceID: workspaceID}, epoch: epoch}, err
	}
	if s.realtime == nil || !s.store.RealtimeEpochsReady() {
		return read(ctx)
	}
	return s.realtime.rules.authority.load(ctx, eventAuthorityKey(ctx, workspace, phase), read)
}

func (s *server) readEventSourceVersion(ctx context.Context, workspace string) (eventAuthority, error) {
	read := func(readCtx context.Context) (eventAuthority, error) {
		version, err := s.store.RealtimeSourceVersion(readCtx, workspace)
		return eventAuthority{version: version}, err
	}
	if s.realtime == nil || !s.store.RealtimeEpochsReady() {
		return read(ctx)
	}
	return s.realtime.rules.authority.load(ctx, eventAuthorityKey(ctx, workspace, "source"), read)
}

func (cache *eventAuthorityReads) load(ctx context.Context, workspace string, read func(context.Context) (eventAuthority, error)) (eventAuthority, error) {
	if err := ctx.Err(); err != nil {
		return eventAuthority{}, err
	}
	cache.mu.Lock()
	if pending := cache.pending[workspace]; pending != nil {
		pending.arrived++
		if pending.arrived == pending.expected {
			close(pending.ready)
		}
		cache.mu.Unlock()
		select {
		case <-ctx.Done():
			return eventAuthority{}, ctx.Err()
		case <-pending.done:
			if err := ctx.Err(); err != nil {
				return eventAuthority{}, err
			}
			return pending.value, pending.err
		}
	}
	if cache.pending == nil {
		cache.pending = map[string]*eventAuthorityRead{}
	}
	if len(cache.pending) >= eventSourceCacheEntries*2 {
		cache.mu.Unlock()
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return read(readCtx)
	}
	delivery, _ := ctx.Value(eventDeliveryKey{}).(eventDelivery)
	pending := &eventAuthorityRead{done: make(chan struct{}), ready: make(chan struct{}), arrived: 1, expected: max(1, delivery.ready)}
	cache.pending[workspace] = pending
	cache.mu.Unlock()
	if pending.expected > 1 {
		timer := time.NewTimer(15 * time.Millisecond)
		select {
		case <-pending.ready:
		case <-timer.C:
		}
		timer.Stop()
	} else {
		runtime.Gosched()
	}
	cache.mu.Lock()
	delete(cache.pending, workspace)
	shared := pending.arrived > 1
	cache.mu.Unlock()
	readCtx := ctx
	if shared {
		readCtx = context.WithoutCancel(ctx)
	}
	readCtx, cancel := context.WithTimeout(readCtx, 2*time.Second)
	pending.value, pending.err = read(readCtx)
	cancel()
	close(pending.done)
	if err := ctx.Err(); err != nil {
		return eventAuthority{}, err
	}
	return pending.value, pending.err
}

const (
	eventAccessCacheEntries = 4096
	eventAccessCacheBytes   = 32 << 20
)

type eventAccessMode uint8

const (
	strictEventAccess eventAccessMode = iota
	liveProjectAccess
	liveResyncAccess
)

type eventAccessKey struct {
	workspace, principal string
	credential           [32]byte
	// A control frame must never seed a project or replay grant.
	resyncOnly bool
}

type eventAccessEntry struct {
	access store.EventAccess
	bytes  int
	source *store.EventPolicySource
	// Live project/epoch access can include a later SQL policy snapshot.
	// Replay and strict paths must populate a general entry independently.
	projectOnly bool
	liveOnly    bool
}

type eventAccessBuild struct {
	slot chan struct{}
	refs int
}

type eventAccessCache struct {
	builds       map[eventAccessKey]*eventAccessBuild
	mu           sync.Mutex
	entries      map[eventAccessKey]eventAccessEntry
	order        []eventAccessKey
	bytes        int
	sources      map[*store.EventPolicySource]int
	workspaceIDs map[string]string
}

func (cache *eventAccessCache) release(entry eventAccessEntry) {
	cache.bytes -= entry.bytes
	cache.sources[entry.source]--
	if cache.sources[entry.source] == 0 {
		cache.bytes -= entry.source.Bytes()
		delete(cache.sources, entry.source)
	}
}

func (cache *eventAccessCache) retain(entry eventAccessEntry) {
	cache.bytes += entry.bytes
	if cache.sources[entry.source] == 0 {
		cache.bytes += entry.source.Bytes()
	}
	cache.sources[entry.source]++
}

func eventAccessCacheKey(workspace, principal string, key *domain.APIKey) eventAccessKey {
	var credential any
	if key != nil {
		credential = struct {
			ID, Actor, Restriction string
			Scopes, Teams          []string
		}{key.ID, key.Actor, key.TeamRestriction, key.Scopes, key.TeamIDs}
	}
	raw, _ := json.Marshal(credential)
	return eventAccessKey{workspace: workspace, principal: principal, credential: sha256.Sum256(raw)}
}

// Caller holds cache.mu. Every reader checks its own credentials and epoch,
// even after waiting for another reader to populate this entry.
func (cache *eventAccessCache) lookup(identity eventAccessKey, source *store.EventPolicySource, epoch string, key *domain.APIKey, liveProject bool) (store.EventAccess, bool) {
	if access, ok := cache.lookupEntry(identity, source, epoch, key, liveProject); ok {
		return access, true
	}
	if !identity.resyncOnly || epoch == "" {
		return store.EventAccess{}, false
	}
	// A live empty marker may use the same principal as a live project.
	// Never copy the grant or allow a marker entry to serve data or replay.
	identity.resyncOnly = false
	return cache.lookupEntry(identity, source, epoch, key, true)
}

func (cache *eventAccessCache) lookupEntry(identity eventAccessKey, source *store.EventPolicySource, epoch string, key *domain.APIKey, liveProject bool) (store.EventAccess, bool) {
	if entry, ok := cache.entries[identity]; ok && !entry.liveOnly && (!entry.projectOnly || liveProject) && entry.access.MatchesCredential(key) {
		if epoch == "" {
			epoch = entry.access.AuthzEpoch
		}
		if access, err := entry.access.ForSource(source, epoch); err == nil {
			return access, true
		}
	}
	return store.EventAccess{}, false
}

func eventLiveAccessCacheKey(workspaceID, principal string, key *domain.APIKey, sessionToken string) eventAccessKey {
	if key != nil || sessionToken == "" {
		return eventAccessCacheKey(workspaceID, principal, key)
	}
	return eventAccessKey{
		workspace:  workspaceID,
		principal:  principal,
		credential: sha256.Sum256([]byte("session:" + sessionToken)),
	}
}

// warmLiveLookup returns a previously resolved live access entry for this
// viewer. The cache of a session's access relies on logout moving the
// workspace authorization epoch: delivery validates the live epoch (and
// expiresAt deadline) without re-reading auth_sessions on every frame. If
// session changes are later narrowed so logout no longer advances
// workspace_authz_epochs, live cache validation must check auth_sessions
// directly instead of relying on an epoch match alone.
func (cache *eventAccessCache) warmLiveLookup(workspace, principal string, key *domain.APIKey, sessionToken string) (store.EventAccess, *store.EventPolicySource, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	wsID := cache.workspaceIDs[workspace]
	if wsID == "" {
		return store.EventAccess{}, nil, false
	}
	requireLive := key != nil || sessionToken != ""
	for _, identity := range []eventAccessKey{
		eventLiveAccessCacheKey(wsID, principal, key, sessionToken),
		eventAccessCacheKey(wsID, principal, key),
	} {
		if entry, ok := cache.entries[identity]; ok && entry.source != nil &&
			entry.access.WorkspaceKey() == workspace && entry.access.AuthzEpoch != "" &&
			entry.access.MatchesCredential(key) && entry.access.CheckCredential() == nil {
			// Browser sessions and API/OAuth keys must hit a live-verified entry
			// so session deadlines, connect-path auth policy, and foreign OAuth
			// home epochs are never bypassed by a strict-path cache entry.
			if requireLive && !entry.liveOnly {
				continue
			}
			if key == nil && sessionToken != "" && identity != eventLiveAccessCacheKey(wsID, principal, key, sessionToken) {
				continue
			}
			return entry.access, entry.source, true
		}
	}
	return store.EventAccess{}, nil, false
}

func (cache *eventAccessCache) evictLiveAccess(access store.EventAccess) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for id, entry := range cache.entries {
		if entry.liveOnly &&
			entry.access.WorkspaceID == access.WorkspaceID &&
			entry.access.PrincipalID == access.PrincipalID &&
			entry.access.CredentialScope == access.CredentialScope {
			cache.release(entry)
			delete(cache.entries, id)
			for i, existing := range cache.order {
				if existing == id {
					cache.order = append(cache.order[:i], cache.order[i+1:]...)
					break
				}
			}
		}
	}
}

func (cache *eventAccessCache) storeEntryLocked(workspace string, identity eventAccessKey, entry eventAccessEntry) {
	if cache.entries == nil {
		cache.entries = map[eventAccessKey]eventAccessEntry{}
		cache.sources = map[*store.EventPolicySource]int{}
		cache.workspaceIDs = map[string]string{}
	}
	if previous, exists := cache.entries[identity]; exists {
		cache.release(previous)
	} else {
		cache.order = append(cache.order, identity)
	}
	cache.entries[identity] = entry
	cache.retain(entry)
	if workspace != "" && entry.access.WorkspaceID != "" {
		cache.workspaceIDs[workspace] = entry.access.WorkspaceID
	}
	for len(cache.order) > eventAccessCacheEntries || cache.bytes > eventAccessCacheBytes {
		oldest := cache.order[0]
		cache.order[0] = eventAccessKey{}
		cache.order = cache.order[1:]
		cache.release(cache.entries[oldest])
		delete(cache.entries, oldest)
	}
}

// Only misses for the same identity queue together. A slot serializes
// resolution, never shares results, and exists only while callers use it.
func (cache *eventAccessCache) releaseBuild(identity eventAccessKey, b *eventAccessBuild) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	b.refs--
	if b.refs == 0 {
		delete(cache.builds, identity)
	}
}

func (s *server) cachedEventAccess(ctx context.Context, source *store.EventPolicySource, authority eventAuthority, principal string, key *domain.APIKey) (store.EventAccess, error) {
	return s.cachedDeliveryAccess(ctx, source, authority, principal, key, strictEventAccess)
}

func (s *server) cachedDeliveryAccess(ctx context.Context, source *store.EventPolicySource, authority eventAuthority, principal string, key *domain.APIKey, mode eventAccessMode) (store.EventAccess, error) {
	if s.realtime == nil || !s.store.RealtimeEpochsReady() {
		return s.store.ResolveEventAccessFromSource(ctx, source, principal, key)
	}
	cache := &s.realtime.rules.accesses
	identity := eventAccessCacheKey(authority.version.WorkspaceID, principal, key)
	liveProject := mode == liveProjectAccess
	identity.resyncOnly = mode == liveResyncAccess && authority.epoch != ""
	if err := ctx.Err(); err != nil {
		return store.EventAccess{}, err
	}
	cache.mu.Lock()
	if access, ok := cache.lookup(identity, source, authority.epoch, key, liveProject); ok {
		cache.mu.Unlock()
		return access, nil
	}
	build := cache.builds[identity]
	if build == nil {
		if cache.builds == nil {
			cache.builds = make(map[eventAccessKey]*eventAccessBuild)
		}
		build = &eventAccessBuild{slot: make(chan struct{}, 1)}
		cache.builds[identity] = build
	}
	build.refs++
	cache.mu.Unlock()
	defer cache.releaseBuild(identity, build)
	select {
	case build.slot <- struct{}{}:
		defer func() { <-build.slot }()
	case <-ctx.Done():
		return store.EventAccess{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return store.EventAccess{}, err
	}
	cache.mu.Lock()
	cached, ok := cache.lookup(identity, source, authority.epoch, key, liveProject)
	cache.mu.Unlock()
	if ok {
		return cached, nil
	}
	var access store.EventAccess
	var err error
	if (liveProject || identity.resyncOnly) && authority.epoch != "" {
		access, err = s.store.ResolveLiveProjectAccess(ctx, source, authority.version, authority.epoch, principal, key)
	} else {
		access, err = s.store.ResolveEventAccessFromSource(ctx, source, principal, key)
	}
	if err != nil {
		return store.EventAccess{}, err
	}
	if authority.epoch != "" && access.AuthzEpoch != authority.epoch || access.SourceVersion() != authority.version {
		// Authority moved after it was read. Resolving again against current
		// authority decides whether access actually changed.
		return store.EventAccess{}, store.ErrEventAccessStale
	}
	if err := ctx.Err(); err != nil {
		return store.EventAccess{}, err
	}
	cost := access.CacheBytes()
	if cost+source.Bytes() > eventAccessCacheBytes {
		return access, nil
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry := eventAccessEntry{access: access, bytes: cost, source: source, projectOnly: liveProject && authority.epoch != ""}
	cache.storeEntryLocked(source.WorkspaceKey(), identity, entry)
	return access, nil
}

// cachedLiveEventAccess caches epoch-bound live viewer access. Like
// warmLiveLookup, the cache of a session's access relies on logout moving the
// workspace authorization epoch; if session changes stop moving epochs, this
// cache must revalidate auth_sessions directly.
func (s *server) cachedLiveEventAccess(ctx context.Context, workspace string, source *store.EventPolicySource, workspaceID, epoch, principal string, key *domain.APIKey, sessionToken string, policyOpts store.LiveEventAccessPolicy) (store.EventAccess, error) {
	if s.realtime == nil || !s.store.RealtimeEpochsReady() {
		return s.store.ResolveLiveEventAccess(ctx, source, epoch, principal, key, sessionToken, policyOpts)
	}
	if err := ctx.Err(); err != nil {
		return store.EventAccess{}, err
	}
	cache := &s.realtime.rules.accesses
	identity := eventLiveAccessCacheKey(workspaceID, principal, key, sessionToken)
	requireLive := key != nil || sessionToken != ""
	lookup := func() (store.EventAccess, bool) {
		if entry, ok := cache.entries[identity]; ok && entry.access.AuthzEpoch == epoch && entry.access.MatchesCredential(key) {
			if (!requireLive || entry.liveOnly) && entry.access.CheckCredential() == nil {
				if access, err := entry.access.ForSource(source, epoch); err == nil {
					return access, true
				}
			}
		}
		// Reuse a strict/general entry warmed at the same epoch only when no
		// live session token or API/OAuth credential verification is required.
		if !requireLive {
			general := eventAccessCacheKey(workspaceID, principal, key)
			if entry, ok := cache.entries[general]; ok && !entry.liveOnly && entry.access.AuthzEpoch == epoch && entry.access.MatchesCredential(key) {
				if access, err := entry.access.ForSource(source, epoch); err == nil {
					return access, true
				}
			}
		}
		return store.EventAccess{}, false
	}
	cache.mu.Lock()
	if access, ok := lookup(); ok {
		cache.mu.Unlock()
		return access, nil
	}
	build := cache.builds[identity]
	if build == nil {
		if cache.builds == nil {
			cache.builds = make(map[eventAccessKey]*eventAccessBuild)
		}
		build = &eventAccessBuild{slot: make(chan struct{}, 1)}
		cache.builds[identity] = build
	}
	build.refs++
	cache.mu.Unlock()
	defer cache.releaseBuild(identity, build)
	select {
	case build.slot <- struct{}{}:
		defer func() { <-build.slot }()
	case <-ctx.Done():
		return store.EventAccess{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return store.EventAccess{}, err
	}
	cache.mu.Lock()
	cached, ok := lookup()
	cache.mu.Unlock()
	if ok {
		return cached, nil
	}
	access, err := s.store.ResolveLiveEventAccess(ctx, source, epoch, principal, key, sessionToken, policyOpts)
	if err != nil {
		return store.EventAccess{}, err
	}
	if err := ctx.Err(); err != nil {
		return store.EventAccess{}, err
	}
	cost := access.CacheBytes()
	if cost+source.Bytes() > eventAccessCacheBytes {
		return access, nil
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.storeEntryLocked(workspace, identity, eventAccessEntry{access: access, bytes: cost, source: source, liveOnly: true})
	return access, nil
}
