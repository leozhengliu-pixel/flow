package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const slaUnrelated = "sla-unrelated-"

type slaRuleRead struct {
	query string
	args  []any
}

// Replay after the request. The marked issues and comments never change.
func (r slaRuleRead) unrelatedRows(t *testing.T, db *sql.DB, driver string) int {
	t.Helper()
	query := strings.TrimSuffix(strings.TrimSuffix(r.query, " FOR UPDATE"), " FOR SHARE")
	rows, err := db.QueryContext(t.Context(), pinnedRequestRebind(driver, query), r.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	values := make([]sql.RawBytes, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	count := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if bytes.Contains(value, []byte(slaUnrelated)) {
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

func TestSLARuleWritesSkipUnrelatedRows(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws := f.data.Workspace.URLKey
	const unrelated, matching = 300, 205
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.sla_scope", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		data.Settings["sla"] = map[string]any{"enabled": true}
		for i := range unrelated + matching {
			id, priority := fmt.Sprintf("%s%d", slaUnrelated, i), 3
			if i >= unrelated {
				id, priority = fmt.Sprintf("sla-match-%d", i), 1
			}
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("SLA-%d", i+1), Title: id, Priority: priority,
				Team: data.Teams[0], State: data.States[0], Creator: data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: data.Viewer, Version: 1, CreatedAt: now}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := slaRuleRead{"SELECT id FROM " + table + " workspace_key=?", []any{ws}}
		if got := read.unrelatedRows(t, db, config.Driver); got != unrelated {
			t.Fatalf("%s seeded %d rows", table, got)
		}
	}

	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	save := func(method, suffix, body string, status int, all bool) string {
		t.Helper()
		var mu sync.Mutex
		var reads []slaRuleRead
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
			q := strings.TrimSpace(query)
			if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) &&
				(strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
				mu.Lock()
				reads = append(reads, slaRuleRead{q, slices.Clone(args)})
				mu.Unlock()
			}
		})
		w := (outageRequest{method, "/api/sla-rules" + suffix, body, cookie}).serve(ctx, f.host.Config.Handler)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d", method, suffix, w.Code, status)
		}
		mu.Lock()
		observed := slices.Clone(reads)
		mu.Unlock()
		var issues, content, locked int
		for _, read := range observed {
			n := read.unrelatedRows(t, db, config.Driver)
			if strings.Contains(read.query, " workspace_content_records ") {
				content += n
			} else if all {
				// Every issue now needs a clock. Its comment is still unrelated.
				continue
			} else {
				issues += n
			}
			if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
				locked += n
			}
		}
		if len(observed) == 0 || issues+content+locked != 0 {
			t.Errorf("%s %s: %d selects, unrelated issues=%d content=%d locked=%d, want observed reads and zero unrelated rows", method, suffix, len(observed), issues, content, locked)
		}
		if suffix == "/reorder" {
			return ""
		}
		var rule domain.SLARule
		if json.Unmarshal(w.Body.Bytes(), &rule) != nil || rule.ID == "" {
			t.Fatal("missing saved rule")
		}
		return rule.ID
	}
	check := func(rule, status string, want int) {
		t.Helper()
		data, ok := repo.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
		if !ok {
			t.Fatal("missing workspace")
		}
		got := 0
		for _, sla := range data.IssueSLAs {
			if sla.RuleID == rule && sla.Status == status && (strings.HasPrefix(sla.IssueID, "sla-match-") || strings.HasPrefix(sla.IssueID, slaUnrelated)) {
				got++
			}
		}
		if got != want {
			t.Fatalf("immediately after save: got %d %s clocks, want %d", got, status, want)
		}
	}
	urgent := save(http.MethodPost, "", `{"name":"Urgent","filters":{"priority":1}}`, 201, false)
	check(urgent, "active", matching)
	save(http.MethodPatch, "/"+urgent, fmt.Sprintf(`{"pauseStatuses":[%q]}`, f.data.States[0].ID), 200, false)
	check(urgent, "paused", matching)
	remove := save(http.MethodPost, "", `{"name":"Default","action":"remove"}`, 201, false)
	save(http.MethodPost, "/reorder", fmt.Sprintf(`{"ids":[%q,%q]}`, remove, urgent), 200, false)
	check(urgent, "removed", matching)
	save(http.MethodPatch, "/"+remove, `{"action":"add"}`, 200, true)
	check(remove, "active", matching+unrelated)
}
