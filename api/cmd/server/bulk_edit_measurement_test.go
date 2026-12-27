package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

const (
	bulkPages      = 50
	bulkPageHeader = "X-Test-Bulk-Page"
	bulkStream     = "/api/realtime/events"
	bulkSeed       = "/api/issue-records/bootstrap"
	bulkDelta      = "/api/sync/changes"
	bulkPost       = "/api/issues/batch"
)

type bulkStatement struct {
	path, query string
}

// Keep the HTTP observer cheap during fanout. Normalize distinct statements
// after the round. Only the notification lookup needs a bound record ID.
type bulkSQL struct {
	mu     sync.Mutex
	counts map[bulkStatement]int
	probed map[string]bool
}

func (q *bulkSQL) observe(path, query string, args []any) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.counts == nil {
		q.counts = make(map[bulkStatement]int)
		q.probed = make(map[string]bool)
	}
	q.counts[bulkStatement{path, query}]++
	if path == bulkStream && strings.Contains(query, "kind='notification' AND id=? AND owner_id=?") && len(args) >= 2 {
		if id, ok := args[1].(string); ok {
			q.probed[id] = true
		}
	}
}

type bulkSample struct {
	start               time.Time
	pages               [bulkPages + 1]bulkSQL // POST uses the last slot.
	mu                  sync.Mutex
	sink                []domain.RealtimeEvent
	publishing, batch   string
	recipient           string
	reasons, overflow   map[string]int
	published, sinkTime time.Duration
}

func (s *bulkSample) publish(svc *server, key string, e domain.RealtimeEvent) {
	began := time.Now()
	s.mu.Lock()
	s.sink = append(s.sink, e)
	s.publishing = e.ID
	if e.Type == "issue.batch_updated" {
		s.batch, s.published = e.ID, began.Sub(s.start)
	}
	s.mu.Unlock()
	svc.publishRealtime(key, e)
	s.mu.Lock()
	s.publishing = ""
	if e.Type == "notification.created" {
		s.sinkTime += time.Since(began)
	}
	s.mu.Unlock()
}

// The hub logs the reason synchronously inside publish. The replacement
// frame carries the triggering event ID. Reconcile the two counts by ID.
type bulkDiagnostics struct {
	slog.Handler
	active *atomic.Pointer[bulkSample]
}

func (h bulkDiagnostics) Handle(ctx context.Context, rec slog.Record) error {
	if rec.Message != "loadrig realtime resync" {
		return h.Handler.Handle(ctx, rec)
	}
	if s := h.active.Load(); s != nil {
		rec.Attrs(func(a slog.Attr) bool {
			if a.Key != "reason" {
				return true
			}
			reason := a.Value.String()
			s.mu.Lock()
			s.reasons[reason]++
			if reason == "subscriber-overflow" {
				s.overflow[s.publishing]++
			}
			s.mu.Unlock()
			return false
		})
	}
	return nil
}

type bulkBrowser struct {
	page                         int
	greeting                     string
	closeStream                  context.CancelFunc
	subscriber                   uint64
	base, key, viewer, workspace string
	session                      *http.Cookie
	client                       *http.Client
	stamp                        localStoreStamp
	frames                       chan bulkFrame
}

type bulkFrame struct {
	at     time.Time
	event  domain.RealtimeEvent
	cursor string
	err    error
}

func (b *bulkBrowser) request(ctx context.Context, path string, body []byte) (*http.Response, error) {
	method := "GET"
	if body != nil {
		method = "POST"
	}
	req, err := http.NewRequestWithContext(ctx, method, b.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.AddCookie(b.session)
	req.Header.Set(bulkPageHeader, strconv.Itoa(b.page))
	if req.URL.Path == bulkStream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("X-Workspace-Key", b.key)
		switch req.URL.Path {
		case bulkSeed:
			req.Header.Set(localStoreHeader, localStoreShadowCapability)
		case bulkDelta:
			req.Header.Set(localStoreHeader, b.viewer)
		case bulkPost:
			req.Header.Set("Content-Type", "application/json")
		}
	}
	return b.client.Do(req)
}

