package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type issueGroupPacketKey struct{}

func TestMySQLFamilyCloseSmallPacket(t *testing.T) {
	checkIssueGroupPacket(t, "family", 0, 24<<10)
}

func TestMySQLTemplateCreateSmallPacket(t *testing.T) {
	checkIssueGroupPacket(t, "template", 100<<10, 14<<10)
}

func checkIssueGroupPacket(t *testing.T, action string, rootBytes, childBytes int) {
	t.Helper()
	if platformDatabaseFixtureScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("requires MySQL session packet limits")
	}
	const n, packet = 13, 256 << 10
	child := strings.Repeat("x", childBytes)
	root := strings.Repeat("y", rootBytes)
	f := seedIssueGroup(t, action, n, n, child, func(repo *store.SQLiteStore) {
		candidatePools(repo, "mysql")
	})
	ws := f.data.Workspace
	head := issueGoldenHead(t, f.repository, ws.URLKey)
	count := func(q string, args ...any) int {
		t.Helper()
		var total int
		if err := f.db.QueryRow(q, args...).Scan(&total); err != nil {
			t.Fatal(err)
		}
		return total
	}
	const collection = "SELECT total FROM issue_collection_counts WHERE workspace_key=?"
	wantTotal := count(collection, ws.URLKey)
	wantEvent := "issue.updated"
	r, ids := issueGroupRequest(t, f, action, n, 0)
	if action == "template" {
		wantTotal += n
		wantEvent = "issue.created"
		r = f.request(t, http.MethodPost, "/api/issues", domain.IssueCreateInput{TeamID: f.data.Teams[0].ID, TemplateID: "checklist", Description: root})
	}
	var reads, upserts, histories atomic.Int32
	ctx := context.WithValue(t.Context(), issueGroupPacketKey{}, packet)
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if q == "SELECT @@SESSION.max_allowed_packet" {
			reads.Add(1)
			return
		}
		group := issueGroupSQL(q, args)
		if (group == "historyRead" || group == "historyWrite") && reads.Load() == 0 {
			t.Error("history prepared before packet check")
		}
		if !strings.HasPrefix(q, "INSERT INTO ") {
			return
		}
		switch group {
		case "upsert":
			upserts.Add(1)
		case "historyWrite":
			histories.Add(1)
		case "indexWrite", "search":
		default:
			return
		}
		// Include SQL rewriting, literals and worst-case escaping.
		size := len(q) + 1024
		for _, arg := range args {
			size += 32 + 2*len(argumentBytes(arg))
		}
		if size > packet {
			t.Errorf("%s needs up to %d bytes, packet %d", group, size, packet)
		}
	})
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	stored := checkIssueGroup(t, f, action, n, ids, w)
	if reads.Load() != 1 || upserts.Load() != n || histories.Load() != n {
		t.Fatalf("packet reads=%d issue writes=%d history writes=%d", reads.Load(), upserts.Load(), histories.Load())
	}
	var rootID, state string
	for id, row := range stored {
		want := child
		if row.ParentID == nil {
			rootID, state, want = id, row.State.ID, root
		}
		var raw []byte
		if err := f.db.QueryRow("SELECT data FROM workspace_content_records WHERE workspace_key=? AND resource_id=? AND kind='issue_field_history'", ws.URLKey, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var history struct {
			Version int64
			Fields  map[string]int64
		}
		if json.Unmarshal(raw, &history) != nil || history.Version != row.Version || history.Fields["stateId"] != row.Version || row.Description != want {
			t.Fatalf("%s v%d history=%v description bytes=%d", id, row.Version, history, len(row.Description))
		}
	}
	total := count(collection, ws.URLKey)
	scoped := count("SELECT COALESCE(SUM(total),0) FROM issue_scope_counts WHERE workspace_key=? AND scope_type='workspace' AND state_id=?", ws.URLKey, state)
	actual := count("SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND state_id=?", ws.URLKey, state)
	if total != wantTotal || scoped != actual || actual < n {
		t.Fatalf("collection=%d want %d, state count=%d rows=%d", total, wantTotal, scoped, actual)
	}
	page, err := f.repository.WorkspaceChanges(t.Context(), ws.ID, head, 2)
	if err != nil || page.ResyncRequired || page.HasMore || len(page.Records) != 1 || page.Records[0].Event.Type != wantEvent || page.Records[0].Event.AggregateID != rootID {
		t.Fatalf("expected one %s event for %s, got %d: %v", wantEvent, rootID, len(page.Records), err)
	}
}
