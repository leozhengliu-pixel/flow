package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"

	metrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

type eventLoopFixture struct {
	platform       scalePlatformFixture
	workspace      string
	writer, reader *store.SQLiteStore
	service        *server
}

// newEventLoopFixture adds loops for project updates before or after the
// serving replica loads the workspace.
func newEventLoopFixture(t *testing.T, behind bool, loops ...string) *eventLoopFixture {
	t.Helper()
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	platform := apiKeyScopeFixture(t, writer)
	workspace := platform.data.Workspace.URLKey
	f := &eventLoopFixture{platform: platform, workspace: workspace, writer: writer}
	if behind {
		f.reader = openScaleServerTestStore(t, config)
		// The serving store has a peer, but receives no install notifications.
		f.reader.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
			return apply()
		}))
	}
	at := time.Now().UTC()
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.loop_added", "", nil, func(data *domain.Bootstrap) error {
		for _, id := range loops {
			data.Loops = append(data.Loops, domain.Loop{ID: id, Name: id, Status: "published", Enabled: true, Level: "workspace",
				OwnerID: data.Viewer.ID, Creator: data.Viewer, Instructions: "Summarize the project.", TriggerType: "project",
				TriggerConfig: map[string]any{"event": "updated"}, CreatedAt: at, UpdatedAt: at, PublishedAt: &at})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !behind {
		f.reader = openScaleServerTestStore(t, config)
	}
	if state, err := f.reader.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current == behind {
		t.Fatalf("replica: current=%t err=%v", state.Current, err)
	}
	f.service = newEventLoopServer(f.reader)
	cleanupTestServer(t, f.service)
	return f
}

func newEventLoopServer(reader *store.SQLiteStore) *server {
	s := &server{store: reader, agent: appconfig.AgentConfig{Enabled: true, Runtime: appconfig.AgentRuntimeWorker,
		WorkerSecret: testWorkerSecret, Protocol: "openai-responses", BaseURL: "http://127.0.0.1:1", Model: "flow-test", MaxOutputTokens: 256}}
	s.loopRunLimits.Store(testLoopLimits())
	return s
}

func (f *eventLoopFixture) updateProject() {
	f.service.dispatchDomainEvent(f.workspace, domain.DomainEvent{ID: idgen.New("evt_"), Type: "project.updated",
		AggregateID: "scope-allowed-project", Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()})
}

func (f *eventLoopFixture) runs(t *testing.T, loop string) int {
	t.Helper()
	runs, err := f.writer.ListLoopRuns(t.Context(), f.workspace, loop, 10)
	if err != nil {
		t.Fatal(err)
	}
	return len(runs)
}

func (f *eventLoopFixture) awaitRun(t *testing.T, loop string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); f.runs(t, loop) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("loop %s never ran", loop)
		}
	}
}

// A loop another server just published runs for an event handled by a server
// whose installed copy does not have it yet.
func TestEventStartsLoopAddedOnAnotherServer(t *testing.T) {
	added := idgen.New("loop-added-")
	f := newEventLoopFixture(t, true, added)
	installed, ok, err := f.reader.BeginLoopRunStartRead(t.Context(), f.workspace, added)
	if err != nil || !ok {
		t.Fatalf("installed workspace found=%t err=%v", ok, err)
	}
	known := len(installed.Data.Loops) != 0
	installed.Close()
	if known || f.runs(t, added) != 0 {
		t.Fatal("expected an uninstalled loop with no runs before dispatch")
	}
	f.updateProject()
	f.awaitRun(t, added)
	runs, err := f.writer.ListLoopRuns(t.Context(), f.workspace, added, 10)
	if err != nil || len(runs) != 1 || runs[0].Trigger != "event" || runs[0].EventType != "project.updated" || runs[0].EntityID != "scope-allowed-project" {
		t.Fatalf("expected one run for the dispatched project update, got %d runs, err=%v", len(runs), err)
	}
}

func TestWaitingLoopStarts(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		name := "resume"
		if shutdown {
			name = "shutdown"
		}
		t.Run(name, func(t *testing.T) {
			ids := []string{idgen.New("loop-a-"), idgen.New("loop-b-"), idgen.New("loop-c-")}
			f := newEventLoopFixture(t, true, ids...)
			// This fixture launches no other background work before a start.
			b := f.service.backgroundWork()
			blocked, resume := make(chan struct{}), make(chan struct{})
			signal := sync.OnceFunc(func() { close(blocked) })
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			b.ctx = store.WithSQLStatementObserver(b.ctx, func(string) {
				signal()
				<-resume
			})
			f.updateProject()
			select {
			case <-blocked:
			case <-time.After(10 * time.Second):
				t.Fatal("no refresh")
			}
			for range 12 {
				f.updateProject()
			}
			b.mu.Lock()
			workers := b.running
			b.mu.Unlock()
			q := &f.service.waitingEvents
			q.mu.Lock()
			waiting := len(q.starts.events)
			q.mu.Unlock()
			if workers != 1 || waiting != len(ids) {
				t.Fatalf("refresh goroutines=%d queued starts including active=%d", workers, waiting)
			}
			if shutdown {
				b.stop()
			}
			release()
			if !shutdown {
				for _, id := range ids {
					f.awaitRun(t, id)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), waitingEventsDrain)
			defer cancel()
			if err := f.service.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}
			for _, id := range ids {
				if got := f.runs(t, id); got != 1 {
					t.Fatalf("%s started %d times", id, got)
				}
			}
		})
	}
	t.Run("full", func(t *testing.T) {
		id := idgen.New("loop-full-")
		f := newEventLoopFixture(t, true, id)
		q := &f.service.waitingEvents
		q.running, q.events = true, make([]*routedEvent, maxWaitingEvents)
		expired, cancel := context.WithCancel(t.Context())
		cancel()
		logs := captureChatLogs(t)
		f.service.startLoopRunAfterRefresh(expired, f.workspace, "ended", id, loopTrigger{Kind: "event", EntityID: "scope-allowed-project"})
		if f.runs(t, id) != 0 || len(logs.records(t, "event routing incomplete")) != 1 {
			t.Fatal("expected a reported start at the end of the routing turn")
		}
		f.updateProject()
		if got := f.runs(t, id); got != 1 {
			t.Fatalf("inline starts=%d", got)
		}
	})
	t.Run("inline start shares shutdown", func(t *testing.T) {
		id := idgen.New("loop-inline-")
		f := newEventLoopFixture(t, false, id)
		s := f.service
		q := &s.waitingEvents
		q.events = make([]*routedEvent, maxWaitingEvents-3)
		q.starts.events = []*routedEvent{{}, {}, {}}
		// Shutdown begins after refresh, while the stamp still needs the lock.
		release := f.reader.HoldWriteLockForTesting()
		defer release()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		started := false
		ctx = store.WithSQLStatementObserver(ctx, func(query string) {
			if strings.HasPrefix(query, "SELECT data FROM issue_records") {
				started = true
				s.backgroundWork().stop()
			}
		})
		logs := captureChatLogs(t)
		s.startLoopRunAfterRefresh(ctx, f.workspace, "inline", id, loopTrigger{Kind: "event", EntityType: "issue", EntityID: "inline-target"})
		release()
		if !started || ctx.Err() != nil || f.runs(t, id) != 0 || len(logs.records(t, "event routing incomplete")) != 1 {
			t.Fatalf("inline start did not end in its share: started=%t err=%v", started, ctx.Err())
		}
	})
	t.Run("joined after failed refresh", func(t *testing.T) {
		id := idgen.New("loop-joined-")
		f := newEventLoopFixture(t, true, id)
		q := &f.service.waitingEvents
		q.starts.running = true
		for range 3 {
			f.updateProject()
		}
		if len(q.starts.events) != 1 {
			t.Fatalf("got %d pending starts", len(q.starts.events))
		}
		first := q.starts.events[0].event.ID
		var seen []string
		f.service.drainEvents(t.Context(), &q.starts, func(ctx context.Context, e *routedEvent, last bool) error {
			seen = append(seen, e.event.ID)
			if e.event.ID == first {
				attempt, cancel := context.WithCancel(ctx)
				cancel()
				ctx = attempt
			}
			return f.service.routeLoopStart(ctx, e, last)
		})
		if len(seen) != 2 || seen[1] == first || f.runs(t, id) != 1 || q.bytes != 0 {
			t.Fatalf("attempted %v, retained %d bytes", seen, q.bytes)
		}
	})
	t.Run("reported", func(t *testing.T) {
		id := idgen.New("loop-paused-")
		f := newEventLoopFixture(t, true, id)
		f.service.waitingEvents.starts.running = true // Hold the worker back.
		f.updateProject()
		editEventLoops(t, f, func(data *domain.Bootstrap) {
			loopByID(data, id).Enabled = false
		})
		logs := captureChatLogs(t)
		f.service.routeWaitingStarts(t.Context())
		lines := logs.records(t, "event routing incomplete")
		if len(lines) != 1 || lines[0]["outcome"] != "dropped" || !strings.Contains(logs.String(), id) || f.runs(t, id) != 0 {
			t.Fatalf("expected one reported start for %s, got %d reports", id, len(lines))
		}
	})
}

