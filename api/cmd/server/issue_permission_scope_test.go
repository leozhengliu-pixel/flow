package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type permissionScopeRead struct {
	query string
	args  []any
}

// Only the target changes. Replay after the response without taking locks,
// counting each unrelated row once even if several columns contain its ID.
func (read permissionScopeRead) unrelated(t *testing.T, db *sql.DB, driver, marker string) int {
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
	dest := make([]any, len(values))
	for i := range values {
		dest[i] = &values[i]
	}
	count := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if bytes.Contains(value, []byte(marker)) {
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

func TestIssuePermissionWritesSkipUnrelatedRows(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0]
	client, member := resourceAccessScaleJoin(t, f, "Editor", idgen.New("editor-")+"@example.test", "member", team.ID)
	owner := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	editor := outageCookie(ws, sessionTokenOf(t, client, f.host.URL))
	target := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Permission target", "teamId": team.ID}, ws, http.StatusCreated)
	const size = 300
	marker := idgen.New("unrelated-")
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.permission_scope", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		for i := range size {
			id := fmt.Sprintf("%s-%d", marker, i)
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("UNR-%d", i+1),
				Title: id, Team: team, State: target.State, Creator: f.data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: f.data.Viewer, Version: 1, CreatedAt: now}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := permissionScopeRead{"SELECT id FROM " + table + " workspace_key=?", []any{ws}}
		if n := read.unrelated(t, db, config.Driver, marker); n != size {
			t.Fatalf("seeded %d unrelated rows in %s, want %d", n, table, size)
		}
	}

	for _, family := range []string{"issues", "issue-records"} {
		t.Run(family, func(t *testing.T) {
			path := "/api/" + family + "/" + target.ID + "/permissions"
			grant := path + "/issue_permission_user_" + member.ID
			for _, action := range []struct {
				method, path, body string
				status             int
			}{
				{http.MethodPut, path, fmt.Sprintf(`{"permissions":[{"subjectType":"user","subjectId":%q,"role":"editor"}]}`, member.ID), http.StatusOK},
				{http.MethodPatch, grant, `{"role":"commenter"}`, http.StatusOK},
				{http.MethodDelete, grant, "", http.StatusNoContent},
			} {
				for _, actor := range []struct {
					name   string
					cookie func(*http.Request)
					status int
				}{{"member", editor, http.StatusForbidden}, {"owner", owner, action.status}} {
					var mu sync.Mutex
					var reads []permissionScopeRead
					ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
						q = strings.TrimSpace(q)
						if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) &&
							(strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
							mu.Lock()
							reads = append(reads, permissionScopeRead{q, slices.Clone(args)})
							mu.Unlock()
						}
					})
					r := outageRequest{action.method, action.path, action.body, actor.cookie}
					w := r.serve(ctx, f.host.Config.Handler)
					if w.Code != actor.status {
						t.Fatalf("%s %s status=%d want=%d: %s", action.method, actor.name, w.Code, actor.status, w.Body)
					}
					mu.Lock()
					observed := slices.Clone(reads)
					mu.Unlock()
					var issues, content, locked int
					for _, read := range observed {
						n := read.unrelated(t, db, config.Driver, marker)
						if strings.Contains(read.query, " workspace_content_records ") {
							content += n
						} else {
							issues += n
						}
						if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
							locked += n
						}
					}
					t.Logf("%s %s reads=%d unrelated issues=%d content=%d locked=%d", action.method, actor.name, len(observed), issues, content, locked)
					if len(observed) == 0 || issues+content != 0 || locked != 0 {
						t.Errorf("%s %s expected observed reads with zero unrelated rows read or locked", action.method, actor.name)
					}
				}
			}
		})
	}
}

type permissionWriteStep struct {
	name, method, suffix, body string
	actor                      func(*http.Request)
	code                       int
	event                      string
	removed                    []deletedIssueSubject
}

