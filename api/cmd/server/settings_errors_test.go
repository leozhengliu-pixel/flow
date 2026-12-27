package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Like webhookInsertRefusal, fail at database/sql connection checkout.
// Consume the error once so subsequent reads and writes remain available.
type settingsReadFault struct {
	context.Context
	method    string
	operation string
	caller    string
	fallback  bool
	cause     error
	done      chan struct{}
	fired     atomic.Bool
}

func failSettingsRead(ctx context.Context, method string, cause error) *settingsReadFault {
	c := &settingsReadFault{Context: ctx, method: method, operation: ".QueryRowContext", cause: cause, done: make(chan struct{})}
	close(c.done)
	return c
}

func (c *settingsReadFault) matches() bool {
	return !c.fired.Load() && calledFrom(c.operation) && calledFrom(c.method) && (c.caller == "" || outageInWriter(c.caller)) && (!c.fallback || outageInWriter("deliverNow"))
}

func (c *settingsReadFault) Done() <-chan struct{} {
	if c.matches() {
		return c.done
	}
	return c.Context.Done()
}

func (c *settingsReadFault) Err() error {
	if c.matches() && c.fired.CompareAndSwap(false, true) {
		return c.cause
	}
	return c.Context.Err()
}

func checkSettingsFailure(t *testing.T, w *httptest.ResponseRecorder, status int, message string) {
	t.Helper()
	var body struct{ Error string }
	if w.Code != status || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error != message {
		t.Fatalf("got HTTP %d, want HTTP %d with %q", w.Code, status, message)
	}
}

func settingsDeliveryFixture(t *testing.T) (*server, *webhookReceiver, domain.WebhookDelivery) {
	t.Helper()
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	receiver := newWebhookReceiver(t, http.StatusOK)
	ws := f.data.Workspace.URLKey
	hook := domain.Webhook{ID: idgen.New("settings-hook-"), Enabled: true, URL: receiver.server.URL, CreatorID: f.data.Viewer.ID}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.settings_delivery", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, hook)
		return nil
	}); err != nil {
		t.Fatal("could not store webhook fixture")
	}
	return &server{store: repo, authDisabled: true}, receiver, domain.WebhookDelivery{
		ID: idgen.New("settings-delivery-"), WorkspaceKey: ws, WebhookID: hook.ID, URL: hook.URL,
		SecretRef: webhookSecretRef(hook), Kind: domain.WebhookDeliveryKindTest, EventID: idgen.New("evt-"), EventType: "WebhookTest",
		MaxAttempts: 1, Payload: json.RawMessage(`{"action":"test"}`),
	}
}

func TestSettingsRedeliveryReadFailure(t *testing.T) {
	s, receiver, delivery := settingsDeliveryFixture(t)
	delivery.Status = domain.WebhookDeliverySucceeded
	if ok, err := s.store.EnqueueWebhookDelivery(t.Context(), delivery); err != nil || !ok {
		t.Fatal("could not store original delivery")
	}
	request := func(ctx context.Context, id string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/webhooks/"+delivery.WebhookID+"/deliveries/"+id+"/redeliver", nil)
		r.Header.Set("X-Workspace-Key", delivery.WorkspaceKey)
		r.SetPathValue("id", delivery.WebhookID)
		r.SetPathValue("deliveryId", id)
		w := httptest.NewRecorder()
		s.redeliverWebhookDelivery(w, r)
		return w
	}
	checkSettingsFailure(t, request(t.Context(), "missing"), 404, "delivery not found")
	other := delivery
	other.ID, other.WebhookID = idgen.New("other-"), idgen.New("other-hook-")
	if ok, err := s.store.EnqueueWebhookDelivery(t.Context(), other); err != nil || !ok {
		t.Fatal("could not store other delivery")
	}
	checkSettingsFailure(t, request(t.Context(), other.ID), 404, "delivery not found")
	for _, test := range []struct {
		name    string
		err     error
		status  int
		message string
	}{
		{"outage", syscall.ECONNRESET, 503, databaseUnavailableMessage},
		{"cancel", context.Canceled, 408, "Request canceled"},
		{"deadline", context.DeadlineExceeded, 503, databaseUnavailableMessage},
	} {
		t.Run(test.name, func(t *testing.T) {
			fault := failSettingsRead(t.Context(), ".WebhookDelivery", test.err)
			w := request(fault, delivery.ID)
			if !fault.fired.Load() {
				t.Fatal("delivery read was not exercised")
			}
			checkSettingsFailure(t, w, test.status, test.message)
			if (w.Header().Get("Retry-After") != "") != (test.status == 503) {
				t.Error("unexpected retry policy")
			}
		})
	}
	page, err := s.store.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: delivery.WorkspaceKey, WebhookID: delivery.WebhookID, Limit: 2})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != delivery.ID || len(receiver.notify) != 0 {
		t.Error("expected only the original delivery and no send")
	}
}

