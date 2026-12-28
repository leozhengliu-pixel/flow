package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func settingsCollectionFixture(t *testing.T, seed func(*domain.Bootstrap)) (*scaleDatabase, *server) {
	t.Helper()
	return seedSettingsCollections(t, newScaleDatabase(t), seed)
}

func seedSettingsCollections(t *testing.T, db *scaleDatabase, seed func(*domain.Bootstrap)) (*scaleDatabase, *server) {
	t.Helper()
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.collections", "", nil, func(data *domain.Bootstrap) error {
		seed(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	repo := db.repo
	if !repo.BoundedMetadataEnabled() {
		var err error
		repo, err = repo.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
	}
	return db, &server{store: repo, authDisabled: true}
}

func savedCollectionData(t *testing.T, repo *store.SQLiteStore, key string) domain.Bootstrap {
	t.Helper()
	if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	data, ok := repo.BootstrapForContext(workspaceFixtureContext(t.Context()), key)
	if !ok {
		t.Fatal("missing workspace")
	}
	return data
}

func callCollectionHandler(t *testing.T, db *scaleDatabase, s *server, handler func(*server, http.ResponseWriter, *http.Request), body string, status int, result any) {
	t.Helper()
	w := httptest.NewRecorder()
	r := pointSettingsRequest(db.key, db.users[0], nil, body)
	scaleCallWithOutputOwner(s, w, r, handler)
	if w.Code != status {
		t.Fatalf("status %d, want %d", w.Code, status)
	}
	if result != nil {
		if err := json.Unmarshal(w.Body.Bytes(), result); err != nil {
			t.Fatal(err)
		}
	}
}

func connectionList(n int) []domain.IntegrationConnection {
	result := make([]domain.IntegrationConnection, n)
	for i := range result {
		id := fmt.Sprintf("source%02d", i)
		result[i] = domain.IntegrationConnection{ID: id, Provider: id, Name: id, Status: "connected"}
	}
	return result
}

func TestLoopSettingsMemberDirectory(t *testing.T) {
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
		data.Members = nil
		for i := range 60 {
			id := fmt.Sprintf("member%02d", i)
			data.Members = append(data.Members, domain.WorkspaceMember{User: domain.User{ID: id, Name: id, App: true}, Role: "app", Status: "active"})
		}
		data.IntegrationConnections = connectionList(60)
	})
	var got loopConfigResponse
	callCollectionHandler(t, db, s, (*server).getLoopConfig, "", 200, &got)
	if len(got.TrustedSourceOptions) != 121 {
		t.Fatalf("got %d options", len(got.TrustedSourceOptions))
	}
	for i := range 60 {
		if got.TrustedSourceOptions[1+i].Key != fmt.Sprintf("integration:source%02d", i) || got.TrustedSourceOptions[61+i].Key != fmt.Sprintf("appUser:member%02d", i) {
			t.Fatalf("missing source %d", i)
		}
	}
	var saved loopConfigResponse
	callCollectionHandler(t, db, s, (*server).updateLoopSettings, `{"externalLoopTriggers":true}`, 200, &saved)
	if !saved.ExternalLoopTriggers || !slices.Equal(saved.TrustedSourceOptions, got.TrustedSourceOptions) {
		t.Fatal("save changed the source directory")
	}
}

// Keep each individual record small enough for a normal read. Vary the
// combined JSON size on either side of one page, retaining the original case.
func collectionPageCases(t *testing.T, run func(*testing.T, int)) {
	t.Helper()
	run(t, 0)
	for _, size := range []int{store.MetadataRecordPageMaxBytes - 1, store.MetadataRecordPageMaxBytes + 1} {
		t.Run(fmt.Sprintf("%d bytes", size), func(t *testing.T) { run(t, size) })
	}
}

func collectionPadding(t *testing.T, size int, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil || len(raw) >= size {
		t.Fatalf("fixture size %d for %d bytes: %v", len(raw), size, err)
	}
	return strings.Repeat("x", size-len(raw))
}

func padConnections(t *testing.T, size int, items []domain.IntegrationConnection) {
	items[0].Config = map[string]string{"value": strings.Repeat("x", size/2)}
	items[1].Config = map[string]string{"value": ""}
	items[1].Config["value"] = collectionPadding(t, size, items)
}

