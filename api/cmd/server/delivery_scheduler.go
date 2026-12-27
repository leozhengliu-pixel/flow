package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"maps"
	"slices"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const defaultDeliverySchedulerInterval = 5 * time.Second

func (s *server) startDeliveryScheduler() {
	if !s.deliverySchedulerStarted.CompareAndSwap(false, true) {
		return
	}
	interval := s.deliverySchedulerInterval
	if interval <= 0 {
		interval = defaultDeliverySchedulerInterval
	}
	// Delivery ticks reach COLD consumers (chat integration ticks, DM reply
	// jobs): with bounded metadata on they run COLD per operation.
	ctx, cancel := context.WithCancel(store.WithColdWork(s.backgroundWork().serving, "delivery-scheduler"))
	done := make(chan struct{})
	s.deliverySchedulerMu.Lock()
	s.deliverySchedulerCancel, s.deliverySchedulerDone = cancel, done
	s.deliverySchedulerMu.Unlock()
	if !s.goWorker(func(context.Context) {
		defer close(done)
		// Chat platform calls can be slow; they run in their own loop so
		// they never delay webhook, email or settings sweeps.
		chatDone := make(chan struct{})
		go func() {
			defer close(chatDone)
			s.runChatWorkerLoop(ctx, interval, s.processChatIntegrationTick)
		}()
		defer func() { cancel(); <-chatDone }()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.runDeliverySchedulerTick(ctx); err != nil && !errors.Is(err, context.Canceled) {
					log.Printf("Delivery scheduler: %v", err)
				}
			}
		}
	}) {
		cancel()
		close(done)
	}
}