func TestIssuePermissionWriteDifferential(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	team := setupCreate[domain.Team](t, f.admin, f.host.URL+"/api/workspaces/"+ws+"/teams",
		map[string]any{"name": "Permissions", "key": "PRM", "private": true}, "")
	creatorClient, author := resourceAccessScaleJoin(t, f, "Creator", idgen.New("creator-")+"@example.test", "member", team.ID)
	client, member := resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", f.data.Teams[0].ID)
	creator := outageCookie(ws, sessionTokenOf(t, creatorClient, f.host.URL))
	reader := outageCookie(ws, sessionTokenOf(t, client, f.host.URL))
	admin := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	target := authRequest[domain.Issue](t, creatorClient, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Permissionneedle", "teamId": team.ID}, ws, http.StatusCreated)
	// Guests see only their own directory. Development uses the installed users.
	_, guest := resourceAccessScaleJoin(t, f, "Guest", idgen.New("guest-")+"@example.test", "guest", team.ID)
	for _, development := range []bool{false, true} {
		t.Run(fmt.Sprintf("directory/development=%v", development), func(t *testing.T) {
			ctx, closeOutput := beginMetadataOutputReads(t.Context())
			defer closeOutput()
			var data domain.Bootstrap
			var ok bool
			var err error
			id := guest.ID
			if development {
				id = ""
				data, ok = repo.BootstrapFor(ws)
			} else {
				data, ok, err = repo.BootstrapForUser(ctx, ws, id)
			}
			if !ok || err != nil {
				t.Fatal("read permission directory", err)
			}
			read, err := repo.BeginIssueWriteAuthorizationRead(ctx, id, nil, store.IssueWriteAuthorizationRequest{Query: store.IssueRecordQuery{Workspace: ws}, IDs: []string{target.ID}})
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			if !read.CoversPermissionWrite(target.ID, development) {
				t.Fatal("expected target header")
			}
			// Check the boundary between retained ancestry and the full lookup.
			child := read.Data.Issues[0]
			parent := domain.Issue{ID: "parent", Team: child.Team}
			child.ParentID = &parent.ID
			read.Data.Issues = []domain.Issue{child, parent}
			if !read.CoversPermissionWrite(child.ID, development) {
				t.Fatal("same-team parent missing from retained authorization")
			}
			read.Data.Issues[1].Team = f.data.Teams[0]
			if read.CoversPermissionWrite(child.ID, development) {
				t.Fatal("cross-team parent needs the full projection")
			}
			read.Data.Issues = read.Data.Issues[:1]
			if read.CoversPermissionWrite(child.ID, development) {
				t.Fatal("incomplete ancestry needs the full projection")
			}
			grants := []domain.IssuePermission{}
			for _, user := range []string{guest.ID, author.ID, member.ID, "unknown"} {
				grants = append(grants, domain.IssuePermission{SubjectType: "user", SubjectID: user, Role: "viewer"})
			}
			users, err := read.PermissionUsers(ctx, grants, development)
			if err != nil {
				t.Fatal(err)
			}
			for _, grant := range grants {
				if validIssuePermission(data, grant) != validIssuePermission(domain.Bootstrap{Users: users}, grant) {
					t.Fatal("user subject differs from viewer directory", grant.SubjectID)
				}
			}
		})
	}
	user := fmt.Sprintf(`{"subjectType":" USER ","subjectId":" %s ","role":" EDITOR "}`, member.ID)
	mixed := fmt.Sprintf(`{"permissions":[%s,{"subjectType":"team","subjectId":%q,"role":"viewer"},{"subjectType":"workspace","subjectId":%q,"role":"commenter"}]}`, user, team.ID, ws)
	onlyUser := `{"permissions":[` + user + `]}`
	grant := "/issue_permission_user_" + member.ID
	for _, family := range []string{"issue-records", "issues"} {
		t.Run(family, func(t *testing.T) {
			path := "/api/" + family + "/" + target.ID + "/permissions"
			steps := []permissionWriteStep{
				{"share", "PUT", "", mixed, creator, 200, "issue.permissions_updated", nil},
				{"unchanged", "PUT", "", mixed, creator, 200, "", nil},
				{"deny-replace", "PUT", "", onlyUser, reader, 403, "", nil},
				{"deny-edit", "PATCH", grant, `{"role":"viewer"}`, reader, 403, "", nil},
				{"deny-delete", "DELETE", grant, "", reader, 403, "", nil},
				{"unknown-user", "PUT", "", `{"permissions":[{"subjectType":"user","subjectId":"missing","role":"viewer"}]}`, creator, 400, "", nil},
				{"unknown-team", "PUT", "", `{"permissions":[{"subjectType":"team","subjectId":"missing","role":"viewer"}]}`, creator, 400, "", nil},
				{"other-workspace", "PUT", "", `{"permissions":[{"subjectType":"workspace","subjectId":"missing","role":"viewer"}]}`, creator, 400, "", nil},
				{"duplicate", "PUT", "", `{"permissions":[` + user + "," + user + `]}`, creator, 400, "", nil},
				{"remove", "PUT", "", onlyUser, admin, 200, "issue.permissions_updated", []deletedIssueSubject{{Type: "team", ID: team.ID}, {Type: "workspace", ID: ws}}},
				{"owner-role", "PATCH", grant, `{"role":"owner"}`, creator, 400, "", nil},
				{"edit", "PATCH", grant, `{"role":" viewer "}`, creator, 200, "issue.permission_updated", nil},
				{"repeat", "PATCH", grant, `{"role":"viewer"}`, creator, 200, "", nil},
				{"delete", "DELETE", grant, "", creator, 204, "issue.permission_deleted", []deletedIssueSubject{{Type: "user", ID: member.ID}}},
				{"missing", "DELETE", grant, "", creator, 404, "", nil},
			}
			want := make([]any, len(steps))
			for _, complete := range []bool{true, false} {
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.permission_baseline", "", nil, func(data *domain.Bootstrap) error {
					index := slices.IndexFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == target.ID })
					if index < 0 {
						return errNotFound
					}
					data.Issues[index] = target
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				var previous []domain.IssuePermission
				for i, step := range steps {
					if !t.Run(fmt.Sprintf("%s/complete=%v", step.name, complete), func(t *testing.T) {
						var got any
						previous, got = permissionWriteOutcome(t, f, target, path, reader, step, previous, complete)
						if complete {
							want[i] = got
						} else if !reflect.DeepEqual(got, want[i]) {
							t.Fatalf("permission write differs: %s", policyFirstDifference(want[i], got))
						}
					}) {
						return
					}
				}
			}
		})
	}
}

