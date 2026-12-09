package main

import (
	"encoding/json"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestChatHealthMutationOutcomes(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		workspace, target := f.data.Workspace.URLKey, idgen.New("sw46-chat-health-")
		old := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
		platformFailure := &chatPlatformError{Status: 503, Code: 999, Retryable: true}
		processingFailure := &chatOperationError{Path: "/api/issue-records/{id}", Reason: "response_invalid"}
		for _, test := range []struct {
			name, operation, testStatus, lastError string
			missingTarget, missingCurrent          bool
			disconnected, nested                   bool
			deliveryErr                            error
			wantNoop                               bool
		}{
			{name: "sync-existing-ready", operation: "sync", testStatus: "success"},
			{name: "sync-existing-error", operation: "sync", testStatus: "failed", lastError: "Exact tenant failure"},
			{name: "sync-preserve-test", operation: "sync"},
			{name: "sync-missing-append", operation: "sync", testStatus: "success", missingTarget: true},
			{name: "sync-earlier-nested-aggregate", operation: "sync", nested: true},
			{name: "delivery-success-clear", lastError: "Chat delivery: previous failure"},
			{name: "delivery-success-preserve", lastError: "Keep configuration failure"},
			{name: "delivery-platform-failure", deliveryErr: platformFailure},
			{name: "delivery-processing-failure", deliveryErr: processingFailure},
			{name: "delivery-platform-noop", deliveryErr: platformFailure, lastError: "Chat delivery: " + platformFailure.Error(), wantNoop: true},
			{name: "delivery-processing-noop", deliveryErr: processingFailure, lastError: chatProcessingErrorMessage(processingFailure), wantNoop: true},
			{name: "delivery-missing-target", missingTarget: true},
			{name: "delivery-missing-current", missingCurrent: true},
			{name: "delivery-disconnected", disconnected: true},
			{name: "delivery-earlier-nested-aggregate", nested: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				type outcome struct {
					Connections any
					Domain      []any
					Realtime    []any
				}
				var outputs []outcome
				for _, reload := range []bool{false, true} {
					repo.SetWebhookSink(nil)
					repo.SetRealtimeSink(nil)
					if err := func() error {
						return repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw46_seed", "", nil, func(data *domain.Bootstrap) error {
							data.Documents = nil
							if test.nested {
								data.Documents = []domain.Document{{
									ID: target + "-document", Title: "Earlier document", Creator: f.data.Viewer,
									ContentData: map[string]any{"nested": map[string]any{"id": target, "name": "Earlier nested health entity", "native": 7}},
								}}
							}
							data.IntegrationConnections = []domain.IntegrationConnection{
								{ID: target + "-before", Provider: "github", Name: "Retained before", Config: map[string]string{"sentinel": "before"}},
								{ID: target, Provider: "lark", Name: "Original connection", Status: "connected", ConnectedBy: f.data.Viewer.ID,
									Config: map[string]string{"original": "keep unless sync"}, OAuthAuthorized: true, OAuthState: "original-state",
									CreatedAt: old, UpdatedAt: old, LastTestAt: &old, LastTestStatus: "original-test", LastDeliveryAt: &old, LastError: test.lastError},
								{ID: target + "-after", Provider: "slack", Name: "Retained after", Config: map[string]string{"sentinel": strings.Repeat("unrelated ", 1000)}}}
							if test.missingTarget {
								data.IntegrationConnections = append(data.IntegrationConnections[:1], data.IntegrationConnections[2:]...)
							}
							return nil
						})
					}(); err != nil {
						t.Fatal(err)
					}
					record := domain.ChatIntegrationRecord{
						WorkspaceKey: workspace, ConnectionID: target, Provider: "lark", Connected: !test.disconnected,
						Name: "Exact synchronized name", AppID: "sw46-app", TenantKey: "sw46-tenant", BotOpenID: "sw46-bot",
					}
					if test.missingCurrent {
						if err := repo.DeleteChatIntegration(t.Context(), workspace, target); err != nil {
							t.Fatal(err)
						}
					} else if err := repo.PutChatIntegration(t.Context(), record); err != nil {
						t.Fatal(err)
					}
					if reload {
						if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
							t.Fatal(err)
						}
					}
					beforeDocuments := pointRecordFingerprint(t, repo, workspace, "documents")
					beforeProjects := pointRecordFingerprint(t, repo, workspace, "projects")
					var got outcome
					repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
						got.Domain = append(got.Domain, []any{event.Type, event.AggregateID, event.ActorID, event.Payload, event.PreviousValues, event.Snapshot})
					})
					repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
						got.Realtime = append(got.Realtime, []any{event.Type, event.AggregateID, event.ActorID, event.ClientID, event.Payload})
					})
					statements, fullHydrationReads := 0, 0
					ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
						statements++
						if strings.HasPrefix(query, "SELECT id,data FROM issue_records WHERE workspace_key=") {
							fullHydrationReads++
						}
					})
					started := time.Now().UTC()
					beforeDecodes := repo.WorkspaceMetadataDecodes()
					err := func() error {
						service := &server{store: repo}
						if test.operation == "sync" {
							return service.syncChatConnection(ctx, record, f.data.Viewer.ID, "configured", test.testStatus, test.lastError)
						}
						return service.recordChatDeliveryResultLocked(ctx, record, test.deliveryErr)
					}()
					repo.SetWebhookSink(nil)
					repo.SetRealtimeSink(nil)
					wantEvents := 1
					if test.wantNoop || test.missingCurrent || test.disconnected {
						wantEvents = 0
					}
					if err != nil || len(got.Domain) != wantEvents || len(got.Realtime) != wantEvents {
						t.Fatalf("reload=%v: domain events=%d realtime events=%d want=%d err=%v", reload, len(got.Domain), len(got.Realtime), wantEvents, err)
					}
					if wantEvents == 1 {
						for _, event := range []any{got.Domain[0], got.Realtime[0]} {
							if fields := event.([]any); fields[0] != "integration.updated" || fields[1] != target {
								t.Fatal("chat health event identity changed", fields[:2])
							}
						}
					}
					if beforeDocuments != pointRecordFingerprint(t, repo, workspace, "documents") || beforeProjects != pointRecordFingerprint(t, repo, workspace, "projects") {
						t.Fatal("health write changed unrelated canonical records")
					}
					if repo.MetadataWorkUsedForTesting() != 0 || repo.WorkspaceMetadataDecodes() != beforeDecodes || fullHydrationReads != 0 {
						t.Fatal("health write leaked admission or hydrated complete state")
					}
					connections := []domain.IntegrationConnection{}
					if err := repo.StreamMetadataRecords(t.Context(), workspace, "integrationConnections", func(_ store.RecordKey, reader io.Reader) error {
						var item domain.IntegrationConnection
						if err := json.NewDecoder(reader).Decode(&item); err != nil {
							return err
						}
						connections = append(connections, item)
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					wantIDs := []string{target + "-before", target, target + "-after"}
					if test.missingTarget {
						wantIDs = []string{target + "-before", target + "-after"}
						if test.operation == "sync" {
							wantIDs = append(wantIDs, target)
						}
					}
					ids := make([]string, 0, len(connections))
					for _, connection := range connections {
						ids = append(ids, connection.ID)
					}
					if !slices.Equal(ids, wantIDs) {
						t.Fatalf("stored connections=%v want=%v", ids, wantIDs)
					}
					if index := slices.Index(ids, target); index >= 0 {
						connection := connections[index]
						wantError := test.lastError
						switch {
						case test.operation == "sync":
							wantTest := "original-test"
							switch test.testStatus {
							case "success":
								wantTest = "ready"
							case "failed":
								wantTest = "error"
							}
							if connection.Name != record.Name || connection.Status != "configured" || connection.Config["appId"] != record.AppID || connection.OAuthAuthorized || connection.OAuthState != "" || connection.LastTestStatus != wantTest {
								t.Fatal("synchronized connection differs from configured values")
							}
						case wantEvents == 0:
							if !connection.UpdatedAt.Equal(old) || connection.LastDeliveryAt == nil || !connection.LastDeliveryAt.Equal(old) {
								t.Fatal("no-op changed stored delivery timestamps")
							}
						case test.deliveryErr == platformFailure:
							wantError = "Chat delivery: " + platformFailure.Error()
						case test.deliveryErr == processingFailure:
							wantError = chatProcessingErrorMessage(processingFailure)
						default:
							if strings.HasPrefix(wantError, "Chat delivery: ") {
								wantError = ""
							}
							if connection.LastDeliveryAt == nil || connection.LastDeliveryAt.Before(started) {
								t.Fatal("successful delivery did not advance its timestamp")
							}
						}
						if connection.LastError != wantError {
							t.Fatalf("stored last error=%q want=%q", connection.LastError, wantError)
						}
					}
					got.Connections = connections
					raw, err := json.Marshal(got)
					if err != nil {
						t.Fatal(err)
					}
					var normalized any
					if err := json.Unmarshal(raw, &normalized); err != nil {
						t.Fatal(err)
					}
					var normalize func(any)
					normalize = func(value any) {
						switch item := value.(type) {
						case map[string]any:
							for key, child := range item {
								if key == "createdAt" || key == "updatedAt" || key == "lastTestAt" || key == "lastDeliveryAt" {
									if text, ok := child.(string); ok {
										if at, err := time.Parse(time.RFC3339Nano, text); err == nil && !at.Before(started) {
											item[key] = "<generated-clock>"
										}
									}
								} else {
									normalize(child)
								}
							}
						case []any:
							for _, child := range item {
								normalize(child)
							}
						}
					}
					normalize(normalized)
					raw, _ = json.Marshal(normalized)
					if err := json.Unmarshal(raw, &got); err != nil {
						t.Fatal(err)
					}
					if test.nested {
						if len(got.Realtime) != 1 {
							t.Fatal("nested aggregate event missing")
						}
						payload := got.Realtime[0].([]any)[4].(map[string]any)
						entity, ok := payload["entity"].(map[string]any)
						if !ok || entity["id"] != target || entity["name"] != "Earlier nested health entity" {
							t.Fatal("earlier nested aggregate lost precedence", payload)
						}
					}
					outputs = append(outputs, got)
					t.Logf("reload=%v SQL=%d", reload, statements)
				}
				if !reflect.DeepEqual(outputs[0], outputs[1]) {
					t.Fatal("warm/reloaded chat health effects differ", policyFirstDifference(outputs[0], outputs[1]))
				}
			})
		}
	}
}