func (s *server) stopDeliveryScheduler(ctx context.Context) error {
	s.deliverySchedulerMu.Lock()
	cancel, done := s.deliverySchedulerCancel, s.deliverySchedulerDone
	s.deliverySchedulerMu.Unlock()
	if cancel == nil || done == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Check the catalog outside the owner lock and leave replacements alone.
func pruneAbsent[V comparable](mu *sync.Mutex, entries *map[string]V, absent func(string) bool, remove func(string)) {
	mu.Lock()
	candidates := maps.Clone(*entries)
	mu.Unlock()
	for key, previous := range candidates {
		if absent(key) {
			mu.Lock()
			if current, ok := (*entries)[key]; ok && current == previous {
				remove(key)
			}
			mu.Unlock()
		}
	}
}

// Every replica retires local state, even when another owns the delivery pass.
func (s *server) pruneWorkspaceState() {
	s.deliverySchedulerMu.Lock()
	for key, value := range s.webhookReconciles.Range {
		item := value.(*applicationReconcile)
		if !item.waiting.Load() && time.Since(item.started) >= applicationMemberPause {
			s.webhookReconciles.Delete(key)
		}
	}
	s.deliverySchedulerMu.Unlock()
	s.pruneAbsentWorkspaceState(s.store.WorkspaceAbsent)
}

func (s *server) pruneAbsentWorkspaceState(absent func(string) bool) {
	v := &s.workspaceVersions
	pruneAbsent(&v.mu, &v.applied, absent, func(key string) { delete(v.applied, key) })
	for key, previous := range s.coverageLogs.Range {
		if absent(key.([2]string)[1]) {
			s.coverageLogs.CompareAndDelete(key, previous)
		}
	}
	for _, entries := range []*sync.Map{&s.triageRecoveryCursor, &s.recurringNormalized} {
		for key, previous := range entries.Range {
			if absent(key.(string)) {
				entries.CompareAndDelete(key, previous)
			}
		}
	}
	h := s.realtime
	if h == nil {
		return
	}
	pruneAbsent(&h.rules.mu, &h.rules.entries, absent, func(key string) {
		select {
		case <-h.rules.entries[key].ready:
			delete(h.rules.entries, key)
		default:
		}
	})
	now := time.Now()
	h.presenceMu.Lock()
	maps.DeleteFunc(h.presenceCleanups, func(_ string, last time.Time) bool { return now.Sub(last) > presenceTTL })
	maps.DeleteFunc(h.presenceBroadcasts, func(_ string, b *presenceBroadcastState) bool {
		return b.timer == nil && now.Sub(b.last) > max(presenceTTL, h.presenceInterval)
	})
	h.presenceMu.Unlock()
	pruneAbsent(&h.mu, &h.order, absent, func(key string) {
		if len(h.subscribers[key]) == 0 && len(h.sockets[key]) == 0 {
			h.clearReplayLocked(key)
		}
	})
	pruneAbsent(&h.mu, &h.presenceSignatures, absent, func(key string) {
		if len(h.subscribers[key]) == 0 {
			delete(h.presenceSignatures, key)
		}
	})
	// Active streams expire clients on heartbeat and publish the change.
	h.mu.Lock()
	keys := slices.Collect(maps.Keys(h.presence))
	history := maps.Clone(h.history)
	h.mu.Unlock()
	for key, old := range history {
		if len(old) > 0 && absent(key) {
			h.mu.Lock()
			if current := h.history[key]; len(current) == len(old) && &current[0] == &old[0] &&
				h.order[key] == nil && len(h.subscribers[key]) == 0 && len(h.sockets[key]) == 0 {
				h.clearReplayLocked(key)
			}
			h.mu.Unlock()
		}
	}
	for _, key := range keys {
		h.mu.Lock()
		roster := h.presence[key]
		if len(h.subscribers[key]) == 0 {
			maps.DeleteFunc(roster, func(_ string, p domain.Presence) bool { return now.Sub(p.LastSeenAt) > presenceTTL })
			if len(roster) == 0 {
				delete(h.presence, key)
			}
		}
		h.mu.Unlock()
	}
}

func expireMemberDirectory(key, entry any, now time.Time) {
	if now.Sub(entry.(*cachedMemberDirectory).loadedAt) >= memberDirectoryTTL {
		memberDirectories.CompareAndDelete(key, entry)
	}
}

func (s *server) runDeliverySchedulerTick(ctx context.Context) error {
	now := time.Now()
	if last := s.workspaceLastSweep.Load(); now.Unix()-last >= 60 && s.workspaceLastSweep.CompareAndSwap(last, now.Unix()) {
		s.pruneWorkspaceState()
	}
	s.applicationGrants.expire(now)
	for key, entry := range memberDirectories.Range {
		expireMemberDirectory(key, entry, now)
	}
	for key, at := range s.triageUpgrades.Range {
		if now.Sub(at.(time.Time)) >= triageAIUpgradeRetry {
			s.triageUpgrades.CompareAndDelete(key, at)
		}
	}
	loopGuards.mu.Lock()
	maps.DeleteFunc(loopGuards.recent, func(_ string, at time.Time) bool { return !loopEventCooling(true, now, at) })
	loopGuards.mu.Unlock()
	chatJSAPITickets.Lock()
	maps.DeleteFunc(chatJSAPITickets.items, func(_ string, t chatCachedToken) bool { return !now.Before(t.ExpiresAt) })
	chatJSAPITickets.Unlock()
	run := func() error { return s.processDueDeliveries(ctx, time.Now().UTC()) }
	if s.coordinator == nil {
		return run()
	}
	_, err := s.coordinator.WithLeaderLock(ctx, "delivery-scheduler", run)
	return err
}

// Allow time for worker shutdown after the import deadline.
const importRecoveryTimeout = importTimeout + 5*time.Minute

func (s *server) processDueDeliveries(ctx context.Context, now time.Time) error {
	minute := now.Unix() / 60
	lastMinute := s.settingsLastSweep.Swap(minute)
	sweepSettings := lastMinute != minute
	s.processDueWebhookDeliveries(ctx, now)
	if sweepSettings {
		if err := s.store.LoadMissingWorkspaces(ctx); err == nil {
			s.reconcileApplicationWebhookBatch(ctx, s.store.WorkspaceKeys(), false, true)
		}
		s.sendDueOnboardingEmails(ctx, now)
		if err := s.store.PurgeChatHistory(ctx, now); err != nil {
			log.Printf("Chat history retention: %v", err)
		}
	}
	var sweepErr error
	keys := s.store.WorkspaceKeys()
	var cursors, nextCursors map[string]*store.ImportRecoveryCursor
	// The first tick after startup also runs the minute pass.
	if sweepSettings {
		if current := s.importCursors.Load(); current != nil {
			cursors = *current
		}
		nextCursors = make(map[string]*store.ImportRecoveryCursor)
		jobs, next, err := s.store.DueExports(ctx, keys, now.Add(-2*time.Minute), s.exportCursor.Load())
		if err != nil {
			sweepErr = err
		} else {
			s.exportCursor.Store(next)
			for _, job := range jobs {
				s.runExport(ctx, job, true)
			}
		}
	}
	startImports := cursors == nil || lastMinute/10 != minute/10
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.sweepAppUserNotifications(ctx, key, now)
		if sweepSettings {
			before, next := now.Add(-importRecoveryTimeout), cursors[key]
			if startImports || next != nil && next.Due(before) {
				var err error
				next, err = s.store.FailInterruptedImport(ctx, key, before, next)
				if err != nil && !s.skipUncoveredWorkspace("Delivery scheduler", key, err) {
					sweepErr = errors.Join(sweepErr, err)
				}
			}
			if next != nil {
				nextCursors[key] = next
			}
			if err := s.recoverNotificationMail(ctx, key, now); err != nil && !s.skipUncoveredWorkspace("Delivery scheduler", key, err) {
				sweepErr = errors.Join(sweepErr, err)
			}
			if err := s.maintainCycleSchedule(ctx, key, now); err != nil && !s.skipUncoveredWorkspace("Cycle maintenance", key, err) {
				sweepErr = errors.Join(sweepErr, err)
			}
			if err := s.maintainAdvancedSchedulesAt(ctx, key, now); err != nil && !s.skipUncoveredWorkspace("Advanced schedules", key, err) {
				sweepErr = errors.Join(sweepErr, err)
			}
			s.sweepIssueSLAWebhooks(ctx, key, now)
			if err := s.maintainTeamSettings(ctx, key, now); err != nil {
				if !s.skipUncoveredWorkspace("Delivery scheduler", key, err) {
					sweepErr = errors.Join(sweepErr, err)
				}
				continue
			}
			if err := s.preparePulseSummaries(ctx, key, now); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if s.skipUncoveredWorkspace("Delivery scheduler", key, err) {
					continue
				}
				sweepErr = errors.Join(sweepErr, err)
			}
			s.runDueLoops(key, now)
			s.rotateDueGitLabTokens(ctx, key, now)
			if err := s.purgeExpiredTeams(ctx, key, now); err != nil {
				log.Printf("Team purge workspace=%s: %v", key, err)
			}
		}
		if err := s.prepareDueNotificationDeliveries(ctx, key, now); err != nil {
			if !s.skipUncoveredWorkspace("Delivery scheduler", key, err) {
				sweepErr = errors.Join(sweepErr, err)
			}
			continue
		}
		s.streamAuditLog(ctx, key, now)
		s.dispatchNotificationEmails(ctx, key)
		s.dispatchChatNotifications(ctx, key)
		s.dispatchNotificationDigests(ctx, key, now)
		err := s.store.DueIntegrationDeliveryIDs(ctx, key, now, func(id string) error {
			if _, err := s.processIntegrationDeliveryAt(ctx, key, id, now); err != nil && !errors.Is(err, errConflict) && !errors.Is(err, context.Canceled) {
				log.Printf("Integration delivery workspace=%s id=%s: %v", key, id, err)
			}
			return nil
		})
		if err != nil {
			if !s.skipUncoveredWorkspace("Delivery scheduler", key, err) {
				sweepErr = errors.Join(sweepErr, err)
			}
			continue
		}
		s.coveredWorkspacePassed("Delivery scheduler", key)
	}
	if sweepSettings {
		s.importCursors.Store(&nextCursors)
	}
	return sweepErr
}

