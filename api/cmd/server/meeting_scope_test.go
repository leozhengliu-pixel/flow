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

const meetingUnrelated = "meeting-unrelated-"

type meetingRead struct {
	query string
	args  []any
}

// The observer runs before execution. Replay reads without locks after the
// request. The seeded issue and comment IDs also appear in their JSON.
func (read meetingRead) count(t *testing.T, db *sql.DB, driver string, markers ...string) map[string]int {
	t.Helper()
	query := strings.TrimSuffix(strings.TrimSuffix(read.query, " FOR UPDATE"), " FOR SHARE")
	rows, err := db.QueryContext(t.Context(), pinnedRequestRebind(driver, query), read.args...)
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
	counts := map[string]int{}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, marker := range markers {
			for _, value := range values {
				if bytes.Contains(value, []byte(marker)) {
					counts[marker]++
					break
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return counts
}

func TestMeetingWritesSkipUnrelatedIssues(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer
	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	const first, second = "meeting-first-link", "meeting-second-link"
	const size = 300
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.meetings", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		ids := []string{first, second}
		for i := range size {
			ids = append(ids, fmt.Sprintf("%s%d", meetingUnrelated, i))
		}
		for i, id := range ids {
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("MTG-%d", i+1),
				Title: id, Team: data.Teams[0], State: data.States[0], Creator: owner, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: owner, Version: 1, CreatedAt: now}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := meetingRead{"SELECT id FROM " + table + " workspace_key=?", []any{ws}}
		if n := read.count(t, db, config.Driver, meetingUnrelated)[meetingUnrelated]; n != size {
			t.Fatalf("seeded %d unrelated rows in %s, want %d", n, table, size)
		}
	}

	path := "/api/meetings"
	for _, action := range []struct {
		name, method, body, link string
		status                   int
	}{
		{"create", http.MethodPost, fmt.Sprintf(`{"title":"Planning","startsAt":"2026-12-20T10:00:00Z","issueIds":[%q]}`, first), first, 201},
		{"attendee", http.MethodPatch, fmt.Sprintf(`{"attendeeIds":[%q]}`, owner.ID), first, 200},
		{"replace", http.MethodPatch, fmt.Sprintf(`{"issueIds":[%q]}`, second), second, 200},
		{"delete", http.MethodDelete, "", "", 204},
	} {
		var mu sync.Mutex
		var statements int
		var reads []meetingRead
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			mu.Lock()
			defer mu.Unlock()
			statements++
			q = strings.TrimSpace(q)
			if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) &&
				(strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
				reads = append(reads, meetingRead{q, slices.Clone(args)})
			}
		})
		w := (outageRequest{action.method, path, action.body, cookie}).serve(ctx, f.host.Config.Handler)
		mu.Lock()
		total, observed := statements, slices.Clone(reads)
		mu.Unlock()
		if w.Code != action.status {
			t.Fatalf("%s: HTTP %d, want %d", action.name, w.Code, action.status)
		}
		if action.method != http.MethodDelete {
			var got domain.Meeting
			if json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID == "" || !slices.Equal(got.IssueIDs, []string{action.link}) {
				t.Fatalf("%s: missing meeting or incorrect issue links", action.name)
			}
			if action.method == http.MethodPost {
				path += "/" + got.ID
			} else if !slices.Equal(got.AttendeeIDs, []string{owner.ID}) {
				t.Fatalf("%s: missing attendee", action.name)
			}
		}
		var issues, content, locked int
		links := map[string]bool{}
		for _, read := range observed {
			counts := read.count(t, db, config.Driver, meetingUnrelated, first, second)
			lock := strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE")
			if lock {
				locked += counts[meetingUnrelated]
			}
			if strings.Contains(read.query, " workspace_content_records ") {
				content += counts[meetingUnrelated]
			} else {
				issues += counts[meetingUnrelated]
				if config.Driver == "sqlite" || lock || action.method == http.MethodPost {
					for id := range counts {
						links[id] = true
					}
				}
			}
		}
		t.Logf("%s %s statements=%d issue/content selects=%d unrelated issues=%d content=%d locked=%d",
			config.Driver, action.name, total, len(observed), issues, content, locked)
		if total == 0 || issues+content != 0 || locked != 0 {
			t.Errorf("%s: want observed statements with zero unrelated rows read or locked", action.name)
		}
		if action.link != "" && (!links[first] || !links[action.link]) {
			t.Errorf("%s: expected linked issues to be read and edits to lock both existing and requested links", action.name)
		}
	}
}