func TestWaitingLoopStartBounds(t *testing.T) {
	t.Run("joined capacity", func(t *testing.T) {
		s := &server{}
		q := &s.waitingEvents
		q.running, q.starts.running = true, true
		start := func(id, loop string) *routedEvent {
			e := &routedEvent{workspace: "ws", event: domain.DomainEvent{ID: id}, start: &waitingLoopStart{loopID: loop, queued: time.Now(), trigger: loopTrigger{Kind: "event", EntityID: "entity"}}}
			if !s.waitForRoom(e) {
				t.Fatal("start did not fit")
			}
			return e
		}
		first := start("first", "loop")
		for i := range maxWaitingEvents {
			match := start(strings.Repeat("x", i+1), "loop")
			if len(q.starts.events) != 1 || q.joined != 1 || q.bytes != first.size()+match.size() {
				t.Fatalf("match %d: %d joined, %d bytes", i, q.joined, q.bytes)
			}
		}
		start("other", "other-loop")
		for range maxWaitingEvents - 3 {
			if !s.waitForRoom(&routedEvent{}) {
				t.Fatal("no room for unrelated event")
			}
		}
		if s.waitForRoom(&routedEvent{}) {
			t.Fatal("exceeded shared capacity")
		}
		start("latest", "loop")
		var seen []string
		s.drainEvents(t.Context(), &q.starts, func(_ context.Context, e *routedEvent, _ bool) error {
			seen = append(seen, e.event.ID)
			if e == first {
				e.failed = context.DeadlineExceeded
			}
			return nil
		})
		if !slices.Equal(seen, []string{"first", "other", "latest"}) || q.bytes != 0 || q.joined != 0 {
			t.Fatalf("starts %v, %d joined, %d bytes", seen, q.joined, q.bytes)
		}
	})
	t.Run("one large event", func(t *testing.T) {
		s := &server{}
		q := &s.waitingEvents
		q.running, q.starts.running = true, true
		large := &routedEvent{event: domain.DomainEvent{Snapshot: make(json.RawMessage, maxWaitingEventBytes+1)}}
		if !s.waitForRoom(large) || s.waitForRoom(&routedEvent{}) || s.waitForRoom(&routedEvent{start: &waitingLoopStart{}}) {
			t.Fatal("a single oversized event must wait alone")
		}
	})

	s := &server{}
	q := &s.waitingEvents
	q.running, q.starts.running = true, true
	now := time.Now()
	start := func(kind string, at time.Time) bool {
		return s.waitForRoom(&routedEvent{workspace: "ws", event: domain.DomainEvent{ID: "same-event"}, start: &waitingLoopStart{
			loopID: "loop", trigger: loopTrigger{Kind: kind, EntityID: "entity"}, queued: at,
		}})
	}
	if !start("event", now) || !start("event", now.Add(time.Second)) ||
		!start("event", now.Add(loopRetriggerCooldown)) || !start("manual", now) || len(q.starts.events) != 3 {
		t.Fatalf("queued %d starts", len(q.starts.events))
	}
	if q.bytes == 0 || s.waitForRoom(&routedEvent{event: domain.DomainEvent{Payload: make(json.RawMessage, maxWaitingEventBytes)}}) {
		t.Fatal("starts and events did not share the byte limit")
	}
	for range maxWaitingEvents - 3 {
		if !s.waitForRoom(&routedEvent{}) {
			t.Fatal("event refused before shared limit")
		}
	}
	if s.waitForRoom(&routedEvent{}) || start("manual", now) {
		t.Fatal("exceeded shared entry limit")
	}
}

func TestEventPassesWaitingLoopStarts(t *testing.T) {
	for _, mode := range []string{"route", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			ids := []string{idgen.New("loop-a-"), idgen.New("loop-b-"), idgen.New("loop-c-")}
			f := newEventLoopFixture(t, true, ids...)
			comments := &discussionLagFixture{workspace: f.workspace, writer: f.writer, reader: f.reader, actor: f.platform.data.Viewer}
			hook := comments.addWebhook(t)
			event := comments.commentEvent("queued-comment")
			start, routing := make(chan struct{}), make(chan struct{})
			resume, deliver := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			send := sync.OnceFunc(func() { close(deliver) })
			defer release()
			defer send()
			b := f.service.backgroundWork()
			var probes atomic.Int32
			b.ctx = store.WithSQLStatementObserver(b.ctx, func(string) {
				switch probes.Add(1) {
				case 1:
					close(start)
					<-resume
				case 2:
					close(routing)
					<-deliver
				}
			})
			f.updateProject()
			select {
			case <-start:
			case <-time.After(5 * time.Second):
				t.Fatal("refresh did not start")
			}
			if !f.service.waitForRoom(&routedEvent{workspace: f.workspace, event: event}) {
				t.Fatal("event did not queue")
			}
			select {
			case <-routing:
			case <-time.After(2 * time.Second):
				t.Fatal("event waited for loop refresh")
			}
			if mode == "shutdown" {
				b.stop()
			}
			send()
			if mode == "route" {
				comments.awaitQueued(t, hook, event.ID)
			}
			release()
			ctx, cancel := context.WithTimeout(t.Context(), waitingEventsDrain)
			defer cancel()
			if err := f.service.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}
			if !comments.queued(t, hook, event.ID) {
				t.Fatal("missing webhook")
			}
			for _, id := range ids {
				if got := f.runs(t, id); got != 1 {
					t.Fatalf("%s started %d times", id, got)
				}
			}
		})
	}
}

// The budget fills up between two loops of one event. The second starts when
// there is room, and the first does not start again.
func TestRefusedEventStartsNoLoopTwice(t *testing.T) {
	first, second := idgen.New("loop-first-"), idgen.New("loop-second-")
	f := newEventLoopFixture(t, false, first, second)
	var release func()
	f.reader.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		if event.Type == "loop.run_started" && release == nil {
			var err error
			if release, err = f.reader.HoldMetadataReadWorkForTesting(f.reader.MetadataWorkReadRoomForTesting()); err != nil {
				t.Error(err)
			}
		}
	})
	f.updateProject()
	if release == nil {
		t.Fatal("no loop started")
	}
	started, waiting := f.runs(t, first), f.runs(t, second)
	release()
	if started != 1 || waiting != 0 {
		t.Fatalf("with the budget held: first=%d second=%d", started, waiting)
	}
	f.awaitRun(t, second)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := f.service.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if started, waiting = f.runs(t, first), f.runs(t, second); started != 1 || waiting != 1 {
		t.Fatalf("first=%d second=%d", started, waiting)
	}
}

// The budget fills up after some webhooks have the event. The step runs again
// from its start, and every webhook still gets the event once.
func TestRefusedEventReachesNoWebhookTwice(t *testing.T) {
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{}) // The test sends the deliveries.
	t.Cleanup(func() { webhookDeliverySlots = slots })
	f := newDiscussionLagFixture(t)
	delivery := &server{store: f.reader, authDisabled: true}
	cleanupTestServer(t, delivery)
	receivers, hooks := []*webhookReceiver{}, []domain.Webhook{}
	for _, version := range []int{1, 1, 2} {
		subscribed := map[int]string{1: "projects", 2: "milestones"}[version]
		receiver := newWebhookReceiver(t, http.StatusOK)
		hook := domain.Webhook{ID: idgen.New("webhook-once-"), URL: receiver.server.URL, Enabled: true, PayloadVersion: version,
			ResourceTypes: []string{subscribed}, TeamRestriction: "selected", TeamIDs: []string{"scope-public"}}
		if err := f.writer.SetWebhookSigningSecret(t.Context(), store.WebhookSecretRef(hook.ID), f.workspace, "once signing key"); err != nil {
			t.Fatal(err)
		}
		receivers, hooks = append(receivers, receiver), append(hooks, hook)
	}
	if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "test.webhook_added", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, hooks...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Version 1 webhooks get the reorder itself; version 2 webhooks get the
	// moved milestone, which needs one more read.
	routed := &routedEvent{workspace: f.workspace, event: domain.DomainEvent{ID: idgen.New("evt_"), Type: "project.milestones_reordered",
		AggregateID: "scope-allowed-project", ActorID: f.actor.ID, CreatedAt: time.Now().UTC(), Payload: json.RawMessage(`{"teamId":"scope-public"}`),
		PreviousValues: json.RawMessage(`{"milestones":[{"id":"other"},{"id":"moved"}]}`),
		Snapshot:       json.RawMessage(`{"entity":{"id":"scope-allowed-project","teamIds":["scope-public"],"milestones":[{"id":"moved","name":"Moved"}]}}`)}}
	inserts := 0
	var release func()
	observed := store.WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.Contains(query, "INSERT INTO webhook_deliveries") {
			if inserts++; inserts == 1 {
				release = f.holdWorkRoom(t)
			}
		}
	})
	attempt, _ := f.reader.WithMetadataReadDemand(observed)
	if err := delivery.routeEvent(attempt, routed, false); !store.MetadataWorkContended(err) || routed.step != 1 || inserts != 2 {
		t.Fatalf("err=%v step=%d inserts=%d", err, routed.step, inserts)
	}
	release()
	if err := delivery.routeEvent(observed, routed, false); err != nil || inserts != 5 {
		t.Fatalf("second attempt: err=%v inserts=%d", err, inserts)
	}
	for i, hook := range hooks {
		page, err := f.writer.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: f.workspace, WebhookID: hook.ID, Limit: 10})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("webhook %d has %d deliveries: %v", i, len(page.Items), err)
		}
		for range 2 {
			delivery.runWebhookDelivery(t.Context(), page.Items[0].ID, time.Now().UTC())
		}
		receivers[i].mu.Lock()
		if count := len(receivers[i].received); count != 1 {
			t.Errorf("webhook %d got the event %d times", i, count)
		}
		receivers[i].mu.Unlock()
	}
}

// addWebhook adds a webhook the replica's installed copy does not have.
func (f *discussionLagFixture) addWebhook(t *testing.T) string {
	t.Helper()
	id := idgen.New("webhook-added-")
	if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "test.webhook_added", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: id, URL: "http://127.0.0.1:1/" + id, Enabled: true,
			ResourceTypes: []string{"comments"}, TeamRestriction: "selected", TeamIDs: []string{"scope-public"}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.checkBehind(t)
	return id
}

func (f *discussionLagFixture) holdWorkRoom(t *testing.T) func() {
	t.Helper()
	release, err := f.reader.HoldMetadataReadWorkForTesting(f.reader.MetadataWorkReadRoomForTesting())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return release
}