func TestSettingsWebhookConfirmationFailure(t *testing.T) {
	s, receiver, delivery := settingsDeliveryFixture(t)
	var original string
	for i, action := range []string{"test", "redeliver"} {
		fault := failSettingsRead(t.Context(), ".WebhookDelivery", syscall.ECONNRESET)
		fault.fallback = true
		// Let a worker claim and finish the queued delivery before the handler's claim.
		var winner domain.WebhookDelivery
		ctx := store.WithSQLStatementArgsObserverForTesting(fault, func(query string, args []any) {
			if strings.HasPrefix(query, "UPDATE webhook_deliveries SET status='delivering'") && winner.ID == "" {
				winner, _ = s.runWebhookDelivery(t.Context(), args[2].(string), time.Now().UTC())
			}
		})
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/webhooks/"+delivery.WebhookID+"/"+action, nil)
		r.Header.Set("X-Workspace-Key", delivery.WorkspaceKey)
		r.SetPathValue("id", delivery.WebhookID)
		w := httptest.NewRecorder()
		if action == "test" {
			s.testWebhook(w, r)
		} else {
			r.SetPathValue("deliveryId", original)
			s.redeliverWebhookDelivery(w, r)
		}
		if winner.Status != domain.WebhookDeliverySucceeded || winner.RedeliveryOf != original || !fault.fired.Load() {
			t.Fatalf("%s did not reach the confirmation read after a successful send", action)
		}
		checkSettingsFailure(t, w, 503, unconfirmedChangeMessage)
		var body struct{ Code string }
		if json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Code != "write_unconfirmed" || w.Header().Get("Retry-After") != "" {
			t.Errorf("%s did not report an unconfirmed change without retry", action)
		}
		saved, err := s.store.WebhookDelivery(fault, delivery.WorkspaceKey, winner.ID)
		receiver.mu.Lock()
		sends := len(receiver.received)
		receiver.mu.Unlock()
		if err != nil || saved.Status != domain.WebhookDeliverySucceeded || saved.Attempt != 1 || sends != i+1 {
			t.Fatalf("%s expected one recorded send", action)
		}
		original = winner.ID
	}
}

func TestSettingsDeveloperTokenReadFailure(t *testing.T) {
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY_FILE", "")
	t.Setenv("FLOW_CONNECTOR_SECRET_PREVIOUS_KEYS_FILE", "")
	t.Setenv("FLOW_CONNECTOR_SECRET_PREVIOUS_KEYS", "")
	enableConnectorSecrets(t)
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	owner := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	handler := f.host.Config.Handler
	app := outageResponse[domain.OAuthApplication](t, handler, outageRequest{"POST", "/api/oauth-applications", `{"name":"Settings","scopes":["read"]}`, owner}, 201)
	path := "/api/oauth-applications/" + app.ID + "/developer-token"
	const input = `{"actor":"app","scopes":["read"]}`
	get := outageRequest{"GET", path, "", owner}
	checkSettingsFailure(t, get.serve(t.Context(), handler), 404, "No active app developer token")
	post := outageRequest{"POST", path, input, owner}
	issued := outageResponse[applicationTokenResponse](t, handler, post, 200)
	f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{ws, issued.Subject})
	if issued.Token == "" {
		t.Fatal("missing fixture token")
	}
	for _, method := range []string{"GET", "POST"} {
		for _, read := range []string{".ApplicationDeveloperToken", ".LookupAPIKey"} {
			for _, test := range []struct {
				name    string
				cause   error
				status  int
				message string
			}{
				{"outage", syscall.ECONNRESET, 503, databaseUnavailableMessage},
				{"deadline", context.DeadlineExceeded, 503, databaseUnavailableMessage},
				{"cancel", context.Canceled, 408, "Request canceled"},
			} {
				t.Run(method+"/"+read+"/"+test.name, func(t *testing.T) {
					r := oauthClientLookupRequest(f.service, method, path, strings.NewReader(input), ws, f.data.Viewer)
					r.SetPathValue("id", app.ID)
					fault := failSettingsRead(r.Context(), read, test.cause)
					var issuing atomic.Bool
					ctx := store.WithSQLStatementObserver(fault, func(string) {
						if calledFrom(".IssueApplicationCredential") {
							issuing.Store(true)
						}
					})
					serve := f.service.getApplicationDeveloperToken
					if method == "POST" {
						serve = f.service.createApplicationDeveloperToken
					}
					w := oauthClientLookupServe(r.WithContext(ctx), serve)
					if !fault.fired.Load() || issuing.Load() {
						t.Errorf("read failure observed=%t, issuance attempted=%t", fault.fired.Load(), issuing.Load())
					}
					checkSettingsFailure(t, w, test.status, test.message)
					if (w.Header().Get("Retry-After") != "") != (test.status == 503) || strings.Contains(w.Body.String(), issued.Token) {
						t.Error("unexpected retry policy or credential in error response")
					}
					if current := outageResponse[applicationTokenResponse](t, handler, get, 200); current.Token != issued.Token {
						t.Error("remembered token changed after failed read")
					}
				})
			}
		}
	}
	recoverToken := func(t *testing.T) {
		t.Helper()
		checkSettingsFailure(t, get.serve(t.Context(), handler), 404, "No active app developer token")
		replacement := outageResponse[applicationTokenResponse](t, handler, post, 200)
		if replacement.Token == "" || replacement.Token == issued.Token {
			t.Fatal("expected a new developer token")
		}
		if current := outageResponse[applicationTokenResponse](t, handler, get, 200); current.Token != replacement.Token {
			t.Fatal("GET did not return the replacement token")
		}
	}
	t.Run("missing key", func(t *testing.T) {
		t.Setenv("FLOW_CONNECTOR_SECRET_KEY", "")
		checkSettingsFailure(t, get.serve(t.Context(), handler), 404, "No active app developer token")
	})
	t.Run("changed key", func(t *testing.T) {
		t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
		recoverToken(t)
	})
	t.Run("broken format", func(t *testing.T) {
		if err := repo.SetWebhookSigningSecret(t.Context(), "devtoken:"+ws+":"+app.ClientID, ws, "invalid"); err != nil {
			t.Fatal("could not store malformed token fixture")
		}
		recoverToken(t)
	})
}
