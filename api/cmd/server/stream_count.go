package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Delivery counters for one load rig measurement. They count what happens to
// live events between publication and flush. Off unless the rig asks for its
// realtime diagnosis. They keep numbers only: no event content or identity
// leaves this file, and nothing is logged per event.
var streamCounting = os.Getenv("FLOW_LOADRIG_DIAGNOSE_REALTIME") == "1"

type streamKind int

const (
	streamLocal  streamKind = iota // published by this replica, with a sequence
	streamRemote                   // received from the other replica, with a sequence
	streamMarker                   // workspace.resync_required
	streamPresence
	streamEphemeral // never in the change log
	streamUnstamped // belongs in the change log, but its sequence was not found
	streamKinds
)

var streamKindNames = [streamKinds]string{"local", "remote", "marker", "presence", "ephemeral", "unstamped"}

// class separates events that carry a record change from everything else.
func (k streamKind) class() int {
	if k == streamLocal || k == streamRemote || k == streamUnstamped {
		return 0
	}
	return 1
}

type streamPoint int

const (
	streamPublished streamPoint = iota
	streamReceived
	streamRemoteTaken
	streamReloadLost
	streamCoalesced
	streamArrived
	streamInOrder
	streamHeld
	streamReleased
	streamLate
	streamReorderBudget
	streamOversized
	streamDelivered
	streamFanout
	streamPushed
	streamRefusedClosed
	streamRefusedBytes
	streamRefusedShared
	streamRefusedFull
	streamCollapses
	streamCollapsed
	streamClosedQueue
	streamTaken
	streamSkipped
	streamAbandoned
	streamStarted
	streamPoints
)

var streamPointNames = [streamPoints]string{"published", "received", "remoteTaken", "reloadLost", "coalesced", "arrived", "inOrder", "held", "released",
	"late", "reorderBudget", "oversized", "delivered", "fanout", "pushed", "refusedClosed", "refusedBytes", "refusedShared", "refusedFull",
	"collapses", "collapsed", "closedQueue", "taken", "skipped", "abandoned", "started"}

type streamStep int

const (
	stepOther streamStep = iota
	stepAuthority
	stepCached
	stepPolicy
	stepAccess
	stepSource
	stepProject
	stepValidate
	stepWrite
	stepFallback
	streamSteps
)

var streamStepNames = [streamSteps]string{"other", "authority", "cached", "policy", "access", "source", "project", "validate", "write", "fallback"}

type streamResult int

const (
	resultDelivered streamResult = iota
	resultMarker
	resultHidden
	resultMoved   // a workspace revision moved during the attempt
	resultChanged // the authorization epoch or the record's visibility changed
	resultDenied
	resultBudget
	resultDeadline
	resultCanceled
	resultDatabase
	resultFlush
	resultOther
	streamResults
)

var streamResultNames = [streamResults]string{"delivered", "marker", "hidden", "moved", "changed", "denied", "budget", "deadline", "canceled", "database", "flush", "other"}

var streamTypeNames = [...]string{"issue.updated", "comment.created", "document.updated", "project.updated", "else"}

func streamType(kind string) int {
	for i, name := range streamTypeNames[:len(streamTypeNames)-1] {
		if name == kind {
			return i
		}
	}
	return len(streamTypeNames) - 1
}

// streamHist has buckets that grow by the square root of two from 100 us.
type streamHist struct {
	sum     atomic.Int64
	buckets [44]atomic.Int64
}

func (h *streamHist) add(d time.Duration) {
	i := 0
	if d > 100*time.Microsecond {
		i = min(int(math.Ceil(2*math.Log2(float64(d)/1e5))), len(h.buckets)-1)
	}
	h.sum.Add(int64(d))
	h.buckets[i].Add(1)
}

// streamLevel integrates how many of something were active over time.
type streamLevel struct {
	mu     sync.Mutex
	count  int64
	total  int64
	change time.Time
}

func (l *streamLevel) add(delta int64) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.count != 0 {
		l.total += l.count * int64(now.Sub(l.change))
	}
	l.change = now
	l.count += delta
	return l.total
}

