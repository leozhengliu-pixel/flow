package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// The resident decoded generation (bounded metadata on; design in
// docs/bounded-metadata-performance.md).
//
// The decoded-image cache of the COLD path (cold_decode_cache.go)
// keeps, per workspace, the decoded image of the installed generation and
// builds the image of a later generation incrementally (only frames whose
// origin changed are decoded again). COLD facades receive deep copies of it.
// HOT readers that only read take the image itself. Whole-image readers
// require every frame to match the pinned source. Bootstrap can reuse an
// image from another generation when every projected frame still matches.
//
// A shared image is immutable. Nothing writes into image.data or anything it
// reaches: a reader that needs to change a value works on a copy (the paged
// projection clones what it returns, as flag-off clones the resident
// workspace). Writers never edit an image; installing a new generation makes
// the next reader build the next image, which shares every unchanged field
// and record value with the previous one (structural sharing by frame
// origin).
//
// Images are bounded by the cache's budget (FLOW_COLD_DECODE_CACHE_BYTES):
// beyond it the least recently used workspaces are dropped, and a workspace
// whose image does not fit is not served from it (residentImage reports
// false and the caller reads the spool as before; the workspace keeps a
// verdict so that later readers do not decode it again). A dropped image
// stays alive only while a reader that took it still runs.

// residentImageBuilds serializes image builds per workspace, so readers that
// arrive together after a write build the new image once instead of each
// decoding it.
//
// Shared readers (residentImage) never build in their own request. One
// background build per generation (a flight) serves readers with the same
// field requirements; a reader waits for it only within its bound
// (residentImageWaitUntil) and otherwise reads its source, which answers the
// same bytes. A build whose image does not fit the budget stops as soon as
// the fields decoded so far exceed it and leaves a verdict for the workspace:
// later readers of that generation and budget skip the build entirely
// (knownOversize). Without the verdict, every read of a workspace whose image
// did not fit decoded the whole image again under the build lock, which no
// request deadline covered.
type residentImageBuilds struct {
	mu       sync.Mutex
	locks    map[string]*residentImageBuild
	flights  map[residentImageRequest]*residentImageFlight
	verdicts map[residentImageBudgetKey]*residentImageVerdict
	// base is the flights' context, cancelled when the cache closes.
	base   context.Context
	cancel context.CancelFunc
	closed bool
}

type residentImageRequest struct {
	source *metadataLogicalSource
	scope  residentImageScope
	// stripped builds a bootstrap image whose projects and documents leave
	// out their bodies (residentStrippedBodyFields).
	stripped bool
	session  bool
}

// Build the common bootstrap projection for both principals. Development
// requests can return issue suggestions, so include them in the shared build.
func (r residentImageRequest) buildFields() []string {
	if r.scope != residentImageWhole {
		return residentBootstrapFields
	}
	return nil
}

func (r residentImageRequest) matchFields() []string {
	switch r.scope {
	case residentImageBootstrap:
		return residentBootstrapFields
	case residentImageAuthenticatedBootstrap:
		return residentAuthenticatedBootstrapFields
	default:
		return nil
	}
}

type residentImageScope uint8

const (
	residentImageWhole residentImageScope = iota
	residentImageBootstrap
	residentImageAuthenticatedBootstrap
)

type residentImageBudgetKey struct {
	workspace string
	bootstrap bool
	stripped  bool
}

type residentImageBuild struct {
	// slot holds one token while a build runs.
	slot    chan struct{}
	waiters int
}

// tryLock takes workspace's build lock only when it is free.
func (b *residentImageBuilds) tryLock(workspace string) (func(), bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.locks == nil {
		b.locks = map[string]*residentImageBuild{}
	}
	build := b.locks[workspace]
	if build == nil {
		build = &residentImageBuild{slot: make(chan struct{}, 1)}
		b.locks[workspace] = build
	}
	select {
	case build.slot <- struct{}{}:
	default:
		return nil, false
	}
	build.waiters++
	return func() {
		<-build.slot
		b.mu.Lock()
		build.waiters--
		if build.waiters == 0 {
			delete(b.locks, workspace)
		}
		b.mu.Unlock()
	}, true
}

// lockContext takes workspace's build lock, or gives up with ctx's error
// when ctx ends first.
func (b *residentImageBuilds) lockContext(ctx context.Context, workspace string) (func(), error) {
	unlock, _, err := b.lockWithQueue(ctx, workspace)
	return unlock, err
}

func (b *residentImageBuilds) lockReload(ctx context.Context, workspace string) (context.Context, func(), error) {
	unlock, _, err := b.lockWithQueue(ctx, workspace)
	return ctx, unlock, err
}

