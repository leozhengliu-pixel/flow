package telemetry

import (
	"cmp"
	"context"
	"crypto/rand"
	randv2 "math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

type requestKey struct{}
type workKey struct{}
type recorderKey struct{}

type request struct {
	recorder       *Recorder
	route, method  string
	start          time.Time
	sampled        bool
	inFlight       *flight
	readBytes      atomic.Int64
	workBytes      atomic.Int64
	peakWorkBytes  atomic.Int64
	idle           atomic.Int64
	mu             sync.Mutex
	finished       bool
	stages         [stageCount]stageSample
	firstByteQueue time.Duration
	// bootstrapImage: the paged bootstrap's resident image use, if any.
	bootstrapImage *BootstrapImage
}

type stageSample struct {
	total, longest time.Duration
	writesAtEnd    time.Duration
	count          int64
	rows           int64
	examined       int64
	examinedCount  int64
	start          time.Time
	kind, detail   string
}

func fromContext(ctx context.Context) *request {
	if !Enabled() || ctx == nil {
		return nil
	}
	r, _ := ctx.Value(requestKey{}).(*request)
	return r
}

// FromContext retrieves the enabled recorder attached to a request or worker.
func FromContext(ctx context.Context) *Recorder {
	if !Enabled() || ctx == nil {
		return nil
	}
	if r := fromContext(ctx); r != nil {
		return r.recorder
	}
	rec, _ := ctx.Value(recorderKey{}).(*Recorder)
	return rec
}

func WithRecorder(ctx context.Context, r *Recorder) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, recorderKey{}, r)
}

func Route(ctx context.Context) string {
	if r := fromContext(ctx); r != nil {
		return r.route
	}
	return Unmatched
}

func PresenceHeartbeat(ctx context.Context) bool {
	r := fromContext(ctx)
	return r != nil && r.method == "POST" && r.route == "/api/realtime/presence"
}

func WithWork(ctx context.Context, kind WorkKind) context.Context {
	if FromContext(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, workKey{}, kind)
}

func Work(ctx context.Context) WorkKind {
	kind, _ := ctx.Value(workKey{}).(WorkKind)
	if kind >= WorkKindCount {
		return WorkOther
	}
	return kind
}

// BeginRequest binds only the route returned by Flow's static route inventory.
func (rec *Recorder) BeginRequest(ctx context.Context, route, verb string) context.Context {
	route = rec.safeRoute(route)
	verb = method(verb)
	inFlight := rec.inFlight[requestKeyLabels{route, verb}]
	if inFlight == nil {
		inFlight = rec.inFlight[requestKeyLabels{Unmatched, verb}]
	}
	inFlight.value.Add(1)
	inFlight.seen.Store(true)
	r := &request{
		recorder: rec, route: route, method: verb, start: time.Now(), inFlight: inFlight,
		sampled: rec.sampled(),
	}
	return context.WithValue(ctx, requestKey{}, r)
}

func (rec *Recorder) sampled() bool {
	rate := rec.options.SampleRate
	return rate >= 1 || rate > 0 && randv2.Float64() < rate
}

func (rec *Recorder) EndRequest(ctx context.Context, code int, busy bool, written int64) {
	r, _ := ctx.Value(requestKey{}).(*request)
	r.inFlight.value.Add(-1)
	read := r.readBytes.Load()
	rec.bodyBytes.Add(-read)
	end := time.Now()
	elapsed := end.Sub(r.start)
	labels := labels{route: r.route, method: r.method, status: statusClass(code)}
	active := max(0, elapsed-time.Duration(r.idle.Load()))
	rec.requests(labels, elapsed, active, read, written, code == 503, busy)
	if rec.legacyHTTP != nil {
		rec.legacyHTTP.record(ctx, labels, code, elapsed, read, written)
	}
	slow := active >= rec.options.SlowRequest && !longLivedRoute(r.route)
	failed := code >= 500
	r.mu.Lock()
	r.finished = true
	if r.stages[DownloadAdmission].count > 0 {
		rec.downloadStages(labels, &r.stages)
	}
	if !slow && !failed && !r.sampled {
		r.mu.Unlock()
		return
	}
	stages := r.stages
	if r.method == "POST" && (r.route == "/mcp" || r.route == "/mcp/readonly") {
		stages[MCP].detail = MCPError(code, cmp.Or(stages[MCP].detail, stages[MCPProtocol].detail, "none"))
	}
	image := r.bootstrapImage
	firstByteQueue := r.firstByteQueue
	r.mu.Unlock()

	record := traceRecord{labels: labels, start: r.start, end: end, stages: stages, failed: failed,
		bootstrapImage: image.Sample(), firstByteQueue: firstByteQueue, peakWorkBytes: r.peakWorkBytes.Load()}
	if slow || failed {
		record.tail = true
	}
	rec.submitTrace(&record)
	if slow {
		rec.queueEvent(event{kind: slowRequest, trace: record})
	}
}

