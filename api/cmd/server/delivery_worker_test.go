package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestIntegrationEnvelopeDifferential(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.data.Workspace.URLKey)
		if err != nil {
			t.Fatal(err)
		}
		service := &server{store: view}
		for index, input := range []struct{ payload, previous string }{
			{`{"id":"one"}`, ``},
			{`{"id":"one","previousValues":"replace"}`, `{"before":true}`},
			{`{"id":"first","id":"last","x":1e-7}`, `[null,2,"<>&\u2028"]`},
			{`null`, `{"unused":true}`},
			{`[1,2]`, `{"unused":true}`},
			{`{"id":"unterminated"`, `{"unused":true}`},
			{`{"id":"valid"}`, `{"invalid"`},
			{`{"n":1e999}`, `{"unused":true}`},
			{`{"body":"` + strings.Repeat("large supported payload ", 180000) + `"}`, `{"before":"large"}`},
		} {
			t.Run(fmt.Sprint(index), func(t *testing.T) {
				delivery := domain.IntegrationDelivery{Payload: json.RawMessage(input.payload), PreviousValues: json.RawMessage(input.previous)}
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				expected := integrationDeliveryPayload(delivery)
				payload, close, err := service.prepareBoundedIntegrationEnvelope(context.WithoutCancel(ctx), delivery)
				if err != nil || !bytes.Equal(expected, payload) {
					t.Fatal("bounded envelope differs from literal JSON handling", err)
				}
				if view.MetadataWorkUsedForTesting() == 0 {
					t.Fatal("encoded network envelope escaped ownership")
				}
				close()
				close()
				if view.MetadataWorkUsedForTesting() != 0 || view.WorkspaceMetadataDecodes() != 0 {
					t.Fatal("network envelope leaked work or decoded metadata")
				}
			})
		}
	}
}

func integrationDeliveryPayload(delivery domain.IntegrationDelivery) []byte {
	if len(delivery.PreviousValues) == 0 {
		return bytes.Clone(delivery.Payload)
	}
	var envelope map[string]any
	if json.Unmarshal(delivery.Payload, &envelope) != nil || envelope == nil {
		return bytes.Clone(delivery.Payload)
	}
	var previous any
	if json.Unmarshal(delivery.PreviousValues, &previous) != nil {
		return bytes.Clone(delivery.Payload)
	}
	envelope["previousValues"] = previous
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return bytes.Clone(delivery.Payload)
	}
	return encoded
}

func deliveryWorkerNative(t *testing.T, repo *store.SQLiteStore, workspace string) (map[string]json.RawMessage, func()) {
	t.Helper()
	result := map[string]json.RawMessage{}
	// Keep the installed output available for the SQL-reloaded assertions.
	ctx := store.WithWriteReserveForTesting(t.Context())
	read, found, err := repo.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		t.Fatal("native installed worker fixture", found, err)
	}
	closes := []func(){read.Close}
	close := func() {
		for index := len(closes) - 1; index >= 0; index-- {
			closes[index]()
		}
	}
	t.Cleanup(close)
	for _, field := range []string{"integrationDeliveries", "integrationConnections"} {
		work, err := repo.BeginMetadataJSONRead(ctx)
		if err != nil {
			t.Fatal(err)
		}
		closes = append(closes, work.Close)
		buffer := &automationCycleScheduleStream{work: work, ctx: ctx}
		if err := read.StreamFieldJSON(ctx, field, buffer); err != nil {
			t.Fatal("stream native worker occurrences", err)
		}
		result[field] = buffer.Bytes()
	}
	return result, close
}

