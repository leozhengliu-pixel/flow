package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// deliveryOutcomesCoordinator is a pass-through workspace lock. It counts the
// worker's lock acquisitions and runs an injected peer write on the worker's
// claim lock, before the claim callback reloads its preimage. Peer writes are
// not themselves intercepted.
type deliveryOutcomesCoordinator struct {
	mu     sync.Mutex
	peer   bool
	locks  int
	before func(lock int)
}

func (c *deliveryOutcomesCoordinator) WithWorkspaceLock(ctx context.Context, workspace string, apply func() error) error {
	c.mu.Lock()
	if c.peer {
		c.mu.Unlock()
		return apply()
	}
	c.locks++
	lock, before := c.locks, c.before
	c.peer = true
	c.mu.Unlock()
	if before != nil {
		before(lock)
	}
	c.mu.Lock()
	c.peer = false
	c.mu.Unlock()
	return apply()
}

type deliveryOutcomesRequest struct {
	Path, ContentType, Delivery, Event, Authorization string
	Timestamp, Signature                              string
	Body                                              string
}

type deliveryOutcomesCase struct {
	name string
	// seed edits the common fixture: duplicate delivery and connection IDs
	// with the selected first occurrences, a Document shadow and a webhook.
	seed func(data *domain.Bootstrap, endpoint, other string)
	env  map[string]string
	// secret is the key a receiver verifies with; empty means unsigned.
	secret    string
	status    int
	workspace string
	// lastAttempt expects that no automatic attempt follows a failure.
	lastAttempt bool
	// peerClaim runs on the claim lock, before the claim callback.
	peerClaim func(data *domain.Bootstrap)
	// peerNetwork runs while the outbound request is held.
	peerNetwork func(data *domain.Bootstrap)
}