func (rec *Recorder) submitTrace(record *traceRecord) {
	if rec.targets[traces].url == "" {
		return
	}
	if len(rec.traceQueue) == cap(rec.traceQueue) {
		rec.dropRecords(traces, 1)
		return
	}
	_, _ = rand.Read(record.id[:])
	_, _ = rand.Read(record.root[:])
	rec.queueTrace(*record)
}

type JobRun struct {
	request *request
	kind    string
}

func (rec *Recorder) BeginJob(ctx context.Context, kind string) (context.Context, JobRun) {
	if rec == nil {
		return ctx, JobRun{}
	}
	r := &request{recorder: rec, route: Unmatched, start: time.Now(), sampled: rec.sampled()}
	if parent := fromContext(ctx); parent != nil {
		r.route, r.method = parent.route, parent.method
	}
	ctx = context.WithValue(ctx, requestKey{}, r)
	return WithWork(ctx, WorkBackground), JobRun{request: r, kind: enum(kind, jobKinds)}
}

func (job JobRun) End() {
	r := job.request
	if r == nil {
		return
	}
	end := time.Now()
	elapsed := end.Sub(r.start)
	rec := r.recorder
	rec.observe(jobDuration, labels{kind: job.kind}, elapsed.Seconds())
	r.mu.Lock()
	r.finished = true
	slow := elapsed >= rec.options.SlowRequest
	if !r.sampled && !slow {
		r.mu.Unlock()
		return
	}
	record := traceRecord{labels: labels{route: r.route, method: r.method, kind: job.kind},
		start: r.start, end: end, stages: r.stages, job: true, tail: slow}
	r.mu.Unlock()
	rec.submitTrace(&record)
}

func (rec *Recorder) BodyBytes(ctx context.Context, delta int64) {
	rec.bodyBytes.Add(delta)
	r, _ := ctx.Value(requestKey{}).(*request)
	r.readBytes.Add(delta)
}

type workOwner struct {
	route string
	kind  WorkKind
}

type workStats struct{ used, peak, waiting int64 }

type Admission struct {
	rec     *Recorder
	request *request
	owner   workOwner
	timing  Timing
	waiting bool
}

func (fallback *Recorder) BeginAdmission(ctx context.Context) Admission {
	rec := FromContext(ctx)
	if rec == nil {
		rec = fallback
	}
	if rec == nil {
		return Admission{}
	}
	r := fromContext(ctx)
	kind := Work(ctx)
	route := Unmatched
	if r != nil {
		route = r.route
		if kind == WorkOther {
			kind = WorkRead
			if r.method != "GET" && r.method != "HEAD" {
				kind = WorkWrite
			}
		}
	}
	return Admission{rec: rec, request: r, owner: workOwner{route, kind}, timing: begin(ctx, WorkAdmission, kind.String(), "")}
}

func (a *Admission) Wait() {
	if a.rec != nil && !a.waiting {
		a.waiting = true
		a.rec.activeMu.Lock()
		a.rec.workKinds[a.owner.kind].waiting++
		a.rec.activeMu.Unlock()
	}
}

func (a Admission) End() {
	if a.waiting {
		a.rec.activeMu.Lock()
		a.rec.workKinds[a.owner.kind].waiting--
		a.rec.activeMu.Unlock()
	}
	a.timing.End()
}

func (a Admission) Active() bool { return a.rec != nil }

func (a Admission) Refused(contended bool) {
	if a.rec != nil {
		a.rec.WorkRefused(a.owner.kind, contended)
	}
}