// This is a fresh paged list with a confirmed snapshot and no saved SSE cursor.
// The journal's head goes on /changes only. EventSource sends no workspace header.
func (b *bulkBrowser) open(parent context.Context, wg *sync.WaitGroup, hub *realtimeHub) error {
	if b.closeStream != nil {
		b.closeStream()
	}
	ctx, cancel := context.WithCancel(parent)
	b.closeStream = cancel
	path := bulkStream + "?workspace=" + url.QueryEscape(b.key) + "&issues=paged&workspaceId=" + url.QueryEscape(b.workspace)
	response, err := b.request(ctx, path, nil)
	if err != nil {
		return err
	}
	if response.StatusCode != 200 {
		response.Body.Close()
		return fmt.Errorf("stream HTTP %d", response.StatusCode)
	}
	frames := make(chan bulkFrame, 256)
	b.frames = frames
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer response.Body.Close()
		defer close(frames)
		scanner := bufio.NewScanner(response.Body)
		scanner.Buffer(make([]byte, 4096), 4<<20)
		var cursor, name string
		for scanner.Scan() {
			line := scanner.Text()
			if value, ok := strings.CutPrefix(line, "id: "); ok {
				cursor = value
				continue
			}
			if value, ok := strings.CutPrefix(line, "event: "); ok {
				name = value
				continue
			}
			raw, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			frame := bulkFrame{at: time.Now(), cursor: cursor}
			frame.err = json.Unmarshal([]byte(raw), &frame.event)
			if frame.event.Type == "" {
				frame.event.Type = name
			}
			cursor, name = "", ""
			select {
			case frames <- frame:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case frames <- bulkFrame{err: err}:
			case <-ctx.Done():
			}
		}
	}()
	select {
	case frame := <-b.frames:
		if frame.err != nil {
			return frame.err
		}
		if frame.event.Type != "connected" {
			return fmt.Errorf("first frame %q", frame.event.Type)
		}
		// The fixture opens streams serially, one per page.
		hub.mu.Lock()
		b.subscriber = hub.nextID
		hub.mu.Unlock()
		b.greeting = frame.label()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f bulkFrame) label() string {
	return fmt.Sprintf("%s/%s/cursor=%s", f.event.ID, f.event.Type, f.cursor)
}

type bulkResult struct {
	frames                                                  []bulkFrame
	answers                                                 []string
	notifications, resync, changes, starts, seeds, ui, busy int
	invalidations                                           []string
	first, known, ready                                     time.Duration
	terminal, subscribed                                    bool
	err                                                     error
}