func (b *residentImageBuilds) lockWithQueue(ctx context.Context, workspace string) (func(), bool, error) {
	b.mu.Lock()
	if b.locks == nil {
		b.locks = map[string]*residentImageBuild{}
	}
	build := b.locks[workspace]
	if build == nil {
		build = &residentImageBuild{slot: make(chan struct{}, 1)}
		b.locks[workspace] = build
	}
	queued := build.waiters > 0
	build.waiters++
	b.mu.Unlock()
	leave := func() {
		b.mu.Lock()
		build.waiters--
		if build.waiters == 0 {
			delete(b.locks, workspace)
		}
		b.mu.Unlock()
	}
	select {
	case build.slot <- struct{}{}:
		return func() {
			<-build.slot
			leave()
		}, queued, nil
	case <-ctx.Done():
		leave()
		return nil, false, ctx.Err()
	}
}

func (b *residentImageBuilds) close() {
	b.mu.Lock()
	b.closed = true
	b.verdicts = nil
	cancel := b.cancel
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// residentImageVerdict records that a workspace's image did not fit budget:
// what each field decoded to, by the frame it decoded. A build stopped at the
// budget records only the fields it reached.
type residentImageVerdict struct {
	budget int64
	bytes  int64
	fields []residentFieldCost
}

type residentFieldCost struct {
	key      coldFrameKey
	keyed    bool
	recorded bool
	bytes    int64
}

func (b *residentImageBuilds) recordVerdict(key residentImageBudgetKey, budget, bytes int64, fields []residentFieldCost) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if b.verdicts == nil {
		b.verdicts = map[residentImageBudgetKey]*residentImageVerdict{}
	}
	b.verdicts[key] = &residentImageVerdict{budget: budget, bytes: bytes, fields: fields}
}

func (b *residentImageBuilds) clearVerdict(key residentImageBudgetKey) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.verdicts, key)
}

// knownOversize reports whether workspace's verdict says the image of source
// does not fit budget, and the estimated image bytes. A verdict holds only
// for the budget it was measured against. A field whose frame is unchanged
// costs what it cost; a changed field is scaled by its new frame size, and a
// generation with a changed field counts as oversize only beyond a 10%
// margin. Anything else builds again and records a new verdict, or fits.
func (b *residentImageBuilds) knownOversize(ctx context.Context, key residentImageBudgetKey, source *metadataLogicalSource, budget int64) (bool, int64, error) {
	b.mu.Lock()
	verdict := b.verdicts[key]
	b.mu.Unlock()
	if verdict == nil || verdict.budget != budget || source == nil {
		return false, 0, nil
	}
	estimate, changed, index := 0.0, false, 0
	err := source.VisitFields(ctx, func(_ string, node metadataLogicalNode) error {
		defer func() { index++ }()
		if index >= len(verdict.fields) || !verdict.fields[index].recorded {
			return nil
		}
		cost := verdict.fields[index]
		key, keyed := coldFrameKeyOf(node)
		switch {
		case keyed && cost.keyed && key == cost.key:
			estimate += float64(cost.bytes)
		case keyed && cost.keyed && cost.key.size > 0:
			changed = true
			estimate += float64(cost.bytes) * float64(key.size) / float64(cost.key.size)
		default:
			changed = true
		}
		return nil
	})
	if err != nil {
		return false, 0, err
	}
	limit := float64(budget)
	if changed {
		limit *= 1.1
	}
	return estimate > limit, int64(estimate), nil
}

// coldImageBuildObserver collects a build's per-field cost (decoded bytes by
// frame, and decode time). A positive limit stops the build beyond it.
type coldImageBuildObserver struct {
	session bool
	limit   int64
	bytes   int64
	fields  []residentFieldCost
	names   []string
	nanos   []time.Duration
}

var errColdImageOverLimit = errors.New("decoded workspace image exceeds the cache budget")

func (o *coldImageBuildObserver) field(index int, name string, key coldFrameKey, keyed bool, bytes int64, elapsed time.Duration) {
	if o.session {
		return // The session verdict needs only the stamp and limit.
	}
	for len(o.fields) <= index {
		o.fields = append(o.fields, residentFieldCost{})
		o.names = append(o.names, "")
		o.nanos = append(o.nanos, 0)
	}
	o.fields[index] = residentFieldCost{key: key, keyed: keyed, recorded: true, bytes: bytes}
	o.names[index], o.nanos[index] = name, elapsed
}