var streams struct {
	counts   [streamPoints][streamKinds]atomic.Int64
	attempts [2][streamSteps][streamResults]atomic.Int64 // record events, everything else
	frames   [streamKinds][streamResults]atomic.Int64
	types    [len(streamTypeNames)][streamResults]atomic.Int64
	tries    [10]atomic.Int64
	paths    [2][2]atomic.Int64 // record events or not, shared or fallback
	builds   [streamResults]atomic.Int64

	gaps, gapSkipped, head, reloads, reloadSkips, reloadFailures, remoteBatches atomic.Int64
	cohortTimeouts, cohortReads                                                 atomic.Int64

	arrivalAge, lateBy, age, startAge                                              [streamKinds]streamHist
	remoteWait, reload, reloadFailed                                               streamHist
	steps                                                                          [2][streamSteps]streamHist
	frame                                                                          [streamResults]streamHist
	attempt                                                                        [streamResults]streamHist
	build                                                                          [streamResults]streamHist
	cohortWait, cohortRead, joinWait                                               streamHist
	budgetWait, batch                                                              streamHist
	buildSQL, restSQL, syncSQL                                                     store.StreamSQL
	syncBuilds                                                                     [streamResults]atomic.Int64
	syncBuild                                                                      streamHist
	syncAttempts, syncPages, syncResyncs, syncTransactions, syncChanges, syncBytes atomic.Int64

	online, busy streamLevel

	remote sync.Map // event -> when it was received
	passed [8192]struct {
		seq int64
		at  time.Time
	} // guarded by the hub's mutex
}

func streamKindOf(event domain.RealtimeEvent) streamKind {
	switch {
	case event.Type == "workspace.resync_required":
		return streamMarker
	case event.Type == "presence.updated":
		return streamPresence
	case ephemeralRealtimeEvent(event.Type):
		return streamEphemeral
	case event.Seq == 0:
		return streamUnstamped
	}
	if _, ok := streams.remote.Load(event.ID); ok {
		return streamRemote
	}
	return streamLocal
}

func countStream(point streamPoint, event domain.RealtimeEvent) {
	countStreams(point, event, 1)
}

func countStreams(point streamPoint, event domain.RealtimeEvent, n int) {
	if streamCounting && n != 0 {
		streams.counts[point][streamKindOf(event)].Add(int64(n))
	}
}

func countStreamBatch(point streamPoint, batch []domain.RealtimeEvent) {
	if streamCounting {
		for _, event := range batch {
			countStream(point, event)
		}
	}
}

func countStreamReceived(event domain.RealtimeEvent) {
	if !streamCounting {
		return
	}
	if event.ID != "" {
		streams.remote.Store(event.ID, time.Now())
	}
	countStream(streamReceived, event)
}

func countStreamRemoteBatch(batch []domain.RealtimeEvent) time.Time {
	now := time.Now()
	if streamCounting {
		streams.remoteBatches.Add(1)
		for _, event := range batch {
			countStream(streamRemoteTaken, event)
			if at, ok := streams.remote.Load(event.ID); ok {
				streams.remoteWait.add(now.Sub(at.(time.Time)))
			}
		}
	}
	return now
}

func countStreamReload(start time.Time, needed bool, err error, batch []domain.RealtimeEvent) {
	if !streamCounting {
		return
	}
	switch {
	case err != nil:
		streams.reloadFailures.Add(1)
		streams.reloadFailed.add(time.Since(start))
		countStreamBatch(streamReloadLost, batch)
	case needed:
		streams.reloads.Add(1)
		streams.reload.add(time.Since(start))
	default:
		streams.reloadSkips.Add(1)
	}
}

func countStreamArrival(event domain.RealtimeEvent) {
	if !streamCounting {
		return
	}
	kind := streamKindOf(event)
	streams.counts[streamArrived][kind].Add(1)
	if !event.CreatedAt.IsZero() {
		streams.arrivalAge[kind].add(max(0, time.Since(event.CreatedAt)))
	}
}

// countStreamPassed records that the hub's position moved from last to seq.
// Everything between them was given up. The caller holds the hub's mutex.
func countStreamPassed(last, seq int64) {
	if !streamCounting {
		return
	}
	now := time.Now()
	if last == 0 {
		last = seq - 1
	}
	if skipped := seq - last - 1; skipped > 0 {
		streams.gaps.Add(1)
		streams.gapSkipped.Add(skipped)
	}
	for n := max(last+1, seq-int64(len(streams.passed))+1); n <= seq; n++ {
		slot := &streams.passed[n%int64(len(streams.passed))]
		slot.seq, slot.at = n, now
	}
	streams.head.Store(max(streams.head.Load(), seq))
}

func countStreamLate(event domain.RealtimeEvent) {
	if !streamCounting {
		return
	}
	countStream(streamLate, event)
	if slot := streams.passed[event.Seq%int64(len(streams.passed))]; slot.seq == event.Seq {
		streams.lateBy[streamKindOf(event)].add(time.Since(slot.at))
	}
}

func countStreamOnline(delta int64) {
	if streamCounting {
		streams.online.add(delta)
	}
}