func (f *discussionLagFixture) queued(t *testing.T, webhook, event string) bool {
	t.Helper()
	delivery, err := f.writer.WebhookDelivery(t.Context(), f.workspace, webhookDeliveryID(webhook, event))
	return err == nil && delivery.EventID == event
}

func (f *discussionLagFixture) awaitQueued(t *testing.T, webhook, event string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !f.queued(t, webhook, event); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("webhook %s never got event %s", webhook, event)
		}
	}
}

func (f *discussionLagFixture) commentEvent(issue string) domain.DomainEvent {
	return domain.DomainEvent{ID: idgen.New("evt_"), Type: "comment.created", AggregateID: issue, ActorID: f.actor.ID,
		Payload: json.RawMessage(`{"body":"Hello","teamId":"scope-public"}`), CreatedAt: time.Now().UTC()}
}

func TestCommentReceiverDeliveryAttempts(t *testing.T) {
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{}) // Inspect the queue before any sends.
	t.Cleanup(func() { webhookDeliverySlots = slots })
	t.Run("empty", func(t *testing.T) { standaloneCommentDelivery(t, false) })
	t.Run("existing", func(t *testing.T) { standaloneCommentDelivery(t, true) })
	t.Run("coordinated", coordinatedCommentDelivery)
}

func standaloneCommentDelivery(t *testing.T, existing bool) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		config.MaxOpenConns = 1
		t.Setenv("FLOW_SQLITE_SNAPSHOT_CONNS", "2")
	}
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	// Open before workspace creation so the reader has no local commit
	// history that could independently let ordinary routing skip SQL.
	f := &eventLoopFixture{writer: openScaleServerTestStore(t, config), reader: openScaleServerTestStore(t, config)}
	f.platform = apiKeyScopeFixture(t, f.writer)
	f.workspace = f.platform.data.Workspace.URLKey
	issue := authRequest[domain.Issue](t, f.platform.admin, http.MethodPost, f.platform.host.URL+"/api/issue-records",
		map[string]string{"title": "Discussed issue", "teamId": "scope-public"}, f.workspace, http.StatusCreated)
	hook, loop := idgen.New("webhook-comment-"), idgen.New("loop-comment-")
	var posts <-chan map[string]string
	if existing {
		posts = addCommentReceivers(t, f, issue.Team.ID, hook, loop)
	}
	if err := f.reader.ReloadWorkspaceFromSQLForTesting(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	f.service = newEventLoopServer(f.reader)
	request := discussionLagFixture{scalePlatformFixture: f.platform, workspace: f.workspace, member: f.platform.admin,
		writer: f.writer, reader: f.reader, handler: newTestHandler(t, f.service)}
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.reader.SetSaveCatchUpSink(nil, nil)
	var events []domain.DomainEvent
	f.reader.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		if event.Type == "comment.created" {
			events = append(events, event)
		}
	})
	// Advance the metadata revision after the comment has read its journal
	// snapshot, while it is still reading the issue on a WAL reader.
	var prepared, edited atomic.Bool
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "workspace_record_journal_heads") && strings.Contains(q, "json_group_array") {
			prepared.Store(true)
		} else if prepared.Load() && strings.HasPrefix(q, "SELECT COUNT(*)") && strings.Contains(q, "FROM issue_records") && edited.CompareAndSwap(false, true) {
			authRequest[domain.Project](t, f.platform.admin, http.MethodPatch, f.platform.host.URL+"/api/projects/scope-allowed-project",
				map[string]string{"summary": "Unrelated edit"}, f.workspace, http.StatusOK)
		}
	})
	w := request.send(ctx, http.MethodPost, "/api/issue-records/"+issue.ID+"/comments", `{"body":"Comment"}`)
	if w.Code != http.StatusCreated || len(events) != 1 || events[0].AggregateID != issue.ID {
		t.Fatalf("status=%d comment events=%d", w.Code, len(events))
	}
	event := events[0]
	if config.Driver == "sqlite" {
		proof := event.CommentRange
		state, err := f.reader.WorkspacePeerState(t.Context(), f.workspace)
		if err != nil || !edited.Load() || proof == nil || proof.EventID != event.ID || proof.WorkspaceID != state.WorkspaceID ||
			proof.From != state.InstalledRevision || proof.Through != state.MetadataRevision || proof.From >= proof.Through {
			t.Fatalf("comment range=%+v installed=%d committed=%d err=%v", proof, state.InstalledRevision, state.MetadataRevision, err)
		}
	} else if event.CommentRange != nil {
		t.Fatal("unexpected comment range outside SQLite")
	}
	route := func(event domain.DomainEvent) int64 {
		t.Helper()
		var statements atomic.Int64
		ctx := store.WithSQLStatementObserver(t.Context(), func(string) { statements.Add(1) })
		e := &routedEvent{workspace: f.workspace, event: event}
		if err := f.service.routeEvent(ctx, e, false); err != nil || e.failed != nil || e.copied != nil || e.step != 4 {
			t.Fatalf("step=%d route=%v failed=%v copied=%v", e.step, err, e.failed, e.copied)
		}
		return statements.Load()
	}
	statements := route(event)
	if !existing && config.Driver == "sqlite" {
		ordinary := event
		ordinary.CommentRange = nil
		withoutRange := route(ordinary)
		f.reader.SetWorkspaceCoordinator(&request.lock)
		coordinated := route(event)
		if statements != 0 || withoutRange == 0 || coordinated == 0 {
			t.Fatalf("routing statements with range=%d without range=%d coordinated=%d", statements, withoutRange, coordinated)
		}
		return
	}
	if statements == 0 {
		t.Fatal("expected ordinary receiver SQL")
	}
	if !existing {
		return
	}
	if !request.queued(t, hook, event.ID) {
		t.Fatal("missing comment webhook delivery")
	}
	select {
	case post := <-posts:
		if post["channel"] != "C-comments" || post["text"] != "New comment on "+slackIssueLink(f.workspace, issue) {
			t.Fatal("unexpected team notification")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("missing team notification")
	}
	f.awaitRun(t, loop)
	runs, err := f.writer.ListLoopRuns(t.Context(), f.workspace, loop, 2)
	if err != nil || len(runs) != 1 || runs[0].EventType != event.Type || runs[0].EntityID != issue.ID || runs[0].Trigger != "event" {
		t.Fatalf("comment loop runs=%d err=%v", len(runs), err)
	}
}

func addCommentReceivers(t *testing.T, f *eventLoopFixture, team, hook, loop string) <-chan map[string]string {
	t.Helper()
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	posts := make(chan map[string]string, 1)
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		select {
		case posts <- body:
		default:
			t.Error("extra team notification")
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(chat.Close)
	t.Setenv("FLOW_SLACK_API_URL", chat.URL)
	connection := idgen.New("connection-")
	if err := f.writer.PutIntegrationOAuthTokens(t.Context(), f.workspace, connection, store.IntegrationOAuthTokens{AccessToken: "test"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.writer.DeleteIntegrationOAuthTokens(context.Background(), f.workspace, connection) })
	editEventLoops(t, f, func(data *domain.Bootstrap) {
		at := time.Now().UTC()
		data.Loops = append(data.Loops, domain.Loop{ID: loop, Name: loop, Status: "published", Enabled: true, Level: "workspace",
			OwnerID: data.Viewer.ID, Creator: data.Viewer, Instructions: "Summarize the issue.", TriggerType: "issue",
			TriggerConfig: map[string]any{"event": "comment"}, CreatedAt: at, UpdatedAt: at, PublishedAt: &at})
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: hook, URL: "http://127.0.0.1:1/" + hook, Enabled: true, ResourceTypes: []string{"comments"}})
		data.IntegrationConnections = []domain.IntegrationConnection{{ID: connection, Provider: "slack", Status: "connected", OAuthAuthorized: true}}
		settings := data.TeamSettings[team]
		settings.SlackChannelID, settings.SlackNotifications = "C-comments", map[string]bool{slackTeamCommentCreated: true}
		data.TeamSettings[team] = settings
	})
	return posts
}

func coordinatedCommentDelivery(t *testing.T) {
	f := newDiscussionLagFixture(t)
	f.reader.SetSaveCatchUpSink(nil, nil)
	hook := f.addWebhook(t)
	var late string
	var events []domain.DomainEvent
	f.reader.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		if event.Type == "comment.created" {
			events = append(events, event)
		}
	})
	for i, attempt := range []string{"first", "retry", "last"} {
		w := f.send(t.Context(), http.MethodPost, "/api/issue-records/"+f.issue+"/comments", `{"body":"`+attempt+`"}`)
		if w.Code != http.StatusCreated || len(events) != i+1 {
			t.Fatalf("%s: status=%d events=%d", attempt, w.Code, len(events))
		}
		f.checkBehind(t)
		e := &routedEvent{workspace: f.workspace, event: events[i]}
		if e.event.CommentRange != nil {
			t.Fatal("coordinated comment supplied a standalone receiver range")
		}
		if attempt != "first" {
			release := f.holdWorkRoom(t)
			ctx, _ := f.reader.WithMetadataReadDemand(t.Context())
			err := f.peer.routeEvent(ctx, e, false)
			release()
			if !store.MetadataWorkContended(err) || e.step != 1 || f.queued(t, hook, e.event.ID) {
				t.Fatalf("%s: expected a busy webhook step, step=%d err=%v", attempt, e.step, err)
			}
			if attempt == "retry" {
				late = f.addWebhook(t)
			}
		}
		if err := f.peer.routeEvent(t.Context(), e, attempt == "last"); err != nil || e.failed != nil || e.copied != nil {
			t.Fatalf("%s: route=%v failed=%v copied=%v", attempt, err, e.failed, e.copied)
		}
		if !f.queued(t, hook, e.event.ID) {
			t.Fatalf("%s: missing comment delivery", attempt)
		}
		f.checkBehind(t)
	}
	page, err := f.writer.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: f.workspace, WebhookID: hook})
	if err != nil || len(page.Items) != len(events) {
		t.Fatalf("deliveries=%d comments=%d err=%v", len(page.Items), len(events), err)
	}
	// The late webhook may first appear on the retry. It must receive
	// the next comment exactly once, even on the last attempt.
	page, err = f.writer.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: f.workspace, WebhookID: late})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, delivery := range page.Items {
		counts[delivery.EventID]++
	}
	if counts[events[0].ID] != 0 || counts[events[1].ID] > 1 || counts[events[2].ID] != 1 {
		t.Fatalf("late webhook deliveries by event: %v", counts)
	}
}

