package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"reflect"
	"sync"
	"time"

	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

const issueBootstrapBatchWindow = 25 * time.Millisecond

type issueBootstrapBatchKey struct{}

type issueBootstrapBatchScope struct {
	workspace, principal string
	projection           string
	journal, gzip        bool
	workspaceID, epoch   string
}

// Batches share one projection and gzip stream among concurrent browser
// requests. Seal a batch before taking the SQL snapshot so every member
// observes a read that started after it arrived, including live overlays.
// SQL session reads never join a sealed batch. Other paths keep the
// revision check for late arrivals.
type issueBootstrapBatches struct {
	mu      sync.Mutex
	active  map[issueBootstrapBatchScope]*issueBootstrapBatch
	waiting int64
}

type issueBootstrapBatch struct {
	done     chan struct{}
	readers  int
	sealed   bool
	finished bool
	// revision is the workspace's IssueBootstrapRevision read before the
	// batch sealed and its read began; "" when unknown.
	revision string

	share     bool
	attempted bool
	cancelled bool
	file      *store.RecordSpool
	size      int64
	workspace string
	epoch     string
	headers   http.Header
}

func (b *issueBootstrapBatches) join(scope issueBootstrapBatchScope, limit int64) (batch *issueBootstrapBatch, producer, joined bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if batch = b.active[scope]; batch == nil {
		if b.active == nil {
			b.active = make(map[issueBootstrapBatchScope]*issueBootstrapBatch)
		}
		batch = &issueBootstrapBatch{done: make(chan struct{}), readers: 1}
		b.active[scope] = batch
		return batch, true, true
	}
	// A session snapshot includes personal overrides that don't advance
	// the workspace revision. A late arrival needs its own gated read.
	if batch.sealed && scope.workspaceID != "" {
		return nil, false, false
	}
	if b.waiting >= limit {
		return nil, false, false
	}
	b.waiting++
	if !batch.sealed {
		batch.readers++
	}
	return batch, false, !batch.sealed
}

func (b *issueBootstrapBatches) seal(batch *issueBootstrapBatch, revision string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	batch.sealed = true
	batch.share = batch.readers > 1
	batch.revision = revision
}

// attach joins a request that arrived after the batch sealed to its shared
// response when the revision it read on arrival is the batch's.
func (b *issueBootstrapBatches) attach(batch *issueBootstrapBatch, revision string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if batch.finished || !batch.share || revision == "" || revision != batch.revision {
		return false
	}
	batch.readers++
	return true
}

func (b *issueBootstrapBatches) finish(scope issueBootstrapBatchScope, batch *issueBootstrapBatch) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.active, scope)
	batch.finished = true
	close(batch.done)
}

func (b *issueBootstrapBatches) leave(batch *issueBootstrapBatch, producer, joined bool) {
	b.mu.Lock()
	if !producer {
		b.waiting--
	}
	var file *store.RecordSpool
	if joined {
		batch.readers--
		if batch.readers == 0 {
			file = batch.file
		}
	}
	b.mu.Unlock()
	removeLegacySpool(file)
}

func (s *server) batchIssueBootstrap(next http.Handler) http.Handler {
	gated := s.metadataGate.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if batch, _ := r.Context().Value(issueBootstrapBatchKey{}).(*issueBootstrapBatch); batch != nil {
			// Read before sealing: a later arrival that reads the same
			// revision arrived after it, so before this read began.
			var revision string
			if sessionBootstrapFor(r) == nil {
				if current, err := s.store.IssueBootstrapRevision(r.Context(), workspaceKey(r)); err == nil {
					revision = current
				}
			}
			s.issueBootstrapBatches.seal(batch, revision)
		}
		next.ServeHTTP(w, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		scope, eligible := s.issueBootstrapBatchScope(r)
		if eligible && requestedBootstrapBarrier(r) == 0 {
			s.serveIssueBootstrapBatch(w, r, scope, gated)
			return
		}
		gated.ServeHTTP(w, r)
	})
}

func (s *server) issueBootstrapBatchScope(r *http.Request) (issueBootstrapBatchScope, bool) {
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	_, signing := requestedFileURLLifetime(r)
	if s.authDisabled || credential.sessionToken == "" || credential.apiKey != nil || signing || r.Header.Get("Authorization") != "" ||
		r.Header.Get("Range") != "" || r.Header.Get("Upgrade") != "" || !s.ownedIssueBootstrap(r) || !s.store.RecordJournalReady() {
		return issueBootstrapBatchScope{}, false
	}
	projection := r.Header.Get("X-Flow-Projection")
	if projectListBootstrapRequested(r) {
		projection = "project-list"
	} else if projection != "issue-detail" {
		projection = ""
	}
	scope := issueBootstrapBatchScope{
		workspace: workspaceKey(r), principal: authUser(r).ID, projection: projection,
		journal: s.bootstrapWantsJournalHead(r), gzip: acceptsGzip(r.Header.Get("Accept-Encoding")),
	}
	if session := sessionBootstrapFor(r); session != nil {
		scope.workspaceID, scope.epoch = session.workspaceID, session.epoch
	}
	return scope, scope.workspace != "" && scope.principal == credential.userID
}