func deliveryOutcomesCases() []deliveryOutcomesCase {
	deleteDelivery := func(data *domain.Bootstrap) { data.IntegrationDeliveries = data.IntegrationDeliveries[:0] }
	promoteDuplicate := func(data *domain.Bootstrap) { data.IntegrationDeliveries = data.IntegrationDeliveries[1:] }
	deleteConnection := func(data *domain.Bootstrap) { data.IntegrationConnections = data.IntegrationConnections[2:] }
	return []deliveryOutcomesCase{
		{name: "delivered-signed-token", secret: "sw510-config-value", status: http.StatusNoContent,
			env: map[string]string{"FLOW_INTEGRATION_SW510_TOKEN": "sw510-token-value"}},
		{name: "failed-retry", secret: "sw510-config-value", status: http.StatusBadGateway},
		{name: "failed-final-attempt", secret: "sw510-config-value", status: http.StatusInternalServerError,
			seed: func(data *domain.Bootstrap, _, _ string) { data.IntegrationDeliveries[0].Attempts = 7 }},
		{name: "failed-retry-after-two-days", secret: "sw510-config-value", status: http.StatusBadGateway, lastAttempt: true,
			seed: func(data *domain.Bootstrap, _, _ string) {
				data.IntegrationDeliveries[0].CreatedAt = data.IntegrationDeliveries[0].CreatedAt.Add(-48 * time.Hour)
			}},
		{name: "delivered-after-final-failure-window", secret: "sw510-config-value", status: http.StatusOK,
			seed: func(data *domain.Bootstrap, _, _ string) {
				data.IntegrationDeliveries[0].Attempts, data.IntegrationDeliveries[0].Status = 7, "pending"
				data.IntegrationDeliveries[0].NextAttemptAt, data.IntegrationDeliveries[0].LastError = nil, ""
			}},
		{name: "permanent-retry-limit",
			seed: func(data *domain.Bootstrap, _, _ string) { data.IntegrationDeliveries[0].Attempts = 8 }},
		{name: "not-retryable-delivered",
			seed: func(data *domain.Bootstrap, _, _ string) { data.IntegrationDeliveries[0].Status = "delivered" }},
		{name: "not-retryable-delivering",
			seed: func(data *domain.Bootstrap, _, _ string) { data.IntegrationDeliveries[0].Status = "delivering" }},
		{name: "hipaa-disabled-processing",
			seed: func(data *domain.Bootstrap, _, _ string) { data.WorkspaceSettings.HIPAACompliance = true }},
		{name: "disabled-connection-status-still-delivers", secret: "sw510-config-value", status: http.StatusAccepted,
			seed: func(data *domain.Bootstrap, _, _ string) { data.IntegrationConnections[0].Status = "disabled" }},
		{name: "missing-workspace", workspace: "sw510-missing-workspace"},
		{name: "missing-delivery", seed: func(data *domain.Bootstrap, _, _ string) { deleteDelivery(data) }},
		{name: "deleted-target-connection", seed: func(data *domain.Bootstrap, _, _ string) { deleteConnection(data) }},
		{name: "empty-endpoint", seed: func(data *domain.Bootstrap, _, _ string) {
			data.IntegrationConnections[0].Config = map[string]string{"deliveryURL": "  "}
		}},
		{name: "unsupported-endpoint", seed: func(data *domain.Bootstrap, _, _ string) {
			data.IntegrationConnections[0].Config = map[string]string{"deliveryURL": "ftp://example.invalid/hook"}
		}},
		{name: "secret-from-named-env", secret: "sw510-named-env-value", status: http.StatusNoContent,
			env: map[string]string{"FLOW_INTEGRATION_SW510_SECRET": " sw510-named-env-value "},
			seed: func(data *domain.Bootstrap, _, _ string) {
				data.IntegrationConnections[0].Config["deliverySecretEnv"] = " FLOW_INTEGRATION_SW510_SECRET "
			}},
		{name: "secret-env-outside-namespace-ignored", secret: "sw510-config-value", status: http.StatusNoContent,
			env: map[string]string{"SW510_OUTSIDE_SECRET": "sw510-outside-value"},
			seed: func(data *domain.Bootstrap, _, _ string) {
				data.IntegrationConnections[0].Config["deliverySecretEnv"] = "SW510_OUTSIDE_SECRET"
			}},
		{name: "secret-from-provider-webhook-env", secret: "sw510-provider-value", status: http.StatusNoContent,
			env: map[string]string{"FLOW_INTEGRATION_FIXTURE_WEBHOOK_SECRET": "sw510-provider-value"},
			seed: func(data *domain.Bootstrap, _, _ string) {
				delete(data.IntegrationConnections[0].Config, "deliverySecret")
				data.IntegrationConnections[0].Config["deliverySecretEnv"] = "FLOW_INTEGRATION_SW510_UNSET"
			}},
		{name: "secret-provider-delivery-env-precedence", secret: "sw510-provider-delivery", status: http.StatusNoContent,
			env: map[string]string{
				"FLOW_INTEGRATION_FIXTURE_DELIVERY_SECRET": "sw510-provider-delivery",
				"FLOW_INTEGRATION_FIXTURE_WEBHOOK_SECRET":  "sw510-provider-webhook",
			},
			seed: func(data *domain.Bootstrap, _, _ string) {
				delete(data.IntegrationConnections[0].Config, "deliverySecret")
			}},
		{name: "unsigned-no-secret", status: http.StatusNoContent,
			seed: func(data *domain.Bootstrap, _, _ string) {
				delete(data.IntegrationConnections[0].Config, "deliverySecret")
				data.IntegrationConnections[0].Config["deliveryTokenEnv"] = "SW510_OUTSIDE_TOKEN"
			},
			env: map[string]string{"SW510_OUTSIDE_TOKEN": "sw510-outside-token"}},
		{name: "payload-without-previous-values", secret: "sw510-config-value", status: http.StatusNoContent,
			seed: func(data *domain.Bootstrap, _, _ string) { data.IntegrationDeliveries[0].PreviousValues = nil }},
		{name: "peer-claimed-before-claim",
			peerClaim: func(data *domain.Bootstrap) { data.IntegrationDeliveries[0].Status = "delivering" }},
		{name: "peer-exhausted-before-claim",
			peerClaim: func(data *domain.Bootstrap) { data.IntegrationDeliveries[0].Attempts = 8 }},
		{name: "peer-deleted-delivery-before-claim", peerClaim: deleteDelivery},
		{name: "peer-deleted-connection-before-claim", peerClaim: deleteConnection},
		{name: "peer-promoted-duplicate-before-claim", secret: "sw510-config-value", status: http.StatusNoContent,
			peerClaim: promoteDuplicate},
		{name: "peer-hipaa-before-claim", secret: "sw510-config-value", status: http.StatusNoContent,
			peerClaim: func(data *domain.Bootstrap) { data.WorkspaceSettings.HIPAACompliance = true }},
		{name: "peer-payload-before-claim", secret: "sw510-config-value", status: http.StatusNoContent,
			peerClaim: func(data *domain.Bootstrap) {
				data.IntegrationDeliveries[0].Payload = json.RawMessage(`{"id":"peer","body":"claimed bytes"}`)
				data.IntegrationDeliveries[0].EventType = "issue.peer"
			}},
		{name: "peer-deleted-delivery-during-network", secret: "sw510-config-value", status: http.StatusNoContent,
			peerNetwork: deleteDelivery},
		{name: "peer-deleted-connection-during-network", secret: "sw510-config-value", status: http.StatusNoContent,
			peerNetwork: deleteConnection},
		{name: "peer-promoted-duplicate-during-network", secret: "sw510-config-value", status: http.StatusNoContent,
			peerNetwork: promoteDuplicate},
		{name: "peer-status-during-network", secret: "sw510-config-value", status: http.StatusNoContent,
			peerNetwork: func(data *domain.Bootstrap) { data.IntegrationDeliveries[0].Status = "failed" }},
	}
}