// A full work budget delays only the receivers: the comment is answered and
// other viewers see it at once, and a webhook the installed copy does not have
// gets the event when there is room.
func TestCommentDoesNotWaitForEventReceivers(t *testing.T) {
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{}) // Inspect the queue before delivery health can refresh the replica.
	t.Cleanup(func() { webhookDeliverySlots = slots })
	f := newDiscussionLagFixture(t)
	webhook := f.addWebhook(t)
	stream, stop := f.peer.realtime.subscribe(f.workspace)
	defer stop()
	var event domain.DomainEvent
	var release func()
	f.reader.SetWebhookSink(func(workspace string, committed domain.DomainEvent) {
		if committed.Type == "comment.created" {
			event, release = committed, f.holdWorkRoom(t)
		}
		f.peer.dispatchDomainEvent(workspace, committed)
	})
	started := time.Now()
	w := f.send(t.Context(), http.MethodPost, "/api/issue-records/"+f.issue+"/comments", `{"body":"Answered at once"}`)
	if waited := time.Since(started); w.Code != http.StatusCreated || release == nil || waited >= store.MetadataReadWait() {
		t.Fatalf("status=%d after %v body=%s", w.Code, waited, w.Body)
	}
	if !slices.ContainsFunc(drainRealtime(stream), func(live domain.RealtimeEvent) bool { return live.ID == event.ID }) {
		t.Fatal("the realtime event waits for the receivers")
	}
	if f.queued(t, webhook, event.ID) {
		t.Fatal("the budget was not held")
	}
	release()
	f.awaitQueued(t, webhook, event.ID)
	f.checkBehind(t)
}

// While an event waits, later events of its entity stay behind it, others
// pass, and the number and size of waiting events are bounded.
func TestWaitingEventsKeepEntityOrderAndBounds(t *testing.T) {
	f := newDiscussionLagFixture(t)
	webhook := f.addWebhook(t)
	q := &f.peer.waitingEvents
	q.running = true // Hold the worker back.
	first, second, other := f.commentEvent(f.issue), f.commentEvent(f.issue), f.commentEvent("another-issue")
	release := f.holdWorkRoom(t)
	f.peer.dispatchDomainEvent(f.workspace, first)
	release()
	f.peer.dispatchDomainEvent(f.workspace, second)
	f.peer.dispatchDomainEvent(f.workspace, other)
	if len(q.events) != 2 || q.events[0].event.ID != first.ID || q.events[1].event.ID != second.ID || f.queued(t, webhook, second.ID) {
		t.Fatalf("%d events wait", len(q.events))
	}
	if !f.queued(t, webhook, other.ID) {
		t.Fatal("an event of another entity waited")
	}
	large := f.commentEvent(f.issue)
	large.Payload = make(json.RawMessage, maxWaitingEventBytes)
	if f.peer.waitForRoom(&routedEvent{workspace: f.workspace, event: large}) {
		t.Fatal("the waiting events exceed their size limit")
	}
	for len(q.events) < maxWaitingEvents {
		if !f.peer.waitForRoom(&routedEvent{workspace: f.workspace, event: domain.DomainEvent{AggregateID: f.issue}}) {
			t.Fatalf("refused with %d events waiting", len(q.events))
		}
	}
	// The queue is full: this one is routed at once instead of being kept.
	beyond := f.commentEvent(f.issue)
	f.peer.dispatchDomainEvent(f.workspace, beyond)
	if len(q.events) != maxWaitingEvents || !f.queued(t, webhook, beyond.ID) {
		t.Fatalf("%d events wait", len(q.events))
	}
	f.peer.routeWaitingEvents(t.Context())
	if !f.queued(t, webhook, first.ID) || !f.queued(t, webhook, second.ID) {
		t.Fatal("a waiting event was lost")
	}
	if len(q.events) != 0 || q.bytes != 0 || len(q.entities) != 0 || q.running {
		t.Fatalf("left behind: %d events, %d bytes, %d entities", len(q.events), q.bytes, len(q.entities))
	}
}

// A shutdown gives a waiting event time to find room.
func TestShutdownRoutesWaitingEvents(t *testing.T) {
	f := newDiscussionLagFixture(t)
	webhook, event := f.addWebhook(t), f.commentEvent(f.issue)
	release := f.holdWorkRoom(t)
	f.peer.dispatchDomainEvent(f.workspace, event)
	time.AfterFunc(200*time.Millisecond, release)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := f.peer.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.queued(t, webhook, event.ID) {
		t.Fatal("the shutdown lost the event")
	}
}

// An event a receiver may have missed leaves one log line without its content,
// and counts.
func TestIncompleteEventRoutingIsReported(t *testing.T) {
	f := newDiscussionLagFixture(t)
	f.addWebhook(t)
	counts := make(chan map[string]int64, 64)
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		batch, found := &metrics.ExportMetricsServiceRequest{}, map[string]int64{}
		if proto.Unmarshal(raw, batch) != nil {
			return
		}
		for _, resource := range batch.ResourceMetrics {
			for _, scope := range resource.ScopeMetrics {
				for _, metric := range scope.Metrics {
					if metric.Name != "flow.events.routing.incomplete" {
						continue
					}
					for _, point := range metric.GetSum().GetDataPoints() {
						for _, attribute := range point.Attributes {
							found[attribute.Value.GetStringValue()] += point.GetAsInt()
						}
					}
				}
			}
		}
		select {
		case counts <- found:
		default:
		}
	}))
	t.Cleanup(collector.Close)
	recorder, err := telemetry.New(telemetry.Options{Enabled: true, Interval: 20 * time.Millisecond, Targets: [3]telemetry.Target{{URL: collector.URL + "/v1/metrics"}}})
	if err != nil {
		t.Fatal(err)
	}
	f.peer.telemetry = recorder
	recorder.Start()
	t.Cleanup(func() { recorder.Close(context.Background()) })
	logs := captureChatLogs(t)
	q := &f.peer.waitingEvents
	q.running, q.events = true, make([]*routedEvent, maxWaitingEvents) // Full, without a worker.
	reported := func(event domain.DomainEvent) (lines []map[string]any) {
		for line := range strings.Lines(logs.String()) {
			var entry map[string]any
			if strings.Contains(line, event.ID) && json.Unmarshal([]byte(line), &entry) == nil {
				lines = append(lines, entry)
			}
		}
		return lines
	}
	for _, test := range []struct {
		outcome string
		room    int
	}{{"dropped", 0}, {"dropped", 1 << 20}} {
		release, err := f.reader.HoldMetadataReadWorkForTesting(f.reader.MetadataWorkReadRoomForTesting() - test.room)
		if err != nil {
			t.Fatal(err)
		}
		event := f.commentEvent(f.issue)
		event.Payload = json.RawMessage(`{"body":"Private words","teamId":"scope-public"}`)
		f.peer.dispatchDomainEvent(f.workspace, event)
		release()
		lines := reported(event)
		if len(lines) != 1 || lines[0]["msg"] != "event routing incomplete" || lines[0]["outcome"] != test.outcome ||
			lines[0]["workspace"] != f.workspace || lines[0]["type"] != event.Type || lines[0]["event"] != event.ID {
			t.Fatalf("%s: %v", test.outcome, lines)
		}
	}
	// An actor lookup can still use the installed copy after receiver selection.
	actor := f.commentEvent(f.issue)
	f.peer.reportEventRouting(&routedEvent{workspace: f.workspace, event: actor, copied: store.ErrMetadataWorkBudget})
	if lines := reported(actor); len(lines) != 1 || lines[0]["outcome"] != "installed_copy" {
		t.Fatalf("actor lookup: %v", lines)
	}
	complete := f.commentEvent(f.issue)
	f.peer.dispatchDomainEvent(f.workspace, complete)
	if lines := reported(complete); len(lines) != 0 {
		t.Fatalf("a complete event was reported: %v", lines)
	}
	if strings.Contains(logs.String(), "Private words") {
		t.Fatal("the log holds event content")
	}
	total := map[string]int64{}
	for deadline := time.After(10 * time.Second); total["dropped"] < 2 || total["installed_copy"] == 0; {
		select {
		case found := <-counts:
			for outcome, count := range found {
				total[outcome] = max(total[outcome], count)
			}
		case <-deadline:
			t.Fatalf("counted %v", total)
		}
	}
	if total["dropped"] != 2 || total["installed_copy"] != 1 {
		t.Fatalf("counted %v", total)
	}
}

