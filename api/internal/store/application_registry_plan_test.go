package store

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

const registryPlanMatch = "FROM workspace_cache_revisions c WHERE c.workspace_key=w.workspace_key AND c.kind=?"

// Exercise the statement issued by the live reader, including a cold directory
// large enough to require multiple batches on a single connection.
func TestApplicationRegistryPlan(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	config.MaxOpenConns = 1
	f := openJournalScaleDatabase(t, config)
	ctx := t.Context()
	home := f.data.Workspace.URLKey
	lookup := seedIdentityRegistry(t, ctx, f)
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	prefix := strings.ReplaceAll(idgen.New("registry-plan-"), "_", "-") + "-"
	t.Cleanup(func() {
		if _, err := f.db.ExecContext(context.WithoutCancel(ctx), "DELETE FROM workspace_states WHERE workspace_key LIKE ?", prefix+"%"); err != nil {
			t.Error(err)
		}
	})
	const count = 2000
	other := domain.Bootstrap{OAuthApplications: []domain.OAuthApplication{{ID: "other", ClientID: "other-client"}}}
	raw := mustMarshalScaleApplication(t, map[string]any{"oauthApplications": other.OAuthApplications})
	for start := 0; start < count; start += recordFenceBatch {
		var values []string
		var args []any
		for i := start; i < start+recordFenceBatch; i++ {
			key := fmt.Sprintf("%s%d", prefix, i)
			values = append(values, "(?,?,?,?)")
			args = append(args, key, key, raw, "2026-01-01T00:00:00Z")
		}
		if _, err := f.db.ExecContext(ctx, "INSERT INTO workspace_states(workspace_key,workspace_id,data,updated_at) VALUES"+strings.Join(values, ","), args...); err != nil {
			t.Fatal(err)
		}
	}
	installRegistryPlanKeys(t, view, prefix, count, other)
	read := func() []identitySQL {
		t.Helper()
		var statements []identitySQL
		path := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.Contains(q, registryPlanMatch) {
				statements = append(statements, identitySQL{q, append([]any(nil), args...)})
			}
		})
		app, err := view.BeginApplicationAccessRead(WithLiveApplicationPolicy(path), lookup, "user")
		if err != nil {
			t.Fatal(err)
		}
		defer app.Close()
		if !app.User.Active || app.User.Name != "Registry" || len(app.User.AppScopes) != 1 || app.User.AppScopes[0] != "read" {
			t.Fatal("expected the home registration")
		}
		return statements
	}
	warm := read()
	if len(warm) != 1 || strings.Contains(warm[0].text, "w.data") || strings.Contains(warm[0].text, "workspace_metadata_records") || len(warm[0].args) > 3 {
		t.Fatal("expected one home lookup without a registration filter")
	}
	index := map[string]string{"sqlite": "sqlite_autoindex_workspace_states_1", "mysql": "PRIMARY", "postgres": "workspace_states_pkey"}[f.dialect]
	scaleAssertPlan(t, f.SQLiteStore, warm[0].text, warm[0].args, index)
	for key, installed := range view.metadataResidency.logical {
		if key != home {
			delete(view.metadataResidency.logical, key)
			installed.Release()
		}
	}
	cold := read()
	if len(cold) != count/recordFenceBatch+1 {
		t.Fatalf("unexpected cold registry batch count %d", len(cold))
	}
	for _, stmt := range cold {
		if len(stmt.args) > 3*recordFenceBatch+3 {
			t.Fatal("unbounded registry batch")
		}
	}

	// The cold query can sort the small key set, but still has to seek each root.
	stmt := cold[0]
	var plan string
	switch f.dialect {
	case "sqlite":
		var id, parent, unused int
		err = f.db.QueryRowContext(ctx, "EXPLAIN QUERY PLAN "+stmt.text, stmt.args...).Scan(&id, &parent, &unused, &plan)
		if !strings.Contains(plan, "SEARCH w USING INDEX "+index) {
			t.Errorf("cold workspace lookup: %s", plan)
		}
	case "mysql":
		err = f.db.QueryRowContext(ctx, "EXPLAIN FORMAT=TREE "+stmt.text, stmt.args...).Scan(&plan)
		if !strings.Contains(plan, "range scan on w using PRIMARY") {
			t.Errorf("cold workspace lookup: %s", plan)
		}
	case "postgres":
		err = f.db.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+stmt.text, stmt.args...).Scan(&plan)
		if !strings.Contains(plan, index) {
			t.Errorf("cold workspace lookup: %s", plan)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Share one immutable registration directory across fixture keys with the
// same applications. Each key owns a reference until the test view closes.
func installRegistryPlanKeys(t *testing.T, view *SQLiteStore, prefix string, count int, data domain.Bootstrap) {
	t.Helper()
	keys, err := queryStrings(t.Context(), view.db, "SELECT workspace_key FROM workspace_states WHERE workspace_key LIKE ?", prefix+"%")
	if err != nil || len(keys) != count {
		t.Fatalf("registry fixture keys=%d, want %d: %v", len(keys), count, err)
	}
	source, err := captureMetadataLogicalSource(t.Context(), data, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	for _, key := range keys {
		if err := source.Retain(); err != nil {
			t.Fatal(err)
		}
		view.workspaces[key] = domain.Bootstrap{}
		view.metadataResidency.logical[key] = source
	}
}