const (
	chatWorkerConcurrency = 4
	chatWorkspaceTimeout  = 15 * time.Second
)

func (s *server) runChatWorkerLoop(ctx context.Context, interval time.Duration, tick func(context.Context, string) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.runChatWorkerTick(ctx, tick); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("Chat integration scheduler: %v", err)
			}
		}
	}
}

func (s *server) runChatWorkerTick(ctx context.Context, tick func(context.Context, string) error) error {
	keys, err := s.store.ChatWorkerWorkspaceKeys(ctx)
	if err != nil {
		return err
	}
	s.chatInterrupted.Range(func(key, _ any) bool {
		if !slices.Contains(keys, key.(string)) {
			s.chatInterrupted.Delete(key)
		}
		return true
	})
	s.sweepChatIntegrations(ctx, keys, tick)
	return nil
}

// sweepChatIntegrations runs one bounded pass over the selected workspaces. The
// per-workspace database lease (ClaimChatWorker) keeps instances from
// processing the same workspace at once, so no leader lock is needed.
func (s *server) sweepChatIntegrations(ctx context.Context, keys []string, tick func(context.Context, string) error) {
	slots := make(chan struct{}, chatWorkerConcurrency)
	var running sync.WaitGroup
	for _, key := range keys {
		select {
		case <-ctx.Done():
			running.Wait()
			return
		case slots <- struct{}{}:
		}
		running.Add(1)
		go func() {
			defer running.Done()
			defer func() { <-slots }()
			workspaceCtx, cancel := context.WithTimeout(ctx, chatWorkspaceTimeout)
			defer cancel()
			if err := tick(workspaceCtx, key); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				log.Printf("Chat integration workspace=%s: %v", key, err)
			}
		}()
	}
	running.Wait()
}