func TestDocumentWebhookOnReplicaBehind(t *testing.T) {
	f := newDiscussionLagFixture(t)
	d := newDocumentSaves(t, f.admin, f.host, f.workspace, "scope-public")
	f.reader.SetSaveCatchUpSink(nil, nil)
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = slots })
	hook := domain.Webhook{ID: idgen.New("webhook-"), URL: "https://example.test", Enabled: true,
		ResourceTypes: []string{"documents"}, TeamRestriction: "selected", TeamIDs: []string{"scope-public"}}
	change := func(hooks ...domain.Webhook) {
		t.Helper()
		if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "test.webhooks", "", nil, func(data *domain.Bootstrap) error {
			data.Webhooks = hooks
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		f.checkBehind(t)
	}
	var event string
	f.reader.SetWebhookSink(func(ws string, e domain.DomainEvent) {
		if e.Type == "document.updated" {
			event = e.ID
		}
		f.peer.dispatchDomainEvent(ws, e)
	})
	var seq int64
	save := func(title string, want bool) {
		t.Helper()
		event = ""
		w := f.send(t.Context(), http.MethodPatch, d.path, `{"title":"`+title+`"}`)
		if w.Code != http.StatusOK || event == "" {
			t.Fatalf("%s status=%d event=%q", title, w.Code, event)
		}
		next := f.reader.DomainEventSeq(t.Context(), event)
		if next <= seq || f.queued(t, hook.ID, event) != want {
			t.Fatalf("%s sequence %d after %d, want queued=%t", title, next, seq, want)
		}
		seq = next
		f.checkBehind(t)
	}
	save("Empty", false)
	change(hook)
	save("First", true)
	save("Second", true)
	hook.Enabled = false
	change(hook)
	save("Disabled", false)
	change()
	save("Removed", false)
}

func TestQueuedEventWorkWait(t *testing.T) {
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{}) // Keep the first delivery from freeing room during the second receiver read.
	t.Cleanup(func() { webhookDeliverySlots = slots })
	f := newDiscussionLagFixture(t)
	hook := f.addWebhook(t)
	q := &f.peer.waitingEvents
	q.running = true
	release := f.holdWorkRoom(t)
	events := []domain.DomainEvent{f.commentEvent(f.issue), f.commentEvent(f.issue), f.commentEvent(f.issue)}
	for _, event := range events {
		f.peer.dispatchDomainEvent(f.workspace, event)
	}
	if len(q.events) != len(events) {
		t.Fatalf("queued %d events", len(q.events))
	}
	// The head waits longer than a read window. The next event meets
	// fresh contention during its own receiver read.
	var unblockSecond func()
	blocked := false
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		if blocked || !strings.HasPrefix(query, "SELECT workspace_id,(SELECT COALESCE(SUM(revision)") {
			return
		}
		q.mu.Lock()
		second := len(q.events) == 2
		q.mu.Unlock()
		if second {
			blocked = true
			if !f.queued(t, hook, events[0].ID) || f.queued(t, hook, events[2].ID) {
				t.Error("events routed out of order")
			}
			unblockSecond = f.holdWorkRoom(t)
		}
	})
	failed := false
	f.peer.drainEvents(ctx, &q.eventQueue, func(ctx context.Context, e *routedEvent, last bool) error {
		if e.event.ID == events[0].ID && e.demand != nil && !failed {
			attempt, cancel := context.WithCancel(ctx)
			defer cancel()
			ctx = store.WithSQLStatementObserver(attempt, func(query string) {
				if strings.HasPrefix(query, "SELECT workspace_id,(SELECT COALESCE(SUM(revision)") {
					failed = true
					cancel()
				}
			})
		}
		err := f.peer.routeEvent(ctx, e, last)
		if release != nil {
			if e.event.ID != events[0].ID || !store.MetadataWorkContended(err) {
				t.Fatalf("first event did not wait for room: %v", err)
			}
			// Only the wait for room uses the short window. The initial
			// receiver SQL and subsequent retries use their normal deadlines.
			restore := sync.OnceFunc(store.SetMetadataWorkRetryWaitForTesting(80 * time.Millisecond))
			t.Cleanup(restore)
			unblockFirst := release
			release = nil
			time.AfterFunc(200*time.Millisecond, func() {
				restore()
				unblockFirst()
			})
		}
		if unblockSecond != nil {
			unblockSecond()
			unblockSecond = nil
			if !store.MetadataWorkContended(err) {
				t.Fatalf("second event did not wait for room: %v", err)
			}
		}
		return err
	})
	if !failed {
		t.Fatal("first event did not encounter a receiver failure after waiting for room")
	}
	if !blocked {
		t.Fatal("second event missed contention")
	}
	for _, event := range events {
		if !f.queued(t, hook, event.ID) {
			t.Fatalf("missing delivery for %s", event.ID)
		}
	}
}

func TestEventWorkspaceWorkLimits(t *testing.T) {
	f := newDiscussionLagFixture(t)
	other, err := f.writer.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Event routing", idgen.New("routing-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	ws := other.Workspace.URLKey
	f.resources.workspaces = append(f.resources.workspaces, ws)
	if err := f.reader.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.peer", "", nil, func(data *domain.Bootstrap) error {
		data.Workspace.Name += " updated"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	hook := f.addWebhook(t)
	for _, mode := range []string{"too large", "contended"} {
		t.Run(mode, func(t *testing.T) {
			q := &f.peer.waitingEvents
			q.running = true
			first, healthy := f.commentEvent(f.issue), f.commentEvent(f.issue)
			pending := &routedEvent{workspace: ws, event: first}
			if !f.peer.waitForRoom(pending) ||
				!f.peer.waitForRoom(&routedEvent{workspace: f.workspace, event: healthy}) {
				t.Fatal("events were not queued")
			}
			var restore func()
			if mode == "too large" {
				restore = f.reader.SetMetadataWorkLimitForTesting(1 << 20)
			} else {
				var err error
				restore, err = f.reader.HoldMetadataReadWorkForTesting(f.reader.MetadataWorkReadRoomForTesting() - (4 << 10))
				if err != nil {
					t.Fatal(err)
				}
			}
			restore = sync.OnceFunc(restore)
			defer restore()
			attempts, passed := 0, false
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			// Count dispatches: a turn can stop before SQL or read the
			// revision both to check the installed copy and to load receivers.
			route := func(ctx context.Context, e *routedEvent, last bool) error {
				if e == pending {
					attempts++
				} else if e.event.ID == healthy.ID && !passed {
					passed = true
					if attempts != 1 {
						t.Errorf("first workspace made %d attempts before healthy one", attempts)
					}
					restore()
					pending.readyAt = time.Time{}
				}
				return f.peer.routeEvent(ctx, e, last)
			}
			logs := captureChatLogs(t)
			if mode == "contended" {
				// Both entries are due. Run the first turn here so its retry
				// becomes due only when the healthy event is dispatched.
				q.mu.Lock()
				index, last, _, _ := f.peer.nextEventLocked(&q.eventQueue, false, false)
				q.mu.Unlock()
				if index != 0 || last {
					t.Fatalf("first dispatch index=%d last=%t", index, last)
				}
				attempt, demand := f.reader.WithMetadataReadDemand(ctx)
				if err := route(attempt, pending, last); !store.MetadataWorkContended(err) {
					t.Fatalf("expected contention on first dispatch: %v", err)
				}
				if demand.Contended() {
					pending.demand = demand
				}
				pending.readyAt, _ = ctx.Deadline()
			}
			f.peer.drainEvents(ctx, &q.eventQueue, route)
			if !passed || !f.queued(t, hook, healthy.ID) {
				t.Fatal("healthy workspace did not make progress")
			}
			if err := ctx.Err(); err != nil {
				t.Fatalf("routing exceeded two seconds: %v", err)
			}
			drops := len(logs.records(t, "event routing incomplete"))
			if mode == "too large" && (attempts != 1 || drops != 1) {
				t.Fatalf("oversized event: attempts=%d drops=%d", attempts, drops)
			}
			if mode == "contended" && (attempts != 2 || drops != 0) {
				t.Fatalf("due retry: attempts=%d drops=%d", attempts, drops)
			}
		})
	}
}

func TestEventRetriesReceiverRead(t *testing.T) {
	f := newDiscussionLagFixture(t)
	old := f.addWebhook(t)
	if err := f.reader.ReloadWorkspace(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "test.webhook_removed", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = slices.DeleteFunc(data.Webhooks, func(h domain.Webhook) bool { return h.ID == old })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current := f.addWebhook(t)
	event := f.commentEvent(f.issue)
	q := &f.peer.waitingEvents
	q.running = true
	// Cancel only the receiver SQL statement, leaving the event eligible
	// for retry. The fifth queued attempt gets a working connection.
	attempts := 0
	route := func(ctx context.Context, e *routedEvent, last bool) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		ctx = store.WithSQLStatementObserver(ctx, func(query string) {
			if strings.HasPrefix(query, "SELECT workspace_id,(SELECT COALESCE(SUM(revision)") {
				attempts++
				if attempts < 5 {
					cancel()
				}
			}
		})
		return f.peer.routeEvent(ctx, e, last)
	}
	release, err := f.reader.HoldMetadataReadWorkForTesting(f.reader.MetadataWorkReadRoomForTesting() - (1 << 20))
	if err != nil {
		t.Fatal(err)
	}
	f.peer.dispatchDomainEvent(f.workspace, event)
	release()
	// Passing assignments gives the webhook read its own window.
	initial := &routedEvent{workspace: f.workspace, event: f.commentEvent(f.issue), retryUntil: time.Now().Add(-time.Second)}
	if err := route(t.Context(), initial, false); !errors.Is(err, store.ErrEventReceiversUnavailable) || !initial.retryUntil.IsZero() {
		t.Fatalf("receiver retry: %v", err)
	}
	last := &routedEvent{workspace: f.workspace, event: f.commentEvent(f.issue)}
	err = route(t.Context(), last, true)
	if err != nil || last.failed == nil || len(q.events) != 1 || q.events[0].step != 1 || q.events[0].event.ID != event.ID {
		t.Fatalf("waiting=%d final=%v err=%v", len(q.events), last.failed, err)
	}
	attempts = 0
	parked := false
	f.peer.drainEvents(t.Context(), &q.eventQueue, func(ctx context.Context, e *routedEvent, last bool) error {
		if !parked && e.failures == 1 {
			// The first failed read has armed a window. Let it expire
			// while the next turn is waiting for memory.
			release := f.holdWorkRoom(t)
			defer release()
			err := f.peer.routeEvent(ctx, e, last)
			if !store.MetadataWorkContended(err) || e.retryUntil.IsZero() {
				t.Fatalf("expected contention after a failed read: %v", err)
			}
			e.retryUntil = time.Now().Add(-time.Second)
			parked = true
			return err
		}
		return route(ctx, e, last)
	})
	if !parked {
		t.Fatal("no intervening work wait")
	}
	if attempts < 5 {
		t.Fatalf("receiver read stopped after %d attempts", attempts)
	}
	if f.queued(t, old, event.ID) || f.queued(t, old, last.event.ID) || !f.queued(t, current, event.ID) || len(q.events) != 0 {
		t.Fatal("expected only the current webhook to receive the waiting event")
	}
	if err := f.reader.CloseDatabasePoolForTesting(); err != nil {
		t.Fatal(err)
	}
	q.running = true
	f.peer.dispatchDomainEvent(f.workspace, f.commentEvent(f.issue))
	if len(q.events) != 1 || !q.events[0].retryUntil.IsZero() {
		t.Fatal("dispatch started the queued retry window")
	}
}