// Charge retains the owner and request counters without retaining the context.
func (a Admission) Charge(delta int64) {
	rec := a.rec
	if rec == nil {
		return
	}
	rec.activeMu.Lock()
	defer rec.activeMu.Unlock()
	k := &rec.workKinds[a.owner.kind]
	k.used += delta
	k.peak = max(k.peak, k.used)
	rec.workHolders[a.owner] += delta
	if rec.workHolders[a.owner] == 0 {
		delete(rec.workHolders, a.owner)
	}
	if r := a.request; r != nil && r.inFlight != nil {
		after := r.workBytes.Add(delta)
		if peak := r.peakWorkBytes.Load(); after > peak {
			r.peakWorkBytes.Store(after)
		}
		switch {
		case after == 0:
			delete(rec.active, r)
		case after == delta && len(rec.active) < 512:
			rec.active[r] = struct{}{}
		}
	}
}

func (rec *Recorder) topWork() []WorkHolder {
	rec.activeMu.Lock()
	defer rec.activeMu.Unlock()
	top := make([]WorkHolder, 0, 8)
	for owner, bytes := range rec.workHolders {
		h := WorkHolder{owner.kind, owner.route, bytes}
		top = keepTop(top, h, bytes, func(x WorkHolder) int64 { return x.Bytes })
	}
	return top
}

type requestHolder struct {
	Route, Method        string
	WorkBytes, BodyBytes int64
	ElapsedMillis        int64
}

func (rec *Recorder) topRequests(now time.Time) []requestHolder {
	top := make([]requestHolder, 0, 8)
	rec.activeMu.Lock()
	defer rec.activeMu.Unlock()
	for r := range rec.active {
		h := requestHolder{r.route, r.method, r.workBytes.Load(), r.readBytes.Load(), max(0, now.Sub(r.start).Milliseconds())}
		top = keepTop(top, h, h.WorkBytes, func(x requestHolder) int64 { return x.WorkBytes })
	}
	return top
}

// Idle starts a period in which a handler has nothing to do until something
// happens or its time is up. The returned function ends the period. A long
// poll is then as slow as the work it did, not as the time it was held open.
func Idle(ctx context.Context) func() {
	r := fromContext(ctx)
	if r == nil {
		return func() {}
	}
	start := time.Now()
	return func() { r.idle.Add(int64(time.Since(start))) }
}

func longLivedRoute(route string) bool {
	switch route {
	case "/api/events", "/api/realtime/events", "/api/realtime/socket",
		"/api/agent/sessions/stream", "/api/agent/sessions/{id}/messages/stream",
		"/api/agent/sessions/{id}/messages/{messageId}/stream", "/api/coding/environments/{id}/terminal":
		return true
	}
	return false
}

// Begin and End use fixed storage on the request. The longest instance of
// each stage becomes a span. The totals and counts include repeated stages.
func Begin(ctx context.Context, stage Stage) Timing {
	return begin(ctx, stage, "", "")
}

func begin(ctx context.Context, stage Stage, kind, detail string) Timing {
	r := fromContext(ctx)
	if r == nil {
		return Timing{}
	}
	return Timing{request: r, stage: stage, start: time.Now(), kind: kind, detail: detail}
}

type Timing struct {
	request      *request
	stage        Stage
	start        time.Time
	kind, detail string
}

func (t Timing) End() {
	if t.request != nil {
		t.request.addStage(t.stage, t.start, time.Since(t.start), t.kind, t.detail)
	}
}

// EndDirectoryRows records application-side candidate rows examined by a
// directory pass. It does not estimate rows visited inside the SQL engine.
func (t Timing) EndDirectoryRows(rows int) {
	if t.request != nil && t.stage == DirectoryRows {
		t.request.addStageSample(t.stage, t.start, time.Since(t.start), "", "", int64(rows), 0, false)
	}
}