const mailClaimLifetime = time.Minute

func claimNotificationMail(d *domain.NotificationDelivery) {
	d.Status, d.UpdatedAt = "delivering", time.Now().UTC()
	check := d.UpdatedAt.Add(mailClaimLifetime)
	d.NextAttemptAt, d.DeliveredAt, d.Error = &check, nil, ""
}

// Mail may have arrived even when its result wasn't saved. Keep these
// claims on a separate page so they never crowd out scheduled retries.
func (s *server) recoverNotificationMail(ctx context.Context, key string, now time.Time) error {
	selection := store.NotificationDeliverySelection{Channel: "email", Statuses: []string{"delivering"}, Limit: 64}
	read, err := s.store.BeginDueNotificationDeliveryRead(ctx, key, selection, now)
	if err != nil {
		return err
	}
	defer read.Close()
	ctx = store.WithDeliveryWorkspace(ctx, read.WorkspaceID)
	for _, claim := range read.Deliveries {
		err := s.store.MutateNotificationDeliveryWithRetry(ctx, key, claim.ID, func(current *domain.NotificationDelivery) error {
			if current.Channel != "email" || current.Status != "delivering" || !current.UpdatedAt.Equal(claim.UpdatedAt) ||
				now.Before(current.UpdatedAt.Add(mailClaimLifetime)) {
				return store.ErrNoMutation
			}
			return endPersonalNotice(current, "failed", store.InterruptedDeliveryMessage)
		})
		if err != nil && !errors.Is(err, store.ErrNoMutation) && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

func (s *server) prepareDueNotificationDeliveries(ctx context.Context, key string, now time.Time) error {
	selection := store.NotificationDeliverySelection{Channel: "email", Statuses: []string{"failed"}, ExcludeTerminalFailures: true}
	if s.mailer != nil {
		selection.Statuses = append(selection.Statuses, "pending-disabled")
	}
	var snapshot domain.Bootstrap
	var err error
	if s.store.BoundedMetadataEnabled() {
		selection.ScheduleMail = true
		read, readErr := s.store.BeginDueNotificationDeliveryRead(ctx, key, selection, now)
		if readErr != nil {
			return readErr
		}
		defer read.Close()
		ctx = store.WithDeliveryWorkspace(ctx, read.WorkspaceID)
		snapshot.NotificationDeliveries = read.Deliveries
	} else {
		snapshot, err = s.store.NotificationDeliveries(ctx, key, selection, now)
		ctx = store.WithDeliveryWorkspace(ctx, snapshot.Workspace.ID)
	}
	if err != nil {
		return err
	}
	for _, item := range snapshot.NotificationDeliveries {
		err := s.store.MutateNotificationDelivery(ctx, key, item.ID, func(delivery *domain.NotificationDelivery) error {
			if delivery.Channel != "email" {
				return nil
			}
			dueFailure := delivery.Status == "failed" && delivery.NextAttemptAt != nil && !delivery.NextAttemptAt.After(now)
			deliveryEnabled := delivery.Status == "pending-disabled" && s.mailer != nil && (delivery.NextAttemptAt == nil || !delivery.NextAttemptAt.After(now))
			if !dueFailure && !deliveryEnabled {
				return nil
			}
			delivery.Status, delivery.NextAttemptAt, delivery.UpdatedAt = "pending", nil, now
			return nil
		})
		if err != nil && !errors.Is(err, store.ErrMetadataWorkBudget) {
			return err
		}
	}
	return nil
}

func dueDeliveryIDs(values []domain.IntegrationDelivery, now time.Time) []string {
	result := make([]string, 0)
	for _, delivery := range values {
		if store.IntegrationDeliveryDue(delivery, now) {
			result = append(result, delivery.ID)
		}
	}
	slices.Sort(result)
	return result
}