func TestLoopSettingsSaveConnections(t *testing.T) {
	collectionPageCases(t, checkLoopSettingsSaveConnections)
}

func checkLoopSettingsSaveConnections(t *testing.T, size int) {
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
		data.Members = []domain.WorkspaceMember{}
		data.IntegrationConnections = connectionList(60)
		if size != 0 {
			padConnections(t, size, data.IntegrationConnections)
		}
	})
	var got loopConfigResponse
	callCollectionHandler(t, db, s, (*server).updateLoopSettings, `{"externalLoopTriggers":true}`, 200, &got)
	if !got.ExternalLoopTriggers || len(got.TrustedSourceOptions) != 61 {
		t.Fatalf("saved %t, options %d", got.ExternalLoopTriggers, len(got.TrustedSourceOptions))
	}
	for i, c := range connectionList(60) {
		if got.TrustedSourceOptions[1+i].Key != "integration:"+c.Provider {
			t.Fatalf("missing %s", c.Provider)
		}
	}
	saved := savedCollectionData(t, s.store, db.key)
	if !saved.WorkspaceSettings.ExternalLoopTriggers || len(saved.IntegrationConnections) != 60 {
		t.Fatal("incomplete saved settings")
	}
}

func streamCollection(n int, stream bool) []domain.Webhook {
	hooks := make([]domain.Webhook, n)
	for i := range hooks {
		hooks[i] = domain.Webhook{ID: fmt.Sprintf("hook%02d", n-i), Name: "hook", URL: "https://example.test/events"}
	}
	if stream {
		hooks[n-1].AuditLog = true
	}
	return hooks
}

func TestAuditStreamSettingsDirectory(t *testing.T) {
	for _, n := range []int{50, 60} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
				data.Webhooks = streamCollection(n, true)
				data.WebhookFailureEvents = []domain.WebhookFailureEvent{}
			})
			var result auditStreamStatus
			callCollectionHandler(t, db, s, (*server).getAuditStream, "", 200, &result)
			if result.Webhook == nil || result.Webhook.ID != "hook01" || len(result.Failures) != 0 {
				t.Fatal("missing stream")
			}
		})
	}
}

func TestAuditStreamFailureDirectory(t *testing.T) {
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
		data.Webhooks = streamCollection(2, true)
		data.WebhookFailureEvents = []domain.WebhookFailureEvent{{ID: "other", WebhookID: "hook02"}}
		for i := range 60 {
			data.WebhookFailureEvents = append(data.WebhookFailureEvents, domain.WebhookFailureEvent{ID: fmt.Sprintf("failure%02d", i), WebhookID: "hook01"})
		}
	})
	var result auditStreamStatus
	callCollectionHandler(t, db, s, (*server).getAuditStream, "", 200, &result)
	if result.Webhook == nil || result.Webhook.ID != "hook01" || len(result.Failures) != 60 {
		t.Fatal("missing stream history")
	}
	for i, item := range result.Failures {
		if item.ID != fmt.Sprintf("failure%02d", 59-i) {
			t.Fatalf("failure %d out of order", i)
		}
	}
}

func TestAuditStreamCollectionWrites(t *testing.T) {
	enableConnectorSecrets(t)
	collectionPageCases(t, checkAuditStreamCollectionWrites)
}