// collections names the n collections that hold most of the decoded bytes,
// each with its bytes and decode time: "projectUpdates=1048576B/1200ms".
// Collection names are the bootstrap's JSON field names (no content).
func (o *coldImageBuildObserver) collections(n int) (string, string) {
	order := make([]int, 0, len(o.fields))
	for index, cost := range o.fields {
		if cost.recorded && (cost.bytes > 0 || o.nanos[index] > 0) {
			order = append(order, index)
		}
	}
	slices.SortStableFunc(order, func(a, b int) int {
		if o.fields[a].bytes != o.fields[b].bytes {
			return cmp.Compare(o.fields[b].bytes, o.fields[a].bytes)
		}
		return cmp.Compare(o.nanos[b], o.nanos[a])
	})
	parts := make([]string, 0, n)
	for _, index := range order[:min(n, len(order))] {
		parts = append(parts, fmt.Sprintf("%s=%dB/%dms", o.names[index], o.fields[index].bytes, o.nanos[index].Milliseconds()))
	}
	top := ""
	if len(order) > 0 {
		top = o.names[order[0]]
	}
	return strings.Join(parts, ","), top
}

// residentImageFlight is one generation's background image build.
type residentImageFlight struct {
	done    chan struct{}
	outcome residentImageOutcome // written before done closes
}

type residentImageOutcome struct {
	// image: the image, which fits the budget (shared, read-only).
	image *coldDecodedImage
	// oversize: the image does not fit; bytes is what was measured (a
	// lower bound when the build stopped at the budget) or estimated.
	oversize    bool
	bytes       int64
	decode      time.Duration
	cause       string
	collections string
	dominant    string
	err         error
}

// Resident image counters (load measurement, tests and the COLD summary).
var (
	residentImageHits          atomic.Int64
	residentImageBuilt         atomic.Int64
	residentImageRefusals      atomic.Int64
	residentImageOversizeSkips atomic.Int64
	residentImageWaitFallbacks atomic.Int64
	residentImageSharedBuilds  atomic.Int64
	residentImageDecodeNanos   atomic.Int64
	residentImageDecodeMax     atomic.Int64
	// residentImageIncrementalBuilds counts the builds of residentImageFrom
	// (also in residentImageBuilt).
	residentImageIncrementalBuilds atomic.Int64
)

// ResidentImageStatsForTesting reports the resident image counters.
func ResidentImageStatsForTesting() map[string]int64 {
	return map[string]int64{
		"hits": residentImageHits.Load(), "builds": residentImageBuilt.Load(), "refusals": residentImageRefusals.Load(),
		"oversizeSkips": residentImageOversizeSkips.Load(), "waitFallbacks": residentImageWaitFallbacks.Load(),
		"sharedBuilds": residentImageSharedBuilds.Load(), "incrementalBuilds": residentImageIncrementalBuilds.Load(),
	}
}

// residentImageWaitCap bounds a shared reader's wait for an in-flight
// build; the reader then reads its source. Tests shorten it.
var residentImageWaitCap = 2 * time.Second

type residentImageWaitKey struct{}

// WithResidentImageWait ends the waits of shared readers under ctx for an
// in-flight image build at until (for example well before a request's
// response deadline). They then read the source instead.
func WithResidentImageWait(ctx context.Context, until time.Time) context.Context {
	return context.WithValue(ctx, residentImageWaitKey{}, until)
}

// residentImageWaitUntil is the end of a shared reader's wait that starts at
// now: residentImageWaitCap, at most half of what is left of ctx's deadline,
// and at most WithResidentImageWait's bound.
func residentImageWaitUntil(ctx context.Context, now time.Time) time.Time {
	until := now.Add(residentImageWaitCap)
	if deadline, ok := ctx.Deadline(); ok {
		if half := now.Add(deadline.Sub(now) / 2); half.Before(until) {
			until = half
		}
	}
	if bound, ok := ctx.Value(residentImageWaitKey{}).(time.Time); ok && bound.Before(until) {
		until = bound
	}
	return until
}

func traceResidentImage(ctx context.Context, update func(*telemetry.BootstrapImageSample)) {
	telemetry.BootstrapImageFrom(ctx).Set(update)
}

// residentImage returns a read-only image matching the whole pinned source.
func (r *metadataResidency) residentImage(ctx context.Context, workspace string, source *metadataLogicalSource) (_ *coldDecodedImage, ok bool, err error) {
	return r.readResidentImage(ctx, workspace, residentImageRequest{source: source})
}

