package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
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

type peerScaleFixture struct {
	writer, peer *store.SQLiteStore
	service      *server
	workspace    string
	owner        domain.User
	redis        *miniredis.Miniredis
	config       store.DatabaseConfig
}

func scaleNewFixture(t *testing.T, records int) peerScaleFixture {
	t.Helper()
	config := store.DatabaseConfig{Driver: os.Getenv("FLOW_TEST_DATABASE_DRIVER"), URL: os.Getenv("FLOW_TEST_DATABASE_URL"), MaxOpenConns: 4}
	if (config.Driver == "") != (config.URL == "") {
		t.Fatal("both FLOW_TEST_DATABASE_DRIVER and FLOW_TEST_DATABASE_URL are required")
	}
	if config.Driver == "" {
		config.Driver, config.Path = "sqlite", filepath.Join(t.TempDir(), "p11.db")
	} else if config.Driver == "sqlite" {
		config.Path = config.URL
	}
	writer, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	owner, _, err := writer.Register(t.Context(), "P11 owner", idgen.New("p11-")+"@example.test", "p11-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	workspace := idgen.New("p11-")
	ctx := store.ContextWithActor(t.Context(), owner)
	if _, err := writer.CreateWorkspace(ctx, "P11 workspace", workspace, "us"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := writer.DeleteWorkspace(ctx, workspace); err != nil {
			t.Error(err)
		}
		if err := writer.EraseAccount(ctx, owner.ID); err != nil {
			t.Error(err)
		}
	})
	if records > 0 {
		body := strings.Repeat("p11 canonical body ", 512)
		if err := writer.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "test.p11_seed", "", nil, func(data *domain.Bootstrap) error {
			for i := range records {
				data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("p11-project-%d", i), Name: "P11 project", Description: body})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	peer, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("p11"), ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	service := &server{store: peer, coordinator: coordinator, realtime: newRealtimeHub()}
	if service.recordPeerSyncMode() != "off" {
		if err := service.syncPeerWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		state, err := peer.WorkspacePeerState(t.Context(), workspace)
		if err != nil || service.remoteEvents.consumer(workspace).cursor != state.Head {
			t.Fatalf("initial peer cursor=%d SQL head=%d error=%v", service.remoteEvents.consumer(workspace).cursor, state.Head, err)
		}
	}
	return peerScaleFixture{writer, peer, service, workspace, owner, redis, config}
}

// Only the receiving replica's work is measured. Writer cost and fixture setup
// are excluded; the canonical body bytes and measurement method stay fixed.

func TestScalePeerApplyWithinAllocationBudget(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	f := scaleNewFixture(t, 256)
	var allocated uint64
	var elapsed time.Duration
	beforeDecodes := f.peer.WorkspaceMetadataDecodes()
	for i := range 5 {
		name := fmt.Sprint(i)
		event := scaleRename(t, f, name)
		f.service.remoteEvents.push(f.workspace, event, true, func(string) {})
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		started := time.Now()
		f.service.applyRemoteEvents(f.workspace)
		elapsed += time.Since(started)
		runtime.ReadMemStats(&after)
		allocated += after.TotalAlloc - before.TotalAlloc
		if event.Seq == 0 || f.service.remoteEvents.consumer(f.workspace).eventCursor != event.Seq || scaleName(t, f) != name {
			t.Fatalf("peer did not install project name %q at event %d", name, event.Seq)
		}
	}
	t.Logf("peer: records=256 bodyBytesEach=%d operations=5 bytes/op=%d duration/op=%s fullDecodes=%d", len(strings.Repeat("p11 canonical body ", 512)), allocated/5, elapsed/5, f.peer.WorkspaceMetadataDecodes()-beforeDecodes)
	if allocated/5 > 8<<20 || f.peer.WorkspaceMetadataDecodes() != beforeDecodes {
		t.Fatal("resident peer replacement exceeded 8 MiB or decoded the full workspace")
	}
	repo, err := store.OpenDatabase(f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	data, ok := repo.WorkspaceMetadataFields(f.workspace, "projects")
	if !ok || len(data.Projects) != 256 || data.Projects[0].Name != "4" {
		t.Fatal("reopened workspace lost the project update")
	}
	for i, project := range data.Projects {
		if project.ID != fmt.Sprintf("p11-project-%d", i) {
			t.Fatalf("reopened project %d has ID %q", i, project.ID)
		}
	}
}

func TestScalePeerSyncReusesCurrentInstalledGeneration(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")

	f := scaleNewFixture(t, 256)
	service := &server{store: f.peer, coordinator: f.service.coordinator, realtime: newRealtimeHub()}
	before := f.peer.WorkspaceMetadataDecodes()
	state, err := f.peer.WorkspacePeerState(t.Context(), f.workspace)
	if err != nil || !state.Current || state.Pending {
		t.Fatalf("fixture did not expose a settled current workspace: state=%+v error=%v", state, err)
	}
	if err := service.syncPeerWorkspace(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	if got := f.peer.WorkspaceMetadataDecodes(); got != before {
		t.Fatalf("current peer sync decoded the workspace again: %d -> %d", before, got)
	}
	consumer := service.remoteEvents.consumer(f.workspace)
	if !consumer.initialized || consumer.workspaceID != state.WorkspaceID || consumer.cursor != state.Head || consumer.eventCursor != state.EventHead {
		t.Fatalf("current peer sync lost its authority cursors: consumer=%+v state=%+v", consumer, state)
	}
}

func scaleRename(t *testing.T, f peerScaleFixture, name string) domain.RealtimeEvent {
	t.Helper()
	var event domain.RealtimeEvent
	f.writer.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { event = e })
	if err := f.writer.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), f.owner)), f.workspace, "project.updated", "p11-project-0", map[string]string{"name": name}, func(data *domain.Bootstrap) error {
		data.Projects[0].Name = name
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	event.Seq = f.writer.DomainEventSeq(t.Context(), event.ID)
	return event
}