func checkAuditStreamCollectionWrites(t *testing.T, size int) {
	for _, op := range []string{"create", "update", "remove"} {
		t.Run(op, func(t *testing.T) {
			db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
				data.Webhooks = streamCollection(60, op != "create")
				data.WebhookFailureEvents = []domain.WebhookFailureEvent{{ID: "other", WebhookID: "hook02"}}
				if op == "remove" {
					data.Webhooks[59].ID = data.Workspace.ID
					for i := range 60 {
						data.WebhookFailureEvents = append(data.WebhookFailureEvents, domain.WebhookFailureEvent{ID: fmt.Sprintf("failure%02d", i), WebhookID: data.Workspace.ID})
					}
				}
				if size != 0 {
					data.WebhookFailureEvents[0].ResponseOrError = strings.Repeat("x", size/2)
					data.WebhookFailureEvents = append(data.WebhookFailureEvents, domain.WebhookFailureEvent{ID: "second", WebhookID: "hook02"})
					data.WebhookFailureEvents[len(data.WebhookFailureEvents)-1].ResponseOrError = collectionPadding(t, size, []any{data.Webhooks, data.WebhookFailureEvents})
				}
			})
			var hook domain.Webhook
			want := 60
			switch op {
			case "create":
				callCollectionHandler(t, db, s, (*server).createAuditStream, `{"url":"https://example.test/audit"}`, 201, &hook)
				want++
				defer func() {
					if err := s.store.DeleteAuditStreamSecret(t.Context(), hook.ID); err != nil {
						t.Error(err)
					}
				}()
			case "update":
				callCollectionHandler(t, db, s, (*server).updateAuditStream, `{"url":"https://example.test/audit"}`, 200, &hook)
			case "remove":
				callCollectionHandler(t, db, s, (*server).deleteAuditStream, "", 204, nil)
				want--
			}
			data := savedCollectionData(t, s.store, db.key)
			failures := 1
			if size != 0 {
				failures++
			}
			if len(data.Webhooks) != want || len(data.WebhookFailureEvents) != failures || data.WebhookFailureEvents[0].ID != "other" {
				t.Fatal("incorrect hook or failure count")
			}
			if size != 0 && (data.WebhookFailureEvents[1].ID != "second" || len(data.WebhookFailureEvents[0].ResponseOrError) != size/2) {
				t.Fatal("unrelated failure changed")
			}
			for i, original := range streamCollection(60, op != "create") {
				if !original.AuditLog && data.Webhooks[i].ID != original.ID {
					t.Fatalf("changed unrelated hook %d", i)
				}
			}
			index := auditStreamWebhook(&data)
			if op == "remove" {
				if index >= 0 {
					t.Fatal("stream remained")
				}
			} else if index < 0 || hook.ID != data.Webhooks[index].ID || data.Webhooks[index].URL != "https://example.test/audit" {
				t.Fatal("stream not saved")
			}
		})
	}
}

func TestAuditStreamDeliveryDirectory(t *testing.T) {
	enableConnectorSecrets(t)
	received := make(chan string, 64)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received <- r.Header.Get("X-Flow-Delivery") }))
	defer target.Close()
	now := time.Now().UTC().Add(time.Hour)
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
		data.Webhooks = streamCollection(60, true)
		data.Webhooks[0].Name = strings.Repeat("x", 8<<20)
		h := &data.Webhooks[59]
		h.ID, h.URL, h.Enabled, h.AuditCursorAt = data.Workspace.ID, target.URL, true, &now
	})
	if err := s.store.SetAuditStreamSecret(t.Context(), db.key, db.workspaceID, "test-audit-stream-signing"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.store.DeleteAuditStreamSecret(t.Context(), db.workspaceID); err != nil {
			t.Error(err)
		}
	}()
	defer s.store.SetMetadataWorkLimitForTesting(256 << 20)()
	s.store.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	defer s.store.SetWorkspaceCoordinator(nil)
	entry := domain.AuditLogEntry{ID: db.key, Actor: db.users[0], Action: "updated", ResourceType: "loop", CreatedAt: now.Add(time.Second)}
	second := entry
	second.ID += "-second"
	if err := s.store.AppendAuditEntries(t.Context(), db.workspaceID, entry, second); err != nil {
		t.Fatal(err)
	}
	s.streamAuditLog(t.Context(), db.key, now.Add(2*time.Second))
	s.streamAuditLog(t.Context(), db.key, now.Add(3*time.Second))
	if len(received) != 2 || <-received != entry.ID || <-received != second.ID {
		t.Fatal("expected both entries once in sequence")
	}
	hook, err := s.store.WebhookForDelivery(t.Context(), db.key, db.workspaceID)
	if err != nil || hook.AuditCursorSeq < 2 || hook.AuditCursorID != second.ID {
		t.Fatalf("stored cursor %d: %v", hook.AuditCursorSeq, err)
	}
}