// Mirror the browser's bounded Retry-After handling for GET only.
func (b *bulkBrowser) get(ctx context.Context, path string, dst any, r *bulkResult) (http.Header, error) {
	for attempt := 1; ; attempt++ {
		if path == bulkSeed {
			r.starts++
		} else {
			r.changes++
		}
		resp, err := b.request(ctx, path, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			if resp.StatusCode == 503 {
				r.busy++
				seconds, _ := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64)
				if attempt < 5 && seconds > 0 {
					delay := time.Duration(min(seconds, 30) * float64(time.Second) * (.75 + .5*rand.Float64()))
					select {
					case <-time.After(delay):
						continue
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			return nil, fmt.Errorf("GET %s HTTP %d", resp.Request.URL.Path, resp.StatusCode)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, dst); err != nil {
			return nil, err
		}
		return resp.Header, nil
	}
}

func (b *bulkBrowser) seed(ctx context.Context, r *bulkResult, ui bool) error {
	var page struct{ IssueCollectionPaged bool }
	h, err := b.get(ctx, bulkSeed, &page, r)
	if err != nil {
		return err
	}
	var stamp localStoreStamp
	if !page.IssueCollectionPaged || json.Unmarshal([]byte(h.Get(localStoreHeader)), &stamp) != nil ||
		stamp.WorkspaceID != b.workspace || stamp.ViewerID != b.viewer || stamp.Head == "" || stamp.AuthzEpoch == "" {
		return fmt.Errorf("invalid paged baseline")
	}
	if ui {
		r.ui++
	} else {
		r.seeds++
		b.stamp = stamp
	}
	return nil
}

// Use the same canonical decimal ordering as planLocalChanges.
func bulkCursorValid(after string, page syncV2ChangesResponse) bool {
	decimal := func(v string) bool {
		return v != "" && (v == "0" || v[0] != '0') && strings.Trim(v, "0123456789") == ""
	}
	less := func(a, b string) bool {
		return len(a) < len(b) || len(a) == len(b) && a < b
	}
	return decimal(after) && decimal(page.Next) && decimal(page.Head) &&
		!less(page.Next, after) && !less(page.Head, page.Next) &&
		(page.HasMore && page.Next != after || !page.HasMore && page.Next == page.Head)
}

func (b *bulkBrowser) drain(ctx context.Context, r *bulkResult) error {
	for i := 0; i < 100; i++ {
		a := b.stamp
		path := bulkDelta + "?surface=local-store&workspaceId=" + url.QueryEscape(a.WorkspaceID) + "&after=" + url.QueryEscape(a.Head) + "&authzEpoch=" + url.QueryEscape(a.AuthzEpoch) + "&limit=100"
		var page syncV2ChangesResponse
		if _, err := b.get(ctx, path, &page, r); err != nil {
			return err
		}
		r.answers = append(r.answers, fmt.Sprintf("after=%s epoch=%s next=%s head=%s authzEpoch=%s hasMore=%t resyncRequired=%t transactions=%d",
			a.Head, a.AuthzEpoch, page.Next, page.Head, page.AuthzEpoch, page.HasMore, page.ResyncRequired, len(page.Transactions)))
		// A reset can leave next at after even with a newer head.
		reset := page.AuthzEpoch != a.AuthzEpoch || page.ResyncRequired
		if !reset {
			if !bulkCursorValid(a.Head, page) {
				return fmt.Errorf("invalid journal cursor")
			}
			for _, tx := range page.Transactions {
				if len(tx.Invalidations) > 0 {
					reset = true
					r.invalidations = append(r.invalidations, tx.Invalidations...)
				}
			}
		}
		if reset {
			if r.seeds > 0 {
				return fmt.Errorf("baseline changed during seed")
			}
			if err := b.seed(ctx, r, false); err != nil {
				return err
			}
			continue
		}
		b.stamp.Head = page.Next
		if !page.HasMore {
			return nil
		}
	}
	return fmt.Errorf("journal page limit")
}

// Keep consuming through the final batch (or its replacement) even when
// UI or shadow recovery fails. Only the matching IDs establish delivery.
func (b *bulkBrowser) follow(ctx context.Context, s *bulkSample, ids []string, recipient bool) (r bulkResult) {
	old := b.stamp.Head
	var wake <-chan time.Time
	var uiDone bool
	var recovery chan error
	// One recovery at a time. The reader stays live during every GET,
	// including a busy response with Retry-After.
	defer func() {
		if recovery != nil {
			r.err = errors.Join(r.err, <-recovery)
		}
	}()
	for !r.terminal || wake != nil || recovery != nil {
		tick := wake
		if recovery != nil {
			tick = nil
		}
		select {
		case <-ctx.Done():
			r.err = errors.Join(r.err, ctx.Err())
			return
		case err := <-recovery:
			recovery = nil
			r.err = errors.Join(r.err, err)
		case f, ok := <-b.frames:
			if !ok {
				r.err = errors.Join(r.err, fmt.Errorf("stream closed"))
				return
			}
			r.frames = append(r.frames, f)
			if f.err != nil {
				r.err = errors.Join(r.err, f.err)
				continue
			}
			switch f.event.Type {
			case "notification.created":
				r.notifications++
				if !recipient {
					r.err = errors.Join(r.err, fmt.Errorf("unexpected recipient"))
				}
			case "workspace.resync_required", "resync":
				r.resync++
				s.mu.Lock()
				r.terminal = r.terminal || s.batch != "" && f.event.ID == s.batch
				s.mu.Unlock()
			case "issue.batch_updated":
				var payload struct{ IssueIDs []string }
				if err := json.Unmarshal(f.event.Payload, &payload); err != nil {
					r.err = errors.Join(r.err, err)
					continue
				}
				slices.Sort(payload.IssueIDs)
				if !slices.Equal(payload.IssueIDs, ids) {
					r.err = errors.Join(r.err, fmt.Errorf("unexpected batch with %d IDs", len(payload.IssueIDs)))
					continue
				}
				if r.known == 0 {
					r.known = f.at.Sub(s.start)
				}
				r.terminal = true
			default:
				continue
			}
			if r.first == 0 {
				r.first = f.at.Sub(s.start)
			}
			if wake == nil {
				wake = time.After(max(0, 50*time.Millisecond-time.Since(f.at)))
			}
		case <-tick:
			wake = nil
			ui := r.resync > 0 && !uiDone
			uiDone = uiDone || ui
			recovery = make(chan error, 1)
			go func(done chan<- error) {
				var err error
				if ui {
					err = b.seed(ctx, &r, true)
				}
				shadowErr := b.drain(ctx, &r)
				done <- errors.Join(err, shadowErr)
			}(recovery)
		}
	}
	if old == b.stamp.Head {
		r.err = errors.Join(r.err, fmt.Errorf("journal did not advance"))
	} else if r.err == nil {
		r.ready = time.Since(s.start)
	}
	return
}

func (b *bulkBrowser) edit(ctx context.Context, ids []string, update domain.IssueUpdateInput) error {
	raw, err := json.Marshal(domain.BatchIssueUpdateInput{IssueIDs: ids, Update: update})
	if err != nil {
		return err
	}
	resp, err := b.request(ctx, bulkPost, raw)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("batch HTTP %d", resp.StatusCode)
	}
	var rows []domain.Issue
	if err = json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return err
	}
	got := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Version <= 1 ||
			update.AssigneeID != nil && (row.Assignee == nil || row.Assignee.ID != *update.AssigneeID) ||
			update.Priority != nil && row.Priority != *update.Priority {
			return fmt.Errorf("issue did not change")
		}
		got = append(got, row.ID)
	}
	slices.Sort(got)
	if !slices.Equal(got, ids) {
		return fmt.Errorf("wrong batch response")
	}
	return nil
}

