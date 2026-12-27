package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDeliverySchedulerIdleWorkspaceWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idle.db")
	repo, err := openServingSQLiteFixture(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	owner := repo.Bootstrap().Viewer
	ctx := store.ContextWithActor(t.Context(), owner)
	for i := range 32 {
		key := fmt.Sprintf("idle-%02d", i)
		if _, err := repo.CreateWorkspaceWith(ctx, "Idle workspace", key, "us", func(data *domain.Bootstrap) error {
			// A registration without a configured hook and an installed app in
			// every workspace used to trigger a global OAuth scan per workspace.
			data.OAuthApplications = []domain.OAuthApplication{{ID: key, ClientID: key, Name: "Idle app"}}
			data.WorkspaceSettings.FeatureFlags["pulse"] = true
			data.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule = "daily"
			for id, settings := range data.TeamSettings {
				settings.Timezone = "UTC"
				data.TeamSettings[id] = settings
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if changed, err := repo.EnsureBuiltinApplication(ctx, key, true); err != nil || !changed {
			t.Fatalf("seed built-in installation: %v, %v", changed, err)
		}
	}
	keys := repo.WorkspaceKeys()
	for _, phase := range []string{"warm", "reopened"} {
		t.Run(phase, func(t *testing.T) {
			source := repo
			if phase == "reopened" {
				var err error
				source, err = openServingSQLiteFixture(t.Context(), path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = source.Close() })
			}
			s := &server{store: source}
			var installationQueries, memberQueries int
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if strings.Contains(query, "FROM application_installations") {
					installationQueries++
				}
				if strings.Contains(query, "FROM workspace_memberships m") {
					memberQueries++
				}
			})
			s.reconcileAllApplicationWebhooks(ctx)
			if installationQueries != 0 {
				t.Errorf("idle webhook sweep read installations %d times", installationQueries)
			}
			installationQueries = 0
			now := time.Date(2026, time.November, 29, 2, 0, 0, 0, time.UTC)
			for _, key := range keys {
				if err := s.preparePulseSummaries(ctx, key, now); err != nil {
					t.Fatal(err)
				}
			}
			if installationQueries != 0 || memberQueries != len(keys) {
				t.Errorf("idle Pulse sweep made %d installation queries and %d member queries for %d workspaces", installationQueries, memberQueries, len(keys))
			}
			if used := source.MetadataWorkUsedForTesting(); used != 0 {
				t.Errorf("idle sweeps retained %d bytes of metadata work", used)
			}
		})
	}

	t.Run("chat", func(t *testing.T) {
		s := &server{store: repo}
		var selections, claims atomic.Int32
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			switch {
			case strings.HasPrefix(query, "SELECT workspace_key FROM chat_domain_cursors"):
				selections.Add(1)
			case strings.HasPrefix(query, "UPDATE chat_domain_cursors SET lease_until="):
				claims.Add(1)
			}
		})
		var calls atomic.Int32
		work := func(ctx context.Context, key string) error {
			calls.Add(1)
			if key != keys[0] {
				t.Errorf("chat scheduler visited a workspace without a cursor")
			}
			if err := s.processChatIntegrationTick(ctx, key); err != nil {
				t.Error(err)
				return err
			}
			return nil
		}
		if err := s.runChatWorkerTick(ctx, work); err != nil {
			t.Fatal(err)
		}
		if selections.Load() != 1 || calls.Load() != 0 || claims.Load() != 0 {
			t.Fatalf("idle chat tick made %d selections, %d worker calls and %d lease updates", selections.Load(), calls.Load(), claims.Load())
		}
		if err := repo.InitializeChatDomainCursor(ctx, keys[0]); err != nil {
			t.Fatal(err)
		}
		if err := s.runChatWorkerTick(ctx, work); err != nil {
			t.Fatal(err)
		}
		if selections.Load() != 2 || calls.Load() != 1 || claims.Load() != 1 {
			t.Errorf("chat tick after cursor setup made %d total selections, %d worker calls and %d lease updates", selections.Load(), calls.Load(), claims.Load())
		}
	})
}