// The selection includes the workspace and viewer. Find its last fitting
// byte with the real selector so changes to their JSON don't move the test.
func checkSelectionBoundary(t *testing.T, repo *store.SQLiteStore, workspace, field string, keys []store.RecordKey, pad func(*domain.Bootstrap, int), check func(*testing.T)) {
	t.Helper()
	refused := func(n int) bool {
		if err := repo.EditInstalledMetadataFixtureForTesting(t.Context(), workspace, []string{field}, func(data *domain.Bootstrap) {
			pad(data, n)
		}); err != nil {
			t.Fatal(err)
		}
		_, ok, err := repo.WorkspaceMetadataScoped(t.Context(), workspace, store.MetadataRecordScope{Read: keys})
		if err == store.ErrMetadataPageBudget {
			return true
		}
		if err != nil || !ok {
			t.Fatalf("selection with %d bytes: found=%t err=%v", n, ok, err)
		}
		return false
	}
	first := sort.Search(store.MetadataRecordPageMaxBytes, refused)
	if first == 0 || first == store.MetadataRecordPageMaxBytes {
		t.Fatalf("unexpected selection boundary %d", first)
	}
	for _, n := range []int{first - 1, first} {
		if refused(n) != (n == first) {
			t.Fatalf("selection boundary moved at %d bytes", n)
		}
		t.Run(fmt.Sprintf("padding-%d", n), check)
	}
}

func TestApplicationDocumentGrantedTeams(t *testing.T) {
	t.Run("bytes", func(t *testing.T) {
		grants := []string{"west", "central", "east"}
		var keys []store.RecordKey
		db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
			if data.TeamSettings == nil {
				data.TeamSettings = map[string]domain.TeamSettings{}
			}
			for i, id := range grants {
				data.Teams = append(data.Teams, domain.Team{ID: id, Name: id, Key: strings.ToUpper(id)})
				access := "public"
				if i == 1 {
					access = "restricted"
				}
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id, Access: access}
			}
		})
		for _, id := range grants {
			keys = append(keys, store.RecordKey{Kind: "teams", ID: id}, store.RecordKey{Kind: "teamSettings", ID: id})
		}
		checkSelectionBoundary(t, s.store, db.key, "teamSettings", keys, func(data *domain.Bootstrap, n int) {
			for i, id := range grants {
				policy := data.TeamSettings[id]
				policy.Description = strings.Repeat("x", (n+i)/len(grants))
				data.TeamSettings[id] = policy
			}
		}, func(t *testing.T) {
			for i, id := range grants {
				payload := fmt.Sprintf(`{"agentSession":{"document":{"inheritedTeamIds":["outside",%q]}}}`, id)
				got, err := s.agentSessionResourceReadable(t.Context(), domain.WebhookDelivery{WorkspaceKey: db.key, Payload: []byte(payload)}, grants)
				if err != nil || got != (i == 1) {
					t.Fatalf("%s readable=%t err=%v", id, got, err)
				}
			}
		})
	})
	var grants []string
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		for i := range 400 {
			id := fmt.Sprintf("grant%02d", i)
			grants = append(grants, id)
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("G%02d", i), Name: id})
			data.TeamSettings[id] = domain.TeamSettings{TeamID: id, Access: "public"}
		}
		data.TeamSettings[grants[399]] = domain.TeamSettings{TeamID: grants[399], Access: "restricted"}
	})
	defer s.store.SetMetadataWorkLimitForTesting(256 << 20)()
	for i, id := range grants {
		payload, err := json.Marshal(map[string]any{"agentSession": map[string]any{"document": domain.Document{InheritedTeamIDs: []string{"outside", id}}}})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.agentSessionResourceReadable(t.Context(), domain.WebhookDelivery{WorkspaceKey: db.key, Payload: payload}, grants)
		if err != nil || got != (i == 399) {
			t.Fatalf("%s readable=%t err=%v", id, got, err)
		}
	}
}

