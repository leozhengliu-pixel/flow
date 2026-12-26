package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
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
	if err := view.ReloadWorkspace(ctx, home); err != nil {
		t.Fatal(err)
	}
	prefix := strings.ReplaceAll(idgen.New("registry-plan-"), "_", "-") + "-"
	t.Cleanup(func() {
		if _, err := f.db.ExecContext(context.WithoutCancel(ctx), "DELETE FROM workspace_states WHERE workspace_key LIKE ?", prefix+"%"); err != nil {
			t.Error(err)
		}
	})
	const count = 2000
	other := domain.Bootstrap{OAuthApplications: []domain.OAuthApplication{{ID: "other", ClientID: "other-client"}}}
	for start := 0; start < count; start += recordFenceBatch {
		var values []string
		var args []any
		for i := start; i < start+recordFenceBatch; i++ {
			key := fmt.Sprintf("%s%d", prefix, i)
			raw := mustMarshalScaleApplication(t, map[string]any{
				"workspace":         domain.Workspace{ID: key + "-id", URLKey: key},
				"oauthApplications": other.OAuthApplications,
			})
			values = append(values, "(?,?,?,?)")
			args = append(args, key, key+"-id", raw, "2026-01-01T00:00:00Z")
		}
		if _, err := f.db.ExecContext(ctx, "INSERT INTO workspace_states(workspace_key,workspace_id,data,updated_at) VALUES"+strings.Join(values, ","), args...); err != nil {
			t.Fatal(err)
		}
	}
	installRegistryPlanKeys(t, view, prefix, count, other)
	total := 0
	read := func() []identitySQL {
		t.Helper()
		var statements []identitySQL
		total = 0
		path := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(strings.TrimSpace(q), "SELECT") {
				total++
			}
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
	if total != 3 {
		t.Fatalf("ordinary sign-in statements %d", total)
	}
	index := map[string]string{"sqlite": "sqlite_autoindex_workspace_states_2", "mysql": "workspace_id", "postgres": "workspace_states_workspace_id_key"}[f.dialect]
	scaleAssertPlan(t, f.SQLiteStore, warm.text, warm.args, index)
	for key, source := range view.metadataResidency.logical {
		if key == home {
			continue
		}
		view.markSaveUnpublished(key, source.Stamp().workspaceID, false)
		if !view.OnlyKeyUsePending(key) {
			t.Fatal("expected a key-only mark")
		}
	}
	assertDirect()
	r := view.metadataResidency
	for i := range 3 {
		r.mu.Lock()
		r.markUnpublishedLocked(fmt.Sprintf("%s%d", prefix, i), unpublishedWrite{priority: readerRepair})
		r.mu.Unlock()
	}
	if got := read(); total != 3 || len(got) != 1 || !strings.Contains(got[0].text, "w.data") {
		t.Fatal("expected one filtered batch for three pending keys")
	} else if !strings.Contains(got[0].text, "THEN (SELECT COALESCE(SUM(c.revision),0)") || strings.Index(got[0].text, "w.data") > strings.Index(got[0].text, "SUM(c.revision)") {
		t.Fatal("expected the revision lookup inside the matching branch")
	}
	r.mu.Lock()
	for i := 3; i < 999; i++ {
		r.markUnpublishedLocked(fmt.Sprintf("%s%d", prefix, i), unpublishedWrite{priority: readerRepair})
	}
	r.mu.Unlock()
	if got := read(); total != 7 || len(got) != 5 {
		t.Fatalf("1000 candidates used %d statements, %d registry", total, len(got))
	}
	view.MarkSubscriptionGap()
	checkPending := func() {
		t.Helper()
		got := read()
		if len(got) != count/recordFenceBatch+1 || !view.WorkspaceNeedsRefresh(prefix+"0") {
			t.Fatalf("gap registry statements %d", len(got))
		}
		for _, stmt := range got {
			if len(stmt.args) > 3 && (!strings.Contains(stmt.text, "w.data") || !strings.Contains(stmt.text, "workspace_metadata_records")) {
				t.Fatal("expected the live registration filter")
			}
		}
	}
	checkPending()
	view.markSaveUnpublished(prefix+"0", "", true)
	checkPending()
	view.metadataResidency.unpublished.Delete(prefix + "0")
	view.MarkSubscriptionGap()
	view.markUnpublished(prefix + "0")
	view.MarkSubscriptionGap()
	checkPending()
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

	// Each key batch has one successor in SQL. The installed copies still
	// have the old IDs and share the home's registration fields.
	retired := func(id, key string) {
		view.workspaces[key] = domain.Bootstrap{Workspace: domain.Workspace{ID: id, URLKey: key}}
		view.metadataResidency.logical[key] = &metadataLogicalSource{refs: 1, stamp: copyStamp{workspaceID: id}, fields: view.metadataResidency.logical[home].fields}
	}
	var keys []string
	for i := 0; i <= recordFenceBatch; i++ {
		id := fmt.Sprintf("%sretired-%04d", prefix, i)
		key := id + "-key"
		if i == 0 || i == recordFenceBatch {
			key = fmt.Sprintf("%s%d", prefix, i+1)
		}
		retired(id, key)
		keys = append(keys, key)
	}
	if f.dialect == "postgres" {
		retired(prefix+"invalid", prefix+"1\x00")
	}
	directGone := read()
	view.MarkSubscriptionGap()
	gone := read()
	if len(gone) != len(directGone) {
		t.Fatalf("direct %d uncertain %d", len(directGone), len(gone))
	}
	idBatches := (len(view.workspaces) + recordFenceBatch - 1) / recordFenceBatch
	if len(gone) != idBatches+2 {
		t.Fatalf("expected %d ID batches and two key lookups, got %d statements", idBatches, len(gone))
	}
	for i, stmt := range gone[idBatches:] {
		batch := keys[i*recordFenceBatch : min((i+1)*recordFenceBatch, len(keys))]
		want := []any{cacheKindMetadata}
		for _, key := range batch {
			want = append(want, key)
		}
		if f.dialect == "mysql" {
			want = append(want, want[1:]...)
		}
		if !slices.Equal(stmt.args, want) {
			t.Fatalf("expected only the %d missing direct keys in batch %d", len(batch), i)
		}
		checkRegistryKeyPlan(t, f.SQLiteStore, stmt, len(batch))
	}
}

