package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func scalePulseSummaryCandidates(prefix string, count int, notification bool) []PulseSummaryCandidate {
	end := time.Date(2026, 11, 16, 6, 0, 0, 0, time.UTC)
	result := make([]PulseSummaryCandidate, count)
	for index := range result {
		id := fmt.Sprintf("%s-user-%04d", prefix, index)
		result[index] = PulseSummaryCandidate{UserID: id, Schedule: "daily", End: end}
		if notification {
			result[index].Notification = &domain.Notification{
				ID: fmt.Sprintf("pulse_%s_%d", id, end.Unix()), RecipientID: id, Type: "pulseSummary", SourceType: "pulse", SourceID: end.Format(time.RFC3339),
				Category: "pulse", OccurrenceCount: 2, Title: "Daily Pulse", Text: "Complete summary", Actor: domain.User{ID: "flow", Name: "Flow", DisplayName: "Flow"},
				CreatedAt: end.Add(4 * time.Hour), UpdatedAt: end.Add(4 * time.Hour),
				Payload: &domain.NotificationPayload{Schedule: "daily", WindowEnd: &end, Total: 2,
					UpdateIDs: []string{"first", "second"}, Updates: []domain.PulseUpdateRef{{ID: "first", Kind: "project", SourceID: "source", Source: "Complete source", At: end.Add(-time.Hour)}}},
			}
		}
	}
	return result
}

func scalePulseSummaryPrepare(input PulseSummaryDispatchInput) (PulseSummaryDispatch, error) {
	prefs := input.Preferences
	if !input.HasPreferences {
		prefs.Inbox.Enabled, prefs.Email.Enabled, prefs.Desktop.Enabled = true, true, true
		prefs.EmailFormat = "digest"
	}
	category := func(channel domain.NotificationChannelPreferences) bool {
		enabled, exists := channel.Categories["pulse"]
		return channel.Enabled && (!exists || enabled)
	}
	result := PulseSummaryDispatch{Send: category(prefs.Inbox)}
	if !result.Send {
		return result, nil
	}
	appendDelivery := func(channel, status string) {
		item := domain.NotificationDelivery{
			ID: "delivery_" + input.Notification.ID + "_" + channel, NotificationID: input.Notification.ID, RecipientID: input.Notification.RecipientID,
			Channel: channel, Status: status, CreatedAt: input.Notification.UpdatedAt, UpdatedAt: input.Notification.UpdatedAt,
		}
		if status == "digest" {
			due := input.Notification.UpdatedAt.Add(time.Hour)
			item.NextAttemptAt = &due
		}
		result.Deliveries = append(result.Deliveries, item)
	}
	if category(prefs.Email) {
		status := "pending"
		if prefs.EmailFormat == "digest" {
			status = "digest"
		}
		appendDelivery("email", status)
	}
	if category(prefs.Desktop) {
		appendDelivery("desktop", "pending")
	}
	if prefs.Chat != nil && category(*prefs.Chat) {
		appendDelivery("chat", "pending")
	}
	if input.PushEnabled && category(prefs.Desktop) {
		appendDelivery("push", "pending")
	}
	return result, nil
}