func TestEventReceiverRetryWindow(t *testing.T) {
	for _, test := range []struct {
		name             string
		window, shutdown time.Duration
		want             []int64
	}{
		{"backoff", 5 * time.Second, 0, []int64{0, 100, 300, 700, 1500, 3100}},
		{"deadline", 450 * time.Millisecond, 0, []int64{0, 100, 300, 450}},
		{"shutdown", 5 * time.Second, 120 * time.Millisecond, []int64{0, 100, 120}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &server{}
				defer store.SetMetadataWorkRetryWaitForTesting(test.window)()
				s.waitingEvents.running = true
				if !s.waitForRoom(&routedEvent{}) {
					t.Fatal("event was not queued")
				}
				// Time spent behind another event uses none of this window.
				<-time.After(2 * test.window)
				if test.shutdown != 0 {
					time.AfterFunc(test.shutdown, func() { s.backgroundWork().stop() })
				}
				start := time.Now()
				var got []int64
				s.drainEvents(s.backgroundWork().ctx, &s.waitingEvents.eventQueue, func(ctx context.Context, e *routedEvent, last bool) error {
					last = last || e.finalRead()
					got = append(got, time.Since(start).Milliseconds())
					if ctx.Err() != nil || last != (len(got) == len(test.want)) {
						t.Fatalf("attempts at %v ms, last=%v err=%v", got, last, ctx.Err())
					}
					if last {
						return nil
					}
					return store.ErrEventReceiversUnavailable
				})
				if !slices.Equal(got, test.want) {
					t.Fatalf("attempts at %v ms, want %v", got, test.want)
				}
			})
		})
	}
}

func TestEventRoutingTurnLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &server{}
		b := s.backgroundWork()
		q := &s.waitingEvents
		q.running = true
		if !s.waitForRoom(&routedEvent{}) {
			t.Fatal("event was not queued")
		}
		s.drainEvents(b.ctx, &q.eventQueue, func(ctx context.Context, e *routedEvent, last bool) error {
			// Work after the receiver read may outlast its deadline.
			<-time.After(2 * store.MetadataReadWait())
			if err := ctx.Err(); err != nil {
				t.Fatalf("active routing ended before shutdown: %v", err)
			}
			start := time.Now()
			b.stop()
			<-ctx.Done()
			if elapsed := time.Since(start); elapsed != waitingEventsDrain {
				t.Fatalf("drain took %v", elapsed)
			}
			return nil
		})
	})
}

func TestLoopRefreshDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &server{}
		b := s.backgroundWork()
		q := &s.waitingEvents
		q.starts.events = make([]*routedEvent, 3)
		active, stop := s.loopStartContext(t.Context())
		defer stop()
		<-time.After(2 * waitingEventsDrain)
		if active.Err() != nil {
			t.Fatal("ordinary start ended at the refresh deadline")
		}
		start := time.Now()
		b.stop()
		<-active.Done()
		if elapsed := time.Since(start); elapsed != waitingEventsDrain/3 {
			t.Fatalf("active start took %v", elapsed)
		}
		<-time.After(500 * time.Millisecond)
		q.starts.events = q.starts.events[1:]
		next, cancel := s.loopStartContext(t.Context())
		defer cancel()
		<-next.Done()
		if elapsed := time.Since(start); elapsed != 2250*time.Millisecond {
			t.Fatalf("second start ended at %v", elapsed)
		}
	})
}

func TestLoopStartStampWait(t *testing.T) {
	id := idgen.New("loop-stamp-")
	f := newEventLoopFixture(t, false, id)
	trigger := loopTrigger{Kind: "event", EntityType: "issue", EntityID: "stamp-target"}
	q := &f.service.waitingEvents
	q.starts.running = true
	f.service.startLoopRunAfterRefresh(t.Context(), f.workspace, "event", id, trigger)
	// The installed loop fits. Take the remaining room at the entity
	// lookup, just before the start writes its timestamp.
	var release func()
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		if release == nil && strings.HasPrefix(query, "SELECT data FROM issue_records") {
			var err error
			release, err = f.reader.HoldMetadataReadWorkForTesting(f.reader.MetadataWorkReadRoomForTesting())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
		}
	})
	attempts := 0
	f.service.drainEvents(ctx, &q.starts, func(ctx context.Context, e *routedEvent, last bool) error {
		attempts++
		if attempts == 2 && (last || !e.demand.Contended()) {
			t.Fatal("stamp refusal did not keep the start's demand")
		}
		err := f.service.routeLoopStart(ctx, e, last)
		if attempts == 1 {
			if release == nil || !store.MetadataWorkContended(err) {
				t.Fatalf("stamp contention: %v", err)
			}
			time.AfterFunc(100*time.Millisecond, release)
		}
		return err
	})
	if attempts != 2 || f.runs(t, id) != 1 {
		t.Fatalf("expected one run in two attempts, got %d attempts", attempts)
	}
}

func TestLoopStartDrain(t *testing.T) {
	id := idgen.New("loop-drain-")
	f := newEventLoopFixture(t, false, id)
	s := f.service
	loop := domain.Loop{ID: id}
	run := domain.LoopRun{ID: idgen.New("run-"), LoopID: id, Status: "running", StartedAt: time.Now().UTC()}
	t.Run("stamp", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = store.WithSQLStatementObserver(ctx, func(query string) {
			if strings.HasPrefix(query, "SELECT data FROM issue_records") {
				cancel()
			}
		})
		_, err := s.startLoopRun(ctx, f.workspace, id, loopTrigger{Kind: "event", EntityType: "issue", EntityID: "target"}, "")
		if ctx.Err() == nil || !errors.Is(err, context.Canceled) || f.runs(t, id) != 0 {
			t.Fatalf("start after drain: %v", err)
		}
	})
	t.Run("enqueue", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		created := false
		ctx = store.WithSQLStatementObserver(ctx, func(query string) {
			if strings.HasPrefix(query, "INSERT INTO loop_run_records") {
				created = true
			}
			if strings.HasPrefix(query, "INSERT INTO agent_runs") {
				cancel()
			}
		})
		got, err := s.queueLoopRunOnWorker(ctx, f.workspace, loop, loopTrigger{}, run, s.loopLimits())
		if !created || ctx.Err() == nil || err == nil || got.ID != run.ID {
			t.Fatalf("worker enqueue after drain: created=%t err=%v", created, err)
		}
		stored, err := f.reader.LoopRun(t.Context(), f.workspace, run.ID)
		if err != nil || stored.Status != "running" {
			t.Fatalf("expected a lease for reconciliation: %s %v", stored.Status, err)
		}
	})
	t.Run("finish", func(t *testing.T) {
		run := run
		run.ID = idgen.New("run-")
		if err := f.reader.CreateLoopRun(t.Context(), f.workspace, run, store.LoopRunLease{Owner: s.loopInstanceID(), ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		var finish, trim bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			finish = finish || strings.HasPrefix(query, "SELECT data,status,heartbeat_at,lease_owner FROM loop_run_records")
			trim = trim || strings.HasPrefix(query, "SELECT started_at FROM loop_run_records")
		})
		rec := &loopRunRecorder{s: s, workspace: f.workspace, run: run}
		s.finishLoopRunWithContext(ctx, ctx, f.workspace, loop, rec, errors.New("worker unavailable"))
		if !finish || !trim {
			t.Fatalf("drain context on finish=%t trim=%t", finish, trim)
		}
	})
}

// Refuse only the selected operation at database/sql's connection checkout.
// Receiver reads and the other deliveries keep their live context.
type webhookInsertRefusal struct {
	context.Context
	read   string
	done   chan struct{}
	err    error
	active atomic.Bool
}

func (c *webhookInsertRefusal) Done() <-chan struct{} {
	if c.active.Load() && calledFrom(firstNonEmpty(c.read, ".insertWebhookDelivery")) {
		return c.done
	}
	return c.Context.Done()
}

func (c *webhookInsertRefusal) Err() error {
	if c.active.Load() && calledFrom(firstNonEmpty(c.read, ".insertWebhookDelivery")) {
		return c.err
	}
	return c.Context.Err()
}