// EndAuthorizationRows records caller-side rows and optionally reads the
// engine's row count for a slow statement. The probe has its own time budget.
func (t Timing) EndAuthorizationRows(rows int64, elapsed time.Duration, readExamined func() (int64, bool)) {
	if t.request == nil || t.stage.authorizationTable() == "" {
		return
	}
	var examined int64
	var known bool
	if readExamined != nil && elapsed >= min(t.request.recorder.options.SlowRequest, 100*time.Millisecond) {
		examined, known = readExamined()
	}
	t.request.addStageSample(t.stage, t.start, elapsed, "", "", rows, examined, known)
}

// EndKind ends the timing with kind, a fixed label chosen by the caller
// (never a request value).
func (t Timing) EndKind(kind string) {
	t.kind = kind
	t.End()
}

// RecordWriteRefusal records that a write was refused while it was in stage
// (one of the write admission stages, or another stage it waited in) for
// cause (one of writeRefusalCauses; anything else is "other"). The slow
// event names both.
func RecordWriteRefusal(ctx context.Context, stage Stage, cause string) {
	if r := fromContext(ctx); r != nil && stage < stageCount {
		r.addStage(WriteRefused, time.Now(), 0, enum(cause, writeRefusalCauses), stage.String())
	}
}

// StageNamed returns the stage with the exported name, if there is one.
func StageNamed(name string) (Stage, bool) {
	for i, candidate := range stageNames {
		if candidate == name {
			return Stage(i), true
		}
	}
	return stageCount, false
}

func (r *request) addStage(stage Stage, start time.Time, elapsed time.Duration, kind, detail string) {
	r.addStageSample(stage, start, elapsed, kind, detail, 0, 0, false)
}

func (r *request) addStageSample(stage Stage, start time.Time, elapsed time.Duration, kind, detail string, rows, examined int64, known bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished {
		return
	}
	sample := &r.stages[stage]
	sample.add(start, elapsed, kind, detail)
	sample.writesAtEnd = r.stages[ProjectWrite].total
	sample.rows += rows
	if known {
		sample.examined += examined
		sample.examinedCount++
	}
}

func (s *stageSample) add(start time.Time, elapsed time.Duration, kind, detail string) {
	s.count++
	s.total += elapsed
	if s.count == 1 || elapsed > s.longest {
		s.start, s.longest, s.kind, s.detail = start, elapsed, kind, detail
	}
}

// Record adds one instance of stage that the caller measured itself, for a
// step that does not begin and end in one function.
func Record(ctx context.Context, stage Stage, start time.Time, elapsed time.Duration) {
	if r := fromContext(ctx); r != nil && stage < stageCount {
		r.addStage(stage, start, elapsed, "", "")
		switch stage {
		case MetadataReadQueue, MetadataReadService, BootstrapRead, BootstrapPrepare:
			r.recorder.observe(metadataReadDuration, labels{route: r.route, method: r.method, kind: stage.String()}, elapsed.Seconds())
		}
	}
}

// RecordDeadline records that the request reached its first-byte bound after
// elapsed while it was in pending, with the queue time accumulated at expiry.
func RecordDeadline(ctx context.Context, start time.Time, elapsed time.Duration, pending Stage, queue time.Duration) {
	if r := fromContext(ctx); r != nil {
		r.mu.Lock()
		if !r.finished {
			r.firstByteQueue = queue
			r.stages[FirstByteDeadline].add(start, elapsed, pending.String(), "")
		}
		r.mu.Unlock()
	}
}

func MutationStage(ctx context.Context, stage, event string, start time.Time, elapsed time.Duration) {
	r := fromContext(ctx)
	if r == nil {
		return
	}
	which := Mutation
	switch stage {
	case "lock_wait":
		which = MutationLock
	case "load", "clone", "reload", "load_metadata", "prepare":
		which = MutationLoad
	case "mutate", "callback":
		which = MutationApply
	case "persist", "records", "progress", "metadata", "ordinal-resident-publication":
		which = MutationPersist
	case "commit", "ordinal-commit":
		which = MutationCommit
	case "event-prepare":
		which = MutationEventPrepare
	case "publication-prepare":
		which = MetadataPublicationPrepare
	case "publication-install":
		which = MetadataPublicationInstall
	case "work-wait":
		which = WorkAdmission
	case "generation", "image", "ordinal-install":
		which = MetadataInstall
	default:
		return
	}
	r.addStage(which, start, elapsed, enum(event, mutationKinds), "")
}