func scalePulseSummarySeed(t *testing.T, f scaleFixture, candidates []PulseSummaryCandidate, cursorCount int) {
	t.Helper()
	ctx := WithColdWork(t.Context(), "workspace fixture")
	err := f.MutateWorkspace(WithMetadataFields(ctx, "workspaceSettings", "settings", "userSettings", "notificationPreferences", "pushSubscriptions", "projects"),
		f.data.Workspace.URLKey, "pulse.summary_scheduled", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.FeatureFlags["pulse"] = true
			data.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule = "daily"
			cursors := map[string]time.Time{}
			for index := 0; index < cursorCount; index++ {
				cursors[fmt.Sprintf("retained-user-%08d", index)] = candidates[0].End.Add(-24 * time.Hour)
			}
			data.Settings["pulseDeliveryCursors"] = cursors
			data.Settings["summary-unrelated"] = strings.Repeat("unrelated settings ", 40000)
			data.Projects = append(data.Projects, domain.Project{ID: "summary-unrelated", Description: strings.Repeat("unrelated project ", 40000)})
			for _, candidate := range candidates {
				data.UserSettings[candidate.UserID] = domain.UserSettings{UserID: candidate.UserID, PulseSchedule: "default", AgentInstructions: strings.Repeat("ignored ", 1000)}
			}
			if len(candidates) > 1 {
				data.NotificationPreferences[candidates[0].UserID] = domain.NotificationPreferences{
					UserID: "different-native-map-key", Inbox: domain.NotificationChannelPreferences{Enabled: true},
					Email:   domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{}},
					Desktop: domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{"pulse": true, "unrelated": false}},
					Chat:    &domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{}}, EmailFormat: "immediate",
				}
				data.PushSubscriptions = append(data.PushSubscriptions, domain.PushSubscription{ID: "summary-push", UserID: candidates[0].UserID, Enabled: true, Endpoint: strings.Repeat("ignored endpoint ", 40000)})
			}
			data.Notifications = append(data.Notifications, domain.Notification{
				ID: "summary-unrelated-notification", RecipientID: "summary-unrelated-user", Actor: domain.User{ID: "flow"}, Title: "Retained", Text: strings.Repeat("unrelated content ", 40000),
				CreatedAt: candidates[0].End.Add(-48 * time.Hour), UpdatedAt: candidates[0].End.Add(-48 * time.Hour),
			})
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
}

func scalePulseSummaryLegacy(ctx context.Context, f *SQLiteStore, workspace string, candidates []PulseSummaryCandidate, prepare func(PulseSummaryDispatchInput) (PulseSummaryDispatch, error)) error {
	ctx = WithColdWork(ctx, "Pulse compatibility fixture")
	ctx = WithMetadataFields(ctx, "settings", "workspaceSettings", "userSettings", "notificationPreferences", "pushSubscriptions")
	return f.MutateWorkspace(ctx, workspace, "pulse.summary_scheduled", "", nil, func(data *domain.Bootstrap) error {
		if enabled, configured := data.WorkspaceSettings.FeatureFlags["pulse"]; configured && !enabled {
			return ErrNoMutation
		}
		current := map[string]time.Time{}
		raw, _ := json.Marshal(data.Settings["pulseDeliveryCursors"])
		_ = json.Unmarshal(raw, &current)
		if current == nil {
			current = map[string]time.Time{}
		}
		changed := false
		for _, candidate := range candidates {
			if !current[candidate.UserID].Before(candidate.End) {
				continue
			}
			schedule := data.UserSettings[candidate.UserID].PulseSchedule
			if schedule == "" || schedule == "default" {
				schedule = data.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule
			}
			if schedule != candidate.Schedule {
				continue
			}
			if candidate.Notification != nil {
				prefs, found := data.NotificationPreferences[candidate.UserID]
				push := false
				for _, subscription := range data.PushSubscriptions {
					push = push || subscription.UserID == candidate.UserID && subscription.Enabled
				}
				dispatch, err := prepare(PulseSummaryDispatchInput{Notification: *candidate.Notification, Preferences: prefs, HasPreferences: found, PushEnabled: push})
				if err != nil {
					return err
				}
				if dispatch.Send {
					data.Notifications = append(data.Notifications, *candidate.Notification)
					data.NotificationDeliveries = append(data.NotificationDeliveries, dispatch.Deliveries...)
				}
			}
			current[candidate.UserID] = candidate.End
			changed = true
		}
		if !changed {
			return ErrNoMutation
		}
		if data.Settings == nil {
			data.Settings = map[string]any{}
		}
		data.Settings["pulseDeliveryCursors"] = current
		return nil
	})
}

