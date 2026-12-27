package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const unrelatedMergePrefix = "merge-unrelated-"

type customerMergeRead struct {
	query string
	args  []any
}

// The observer sees bindings before execution. Replay without locks once
// the request ends. The marked rows keep their IDs and bodies throughout.
func (read customerMergeRead) unrelatedRows(t *testing.T, db *sql.DB, driver string) int {
	t.Helper()
	q := strings.TrimSuffix(read.query, " NOWAIT")
	q = strings.TrimSuffix(strings.TrimSuffix(q, " FOR UPDATE"), " FOR SHARE")
	rows, err := db.QueryContext(t.Context(), pinnedRequestRebind(driver, q), read.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	values := make([]sql.RawBytes, len(cols))
	dest := make([]any, len(cols))
	for i := range values {
		dest[i] = &values[i]
	}
	count := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if bytes.Contains(value, []byte(unrelatedMergePrefix)) {
				count++
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestCustomerMergeSkipsUnrelatedRows(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer
	const size = 300
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.customer_merge", "", nil, func(data *domain.Bootstrap) error {
		now, team := time.Now().UTC(), data.Teams[0]
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		for i := range size {
			id := fmt.Sprintf("%s%d", unrelatedMergePrefix, i)
			n := 10000 + i
			data.Issues = append(data.Issues, domain.Issue{ID: id, Number: n, Identifier: fmt.Sprintf("%s-%d", team.Key, n),
				Title: id, Team: team, State: data.States[0], Creator: owner, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: owner, Version: 1, CreatedAt: now}}
		}
		const other = unrelatedMergePrefix + "customer"
		data.Customers = append(data.Customers, domain.Customer{ID: "customer_source", Name: "Source"}, domain.Customer{ID: "customer_target", Name: "Target"}, domain.Customer{ID: other, Name: other})
		data.Projects = append(data.Projects, domain.Project{ID: "project_link", Name: "Linked", TeamIDs: []string{team.ID}, Customers: []string{"customer_source"}},
			domain.Project{ID: unrelatedMergePrefix + "project", Name: unrelatedMergePrefix, TeamIDs: []string{team.ID}, Customers: []string{other}})
		data.CustomerRequests = append(data.CustomerRequests, domain.CustomerRequest{ID: "request_link", CustomerID: "customer_source", ProjectID: "project_link"},
			domain.CustomerRequest{ID: unrelatedMergePrefix + "request", CustomerID: other, IssueID: unrelatedMergePrefix + "0"})
		data.Trash = append(data.Trash, domain.TrashEntry{ID: unrelatedMergePrefix + "trash", ResourceType: "customer_request", ResourceID: other, Payload: json.RawMessage(`{"customerId":"merge-unrelated-customer"}`), DeletedAt: now, ExpiresAt: now.Add(trashRetention)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]int{
		"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='trash'":                                        1,
		"SELECT id FROM issue_records WHERE workspace_key=?":                                                                               size,
		"SELECT id FROM workspace_content_records WHERE workspace_key=? AND kind='comment'":                                                size,
		"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('customers','customerRequests','projects')": 3,
	} {
		read := customerMergeRead{q, []any{ws}}
		if n := read.unrelatedRows(t, db, config.Driver); n != want {
			t.Fatalf("%s: seeded %d unrelated rows, want %d", q, n, want)
		}
	}

	var mu sync.Mutex
	var reads []customerMergeRead
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		q = strings.TrimSpace(q)
		// The journal opens catalog collections with WITH ... INSERT.
		if !strings.HasPrefix(q, "SELECT ") && !strings.HasPrefix(q, "WITH ") || strings.Contains(q, "INSERT INTO ") {
			return
		}
		if strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ") ||
			strings.Contains(q, " workspace_metadata_records ") || strings.Contains(q, " customer_request_filter_records ") || strings.Contains(q, " customer_filter_records ") {
			mu.Lock()
			reads = append(reads, customerMergeRead{q, slices.Clone(args)})
			mu.Unlock()
		}
	})
	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	req := outageRequest{http.MethodPost, "/api/customers/customer_source/merge", `{"targetCustomerId":"customer_target"}`, cookie}
	w := req.serve(ctx, f.host.Config.Handler)
	var merged domain.Customer
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &merged) != nil || merged.ID != "customer_target" {
		t.Fatalf("unexpected customer merge response (HTTP %d)", w.Code)
	}
	mu.Lock()
	observed := slices.Clone(reads)
	mu.Unlock()
	var issues, content, metadata, locked int
	for _, read := range observed {
		n := read.unrelatedRows(t, db, config.Driver)
		switch {
		case strings.Contains(read.query, " issue_records "):
			issues += n
		case strings.Contains(read.query, " workspace_content_records "):
			content += n
		default:
			metadata += n
		}
		if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
			locked += n
		}
	}
	t.Logf("%s: selects=%d unrelated issues=%d content=%d metadata=%d locked=%d", config.Driver, len(observed), issues, content, metadata, locked)
	if len(observed) == 0 || issues+content+metadata != 0 || locked != 0 {
		t.Error("want observed merge reads with zero unrelated rows read or locked")
	}
}

