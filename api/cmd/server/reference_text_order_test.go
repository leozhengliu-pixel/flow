package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestReferenceTextPointReadOrder(t *testing.T) {
	useProductionAggregateLookups(t)
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := referenceFixture{scalePlatformFixture: resourceAccessScaleFixture(t, openScaleServerTestStore(t, cfg))}
	ws, team := f.data.Workspace, f.data.Teams[0]
	private := createReferenceTeam(t, f.scalePlatformFixture, "HID", true)
	f.admin, f.viewer = resourceAccessScaleJoin(t, f.scalePlatformFixture, "Editor", idgen.New("editor-")+"@example.test", "member", team.ID)
	policy := f.data
	policy.Viewer, policy.ViewerRole = f.viewer, "member"
	policy.Teams = append(slices.Clone(policy.Teams), private)
	policy.TeamMembers = []domain.TeamMember{{TeamID: team.ID, UserID: f.viewer.ID, Role: "member"}}
	peer := openScaleServerTestStore(t, cfg)
	for index, path := range []string{"loop", "label only", "markdown"} {
		t.Run(path, func(t *testing.T) {
			ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
			now := time.Now().UTC()
			issues := make([]domain.Issue, 2)
			if path == "label only" {
				// Two other IDs still qualify for a page.
				issues = make([]domain.Issue, 3)
			}
			var nodes []any
			var labels []string
			for i := range issues {
				n := 10*index + i + 1
				id, label := referenceIssue(n), fmt.Sprintf("%s-%d", team.Key, n)
				issues[i] = domain.Issue{ID: id, Identifier: label, Number: n, Title: fmt.Sprintf("Original title %d", n), Team: team, State: f.data.States[0], Version: 1, Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
				if i == 0 && path == "label only" {
					id = ""
				}
				nodes = append(nodes, map[string]any{"type": "mention", "attrs": map[string]any{"mentionType": "issue", "id": id, "label": label}})
				labels = append(labels, label)
			}
			issues[0].Description = strings.Repeat("w", store.MetadataRecordPageMaxBytes/2+1)
			if err := f.repository.ImportIssues(ctx, ws.URLKey, issues); err != nil {
				t.Fatal(err)
			}
			moved := slices.Clone(issues)
			for i := range moved {
				moved[i].Team = private
				moved[i].PreviousIdentifiers = []string{labels[i]}
				moved[i].Identifier = fmt.Sprintf("%s-%d", private.Key, moved[i].Number)
				moved[i].Version++
			}
			// The observer runs before the SELECT. Commit both changes on a
			// separate connection after the page and before the first point.
			var page, committed atomic.Bool
			observed := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, ",i.data FROM issue_records i WHERE ") {
					page.Store(true)
				}
				if page.Load() && strings.Contains(q, " FROM issue_records WHERE workspace_key=? AND id=?") && committed.CompareAndSwap(false, true) {
					if err := peer.ImportIssues(ctx, ws.URLKey, moved); err != nil {
						t.Fatal(err)
					}
				}
			})
			var got string
			if path == "markdown" {
				body := strings.Join(labels, " ")
				r := f.request(t, http.MethodPost, "/api/loops", map[string]string{"name": "Review issues", "instructions": body})
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r.WithContext(observed))
				var loop domain.Loop
				if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &loop) != nil {
					t.Fatalf("save loop HTTP %d", w.Code)
				}
				query := store.IssueRecordQuery{Workspace: ws.URLKey, Access: &store.IssueRecordAccess{WorkspaceID: ws.ID, UserID: f.viewer.ID, VisibleTeamIDs: []string{team.ID}}}
				var points []domain.Issue
				for _, label := range labels {
					if issue, err := f.repository.AuthorizedIssueRecord(ctx, query, label); err == nil && issue.Identifier == label {
						points = append(points, issue)
					}
				}
				want := loopMentionsIn(loopMarkdownDocumentWithIssues(&policy, body, points))
				if chips := loopMentionsIn(loop.InstructionsData); len(want) != 0 || !reflect.DeepEqual(chips, want) {
					t.Errorf("saved chips %v, ordered reads %v", chips, want)
				}
				got = string(mustJSON(t, loop.InstructionsData))
			} else {
				render := func(ctx context.Context, items ...any) string {
					return f.service.loopInstructionReferences(ctx, ws.URLKey, policy, domain.Loop{InstructionsData: map[string]any{"type": "doc", "content": items}})
				}
				got = render(observed, nodes...)
				var want strings.Builder
				for _, node := range nodes {
					want.WriteString(render(ctx, node))
				}
				if got != want.String() {
					t.Errorf("loop lines %q, ordered reads %q", got, want.String())
				}
			}
			if !committed.Load() || strings.Contains(got, issues[1].Title) || strings.Contains(got, issues[1].ID) {
				t.Fatalf("peer move before first point = %t, result %q", committed.Load(), got)
			}
		})
	}
}