func deliveryOutcomesSeed(t *testing.T, repo *store.SQLiteStore, workspace, id, connection, replacement, endpoint, other string, test deliveryOutcomesCase) {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw510_seed", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.HIPAACompliance = false
		data.Webhooks = []domain.Webhook{{ID: id + "-hook", Enabled: true, URL: "https://example.invalid/hook"}}
		data.Documents = []domain.Document{{ID: id + "-shadow", ContentData: map[string]any{"id": id, "marker": "earlier aggregate"}}}
		data.IntegrationConnections = []domain.IntegrationConnection{
			{ID: connection, Provider: "fixture", Status: "connected", DeliveryAttempts: 3, LastError: "older", Scopes: []string{}, Channels: []string{"sw510"},
				Config: map[string]string{"deliveryURL": " " + endpoint + " ", "deliverySecret": " sw510-config-value ", "deliveryTokenEnv": "FLOW_INTEGRATION_SW510_TOKEN"}},
			{ID: connection, Provider: "fixture", Config: map[string]string{"deliveryURL": other, "deliverySecret": "duplicate"}, DeliveryAttempts: 71, Scopes: []string{}, Channels: []string{}},
			{ID: replacement, Provider: "fixture", Config: map[string]string{"deliveryURL": other}, DeliveryAttempts: 11, Scopes: []string{}, Channels: []string{}},
		}
		data.IntegrationDeliveries = []domain.IntegrationDelivery{
			{ID: id, ConnectionID: connection, EventType: "issue.updated", ResourceID: "sw510-resource", Channel: "sw510",
				Status: "failed", Attempts: 1, LastError: "HTTP 500",
				Payload: json.RawMessage(`{"id":"outbound","body":"exact <>&","n":9007199254740993}`), PreviousValues: json.RawMessage(`{"status":"before"}`),
				CreatedAt: at, UpdatedAt: at, NextAttemptAt: new(at.Add(time.Minute))},
			{ID: id, ConnectionID: replacement, EventType: "untouched", Status: "pending", Attempts: 0, Payload: json.RawMessage(`{"later":true}`), CreatedAt: at, UpdatedAt: at},
		}
		if test.seed != nil {
			test.seed(data, endpoint, other)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func deliveryOutcomesMutate(t *testing.T, repo *store.SQLiteStore, workspace string, edit func(*domain.Bootstrap)) {
	t.Helper()
	// Runs on the destination's handler goroutine too: report, never FailNow.
	if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
		t.Error("peer reload", err)
		return
	}
	if err := repo.ReloadWorkspace(context.WithoutCancel(t.Context()), workspace); err != nil {
		t.Error("peer reload", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
	defer cancel()
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "scale_p21.sw510_peer", "", nil, func(data *domain.Bootstrap) error {
		edit(data)
		return nil
	}); err != nil {
		t.Error("peer write", err)
	}
}

func TestDeliveryRetryOutcomes(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	t.Run(config.Driver, func(t *testing.T) {
		repo := openScaleServerTestStore(t, config)
		peer := openScaleServerTestStore(t, config)
		f := resourceAccessScaleFixture(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw510-")
		id, connection, replacement := prefix+"delivery", prefix+"connection", prefix+"replacement"
		for _, test := range deliveryOutcomesCases() {
			for _, reload := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/reload=%t", test.name, reload), func(t *testing.T) {
					for name, value := range test.env {
						t.Setenv(name, value)
					}
					deliveryOutcomesRun(t, repo, peer, workspace, id, connection, replacement, test, reload)
				})
			}
		}
	})
}