// countStreamTaken returns when each event of a batch entered the queue.
func countStreamTaken(s *realtimeSubscriber, batch []domain.RealtimeEvent) []time.Time {
	if !streamCounting {
		return nil
	}
	queued := make([]time.Time, len(batch))
	s.mu.Lock()
	for i, event := range batch {
		queued[i] = s.queuedAt[eventKey(event)]
		delete(s.queuedAt, eventKey(event))
	}
	s.mu.Unlock()
	now := time.Now()
	for i, event := range batch {
		countStream(streamTaken, event)
		if !queued[i].IsZero() {
			streams.age[streamKindOf(event)].add(now.Sub(queued[i]))
		}
	}
	return queued
}

func countStreamBusy() func() {
	if !streamCounting {
		return func() {}
	}
	start := time.Now()
	streams.busy.add(1)
	return func() {
		streams.busy.add(-1)
		streams.batch.add(time.Since(start))
	}
}

type streamProjectionKey struct{}

// streamProjection follows one event through one stream's projection. Only
// the stream's own goroutine uses it, except for the revision flag.
type streamProjection struct {
	kind        streamKind
	event       int
	start, from time.Time
	attemptFrom time.Time
	step        streamStep
	tries       int
	failure     streamResult
	moved       store.StreamMoved
}

func streamProjectionOf(ctx context.Context) *streamProjection {
	if !streamCounting {
		return nil
	}
	p, _ := ctx.Value(streamProjectionKey{}).(*streamProjection)
	return p
}

func (p *streamProjection) to(step streamStep) {
	if p == nil {
		return
	}
	now := time.Now()
	streams.steps[p.kind.class()][p.step].add(now.Sub(p.from))
	p.step, p.from = step, now
}

func (p *streamProjection) begin() {
	if p == nil {
		return
	}
	p.to(stepOther)
	p.tries++
	p.attemptFrom = time.Now()
	p.moved.Take()
}

func (p *streamProjection) ended(err error) {
	if p == nil {
		return
	}
	result := resultDelivered // only "the attempt succeeded" at this point
	p.failure = resultFlush   // what is left can only fail while writing
	if err != nil {
		result = streamFailure(err, p.moved.Take())
		p.failure = result
	}
	streams.attempts[p.kind.class()][p.step][result].Add(1)
	if p.kind.class() == 0 {
		streams.attempt[result].add(time.Since(p.attemptFrom))
	}
}

func (p *streamProjection) failed(err error) {
	if p != nil && err != nil {
		p.failure = streamFailure(err, p.moved.Take())
	}
}

func streamFailure(err error, moved bool) streamResult {
	switch {
	case moved, errors.Is(err, errLiveEventSourceStale), errors.Is(err, store.ErrEventAccessStale), errors.Is(err, store.ErrResourceAccessChanged):
		return resultMoved
	case errors.Is(err, context.DeadlineExceeded):
		return resultDeadline
	case errors.Is(err, context.Canceled):
		return resultCanceled
	case errors.Is(err, errRealtimeProjectionStale):
		return resultChanged
	case errors.Is(err, errRealtimeBudget), errors.Is(err, store.ErrEventSourceBudget), errors.Is(err, store.ErrMetadataWorkBudget), errors.Is(err, store.ErrMetadataPageBudget):
		return resultBudget
	case errors.Is(err, store.ErrAuthForbidden):
		return resultDenied
	case databaseReadUnavailable(err):
		return resultDatabase
	}
	return resultOther
}

func countSyncSQL(ctx context.Context) context.Context {
	if !streamCounting {
		return ctx
	}
	return store.WithStreamSQL(ctx, &streams.syncSQL)
}

// countSyncPage counts a page that was written to the client.
func countSyncPage(result syncV2ChangesResponse, bytes int) {
	streams.syncPages.Add(1)
	streams.syncBytes.Add(int64(bytes))
	streams.syncTransactions.Add(int64(len(result.Transactions)))
	if result.ResyncRequired {
		streams.syncResyncs.Add(1)
	}
	for _, transaction := range result.Transactions {
		streams.syncChanges.Add(int64(len(transaction.Upserts) + len(transaction.Removals)))
	}
}

func countStreamBuildSQL(ctx context.Context) context.Context {
	if !streamCounting || store.StreamSQLOf(ctx) == &streams.syncSQL {
		return ctx
	}
	return store.WithStreamSQL(ctx, &streams.buildSQL)
}