func processCPU(t *testing.T) time.Duration {
	t.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatal(err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

func reloadDeliveryWorkspace(t *testing.T, repo *store.SQLiteStore, workspace string) {
	t.Helper()
	before := repo.WorkspaceMetadataDecodes()
	if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	if repo.WorkspaceMetadataDecodes() != before || !repo.InstalledWorkspaceForTesting(workspace) {
		t.Fatal("SQL reload did not install the delivery fixture with bounded metadata")
	}
}

func TestDeliveryWorkerNetworkAndCAS(t *testing.T) {
	deliveryWorkerNetworkAndCAS(t, []string{
		"delivered", "large-delivered", "failed", "canceled-network",
		"attempts-cas", "status-cas", "connection-move", "hipaa-after-claim",
	})
}

func deliveryWorkerNetworkAndCAS(t *testing.T, modes []string) {
	deliveryWorker(t, modes, nil)
}

const (
	nearLimitSplit      = "near-limit-split"
	nearLimitInline     = "near-limit-inline"
	halfSizeSplit       = "half-size-split"
	halfSizeInline      = "half-size-inline"
	nearLimitBodyCopies = ((16 << 20) - (64 << 10)) / 18
)

// deliveryWorker optionally records, per leg, the wall and
// process CPU time from the held response's release to the worker's return:
// the response close plus the background retry persistence.
func deliveryWorker(t *testing.T, modes []string, record func(mode string, reload bool, elapsed, cpu time.Duration)) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	t.Run(config.Driver, func(t *testing.T) {
		repo := openScaleServerTestStore(t, config)
		peer := openScaleServerTestStore(t, config)
		f := resourceAccessScaleFixture(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw202-worker-")
		id, connection, replacement := prefix+"delivery", prefix+"connection", prefix+"replacement"
		// These retries are inside the two-day automatic delivery window.
		at := time.Now().UTC().Add(-time.Hour)
		secret := "sw202-fixture-signing-value"
		for _, reload := range []bool{false, true} {
			for _, mode := range modes {
				t.Run(fmt.Sprintf("reload=%t/%s", reload, mode), func(t *testing.T) {
					var bodyCopies int
					switch mode {
					case nearLimitSplit, nearLimitInline:
						bodyCopies = nearLimitBodyCopies
					case halfSizeSplit, halfSizeInline:
						bodyCopies = nearLimitBodyCopies / 2
					}
					var expectedBody string
					var payloadBytes, envelopeBytes int
					rawUTF8 := strings.HasPrefix(mode, "http-invalid-utf8")
					var acceptedPayload json.RawMessage
					if rawUTF8 {
						acceptedPayload = integrationRawUTF8AcceptedPayload(t, repo, f, connection)
					}
					type outcome struct {
						Result                      domain.IntegrationDelivery
						Deliveries                  []domain.IntegrationDelivery
						Connections                 []domain.IntegrationConnection
						Native, BeforePeer          map[string]json.RawMessage
						Webhooks, Realtime          []any
						Error, RequestBody          string
						Signed, WrongEndpointCalled bool
					}
					var duplicateWitness *integrationRawUTF8Duplicates
					repo.SetWebhookSink(nil)
					repo.SetRealtimeSink(nil)
					received := make(chan struct{}, 1)
					release := make(chan struct{})
					released := false
					releaseOutbound := func() {
						if !released {
							close(release)
							released = true
						}
					}
					requestBody, signed := "", false
					var wrongEndpoint atomic.Bool
					other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						wrongEndpoint.Store(true)
						w.WriteHeader(http.StatusNoContent)
					}))
					defer other.Close()
					destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						body, _ := io.ReadAll(r.Body)
						requestBody = string(body)
						mac := hmac.New(sha256.New, []byte(secret))
						_, _ = mac.Write([]byte(r.Header.Get("X-Flow-Timestamp") + "." + string(body)))
						signed = r.Header.Get("X-Flow-Signature-256") == "sha256="+hex.EncodeToString(mac.Sum(nil)) &&
							r.Header.Get("X-Flow-Delivery") == id && r.Header.Get("X-Flow-Event") == "issue.updated"
						received <- struct{}{}
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
						if mode == "failed" {
							w.WriteHeader(http.StatusBadGateway)
						} else {
							w.WriteHeader(http.StatusNoContent)
						}
					}))
					defer destination.Close()
					if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw202_worker_seed", "", nil, func(data *domain.Bootstrap) error {
						data.WorkspaceSettings.HIPAACompliance = false
						data.Webhooks = []domain.Webhook{{ID: prefix + "hook", Enabled: true, URL: "https://example.invalid/hook"}}
						data.Documents = []domain.Document{{ID: prefix + "shadow", ContentData: map[string]any{"id": id, "marker": "earlier aggregate"}}}
						data.IntegrationConnections = []domain.IntegrationConnection{
							{ID: connection, Provider: "fixture", Config: map[string]string{"deliveryURL": destination.URL, "deliverySecret": secret}, DeliveryAttempts: 3},
							{ID: connection, Provider: "fixture", Config: map[string]string{"deliveryURL": other.URL}, DeliveryAttempts: 71},
							{ID: replacement, Provider: "fixture", Config: map[string]string{"deliveryURL": other.URL}, DeliveryAttempts: 11},
						}
						data.IntegrationDeliveries = []domain.IntegrationDelivery{
							{ID: id, ConnectionID: connection, EventType: "issue.updated", Status: "failed", Attempts: 1,
								Payload: json.RawMessage(`{"id":"outbound","body":"exact"}`), PreviousValues: json.RawMessage(`{"status":"before"}`),
								CreatedAt: at, UpdatedAt: at, NextAttemptAt: new(at.AddDate(20, 0, 0))},
							{ID: id, ConnectionID: connection, EventType: "untouched", Status: "delivered", Attempts: 7, Payload: json.RawMessage(`{"later":true}`), CreatedAt: at, UpdatedAt: at},
						}
						if mode == "large-delivered" {
							payload, err := json.Marshal(map[string]string{"id": "outbound", "body": strings.Repeat("large supported payload ", 180000)})
							if err != nil {
								return err
							}
							data.IntegrationDeliveries[0].Payload = payload
						}
						if rawUTF8 {
							data.Documents = nil
							if mode == "http-invalid-utf8-inline" {
								duplicateWitness = integrationRawUTF8DuplicateWitness(data)
							} else {
								data.IntegrationDeliveries = data.IntegrationDeliveries[:1]
								data.IntegrationConnections = []domain.IntegrationConnection{
									data.IntegrationConnections[0], data.IntegrationConnections[2],
								}
							}
							data.IntegrationDeliveries[0].Payload = bytes.Clone(acceptedPayload)
						}
						if bodyCopies > 0 {
							// The delivery is the aggregate winner in both layouts.
							data.Documents = nil
							expectedBody = strings.Repeat("<>&", bodyCopies)
							payload, err := json.Marshal(map[string]string{
								"id":   "outbound",
								"body": expectedBody,
							})
							if err != nil {
								return err
							}
							data.IntegrationDeliveries[0].Payload = payload
							if mode == nearLimitSplit || mode == halfSizeSplit {
								data.IntegrationDeliveries = data.IntegrationDeliveries[:1]
								data.IntegrationConnections = []domain.IntegrationConnection{
									data.IntegrationConnections[0], data.IntegrationConnections[2],
								}
							}
							payloadBytes = len(payload)
							envelopeBytes = len(integrationDeliveryPayload(data.IntegrationDeliveries[0]))
							if bodyCopies == nearLimitBodyCopies && (envelopeBytes <= 15<<20 || envelopeBytes >= 16<<20) {
								return fmt.Errorf("near-limit envelope witness has %d bytes", envelopeBytes)
							}
							t.Logf("decoded_string_bytes=%d encoded_payload_bytes=%d encoded_envelope_bytes=%d",
								len(expectedBody), payloadBytes, envelopeBytes)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if reload {
						reloadDeliveryWorkspace(t, repo, workspace)
					}
					source := repo
					peerWrite := mode == "attempts-cas" || mode == "status-cas" || mode == "connection-move" || mode == "hipaa-after-claim"
					if peerWrite {
						source.SetWorkspaceCoordinator(&deliveryOutcomesCoordinator{})
						defer source.SetWorkspaceCoordinator(nil)
					}
					decodes := source.WorkspaceMetadataDecodes()
					got := outcome{}
					var nativeCloses []func()
					source.SetWebhookSink(func(_ string, event domain.DomainEvent) {
						if event.Type != "integration_delivery.claimed" && event.Type != "integration_delivery.retry" {
							return
						}
						got.Webhooks = append(got.Webhooks, []any{event.Type, event.AggregateID, event.ActorID, event.Payload, event.PreviousValues, event.Snapshot})
					})
					source.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
						if event.Type != "integration_delivery.claimed" && event.Type != "integration_delivery.retry" {
							return
						}
						got.Realtime = append(got.Realtime, []any{event.Type, event.AggregateID, event.ActorID, event.Payload})
					})
					ctx, closeOutput := beginMetadataOutputReads(t.Context())
					ctx, cancel := context.WithCancel(ctx)
					service := &server{store: source, authDisabled: true}
					type callResult struct {
						value domain.IntegrationDelivery
						err   error
					}
					done := make(chan callResult, 1)
					joined := false
					go func() {
						value, err := service.processIntegrationDelivery(ctx, workspace, id)
						done <- callResult{value, err}
					}()
					defer func() {
						cancel()
						releaseOutbound()
						if !joined {
							<-done
						}
						source.SetWebhookSink(nil)
						source.SetRealtimeSink(nil)
						for _, close := range nativeCloses {
							close()
						}
						closeOutput()
					}()
					select {
					case <-received:
					case result := <-done:
						joined = true
						t.Fatalf("worker returned before the held outbound call: err=%v resultAttempts=%d", result.err, result.value.Attempts)
					// The literal 10s network timeout starts after the
					// claim commits; it does not bound the claim phase.
					case <-ctx.Done():
						t.Fatalf("worker canceled before the held outbound call: %v", ctx.Err())
					}
					if peerWrite {
						var closeNative func()
						got.BeforePeer, closeNative = deliveryWorkerNative(t, source, workspace)
						nativeCloses = append(nativeCloses, closeNative)
						var claimed []domain.IntegrationDelivery
						if err := json.Unmarshal(got.BeforePeer["integrationDeliveries"], &claimed); err != nil || len(claimed) != 2 || claimed[0].Status != "delivering" || claimed[0].Attempts != 1 {
							t.Fatal("the claim was not installed before the peer write", err)
						}
						reloadDeliveryWorkspace(t, peer, workspace)
						peerCtx, peerCancel := context.WithTimeout(t.Context(), 3*time.Second)
						err := peer.MutateWorkspace(workspaceFixtureContext(peerCtx), workspace, "scale_p21.sw202_peer", "", nil, func(data *domain.Bootstrap) error {
							switch mode {
							case "attempts-cas":
								data.IntegrationDeliveries[0].Attempts++
							case "status-cas":
								data.IntegrationDeliveries[0].Status = "pending"
							case "connection-move":
								data.IntegrationDeliveries[0].ConnectionID = replacement
								data.IntegrationConnections[0].Config["deliveryURL"] = other.URL
							case "hipaa-after-claim":
								data.WorkspaceSettings.HIPAACompliance = true
							}
							return nil
						})
						peerCancel()
						if err != nil {
							t.Fatal("network call retained a metadata transaction/lock", err)
						}
					}
					var result callResult
					if mode == "canceled-network" {
						cancel()
						result = <-done
						joined = true
						releaseOutbound()
					} else {
						var released time.Time
						var releasedCPU time.Duration
						if record != nil {
							released, releasedCPU = time.Now(), processCPU(t)
						}
						releaseOutbound()
						result = <-done
						joined = true
						if record != nil {
							record(mode, reload, time.Since(released), processCPU(t)-releasedCPU)
						}
					}
					cancel()
					source.SetWebhookSink(nil)
					source.SetRealtimeSink(nil)
					got.Result, got.RequestBody, got.Signed, got.WrongEndpointCalled = result.value, requestBody, signed, wrongEndpoint.Load()
					if result.err != nil {
						got.Error = result.err.Error()
					}
					var closeNative func()
					got.Native, closeNative = deliveryWorkerNative(t, source, workspace)
					nativeCloses = append(nativeCloses, closeNative)
					reloadDeliveryWorkspace(t, peer, workspace)
					state, ok := peer.WorkspaceMetadataFields(workspace, "integrationDeliveries", "integrationConnections")
					if !ok || len(state.IntegrationDeliveries) == 0 || len(state.IntegrationConnections) == 0 {
						t.Fatal("SQL reload lost delivery or connection rows")
					}
					got.Deliveries, got.Connections = state.IntegrationDeliveries, state.IntegrationConnections
					if !got.Signed || got.WrongEndpointCalled {
						t.Fatal("first connection, captured endpoint or signature changed")
					}
					wantStatus, wantAttempts, wantConnection, wantPublications := "delivered", 2, connection, 2
					wantConnectionAttempts := 4
					switch mode {
					case "attempts-cas":
						wantStatus, wantPublications, wantConnectionAttempts = "delivering", 1, 3
					case "status-cas":
						wantStatus, wantAttempts, wantPublications, wantConnectionAttempts = "pending", 1, 1, 3
					case "failed", "canceled-network":
						wantStatus = "failed"
					case "connection-move":
						wantConnection, wantConnectionAttempts = replacement, 3
					}
					if wantPublications == 1 {
						if got.Error != "delivery changed while retrying" {
							t.Fatal("delivery CAS refusal changed", got.Error)
						}
					} else if result.err != nil || got.Result.Attempts != 2 {
						t.Fatalf("background completion did not persist: err=%v resultAttempts=%d", result.err, got.Result.Attempts)
					}
					stored := got.Deliveries[0]
					if stored.ID != id || stored.Status != wantStatus || stored.Attempts != wantAttempts || stored.ConnectionID != wantConnection || got.Connections[0].DeliveryAttempts != wantConnectionAttempts {
						t.Fatalf("unexpected stored retry state: status=%s attempts=%d connectionChanged=%t connectionAttempts=%d", stored.Status, stored.Attempts, stored.ConnectionID != connection, got.Connections[0].DeliveryAttempts)
					}
					if len(got.Deliveries) == 2 && (got.Deliveries[1].ID != id || got.Deliveries[1].EventType != "untouched" || got.Deliveries[1].Attempts != 7) {
						t.Fatal("retry changed the later delivery occurrence")
					}
					if mode == "connection-move" && got.Connections[len(got.Connections)-1].DeliveryAttempts != 12 {
						t.Fatal("completion changed the wrong connection after reassignment")
					}
					if wantPublications == 2 {
						if wantStatus == "failed" {
							if stored.NextAttemptAt == nil || !stored.NextAttemptAt.Equal(stored.UpdatedAt.Add(4*time.Minute)) || stored.LastError == "" {
								t.Fatal("failed delivery lost its retry deadline or error")
							}
						} else if stored.NextAttemptAt != nil || stored.LastError != "" {
							t.Fatal("delivered row retained the failure deadline or error")
						}
						if !reflect.DeepEqual(stored, got.Result) {
							t.Fatal("retry result differs from the SQL-reloaded row")
						}
					}
					if len(got.Webhooks) != wantPublications || len(got.Realtime) != wantPublications {
						t.Fatalf("got %d webhook and %d realtime events, want %d each", len(got.Webhooks), len(got.Realtime), wantPublications)
					}
					for i, eventType := range []string{"integration_delivery.claimed", "integration_delivery.retry"}[:wantPublications] {
						for _, event := range []any{got.Webhooks[i], got.Realtime[i]} {
							fields := event.([]any)
							if fields[0] != eventType || fields[1] != id {
								t.Fatal("delivery publication order or aggregate changed")
							}
						}
					}
					if mode == "large-delivered" && (len(got.Result.Payload) < 4<<20 || len(got.RequestBody) < 4<<20) {
						t.Fatal("large delivery was truncated")
					}
					if rawUTF8 {
						workerPayload(t, acceptedPayload, got.Result, got.Native, got.Deliveries, got.Connections, got.RequestBody, duplicateWitness)
						rawWitnesses(t, got)
					} else if !bytes.Equal([]byte(got.RequestBody), integrationDeliveryPayload(stored)) {
						t.Fatal("retry did not send the exact captured payload and previous values")
					}
					if bodyCopies > 0 {
						if len(got.RequestBody) != envelopeBytes || len(got.Result.Payload) != payloadBytes {
							t.Fatal("delivery or envelope size changed")
						}
						if len(got.Webhooks) != 2 || len(got.Realtime) != 2 {
							t.Fatal("claim/retry publication missing")
						}
						for _, snapshot := range got.Webhooks {
							fields := snapshot.([]any)
							var envelope struct {
								Entity struct {
									ID      string `json:"id"`
									Payload struct {
										Body string `json:"body"`
									} `json:"payload"`
								} `json:"entity"`
							}
							raw := fields[5].(json.RawMessage)
							if err := json.Unmarshal(raw, &envelope); err != nil ||
								envelope.Entity.ID != id || envelope.Entity.Payload.Body != expectedBody {
								t.Fatal("real delivery aggregate winner or complete payload changed", err)
							}
						}
					}
					for _, close := range nativeCloses {
						close()
					}
					if result.err == nil && source.MetadataWorkUsedForTesting() == 0 {
						t.Fatal("returned delivery escaped HTTP output ownership")
					}
					closeOutput()
					if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != decodes {
						t.Fatal("worker retained work or decoded full metadata")
					}
					if rawUTF8 {
						unrelatedWrite(t, repo, workspace, connection)
					}
				})
			}
		}
	})
}