func scaleName(t *testing.T, f peerScaleFixture) string {
	t.Helper()
	data, ok := f.peer.WorkspaceMetadata(f.workspace)
	if !ok || len(data.Projects) == 0 {
		t.Fatal("peer has no project")
	}
	return data.Projects[0].Name
}

func TestScaleQueueBoundsAndCoalescesHeads(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	var q remoteEventQueue
	payload := []byte(strings.Repeat("p", 1<<20))
	for i := range 10000 {
		q.push("w", domain.RealtimeEvent{Seq: int64(i + 1), Payload: payload}, recordPeerSyncMode() != "off", func(string) {})
	}
	q.push("w", domain.RealtimeEvent{Seq: 1, Payload: payload}, recordPeerSyncMode() != "off", func(string) {})
	batch := q.take("w")
	if len(batch) != 1 || batch[0].Seq != 10000 || len(batch[0].Payload) != 0 {
		t.Fatal("durable queue retained payloads or moved its head backwards")
	}
	for range 1000 {
		q.push("w", domain.RealtimeEvent{Type: "agent_task.updated", Payload: payload}, recordPeerSyncMode() != "off", func(string) {})
	}
	if q.bytes["w"] > remoteEventQueueMaxBytes || len(q.pending["w"]) > remoteEventQueueMaxEvents {
		t.Fatal("side-channel queue exceeded its budget")
	}
	batch = q.take("w")
	if len(batch) != 1 || batch[0].Type != "workspace.resync_required" || len(batch[0].Payload) != 0 {
		t.Fatal("overflow did not replace the incomplete batch with a small resync")
	}
}