func deliveryOutcomesRun(t *testing.T, repo, peer *store.SQLiteStore, workspace, id, connection, replacement string, test deliveryOutcomesCase, reload bool) {
	t.Helper()
	var requests []deliveryOutcomesRequest
	var requestMu sync.Mutex
	var wrongEndpoint atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wrongEndpoint.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer other.Close()
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		request := deliveryOutcomesRequest{
			Path: r.URL.Path, ContentType: r.Header.Get("Content-Type"), Delivery: r.Header.Get("X-Flow-Delivery"),
			Event: r.Header.Get("X-Flow-Event"), Authorization: r.Header.Get("Authorization"), Body: string(body),
		}
		if timestamp := r.Header.Get("X-Flow-Timestamp"); timestamp != "" {
			request.Timestamp = "<present>"
			mac := hmac.New(sha256.New, []byte(test.secret))
			_, _ = mac.Write([]byte(timestamp + "." + string(body)))
			request.Signature = "<invalid>"
			if test.secret != "" && r.Header.Get("X-Flow-Signature-256") == "sha256="+hex.EncodeToString(mac.Sum(nil)) {
				request.Signature = "<valid for the case secret>"
			}
		} else if r.Header.Get("X-Flow-Signature-256") != "" {
			request.Signature = "<signature without timestamp>"
		}
		requestMu.Lock()
		requests = append(requests, request)
		requestMu.Unlock()
		if test.peerNetwork != nil {
			deliveryOutcomesMutate(t, peer, workspace, test.peerNetwork)
		}
		w.WriteHeader(test.status)
	}))
	defer destination.Close()
	deliveryOutcomesSeed(t, repo, workspace, id, connection, replacement, destination.URL, other.URL, test)
	if reload {
		reloadDeliveryWorkspace(t, repo, workspace)
	}
	decodes := repo.WorkspaceMetadataDecodes()
	want, found := repo.WorkspaceMetadataFields(workspace, "integrationDeliveries", "integrationConnections", "workspaceSettings")
	if !found {
		t.Fatal("delivery seed is missing")
	}
	if test.peerClaim != nil {
		test.peerClaim(&want)
	}
	var webhooks, realtime []string
	var eventsMu sync.Mutex
	repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		if event.Type != "integration_delivery.claimed" && event.Type != "integration_delivery.retry" {
			return
		}
		eventsMu.Lock()
		webhooks = append(webhooks, event.Type+"/"+event.AggregateID)
		eventsMu.Unlock()
	})
	repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type != "integration_delivery.claimed" && event.Type != "integration_delivery.retry" {
			return
		}
		eventsMu.Lock()
		realtime = append(realtime, event.Type+"/"+event.AggregateID)
		eventsMu.Unlock()
	})
	coordinator := &deliveryOutcomesCoordinator{before: func(lock int) {
		if lock == 1 && test.peerClaim != nil {
			deliveryOutcomesMutate(t, peer, workspace, test.peerClaim)
		}
	}}
	repo.SetWorkspaceCoordinator(coordinator)
	key := workspace
	if test.workspace != "" {
		key = test.workspace
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/integration-deliveries/"+id+"/retry", nil)
	request.Header.Set("X-Workspace-Key", key)
	request.SetPathValue("id", id)
	(&server{store: repo, authDisabled: true}).retryIntegrationDelivery(recorder, request)
	repo.SetWorkspaceCoordinator(nil)
	repo.SetWebhookSink(nil)
	repo.SetRealtimeSink(nil)
	if wrongEndpoint.Load() {
		t.Fatal("worker called a non-first or peer-replaced endpoint")
	}
	wantHTTP := http.StatusOK
	switch test.name {
	case "permanent-retry-limit", "not-retryable-delivered", "not-retryable-delivering", "hipaa-disabled-processing", "peer-exhausted-before-claim", "peer-claimed-before-claim":
		wantHTTP = http.StatusConflict
	case "missing-workspace", "missing-delivery", "deleted-target-connection", "peer-deleted-delivery-before-claim", "peer-deleted-connection-before-claim", "peer-deleted-delivery-during-network", "peer-deleted-connection-during-network":
		wantHTTP = http.StatusNotFound
	case "empty-endpoint", "unsupported-endpoint":
		wantHTTP = http.StatusUnprocessableEntity
	case "peer-promoted-duplicate-during-network", "peer-status-during-network":
		wantHTTP = http.StatusInternalServerError
	}
	if recorder.Code != wantHTTP || !json.Valid(recorder.Body.Bytes()) {
		t.Fatalf("retry route returned %d, want %d with valid JSON", recorder.Code, wantHTTP)
	}
	var publications []string
	if test.status == 0 {
		if len(requests) != 0 {
			t.Fatal("refused delivery reached the network")
		}
	} else {
		if len(requests) != 1 || len(want.IntegrationDeliveries) == 0 {
			t.Fatalf("expected one outbound request for the selected delivery, got %d", len(requests))
		}
		selected := &want.IntegrationDeliveries[0]
		wantRequest := deliveryOutcomesRequest{Path: "/", ContentType: "application/json", Body: string(integrationDeliveryPayload(*selected))}
		if test.secret != "" {
			wantRequest.Delivery, wantRequest.Event = id, selected.EventType
			wantRequest.Timestamp, wantRequest.Signature = "<present>", "<valid for the case secret>"
		}
		if token := test.env["FLOW_INTEGRATION_SW510_TOKEN"]; token != "" {
			wantRequest.Authorization = "Bearer " + token
		}
		if requests[0] != wantRequest {
			t.Fatal("outbound path, headers, signature or payload changed")
		}
		publications = append(publications, "integration_delivery.claimed/"+id)
		selected.Status = "delivering"
		if test.peerNetwork != nil {
			test.peerNetwork(&want)
		}
	}
	reloadDeliveryWorkspace(t, peer, workspace)
	stored, found := peer.WorkspaceMetadataFields(workspace, "integrationDeliveries", "integrationConnections")
	if !found || len(stored.IntegrationDeliveries) != len(want.IntegrationDeliveries) || len(stored.IntegrationConnections) != len(want.IntegrationConnections) {
		t.Fatal("SQL reload changed delivery or connection occurrence counts")
	}
	if wantHTTP == http.StatusOK {
		var result domain.IntegrationDelivery
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		selected := &want.IntegrationDeliveries[0]
		selected.Attempts++
		selected.Status, selected.LastError, selected.NextAttemptAt = "delivered", "", nil
		if test.status >= 300 {
			selected.Status, selected.LastError = "failed", fmt.Sprintf("HTTP %d", test.status)
			if !test.lastAttempt {
				selected.NextAttemptAt = new(result.UpdatedAt.Add(time.Duration(1<<min(selected.Attempts, 6)) * time.Minute))
			}
		}
		if !result.UpdatedAt.After(selected.UpdatedAt) || !reflect.DeepEqual(stored.IntegrationDeliveries[0], result) {
			t.Fatal("retry result lacks a new timestamp or differs from the persisted delivery")
		}
		selected.UpdatedAt = result.UpdatedAt
		index := slices.IndexFunc(want.IntegrationConnections, func(row domain.IntegrationConnection) bool { return row.ID == selected.ConnectionID })
		if index < 0 {
			t.Fatal("expected updated connection is missing")
		}
		updated := &want.IntegrationConnections[index]
		updated.DeliveryAttempts++
		updated.LastDeliveryAt, updated.LastError = &result.UpdatedAt, selected.LastError
		publications = append(publications, "integration_delivery.retry/"+id)
	} else if test.status != 0 && len(want.IntegrationDeliveries) > 0 && want.IntegrationDeliveries[0].EventType != "untouched" {
		want.IntegrationDeliveries[0].UpdatedAt = stored.IntegrationDeliveries[0].UpdatedAt
	}
	if !slices.Equal(webhooks, publications) || !slices.Equal(realtime, publications) {
		t.Fatalf("retry published %d webhooks and %d realtime events, want ordered claim and retry prefix of length %d", len(webhooks), len(realtime), len(publications))
	}
	if !reflect.DeepEqual(stored.IntegrationDeliveries, want.IntegrationDeliveries) || !reflect.DeepEqual(stored.IntegrationConnections, want.IntegrationConnections) {
		t.Fatal("retry changed persisted delivery or connection fields or order")
	}
	native, closeNative := deliveryWorkerNative(t, repo, workspace)
	for field, expected := range map[string]any{"integrationDeliveries": stored.IntegrationDeliveries, "integrationConnections": stored.IntegrationConnections} {
		var installed any
		if err := json.Unmarshal(native[field], &installed); err != nil {
			t.Fatal(err)
		}
		scaleEqualJSON(t, expected, installed)
	}
	closeNative()
	if repo.MetadataWorkUsedForTesting() != 0 || repo.WorkspaceMetadataDecodes() != decodes {
		t.Fatal("retry retained work or decoded full metadata")
	}
}