// Compare the original writer with warm and SQL-reloaded selections. The
// shared fixture captures audit, events, both sinks, notifications, the root,
// ordered metadata rows and the installed image. Include the indexes as well.
func TestCustomerMergeDifferential(t *testing.T) {
	f := scaleTeamCreateSetup(t)
	// Complete the workspace's first search reconciliation before any run seeds projects.
	if initial, err := store.OpenDatabase(f.reader.config); err != nil {
		t.Fatal(err)
	} else if err := initial.Close(); err != nil {
		t.Fatal(err)
	}
	ws, user := f.data.Workspace.URLKey, f.data.Viewer
	const source, target = "customer_source", "customer_target"
	const search = `SELECT field,record_key,content FROM metadata_search_documents WHERE workspace_key=? AND field IN ('customers','customerRequests','projects') ORDER BY field,record_key`
	fields := []string{"customers", "customerRequests", "projects", "favorites", "subscriptions"}
	for _, tc := range []struct {
		name, to                             string
		status                               int
		disabled, integration, direct, large bool
	}{
		{name: "linked", to: " customer_target ", status: http.StatusOK},
		{name: "missing", to: "missing", status: http.StatusNotFound},
		{name: "same", to: source, status: http.StatusBadRequest},
		{name: "disabled", to: target, disabled: true, status: http.StatusForbidden},
		{name: "integration", to: target, disabled: true, integration: true, status: http.StatusOK},
		{name: "direct project link", to: target, direct: true, status: http.StatusOK},
		{name: "large selection", to: target, large: true, status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := func(t *testing.T) {
				f.mutate(t, "test.merge_fixture", func(data *domain.Bootstrap) {
					at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
					data.WorkspaceSettings.FeatureSettings.CustomerManualEdits = !tc.disabled
					data.Customers = append(data.Customers,
						domain.Customer{ID: source, Name: "Source", OwnerID: user.ID, LogoURL: "https://example.test/logo", Domains: []string{"shared.test", "old.test"}},
						domain.Customer{ID: target, Name: "Target", AnnualRevenue: 9000, Domains: []string{"shared.test", "new.test"}})
					data.Projects = append(data.Projects, domain.Project{ID: "project_link", Name: "Linked", TeamIDs: []string{f.public}, Customers: []string{source, target, source}})
					data.CustomerRequests = append(data.CustomerRequests,
						domain.CustomerRequest{ID: "request_issue", CustomerID: source, IssueID: f.visible.ID},
						domain.CustomerRequest{ID: "request_archived", CustomerID: source, ArchivedAt: &at},
						domain.CustomerRequest{ID: "request_target", CustomerID: target, IssueID: f.visible.ID})
					if !tc.direct {
						data.CustomerRequests = append(data.CustomerRequests, domain.CustomerRequest{ID: "request_project", CustomerID: source, ProjectID: "project_link"})
					}
					if tc.large {
						for i := range store.MetadataRecordBatchMaxKeys {
							data.CustomerRequests = append(data.CustomerRequests, domain.CustomerRequest{ID: fmt.Sprintf("request_extra_%d", i), CustomerID: source})
						}
					}
					data.Favorites = append(data.Favorites, domain.Favorite{ID: "fav_merge", UserID: user.ID, ResourceType: "customer", ResourceID: source})
					data.Subscriptions = append(data.Subscriptions, domain.Subscription{ID: "sub_merge", UserID: user.ID, ResourceType: "customer", ResourceID: source})
				})
			}
			legacy := true
			var before [][]any
			outcomes := f.coldWritersDifferential(t, tc.name, fields, setup, func(service *server) string {
				if rows := f.rows(t, search, ws); legacy {
					before = rows
				} else if !slices.EqualFunc(before, rows, slices.Equal[[]any]) {
					t.Fatal("search documents differ before merge")
				}
				var key *domain.APIKey
				if tc.integration {
					key = &domain.APIKey{ID: "merge-integration", Scopes: []string{"write"}}
				}
				r := f.literalRequest(user, key, customerMergeInput{TargetCustomerID: tc.to})
				r.SetPathValue("id", source)
				ctx, cold := store.WithColdScope(r.Context(), "POST /api/customers/{id}/merge")
				defer cold.Close()
				if legacy {
					// An explicit epoch selects the original writer. An empty
					// epoch keeps the route's ordinary authorization checks.
					ctx = store.WithExpectedAuthzEpoch(ctx, "")
				}
				var full atomic.Bool
				ctx = store.WithSQLStatementObserver(ctx, func(q string) {
					if strings.Contains(q, "LEFT JOIN issue_records i ON i.workspace_key=?") {
						full.Store(true)
					}
				})
				r, closeOutput := beginRequestResourceReads(r.WithContext(ctx))
				defer closeOutput()
				w := httptest.NewRecorder()
				service.mergeCustomer(w, r)
				if w.Code != tc.status {
					t.Fatalf("merge status %d, want %d", w.Code, tc.status)
				}
				wantFull := (legacy || tc.direct || tc.large) && (tc.status == http.StatusOK || tc.status == http.StatusNotFound)
				if full.Load() != wantFull {
					t.Fatalf("full issue load = %t, want %t (legacy=%t)", full.Load(), wantFull, legacy)
				}
				legacy = false
				raw, err := json.Marshal([]any{w.Code, json.RawMessage(w.Body.Bytes()),
					f.rows(t, `SELECT id,owner_id,status,data FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' ORDER BY resource_id,id`, ws),
					f.rows(t, search, ws),
					f.rows(t, `SELECT customer_id,owner_id,status_value,tier_value,revenue,customer_size FROM customer_filter_records WHERE workspace_key=? ORDER BY customer_id`, ws),
					f.rows(t, `SELECT request_id,issue_id,customer_id,project_id,important FROM customer_request_filter_records WHERE workspace_key=? ORDER BY request_id`, ws)})
				if err != nil {
					t.Fatal(err)
				}
				return string(raw)
			})
			if tc.status == http.StatusOK {
				got := outcomes[0]
				if len(got.Webhooks) != 1 || len(got.Realtime) != 1 {
					t.Fatalf("merge published %d webhooks and %d realtime events", len(got.Webhooks), len(got.Realtime))
				}
				if !slices.ContainsFunc(got.State.Events, func(row []any) bool { return row[0] == "customer.merged" && row[1] == source }) ||
					!slices.ContainsFunc(got.State.Audit, func(row []any) bool { return row[5] == "merged" && row[7] == target }) {
					t.Fatal("missing merge event or audit")
				}
			}
		})
	}
}

