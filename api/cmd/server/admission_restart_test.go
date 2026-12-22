package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// The policy moves before the live check of every admission. Without a restart
// left, an actor who was just removed is denied, and one who kept access is
// asked to try again. Neither writes. The other member's role alternates
// across the cases: setting the role he already has would move no policy.
func TestAdmissionRestartsUsedUp(t *testing.T) {
	p := newIssueUpdatePeers(t)
	p.seed(t, "edit-team", [2]string{"restless"})
	document := authRequest[domain.Document](t, p.admin, http.MethodPost, p.host.URL+"/api/documents", map[string]any{"title": "Restless", "teamIds": []string{"edit-team"}}, p.workspace, http.StatusCreated)
	_, other := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Other editor", idgen.New("restart-other-")+"@example.test", "member", "edit-team")
	var turns atomic.Int64
	db := openOutageVerificationDB(t, p.config)
	for _, route := range []struct{ pattern, target, body, row string }{
		{"PATCH /api/projects/{id}", "edit-project", `{"summary":"After the change"}`, "workspace_metadata_records WHERE field='projects' AND record_key"},
		{"PATCH /api/documents/{id}", document.ID, `{"title":"After the change"}`, "workspace_metadata_records WHERE field='documents' AND record_key"},
		{"PATCH /api/issue-records/{id}", "restless", `{"title":"After the change"}`, "issue_records WHERE id"},
	} {
		stored := func(t *testing.T) (raw []byte) {
			t.Helper()
			if err := db.QueryRowContext(t.Context(), fmt.Sprintf(`SELECT data FROM %s='%s' AND workspace_key='%s'`, route.row, route.target, p.workspace)).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			return raw
		}
		for _, removed := range []bool{false, true} {
			name := strings.Split(route.pattern, "/")[2] + "/allowed"
			if removed {
				name = strings.Split(route.pattern, "/")[2] + "/removed"
			}
			t.Run(name, func(t *testing.T) {
				member, actor := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Editor", idgen.New("restart-editor-")+"@example.test", "member", "edit-team")
				attempts := int64(routeWriteModes[route.pattern].restarts + 1)
				row := stored(t)
				var checks, events atomic.Int64
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					if strings.Contains(q, "INSERT INTO domain_events(") {
						events.Add(1)
					}
					if !strings.Contains(q, "FROM workspace_states w CROSS JOIN record_journal_mode m") || !strings.Contains(q, "LEFT JOIN auth_sessions s") {
						return
					}
					// The snapshot of this admission has ended.
					n := checks.Add(1)
					before, err := p.writer.AuthzEpoch(t.Context(), p.data.Workspace.ID)
					if err != nil {
						t.Error(err)
					}
					if removed && n == attempts {
						err = p.writer.RemoveMember(t.Context(), p.data.Workspace.ID, actor.ID)
					} else {
						err = p.writer.UpdateMemberRole(t.Context(), p.data.Workspace.ID, other.ID, []string{"member", "admin"}[turns.Add(1)%2])
					}
					if err != nil {
						t.Error(err)
					}
					if after, err := p.writer.AuthzEpoch(t.Context(), p.data.Workspace.ID); err != nil || after == before {
						t.Errorf("the policy did not move before access check %d: epoch %s, then %s, %v", n, before, after, err)
					}
				})
				method, path, _ := strings.Cut(strings.Replace(route.pattern, "{id}", route.target, 1), " ")
				r := httptest.NewRequestWithContext(ctx, method, p.host.URL+path, strings.NewReader(route.body))
				r.Header.Set("X-Workspace-Key", p.workspace)
				r.Header.Set("Content-Type", "application/json")
				for _, cookie := range member.Jar.Cookies(r.URL) {
					r.AddCookie(cookie)
				}
				w := httptest.NewRecorder()
				p.peer.ServeHTTP(w, r)
				if !bytes.Equal(stored(t), row) {
					t.Errorf("status %d, but the record changed", w.Code)
				}
				// The last check of someone who kept access reads the policy too.
				want := attempts + 1
				if removed {
					want = attempts
					if w.Code != http.StatusForbidden || w.Header().Get("Retry-After") != "" {
						t.Errorf("removed: status=%d body=%s", w.Code, w.Body)
					}
				} else {
					assertRetryableOutage(t, w)
				}
				if checks.Load() != want || events.Load() != 0 || p.refreshes.Load() != 0 {
					t.Errorf("checks=%d want=%d events=%d refreshes=%d", checks.Load(), want, events.Load(), p.refreshes.Load())
				}
			})
		}
	}
}
