package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"

	"flow/api/internal/store"
)

func customerMergeHandler(t *testing.T) http.Handler {
	t.Helper()
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.Close() })
	return newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
}

// "Merge with…" moves the source's requests to the target, keeps the target's
// attributes, combines domains and deletes the source.
func TestMergeCustomerMovesRequestsAndDeletesSource(t *testing.T) {
	handler := customerMergeHandler(t)
	source := requestJSON[domain.Customer](t, handler, http.MethodPost, "/api/customers", map[string]any{"name": "Acme Old", "domains": []string{"old.acme.test", "shared.acme.test"}, "annualRevenue": 5000, "size": 10}, http.StatusCreated)
	target := requestJSON[domain.Customer](t, handler, http.MethodPost, "/api/customers", map[string]any{"name": "Acme", "domains": []string{"shared.acme.test", "acme.test"}, "annualRevenue": 9000}, http.StatusCreated)
	first := requestJSON[domain.CustomerRequest](t, handler, http.MethodPost, "/api/customer-requests", map[string]any{"customerId": source.ID, "body": "SSO please"}, http.StatusCreated)
	second := requestJSON[domain.CustomerRequest](t, handler, http.MethodPost, "/api/customer-requests", map[string]any{"customerId": target.ID, "body": "Audit log"}, http.StatusCreated)

	requestJSON[map[string]any](t, handler, http.MethodPost, "/api/customers/"+source.ID+"/merge", map[string]any{"targetCustomerId": source.ID}, http.StatusBadRequest)
	requestJSON[map[string]any](t, handler, http.MethodPost, "/api/customers/"+source.ID+"/merge", map[string]any{"targetCustomerId": "missing"}, http.StatusNotFound)

	merged := requestJSON[domain.Customer](t, handler, http.MethodPost, "/api/customers/"+source.ID+"/merge", map[string]any{"targetCustomerId": target.ID}, http.StatusOK)
	if merged.ID != target.ID || merged.Name != "Acme" || merged.AnnualRevenue != 9000 || merged.Size != 0 {
		t.Fatalf("merged customer kept the wrong attributes: %#v", merged)
	}
	if !slices.Equal(merged.Domains, []string{"acme.test", "old.acme.test", "shared.acme.test"}) {
		t.Fatalf("merged domains = %v", merged.Domains)
	}

	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if slices.ContainsFunc(bootstrap.Customers, func(item domain.Customer) bool { return item.ID == source.ID }) {
		t.Fatal("source customer still exists after the merge")
	}
	for _, id := range []string{first.ID, second.ID} {
		index := slices.IndexFunc(bootstrap.CustomerRequests, func(item domain.CustomerRequest) bool { return item.ID == id })
		if index < 0 || bootstrap.CustomerRequests[index].CustomerID != target.ID {
			t.Fatalf("request %s was not moved to the target: %#v", id, bootstrap.CustomerRequests)
		}
	}
}

// With manual customer edits off (customers synced from elsewhere), merging
// and deleting are refused like creating and updating; nothing changes.
func TestCustomerMergeAndDeleteRefusedWhenManualEditsOff(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.Close() })
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	source := requestJSON[domain.Customer](t, handler, http.MethodPost, "/api/customers", map[string]any{"name": "Acme Old"}, http.StatusCreated)
	target := requestJSON[domain.Customer](t, handler, http.MethodPost, "/api/customers", map[string]any{"name": "Acme"}, http.StatusCreated)
	workspace := repository.Bootstrap().Workspace.URLKey
	if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.customer_settings", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.FeatureSettings.CustomerManualEdits = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requestJSON[map[string]any](t, handler, http.MethodPatch, "/api/customers/"+source.ID, map[string]any{"name": "Renamed"}, http.StatusForbidden)
	requestJSON[map[string]any](t, handler, http.MethodPost, "/api/customers/"+source.ID+"/merge", map[string]any{"targetCustomerId": target.ID}, http.StatusForbidden)
	requestJSON[map[string]any](t, handler, http.MethodDelete, "/api/customers/"+source.ID, nil, http.StatusForbidden)
	customers := repository.Bootstrap().Customers
	if !slices.ContainsFunc(customers, func(c domain.Customer) bool { return c.ID == source.ID }) || !slices.ContainsFunc(customers, func(c domain.Customer) bool { return c.ID == target.ID }) {
		t.Fatalf("a refused merge or delete changed the customers: %v", customers)
	}
}