func TestCustomerMergeIdentityLimits(t *testing.T) {
	for _, field := range []string{"domains", "externalIds", "at limit"} {
		t.Run(field, func(t *testing.T) {
			repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			f := resourceAccessScaleFixture(t, repo)
			ws, api := f.data.Workspace.URLKey, f.host.URL+"/api/"
			values := make([]string, maxCustomerExternalIDs)
			for i := range values {
				values[i] = fmt.Sprintf("id-%d.test", i)
			}
			sourceInput := map[string]any{"name": "Source", "domains": []string{values[0]}, "externalIds": []string{"CRM"}}
			targetInput := map[string]any{"name": "Target", "domains": values, "externalIds": []string{"crm"}}
			switch field {
			case "domains":
				sourceInput["domains"] = []string{"new.test"}
			case "externalIds":
				targetInput["externalIds"] = values
			}
			source := authRequest[domain.Customer](t, f.admin, http.MethodPost, api+"customers", sourceInput, ws, http.StatusCreated)
			target := authRequest[domain.Customer](t, f.admin, http.MethodPost, api+"customers", targetInput, ws, http.StatusCreated)
			authRequest[domain.CustomerRequest](t, f.admin, http.MethodPost, api+"customer-requests", map[string]string{"customerId": source.ID}, ws, http.StatusCreated)
			path, input := api+"customers/"+source.ID+"/merge", customerMergeInput{TargetCustomerID: target.ID}
			if field == "at limit" {
				merged := authRequest[domain.Customer](t, f.admin, http.MethodPost, path, input, ws, http.StatusOK)
				if len(merged.Domains) != maxCustomerExternalIDs || !slices.Equal(merged.ExternalIDs, []string{"crm", "CRM"}) {
					t.Fatalf("merged identity = %v, %v", merged.Domains, merged.ExternalIDs)
				}
				req := authRequest[domain.CustomerRequest](t, f.admin, http.MethodPost, api+"customer-requests", map[string]string{"customerExternalId": "CRM"}, ws, http.StatusCreated)
				if req.CustomerID != target.ID {
					t.Fatal("external ID did not resolve to target")
				}
				return
			}
			state := func() string {
				data, ok := repo.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
				raw, err := json.Marshal([]any{data.Customers, data.CustomerRequests, data.Projects, data.AuditLog})
				if !ok || err != nil {
					t.Fatal("cannot read merge state")
				}
				return string(raw)
			}
			before := state()
			reply := authRequest[map[string]any](t, f.admin, http.MethodPost, path, input, ws, http.StatusBadRequest)
			if !strings.Contains(fmt.Sprint(reply["error"]), "at most 50") || state() != before {
				t.Fatalf("expected a clear limit error and unchanged workspace, got %v", reply)
			}
		})
	}
}

