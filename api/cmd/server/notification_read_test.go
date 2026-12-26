package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestNotificationReadCallerEffects(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		view, err := repo.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		past, future := now.Add(-time.Hour), now.Add(24*time.Hour)
		var expected any
		for _, source := range []*store.SQLiteStore{repo, view} {
			for iteration := range 5 {
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21_sw15.caller_reset", "", nil, func(data *domain.Bootstrap) error {
					data.NotificationDeliveries = []domain.NotificationDelivery{
						{ID: "sw15-failed-email", Channel: "email", Status: "failed", NextAttemptAt: &past, CreatedAt: now, UpdatedAt: now},
						{ID: "sw15-pending-email", Channel: "email", Status: "pending", CreatedAt: now, UpdatedAt: now},
						{ID: "sw15-disabled-email", Channel: "email", Status: "pending-disabled", CreatedAt: now, UpdatedAt: now},
						{ID: "sw15-pending-chat", Channel: "chat", Status: "pending", RecipientID: "sw15-unlinked", CreatedAt: now, UpdatedAt: now},
						{ID: "sw15-future-email", Channel: "email", Status: "failed", NextAttemptAt: &future, CreatedAt: now, UpdatedAt: now},
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				service := &server{store: source}
				if err := service.prepareDueNotificationDeliveries(t.Context(), workspace, now); err != nil {
					t.Fatal("due retry preparation failed", iteration, err)
				}
				service.dispatchNotificationEmails(t.Context(), workspace)
				service.dispatchChatNotifications(t.Context(), workspace)
				result, err := repo.BeginDueNotificationDeliveryRead(t.Context(), workspace, store.NotificationDeliverySelection{Statuses: []string{"pending", "failed", "pending-disabled"}}, future.Add(time.Hour))
				if err != nil {
					t.Fatal(err)
				}
				effects := map[string]any{}
				for _, delivery := range result.Deliveries {
					effects[delivery.ID] = []any{delivery.Channel, delivery.Status, delivery.Attempts, delivery.Error, delivery.NextAttemptAt != nil}
				}
				result.Close()
				if len(effects) != 5 ||
					!reflect.DeepEqual(effects["sw15-failed-email"], []any{"email", "pending-disabled", 1, "", false}) ||
					!reflect.DeepEqual(effects["sw15-pending-chat"], []any{"chat", "failed", 1, chatPersonalNotLinked, false}) {
					t.Fatal("normal scheduling side effects changed", iteration, effects)
				}
				if expected == nil {
					expected = effects
				} else if !reflect.DeepEqual(expected, effects) {
					t.Fatal("scheduling state changed or retained allowance leaked", iteration, effects, expected)
				}
			}
		}
		if view.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("native scheduler read decoded full metadata")
		}
	}
}