// The sequenced and racing workers must claim one delivery exactly once.
func TestConcurrentWorkers(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw510-workers-")
		id, connection, replacement := prefix+"delivery", prefix+"connection", prefix+"replacement"
		for _, racing := range []bool{false, true} {
			t.Run(fmt.Sprintf("racing=%t", racing), func(t *testing.T) {
				for _, reload := range []bool{false, true} {
					t.Run(fmt.Sprintf("reload=%t", reload), func(t *testing.T) {
						var requests atomic.Int32
						received := make(chan struct{}, 2)
						release := make(chan struct{})
						var releaseOnce sync.Once
						finish := func() { releaseOnce.Do(func() { close(release) }) }
						destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							_, _ = io.Copy(io.Discard, r.Body)
							requests.Add(1)
							received <- struct{}{}
							<-release
							w.WriteHeader(http.StatusNoContent)
						}))
						defer destination.Close()
						defer finish()
						deliveryOutcomesSeed(t, repo, workspace, id, connection, replacement, destination.URL, destination.URL, deliveryOutcomesCase{})
						if reload {
							reloadDeliveryWorkspace(t, repo, workspace)
						}
						decodes := repo.WorkspaceMetadataDecodes()
						var events atomic.Int32
						repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
							if strings.HasPrefix(event.Type, "integration_delivery.") {
								events.Add(1)
							}
						})
						defer repo.SetWebhookSink(nil)
						service := &server{store: repo, authDisabled: true}
						type call struct {
							value domain.IntegrationDelivery
							err   error
						}
						run := func(done chan<- call) {
							value, err := service.processIntegrationDelivery(t.Context(), workspace, id)
							done <- call{value, err}
						}
						first, second := make(chan call, 1), make(chan call, 1)
						waitForClaim := func() {
							t.Helper()
							select {
							case <-received:
							case <-time.After(30 * time.Second):
								t.Fatal("neither worker reached the outbound request")
							}
						}
						var calls []call
						if racing {
							go run(first)
							go run(second)
							waitForClaim()
							// One of them holds the network; the other must
							// finish with a conflict without reaching it.
							var refused call
							select {
							case refused = <-first:
							case refused = <-second:
							case <-time.After(30 * time.Second):
								t.Fatal("second worker did not finish while the first held the network")
							}
							finish()
							var delivered call
							select {
							case delivered = <-first:
							case delivered = <-second:
							}
							calls = []call{delivered, refused}
						} else {
							go run(first)
							waitForClaim()
							run(second)
							refused := <-second
							finish()
							calls = []call{<-first, refused}
						}
						reloadDeliveryWorkspace(t, repo, workspace)
						state, found := repo.WorkspaceMetadataFields(workspace, "integrationDeliveries", "integrationConnections")
						if requests.Load() != 1 || calls[0].err != nil || calls[0].value.Status != "delivered" || calls[0].value.Attempts != 2 || events.Load() != 2 {
							t.Fatal("concurrent workers did not deliver exactly once", requests.Load(), calls[0].err, events.Load())
						}
						if !errors.Is(calls[1].err, errConflict) || calls[1].value.ID != "" {
							t.Fatal("second worker was not refused with a conflict", calls[1].err)
						}
						if !found || len(state.IntegrationDeliveries) != 2 || !reflect.DeepEqual(state.IntegrationDeliveries[0], calls[0].value) || state.IntegrationDeliveries[1].EventType != "untouched" || state.IntegrationDeliveries[1].Attempts != 0 || len(state.IntegrationConnections) != 3 || state.IntegrationConnections[0].DeliveryAttempts != 4 || state.IntegrationConnections[1].DeliveryAttempts != 71 || state.IntegrationConnections[2].DeliveryAttempts != 11 {
							t.Fatal("concurrent completion changed the stored result or duplicate occurrence order")
						}
						if repo.MetadataWorkUsedForTesting() != 0 || repo.WorkspaceMetadataDecodes() != decodes {
							t.Fatal("concurrent workers retained work or decoded full metadata")
						}
					})
				}
			})
		}
	}
}