func TestReleaseDirectoryIssueList(t *testing.T) {
	for _, n := range []int{50, 60} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			db := newScaleDatabase(t)
			initial, err := db.repo.QueryIssueRecords(t.Context(), store.IssueRecordQuery{Workspace: db.key, Archived: "all"})
			if err != nil || len(initial.Items) < 2 {
				t.Fatalf("fixture issues: %d, err %v", len(initial.Items), err)
			}
			var wanted []string
			_, s := seedSettingsCollections(t, db, func(data *domain.Bootstrap) {
				data.Releases = nil
				for i := range n {
					release := domain.Release{ID: fmt.Sprintf("release_%02d", i), SlugID: fmt.Sprintf("v%02d", i)}
					if i == 0 || i == n-1 {
						id := initial.Items[len(wanted)].ID
						wanted = append(wanted, id)
						release.IssueIDs = []string{id}
					}
					data.Releases = append(data.Releases, release)
				}
			})
			page, err := s.store.QueryIssueRecords(t.Context(), store.IssueRecordQuery{Workspace: db.key, ReleaseIDs: []string{"release_00", fmt.Sprintf("v%02d", n-1)}, Archived: "all", IncludeTotal: true})
			if err != nil || page.Total != 2 || len(page.Items) != 2 || page.Items[0].ID == page.Items[1].ID {
				t.Fatalf("total %d, rows %d, err %v", page.Total, len(page.Items), err)
			}
			for _, issue := range page.Items {
				if !slices.Contains(wanted, issue.ID) {
					t.Fatalf("unexpected issue %s", issue.ID)
				}
			}
		})
	}
}

func TestScopedCollectionWriteInputs(t *testing.T) {
	collectionPageCases(t, checkScopedCollectionWriteInputs)
}