func permissionWriteOutcome(t *testing.T, f scalePlatformFixture, target domain.Issue, path string, reader func(*http.Request), step permissionWriteStep, previous []domain.IssuePermission, complete bool) ([]domain.IssuePermission, any) {
	t.Helper()
	repo, ws, team := f.repository, f.data.Workspace.URLKey, target.Team
	old := completeIssueWriteReads.Swap(complete)
	defer completeIssueWriteReads.Store(old)
	prior, err := repo.Events(t.Context(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	var hooks []domain.DomainEvent
	var live []domain.RealtimeEvent
	repo.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e) })
	repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { live = append(live, e) })
	var full atomic.Bool
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "SELECT data FROM issue_records WHERE workspace_key=? ORDER BY collection_order") {
			full.Store(true)
		}
	})
	start := time.Now().UTC()
	r := outageRequest{step.method, path + step.suffix, step.body, step.actor}
	w := r.serve(ctx, f.host.Config.Handler)
	repo.SetWebhookSink(nil)
	repo.SetRealtimeSink(nil)
	if w.Code != step.code || full.Load() != complete {
		t.Fatalf("status=%d want=%d full read=%v want=%v: %s", w.Code, step.code, full.Load(), complete, w.Body)
	}
	body := notificationsResponse(t, w, false)
	if obj, ok := body.(map[string]any); ok {
		delete(obj, "requestId")
	}
	after, err := repo.Events(t.Context(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) < len(prior) {
		t.Fatal("lost prior events")
	}
	events := after[len(prior):]
	count := 0
	if step.event != "" {
		count = 1
	}
	if len(events) != count || len(hooks) != count || len(live) != count {
		t.Fatalf("events=%d hooks=%d realtime=%d want=%d", len(events), len(hooks), len(live), count)
	}
	if count > 0 {
		event := events[0]
		access, ok := recordedIssueAccess(event.Payload)
		expected := []deletedIssueAccess{}
		if len(step.removed) != 0 {
			expected = []deletedIssueAccess{{ID: target.ID, TeamID: team.ID, Grants: step.removed}}
		}
		if event.Type != step.event || event.ID != hooks[0].ID || event.ID != live[0].ID || !ok || !reflect.DeepEqual(access, expected) {
			t.Fatal("unexpected event or removed grant audience")
		}
	}
	audit, err := repo.ListAuditEntries(t.Context(), f.data.Workspace.ID, store.AuditQuery{Since: start})
	if err != nil {
		t.Fatal(err)
	}
	for i := range audit {
		audit[i].ID, audit[i].Seq, audit[i].Hash = "", 0, ""
	}
	data, ok := repo.BootstrapFor(ws)
	if !ok {
		t.Fatal("workspace missing")
	}
	grants := findIssue(t, data.Issues, target.ID).Permissions
	if step.event == "" && !slices.Equal(grants, previous) {
		t.Fatal("unchanged grants or dates moved")
	}
	for _, g := range grants {
		if g.CreatedAt.IsZero() || g.UpdatedAt.IsZero() {
			t.Fatal("missing grant dates")
		}
		for _, p := range previous {
			if g.ID == p.ID && (!g.CreatedAt.Equal(p.CreatedAt) || g.Role == p.Role && !g.UpdatedAt.Equal(p.UpdatedAt) || g.Role != p.Role && g.UpdatedAt.Before(start)) {
				t.Fatal("unexpected grant date change")
			}
		}
	}
	if w.Code == 200 {
		var response any = grants
		if step.method == "PATCH" {
			if len(grants) != 1 {
				t.Fatal("expected the edited user grant")
			}
			response = grants[0]
		}
		if !reflect.DeepEqual(body, notificationsJSON(t, response)) {
			t.Fatal("response differs from saved permissions")
		}
	}

	search := outageResponse[struct {
		IDs []string `json:"ids"`
	}](t, f.host.Config.Handler, outageRequest{"GET", "/api/issue-records/search-ids?q=Permissionneedle", "", reader}, 200)
	if slices.Contains(search.IDs, target.ID) != (len(grants) > 0) {
		t.Fatal("search visibility differs from the grant")
	}
	return grants, normalizePolicyJSON(t, []any{w.Code, body, grants, audit, notificationsEvents(t, append(hooks, events...), live), search, data.Notifications, data.NotificationDeliveries}, false)
}