func TestDeliverySchedulerIdleClonesAndEmailDigests(t *testing.T) {
	t.Setenv("FLOW_ONBOARDING_MCP_DELAY", "0")
	for _, phase := range []string{"warm", "reopened"} {
		t.Run(phase, func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			config.MaxOpenConns = 1
			repo, err := store.OpenDatabase(config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = repo.Close() })
			fixture := resourceAccessScaleFixture(t, repo)
			key, user := fixture.data.Workspace.URLKey, fixture.data.Viewer
			now := time.Now().UTC().Truncate(time.Minute).Add(5 * time.Second)
			later := now.Add(time.Hour)
			err = repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.delivery_scan", "", nil, func(data *domain.Bootstrap) error {
				for i := range 100 {
					data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{
						ID: fmt.Sprintf("desktop-%03d", i), RecipientID: user.ID, Channel: "desktop", Status: "pending", CreatedAt: now, UpdatedAt: now,
					})
				}
				for _, id := range []string{"minute-digest-a", "minute-digest-b", "immediate-email"} {
					data.Notifications = append(data.Notifications, domain.Notification{
						ID: id, RecipientID: user.ID, Title: id, Text: "Scheduler fixture", CreatedAt: now, UpdatedAt: now,
					})
					status := "digest"
					if id == "immediate-email" {
						status = "failed"
					}
					data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{
						ID: id, NotificationID: id, RecipientID: user.ID, Channel: "email", Status: status, NextAttemptAt: &later, CreatedAt: now, UpdatedAt: now,
					})
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			source := repo
			if phase == "reopened" {
				source, err = store.OpenDatabaseContext(t.Context(), config)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = source.Close() })
			}
			mailer, sink := newSinkMailer(t)
			// The tick visits every workspace in the shared dialect database.
			take := func() []parsedMail {
				return slices.DeleteFunc(sink.take(), func(mail parsedMail) bool {
					return mail.header.Get("To") != user.Email
				})
			}
			s := &server{store: source, mailer: mailer}
			tick := func(at time.Time) int64 {
				t.Helper()
				var recoveryReads atomic.Int32
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
					// Bounded reads also bind a size limit before the workspace.
					// The last two arguments repeat it with its immutable ID.
					n := len(args)
					if strings.Contains(query, "kind='delivery'") && n >= 6 && args[n-6] == key && args[n-5] == "delivering" && args[n-3] == "email" && args[n-2] == key {
						recoveryReads.Add(1)
					}
				})
				before := store.WorkspaceMetadataClonesForTesting()
				if err := s.processDueDeliveries(ctx, at); err != nil {
					t.Fatal(err)
				}
				var want int32
				if at.Equal(now) || at.Equal(later) {
					want = 1
				}
				if got := recoveryReads.Load(); got != want {
					t.Errorf("mail recovery reads at %v = %d, want %d", at, got, want)
				}
				return store.WorkspaceMetadataClonesForTesting() - before
			}
			for _, at := range []time.Time{now, now.Add(5 * time.Second)} {
				clones := tick(at)
				t.Logf("idle delivery tick cloned workspace metadata %d times", clones)
				if clones != 0 {
					t.Errorf("idle delivery tick cloned workspace metadata %d times, want 0", clones)
				}
			}
			if messages := take(); len(messages) != 0 {
				t.Fatalf("idle tick sent %v", subjectsTo(t, messages, user.Email))
			}
			s.mailer = nil
			if clones := tick(later); clones != 0 {
				t.Fatalf("tick without mailer cloned workspace metadata %d times", clones)
			}
			effects := scaleHotDeliveryEffects(t, repo, key)
			for _, id := range []string{"minute-digest-a", "minute-digest-b"} {
				if row := effects[id].([]any); row[3] != "digest" || row[4] != 0 || row[8] != time.Hour {
					t.Fatalf("digest without a mailer changed: %v", row)
				}
			}
			s.mailer = mailer
			tick(later.Add(5 * time.Second))
			messages := take()
			if len(messages) != 2 {
				t.Fatalf("tick with mailer sent %d messages, want one immediate and one digest", len(messages))
			}
			if mailSubject(t, messages[0]) != "immediate-email" || mailSubject(t, messages[1]) != "Flow: 2 notifications" ||
				!strings.Contains(messages[1].text, "minute-digest-a") || !strings.Contains(messages[1].text, "minute-digest-b") {
				t.Fatal("immediate email or grouped digest had unexpected content")
			}
			if clones := tick(later.Add(10 * time.Second)); clones != 0 {
				t.Errorf("after delivery cloned workspace metadata %d times", clones)
			}
			if messages := take(); len(messages) != 0 {
				t.Fatalf("tick resent %d messages", len(messages))
			}
			effects = scaleHotDeliveryEffects(t, repo, key)
			if row := effects["immediate-email"].([]any); row[3] != "delivered" || row[4] != 2 || row[6] != true || row[7] != false {
				t.Fatalf("immediate retry not marked delivered: %v", row)
			}
			for _, id := range []string{"minute-digest-a", "minute-digest-b"} {
				if row := effects[id].([]any); row[3] != "delivered" || row[4] != 1 || row[6] != true || row[7] != false {
					t.Fatalf("digest not marked delivered: %v", row)
				}
			}
			for i := range 100 {
				if row := effects[fmt.Sprintf("desktop-%03d", i)].([]any); row[3] != "pending" || row[4] != 0 || row[7] != false {
					t.Fatalf("desktop delivery no longer waiting for client: %v", row)
				}
			}
		})
	}
}