func checkRegistryKeyPlan(t *testing.T, s *SQLiteStore, stmt identitySQL, keys int) {
	t.Helper()
	ctx := t.Context()
	switch s.dialect {
	case "sqlite":
		var id, parent, unused int
		var plan string
		if err := s.db.QueryRowContext(ctx, "EXPLAIN QUERY PLAN "+stmt.text, stmt.args...).Scan(&id, &parent, &unused, &plan); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, "SEARCH w USING INDEX sqlite_autoindex_workspace_states_1 (workspace_key=?)") {
			t.Errorf("workspace key lookup: %s", plan)
		}
	case "postgres":
		plan, err := queryStrings(ctx, s.db, "EXPLAIN "+stmt.text, stmt.args...)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range plan {
			if strings.Contains(line, "workspace_states_pkey") && i+1 < len(plan) &&
				strings.Contains(plan[i+1], "Index Cond:") && strings.Contains(plan[i+1], "workspace_key =") {
				return
			}
		}
		t.Errorf("expected a workspace key seek: %v", plan)
	case "mysql":
		var raw []byte
		if err := s.db.QueryRowContext(ctx, "EXPLAIN FORMAT=JSON "+stmt.text, stmt.args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plan struct {
			QueryBlock struct {
				Table struct {
					Name   string `json:"table_name"`
					Key    string `json:"key"`
					Access string `json:"access_type"`
				} `json:"table"`
			} `json:"query_block"`
		}
		if err := json.Unmarshal(raw, &plan); err != nil {
			t.Fatal(err)
		}
		want := "range"
		if keys == 1 {
			want = "const"
		}
		if table := plan.QueryBlock.Table; table.Name != "w" || table.Key != "PRIMARY" || table.Access != want {
			t.Fatalf("expected %s lookup by workspace key: %s", want, raw)
		}
		tx, err := s.db.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		// Discount the reads made by SHOW SESSION STATUS itself.
		first := identityHandlers(t, ctx, tx)
		before := identityHandlers(t, ctx, tx)
		n, err := identityExecute(ctx, tx, stmt.text, stmt.args)
		if err != nil {
			t.Fatal(err)
		}
		var reads int64
		for name, after := range identityHandlers(t, ctx, tx) {
			delta := after - before[name] - (before[name] - first[name])
			if delta < 0 {
				t.Fatalf("unstable counter %s: %d", name, delta)
			}
			reads += delta
		}
		t.Logf("%d keys, %d rows, %d handler reads", keys, n, reads)
		if n != 1 || reads > int64(keys+50) {
			t.Errorf("expected one successor in at most %d reads, got %d rows and %d reads", keys+50, n, reads)
		}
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