func bulkFixture(t *testing.T, ctx context.Context, repo *store.SQLiteStore) (domain.Bootstrap, []domain.User, []string) {
	t.Helper()
	owned := platformDatabaseFixtureScaleTrackResources(t, repo)
	register := func(n int) domain.User {
		return owned.registerUser(t, fmt.Sprintf("Bulk member %d", n), idgen.New("bulk-")+"@example.test", scalePassword)
	}
	owner := register(0)
	key := normalizeWorkspaceKey(idgen.New("bulk-"))
	data, err := repo.CreateWorkspace(store.ContextWithActor(ctx, owner), "Bulk edits", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	owned.workspaces = append(owned.workspaces, key)
	team := data.Teams[0]
	for i := 1; i < 200; i++ {
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		user := register(i)
		invite, err := repo.Invite(ctx, data.Workspace.ID, owner.ID, user.Email, "member", []string{team.ID})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = repo.AcceptInvitation(ctx, invite.Token, user.ID); err != nil {
			t.Fatal(err)
		}
	}
	members, err := repo.ListMembers(ctx, data.Workspace.ID)
	if err != nil || len(members) != 200 {
		t.Fatalf("fixture members=%d err=%v", len(members), err)
	}
	var ids []string
	at := time.Now().UTC().Add(-time.Hour)
	for offset := 0; offset < 20000; offset += 1000 {
		rows := make([]domain.Issue, 1000)
		for j := range rows {
			n := offset + j + 1
			id := fmt.Sprintf("%s-%05d", key, n)
			rows[j] = domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", team.Key, n), Number: n, Title: "Bulk edit sample", Team: team, State: data.States[0], Creator: owner, Version: 1, CreatedAt: at, UpdatedAt: at}
			ids = append(ids, id)
		}
		if err := repo.ImportIssues(ctx, key, rows); err != nil {
			t.Fatal(err)
		}
	}
	page, err := repo.QueryIssueRecords(ctx, store.IssueRecordQuery{Workspace: key, Limit: 1, IncludeTotal: true})
	if err != nil || page.Total != 20000 {
		t.Fatalf("fixture issues=%d err=%v", page.Total, err)
	}
	return data, owned.users, ids
}

func TestBulkEditBrowserMeasurement(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		t.Skip("MySQL and PostgreSQL measurement")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	config.MaxOpenConns = 20
	repo, err := store.OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
		t.Fatal("measurement requires bounded metadata and journal")
	}
	data, users, all := bulkFixture(t, ctx, repo)
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(ctx, coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("bulk"), ConnectTimeout: time.Second, LockTTL: 5 * time.Second, LockWait: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	repo.SetWorkspaceCoordinator(coordinator)
	t.Cleanup(func() { repo.SetWorkspaceCoordinator(nil) })
	svc := &server{store: repo, coordinator: coordinator, coordinationContext: ctx, uploadPath: t.TempDir()}
	handler := newTestHandler(t, svc)
	if err := svc.stopDeliveryScheduler(ctx); err != nil {
		t.Fatal(err)
	}
	var active atomic.Pointer[bulkSample]
	t.Setenv("FLOW_LOADRIG_DIAGNOSE_REALTIME", "1")
	previous := slog.Default()
	slog.SetDefault(slog.New(bulkDiagnostics{slog.NewTextHandler(os.Stderr, nil), &active}))
	defer slog.SetDefault(previous)
	repo.SetRealtimeSink(func(key string, e domain.RealtimeEvent) {
		if s := active.Load(); s != nil && key == data.Workspace.URLKey {
			s.publish(svc, key, e)
		} else {
			svc.publishRealtime(key, e)
		}
	})
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i, err := strconv.Atoi(r.Header.Get(bulkPageHeader))
		if err != nil || i < 0 || i > bulkPages {
			http.Error(w, "missing page", http.StatusBadRequest)
			return
		}
		r.Header.Del(bulkPageHeader)
		path := r.URL.Path
		observed := store.WithSQLStatementArgsObserverForTesting(r.Context(), func(query string, args []any) {
			if s := active.Load(); s != nil {
				s.pages[i].observe(path, query, args)
			}
		})
		handler.ServeHTTP(w, r.WithContext(observed))
	}))
	t.Cleanup(host.Close)
	var readers sync.WaitGroup
	defer func() { cancel(); readers.Wait() }()
	login := func(user domain.User) *bulkBrowser {
		_, session, err := repo.Login(ctx, user.Email, scalePassword)
		if err != nil {
			t.Fatal(err)
		}
		return &bulkBrowser{base: host.URL, key: data.Workspace.URLKey, workspace: data.Workspace.ID, viewer: user.ID,
			client: host.Client(), session: &http.Cookie{Name: sessionCookieName, Value: session}}
	}
	actor := login(users[0])
	actor.page = bulkPages
	var viewers [bulkPages]*bulkBrowser
	var greetings []string
	// Login changes the journal epoch. Finish every login before taking
	// any baseline so the first assignment starts from one authority.
	for i := range viewers {
		viewers[i] = login(users[i+1])
		viewers[i].page = i
	}
	for i, b := range viewers {
		if err := b.seed(ctx, &bulkResult{}, false); err != nil {
			t.Fatal(err)
		}
		var warm bulkResult
		if err := b.drain(ctx, &warm); err != nil {
			t.Fatalf("warm page=%d answers=%v err=%v", i, warm.answers, err)
		}
		if err := b.open(ctx, &readers, svc.realtime); err != nil {
			t.Fatal(err)
		}
		greetings = append(greetings, fmt.Sprintf("%d=%s answers=%v", i, b.greeting, warm.answers))
	}
	t.Logf("ready driver=%s issues=20000 members=200 pages=%d connected=%v", config.Driver, bulkPages, greetings)

	// Interleave the control on disjoint rows, using the same warm streams.
	// Leave room for the existing per-round deadline inside the six minutes.
	unfiltered := &bulkSeries{name: "unfiltered", unfiltered: true}
	assignment := &bulkSeries{name: "assignment"}
	priority := &bulkSeries{name: "priority"}
	deadline := time.Now().Add(6 * time.Minute)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	for round := range 30 {
		if time.Until(deadline) < 45*time.Second {
			break
		}
		cases := []*bulkSeries{assignment, unfiltered, priority}
		if round%2 != 0 {
			cases[0], cases[1] = cases[1], cases[0]
		}
		for kind, series := range cases {
			offset := (round*len(cases) + kind) * 100
			ids := all[offset : offset+100]
			recipient := -1
			value := 2
			update := domain.IssueUpdateInput{Priority: &value}
			if series != priority {
				recipient = round % bulkPages
				update = domain.IssueUpdateInput{AssigneeID: &viewers[recipient].viewer}
			}
			step, stop := context.WithTimeout(ctx, 15*time.Second)
			s := &bulkSample{reasons: map[string]int{}, overflow: map[string]int{}}
			if recipient >= 0 {
				s.recipient = viewers[recipient].viewer
			}
			var results [bulkPages]bulkResult
			var clients sync.WaitGroup
			gate := make(chan struct{})
			for i, b := range viewers {
				clients.Add(1)
				go func() {
					defer clients.Done()
					<-gate
					results[i] = b.follow(step, s, ids, i == recipient)
				}()
			}
			hub := svc.realtime
			key := data.Workspace.URLKey
			hub.mu.Lock()
			// The control changes queue routing alone. The authenticated
			// requests and all delivery checks run unchanged on both arms.
			saved := map[*realtimeSubscriber]string{}
			for i, b := range viewers {
				sub := hub.subscribers[key][b.subscriber]
				if sub == nil || sub.userID != b.viewer {
					t.Errorf("page %d missing its authenticated subscription", i)
				} else if series.unfiltered {
					saved[sub] = sub.userID
					sub.userID = ""
				}
			}
			previousID := ""
			if h := hub.history[key]; len(h) > 0 {
				previousID = h[len(h)-1].ID
			}
			hub.mu.Unlock()
			before := store.ColdMetricsSnapshot()
			locks := store.WriteLockHoldsSnapshot()
			s.start = time.Now()
			active.Store(s)
			close(gate)
			writeErr := actor.edit(step, ids, update)
			post := time.Since(s.start)
			if writeErr != nil {
				stop()
			}
			clients.Wait()
			stop()
			active.Store(nil)
			after := store.ColdMetricsSnapshot()
			delta := func(k string) int64 { return after[k] - before[k] }
			var holds, held int64
			for name, v := range store.WriteLockHoldsSnapshot() {
				if strings.Contains(name, "mutateBoundedIssueBatch") {
					holds += v[0] - locks[name][0]
					held += v[1] - locks[name][1]
				}
			}
			hub.mu.Lock()
			for sub, userID := range saved {
				sub.userID = userID
			}
			history := slices.Clone(hub.history[key])
			subscribers := len(hub.subscribers[key])
			for i, b := range viewers {
				results[i].subscribed = hub.subscribers[key][b.subscriber] != nil
			}
			hub.mu.Unlock()
			if previousID != "" {
				idx := slices.IndexFunc(history, func(e domain.RealtimeEvent) bool { return e.ID == previousID })
				if idx < 0 {
					writeErr = errors.Join(writeErr, fmt.Errorf("round start evicted from history"))
				} else {
					history = history[idx+1:]
				}
			}
			costs := fmt.Sprintf("holds=%d/%s mainWait=%d/%s criticalWait=%d/%s transportPeakBytes=%d subscribers=%d",
				holds, time.Duration(held), delta("dbPoolWaits"), time.Duration(delta("dbPoolWaitNanos")), delta("criticalPoolWaits"), time.Duration(delta("criticalPoolWaitNanos")), hub.budget.peak.Load(), subscribers)
			if series != priority {
				verifyBulkInbox(t, ctx, viewers[recipient], history, results[recipient])
			}
			series.report(t, s, results, history, recipient, post, writeErr, holds, costs)
			for i, r := range results {
				if !r.subscribed || !r.terminal {
					// Do not attribute a late batch from this edit to the next one.
					b := viewers[i]
					if err := b.open(ctx, &readers, hub); err != nil {
						t.Errorf("reopen page %d: %v", i, err)
					} else {
						t.Logf("reopened page=%d %s", i, b.greeting)
					}
				}
			}
		}
	}
	unfiltered.summary(t)
	priority.summary(t)
	assignment.summary(t)
	// summary sorts the samples for nearest-rank percentiles.
	if n := len(assignment.posts); n > 0 {
		median := (n - 1) / 2
		if assignment.posts[median] > unfiltered.posts[median] {
			t.Errorf("assignment POST p50 %s exceeds unfiltered %s", assignment.posts[median], unfiltered.posts[median])
		}
	}
}

