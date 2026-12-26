package main

import (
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

func TestTeamPatchSkipsUnrelatedRows(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws, owner, team := f.data.Workspace.URLKey, f.data.Viewer, f.data.Teams[0]
	const marker, size = "team-patch-unrelated-", 300
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.team_patch", "", nil, func(data *domain.Bootstrap) error {
		other := domain.Team{ID: "other-team", Name: "Other", Key: "OTH"}
		data.Teams = append(data.Teams, other)
		now := time.Now().UTC()
		for i := range size + 1 {
			id := fmt.Sprintf("%s%d", marker, i)
			target := other
			if i == size {
				id, target = "patch-target", team
			}
			issue := domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", target.Key, i+1), Number: i + 1, Title: id, Team: target,
				State: data.States[0], Creator: owner, Version: 1, CreatedAt: now, UpdatedAt: now}
			if i == size {
				issue.Assignee = &domain.User{ID: "outside"}
				issue.SubscriberIDs = []string{owner.ID, "outside"}
			}
			data.Issues = append(data.Issues, issue)
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: owner, Version: 1, CreatedAt: now}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := taskIssueSelect{"SELECT id FROM " + table + " workspace_key=?", []any{ws}}
		if got := read.markedRows(t, db, config.Driver, marker); got != size {
			t.Fatalf("seeded %d unrelated rows in %s, want %d", got, table, size)
		}
	}

	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	actor := mcpActor{WorkspaceKey: ws, User: owner, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	for _, test := range []struct {
		name, body string
		tool       bool
	}{
		{"key", `{"key":"PAT"}`, false},
		{"tool-key", `{"key":"TPT"}`, true},
		{"tool-private", `{"private":true}`, true},
		{"public", `{"private":false}`, false},
		{"private", `{"private":true}`, false},
		{"empty", `{}`, false},
		{"subteam", `{"subTeamAction":"detach"}`, false},
		{"retire", `{"retired":true}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			var reads []taskIssueSelect
			var count int
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				mu.Lock()
				defer mu.Unlock()
				count++
				q = strings.TrimSpace(q)
				if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) &&
					(strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
					reads = append(reads, taskIssueSelect{q, slices.Clone(args)})
				}
			})
			if test.tool {
				args := map[string]any{"id": team.ID}
				if err := json.Unmarshal([]byte(test.body), &args); err != nil {
					t.Fatal(err)
				}
				result, err := f.service.callFlowTool(store.ContextWithActor(ctx, owner), actor, "save_team", args)
				var receipt domain.Team
				if err != nil || jsonClone(result, &receipt) != nil || receipt.ID != team.ID || receipt.Key != "TPT" {
					t.Fatalf("save_team returned an unexpected receipt: %v", err)
				}
			} else {
				req := outageRequest{http.MethodPatch, "/api/workspaces/" + ws + "/teams/" + team.ID, test.body, cookie}
				w := req.serve(ctx, f.host.Config.Handler)
				var got domain.Team
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != team.ID {
					t.Fatalf("unexpected team response (HTTP %d)", w.Code)
				}
			}

			// Replay after the request, without taking the observed locks.
			mu.Lock()
			total, observed := count, slices.Clone(reads)
			mu.Unlock()
			var issues, content, locked int
			for _, read := range observed {
				n := read.markedRows(t, db, config.Driver, marker)
				if strings.Contains(read.query, " workspace_content_records ") {
					content += n
				} else {
					issues += n
				}
				if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
					locked += n
				}
			}
			t.Logf("%s statements=%d selects=%d unrelated issues=%d content=%d locked=%d", config.Driver, total, len(observed), issues, content, locked)
			if total == 0 || issues+content != 0 || locked != 0 {
				t.Error("want observed statements and zero unrelated rows read or locked")
			}
			if test.name == "tool-private" {
				issue, err := repo.IssueRecord(t.Context(), ws, "patch-target")
				if err != nil || issue.Team.Key != "TPT" || issue.Identifier != fmt.Sprintf("%s-%d", team.Key, size+1) ||
					issue.Assignee != nil || !slices.Equal(issue.SubscriberIDs, []string{owner.ID}) {
					t.Fatalf("unexpected target issue after privacy change: %v", err)
				}
			}
		})
	}
}