// readResidentImage finds an image matching the caller's required fields.
// The caller retains request.source while using the image. If the cache is
// disabled, oversize, or still building at the wait limit, ok is false and
// the caller reads from the source directly.
func (r *metadataResidency) readResidentImage(ctx context.Context, workspace string, request residentImageRequest) (_ *coldDecodedImage, ok bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	budget := coldDecodeCacheBudget()
	if budget <= 0 || request.source == nil {
		traceResidentImage(ctx, func(s *telemetry.BootstrapImageSample) {
			s.Lookup, s.Build, s.Refusal, s.BudgetBytes = "disabled", "skipped", "disabled", max(budget, 0)
		})
		return nil, false, nil
	}
	if request.scope != residentImageWhole && pagedBootstrapBodiesOmitted(ctx) {
		// The paged bootstrap (WithPagedBootstrapBodiesOmitted) sends no
		// project descriptions or document bodies; do not build a full image
		// just to discard those fields before writing the response.
		request.stripped = true
	}
	image, err := r.currentResidentImage(ctx, workspace, request)
	if err != nil {
		return nil, false, err
	}
	if image != nil {
		traceResidentImage(ctx, func(s *telemetry.BootstrapImageSample) {
			s.Lookup, s.Build, s.Refusal, s.ImageBytes, s.BudgetBytes = "hit", "skipped", "", image.bytes, budget
		})
		return image, true, nil
	}
	until := residentImageWaitUntil(ctx, time.Now())
	return r.awaitResidentImage(ctx, workspace, request, budget, until)
}

type sessionPatchRefusal struct {
	stamp    copyStamp
	limit    int64
	stripped bool
}

// Bound the previous changed fields for ordinary reads and the new work
// (including rebuilt containers) for session patches.
const residentImageIncrementalBytes = 1 << 20

// residentImageFrom is the image of request.source for a reader that holds a
// SQL snapshot and so must not wait for a shared build: the cached image when
// it matches, else previous (an image of an earlier generation, typically the
// installed one the reader found before its snapshot) when its fields still
// match, else previous with the fields that differ decoded again in the
// caller up to residentImageIncrementalBytes. Unchanged fields and
// memoized records are shared. nil means the reader
// projects its source itself.
func (r *metadataResidency) residentImageFrom(ctx context.Context, workspace string, request residentImageRequest, previous *coldDecodedImage, session bool) (*coldDecodedImage, error) {
	budget := coldDecodeCacheBudget()
	if budget <= 0 || request.source == nil || previous == nil || session && len(previous.fields) != len(request.source.fields) {
		return nil, ctx.Err()
	}
	if request.scope != residentImageWhole && pagedBootstrapBodiesOmitted(ctx) {
		request.stripped = true
	}
	if image, err := r.currentResidentImage(ctx, workspace, request); err != nil || image != nil {
		return image, err
	}
	fields := request.buildFields()
	if current, err := coldImageCurrentFor(ctx, previous, request.source, request.matchFields(), request.stripped); err != nil || current {
		if current {
			return previous, nil
		}
		return nil, err
	}
	buildCtx := ctx
	if request.stripped {
		buildCtx = context.WithValue(ctx, coldDecodeStripBodiesKey{}, true)
	}
	limit := budget
	var key coldDecodeCacheKey
	var patch coldPatchBytes
	var refusal sessionPatchRefusal
	if session {
		// Only session patches share a snapshot slot and a refusal verdict.
		unlock, ok := r.residentBuilds.tryLock(workspace)
		if !ok {
			return nil, nil
		}
		defer unlock()
		key = coldDecodeCacheKey{workspace: workspace, stripped: request.stripped, session: true}
		stamp := request.source.Stamp()
		cache := &r.coldImages
		cache.mu.Lock()
		cached := cache.images[key]
		limit = cache.sessionLimitLocked(key, stamp, budget, previous)
		cache.mu.Unlock()
		if cached != nil && cached.sessionStamp == stamp && cached.bytes <= budget {
			return cached, nil
		}
		if limit <= 0 {
			return nil, nil
		}
		limit = min(limit, int64(metadataWorkBytes()))
		if r.work != nil {
			r.work.mu.Lock()
			limit = min(limit, int64(r.work.limit))
			r.work.mu.Unlock()
		}
		refusal = sessionPatchRefusal{stamp, limit, request.stripped}
		if previous.refused == refusal {
			residentImageOversizeSkips.Add(1)
			return nil, nil
		}
		patch = coldPatchBytes{work: residentImageIncrementalBytes, space: limit}
	}
	refuse := func() (*coldDecodedImage, error) {
		if session {
			previous.refused = refusal
		}
		residentImageRefusals.Add(1)
		return nil, nil
	}
	if session && patch.take(coldImageHeaderBytes(len(previous.fields))) != nil {
		return refuse()
	}
	// Check frame origins first. A full recovery with no shared fields
	// needs no walk of the individual records.
	type change struct {
		index int
		strip bool
	}
	var check []change
	changed, shared, index := int64(0), false, 0
	err := request.source.VisitFields(ctx, func(name string, node metadataLogicalNode) error {
		defer func() { index++ }()
		if fields != nil && name != "workspace" && !slices.Contains(fields, name) {
			return nil
		}
		if index >= len(previous.fields) || !previous.fields[index].value.IsValid() {
			changed = residentImageIncrementalBytes + 1
			return nil
		}
		field := previous.fields[index]
		strip := coldDecodeStripsBodies(buildCtx, name)
		if field.stripped != strip && !(session && strip) {
			changed = residentImageIncrementalBytes + 1
			return nil
		}
		if key, keyed := coldFrameKeyOf(node); keyed && field.keyed && field.key == key {
			shared = shared || field.bytes > 0
			if session {
				return patch.reuse(field.withoutOrdinals().bytes)
			}
		} else if session {
			check = append(check, change{index, strip})
		} else {
			changed = min(changed+field.bytes, residentImageIncrementalBytes+1)
		}
		return nil
	})
	if session && errors.Is(err, errColdImageOverLimit) {
		return refuse()
	}
	if err != nil || !shared || changed > residentImageIncrementalBytes {
		return nil, err
	}
	for _, c := range check {
		err = patch.field(ctx, request.source.fields[c.index], previous.fields[c.index], c.strip)
		if errors.Is(err, errColdImageOverLimit) {
			return refuse()
		}
		if err != nil {
			return nil, err
		}
	}
	if session && r.work != nil {
		// A transient shortage must not leave an oversize verdict.
		class := metadataWorkClassFrom(ctx)
		r.work.mu.Lock()
		fits, _ := r.work.admits(int(limit-patch.space), class)
		r.work.mu.Unlock()
		if !fits {
			return nil, nil
		}
	}
	observe := &coldImageBuildObserver{limit: limit, session: session}
	started := time.Now()
	image, err := buildColdDecodedImageObserved(buildCtx, request.source, previous, fields, true, observe)
	recordResidentImageDecode(time.Since(started))
	if errors.Is(err, errColdImageOverLimit) {
		return refuse()
	}
	if err != nil {
		return nil, err
	}
	residentImageBuilt.Add(1)
	residentImageIncrementalBuilds.Add(1)
	if image.bytes > limit {
		return refuse()
	}
	if session {
		image.sessionStamp = request.source.Stamp()
		// An install during the build may already cover this revision.
		// The patch still answers this request's exact snapshot.
		r.cacheColdImage(key, image, budget, previous)
	} else if !request.session {
		r.storeColdImage(ctx, workspace, image, request.matchFields(), request.stripped, budget)
	}
	return image, nil
}