// Customer create, update, upsert, merge, and delete share the same manual-edit
// authorization gate across browser sessions, in-app agent calls, and API keys.
// Rejected mutations leave customers, linked requests, projects, and audit logs
// untouched; authorized operations preserve attribution, audit logs, and read-back.
func TestCustomerWriteAuthorizationConsistentAcrossMergeDeleteAndInAppAgent(t *testing.T) {
	f := newPlatformFixture(t, nil)
	workspace := f.data.Workspace.URLKey

	// Seed two customers and a linked customer request.
	source := authRequest[domain.Customer](t, f.admin, http.MethodPost, f.host.URL+"/api/customers", map[string]any{"name": "Managed Source", "domains": []string{"src.example.test"}}, workspace, http.StatusCreated)
	target := authRequest[domain.Customer](t, f.admin, http.MethodPost, f.host.URL+"/api/customers", map[string]any{"name": "Managed Target", "domains": []string{"tgt.example.test"}}, workspace, http.StatusCreated)
	req := authRequest[domain.CustomerRequest](t, f.admin, http.MethodPost, f.host.URL+"/api/customer-requests", map[string]any{"customerId": source.ID, "body": "Keep me intact"}, workspace, http.StatusCreated)

	// Mint an integration API key with write scope before disabling manual edits.
	integrationKey := authRequest[struct {
		Secret string `json:"secret"`
	}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "crm-sync", "scopes": []string{"read", "write"}}, workspace, http.StatusCreated)

	// Turn off manual customer edits (customers synced/managed externally).
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.customer_settings", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.FeatureSettings.CustomerManualEdits = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	auditBefore := len(authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.host.URL+"/api/workspace/audit-log", nil, workspace, http.StatusOK))

	// Browser session writes (create, update, upsert, merge, delete) are all rejected.
	authRequest[map[string]any](t, f.admin, http.MethodPost, f.host.URL+"/api/customers", map[string]any{"name": "Blocked"}, workspace, http.StatusForbidden)
	authRequest[map[string]any](t, f.admin, http.MethodPatch, f.host.URL+"/api/customers/"+source.ID, map[string]any{"name": "Renamed"}, workspace, http.StatusForbidden)
	authRequest[map[string]any](t, f.admin, http.MethodPut, f.host.URL+"/api/customers", map[string]any{"id": source.ID, "name": "Upserted"}, workspace, http.StatusForbidden)
	authRequest[map[string]any](t, f.admin, http.MethodPost, f.host.URL+"/api/customers/"+source.ID+"/merge", map[string]any{"targetCustomerId": target.ID}, workspace, http.StatusForbidden)
	authRequest[map[string]any](t, f.admin, http.MethodDelete, f.host.URL+"/api/customers/"+source.ID, nil, workspace, http.StatusForbidden)

	// In-app agent (synthetic key with empty ID) invoking routed handlers directly
	// (e.g. undo/delete in agent_change_set.go) must also be rejected.
	inApp := mcpActor{WorkspaceKey: workspace, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	for _, attempt := range []struct {
		name string
		run  func() error
	}{
		{"delete", func() error {
			_, err := f.service.invokeMCPRoute(t.Context(), inApp, http.MethodDelete, "/api/customers/"+pathID(source.ID), map[string]string{"id": source.ID}, nil, f.service.deleteCustomer)
			return err
		}},
		{"merge", func() error {
			_, err := f.service.invokeMCPRoute(t.Context(), inApp, http.MethodPost, "/api/customers/"+pathID(source.ID)+"/merge", map[string]string{"id": source.ID}, map[string]any{"targetCustomerId": target.ID}, f.service.mergeCustomer)
			return err
		}},
	} {
		if err := attempt.run(); err == nil || !strings.Contains(err.Error(), "manual customer attribute edits are disabled") {
			t.Fatalf("in-app %s with manual edits off = %v, want manual edits disabled error", attempt.name, err)
		}
	}

	// Verify customers, linked request, and audit logs are completely unchanged.
	afterRefused := f.repository.Bootstrap()
	if !slices.ContainsFunc(afterRefused.Customers, func(c domain.Customer) bool { return c.ID == source.ID && c.Name == "Managed Source" }) ||
		!slices.ContainsFunc(afterRefused.Customers, func(c domain.Customer) bool { return c.ID == target.ID && c.Name == "Managed Target" }) {
		t.Fatalf("rejected operations mutated customers: %#v", afterRefused.Customers)
	}
	if !slices.ContainsFunc(afterRefused.CustomerRequests, func(r domain.CustomerRequest) bool { return r.ID == req.ID && r.CustomerID == source.ID }) {
		t.Fatalf("rejected operations mutated linked customer request: %#v", afterRefused.CustomerRequests)
	}
	auditAfterRefused := authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.host.URL+"/api/workspace/audit-log", nil, workspace, http.StatusOK)
	if len(auditAfterRefused) != auditBefore {
		t.Fatalf("rejected operations wrote audit logs: before=%d after=%d", auditBefore, len(auditAfterRefused))
	}

	// An integration API key with write scope is authorized to merge and delete
	// even when manual UI edits are off, preserving attribution, audit logs, and read-back.
	merged := bearerCustomerJSON[domain.Customer](t, f.host.URL+"/api/customers/"+source.ID+"/merge", http.MethodPost, integrationKey.Secret, workspace, map[string]any{"targetCustomerId": target.ID}, http.StatusOK)
	if merged.ID != target.ID || !slices.Equal(merged.Domains, []string{"src.example.test", "tgt.example.test"}) {
		t.Fatalf("authorized API-key merge returned unexpected customer: %#v", merged)
	}
	afterMerge := f.repository.Bootstrap()
	if slices.ContainsFunc(afterMerge.Customers, func(c domain.Customer) bool { return c.ID == source.ID }) {
		t.Fatal("source customer still present after authorized merge")
	}
	if !slices.ContainsFunc(afterMerge.CustomerRequests, func(r domain.CustomerRequest) bool { return r.ID == req.ID && r.CustomerID == target.ID }) {
		t.Fatalf("linked request was not moved to target on authorized merge: %#v", afterMerge.CustomerRequests)
	}
	auditAfterMerge := authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.host.URL+"/api/workspace/audit-log", nil, workspace, http.StatusOK)
	if !slices.ContainsFunc(auditAfterMerge, func(entry domain.AuditLogEntry) bool {
		return entry.Action == "merged" && entry.ResourceType == "customer" && entry.ResourceID == target.ID && entry.Actor.ID == f.data.Viewer.ID
	}) {
		t.Fatalf("authorized merge did not record attributed audit log: %#v", auditAfterMerge)
	}

	bearerCustomerJSON[map[string]any](t, f.host.URL+"/api/customers/"+target.ID, http.MethodDelete, integrationKey.Secret, workspace, nil, http.StatusNoContent)
	afterDelete := f.repository.Bootstrap()
	if slices.ContainsFunc(afterDelete.Customers, func(c domain.Customer) bool { return c.ID == target.ID }) {
		t.Fatal("target customer still present after authorized delete")
	}
	if slices.ContainsFunc(afterDelete.CustomerRequests, func(r domain.CustomerRequest) bool { return r.ID == req.ID }) {
		t.Fatal("linked request still present after authorized customer delete")
	}
	auditAfterDelete := authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.host.URL+"/api/workspace/audit-log", nil, workspace, http.StatusOK)
	if !slices.ContainsFunc(auditAfterDelete, func(entry domain.AuditLogEntry) bool {
		return entry.Action == "deleted" && entry.ResourceType == "customer" && entry.ResourceID == target.ID && entry.Actor.ID == f.data.Viewer.ID
	}) {
		t.Fatalf("authorized delete did not record attributed audit log: %#v", auditAfterDelete)
	}
}

func bearerCustomerJSON[T any](t *testing.T, url, method, secret, workspace string, input any, wantStatus int) T {
	t.Helper()
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("X-Workspace-Key", workspace)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s = %d (%s), want %d", method, url, resp.StatusCode, strings.TrimSpace(string(raw)), wantStatus)
	}
	var out T
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %s %s: %v (%s)", method, url, err, string(raw))
		}
	}
	return out
}