func TestNotificationMailOrderedPreparation(t *testing.T) {
	for _, tc := range []struct {
		name, status                     string
		room, extra, previousError, body int
	}{
		{"oversized retry", "failed", 0, store.MetadataRecordPageMaxBytes, 0, 0},
		{"oversized immediate", "pending", 0, store.MetadataRecordPageMaxBytes, 0, 0},
		{"oversized digest", "digest", 0, store.MetadataRecordPageMaxBytes, 0, 0},
		{"small page", "failed", 8 << 20, 240 << 10, 0, 0},
		{"retry update", "failed", 80 << 20, 0, 2 << 20, 0},
		{"digest display", "digest", 80 << 20, 0, 0, 3 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			repo := openScaleServerTestStore(t, config)
			f := resourceAccessScaleFixture(t, repo)
			key := f.data.Workspace.URLKey
			now := time.Now().UTC()
			due := now.Add(-time.Hour)
			var middle domain.NotificationDelivery
			if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), key, "test.mail_order", "", nil, func(data *domain.Bootstrap) error {
				data.Notifications, data.NotificationDeliveries = nil, nil
				for i, title := range []string{"Earlier entry", "Waiting entry", "Later entry"} {
					id := []string{"mail-a", "mail-b", "mail-c"}[i]
					n := domain.Notification{ID: id, RecipientID: data.Viewer.ID, Type: "announcement", Title: title, Actor: data.Viewer, CreatedAt: due, UpdatedAt: due}
					d := domain.NotificationDelivery{ID: id, NotificationID: id, RecipientID: n.RecipientID, Channel: "email", Status: tc.status, Attempts: 2, NextAttemptAt: &due, CreatedAt: due, UpdatedAt: due}
					if i == 1 {
						middle = d
						n.Text = strings.Repeat("x", tc.body)
					}
					data.Notifications = append(data.Notifications, n)
					data.NotificationDeliveries = append(data.NotificationDeliveries, d)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view, err := repo.BoundedMetadataViewForWorkspacesForTesting(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			// Model stored delivery data with an additional field outside the error.
			if config.Driver == "postgresql" {
				config.Driver = "postgres"
			}
			db := scaleDB{DB: rtSQL(t, config), driver: config.Driver}
			defer db.Close()
			delivery := func(id string) (d domain.NotificationDelivery) {
				t.Helper()
				var raw []byte
				if err := db.QueryRow("SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND resource_id='' AND id=?", key, id).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &d); err != nil {
					t.Fatal(err)
				}
				return d
			}
			writeMiddle := func(extra, previousError int) {
				d := middle
				d.Error = strings.Repeat("x", previousError)
				raw, err := json.Marshal(struct {
					domain.NotificationDelivery
					Details string `json:"details,omitempty"`
				}{d, strings.Repeat("x", extra)})
				if err != nil {
					t.Fatal(err)
				}
				result, err := db.Exec("UPDATE workspace_content_records SET data=? WHERE workspace_key=? AND kind='delivery' AND id=?", raw, key, d.ID)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("changed %d delivery rows: %v", n, err)
				}
				repairFixtureJournal(t, repo)
			}
			if tc.body == 0 {
				writeMiddle(tc.extra, tc.previousError)
			}
			selection := store.NotificationDeliverySelection{Channel: "email", Statuses: []string{tc.status}}
			read, err := view.BeginDueNotificationDeliveryRead(ctx, key, selection, now)
			if tc.extra >= store.MetadataRecordPageMaxBytes {
				if read != nil || !errors.Is(err, store.ErrMetadataWorkBudget) {
					t.Fatalf("strict read: %v", err)
				}
			} else if err != nil || len(read.Deliveries) != 3 {
				t.Fatalf("strict read: expected three rows, got error %v", err)
			}
			read.Close()
			mailer, sink := newSinkMailer(t)
			s := &server{store: view, mailer: mailer}
			prepare := func() {
				if tc.status == "failed" {
					if err := s.prepareDueNotificationDeliveries(ctx, key, now); err != nil {
						t.Fatalf("preparing due retries: %v", err)
					}
				}
			}
			send := func() string {
				if tc.status == "digest" {
					s.dispatchNotificationDigests(ctx, key, now)
				} else {
					s.dispatchNotificationEmails(ctx, key)
				}
				if held := view.MetadataWorkUsedForTesting(); held != 0 {
					t.Fatalf("retained %d bytes", held)
				}
				mail := sink.take()
				if tc.status == "digest" && len(mail) > 1 {
					t.Fatalf("got %d digests", len(mail))
				}
				var text string
				for _, m := range mail {
					text += m.text
				}
				return text
			}
			restore := func() {}
			if tc.room > 0 {
				restore = view.SetMetadataWorkLimitForTesting(tc.room)
			}
			prepare()
			if tc.status == "failed" {
				if delivery("mail-c").Status != "pending" {
					t.Fatal("later retry was not prepared")
				}
				restore()
			}
			text := send()
			if strings.Count(text, "Earlier entry") != 1 || strings.Count(text, "Later entry") != 1 ||
				strings.Index(text, "Earlier entry") > strings.Index(text, "Later entry") || strings.Contains(text, "Waiting entry") {
				t.Fatal("expected earlier and later entries once, in order")
			}
			if got := delivery(middle.ID); got.Status != tc.status || got.Attempts != 2 || got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(due) || !got.UpdatedAt.Equal(due) {
				t.Fatalf("waiting status=%v attempts=%v due=%v", got.Status, got.Attempts, got.NextAttemptAt)
			}
			if tc.status != "failed" {
				restore()
			}
			if tc.extra >= store.MetadataRecordPageMaxBytes {
				writeMiddle(0, 0)
			}
			prepare()
			if text := send(); strings.Count(text, "Waiting entry") != 1 || strings.Contains(text, "Earlier entry") || strings.Contains(text, "Later entry") {
				t.Fatal("expected only the waiting entry on retry")
			}
			for _, id := range []string{"mail-a", "mail-b", "mail-c"} {
				if got := delivery(id); got.Status != "delivered" || got.Attempts != 3 {
					t.Fatalf("%s status=%s attempts=%d", id, got.Status, got.Attempts)
				}
			}
			prepare()
			if send() != "" {
				t.Fatal("sent mail again after completion")
			}
		})
	}
}