func (r *metadataResidency) awaitResidentImage(ctx context.Context, workspace string, request residentImageRequest, budget int64, until time.Time) (*coldDecodedImage, bool, error) {
	key := residentImageBudgetKey{workspace: workspace, bootstrap: request.scope != residentImageWhole, stripped: request.stripped}
	oversize, estimate, err := r.residentBuilds.knownOversize(ctx, key, request.source, budget)
	if err != nil {
		return nil, false, err
	}
	if oversize {
		residentImageOversizeSkips.Add(1)
		traceResidentImage(ctx, func(s *telemetry.BootstrapImageSample) {
			s.Lookup, s.Build, s.Refusal, s.ImageBytes, s.BudgetBytes = "known_oversize", "skipped", "oversize", estimate, budget
		})
		return nil, false, nil
	}
	flight, started := r.residentFlight(workspace, request)
	if flight == nil {
		// The cache is closing or the source was released.
		traceResidentImage(ctx, func(s *telemetry.BootstrapImageSample) {
			s.Lookup, s.Build, s.Refusal, s.BudgetBytes = "miss", "skipped", "cancelled", budget
		})
		return nil, false, nil
	}
	role := "shared"
	if started {
		role = "built"
	} else {
		residentImageSharedBuilds.Add(1)
	}
	waitStarted := time.Now()
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	refusal := ""
	select {
	case <-flight.done:
	case <-ctx.Done():
		refusal = "cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			refusal = "deadline"
		}
	case <-timer.C:
		residentImageWaitFallbacks.Add(1)
		refusal = "deadline"
	}
	waited := time.Since(waitStarted)
	telemetry.RecordKind(ctx, telemetry.BootstrapImageWait, role, waitStarted, waited)
	if refusal != "" {
		traceResidentImage(ctx, func(s *telemetry.BootstrapImageSample) {
			s.Lookup, s.Build, s.Refusal, s.BudgetBytes, s.Wait = "miss", role, refusal, budget, waited
		})
		if refusal == "cancelled" || ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, false, nil
	}
	out := flight.outcome
	if out.decode > 0 {
		telemetry.RecordKind(ctx, telemetry.BootstrapImageDecode, out.dominant, waitStarted, out.decode)
		if started && request.scope == residentImageWhole {
			telemetry.RecordKind(ctx, telemetry.WorkspaceImageDecode, out.cause, waitStarted, out.decode)
		}
	}
	traceResidentImage(ctx, func(s *telemetry.BootstrapImageSample) {
		s.Lookup, s.Build, s.BudgetBytes, s.Wait = "miss", role, budget, waited
		s.ImageBytes, s.Decode, s.Collections = out.bytes, out.decode, out.collections
		s.BuildCause, s.BuildScope = out.cause, "workspace"
		if request.scope != residentImageWhole {
			s.BuildScope = "bootstrap"
		}
		if request.stripped {
			s.BuildScope = "bootstrap_stripped"
		}
		switch {
		case out.image != nil:
			s.Refusal = ""
		case out.oversize:
			s.Refusal = "oversize"
		case out.err != nil:
			s.Refusal = "cancelled"
		default:
			s.Refusal = "disabled"
		}
	})
	switch {
	case out.image != nil:
		return out.image, true, nil
	case out.err != nil && !errors.Is(out.err, context.Canceled) && !errors.Is(out.err, context.DeadlineExceeded) && !errors.Is(out.err, errMetadataLogicalClosed):
		return nil, false, out.err
	}
	return nil, false, ctx.Err()
}

