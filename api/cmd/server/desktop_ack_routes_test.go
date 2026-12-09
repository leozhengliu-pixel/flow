package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestDesktopAcknowledgementRoutesOutcomes(t *testing.T) {
	f := notificationsSetup(t)
	repo, workspace := f.repository, f.data.Workspace.URLKey
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 1, 1, 2, 3, 0, time.UTC)
	prefix := idgen.New("sw135-")
	selected, unselected := prefix+"selected", prefix+"unselected"
	err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw135_seed", "", nil, func(data *domain.Bootstrap) error {
		data.NotificationDeliveries = []domain.NotificationDelivery{}
		for _, principal := range f.principals {
			for index, record := range []struct{ channel, notification, status string }{
				{"desktop", selected, "pending"},
				{"desktop", selected, "failed"},
				{"chat", selected, "pending"},
				{"desktop", unselected, "pending-disabled"},
				{"desktop", "", "delivered"},
			} {
				data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{
					ID: fmt.Sprintf("%s%s-%d", prefix, principal.user.ID, index), NotificationID: record.notification,
					RecipientID: principal.user.ID, Channel: record.channel, Status: record.status, Attempts: index,
					Error: fmt.Sprintf("Preserved delivery detail %d", index), CreatedAt: at, UpdatedAt: at,
				})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	baseline, found := repo.BootstrapFor(workspace)
	if !found {
		t.Fatal("desktop route fixture missing")
	}
	saved, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	reset := func(t *testing.T) {
		t.Helper()
		repo.SetWebhookSink(nil)
		repo.SetRealtimeSink(nil)
		var data domain.Bootstrap
		if err := json.Unmarshal(saved, &data); err != nil {
			t.Fatal(err)
		}
		err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw135_reset", "", nil, func(next *domain.Bootstrap) error {
			*next = data
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	f.reader.key = workspace
	visit := func(t *testing.T, user domain.User, key *domain.APIKey, authDisabled bool) {
		viewer := user.ID
		if authDisabled {
			viewer = baseline.Viewer.ID
		}
		for _, test := range []struct {
			name string
			ids  []string
			want int
		}{
			{"selected-duplicates", []string{selected, selected, "missing"}, 2},
			{"empty-list", []string{}, 0},
			{"empty-id", []string{""}, 1},
		} {
			for _, phase := range []string{"warm", "reloaded"} {
				t.Run(test.name+"/"+phase, func(t *testing.T) {
					reset(t)
					if phase == "reloaded" {
						metadataReloadSourceReloadSource(t, f.reader, repo)
					}
					before := discussionWriteSql(t, f)
					prior, err := repo.Events(t.Context(), viewer)
					if err != nil {
						t.Fatal(err)
					}
					existing := map[string]bool{}
					for _, event := range prior {
						existing[event.ID] = true
					}
					var webhook domain.DomainEvent
					var realtime domain.RealtimeEvent
					webhooks, publications := 0, 0
					checkOwner := func() {
						t.Helper()
						if repo.MetadataWorkUsedForTesting() == 0 {
							t.Error("desktop acknowledgement publication escaped output owner")
						}
					}
					repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
						checkOwner()
						webhook = event
						webhooks++
					})
					repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
						checkOwner()
						realtime = event
						publications++
					})
					defer repo.SetWebhookSink(nil)
					defer repo.SetRealtimeSink(nil)
					request := f.literalRequest(user, key, map[string]any{"notificationIds": test.ids})
					request.Method, request.URL.Path = http.MethodPost, "/api/desktop-notifications/ack"
					service := &server{store: repo, authDisabled: authDisabled}
					mux := http.NewServeMux()
					mux.HandleFunc("POST /api/desktop-notifications/ack", service.acknowledgeDesktopNotifications)
					response := &responseWriter{ResponseRecorder: httptest.NewRecorder(), t: t, source: repo, requireHeld: true}
					started := time.Now().UTC()
					func() {
						request, closeOutput := beginRequestResourceReads(request)
						defer closeOutput()
						mux.ServeHTTP(response, request)
					}()
					finished := time.Now().UTC()
					events, err := repo.Events(t.Context(), viewer)
					if err != nil {
						t.Fatal(err)
					}
					events = slices.DeleteFunc(events, func(event domain.DomainEvent) bool { return existing[event.ID] })
					if response.Code != http.StatusNoContent || response.Body.Len() != 0 || len(events) != 1 || webhooks != 1 || publications != 1 {
						t.Fatal("desktop acknowledgement response or event count changed", response.Code, len(events), webhooks, publications, viewer, webhook.AggregateID)
					}
					event := events[0]
					const eventType = "notification.desktop_acknowledged"
					if event.Type != eventType || event.AggregateID != viewer || webhook.ID != event.ID || webhook.Type != eventType || webhook.AggregateID != viewer ||
						realtime.ID != event.ID || realtime.Type != eventType || realtime.AggregateID != viewer {
						t.Fatal("desktop publications did not name the persisted acknowledgement", event.ID, event.AggregateID, viewer)
					}
					var payload struct{ NotificationIDs []string }
					if err := json.Unmarshal(event.Payload, &payload); err != nil || !reflect.DeepEqual(payload.NotificationIDs, test.ids) {
						t.Fatal("persisted acknowledgement payload changed", payload.NotificationIDs, err)
					}
					after := discussionWriteSql(t, f)
					if !reflect.DeepEqual(before.Issues, after.Issues) || !reflect.DeepEqual(before.Subscriptions, after.Subscriptions) || len(before.Content) != len(after.Content) {
						t.Fatal("desktop acknowledgement changed unrelated rows or the content row count")
					}
					changed := 0
					for index, row := range after.Content {
						want := before.Content[index]
						if want.Kind == "delivery" {
							var original domain.NotificationDelivery
							if err := json.Unmarshal(want.Data, &original); err != nil {
								t.Fatal(err)
							}
							if original.RecipientID == viewer && original.Channel == "desktop" && slices.Contains(test.ids, original.NotificationID) {
								var delivery domain.NotificationDelivery
								if err := json.Unmarshal(row.Data, &delivery); err != nil {
									t.Fatal(err)
								}
								if delivery.AcknowledgedAt == nil || delivery.DeliveredAt == nil ||
									!delivery.AcknowledgedAt.Equal(*delivery.DeliveredAt) || !delivery.UpdatedAt.Equal(*delivery.DeliveredAt) ||
									delivery.UpdatedAt.Before(started) || delivery.UpdatedAt.After(finished) {
									t.Fatal("desktop acknowledgement lost its matching-delivery clock")
								}
								original.Status, original.AcknowledgedAt, original.DeliveredAt, original.UpdatedAt = "delivered", delivery.AcknowledgedAt, delivery.DeliveredAt, delivery.UpdatedAt
								if !reflect.DeepEqual(original, delivery) {
									t.Fatal("desktop acknowledgement changed extra delivery fields", row.ID)
								}
								want.Status, want.Data = "delivered", row.Data
								changed++
							}
						}
						if !reflect.DeepEqual(want, row) {
							t.Fatal("desktop acknowledgement changed content identity, order, or unrelated fields", row.ID)
						}
					}
					if changed != test.want {
						t.Fatal("desktop acknowledgement selected the wrong rows", changed, test.want)
					}
					if repo.MetadataWorkUsedForTesting() != 0 || repo.WorkspaceMetadataDecodes() != 0 {
						t.Fatal("desktop route leaked work or hydrated full metadata")
					}
				})
			}
		}
	}
	f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
		visit(t, user, key, false)
	})
	writeRevocation(t, f, func(service *server, w http.ResponseWriter, r *http.Request) {
		service.acknowledgeDesktopNotifications(w, r)
	}, func(user domain.User, key *domain.APIKey) *http.Request {
		return f.request(user, key, map[string]any{"notificationIds": []string{selected}})
	})
	t.Run("auth-disabled-keeps-installed-viewer", func(t *testing.T) {
		visit(t, f.principals[2].user, nil, true)
	})
}