// A reload can replace queued signals. Verify the recipient can recover
// those exact notifications through the inbox after the timed requests.
func verifyBulkInbox(t *testing.T, ctx context.Context, b *bulkBrowser, history []domain.RealtimeEvent, r bulkResult) {
	t.Helper()
	want := map[string]bool{}
	for _, e := range history {
		if e.Type == "notification.created" {
			want[e.AggregateID] = true
		}
	}
	if len(want) != 100 {
		t.Errorf("expected 100 distinct notification IDs, got %d", len(want))
	}
	if r.resync == 0 {
		for _, f := range r.frames {
			if f.event.Type == "notification.created" {
				delete(want, f.event.AggregateID)
			}
		}
	} else {
		var page store.NotificationPage
		if _, err := b.get(ctx, "/api/notifications?limit=100", &page, &bulkResult{}); err != nil {
			t.Errorf("read recipient inbox: %v", err)
			return
		}
		for _, item := range page.Notifications {
			if item.RecipientID == b.viewer {
				delete(want, item.ID)
			}
		}
	}
	if len(want) != 0 {
		t.Errorf("recipient missing %d notifications after %d reloads", len(want), r.resync)
	}
}

type bulkSeries struct {
	unfiltered                     bool
	name                           string
	reload, batch, foreign, stream []int
	posts, known                   []time.Duration
	sql                            map[string][3]int // recipient, others, actor
	failed                         int
}