// Flights share outcomes only with readers that require the same fields.
func (r *metadataResidency) residentFlight(workspace string, request residentImageRequest) (_ *residentImageFlight, started bool) {
	b := &r.residentBuilds
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, false
	}
	if flight := b.flights[request]; flight != nil {
		return flight, false
	}
	if err := request.source.Retain(); err != nil {
		return nil, false
	}
	if b.base == nil {
		b.base, b.cancel = context.WithCancel(context.Background())
	}
	if b.flights == nil {
		b.flights = map[residentImageRequest]*residentImageFlight{}
	}
	flight := &residentImageFlight{done: make(chan struct{})}
	b.flights[request] = flight
	go r.runResidentFlight(b.base, workspace, request, flight)
	return flight, true
}

// runResidentFlight builds source's image once for every reader of it. It
// owns a reference to source.
func (r *metadataResidency) runResidentFlight(ctx context.Context, workspace string, request residentImageRequest, flight *residentImageFlight) {
	source := request.source
	b := &r.residentBuilds
	out := &flight.outcome
	defer func() {
		if recovered := recover(); recovered != nil {
			*out = residentImageOutcome{err: fmt.Errorf("resident image build: %v", recovered)}
		}
		source.Release()
		b.mu.Lock()
		if b.flights[request] == flight {
			delete(b.flights, request)
		}
		b.mu.Unlock()
		close(flight.done)
	}()
	unlock, err := b.lockContext(ctx, workspace)
	if err != nil {
		out.err = err
		return
	}
	defer unlock()
	budget := coldDecodeCacheBudget()
	if budget <= 0 {
		return
	}
	// Another build may have finished while this one waited.
	if image, err := r.currentResidentImage(ctx, workspace, request); err != nil || image != nil {
		out.err = err
		if image != nil {
			out.image, out.bytes = image, image.bytes
		}
		return
	}
	fields := request.buildFields()
	key := residentImageBudgetKey{workspace: workspace, bootstrap: fields != nil, stripped: request.stripped}
	if oversize, estimate, err := b.knownOversize(ctx, key, source, budget); err != nil || oversize {
		out.oversize, out.bytes, out.err = oversize, estimate, err
		return
	}
	cache := &r.coldImages
	cache.mu.Lock()
	cacheKey := coldDecodeCacheKey{workspace: workspace, stripped: request.stripped}
	previous := cache.images[cacheKey]
	cache.mu.Unlock()
	out.cause = residentImageBuildCause(previous)
	observe := &coldImageBuildObserver{limit: budget}
	started := time.Now()
	buildCtx := ctx
	if request.stripped {
		buildCtx = context.WithValue(ctx, coldDecodeStripBodiesKey{}, true)
	}
	image, err := buildColdDecodedImageObserved(buildCtx, source, previous, fields, true, observe)
	out.decode = time.Since(started)
	out.collections, out.dominant = observe.collections(3)
	recordResidentImageDecode(out.decode)
	if err == nil && image.bytes > budget || errors.Is(err, errColdImageOverLimit) {
		bytes := observe.bytes
		if err == nil {
			bytes = image.bytes
		} else {
			coldDecodeImageBuilds.Add(1)
		}
		residentImageBuilt.Add(1)
		residentImageRefusals.Add(1)
		b.recordVerdict(key, budget, bytes, observe.fields)
		out.oversize, out.bytes = true, bytes
		return
	}
	if err != nil {
		out.err = err
		return
	}
	residentImageBuilt.Add(1)
	r.storeColdImage(ctx, workspace, image, request.matchFields(), request.stripped, budget)
	b.clearVerdict(key)
	out.image, out.bytes = image, image.bytes
}

