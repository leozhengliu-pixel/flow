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
			args = append(args, key, key+"-id", raw, "2026-01-01T00:00:00Z")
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
	assertDirect := func() identitySQL {
		t.Helper()
		got := read()
		if len(got) != 1 {
			t.Fatalf("expected one registry statement, got %d", len(got))
		}
		stmt := got[0]
		if strings.Contains(stmt.text, "w.data") || strings.Contains(stmt.text, "workspace_metadata_records") {
			t.Fatal("unexpected registration filter")
		}
		if len(stmt.args) < 2 || len(stmt.args) > 3 || stmt.args[1] != f.data.Workspace.ID {
			t.Fatal("expected a home ID lookup")
		}
		return stmt
	}
	warm := assertDirect()
	index := map[string]string{"sqlite": "sqlite_autoindex_workspace_states_2", "mysql": "workspace_id", "postgres": "workspace_states_workspace_id_key"}[f.dialect]
	scaleAssertPlan(t, f.SQLiteStore, warm.text, warm.args, index)
	for key, source := range view.metadataResidency.logical {
		if key == home {
			continue
		}
		view.markSaveUnpublished(key, source.Stamp().workspaceID, false)
		if mark, ok := view.metadataResidency.unpublished.Load(key); !ok || !mark.(*unpublishedWrite).keyOnly {
			t.Fatal("expected a key-only mark")
		}
	}
	assertDirect()
	view.MarkSubscriptionGap()
	if mark, ok := view.metadataResidency.unpublished.Load(prefix + "0"); !ok || !mark.(*unpublishedWrite).gap || !mark.(*unpublishedWrite).passive {
		t.Fatal("expected a passive gap")
	}
	assertDirect()
	view.markSaveUnpublished(prefix+"0", "", true)
	if got := read(); len(got) != 1 || !strings.Contains(got[0].text, "w.data") || !strings.Contains(got[0].text, "workspace_metadata_records") {
		t.Fatal("expected the live registry filter for an unknown commit")
	}
	view.metadataResidency.unpublished.Delete(prefix + "0")
	view.MarkSubscriptionGap()
	// Neither a prior gap nor a subsequent one can mask our own missed write.
	view.markUnpublished(prefix + "0")
	view.MarkSubscriptionGap()
	if got := read(); len(got) != 1 || !strings.Contains(got[0].text, "w.data") || !strings.Contains(got[0].text, "workspace_metadata_records") {
		t.Fatal("expected the live registry filter for a missed write")
	}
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

	// The cold query must still seek each root by ID.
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
		if !strings.Contains(plan, "range scan on w using workspace_id") {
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

	// Lost IDs spanning multiple batches still get just one key lookup.
	// The home registration remains installed and owns the shared fields.
	var keys []string
	for i := 0; i <= recordFenceBatch; i++ {
		id := fmt.Sprintf("%sretired-%04d", prefix, i)
		key := id + "-key"
		if i == recordFenceBatch && f.dialect == "postgres" {
			key += "\x00"
		} else {
			keys = append(keys, key)
		}
		view.workspaces[key] = domain.Bootstrap{Workspace: domain.Workspace{ID: id, URLKey: key}}
		view.metadataResidency.logical[key] = &metadataLogicalSource{refs: 1, stamp: copyStamp{workspaceID: id}, fields: view.metadataResidency.logical[home].fields}
	}
	gone := read()
	if len(gone) != len(cold)+2 {
		t.Fatalf("expected one more ID batch and one key lookup, got %d statements after %d", len(gone), len(cold))
	}
	if args := gone[len(gone)-1].args; len(args) != 2 || args[1] != string(mustMarshalScaleApplication(t, keys)) {
		t.Fatal("expected only the missing direct keys in one array")
	}
}

// Each installed source has its own stamp. The shared fixture owns the
// identical registration fields until all the plan probes have finished.
func installRegistryPlanKeys(t *testing.T, view *SQLiteStore, prefix string, count int, data domain.Bootstrap) {
	t.Helper()
	rows, err := view.db.QueryContext(t.Context(), "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key LIKE ?", prefix+"%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	source, err := captureMetadataLogicalSource(t.Context(), data, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(source.Release)
	n := 0
	for rows.Next() {
		var key, id string
		if err := rows.Scan(&key, &id); err != nil {
			t.Fatal(err)
		}
		view.workspaces[key] = domain.Bootstrap{Workspace: domain.Workspace{ID: id, URLKey: key}}
		view.metadataResidency.logical[key] = &metadataLogicalSource{refs: 1, stamp: copyStamp{workspaceID: id}, fields: source.fields}
		n++
	}
	if err := rows.Err(); err != nil || n != count {
		t.Fatalf("registry fixture keys=%d, want %d: %v", n, count, err)
	}
}