func checkScopedCollectionWriteInputs(t *testing.T, size int) {
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
		data.IntegrationConnections = connectionList(60)
		data.Webhooks = streamCollection(60, false)
		if size != 0 {
			padConnections(t, size, data.IntegrationConnections)
			data.Webhooks[0].TeamIDs = []string{strings.Repeat("x", size/2)}
			data.Webhooks[1].TeamIDs = []string{""}
			data.Webhooks[1].TeamIDs[0] = collectionPadding(t, size, data.Webhooks)
		}
		data.CycleSettings = map[string]domain.CycleSettings{}
		for i := range 60 {
			data.CycleSettings[fmt.Sprint(i)] = domain.CycleSettings{DurationWeeks: 2}
		}
	})
	for _, test := range []struct{ field, event, aggregate string }{
		{"webhooks", "webhook.updated", "application_webhooks"},
		{"integrationConnections", "integration.disconnected", "source59"},
		{"cycleSettings", "cycle.settings_defaults_migrated", ""},
	} {
		t.Run(test.field, func(t *testing.T) {
			ctx := t.Context()
			if test.field != "integrationConnections" {
				ctx = store.WithMetadataFields(ctx, test.field)
			}
			err := s.store.MutateWorkspaceScoped(ctx, db.key, test.event, test.aggregate, nil, store.MetadataRecordScope{Fields: []string{test.field}}, func(data *domain.Bootstrap) error {
				switch test.field {
				case "webhooks":
					if len(data.Webhooks) != 60 {
						return fmt.Errorf("hooks %d", len(data.Webhooks))
					}
					for i, hook := range streamCollection(60, false) {
						if hook.ID != data.Webhooks[i].ID {
							return fmt.Errorf("hook order at %d", i)
						}
					}
					data.Webhooks[59].Name = "updated"
				case "integrationConnections":
					if len(data.IntegrationConnections) != 60 {
						return fmt.Errorf("connections %d", len(data.IntegrationConnections))
					}
					for i, item := range connectionList(60) {
						if data.IntegrationConnections[i].ID != item.ID {
							return fmt.Errorf("connection order at %d", i)
						}
					}
					data.IntegrationConnections = data.IntegrationConnections[:59]
				case "cycleSettings":
					if len(data.CycleSettings) != 60 {
						return fmt.Errorf("teams %d", len(data.CycleSettings))
					}
					for i := range 60 {
						key := fmt.Sprint(i)
						setting := data.CycleSettings[key]
						if setting.DurationWeeks != 2 {
							return fmt.Errorf("missing team %s", key)
						}
						setting.Capacity = 4
						data.CycleSettings[key] = setting
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	saved := savedCollectionData(t, s.store, db.key)
	if len(saved.Webhooks) != 60 || saved.Webhooks[59].Name != "updated" || len(saved.IntegrationConnections) != 59 || len(saved.CycleSettings) != 60 {
		t.Fatal("missing collection change")
	}
	if size != 0 && (len(saved.Webhooks[0].TeamIDs) != 1 || len(saved.Webhooks[0].TeamIDs[0]) != size/2 || len(saved.IntegrationConnections[0].Config["value"]) != size/2) {
		t.Fatal("unrelated webhook or connection changed")
	}
	for i := range 60 {
		if saved.CycleSettings[fmt.Sprint(i)].Capacity != 4 {
			t.Fatalf("missing team %d", i)
		}
	}
}

func manySettingKeys(t *testing.T, data *domain.Bootstrap) {
	settings := populatedSettings(t, data.WorkspaceSettings)
	settings.AgentInstructions = "keep"
	settings.AllowedMCPConnectors = "approved"
	settings.FeatureFlags = map[string]bool{"triage-intelligence": false}
	settings.HIPAACompliance = false
	settings.SetMCPConnectors(true)
	raw, err := json.Marshal(settings)
	var keys map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &keys) != nil || len(keys) <= store.MetadataRecordBatchMaxKeys {
		t.Fatalf("fixture has %d settings", len(keys))
	}
	data.WorkspaceSettings = settings
}

func TestConnectorPolicySettingKeys(t *testing.T) {
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
		manySettingKeys(t, data)
		setApplicationPolicies(data, []applicationPolicy{{ID: "pending", Kind: "mcp", Shared: true, Status: "pending"}})
	})
	r := pointSettingsRequest(db.key, db.users[0], nil, "")
	r.SetPathValue("id", "pending")
	s.agent.ToolsEnabled, s.agent.WriteTools = true, true
	t.Run("authorization", func(t *testing.T) {
		data, item, err := s.connectorForRequest(r)
		if !errors.Is(err, store.ErrAuthForbidden) || item.ID != "pending" || data.WorkspaceSettings.AllowedMCPConnectors != "approved" {
			t.Fatalf("connector policy: %v", err)
		}
	})
	t.Run("discovery", func(t *testing.T) {
		grant := agentRunGrant{run: store.AgentRun{WorkspaceKey: db.key}, principal: agentRunPrincipal{UserID: db.users[0].ID}}
		tools, err := s.discoverAgentRunConnectors(t.Context(), &grant)
		if err != nil || len(tools) != 0 {
			t.Fatalf("tools %d err %v", len(tools), err)
		}
	})
	t.Run("call", func(t *testing.T) {
		tool := connectorTool{Definition: agentProviderTool{Name: "read"}, Policy: applicationPolicy{ID: "pending"}}
		ctx := context.WithValue(r.Context(), connectorToolsKey{}, []connectorTool{tool})
		_, err := s.executeConnectorTool(r.WithContext(ctx), domain.Bootstrap{Viewer: db.users[0]}, domain.AgentToolCall{Name: "read"})
		if err == nil || err.Error() != "MCP connection access was revoked" {
			t.Fatalf("call policy: %v", err)
		}
	})
	t.Run("headers", func(t *testing.T) {
		target := httptest.NewServer(http.NotFoundHandler())
		defer target.Close()
		body := fmt.Sprintf(`{"kind":"mcp","name":"new","url":%q,"headers":{"X-Test":"value"}}`, target.URL)
		w := httptest.NewRecorder()
		scaleCallWithOutputOwner(s, w, pointSettingsRequest(db.key, db.users[0], nil, body), (*server).saveApplicationPolicy)
		if w.Code != 403 || !strings.Contains(w.Body.String(), "Connector is not allowed") {
			t.Fatalf("policy status %d", w.Code)
		}
	})
}

func TestTriagePolicySettingKeys(t *testing.T) {
	var issue domain.Issue
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
		manySettingKeys(t, data)
		issue = domain.Issue{ID: "issue_test", Team: data.Teams[0]}
	})
	ctx := pointSettingsRequest(db.key, db.users[0], nil, "").Context()
	if _, err := s.generateTriageIntelligenceForIssuesBounded(ctx, db.key, []string{issue.ID}); !errors.Is(err, store.ErrNoMutation) {
		t.Errorf("generation: %v", err)
	}
	if _, _, err := s.runTriageIntelligenceBounded(ctx, mcpActor{WorkspaceKey: db.key}, store.IssueRecordQuery{}, issue, issue.ID, triageRunOptions{}); !errors.Is(err, errInvalid) {
		t.Errorf("triage policy: %v", err)
	}
	_, s = seedSettingsCollections(t, db, func(data *domain.Bootstrap) {
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		data.TeamSettings[issue.Team.ID] = domain.TeamSettings{TeamID: issue.Team.ID, TriageEnabled: true}
	})
	now := time.Now()
	issue.State.Type, issue.SuggestionsGeneratedAt = "backlog", &now
	if _, _, err := s.runTriageIntelligenceBounded(ctx, mcpActor{WorkspaceKey: db.key}, store.IssueRecordQuery{}, issue, issue.ID, triageRunOptions{reason: triageRunPending}); !errors.Is(err, store.ErrNoMutation) {
		t.Errorf("enabled triage: %v", err)
	}
}

func TestCodingPolicySettingKeys(t *testing.T) {
	collectionPageCases(t, checkCodingPolicySettingKeys)
}

func checkCodingPolicySettingKeys(t *testing.T, size int) {
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
		manySettingKeys(t, data)
		if size != 0 {
			data.WorkspaceSettings.WelcomeMessage = strings.Repeat("x", size/2)
			data.WorkspaceSettings.WelcomeMessageTitle = "x"
			data.WorkspaceSettings.WelcomeMessageTitle += collectionPadding(t, size, data.WorkspaceSettings)
		}
	})
	s.coding = &codingServices{}
	s.initCodingCore(s.coding)
	var got codingSettingsView
	callCollectionHandler(t, db, s, (*server).updateCodingSettings, `{"enabled":true}`, 200, &got)
	saved := savedCollectionData(t, s.store, db.key).WorkspaceSettings
	if !got.Enabled || !codingSettingsFor(saved).Enabled || saved.AgentInstructions != "keep" || size != 0 && len(saved.WelcomeMessage) != size/2 {
		t.Fatal("incomplete settings")
	}
}