func BeginMutation(ctx context.Context, event string) Timing {
	if !Enabled() {
		return Timing{}
	}
	return begin(ctx, Mutation, enum(event, mutationKinds), "")
}

type Operation struct {
	rec          *Recorder
	ctx          context.Context
	stage        Stage
	start        time.Time
	kind, detail string
}

func BeginSQL(ctx context.Context, statement string) Operation {
	rec := FromContext(ctx)
	if rec == nil {
		return Operation{}
	}
	kind, table := sqlIdentity(statement)
	return Operation{rec, ctx, SQL, time.Now(), kind, table}
}

func BeginOperation(ctx context.Context, stage Stage, name string) Operation {
	rec := FromContext(ctx)
	if rec == nil {
		return Operation{}
	}
	kind := ""
	switch stage {
	case Job:
		kind = enum(name, jobKinds)
	case MCP:
		return Operation{rec, ctx, stage, time.Now(), rec.safeTool(name), "none"}
	case External:
		switch name {
		case "webhook", "model":
			kind = name
		}
	}
	return Operation{rec, ctx, stage, time.Now(), kind, ""}
}

func BeginExternal(ctx context.Context, kind, host string) Operation {
	op := BeginOperation(ctx, External, kind)
	if op.rec != nil {
		// A destination is eligible only when it was allowlisted at startup.
		op.detail = op.rec.safeHost(host)
	}
	return op
}

func MCPError(code int, category string) string {
	if category != "none" || code < 400 {
		return category
	}
	if code >= 500 {
		return cmp.Or(map[int]string{503: "busy", 504: "deadline"}[code], "internal")
	}
	return cmp.Or(map[int]string{401: "denied", 403: "denied", 429: "busy"}[code], "invalid")
}

// EndMCP keeps the error with the tool timing, off the metric labels.
func (op Operation) EndMCP(category string) {
	if op.stage == MCP || op.stage == MCPProtocol {
		op.detail = enum(category, mcpErrors)
	}
	op.End()
}

func (op Operation) End() {
	if op.rec == nil {
		return
	}
	elapsed := time.Since(op.start)
	l := labels{route: Route(op.ctx), kind: op.kind}
	if r := fromContext(op.ctx); r != nil {
		r.addStage(op.stage, op.start, elapsed, op.kind, op.detail)
	}
	switch op.stage {
	case SQL:
		// Tables and hosts are trace-only. This keeps series cardinality
		// independent of the number of tables each route touches.
		op.rec.observe(sqlDuration, l, elapsed.Seconds())
	case External:
		op.rec.observe(externalDuration, l, elapsed.Seconds())
	case MCP:
		op.rec.observe(mcpDuration, l, elapsed.Seconds())
	case Job:
		op.rec.observe(jobDuration, labels{kind: op.kind}, elapsed.Seconds())
	}
}

// DatabaseRetry distinguishes failed transactions and actual retry attempts.
func DatabaseRetry(ctx context.Context, backend, reason string, retry bool) {
	if rec := FromContext(ctx); rec != nil {
		if backend == "" {
			backend = rec.options.DatabaseDriver
		}
		backend = enum(backend, []string{"sqlite", "mysql", "postgres"})
		reason = enum(reason, []string{"deadlock", "serialization", "lock_wait", "busy", "concurrent_write"})
		m := dbFailures
		if retry {
			m = dbRetries
		}
		rec.add(m, labels{route: Route(ctx), kind: backend, status: reason}, 1)
	}
}

func RealtimeMessage(rec *Recorder, transport, kind string, size int) {
	if rec == nil {
		return
	}
	transport = enum(transport, []string{"sse", "sync", "collaboration_in", "collaboration_out"})
	l := labels{kind: enum(kind, messageKinds), method: transport}
	rec.observe(realtimeFrames, l, float64(size))
}

func DocumentBodyAck(rec *Recorder, elapsed time.Duration) {
	rec.observe(documentBodyAckDuration, labels{}, elapsed.Seconds())
}

func RecordDocumentBody(ctx context.Context) {
	if r := fromContext(ctx); r != nil {
		r.recorder.observe(documentSize, labels{route: r.route}, float64(r.readBytes.Load()))
	}
}