func bulkRanks[T ~int | ~int64](values []T) string {
	if len(values) == 0 {
		return "n/a"
	}
	slices.Sort(values)
	return fmt.Sprintf("%v/%v", values[(len(values)*50-1)/100], values[(len(values)*95-1)/100])
}

func (series *bulkSeries) summary(t *testing.T) {
	t.Helper()
	n := len(series.posts)
	for _, text := range slices.Sorted(maps.Keys(series.sql)) {
		counts := series.sql[text]
		t.Logf("bulk-sql case=%s recipient=%d others=%d actor=%d %s", series.name, counts[0], counts[1], counts[2], text)
	}
	t.Logf("bulk-signals case=%s rounds=%d failedRounds=%d p50/p95 otherReload=%s otherBatch=%s foreignRead=%s streamStatements=%s POST=%s knownIDs=%s knownPages=%d",
		series.name, n, series.failed, bulkRanks(series.reload), bulkRanks(series.batch), bulkRanks(series.foreign), bulkRanks(series.stream), bulkRanks(series.posts), bulkRanks(series.known), len(series.known))
	if n < 10 || series.failed > 0 {
		t.Errorf("inconclusive %s measurement: %d rounds, %d failed", series.name, n, series.failed)
	}
}

func (series *bulkSeries) statements(q *bulkSQL, role int, totals map[string]int) (int, map[string]bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if series.sql == nil {
		series.sql = make(map[string][3]int)
	}
	stream := 0
	for stmt, n := range q.counts {
		totals[stmt.path] += n
		if stmt.path == bulkStream {
			stream += n
		}
		key := stmt.path + " " + strings.Join(strings.Fields(stmt.query), " ")
		counts := series.sql[key]
		counts[role] += n
		series.sql[key] = counts
	}
	return stream, maps.Clone(q.probed)
}