func scalePulseSummaryRows(t *testing.T, f scaleFixture) []string {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), `SELECT kind,id,data,owner_id,parent_id,status,next_attempt_at FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,id`, f.data.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var kind, id, owner, parent, status, next string
		var raw []byte
		if err := rows.Scan(&kind, &id, &raw, &owner, &parent, &status, &next); err != nil {
			t.Fatal(err)
		}
		value, _ := json.Marshal([]any{kind, id, json.RawMessage(raw), owner, parent, status, next})
		result = append(result, string(value))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func scalePulseSummaryCursor(t *testing.T, repo *SQLiteStore, workspace string) []byte {
	t.Helper()
	var raw []byte
	if err := repo.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='settings' AND record_key='pulseDeliveryCursors'`, workspace).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestWritePulseSummaryRowsAcrossBatches(t *testing.T) {
	f := journalScaleDatabase(t)
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const count = contentRecordWriteBatchSize/2 + 1
	notifications := make([]domain.Notification, 0, count)
	deliveries := make([]domain.NotificationDelivery, 0, count)
	for _, candidate := range scalePulseSummaryCandidates("batch", count, true) {
		notifications = append(notifications, *candidate.Notification)
		deliveries = append(deliveries, domain.NotificationDelivery{
			ID: "delivery_" + candidate.Notification.ID, NotificationID: candidate.Notification.ID,
			RecipientID: candidate.UserID, Channel: "desktop", Status: "pending",
			CreatedAt: candidate.Notification.CreatedAt, UpdatedAt: candidate.Notification.UpdatedAt,
		})
	}
	workspace := f.data.Workspace.URLKey
	if _, err := writePulseSummaryRows(t.Context(), tx, workspace, notifications, deliveries); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"notification", "delivery"} {
		var got int
		err := tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind=?`, workspace, kind).Scan(&got)
		if err != nil || got != count {
			t.Fatalf("%s rows = %d, want %d (err %v)", kind, got, count, err)
		}
	}
	if len(tx.signals) != count {
		t.Fatalf("notification signals = %d, want %d", len(tx.signals), count)
	}
}

