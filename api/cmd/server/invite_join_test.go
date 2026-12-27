package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func inviteJoinRequest(ctx context.Context, f scalePlatformFixture, token string) *http.Request {
	const path = "/api/invite-links/join"
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"token":%q}`, token)))
	r.Header = scaleSmallReadRequest(f, path).Header
	r.Header.Set("Content-Type", "application/json")
	r.Header.Del("X-Workspace-Key")
	return r
}

func TestInviteJoinSkipsIssueAndCommentRows(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			link := idgen.New("link_")
			seedInviteCost(t, t.Context(), f, 300, 2, link)
			for _, welcome := range []bool{false, true} {
				var wantNotices int32
				if welcome {
					wantNotices = 1
					if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.welcome", "", nil, func(d *domain.Bootstrap) error {
						d.WorkspaceSettings.WelcomeMessageEnabled = true
						d.WorkspaceSettings.WelcomeMessage = "Welcome"
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				who := f
				who.admin, _ = platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Member", idgen.New("member-")+"@example.test")
				var reads, locks, joins, notices atomic.Int32
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					if strings.HasPrefix(q, "INSERT INTO domain_events") {
						if slices.Contains(args, any("workspace_invite_link.joined")) {
							joins.Add(1)
						}
						if slices.Contains(args, any("notification.welcome_sent")) {
							notices.Add(1)
						}
					}
					if strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ") && (!welcome || slices.Contains(args, any("comment")) || strings.Contains(q, "'comment'")) {
						reads.Add(1)
						if strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") {
							locks.Add(1)
						}
					}
				})
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, inviteJoinRequest(ctx, who, link))
				var result domain.WorkspaceMembership
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Workspace.ID != f.data.Workspace.ID || result.IssueCount != 300 || joins.Load() != 1 || notices.Load() != wantNotices {
					t.Fatalf("welcome=%t status=%d issues=%d joins=%d notices=%d", welcome, w.Code, result.IssueCount, joins.Load(), notices.Load())
				}
				if reads.Load() != 0 {
					t.Errorf("welcome=%t unrelated issue/comment statements=%d locking=%d", welcome, reads.Load(), locks.Load())
				}
			}
		})
	}
}