func (s *server) serveIssueBootstrapBatch(w http.ResponseWriter, r *http.Request, scope issueBootstrapBatchScope, gated http.Handler) {
	batches := &s.issueBootstrapBatches
	for r.Context().Err() == nil {
		enterIssueBootstrapStage(r.Context(), telemetry.BootstrapBatchWait)
		batch, producer, joined := batches.join(scope, s.metadataGate.maxQueue)
		if batch == nil {
			break
		}
		if producer {
			defer batches.leave(batch, true, true)
			header := w.Header().Clone()
			func() {
				defer func() {
					batch.cancelled = r.Context().Err() != nil
					batches.finish(scope, batch)
				}()
				timer := time.NewTimer(issueBootstrapBatchWindow)
				defer timer.Stop()
				select {
				case <-timer.C:
					ctx := context.WithValue(r.Context(), issueBootstrapBatchKey{}, batch)
					gated.ServeHTTP(w, r.WithContext(ctx))
				case <-r.Context().Done():
				}
			}()
			if !batch.attempted {
				return
			}
			clear(w.Header())
			maps.Copy(w.Header(), header)
		} else {
			if !joined {
				// Arrived after the seal: share the running read if nothing
				// it could miss has committed since it began.
				if revision, err := s.store.IssueBootstrapRevision(r.Context(), scope.workspace); err == nil {
					joined = batches.attach(batch, revision)
				}
			}
			select {
			case <-batch.done:
			case <-r.Context().Done():
				batches.leave(batch, false, joined)
				return
			}
			if !joined || batch.cancelled && batch.file == nil {
				batches.leave(batch, false, joined)
				continue
			}
			defer batches.leave(batch, false, true)
		}
		if batch.file != nil && s.deliverIssueBootstrapBatch(w, r, batch, scope.gzip) {
			return
		}
		break
	}
	if r.Context().Err() == nil {
		gated.ServeHTTP(w, r)
	}
}

// encode returns false when the request can still use the original encoder.
// If a shared write fails after consuming the read, the batch opens a fresh
// read for delivery using the normal path.
func (b *issueBootstrapBatch) encode(ctx context.Context, read *store.IssueBootstrapRead, headers http.Header, compress bool) bool {
	workspace, epoch := read.DeliveryAuthority()
	if workspace == "" || epoch == "" {
		return false
	}
	file, err := newLegacySpool()
	if err != nil {
		return false
	}
	enterIssueBootstrapStage(ctx, telemetry.BootstrapBatchEncode)
	b.attempted = true
	defer func() {
		if b.file == nil {
			removeLegacySpool(file)
		}
	}()
	var dst io.Writer = file
	var writer *gzip.Writer
	if compress {
		writer = responseGzipPool.Get().(*gzip.Writer)
		writer.Reset(file)
		defer func() {
			writer.Reset(io.Discard)
			responseGzipPool.Put(writer)
		}()
		dst = writer
	}
	if read.Resident() {
		value := reflect.ValueOf(read.Data)
		buffer := bufio.NewWriterSize(dst, 64<<10)
		err = encodeHydratedStruct(ctx, buffer, value, streamPlanFor(value.Type()), 0)
		if err == nil {
			err = buffer.WriteByte('\n')
		}
		if err == nil {
			err = buffer.Flush()
		}
	} else {
		err = read.WriteJSON(ctx, dst)
	}
	if err != nil || writer != nil && writer.Close() != nil || ctx.Err() != nil {
		return true
	}
	info, err := file.Stat()
	if err == nil {
		b.file, b.size, b.workspace, b.epoch = file, info.Size(), workspace, epoch
		b.headers = make(http.Header)
		for _, name := range []string{changeCursorHeader, "Server-Timing"} {
			if values := headers.Values(name); len(values) != 0 {
				b.headers[http.CanonicalHeaderKey(name)] = values
			}
		}
		if _, head := read.JournalSnapshot(); head != "" {
			b.headers.Set(localStoreHeader, headers.Get(localStoreHeader))
		}
	}
	return true
}

func (s *server) deliverIssueBootstrapBatch(w http.ResponseWriter, r *http.Request, batch *issueBootstrapBatch, compress bool) bool {
	if r.Context().Err() != nil {
		return true
	}
	if sessionBootstrapFor(r) != nil {
		if !s.allowSessionBootstrapDelivery(w, r, batch.workspace, batch.epoch) {
			return true
		}
	} else {
		if err := s.validateReadCredential(r); err != nil {
			writeIssueBootstrapReadError(w, err)
			return true
		}
		current, err := s.store.AuthzEpoch(r.Context(), batch.workspace)
		if err != nil {
			writeIssueBootstrapReadError(w, err)
			return true
		}
		if current != batch.epoch {
			return deferAuthorizationRetry(r, store.ErrAccessChanged)
		}
	}
	for name, values := range batch.headers {
		w.Header()[name] = append([]string(nil), values...)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if compress {
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	usePreparedIssueBootstrapBody(w)
	if s.metadataGate.write > 0 {
		controller := http.NewResponseController(w)
		_ = controller.SetWriteDeadline(time.Now().Add(s.metadataGate.write))
		defer controller.SetWriteDeadline(time.Time{})
	}
	w.WriteHeader(http.StatusOK)
	reader := io.NewSectionReader(batch.file, 0, batch.size)
	if _, err := io.Copy(w, legacyContextReader{r.Context(), reader}); err != nil && !errors.Is(err, context.Canceled) {
		panic(http.ErrAbortHandler)
	}
	return true
}