func TestDocumentPermissionsUserDirectory(t *testing.T) {
	t.Run("bytes", func(t *testing.T) {
		keys := []store.RecordKey{{Kind: "users", ID: "wide-a"}, {Kind: "users", ID: "wide-b"}}
		db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
			for _, key := range keys {
				data.Users = append(data.Users, domain.User{ID: key.ID, Name: key.ID, Active: true})
			}
		})
		s.store.SetDefaultViewerForTesting(t, db.users[0])
		s.uploadPath = t.TempDir()
		handler := db.handlerFor(t, s, false)
		doc := requestJSON[domain.Document](t, handler, "POST", "/api/documents", map[string]string{"title": "Sharing"}, 201)
		role := "viewer"
		checkSelectionBoundary(t, s.store, db.key, "users", keys, func(data *domain.Bootstrap, n int) {
			for i, key := range keys {
				index := slices.IndexFunc(data.Users, func(u domain.User) bool { return u.ID == key.ID })
				data.Users[index].AvatarURL = strings.Repeat("x", (n+i)/2)
			}
		}, func(t *testing.T) {
			var permissions []domain.DocumentPermission
			for _, key := range keys {
				permissions = append(permissions, domain.DocumentPermission{SubjectType: "user", SubjectID: key.ID, Role: role})
			}
			got := requestJSON[[]domain.DocumentPermission](t, handler, "PUT", "/api/documents/"+doc.ID+"/permissions", map[string]any{"permissions": permissions}, 200)
			if len(got) != 3 || got[0].SubjectID != keys[0].ID || got[1].SubjectID != keys[1].ID || got[0].Role != role || got[1].Role != role || got[2].Role != "owner" {
				t.Fatalf("unexpected permissions %v", got)
			}
			role = "editor"
		})
	})
	var permissions []domain.DocumentPermission
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
		for i := range 800 {
			id := fmt.Sprintf("reader%02d", i)
			data.Users = append(data.Users, domain.User{ID: id, Name: id, Active: true})
			permissions = append(permissions, domain.DocumentPermission{SubjectType: "user", SubjectID: id, Role: "viewer"})
		}
	})
	s.store.SetDefaultViewerForTesting(t, db.users[0])
	s.uploadPath = t.TempDir()
	handler := db.handlerFor(t, s, false)
	doc := requestJSON[domain.Document](t, handler, "POST", "/api/documents", map[string]string{"title": "Team notes"}, 201)
	defer s.store.SetMetadataWorkLimitForTesting(256 << 20)()
	grants := requestJSON[[]domain.DocumentPermission](t, handler, "PUT", "/api/documents/"+doc.ID+"/permissions", map[string]any{"permissions": permissions}, 200)
	if len(grants) != 801 {
		t.Fatalf("got %d grants", len(grants))
	}
	for _, p := range permissions {
		if !slices.ContainsFunc(grants, func(grant domain.DocumentPermission) bool {
			return grant.SubjectID == p.SubjectID && grant.Role == p.Role
		}) {
			t.Fatalf("missing %s", p.SubjectID)
		}
	}
}