func TestDeliverySchedulerProcessesDueEmailAndHonorsBackoff(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	bootstrap := repository.Bootstrap()
	now := time.Now().UTC()
	due, future, pending := now.Add(-time.Minute), now.Add(time.Hour), "delivery_pending"
	err = repository.MutateWorkspace(workspaceFixtureContext(t.Context()), bootstrap.Workspace.URLKey, "test.delivery_scheduler", "deliveries", nil, func(data *domain.Bootstrap) error {
		data.NotificationDeliveries = []domain.NotificationDelivery{
			{ID: "delivery_due", RecipientID: data.Viewer.ID, Channel: "email", Status: "failed", NextAttemptAt: &due, CreatedAt: now, UpdatedAt: now},
			{ID: "delivery_future", RecipientID: data.Viewer.ID, Channel: "email", Status: "failed", NextAttemptAt: &future, CreatedAt: now, UpdatedAt: now},
			{ID: pending, RecipientID: data.Viewer.ID, Channel: "email", Status: "pending", CreatedAt: now, UpdatedAt: now},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: repository, realtime: newRealtimeHub()}
	if err := s.processDueDeliveries(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	updated, _ := repository.BootstrapFor(bootstrap.Workspace.URLKey)
	status := map[string]domain.NotificationDelivery{}
	for _, delivery := range updated.NotificationDeliveries {
		status[delivery.ID] = delivery
	}
	if status["delivery_due"].Status != "pending-disabled" || status["delivery_due"].Attempts != 1 {
		t.Fatalf("due delivery = %#v", status["delivery_due"])
	}
	if status[pending].Status != "pending-disabled" || status[pending].Attempts != 1 {
		t.Fatalf("pending delivery = %#v", status[pending])
	}
	if status["delivery_future"].Status != "failed" || status["delivery_future"].Attempts != 0 {
		t.Fatalf("future delivery = %#v", status["delivery_future"])
	}
}

func TestDeliverySchedulerContinuesAfterImportError(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ctx := workspaceFixtureContext(t.Context())
	first := f.data.Workspace.URLKey
	other, err := repo.CreateWorkspace(store.ContextWithActor(ctx, f.data.Viewer), "Other", first+"-other", "us")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)
	keys := []string{first, other.Workspace.URLKey}
	now := time.Now().UTC()
	old := now.Add(-time.Hour)
	for _, key := range keys {
		if err := repo.MutateWorkspace(ctx, key, "test.delivery_scheduler", "", nil, func(data *domain.Bootstrap) error {
			if key == first {
				for _, id := range []string{"import_old", "import_second"} {
					data.ImportJobs = append(data.ImportJobs, domain.ImportJob{ID: id, UserID: f.data.Viewer.ID, Status: "running", CreatedAt: old, UpdatedAt: old})
				}
			}
			for i, at := range []time.Time{old, now} {
				data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{
					ID: fmt.Sprintf("delivery_%d", i), RecipientID: f.data.Viewer.ID, Channel: "email", Status: "delivering", CreatedAt: at, UpdatedAt: at,
				})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), keys...)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: view, authDisabled: true}
	cleanupTestServer(t, s)
	injected := errors.New("import commit failed")
	var fail atomic.Bool
	view.SetWriteCommitForTesting(t, true, func() error {
		if fail.Swap(false) {
			return injected
		}
		return nil
	}, nil, false)
	for pass, want := range [][2]string{{"running", "running"}, {"running", "failed"}, {"failed", "failed"}} {
		if pass > 0 {
			// Each tick adds a later key. The first failed write must still
			// be retried after the last job present at the start of the sweep.
			if err := view.MutateWorkspace(store.WithMetadataFields(ctx, "importJobs"), first, "test.delivery_scheduler", "", nil, func(data *domain.Bootstrap) error {
				data.ImportJobs = append(data.ImportJobs, domain.ImportJob{
					ID: fmt.Sprintf("import_tail_%d", pass), UserID: f.data.Viewer.ID, Status: "running", CreatedAt: now, UpdatedAt: now,
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		tick := store.WithColdWork(t.Context(), "delivery-scheduler")
		if pass == 0 {
			tick = store.WithSQLStatementObserver(tick, func(query string) {
				if strings.Contains(query, "field='importJobs' AND record_key=?") {
					fail.Store(true)
				}
			})
		}
		at := now.Add(time.Duration(pass) * 2 * time.Minute)
		err := s.processDueDeliveries(tick, at)
		if (pass == 0 && !errors.Is(err, injected)) || (pass > 0 && err != nil) {
			t.Fatalf("pass %d: %v", pass, err)
		}
		for i, id := range []string{"import_old", "import_second"} {
			job, err := view.HydrateWorkspaceMetadata(ctx, first, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "importJobs", ID: id}}})
			if err != nil || len(job.Data.ImportJobs) != 1 || job.Data.ImportJobs[0].Status != want[i] {
				t.Fatalf("pass %d: expected %s %s, got %v, %v", pass, id, want[i], job.Data.ImportJobs, err)
			}
		}
		for _, key := range keys {
			read, err := view.BeginDueNotificationDeliveryRead(ctx, key, store.NotificationDeliverySelection{Channel: "email", Statuses: []string{"failed"}}, at)
			if err != nil {
				t.Fatal(err)
			}
			count := len(read.Deliveries)
			read.Close()
			if count != min(pass+1, 2) {
				t.Fatalf("pass %d: %s recovered %d mail deliveries, want %d", pass, key, count, min(pass+1, 2))
			}
		}
	}
}

func TestDeliverySchedulerStopsGracefully(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	s := &server{store: repository, realtime: newRealtimeHub(), deliverySchedulerInterval: time.Hour}
	cleanupTestServer(t, s)
	s.startDeliveryScheduler()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := s.stopDeliveryScheduler(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestDueDeliveryIDsRespectsNextAttemptAndLimit(t *testing.T) {
	now := time.Now().UTC()
	due, future := now.Add(-time.Second), now.Add(time.Hour)
	ids := dueDeliveryIDs([]domain.IntegrationDelivery{{ID: "pending", Status: "pending"}, {ID: "due", Status: "failed", NextAttemptAt: &due}, {ID: "future", Status: "failed", NextAttemptAt: &future}, {ID: "limited", Status: "pending", Attempts: 8}}, now)
	if len(ids) != 2 || ids[0] != "due" || ids[1] != "pending" {
		t.Fatalf("due ids = %#v", ids)
	}
}

func TestChatWorkerDoesNotBlockDeliverySweeps(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	s := &server{store: repository, realtime: newRealtimeHub()}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var mu sync.Mutex
	active, peak := 0, 0
	started := make(chan struct{}, 16)
	blocked := func(ctx context.Context, _ string) error {
		mu.Lock()
		active++
		peak = max(peak, active)
		mu.Unlock()
		started <- struct{}{}
		<-ctx.Done()
		mu.Lock()
		active--
		mu.Unlock()
		return ctx.Err()
	}
	keys := make([]string, chatWorkerConcurrency*2)
	for index := range keys {
		keys[index] = fmt.Sprintf("workspace-%d", index)
	}
	finished := make(chan struct{})
	go func() {
		s.sweepChatIntegrations(ctx, keys, blocked)
		close(finished)
	}()
	for range chatWorkerConcurrency {
		<-started
	}
	sweep := make(chan error, 1)
	go func() { sweep <- s.processDueDeliveries(t.Context(), time.Now().UTC()) }()
	select {
	case err := <-sweep:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delivery sweep waited for slow chat platform calls")
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("chat sweep ignored shutdown")
	}
	if peak > chatWorkerConcurrency {
		t.Fatalf("chat sweep ran %d workspaces at once; limit is %d", peak, chatWorkerConcurrency)
	}
}

func TestImportRecoveryIdleSweep(t *testing.T) {
	repo := scaleServerStore(t)
	f := resourceAccessScaleFixture(t, repo)
	ctx := store.ContextWithActor(t.Context(), f.data.Viewer)
	now := time.Now().UTC().Truncate(10 * time.Minute).Add(7 * time.Minute)
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), f.data.Workspace.URLKey, "test.imports", "", nil, func(data *domain.Bootstrap) error {
		for i := range 65 {
			data.ImportJobs = append(data.ImportJobs, domain.ImportJob{
				ID: fmt.Sprintf("completed_%03d", i), UserID: f.data.Viewer.ID, Status: "completed", CreatedAt: now, UpdatedAt: now,
			})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// One view only: a second view of the same workspaces would start from a
	// store that never saw what the first one wrote.
	const size = 50
	for len(f.resources.workspaces) < size {
		key := fmt.Sprintf("%s-idle-%d", f.data.Workspace.URLKey, len(f.resources.workspaces))
		if _, err := repo.CreateWorkspace(ctx, "Idle", key, "us"); err != nil {
			t.Fatal(err)
		}
		f.resources.workspaces = append(f.resources.workspaces, key)
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.resources.workspaces...)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: view, authDisabled: true}
	cleanupTestServer(t, s)
	// Start at minute seven. Interrupt page two at eight, resume at nine
	// and start a new sweep at eleven after missing ten.
	for minute, want := range []int{size, 1, 1, size, 1, 0} {
		at := now.Add(time.Duration(minute) * time.Minute)
		if minute >= 3 {
			at = at.Add(time.Minute)
		}
		var statements atomic.Int32
		tick, cancel := context.WithCancel(t.Context())
		tick = store.WithSQLStatementObserver(tick, func(query string) {
			if strings.Contains(query, "workspace_metadata_records") && strings.Contains(query, "'importJobs'") {
				if !strings.Contains(query, "ORDER BY j.record_key LIMIT 64") || strings.Contains(query, "EXISTS") {
					t.Errorf("expected one bounded import page, got %s", query)
				}
				statements.Add(1)
				if minute == 1 {
					cancel()
				}
			}
		})
		err := s.processDueDeliveries(store.WithColdWork(tick, "delivery-scheduler"), at)
		cancel()
		if minute == 1 && !errors.Is(err, context.Canceled) || minute != 1 && err != nil {
			t.Fatalf("at %v: %v", at, err)
		}
		if got := statements.Load(); int(got) != want {
			t.Errorf("%d workspaces at %v: got %d import reads, want %d", size, at, got, want)
		}
	}
}