func bulkEventLabels(events []domain.RealtimeEvent) []string {
	labels := make([]string, 0, len(events))
	for _, e := range events {
		labels = append(labels, fmt.Sprintf("%s/%s/%d", e.ID, e.Type, realtimeEventBytes(e)))
	}
	return labels
}

func (series *bulkSeries) report(t *testing.T, s *bulkSample, results [bulkPages]bulkResult, history []domain.RealtimeEvent, recipient int, post time.Duration, writeErr error, holds int64, costs string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	types := map[string]string{}
	for _, e := range s.sink {
		types[e.ID] = e.Type
	}
	// History contains all signals in both arms. Count actual owner probes
	// independently, including unexpected lookups on unrelated streams.
	var signals []domain.RealtimeEvent
	wrongTarget := 0
	for _, e := range history {
		if e.Type == "notification.created" {
			signals = append(signals, e)
			var payload struct{ RecipientID string }
			if json.Unmarshal(e.Payload, &payload) != nil || payload.RecipientID != s.recipient || s.recipient == "" {
				wrongTarget++
			}
		}
	}
	replacements := map[string]int{}
	for _, r := range results {
		for _, f := range r.frames {
			if f.event.Type == "workspace.resync_required" || f.event.Type == "resync" {
				if types[f.event.ID] != "" {
					replacements[f.event.ID]++
				}
			}
		}
	}
	totals := map[string]int{}
	series.statements(&s.pages[bulkPages], 2, totals)
	var otherReload, otherBatch, foreign, failures, seen, drops, ownReload, ownNotices, starts, changes, seeds, ui, busy int
	var last, ready time.Duration
	var detail strings.Builder
	for i, r := range results {
		role := 1
		if i == recipient {
			role = 0
		}
		stream, probed := series.statements(&s.pages[i], role, totals)
		taken := 0
		for _, e := range signals {
			if probed[e.AggregateID] {
				taken++
			}
		}
		var frames []string
		overflowID := ""
		for _, f := range r.frames {
			label := f.label()
			if f.event.Type == "workspace.resync_required" || f.event.Type == "resync" {
				id := f.event.ID
				switch {
				case strings.HasPrefix(id, "resync_"):
					label += ":generated"
				case types[id] == "":
					label += ":unmatched"
				case s.overflow[id] > 0 && s.overflow[id] == replacements[id]:
					label += ":" + types[id] + ":subscriber-overflow"
					overflowID = id
				default:
					label += ":" + types[id] + ":unconfirmed"
				}
			}
			frames = append(frames, label)
		}
		// A missing lookup by itself cannot establish a drop. Keep partial
		// streams and unmatched diagnostics separate from confirmed losses.
		offered := len(signals)
		// With the batch observed and no collapse, every offer to a
		// non-recipient leaves a probe. Count even unexpected offers.
		if !series.unfiltered && i != recipient && r.terminal && overflowID == "" {
			offered = taken
		}
		missing := offered - taken
		dropped := 0
		// Collapse drains a contiguous suffix of the queue through the
		// trigger. The triggering event may be the batch itself.
		if overflowID != "" && r.terminal {
			end := len(signals)
			if overflowID != s.batch {
				end = 1 + slices.IndexFunc(signals, func(e domain.RealtimeEvent) bool { return e.ID == overflowID })
			}
			for end > 0 && !probed[signals[end-1].AggregateID] {
				dropped++
				end--
			}
			drops += dropped
		}
		if i != recipient {
			if r.resync > 0 {
				otherReload++
			}
			if r.known > 0 {
				otherBatch++
			}
			foreign += taken
		} else {
			ownReload, ownNotices = r.resync, r.notifications
		}
		if r.known > 0 {
			seen++
			last = max(last, r.known)
			series.known = append(series.known, r.known)
		}
		ready = max(ready, r.ready)
		starts += r.starts
		changes += r.changes
		seeds += r.seeds
		ui += r.ui
		busy += r.busy
		offeredLabel := strconv.Itoa(offered)
		if !r.subscribed && !r.terminal {
			offeredLabel = "unknown"
		}
		if r.err != nil || !r.terminal || dropped != missing || !r.subscribed || i == recipient && taken != r.notifications {
			failures++
		}
		fmt.Fprintf(&detail, " page=%d offered=%s read=%d dropped=%d batchDropped=%t unknown=%d streamSQL=%d firstHint=%s knownIDs=%s shadow=%s frames=%v answers=%v invalidations=%v err=%q",
			i, offeredLabel, taken, dropped, overflowID != "" && overflowID == s.batch, missing-dropped, stream, r.first, r.known, r.ready, frames, r.answers, r.invalidations, fmt.Sprint(r.err))
	}
	series.reload = append(series.reload, otherReload)
	series.batch = append(series.batch, otherBatch)
	series.foreign = append(series.foreign, foreign)
	series.stream = append(series.stream, totals[bulkStream])
	series.posts = append(series.posts, post)
	expected := 0
	if recipient >= 0 {
		expected = 100
		if series.unfiltered {
			if foreign == 0 {
				t.Errorf("unfiltered round %d did not exercise foreign lookups", len(series.posts))
			}
		} else if otherBatch != bulkPages-1 || otherReload != 0 || foreign != 0 || totals[bulkStream] > 1500 || ownReload > 1 {
			t.Errorf("assignment round %d: other batches=%d reloads=%d foreign=%d stream SQL=%d recipient reloads=%d",
				len(series.posts), otherBatch, otherReload, foreign, totals[bulkStream], ownReload)
		}
	}
	if writeErr != nil || failures != 0 || seen != bulkPages || holds == 0 || s.published == 0 || len(signals) != expected || wrongTarget != 0 ||
		totals[bulkPost] == 0 || totals[bulkStream] == 0 || totals[bulkDelta] == 0 || starts > 0 && totals[bulkSeed] == 0 {
		series.failed++
	}
	t.Logf("bulk-round case=%s round=%d recipient=%d otherReload=%d otherBatch=%d foreignRead=%d streamStatements=%d POST=%s signals=%d wrongTarget=%d dropped=%d recipientReload=%d recipientNotices=%d seen=%d lastIDs=%s lastShadow=%s failedPages=%d roundErr=%q reasons=%v overflow=%v replacements=%v publishAt=%s sinkTime=%s %s sql=%v changes=%d starts=%d seeds=%d ui=%d busy=%d sink=%v history=%v%s",
		series.name, len(series.posts), recipient, otherReload, otherBatch, foreign, totals[bulkStream], post, len(signals), wrongTarget, drops, ownReload, ownNotices, seen, last, ready, failures, fmt.Sprint(writeErr), s.reasons, s.overflow, replacements, s.published, s.sinkTime, costs, totals, changes, starts, seeds, ui, busy, bulkEventLabels(s.sink), bulkEventLabels(history), detail.String())
}