func TestScaleRedisLossDuplicationAndReordering(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")

	f := scaleNewFixture(t, 1)
	events := []domain.RealtimeEvent{scaleRename(t, f, "first"), scaleRename(t, f, "second"), scaleRename(t, f, "third")}
	for i := range events {
		events[i].ClientID = fmt.Sprintf("p11-client-%d", i)
	}
	channel, stop := f.service.realtime.subscribe(f.workspace)
	defer stop()
	for _, index := range []int{2, 0, 2, 1, 0} {
		f.service.remoteEvents.push(f.workspace, events[index], f.service.recordPeerSyncMode() != "off", func(string) {})
	}
	f.service.applyRemoteEvents(f.workspace)
	if scaleName(t, f) != "third" {
		t.Fatal("peer did not converge to the latest committed record")
	}
	got := drainRealtime(channel)
	if len(got) != len(events) {
		t.Fatalf("got %d events, want %d complete persisted changes", len(got), len(events))
	}
	for i := range events {
		if got[i].ID != events[i].ID || got[i].Seq != events[i].Seq || got[i].ClientID != events[i].ClientID {
			t.Fatal("peer published duplicated or reordered events")
		}
	}
	for _, event := range events {
		f.service.remoteEvents.push(f.workspace, event, true, func(string) {})
	}
	f.service.applyRemoteEvents(f.workspace)
	if len(channel) != 0 || f.service.remoteEvents.consumer(f.workspace).eventCursor != events[2].Seq {
		t.Fatal("stale Redis hints replayed an applied event or moved the cursor")
	}
	// No Redis notification at all; polling still installs and publishes.
	lost := scaleRename(t, f, "lost publish")
	f.redis.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.service.pollPeerChanges(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case event := <-channel:
		if event.ID != lost.ID && event.Type != "workspace.resync_required" || scaleName(t, f) != "lost publish" {
			t.Fatal("poll published before installing the complete transaction")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missed publish did not converge through SQL polling")
	}
}

func TestScaleFreshnessWithoutRedisAndFailureClosed(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")

	f := scaleNewFixture(t, 1)
	scaleRename(t, f, "commit without Redis")
	f.redis.Close()
	if err := f.service.ensureCurrentWorkspace(t.Context(), f.workspace); err != nil || scaleName(t, f) != "commit without Redis" {
		t.Fatalf("SQL freshness during Redis outage failed: %v", err)
	}
	if err := f.peer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.service.ensureCurrentWorkspace(t.Context(), f.workspace); err == nil {
		t.Fatal("freshness silently accepted an unavailable authority")
	}
}

func TestScaleReloadWaitReturnsTimeoutAndSharedError(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(fmt.Sprint(timeout), func(t *testing.T) {
			load := &workspaceReload{done: make(chan struct{}), err: errors.New("failed snapshot")}
			s := &server{workspaceVersions: workspaceVersions{loading: map[string]*workspaceReload{"w": load}}}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
			defer cancel()
			if !timeout {
				close(load.done)
			}
			err := s.reloadWorkspaceTo(ctx, "w", 0)
			if timeout && !errors.Is(err, context.DeadlineExceeded) || !timeout && !errors.Is(err, load.err) {
				t.Fatalf("reload wait returned %v", err)
			}
		})
	}
}