func TestScalePulseSummaryWriterDifferential(t *testing.T) {
	candidates := scalePulseSummaryCandidates(idgen.New("summary-differential-"), 4, true)
	candidates[3].Notification = nil
	var outcomes []any
	for _, mode := range []string{"legacy", "warm", "reloaded"} {
		bounded := mode != "legacy"
		f := journalScaleDatabase(t)
		scalePulseSummarySeed(t, f, candidates, 2)
		workspace := f.data.Workspace.URLKey
		repo := f.SQLiteStore
		if bounded {
			var err error
			repo, err = f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer repo.releaseMetadataLogicalSources()
			if mode == "reloaded" {
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
		}
		var effects []string
		repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
			value, _ := json.Marshal([]any{"webhook", event.Type, event.AggregateID, event.Payload, event.PreviousValues, event.Snapshot})
			effects = append(effects, string(value))
		})
		captureRealtime := func(_ string, event domain.RealtimeEvent) {
			value, _ := json.Marshal([]any{"realtime", event.Type, event.AggregateID, event.Payload})
			effects = append(effects, string(value))
		}
		// Commit hooks publish notification signals through the SQL owner's
		// sink; the bounded view publishes the summary event itself.
		f.SetRealtimeSink(captureRealtime)
		repo.SetRealtimeSink(captureRealtime)
		var err error
		if bounded {
			err = repo.CommitPulseSummaries(t.Context(), workspace, candidates, scalePulseSummaryPrepare)
		} else {
			err = scalePulseSummaryLegacy(t.Context(), repo, workspace, candidates, scalePulseSummaryPrepare)
		}
		if err != nil {
			t.Fatal("summary write failed", bounded, err)
		}
		firstEffects := len(effects)
		if bounded {
			err = repo.CommitPulseSummaries(t.Context(), workspace, candidates, scalePulseSummaryPrepare)
		} else {
			err = scalePulseSummaryLegacy(t.Context(), repo, workspace, candidates, scalePulseSummaryPrepare)
		}
		if err != nil || len(effects) != firstEffects || firstEffects != 5 {
			t.Fatal("repeat tick published or failed", bounded, err, firstEffects, len(effects))
		}
		cursorOnly := candidates[3]
		cursorOnly.End = cursorOnly.End.AddDate(0, 0, 1)
		head, err := repo.WorkspaceChangeHead(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		if bounded {
			err = repo.CommitPulseSummaries(t.Context(), workspace, []PulseSummaryCandidate{cursorOnly}, scalePulseSummaryPrepare)
		} else {
			err = scalePulseSummaryLegacy(t.Context(), repo, workspace, []PulseSummaryCandidate{cursorOnly}, scalePulseSummaryPrepare)
		}
		if err != nil {
			t.Fatal("cursor advance failed", err)
		}
		if after, err := repo.WorkspaceChangeHead(t.Context(), workspace); err != nil || after != head || len(effects) != firstEffects {
			t.Fatalf("cursor-only tick %s changed head %d -> %d or published effects %d -> %d: %v", mode, head, after, firstEffects, len(effects), err)
		}
		var cursors map[string]time.Time
		if err := json.Unmarshal(scalePulseSummaryCursor(t, repo, workspace), &cursors); err != nil || !cursors[cursorOnly.UserID].Equal(cursorOnly.End) {
			t.Fatalf("cursor-only tick %s stored %v, want %v: %v", mode, cursors[cursorOnly.UserID], cursorOnly.End, err)
		}
		var states []NotificationState
		for _, candidate := range candidates {
			state, err := f.NotificationState(t.Context(), workspace, candidate.UserID)
			if err != nil {
				t.Fatal(err)
			}
			states = append(states, state)
		}
		var audit int
		if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_events WHERE workspace_id=?`, f.data.Workspace.ID).Scan(&audit); err != nil {
			t.Fatal(err)
		}
		outcomes = append(outcomes, []any{scalePulseSummaryRows(t, f), string(scalePulseSummaryCursor(t, repo, workspace)), effects, states, audit})
		if bounded {
			if repo.metadataResidency.work.used != 0 || repo.WorkspaceMetadataDecodes() != 0 {
				t.Fatal("bounded writer leaked work or hydrated workspace")
			}
			read, found, err := repo.BeginPulseScheduleRead(t.Context(), workspace)
			if err != nil || !found {
				t.Fatal(found, err)
			}
			if err := read.LoadSchedule(t.Context()); err != nil {
				t.Fatal(err)
			}
			actual, _ := json.Marshal(read.Snapshot.Settings["pulseDeliveryCursors"])
			if !bytes.Equal(actual, scalePulseSummaryCursor(t, repo, workspace)) {
				t.Fatal("committed cursor source is stale")
			}
			read.Close()
		}
	}
	for index := 1; index < len(outcomes); index++ {
		if !reflect.DeepEqual(outcomes[0], outcomes[index]) {
			t.Fatal("bounded Pulse summary rows/cursors/publication/state/audit differ", index)
		}
	}
}

func TestScalePulseSummaryWriterRollbackRetryAndPublication(t *testing.T) {
	f := journalScaleDatabase(t)
	candidates := scalePulseSummaryCandidates(idgen.New("summary-rollback-"), 2, true)
	scalePulseSummarySeed(t, f, candidates, 2)
	workspace := f.data.Workspace.URLKey
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	rows, cursor := scalePulseSummaryRows(t, f), scalePulseSummaryCursor(t, f.SQLiteStore, workspace)
	installed := view.metadataResidency.logical[workspace]
	published := 0
	view.SetWebhookSink(func(string, domain.DomainEvent) { published++ })
	failure := errors.New("reject Pulse commit")
	previous := f.db.commitHooks.Load()
	defer f.db.commitHooks.Store(previous)
	f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) { tx.writeErr = failure }})
	if err := view.CommitPulseSummaries(t.Context(), workspace, candidates, scalePulseSummaryPrepare); !errors.Is(err, failure) {
		t.Fatal("commit injection was not returned", err)
	}
	if !reflect.DeepEqual(rows, scalePulseSummaryRows(t, f)) || !bytes.Equal(cursor, scalePulseSummaryCursor(t, f.SQLiteStore, workspace)) ||
		view.metadataResidency.logical[workspace] != installed || published != 0 || view.metadataResidency.work.used != 0 {
		t.Fatal("failed atomic write changed rows/source, published or leaked work")
	}
	f.db.commitHooks.Store(previous)
	if err := view.CommitPulseSummaries(t.Context(), workspace, candidates, func(PulseSummaryDispatchInput) (PulseSummaryDispatch, error) {
		return PulseSummaryDispatch{}, failure
	}); !errors.Is(err, failure) {
		t.Fatal("prepare failure was not returned", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := view.CommitPulseSummaries(ctx, workspace, candidates, scalePulseSummaryPrepare); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation was not returned", err)
	}
	commits := 0
	f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		commits++
		if commits == 1 {
			tx.writeErr = ErrConcurrentWrite
		}
	}})
	view.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		published++
		if view.metadataResidency.work.used == 0 {
			t.Error("publication has no owned work")
		}
		read, found, err := view.BeginPulseScheduleRead(t.Context(), workspace)
		if err != nil || !found {
			t.Error("publication cannot read installed source", found, err)
			return
		}
		defer read.Close()
		if err := read.LoadSchedule(t.Context()); err != nil {
			t.Error(err)
			return
		}
		raw, _ := json.Marshal(read.Snapshot.Settings["pulseDeliveryCursors"])
		if !bytes.Equal(raw, scalePulseSummaryCursor(t, f.SQLiteStore, workspace)) {
			t.Error("publication observed stale source")
		}
	})
	if err := view.CommitPulseSummaries(t.Context(), workspace, candidates, scalePulseSummaryPrepare); err != nil || commits != 2 || published != 1 {
		t.Fatal("retry did not publish one atomic batch", err, commits, published)
	}
	if view.metadataResidency.work.used != 0 {
		t.Fatal("retry/publication leaked work")
	}
}

func TestScalePulseSummaryWriterLargeCursorAndPeerNoop(t *testing.T) {
	f := journalScaleDatabase(t)
	candidates := scalePulseSummaryCandidates(idgen.New("summary-large-"), PulseSummaryBatchMaxCandidates, false)
	scalePulseSummarySeed(t, f, candidates, 9000)
	workspace := f.data.Workspace.URLKey
	before := scalePulseSummaryCursor(t, f.SQLiteStore, workspace)
	if len(before) <= MetadataRecordPageMaxBytes {
		t.Fatal("large cursor fixture does not exceed generic page cap", len(before))
	}
	first, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer first.releaseMetadataLogicalSources()
	peer, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.releaseMetadataLogicalSources()
	published := 0
	for _, view := range []*SQLiteStore{first, peer} {
		view.SetWebhookSink(func(string, domain.DomainEvent) { published++ })
	}
	commits := 0
	hooks := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
		if tx.metadataWritten {
			commits++
		}
	}})
	defer f.db.commitHooks.Store(hooks)
	limit := first.metadataResidency.work.limit
	first.metadataResidency.work.limit = 64 << 20
	if err := first.CommitPulseSummaries(t.Context(), workspace, candidates, scalePulseSummaryPrepare); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatal("native cursor preimage was not independently admitted", err)
	}
	first.metadataResidency.work.limit = limit
	if commits != 0 || published != 0 || !bytes.Equal(before, scalePulseSummaryCursor(t, f.SQLiteStore, workspace)) || first.metadataResidency.work.used != 0 {
		t.Fatal("native cursor quota failure changed state or leaked work")
	}
	if err := first.CommitPulseSummaries(t.Context(), workspace, candidates, scalePulseSummaryPrepare); err != nil {
		t.Fatal("1000-recipient large cursor transaction failed", err)
	}
	after := scalePulseSummaryCursor(t, f.SQLiteStore, workspace)
	if len(after) <= len(before) || commits != 1 || published != 0 {
		t.Fatalf("large cursor bytes %d -> %d, commits=%d, events=%d; want one silent batch", len(before), len(after), commits, published)
	}
	limit = peer.metadataResidency.work.limit
	peer.metadataResidency.work.limit = 100 << 20
	if err := peer.CommitPulseSummaries(t.Context(), workspace, candidates, scalePulseSummaryPrepare); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatal("canonical cursor preimage was not independently admitted", err)
	}
	peer.metadataResidency.work.limit = limit
	if commits != 1 || published != 0 || !bytes.Equal(after, scalePulseSummaryCursor(t, f.SQLiteStore, workspace)) || peer.metadataResidency.work.used != 0 {
		t.Fatal("canonical cursor quota failure changed state or leaked work")
	}
	if err := peer.CommitPulseSummaries(t.Context(), workspace, candidates, scalePulseSummaryPrepare); err != nil || commits != 1 || published != 0 {
		t.Fatal("stale peer duplicated cursor batch", err, commits, published)
	}
	if !bytes.Equal(after, scalePulseSummaryCursor(t, f.SQLiteStore, workspace)) {
		t.Fatal("peer no-op changed cursor bytes")
	}
	for _, view := range []*SQLiteStore{first, peer} {
		if view.metadataResidency.work.used != 0 || view.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("large cursor/peer path leaked work or hydrated full metadata")
		}
	}
	t.Logf("complete_cursor_bytes=%d -> %d recipients=%d publications=%d", len(before), len(after), len(candidates), published)
}

func TestScalePulseSummaryWriterInputAndCancellationBounds(t *testing.T) {
	f := journalScaleDatabase(t)
	candidates := scalePulseSummaryCandidates(idgen.New("summary-bounds-"), 2, true)
	scalePulseSummarySeed(t, f, candidates, 2)
	workspace := f.data.Workspace.URLKey
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	beforeRows, beforeCursor := scalePulseSummaryRows(t, f), scalePulseSummaryCursor(t, f.SQLiteStore, workspace)
	ctx, cancel := context.WithCancel(t.Context())
	if err := view.CommitPulseSummaries(ctx, workspace, candidates, func(input PulseSummaryDispatchInput) (PulseSummaryDispatch, error) {
		cancel()
		return scalePulseSummaryPrepare(input)
	}); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled delivery preparation reached commit", err)
	}
	invalid := []PulseSummaryCandidate{candidates[0], candidates[0]}
	if err := view.CommitPulseSummaries(t.Context(), workspace, invalid, scalePulseSummaryPrepare); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatal("duplicate recipient accepted", err)
	}
	overflow := make([]PulseSummaryCandidate, PulseSummaryBatchMaxCandidates+1)
	if err := view.CommitPulseSummaries(t.Context(), workspace, overflow, scalePulseSummaryPrepare); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatal("tick bound exceeded", err)
	}
	if err := view.CommitPulseSummaries(t.Context(), workspace, candidates, func(input PulseSummaryDispatchInput) (PulseSummaryDispatch, error) {
		return PulseSummaryDispatch{Send: true, Deliveries: []domain.NotificationDelivery{{ID: "foreign-row"}}}, nil
	}); !errors.Is(err, ErrMetadataRecordQuery) {
		t.Fatal("unbound delivery row accepted", err)
	}
	if view.metadataResidency.work.used != 0 || !reflect.DeepEqual(beforeRows, scalePulseSummaryRows(t, f)) ||
		!bytes.Equal(beforeCursor, scalePulseSummaryCursor(t, f.SQLiteStore, workspace)) {
		t.Fatal("input/cancellation failure leaked work or changed state")
	}
}

func TestScalePulseSummaryCommitStamp(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	candidates := scalePulseSummaryCandidates(idgen.New("summary-stamp-"), 1, false)
	scalePulseSummarySeed(t, f, candidates, 0)
	for _, mode := range []string{"exact", "refreshed", "partial"} {
		t.Run(mode, func(t *testing.T) {
			view := coldIncrementalReloadedView(t, f, ws)
			if mode == "refreshed" {
				peer := coldIncrementalReloadedView(t, f, ws)
				id := f.data.Viewer.ID
				if err := peer.MutateUserSettings(ctx, ws, id, map[string]string{"language": "fr"}, func(data *domain.Bootstrap) error {
					v := data.UserSettings[id]
					v.UserID, v.Language = id, "fr"
					data.UserSettings[id] = v
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			// Keep the preceding SQL generation for a second install after commit.
			prior := coldIncrementalReloadedView(t, f, ws)
			base := prior.metadataResidency.logical[ws].Stamp()
			candidates[0].End = candidates[0].End.Add(24 * time.Hour)
			// A missed publication after selection must still leave a partial stamp.
			writeCtx := ctx
			if mode == "partial" {
				writeCtx = WithSQLStatementObserver(ctx, func(q string) {
					if strings.Contains(q, "INTO workspace_metadata_records") || strings.HasPrefix(q, "UPDATE workspace_metadata_records") {
						view.metadataResidency.logical[ws].behind.Store(true)
					}
				})
			}
			if err := view.CommitPulseSummaries(writeCtx, ws, candidates, scalePulseSummaryPrepare); err != nil {
				t.Fatal(err)
			}
			final, err := readMetadataStamp(ctx, f.db, ws)
			if err != nil || !metadataStampPrecedes(base, final) {
				t.Fatal("expected cursor commit", base, final, err)
			}
			want := final
			if mode == "partial" {
				want.revision = -1
			}
			source := view.metadataResidency.logical[ws]
			if mode == "partial" && !source.lacksCommit(final) {
				t.Error("partial source must retain evidence of the missing peer change")
			}
			if source.Stamp() != want || source.committedStamp() != final {
				t.Errorf("installed %v committed %v, want %v and %v", source.Stamp(), source.committedStamp(), want, final)
			}
			delayed, err := prior.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			view.installMetadataLogicalSource(ws, delayed)
			read, found, err := view.BeginPulseScheduleRead(ctx, ws)
			if err != nil || !found {
				t.Fatal(found, err)
			}
			defer read.Close()
			if err := read.LoadSchedule(ctx); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(read.Snapshot.Settings["pulseDeliveryCursors"])
			if err != nil || !bytes.Equal(raw, scalePulseSummaryCursor(t, view, ws)) {
				t.Error("installed schedule differs from committed cursor", err)
			}
		})
	}
}

func TestPulseSummaryStoredIDs(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprint("fresh=", fresh), func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, ws := t.Context(), f.data.Workspace.URLKey
			c := scalePulseSummaryCandidates("stored", 4, true)
			if !fresh {
				c = c[:3]
			}
			scalePulseSummarySeed(t, f, c, 2)
			tx, err := f.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			// A read notification alone, one completed pair and a delivery alone.
			when := c[0].End.Add(time.Hour)
			ns := []domain.Notification{*c[0].Notification, *c[1].Notification}
			ns[0].ReadAt = &when
			var ds []domain.NotificationDelivery
			for _, v := range c[1:3] {
				n := v.Notification
				ds = append(ds, domain.NotificationDelivery{ID: "delivery_" + n.ID + "_email", NotificationID: n.ID, RecipientID: v.UserID, Channel: "email", Status: "delivered", DeliveredAt: &when, Attempts: 1, CreatedAt: when, UpdatedAt: when})
			}
			if _, err := writePulseSummaryRows(ctx, tx, ws, ns, ds); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			before := scalePulseSummaryRows(t, f)
			repo := coldIncrementalReloadedView(t, f, ws)
			var signals []notificationSignal
			capture := func(items []notificationSignal) { signals = append(signals, items...) }
			old := f.db.notified.Swap(&capture)
			defer f.db.notified.Store(old)
			events := 0
			repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.Type == "pulse.summary_scheduled" {
					events++
				}
			})
			if err := repo.CommitPulseSummaries(ctx, ws, c, scalePulseSummaryPrepare); err != nil {
				t.Fatal(err)
			}
			got := scalePulseSummaryRows(t, f)
			want := 0
			if fresh {
				want = 1
				got = slices.DeleteFunc(got, func(row string) bool { return strings.Contains(row, c[3].Notification.ID) })
				if len(signals) != 1 || signals[0].id != c[3].Notification.ID {
					t.Fatal("fresh signal", signals)
				}
			}
			if len(signals) != want || events != want || !slices.Equal(before, got) {
				t.Fatal("stored content or signals changed", len(signals), events)
			}
			var cursors map[string]time.Time
			if err := json.Unmarshal(scalePulseSummaryCursor(t, repo, ws), &cursors); err != nil {
				t.Fatal(err)
			}
			for _, v := range c {
				if !cursors[v.UserID].Equal(v.End) {
					t.Fatal("cursor", v.UserID)
				}
			}
		})
	}
}