func TestWebhookInsertRetry(t *testing.T) {
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = slots })
	f := newDiscussionLagFixture(t)
	hooks := []string{f.addWebhook(t)}
	for _, test := range []struct {
		name                   string
		err                    error
		retry, committed, pair bool
	}{
		{"refused", store.ErrDatabaseWriteBusy, true, false, false},
		{"unconfirmed", store.ErrCommitOutcomeUnknown, true, true, false},
		{"two hooks", context.DeadlineExceeded, true, false, true},
		{"permanent", store.ErrIssueQuery, false, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.pair && len(hooks) == 1 {
				hooks = append(hooks, f.addWebhook(t))
			}
			event := f.commentEvent(f.issue)
			e := &routedEvent{workspace: f.workspace, event: event}
			attempts := map[string]int{}
			refusal := &webhookInsertRefusal{Context: t.Context(), done: make(chan struct{}), err: test.err}
			close(refusal.done)
			first := ""
			observe := func(query string, args []any) {
				if !strings.HasPrefix(query, "INSERT INTO webhook_deliveries") {
					return
				}
				id, hook := args[0].(string), args[2].(string)
				if id != webhookDeliveryID(hook, event.ID) {
					t.Fatal("delivery ID changed")
				}
				attempts[hook]++
				refusal.active.Store(first == "")
				if first != "" {
					return
				}
				first = hook
				if test.committed {
					// Commit the same delivery through the other pool before losing the reply.
					inserted, err := f.writer.EnqueueWebhookDelivery(t.Context(), domain.WebhookDelivery{
						ID: id, WorkspaceKey: f.workspace, WebhookID: hook, EventID: event.ID, Kind: domain.WebhookDeliveryKindEvent,
						URL: args[8].(string), Payload: args[23].([]byte),
					})
					if err != nil || !inserted {
						t.Fatalf("commit: %t %v", inserted, err)
					}
				}
			}
			err := f.peer.routeEvent(store.WithSQLStatementArgsObserverForTesting(refusal, observe), e, false)
			if first == "" || f.queued(t, first, event.ID) != test.committed {
				t.Fatal("unexpected first insert outcome")
			}
			for _, hook := range hooks {
				if hook != first && !f.queued(t, hook, event.ID) {
					t.Fatal("refused insert held up another hook")
				}
			}
			if !test.retry {
				if err != nil || e.step != 4 {
					t.Fatalf("permanent refusal retried: step=%d err=%v", e.step, err)
				}
				return
			}
			if !errors.Is(err, store.ErrEventReceiversUnavailable) || e.step != 1 {
				t.Fatalf("expected to retry only webhooks: step=%d err=%v", e.step, err)
			}
			q := &f.peer.waitingEvents
			q.running = true
			if !f.peer.waitForRoom(e) {
				t.Fatal("retry refused")
			}
			f.peer.drainEvents(t.Context(), &q.eventQueue, func(ctx context.Context, next *routedEvent, last bool) error {
				return f.peer.routeEvent(store.WithSQLStatementArgsObserverForTesting(ctx, observe), next, last)
			})
			if e.step != 4 || e.failed != nil || q.bytes != 0 || len(q.events) != 0 {
				t.Fatalf("incomplete routing: step=%d failure=%v bytes=%d", e.step, e.failed, q.bytes)
			}
			for _, hook := range hooks {
				want := 1
				if hook == first {
					want++
				}
				page, err := f.writer.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: f.workspace, WebhookID: hook, Limit: 10})
				if err != nil {
					t.Fatal(err)
				}
				count := 0
				for _, row := range page.Items {
					if row.EventID == event.ID && row.ID == webhookDeliveryID(hook, event.ID) {
						count++
					}
				}
				if count != 1 || attempts[hook] != want {
					t.Errorf("hook %s rows=%d inserts=%d want %d", hook, count, attempts[hook], want)
				}
			}
		})
	}
	t.Run("full queue", func(t *testing.T) {
		q := &f.peer.waitingEvents
		q.running = true
		e := &routedEvent{workspace: f.workspace, event: f.commentEvent(f.issue)}
		filler := &routedEvent{event: domain.DomainEvent{Payload: make(json.RawMessage, maxWaitingEventBytes-e.size())}}
		if !f.peer.waitForRoom(e) || !f.peer.waitForRoom(filler) || q.bytes != maxWaitingEventBytes {
			t.Fatal("could not fill the queue")
		}
		// An insert first refused inside the worker has no room to retain its ID.
		refusal := &webhookInsertRefusal{Context: t.Context(), done: make(chan struct{}), err: store.ErrDatabaseWriteBusy}
		close(refusal.done)
		refusal.active.Store(true)
		var attempts []bool
		f.peer.drainEvents(t.Context(), &q.eventQueue, func(ctx context.Context, next *routedEvent, last bool) error {
			if next == filler {
				return nil
			}
			attempts = append(attempts, last)
			if !last {
				ctx = refusal
			}
			return f.peer.routeEvent(ctx, next, last)
		})
		if !slices.Equal(attempts, []bool{false, true}) || q.bytes != 0 || !f.queued(t, hooks[0], e.event.ID) {
			t.Fatalf("attempts=%v bytes=%d", attempts, q.bytes)
		}
	})
}

func TestWebhookRetryPreservesAssignment(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	hook, ok := managedWebhook(f.s, f.app.ClientID)
	if !ok {
		t.Fatal("no managed hook")
	}
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace="+f.workspace, map[string]any{"title": "Assigned", "teamId": f.team.ID}, http.StatusCreated)
	event := domain.DomainEvent{ID: idgen.New("evt_"), Type: "issue.updated", AggregateID: issue.ID, CreatedAt: time.Now().UTC(), PreviousValues: json.RawMessage(`{"assignee":null}`)}
	event.Snapshot, _ = json.Marshal(map[string]any{"entity": map[string]any{"assignee": map[string]string{"id": f.installed.UserID}}})
	e := &routedEvent{workspace: f.workspace, event: event}
	assignment := "notification:" + event.ID + ":assignee:issueAssignedToYou"
	counts := map[string]int{}
	ctx := &webhookInsertRefusal{Context: t.Context(), done: make(chan struct{}), err: store.ErrDatabaseUnavailable}
	close(ctx.done)
	observed := store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		if strings.HasPrefix(query, "INSERT INTO webhook_deliveries") && args[2] == hook.ID {
			key := args[5].(string)
			counts[key]++
			ctx.active.Store(counts[key] == 1)
		}
	})
	// Each step is refused once. Recovering the second must not repeat the first.
	for step := range 2 {
		if err := f.s.routeEvent(observed, e, false); !errors.Is(err, store.ErrEventReceiversUnavailable) || e.step != step {
			t.Fatalf("expected refusal at step %d, got step %d err=%v", step, e.step, err)
		}
	}
	if err := f.s.routeEvent(observed, e, false); err != nil || e.step != 4 || e.failed != nil {
		t.Fatalf("retry step=%d err=%v failure=%v", e.step, err, e.failed)
	}
	for _, key := range []string{assignment, event.ID} {
		if _, found := f.delivery(t, hook, key); !found || counts[key] != 2 {
			t.Errorf("event %s delivered=%t inserts=%d", key, found, counts[key])
		}
	}
}

func refusedHookRead(t *testing.T, read string) context.Context {
	t.Helper()
	ctx := &webhookInsertRefusal{Context: t.Context(), read: "." + read, done: make(chan struct{}), err: context.DeadlineExceeded}
	close(ctx.done)
	ctx.active.Store(true)
	return ctx
}

func TestWebhookPayloadReadRetry(t *testing.T) {
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = slots })
	repo := selectedFixtureStore(t)
	s := &server{store: repo, authDisabled: true}
	data := repo.Bootstrap()
	ws, issue := data.Workspace.URLKey, data.Issues[0]
	hook := domain.Webhook{ID: "hook_payload", Enabled: true, URL: "https://example.test/hook", PayloadVersion: 2}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.webhook", hook.ID, nil, func(next *domain.Bootstrap) error {
		next.Webhooks = []domain.Webhook{hook}
		next.Documents = append(next.Documents, domain.Document{ID: "guide", Title: "Guide", Creator: data.Viewer})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := json.Marshal(map[string]any{"entity": domain.Cycle{ID: "plan", TeamID: issue.Team.ID, Resources: []domain.CycleResource{{ID: "guide", Type: "document", DocumentID: "guide", Title: "Guide"}}}})
	related, _ := json.Marshal(map[string]string{"relatedIssueId": issue.ID})
	ref := json.RawMessage(`{"_offloaded":{"body":{"key":"document-revisions/missing"}}}`)
	for _, tc := range []struct {
		name, read, kind            string
		payload, snapshot, previous json.RawMessage
	}{
		{"issue", "IssueRecord", "issue.updated", nil, nil, nil},
		{"activity", "RecentResourceActivities", "comment.created", nil, nil, nil},
		{"comment", "ResourceComment", "comment.created", json.RawMessage(`{"commentId":"removed"}`), nil, nil},
		{"related issue", "WebhookDeliveryIssueTeam", "issue.relation_added", related, nil, nil},
		{"team", "WebhookTeamsArePublic", "issue.updated", nil, nil, nil},
		{"cycle", "BeginDocumentRead", "cycle.resource_created", nil, snapshot, nil},
		{"snapshot", "LoadOffloadedJSON", "issue.updated", nil, ref, nil},
		{"previous", "LoadOffloadedJSON", "issue.updated", nil, nil, ref},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := domain.DomainEvent{ID: idgen.New("evt_"), Type: tc.kind, AggregateID: issue.ID, CreatedAt: time.Now().UTC(), Payload: tc.payload, Snapshot: tc.snapshot, PreviousValues: tc.previous}
			e := &routedEvent{workspace: ws, event: event}
			err := s.routeEvent(refusedHookRead(t, tc.read), e, false)
			id := webhookDeliveryID(hook.ID, event.ID)
			if _, readErr := repo.WebhookDelivery(t.Context(), ws, id); !errors.Is(readErr, sql.ErrNoRows) || !errors.Is(err, store.ErrEventReceiversUnavailable) || e.step != 1 {
				t.Fatalf("read=%v step=%d route=%v", readErr, e.step, err)
			}
			inserts := 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if strings.HasPrefix(query, "INSERT INTO webhook_deliveries") {
					inserts++
				}
			})
			if err := s.routeEvent(ctx, e, false); err != nil || e.failed != nil || e.step != 4 || inserts != 1 {
				t.Fatalf("step=%d inserts=%d failure=%v route=%v", e.step, inserts, e.failed, err)
			}
			if d, err := repo.WebhookDelivery(t.Context(), ws, id); err != nil || d.EventID != event.ID {
				t.Fatalf("delivery=%s err=%v", d.EventID, err)
			}
		})
	}
}