func TestPeerJournalRepairsCoverageAndReplaysTombstone(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")

	f := scaleNewFixture(t, 1)
	consumer := f.service.remoteEvents.consumer(f.workspace)
	baseline := strconv.FormatInt(consumer.cursor, 10)
	edit := scaleRename(t, f, "edit before repair")
	if count, err := f.writer.ScheduleRecordJournalResync(t.Context(), f.workspace); err != nil || count != 1 {
		t.Fatalf("schedule workspace journal repair: %d, %v", count, err)
	}
	if _, err := f.writer.ReadCommittedChanges(t.Context(), consumer.workspaceID, baseline, 100, peerChangePageBytes); !errors.Is(err, store.ErrRecordJournalCoverage) {
		t.Fatalf("uncovered workspace served committed changes: %v", err)
	}
	f.service.remoteEvents.push(f.workspace, edit, true, func(string) {})
	if err := f.service.syncPeerWorkspace(t.Context(), f.workspace); err != nil || scaleName(t, f) != "edit before repair" {
		t.Fatalf("peer did not recover the committed row: %v", err)
	}
	if remaining, err := f.writer.RepairRecordJournal(t.Context(), consumer.workspaceID); err != nil || remaining {
		t.Fatalf("journal repair did not finish: remaining=%t error=%v", remaining, err)
	}
	if err := f.service.syncPeerWorkspace(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	before := strconv.FormatInt(consumer.cursor, 10)
	var deleted domain.RealtimeEvent
	f.writer.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { deleted = event })
	if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "project.deleted", "p11-project-0", nil, func(data *domain.Bootstrap) error {
		data.Projects = slices.DeleteFunc(data.Projects, func(p domain.Project) bool { return p.ID == "p11-project-0" })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deleted.Seq = f.writer.DomainEventSeq(t.Context(), deleted.ID)
	page, err := f.writer.ReadCommittedChanges(t.Context(), consumer.workspaceID, before, 100, peerChangePageBytes)
	if err != nil || page.ResyncRequired || page.HasMore || len(page.Transactions) != 1 {
		t.Fatalf("tombstone page was not a single committed transaction: %+v error=%v", page, err)
	}
	change := page.Transactions[0]
	if len(change.Records) != 1 || len(change.Invalidations) != 0 || change.Records[0].Key != (store.RecordKey{Kind: "projects", ID: "p11-project-0"}) || !change.Records[0].Deleted || change.Records[0].Version == "" {
		t.Fatalf("unexpected project tombstone: %+v", change)
	}
	channel, stop := f.service.realtime.subscribe(f.workspace)
	defer stop()
	f.service.remoteEvents.push(f.workspace, deleted, true, func(string) {})
	if err := f.service.syncPeerWorkspace(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	data, ok := f.peer.WorkspaceMetadata(f.workspace)
	if !ok || len(data.Projects) != 0 {
		t.Fatal("deleted project survived fallback")
	}
	if got := drainRealtime(channel); len(got) != 1 || got[0].ID != deleted.ID || got[0].Seq != deleted.Seq || got[0].Type != "project.deleted" {
		t.Fatalf("expected one deletion event after install: %+v", got)
	}
	// Delayed old notifications are hints; they cannot resurrect the record.
	f.service.remoteEvents.push(f.workspace, edit, true, func(string) {})
	f.service.applyRemoteEvents(f.workspace)
	data, _ = f.peer.WorkspaceMetadata(f.workspace)
	if len(data.Projects) != 0 || len(channel) != 0 || strconv.FormatInt(consumer.cursor, 10) != page.Next || consumer.eventCursor != deleted.Seq {
		t.Fatal("old head resurrected a tombstone")
	}
}

func TestPeerPrunedReplayResyncsAfterInstall(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")

	f := scaleNewFixture(t, 1)
	channel, stop := f.service.realtime.subscribe(f.workspace)
	defer stop()
	first := scaleRename(t, f, "pruned project")
	f.writer.SetChangeLogMinRows(0)
	writer := &server{store: f.writer}
	if _, err := writer.pruneDomainEvents(t.Context(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	last := scaleRename(t, f, "current project")
	f.service.remoteEvents.push(f.workspace, last, true, func(string) {})
	f.service.applyRemoteEvents(f.workspace)
	got := drainRealtime(channel)
	if scaleName(t, f) != "current project" || len(got) != 1 || got[0].Type != "workspace.resync_required" || got[0].Seq != 0 || len(got[0].Payload) != 0 {
		t.Fatalf("pruned replay leaked an incomplete event sequence: %+v", got)
	}
	f.service.remoteEvents.push(f.workspace, first, true, func(string) {})
	f.service.applyRemoteEvents(f.workspace)
	if len(channel) != 0 || f.service.remoteEvents.consumer(f.workspace).eventCursor != last.Seq {
		t.Fatal("stale hint changed replay after resync")
	}
}

func TestScaleFlagDefaultsToOff(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "")
	if err := os.Unsetenv("FLOW_RECORD_PEER_SYNC"); err != nil {
		t.Fatal(err)
	}
	if mode := recordPeerSyncMode(); mode != "off" {
		t.Fatalf("unset mode = %q, want off", mode)
	}
	for value, want := range map[string]string{"": "off", "unknown": "off", "off": "off", "0": "off", "false": "off", " on ": "on", "shadow": "off", "ON": "on"} {
		t.Setenv("FLOW_RECORD_PEER_SYNC", value)
		if recordPeerSyncMode() != want {
			t.Fatalf("mode %q != %q", recordPeerSyncMode(), want)
		}
	}
}

func TestScaleLargeCollectionRecoversInOrder(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")

	f := scaleNewFixture(t, 0)
	count := (1<<20)/int(reflect.TypeFor[domain.Project]().Size()) + 1
	if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "test.p11_large", "", nil, func(data *domain.Bootstrap) error {
		for i := range count {
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("p11-project-%d", i), Name: "before", Description: "small body"})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.service.syncPeerWorkspace(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	before := f.peer.WorkspaceMetadataDecodes()
	scaleRename(t, f, "large collection fallback")
	if count, err := f.writer.ScheduleRecordJournalResync(t.Context(), f.workspace); err != nil || count != 1 {
		t.Fatalf("schedule large collection journal repair: %d, %v", count, err)
	}
	if err := f.service.syncPeerWorkspace(t.Context(), f.workspace); err != nil || scaleName(t, f) != "large collection fallback" {
		t.Fatalf("large collection lost the committed replacement: %v", err)
	}
	if f.peer.WorkspaceMetadataDecodes() != before {
		t.Fatal("large collection recovery decoded a full workspace")
	}
	data, ok := f.peer.WorkspaceMetadataFields(f.workspace, "projects")
	if !ok || len(data.Projects) != count {
		t.Fatalf("large collection recovered %d projects, want %d", len(data.Projects), count)
	}
	for i, project := range data.Projects {
		name := "before"
		if i == 0 {
			name = "large collection fallback"
		}
		if project.ID != fmt.Sprintf("p11-project-%d", i) || project.Name != name {
			t.Fatalf("project %d recovered out of order: %q %q", i, project.ID, project.Name)
		}
	}
}

func TestScaleClientHintsAreBounded(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	var queue remoteEventQueue
	for i := range 10000 {
		queue.push("w", domain.RealtimeEvent{ID: fmt.Sprint(i), Seq: int64(i + 1), ClientID: "p11-client", Payload: []byte("discarded")}, recordPeerSyncMode() != "off", func(string) {})
	}
	if queue.clientBytes["w"] > peerClientHintMaxBytes || len(queue.clients["w"]) > peerClientHintMaxEvents || !queue.hintOverflow["w"] {
		t.Fatal("client correlation grew without a bound or hid its overflow")
	}
	if batch := queue.take("w"); len(batch) != 1 || len(batch[0].Payload) != 0 {
		t.Fatal("client correlation retained an event payload queue")
	}
}

func TestScaleRoutineCredentialEventsStaySilent(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")

	f := scaleNewFixture(t, 1)
	f.service.realtime.ordered = true
	f.service.realtime.followPeerReplay(f.workspace, f.service.remoteEvents.consumer(f.workspace).eventCursor)
	channel, stop := f.service.realtime.subscribe(f.workspace)
	defer stop()
	if err := f.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "api_key.used", "p11-key", nil, func(*domain.Bootstrap) error { return nil }); err != nil {
		t.Fatal(err)
	}
	head, err := f.writer.WorkspaceChangeHead(t.Context(), f.workspace)
	if err != nil || head <= f.service.remoteEvents.consumer(f.workspace).eventCursor {
		t.Fatalf("credential fixture did not append a legacy event: head=%d error=%v", head, err)
	}
	next := scaleRename(t, f, "after silent event")
	f.service.publishPeerEvent(f.workspace, next)
	if len(channel) != 0 {
		t.Fatal("a later event bypassed an unclassified sequence")
	}
	if err := f.service.syncPeerWorkspace(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	if got := drainRealtime(channel); len(got) != 1 || got[0].ID != next.ID {
		t.Fatal("silent credential replay did not release exactly the later event")
	}
}

func TestCatalogRefreshContinuesAfterWorkspaceRemoval(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	for _, path := range []string{"reconnect", "invite"} {
		t.Run(path, func(t *testing.T) {
			f := scaleNewFixture(t, 0)
			f.peer.SetWorkspaceCoordinator(f.service.coordinator)
			refresh := f.peer.RefreshWorkspaceCatalog
			if path == "invite" {
				refresh = f.peer.LoadMissingWorkspaces
			}
			keys := []string{idgen.New("offline-"), idgen.New("offline-")}
			removed := ""
			for _, key := range keys {
				if _, err := f.writer.CreateWorkspace(store.ContextWithActor(t.Context(), f.owner), "New workspace", key, "us"); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if key != removed {
						if err := f.writer.DeleteWorkspace(t.Context(), key); err != nil {
							t.Error(err)
						}
					}
				}()
			}
			// Remove whichever key is built first, after its snapshot closes
			// and just before readResidentPublicationStamp checks the live row.
			f.peer.MarkSubscriptionGap()
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
				if removed != "" || !strings.Contains(query, "COALESCE((SELECT MAX(head) FROM workspace_record_journal_heads ") {
					return
				}
				key := args[0].(string)
				if !slices.Contains(keys, key) {
					return
				}
				if err := f.writer.DeleteWorkspace(t.Context(), key); err != nil {
					t.Fatal(err)
				}
				removed = key
			})
			if err := refresh(ctx); err != nil {
				t.Fatal(err)
			}
			if removed == "" {
				t.Fatal("no live publication check")
			}
			for _, key := range keys {
				if f.peer.HasWorkspace(key) != (key != removed) {
					t.Fatalf("catalog after one pass: key=%s removed=%s", key, removed)
				}
			}
		})
	}
}

func TestReconnectChecksResidentWorkspace(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	f := scaleNewFixture(t, 1)
	s, ws := f.service, f.workspace
	f.peer.SetWorkspaceCoordinator(s.coordinator)
	scan := make(chan struct{}, 1)
	// Release the local writer during every catalog scan, including retries.
	// A scan that needs a quiet store cannot install under these conditions.
	s.coordinationContext = store.WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.HasPrefix(query, "SELECT workspace_key") && strings.Contains(query, "FROM workspace_states") {
			f.peer.HoldWriteLockForTesting()()
			select {
			case scan <- struct{}{}:
			default:
			}
		}
	})
	events, unsubscribe := s.realtime.subscribe(ws)
	defer unsubscribe()
	other := idgen.New("offline-")
	created := false
	defer func() {
		if created {
			if err := f.writer.DeleteWorkspace(t.Context(), other); err != nil {
				t.Error(err)
			}
		}
	}()
	// Let the first pass win the race with the timer for each version.
	// Exercise the timeout separately with an install held below.
	expired := make(chan time.Time)
	s.startCoordination(func(delay time.Duration) <-chan time.Time {
		if delay != 250*time.Millisecond {
			t.Errorf("catalog wait = %v", delay)
		}
		return expired
	})
	defer func() {
		if err := s.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-scan:
	case <-time.After(10 * time.Second):
		t.Fatal("initial catalog scan did not start")
	}
	restart := func() {
		t.Helper()
		if err := f.redis.Restart(); err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-events:
			if event.Type != "workspace.resync_required" {
				t.Fatalf("unexpected event %s", event.Type)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("subscription was not restored")
		}
	}
	for _, version := range []int64{0, 2, 7} {
		f.redis.Close()
		name := fmt.Sprintf("changed offline %d", version)
		scaleRename(t, f, name)
		switch version {
		case 0:
			if _, err := f.writer.CreateWorkspace(store.ContextWithActor(t.Context(), f.owner), "New workspace", other, "us"); err != nil {
				t.Fatal(err)
			}
			created = true
		case 2:
			if err := f.writer.DeleteWorkspace(t.Context(), other); err != nil {
				t.Fatal(err)
			}
			created = false
		}
		s.workspaceVersions.record(ws, 7)
		key := s.workspaceVersionKey(ws)
		f.redis.Del(key)
		if version != 0 {
			if err := f.redis.Set(key, strconv.FormatInt(version, 10)); err != nil {
				t.Fatal(err)
			}
		}
		restart()
		if got := f.peer.HasWorkspace(other); got != created {
			t.Fatalf("version %d: catalog at resync has workspace=%v, want %v", version, got, created)
		}
		if applied := s.workspaceVersions.current(ws); applied != 0 {
			t.Fatalf("version %d: applied before first read = %d", version, applied)
		}
		if err := s.ensureCurrentWorkspace(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		if state, err := f.peer.WorkspacePeerState(t.Context(), ws); err != nil || !state.Current {
			t.Fatalf("version %d: first read did not catch up: %+v %v", version, state, err)
		}
		waitForCondition(t, func() bool { return f.peer.HasWorkspace(other) == created })
		if got := scaleName(t, f); got != name {
			t.Fatalf("version %d: got %q, want %q", version, got, name)
		}
	}

	// A slow refresh must keep running after subscribers receive resync.
	f.redis.Close()
	other = idgen.New("offline-")
	if _, err := f.writer.CreateWorkspace(store.ContextWithActor(t.Context(), f.owner), "New workspace", other, "us"); err != nil {
		t.Fatal(err)
	}
	created = true
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	store.SetReloadBeforeInstallForTesting(t, sync.OnceFunc(func() {
		close(expired)
		<-resume
	}))
	restart()
	select {
	case <-expired:
	default:
		t.Fatal("resync before the catalog timer expired or the install started")
	}
	if f.peer.HasWorkspace(other) {
		t.Fatal("workspace installed before the slow refresh resumed")
	}
	release()
	waitForCondition(t, func() bool { return f.peer.HasWorkspace(other) })
}