func countStreamBuild(ctx context.Context, start time.Time, err error) {
	if !streamCounting {
		return
	}
	result := resultDelivered
	if err != nil {
		p := streamProjectionOf(ctx)
		moved := p != nil && p.moved.Take()
		if moved {
			store.NoteStreamMoved(ctx) // the attempt still has to see it
		}
		result = streamFailure(err, moved)
	}
	if store.StreamSQLOf(ctx) == &streams.syncSQL {
		streams.syncBuilds[result].Add(1)
		streams.syncBuild.add(time.Since(start))
		return
	}
	streams.builds[result].Add(1)
	streams.build[result].add(time.Since(start))
}

// countProjectedRealtime writes one event exactly as before and records what
// became of it.
func (s *server) countProjectedRealtime(w http.ResponseWriter, r *http.Request, event domain.RealtimeEvent, queued []time.Time, index int) bool {
	writer, ok := w.(*realtimeBudgetWriter)
	if !streamCounting || !ok {
		return s.writeProjectedRealtime(w, r, event)
	}
	now := time.Now()
	p := &streamProjection{kind: streamKindOf(event), event: streamType(event.Type), start: now, from: now, failure: resultOther}
	streams.counts[streamStarted][p.kind].Add(1)
	if index < len(queued) && !queued[index].IsZero() {
		streams.startAge[p.kind].add(now.Sub(queued[index]))
	}
	writer.streamFrame = ""
	ctx := store.WithStreamMoved(context.WithValue(r.Context(), streamProjectionKey{}, p), &p.moved)
	ctx = store.WithStreamSQL(ctx, &streams.restSQL)
	written := s.writeProjectedRealtime(w, r.WithContext(ctx), event)
	result := p.failure
	switch frame := writer.streamFrame; {
	case !written && frame != "":
		result = resultFlush
	case !written && r.Context().Err() != nil:
		result = resultCanceled
	case !written:
	case frame == "":
		result = resultHidden
	case frame == "workspace.resync_required":
		result = resultMarker
	default:
		result = resultDelivered
	}
	path := 0
	if p.step == stepFallback {
		path = 1
	}
	streams.paths[p.kind.class()][path].Add(1)
	p.to(stepOther)
	streams.frames[p.kind][result].Add(1)
	if p.kind.class() == 0 {
		streams.tries[min(p.tries, len(streams.tries)-1)].Add(1)
		streams.types[p.event][result].Add(1)
		streams.frame[result].add(time.Since(p.start))
	}
	return written
}