func recordResidentImageDecode(elapsed time.Duration) {
	residentImageDecodeNanos.Add(int64(elapsed))
	for {
		longest := residentImageDecodeMax.Load()
		if int64(elapsed) <= longest || residentImageDecodeMax.CompareAndSwap(longest, int64(elapsed)) {
			return
		}
	}
}

func residentImageBuildCause(previous *coldDecodedImage) string {
	if previous == nil {
		return "cold"
	}
	return "stale"
}

// residentImageBuild builds the whole image of source in the caller (a COLD
// reader that needs it whatever its size), also returning an image that is
// larger than the budget (shared false; the caller owns it). image is nil
// when the cache is off. It shares the shared readers' build lock, waiting
// for it only while ctx lasts.
func (r *metadataResidency) residentImageBuild(ctx context.Context, workspace string, source *metadataLogicalSource) (image *coldDecodedImage, shared bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	budget := coldDecodeCacheBudget()
	if budget <= 0 || source == nil {
		return nil, false, nil
	}
	request := residentImageRequest{source: source}
	if image, err := r.currentResidentImage(ctx, workspace, request); err != nil || image != nil {
		return image, image != nil, err
	}
	unlock, err := r.residentBuilds.lockContext(ctx, workspace)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	// Another reader may have built it while this one waited.
	if image, err := r.currentResidentImage(ctx, workspace, request); err != nil || image != nil {
		return image, image != nil, err
	}
	cache := &r.coldImages
	cache.mu.Lock()
	previous := cache.images[coldDecodeCacheKey{workspace: workspace}]
	cache.mu.Unlock()
	observe := &coldImageBuildObserver{}
	started := time.Now()
	image, err = buildColdDecodedImageObserved(ctx, source, previous, nil, true, observe)
	recordResidentImageDecode(time.Since(started))
	if err != nil {
		return nil, false, err
	}
	residentImageBuilt.Add(1)
	key := residentImageBudgetKey{workspace: workspace}
	if image.bytes > budget {
		residentImageRefusals.Add(1)
		r.residentBuilds.recordVerdict(key, budget, image.bytes, observe.fields)
		return image, false, ctx.Err()
	}
	r.storeColdImage(ctx, workspace, image, nil, false, budget)
	r.residentBuilds.clearVerdict(key)
	return image, true, ctx.Err()
}

func (r *metadataResidency) currentResidentImage(ctx context.Context, workspace string, request residentImageRequest) (*coldDecodedImage, error) {
	keys := []bool{false}
	if request.stripped {
		keys = []bool{true, false}
	}
	for _, stripped := range keys {
		image := r.cachedImage(coldDecodeCacheKey{workspace: workspace, stripped: stripped})
		if image == nil || request.session && image.bytes > coldDecodeCacheBudget() {
			continue
		}
		current, err := coldImageCurrentFor(ctx, image, request.source, request.matchFields(), request.stripped)
		if err != nil {
			return nil, err
		}
		if current {
			if !request.session {
				image.markUsed()
			}
			residentImageHits.Add(1)
			return image, nil
		}
	}
	return nil, nil
}

// Point readers can share exact fields without requiring a full image build.
func (r *metadataResidency) cachedResidentImage(workspace string) *coldDecodedImage {
	return r.cachedImage(coldDecodeCacheKey{workspace: workspace})
}

func (r *metadataResidency) cachedImage(key coldDecodeCacheKey) *coldDecodedImage {
	cache := &r.coldImages
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.images[key]
}

func (image *coldDecodedImage) matchingField(name string, node metadataLogicalNode) *coldDecodedField {
	if image == nil {
		return nil
	}
	index, _, ok := metadataLogicalField(name)
	if !ok || index >= len(image.fields) {
		return nil
	}
	field := &image.fields[index]
	key, keyed := coldFrameKeyOf(node)
	if !keyed || !field.keyed || field.key != key || !field.value.IsValid() || field.value.Type() != node.typ || field.stripped {
		return nil
	}
	image.markUsed()
	return field
}

type residentBootstrapWork struct {
	mu          sync.Mutex
	measured    bool
	copyBytes   uint64
	sharedBytes uint64
	readers     int
	release     func()
}