func TestWebhookNotificationReadRetry(t *testing.T) {
	f := newApplicationDeliveryFixture(t)
	hook := f.grant(t, false, f.team.ID)
	issue := requestJSON[domain.Issue](t, f.handler, http.MethodPost, "/api/issues?workspace=test-workspace", map[string]any{"title": "Notification issue", "teamId": f.team.ID}, http.StatusCreated)
	comment := requestJSON[domain.Comment](t, f.handler, http.MethodPost, "/api/issues/"+issue.ID+"/comments?workspace=test-workspace", map[string]any{"body": "Notification comment"}, http.StatusCreated)
	event := domain.DomainEvent{ID: idgen.New("evt_"), Type: "issue.updated", AggregateID: issue.ID, CreatedAt: time.Now().UTC(), PreviousValues: json.RawMessage(`{"assignee":null}`)}
	event.Snapshot, _ = json.Marshal(map[string]any{"entity": map[string]any{"assignee": map[string]string{"id": f.installed.UserID}}})
	e := &routedEvent{workspace: f.workspace, event: event}
	key := "notification:" + event.ID + ":assignee:issueAssignedToYou"
	err := f.s.routeEvent(refusedHookRead(t, "IssueRecord"), e, false)
	if _, found := f.delivery(t, hook, key); found || !errors.Is(err, store.ErrEventReceiversUnavailable) || e.step != 0 {
		t.Fatalf("assignment queued=%t step=%d err=%v", found, e.step, err)
	}
	if err := f.s.routeEvent(t.Context(), e, false); err != nil || e.failed != nil || e.step != 4 {
		t.Fatalf("assignment step=%d err=%v failure=%v", e.step, err, e.failed)
	}
	if d, ok := f.delivery(t, hook, key); !ok || !bytes.Contains(d.Payload, []byte(issue.Title)) {
		t.Fatal("missing assignment issue")
	}
	viewer := f.s.store.Bootstrap().Viewer
	now := time.Now().UTC().Truncate(time.Second)
	peer := &server{store: f.s.store, allowedOrigin: f.s.allowedOrigin}
	expected := map[string]string{key: issue.Title}
	for _, read := range []string{"IssueRecord", "ResourceComment"} {
		t.Run(read, func(t *testing.T) {
			note := func(id string, age time.Duration) domain.Notification {
				at := now.Add(-age)
				return domain.Notification{ID: read + id, RecipientID: f.installed.UserID, Category: "mentions", IssueID: issue.ID, CommentID: comment.ID, Actor: viewer, CreatedAt: at, UpdatedAt: at}
			}
			recent := note("recent", 5*time.Minute-time.Second)
			older := note("older", 5*time.Minute)
			expired := note("expired", 16*time.Minute)
			if err := f.s.store.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "notification.fixture", recent.ID, nil, func(data *domain.Bootstrap) error {
				data.Notifications = append(data.Notifications, recent, older, expired)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			prefix := func(n domain.Notification) string { return "notification:" + n.ID + ":" }
			f.s.sweepAppUserNotifications(refusedHookRead(t, read), f.workspace, now)
			if _, ok := f.delivery(t, hook, prefix(recent)); ok {
				t.Fatal("recent notification sent before the read succeeded")
			}
			reduced, ok := f.delivery(t, hook, prefix(older))
			var body struct {
				Notification struct {
					CommentID      string
					Issue, Comment json.RawMessage
				}
			}
			if !ok || json.Unmarshal(reduced.Payload, &body) != nil || body.Notification.Comment != nil ||
				(body.Notification.Issue != nil) != (read == "ResourceComment") || body.Notification.CommentID != comment.ID {
				t.Fatal("expected a reduced payload with the available fields")
			}
			peer.sweepAppUserNotifications(t.Context(), f.workspace, now.Add(time.Minute))
			if got, ok := f.delivery(t, hook, prefix(recent)); !ok || !bytes.Contains(got.Payload, []byte(comment.Body)) {
				t.Fatal("next server did not deliver the complete notification")
			}
			f.s.sweepAppUserNotifications(t.Context(), f.workspace, now.Add(2*time.Minute))
			if _, ok := f.delivery(t, hook, prefix(expired)); ok {
				t.Fatal("sent outside the notification window")
			}
			if got, ok := f.delivery(t, hook, prefix(older)); !ok || got.ID != reduced.ID || !bytes.Equal(got.Payload, reduced.Payload) {
				t.Fatal("a later sweep changed the reduced delivery")
			}
			expected[prefix(recent)] = comment.Body
			expected[prefix(older)] = comment.ID
		})
	}
	page, err := f.s.store.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: f.workspace, WebhookID: hook.ID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for prefix, body := range expected {
		count := 0
		for _, item := range page.Items {
			if strings.HasPrefix(item.EventID, prefix) {
				count++
			}
		}
		if d, ok := f.delivery(t, hook, prefix); count != 1 || !ok || !bytes.Contains(d.Payload, []byte(body)) {
			t.Fatalf("%s: %d deliveries, expected one matching payload", prefix, count)
		}
	}
}

func TestWebhookSchedulerCatalogRetry(t *testing.T) {
	config := metadataPrepareDatabase(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	key := "hook-scheduler"
	now := time.Now().UTC()
	app := domain.OAuthApplication{ID: "app_shared", ClientID: "flow_client_shared", Name: "Shared", WebhookEnabled: true, WebhookURL: "https://example.test/new", WebhookResourceTypes: []string{"Issue"}, CreatedAt: now, UpdatedAt: now}
	installed := f.data.Workspace.URLKey
	local := app
	local.ID, local.ClientID = "app_local", "flow_client_local"
	preserved := domain.Webhook{ID: "remote_hook", ManagedBy: "application", ApplicationClientID: app.ClientID, URL: "https://example.test/old", Enabled: true, CreatedAt: now}
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), installed, "test.app", local.ID, nil, func(data *domain.Bootstrap) error {
		data.OAuthApplications = append(data.OAuthApplications, local)
		data.Webhooks = append(data.Webhooks, preserved)
		for _, client := range []string{local.ClientID, app.ClientID} {
			data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{ID: "grant_" + client, ClientID: client, UserID: f.data.Viewer.ID, CreatedAt: now})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer := openScaleServerTestStore(t, config)
	peer.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	s := &server{store: peer, uploadPath: t.TempDir(), authDisabled: true}
	cleanupTestServer(t, s)
	writes := 0
	peer.SetWebhookSink(func(workspace string, event domain.DomainEvent) {
		if workspace == key && event.Type == "webhook.updated" {
			writes++
		}
	})
	if _, err := writer.CreateWorkspaceWith(store.ContextWithActor(t.Context(), f.data.Viewer), "New workspace", key, "us", func(data *domain.Bootstrap) error {
		data.OAuthApplications = []domain.OAuthApplication{app}
		data.OAuthAuthorizations = []domain.OAuthAuthorization{{ID: "grant_shared", ClientID: app.ClientID, UserID: f.data.Viewer.ID, CreatedAt: now}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.resources.workspaces = append(f.resources.workspaces, key)
	for i := range 3 {
		ctx := t.Context()
		if i == 0 {
			ctx = refusedHookRead(t, "LoadMissingWorkspaces")
		}
		if err := s.processDueDeliveries(store.WithColdWork(ctx, "delivery-scheduler"), now.Add(time.Duration(i)*time.Minute)); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if got, err := peer.WebhookForDelivery(t.Context(), installed, managedWebhookID(installed, local.ClientID)); err != nil || got.URL != local.WebhookURL {
			t.Fatalf("minute %d local hook url=%q err=%v", i, got.URL, err)
		}
		if got, err := peer.WebhookForDelivery(t.Context(), installed, preserved.ID); err != nil || i == 0 && got.URL != preserved.URL || i > 0 && got.URL != app.WebhookURL {
			t.Fatalf("minute %d remote hook url=%q err=%v", i, got.URL, err)
		}
		if peer.HasWorkspace(key) != (i > 0) || writes != min(i, 1) {
			t.Fatalf("minute %d installed=%t writes=%d", i, peer.HasWorkspace(key), writes)
		}
		if i > 0 {
			got, err := peer.WebhookForDelivery(t.Context(), key, managedWebhookID(key, app.ClientID))
			if err != nil || got.URL != app.WebhookURL {
				t.Fatalf("minute %d url=%q err=%v", i, got.URL, err)
			}
		}
	}
}

func TestCustomerWebhookReadRetry(t *testing.T) {
	repo := selectedFixtureStore(t)
	s := &server{store: repo, authDisabled: true}
	var events []string
	repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		if strings.HasPrefix(event.Type, "customer.") {
			events = append(events, event.Type)
		}
	})
	for i, want := range []int{http.StatusServiceUnavailable, http.StatusCreated} {
		ctx := t.Context()
		if i == 0 {
			ctx = refusedHookRead(t, "waitLegacyViewLane")
		}
		ctx = context.WithValue(workspaceFixtureContext(ctx), apiKeyContextKey{}, domain.APIKey{ID: "integration"})
		r := httptest.NewRequestWithContext(ctx, http.MethodPut, "/api/customers?workspace="+repo.DefaultWorkspaceKey(), strings.NewReader(`{"name":"New account","externalId":"external-789"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.upsertCustomer(w, r)
		if w.Code != want || len(events) != i || i == 1 && events[0] != "customer.created" {
			t.Fatalf("attempt %d status=%d events=%v", i, w.Code, events)
		}
	}
}