func streamCountSnapshot() map[string]int64 {
	out := map[string]int64{}
	put := func(name string, value *atomic.Int64) {
		if n := value.Load(); n != 0 {
			out[name] = n
		}
	}
	hist := func(name string, h *streamHist) {
		put(name+"~sum", &h.sum)
		for i := range h.buckets {
			put(name+"~"+strconv.Itoa(i), &h.buckets[i])
		}
	}
	for i := range streams.counts {
		for k := range streams.counts[i] {
			put(streamPointNames[i]+"."+streamKindNames[k], &streams.counts[i][k])
		}
	}
	for class, name := range []string{"record.", "rest."} {
		for i := range streams.attempts[class] {
			hist("step."+name+streamStepNames[i], &streams.steps[class][i])
			for k := range streams.attempts[class][i] {
				put("try."+name+streamStepNames[i]+"."+streamResultNames[k], &streams.attempts[class][i][k])
			}
		}
		put("path."+name+"shared", &streams.paths[class][0])
		put("path."+name+"fallback", &streams.paths[class][1])
	}
	for i := range streams.frames {
		name := streamKindNames[i]
		for k := range streams.frames[i] {
			put("frame."+name+"."+streamResultNames[k], &streams.frames[i][k])
		}
		hist("arrivalAge."+name, &streams.arrivalAge[i])
		hist("lateBy."+name, &streams.lateBy[i])
		hist("age."+name, &streams.age[i])
		hist("startAge."+name, &streams.startAge[i])
	}
	for i := range streams.types {
		for k := range streams.types[i] {
			put("type."+streamTypeNames[i]+"."+streamResultNames[k], &streams.types[i][k])
		}
	}
	for i := range streams.tries {
		put("tries."+strconv.Itoa(i), &streams.tries[i])
	}
	for i := range streams.builds {
		put("build."+streamResultNames[i], &streams.builds[i])
		hist("buildTime."+streamResultNames[i], &streams.build[i])
		hist("frameTime."+streamResultNames[i], &streams.frame[i])
		hist("tryTime."+streamResultNames[i], &streams.attempt[i])
	}
	for name, value := range map[string]*atomic.Int64{"gaps": &streams.gaps,
		"gapSkipped": &streams.gapSkipped, "head": &streams.head, "reloads": &streams.reloads, "reloadSkips": &streams.reloadSkips,
		"reloadFailures": &streams.reloadFailures, "remoteBatches": &streams.remoteBatches, "cohortTimeouts": &streams.cohortTimeouts, "cohortReads": &streams.cohortReads} {
		put(name, value)
	}
	for name, h := range map[string]*streamHist{"remoteWait": &streams.remoteWait, "reload": &streams.reload, "reloadFailed": &streams.reloadFailed,
		"cohortWait": &streams.cohortWait, "cohortRead": &streams.cohortRead, "joinWait": &streams.joinWait, "budgetWait": &streams.budgetWait, "batch": &streams.batch} {
		hist(name, h)
	}
	for name, c := range map[string]*store.StreamSQL{"sql.build.": &streams.buildSQL, "sql.rest.": &streams.restSQL, "sql.sync.": &streams.syncSQL} {
		put(name+"main.statements", &c.Main.Statements)
		put(name+"main.wait", &c.Main.Wait)
		put(name+"main.nanos", &c.Main.Nanos)
		put(name+"critical.statements", &c.Critical.Statements)
		put(name+"critical.wait", &c.Critical.Wait)
		put(name+"critical.nanos", &c.Critical.Nanos)
		put(name+"begins", &c.Begins)
		put(name+"begin.nanos", &c.Begin)
		put(name+"tx.nanos", &c.Tx)
		put(name+"blind.nanos", &c.Blind)
		put(name+"issueReads", &c.IssueReads)
		put(name+"issueSingles", &c.IssueSingles)
	}
	for i := range streams.syncBuilds {
		put("syncBuild."+streamResultNames[i], &streams.syncBuilds[i])
	}
	hist("syncBuildTime", &streams.syncBuild)
	for name, value := range map[string]*atomic.Int64{"sync.attempts": &streams.syncAttempts, "sync.pages": &streams.syncPages, "sync.resyncs": &streams.syncResyncs,
		"sync.transactions": &streams.syncTransactions, "sync.changes": &streams.syncChanges, "sync.bytes": &streams.syncBytes} {
		put(name, value)
	}
	for name, value := range store.SaveCounts() {
		out[name] = value
	}
	for name, value := range store.IssueSnapshotCounts() {
		out[name] = value
	}
	freshness.Range(func(key, value any) bool {
		count := value.(*freshnessCount)
		put("fresh."+key.(string)+".requests", &count.requests)
		put("fresh."+key.(string)+".refused", &count.refused)
		put("fresh."+key.(string)+".canceled", &count.canceled)
		hist("freshWait."+key.(string), &count.wait)
		hist("freshRefusedAfter."+key.(string), &count.refusedAfter)
		return true
	})
	longest, open := store.CopyLagNow()
	out["now.copyLag.longest"], out["now.copyLag.open"] = int64(longest), open
	out["now.writeSlots.held"], out["now.writeSlots.waiting"], out["now.writeSlots.limit"] = store.WriteSlotsNow()
	for name, value := range store.OpenTransactionsNow() {
		out[name] = value
	}
	main, critical := store.StreamPools()
	for name, stats := range map[string]sql.DBStats{"main.": main, "critical.": critical} {
		out["pool."+name+"waitCount"] = stats.WaitCount
		out["pool."+name+"waitNanos"] = int64(stats.WaitDuration)
		out["now."+name+"open"] = int64(stats.OpenConnections)
		out["now."+name+"inUse"] = int64(stats.InUse)
		out["now."+name+"max"] = int64(stats.MaxOpenConnections)
	}
	out["onlineNanos"] = streams.online.add(0)
	out["busyNanos"] = streams.busy.add(0)
	return out
}

// freshnessCount counts the requests of one route that waited for the
// installed workspace, and those refused because it stayed behind.
type freshnessCount struct {
	requests, refused, canceled atomic.Int64
	wait, refusedAfter          streamHist
}

var freshness sync.Map // route -> *freshnessCount

func countFreshness(r *http.Request, waited time.Duration, err error) {
	if !streamCounting {
		return
	}
	route := "other"
	if mux, ok := r.Context().Value(coldAuthorizationMuxKey{}).(*http.ServeMux); ok {
		if _, pattern := mux.Handler(r); pattern != "" {
			route = strings.ReplaceAll(pattern, " ", "_")
		}
	}
	value, _ := freshness.LoadOrStore(route, new(freshnessCount))
	count := value.(*freshnessCount)
	count.requests.Add(1)
	switch {
	case err == nil || errors.Is(err, sql.ErrNoRows): // the latter is a 404
		count.wait.add(waited)
	case r.Context().Err() != nil:
		count.canceled.Add(1)
	default:
		count.refused.Add(1)
		count.refusedAfter.add(waited)
	}
}