func TestReconnectDuringSharedRefresh(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	f := scaleNewFixture(t, 1)
	s, ws := f.service, f.workspace
	f.peer.SetWorkspaceCoordinator(s.coordinator)
	previous := diagnoseWorkspaceReload
	defer func() { diagnoseWorkspaceReload = previous }()
	defer func() {
		if err := s.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	loads := 0
	diagnoseWorkspaceReload = func(_ time.Time, _ time.Duration, _ store.WorkspaceReloadTrace, err error) {
		loads++
		if err != nil || loads > 2 {
			return
		}
		// The next subscription starts before readers of this shared
		// load wake up. No version counter accompanies the second change.
		if loads == 2 {
			ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.owner))
			if err := f.writer.MutateWorkspace(ctx, ws, "project.updated", "p11-project-0", nil, func(data *domain.Bootstrap) error {
				data.Projects[0].Name = "After both loads"
				return nil
			}); err != nil {
				t.Error(err)
			}
		}
		f.peer.MarkSubscriptionGap()
	}
	f.peer.MarkSubscriptionGap()
	if err := s.ensureCurrentNamedWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	if got := scaleName(t, f); loads < 3 || got != "After both loads" {
		t.Fatalf("loads=%d name=%q", loads, got)
	}
}

func TestSubscriptionGapPeerReload(t *testing.T) {
	for _, path := range []string{"version", "lost counter", "cover"} {
		t.Run(path, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
			f := scaleNewFixture(t, 1)
			s, ws := f.service, f.workspace
			f.peer.SetWorkspaceCoordinator(s.coordinator)
			defer s.Shutdown(t.Context())
			event := scaleRename(t, f, "During gap")
			f.peer.MarkSubscriptionGap()
			first, err := f.peer.WorkspacePeerState(t.Context(), ws)
			if err != nil || first.Current {
				t.Fatalf("initial state %+v: %v", first, err)
			}
			var builds atomic.Int32
			var writing atomic.Bool
			store.SetReloadBeforeInstallForTesting(t, func() {
				if !writing.CompareAndSwap(false, true) {
					return
				}
				defer writing.Store(false)
				n := builds.Add(1)
				ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.owner))
				if err := f.writer.MutateWorkspace(ctx, ws, "project.updated", "p11-project-0", nil, func(data *domain.Bootstrap) error {
					data.Projects[0].Name = fmt.Sprintf("Peer %d", n)
					return nil
				}); err != nil {
					t.Error(err)
				}
			})
			if path == "cover" {
				ctx, cancel := context.WithTimeout(t.Context(), workspaceFreshnessTimeout)
				defer cancel()
				if err := s.awaitCoveringCopy(ctx, ws, store.PeerWorkspaceState{}); err != nil {
					t.Fatal(err)
				}
			} else {
				if path == "version" {
					if err := f.redis.Set(s.workspaceVersionKey(ws), "1"); err != nil {
						t.Fatal(err)
					}
				}
				s.remoteEvents.push(ws, event, false, func(string) {})
				s.applyLegacyRemoteEvents(ws)
				if path == "version" && s.workspaceVersions.current(ws) != 1 {
					t.Fatal("event version was not applied")
				}
			}
			now, err := f.peer.WorkspacePeerState(t.Context(), ws)
			if err != nil || builds.Load() != 3 || f.peer.WorkspaceNeedsRefresh(ws) || !f.peer.WorkspaceCovers(ws, first, now) {
				t.Fatalf("builds=%d pending=%v first=%+v now=%+v err=%v", builds.Load(), f.peer.WorkspaceNeedsRefresh(ws), first, now, err)
			}
		})
	}
}