func TestCustomerMergeRestoresTrashedRequestAtTarget(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws, api := f.data.Workspace.URLKey, f.host.URL+"/api/"
	source := authRequest[domain.Customer](t, f.admin, http.MethodPost, api+"customers", map[string]string{"name": "Source"}, ws, http.StatusCreated)
	target := authRequest[domain.Customer](t, f.admin, http.MethodPost, api+"customers", map[string]string{"name": "Target"}, ws, http.StatusCreated)
	req := authRequest[domain.CustomerRequest](t, f.admin, http.MethodPost, api+"customer-requests", map[string]string{"customerId": source.ID, "body": "Keep this request"}, ws, http.StatusCreated)
	authRequest[any](t, f.admin, http.MethodDelete, api+"customer-requests/"+req.ID, nil, ws, http.StatusNoContent)
	data, ok := repo.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
	i := slices.IndexFunc(data.Trash, func(item domain.TrashEntry) bool { return item.ResourceID == req.ID })
	if !ok || i < 0 {
		t.Fatal("request missing from trash")
	}
	authRequest[domain.Customer](t, f.admin, http.MethodPost, api+"customers/"+source.ID+"/merge", customerMergeInput{TargetCustomerID: target.ID}, ws, http.StatusOK)
	restored := authRequest[domain.CustomerRequest](t, f.admin, http.MethodPost, api+"trash/"+data.Trash[i].ID+"/restore", nil, ws, http.StatusOK)
	if restored.ID != req.ID || restored.CustomerID != target.ID || restored.Body != req.Body {
		t.Fatalf("restored request = %+v", restored)
	}
}