func TestProjectDisplayDefaultDirectory(t *testing.T) {
	display := map[string]int{}
	for i := range 60 {
		display[fmt.Sprintf("column%02d", i)] = i
	}
	raw, err := json.Marshal(display)
	if err != nil {
		t.Fatal(err)
	}
	db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) { data.ProjectDisplayDefault = raw })
	display["column59"] = 100
	body, err := json.Marshal(map[string]any{"display": display})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]int
	callCollectionHandler(t, db, s, (*server).updateProjectDisplayDefault, string(body), 200, &got)
	var saved map[string]int
	if err := json.Unmarshal(savedCollectionData(t, s.store, db.key).ProjectDisplayDefault, &saved); err != nil || !maps.Equal(got, display) || !maps.Equal(saved, display) {
		t.Fatal("incomplete display defaults")
	}
}

func TestUsernameDirectoryWrite(t *testing.T) {
	for _, layout := range []string{"split", "split-settings", "inline"} {
		t.Run(layout, func(t *testing.T) {
			allSettings := layout != "split"
			db, s := settingsCollectionFixture(t, func(data *domain.Bootstrap) {
				data.Members = []domain.WorkspaceMember{}
				if data.UserSettings == nil {
					data.UserSettings = map[string]domain.UserSettings{}
				}
				for i := range 60 {
					id := fmt.Sprintf("user%02d", i)
					data.Users = append(data.Users, domain.User{ID: id, Name: id, Active: true})
					if layout == "inline" {
						data.Members = append(data.Members, domain.WorkspaceMember{User: data.Users[len(data.Users)-1], Role: "member", Status: "active"})
					}
					if i == 59 || allSettings {
						data.UserSettings[id] = domain.UserSettings{UserID: id, Username: id}
					}
				}
			})
			user := db.users[0].ID
			var users, members, settingsCount int
			err := s.store.MutateMemberUsername(t.Context(), db.key, user, "updated", func(data *domain.Bootstrap) error {
				users, members, settingsCount = len(data.Users), len(data.Members), len(data.UserSettings)
				for i := range 60 {
					id := fmt.Sprintf("user%02d", i)
					if (i == 59 || allSettings) && data.UserSettings[id].Username != id {
						return fmt.Errorf("missing username %s", id)
					}
					if !slices.ContainsFunc(data.Users, func(u domain.User) bool { return u.ID == id }) {
						return fmt.Errorf("missing %s", id)
					}
				}
				settings := data.UserSettings[user]
				settings.UserID, settings.Username = user, "updated"
				data.UserSettings[user] = settings
				return nil
			})
			if err != nil {
				t.Fatalf("username write with callback users=%d members=%d settings=%d: %v", users, members, settingsCount, err)
			}
			saved := savedCollectionData(t, s.store, db.key)
			if saved.UserSettings[user].Username != "updated" || saved.UserSettings["user59"].Username != "user59" {
				t.Fatal("incomplete usernames")
			}
		})
	}
}