// Each projection pays for its own copy of the view's containers. The copies
// share immutable strings, so charge them once per active generation. Keep
// the charge while a reader can still reference strings from an evicted image.
func (image *coldDecodedImage) admitBootstrapView(ctx context.Context, owner *ResourceRead, view domain.Bootstrap) error {
	work := image.bootstrapWork
	work.mu.Lock()
	defer work.mu.Unlock()
	if !work.measured {
		var sharedStrings uint64
		bytes, err := bootstrapNativeSize(ctx, reflect.ValueOf(view), 0, &sharedStrings)
		if err != nil {
			return err
		}
		work.copyBytes = bytes - sharedStrings
		work.sharedBytes = sharedStrings
		work.measured = true
	}
	if work.copyBytes > 0 {
		if err := owner.reserve(ctx, work.copyBytes); err != nil {
			return err
		}
	}
	if work.sharedBytes == 0 {
		return nil
	}
	if work.readers == 0 {
		_, release, err := owner.store.tryAdmitAdditionalMetadataWork(ctx, int(work.sharedBytes))
		if err != nil {
			return err
		}
		work.release = release
	}
	work.readers++
	owner.release = append(owner.release, work.releaseReader)
	return nil
}

func (work *residentBootstrapWork) releaseReader() {
	work.mu.Lock()
	defer work.mu.Unlock()
	work.readers--
	if work.readers == 0 {
		work.release()
		work.release = nil
	}
}

// residentBootstrapView is the paged bootstrap's input from a shared image:
// a struct copy whose omitted fields are zero and whose heavy collections are
// empty, sharing every other container with the image (read-only).
func residentBootstrapView(image *coldDecodedImage) domain.Bootstrap {
	data := image.data
	value := reflect.ValueOf(&data).Elem()
	for _, index := range residentBootstrapZeroFields {
		value.Field(index).SetZero()
	}
	data.Issues = []domain.Issue{}
	data.Comments = map[string][]domain.Comment{}
	data.Activities = map[string][]domain.ActivityEvent{}
	data.Notifications = []domain.Notification{}
	data.NotificationDeliveries = []domain.NotificationDelivery{}
	return data
}

// ResidentImageCheckForTesting compares workspace's cached image with a fresh
// decode of the installed generation. cached is false when no image of that
// generation is cached; err names the first field that differs. WithResidentBootstrap
// checks the bootstrap projection of the image.
func (s *SQLiteStore) ResidentImageCheckForTesting(ctx context.Context, workspace string) (cached bool, err error) {
	if !testing.Testing() || s.metadataResidency == nil {
		return false, ErrBoundedMetadataCoverage
	}
	source, err := s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	if err != nil {
		return false, err
	}
	defer source.Release()
	request := residentImageTestRequest(ctx, source)
	image, err := s.metadataResidency.currentResidentImage(ctx, workspace, request)
	if err != nil || image == nil {
		return false, err
	}
	fields := request.buildFields()
	fresh, err := buildColdDecodedImage(ctx, source, nil, fields, false)
	if err != nil {
		return true, err
	}
	cachedValue, freshValue := reflect.ValueOf(image.data), reflect.ValueOf(fresh.data)
	for index, field := range metadataStructFields(cachedValue.Type()) {
		if fields != nil && !slices.Contains(fields, field.name) {
			continue
		}
		if !reflect.DeepEqual(cachedValue.Field(index).Interface(), freshValue.Field(index).Interface()) {
			return true, fmt.Errorf("resident image field %s differs from a fresh decode of its generation", field.name)
		}
	}
	return true, nil
}

// HoldResidentImageBuildForTesting takes workspace's image build lock, so a
// build that starts stalls until the returned release.
func (s *SQLiteStore) HoldResidentImageBuildForTesting(ctx context.Context, workspace string) (func(), error) {
	if !testing.Testing() || s.metadataResidency == nil {
		return nil, ErrBoundedMetadataCoverage
	}
	return s.metadataResidency.residentBuilds.lockContext(ctx, workspace)
}

// ForgetResidentImageForTesting drops workspace's cached decoded image: the
// next build decodes the whole generation, as after a reload.
func (s *SQLiteStore) ForgetResidentImageForTesting(workspace string) {
	if testing.Testing() && s.metadataResidency != nil {
		s.metadataResidency.forgetColdImage(workspace)
	}
}

// ResidentImageForTesting returns the cached decoded image of workspace's
// installed generation (nil when none is cached). Tests only read it.
func (s *SQLiteStore) ResidentImageForTesting(ctx context.Context, workspace string) (*domain.Bootstrap, error) {
	if !testing.Testing() || s.metadataResidency == nil {
		return nil, ErrBoundedMetadataCoverage
	}
	source, err := s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	if err != nil {
		return nil, err
	}
	defer source.Release()
	image, err := s.metadataResidency.currentResidentImage(ctx, workspace, residentImageTestRequest(ctx, source))
	if err != nil || image == nil {
		return nil, err
	}
	return &image.data, nil
}

func residentImageTestRequest(ctx context.Context, source *metadataLogicalSource) residentImageRequest {
	request := residentImageRequest{source: source}
	if residentBootstrapRequested(ctx) {
		request.scope = residentImageBootstrap
	}
	return request
}
