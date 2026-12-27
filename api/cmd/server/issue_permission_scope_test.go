package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"reflect"
	"runtime"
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

// Reuse the owner's session to invite people who only appear as subjects.
func permissionSubject(t *testing.T, f scalePlatformFixture, role, teamID string) domain.User {
	t.Helper()
	user := f.resources.registerUser(t, role, idgen.New("subject-")+"@example.test", scalePassword)
	invites := authRequest[[]domain.Invitation](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.data.Workspace.URLKey+"/invitations",
		map[string]any{"emails": []string{user.Email}, "role": role, "teamIds": []string{teamID}}, "", http.StatusCreated)
	if len(invites) != 1 {
		t.Fatalf("got %d invitations for one subject", len(invites))
	}
	if _, err := f.repository.AcceptInvitation(t.Context(), invites[0].Token, user.ID); err != nil {
		t.Fatal(err)
	}
	return user
}

func TestIssuePermissionWriteDifferential(t *testing.T) {
	t.Run("authority", permissionWriteAuthority)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	index := permissionIndexReader(t, config)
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
	guest := permissionSubject(t, f, "guest", team.ID)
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
			if !development {
				if len(read.Data.Issues) != 1 || read.CoversPermissionWrite(target.ID, false) {
					t.Fatal("guest with a visible target needs the full projection")
				}
				return
			}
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
						previous, got = permissionWriteOutcome(t, f, target, path, step, previous, permissionWriteRun{index: index, complete: complete, reader: reader})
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

func permissionIndexReader(t *testing.T, config store.DatabaseConfig) *scaleTriageWriterFixture {
	t.Helper()
	return &scaleTriageWriterFixture{reader: &scaleDatabase{config: config, reader: openOutageVerificationDB(t, config)}}
}

type permissionWriteRun struct {
	complete, fallback, denied, trash bool
	reader                            func(*http.Request)
	revoke                            func() error
	index                             *scaleTriageWriterFixture
}

func permissionWriteOutcome(t *testing.T, f scalePlatformFixture, target domain.Issue, path string, step permissionWriteStep, previous []domain.IssuePermission, run permissionWriteRun) ([]domain.IssuePermission, any) {
	t.Helper()
	repo, ws, team := f.repository, f.data.Workspace.URLKey, target.Team
	old := completeIssueWriteReads.Swap(run.complete)
	defer completeIssueWriteReads.Store(old)
	prior, err := repo.Events(t.Context(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	var hooks []domain.DomainEvent
	var live []domain.RealtimeEvent
	repo.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e) })
	repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { live = append(live, e) })
	var full, header, subjects, revoked atomic.Bool
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "SELECT data FROM issue_records WHERE workspace_key=? ORDER BY collection_order") {
			full.Store(true)
		}
		if strings.Contains(q, " AS ordinal,CASE WHEN ") && strings.Contains(q, "END AS data FROM issue_records WHERE workspace_key=? AND id=?") {
			header.Store(true)
		}
		if strings.HasPrefix(q, "SELECT u.id FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id WHERE m.workspace_id=? AND m.user_id IN (") {
			subjects.Store(true)
		}
		if run.revoke != nil && strings.HasPrefix(q, "SELECT role,status FROM workspace_memberships") && permissionWriterRoleCheck() && revoked.CompareAndSwap(false, true) {
			if err := run.revoke(); err != nil {
				t.Fatal(err)
			}
		}
	})
	start := time.Now().UTC()
	r := outageRequest{step.method, path + step.suffix, step.body, step.actor}
	w := r.serve(ctx, f.host.Config.Handler)
	repo.SetWebhookSink(nil)
	repo.SetRealtimeSink(nil)
	wantFull := !run.denied && (run.complete || run.fallback)
	if w.Code != step.code || full.Load() != wantFull || header.Load() == run.denied || revoked.Load() != (run.revoke != nil) {
		t.Fatalf("status=%d want=%d full=%v want=%v target header=%v want=%v revoked=%v: %s", w.Code, step.code, full.Load(), wantFull, header.Load(), !run.denied, revoked.Load(), w.Body)
	}
	if !wantFull && step.method == "PUT" && step.code != 403 && strings.Contains(step.body, `"subjectType":"user"`) && !subjects.Load() {
		t.Fatal("missing named permission subject read")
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
	var row any
	var grants []domain.IssuePermission
	if run.trash {
		index := slices.IndexFunc(data.Trash, func(entry domain.TrashEntry) bool { return entry.ResourceID == target.ID })
		if index < 0 || slices.ContainsFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == target.ID }) {
			t.Fatal("expected issue only in Trash")
		}
		row = data.Trash[index]
	} else {
		issue := findIssue(t, data.Issues, target.ID)
		row, grants = issue, issue.Permissions
	}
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

	var search any
	if run.reader != nil {
		result := outageResponse[struct {
			IDs []string `json:"ids"`
		}](t, f.host.Config.Handler, outageRequest{"GET", "/api/issue-records/search-ids?q=Permissionneedle", "", run.reader}, 200)
		if slices.Contains(result.IDs, target.ID) != (len(grants) > 0) {
			t.Fatal("search visibility differs from the grant")
		}
		search = result
	}
	index := run.index.rows(t, `SELECT issue_id,subject_type,subject_id,role FROM issue_permission_records WHERE workspace_key=? ORDER BY issue_id,subject_type,subject_id`, ws)
	return grants, normalizePolicyJSON(t, []any{w.Code, body, row, index, audit, notificationsEvents(t, append(hooks, events...), live), search, data.Notifications, data.NotificationDeliveries}, false)
}

// WorkspaceRole also runs during admission and the complete lookup. Select
// the check under the writer's mutex, after both ownership decisions.
func permissionWriterRoleCheck() bool {
	var pcs [64]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, "(*SQLiteStore).mutateIssueScope.") {
			return true
		}
		if !more {
			return false
		}
	}
}

func TestIssuePermissionWriteAccessRemovedAfterAdmission(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	workspace := f.data.Workspace
	client, author := resourceAccessScaleJoin(t, f, "Creator", idgen.New("creator-")+"@example.test", "member", f.data.Teams[0].ID)
	actor := outageCookie(workspace.URLKey, sessionTokenOf(t, client, f.host.URL))
	issue := authRequest[domain.Issue](t, client, "POST", f.host.URL+"/api/issue-records",
		map[string]string{"title": "Permission check", "teamId": f.data.Teams[0].ID}, workspace.URLKey, 201)
	path := "/api/issue-records/" + issue.ID + "/permissions"
	body := fmt.Sprintf(`{"permissions":[{"subjectType":"user","subjectId":%q,"role":"viewer"}]}`, f.data.Viewer.ID)
	issue.Permissions = outageResponse[[]domain.IssuePermission](t, f.host.Config.Handler, outageRequest{"PUT", path, body, actor}, 200)
	if len(issue.Permissions) != 1 {
		t.Fatal("expected one grant before the write")
	}
	peer := openScaleServerTestStore(t, config)
	index := permissionIndexReader(t, config)
	revoke := func() error {
		return peer.SuspendMember(t.Context(), workspace.ID, author.ID)
	}
	suffix := "/" + issue.Permissions[0].ID
	for _, family := range []string{"issues", "issue-records"} {
		path := "/api/" + family + "/" + issue.ID + "/permissions"
		for _, step := range []permissionWriteStep{
			{"replace", "PUT", "", `{"permissions":[]}`, actor, 403, "", nil},
			{"edit", "PATCH", suffix, `{"role":"editor"}`, actor, 403, "", nil},
			{"remove", "DELETE", suffix, "", actor, 403, "", nil},
		} {
			t.Run(family+"/"+step.name, func(t *testing.T) {
				var want any
				for _, complete := range []bool{true, false} {
					_, got := permissionWriteOutcome(t, f, issue, path, step, issue.Permissions, permissionWriteRun{index: index, complete: complete, revoke: revoke})
					if err := peer.ResumeMember(t.Context(), workspace.ID, author.ID); err != nil {
						t.Fatal(err)
					}
					if complete {
						want = got
					} else if !reflect.DeepEqual(want, got) {
						t.Fatalf("withdrawn access differs: %s", policyFirstDifference(want, got))
					}
				}
			})
		}
	}
}

func permissionWriteAuthority(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	index := permissionIndexReader(t, config)
	ws, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	newTeam := func(key string) domain.Team {
		return setupCreate[domain.Team](t, f.admin, f.host.URL+"/api/workspaces/"+ws+"/teams",
			map[string]any{"name": "Permissions " + key, "key": key, "private": true}, "")
	}
	team, parent, archived := newTeam("PGT"), newTeam("PGP"), newTeam("PGA")
	join := func(role string, teams ...string) (func(*http.Request), domain.User) {
		client, user := resourceAccessScaleJoin(t, f, role, idgen.New("person-")+"@example.test", role, teams...)
		return outageCookie(ws, sessionTokenOf(t, client, f.host.URL)), user
	}
	owner, direct := join("member", team.ID)
	inherited, ancestor := join("member", parent.ID, team.ID)
	admin, _ := join("admin", team.ID)
	member, subject := join("member", team.ID)
	guest, visitor := join("guest", team.ID)
	outside := permissionSubject(t, f, "member", f.data.Teams[0].ID)
	suspended := permissionSubject(t, f, "member", team.ID)
	departed := permissionSubject(t, f, "member", team.ID)
	for teamID, userID := range map[string]string{team.ID: direct.ID, parent.ID: ancestor.ID} {
		if err := repo.SetTeamMembership(t.Context(), workspaceID, teamID, userID, "owner", true); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.SuspendMember(t.Context(), workspaceID, suspended.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveMember(t.Context(), workspaceID, departed.ID); err != nil {
		t.Fatal(err)
	}
	other := f.resources.registerUser(t, "Other", idgen.New("other-")+"@example.test", scalePassword)
	foreign, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), other), "Other", idgen.New("other-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.workspaces = append(f.resources.workspaces, foreign.Workspace.URLKey)
	create := func(title string, team domain.Team) domain.Issue {
		return authRequest[domain.Issue](t, f.admin, "POST", f.host.URL+"/api/issue-records",
			map[string]string{"title": title, "teamId": team.ID}, ws, 201)
	}
	target := create("Grant", team)
	guestIssue := create("Guest", team)
	private := create("Private child", team)
	cross := create("Cross-team child", team)
	root := create("Private ancestor", parent)
	hidden := create("Archived team", archived)
	workspaceOwner := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	trash := create("Trash", team)
	authRequest[any](t, f.admin, "DELETE", f.host.URL+"/api/issue-records/"+trash.ID, nil, ws, 204)
	scopes := []string{"read", "write"}
	all := scaleKey(t, f, scopes, nil)
	selected := scaleKey(t, f, scopes, []string{team.ID})
	excluded := scaleKey(t, f, scopes, []string{f.data.Teams[0].ID})
	empty := idgen.New("selection-")
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.permission_authority", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys = append(data.APIKeys, domain.APIKey{ID: idgen.New("key-"), Name: "Empty selection", SecretHash: secretHash(empty), CreatorID: f.data.Viewer.ID, Scopes: scopes, TeamRestriction: "selected", TeamIDs: []string{}})
		settings := data.TeamSettings[team.ID]
		settings.ParentTeamID = parent.ID
		data.TeamSettings[team.ID] = settings
		now := time.Now().UTC()
		for i := range data.Teams {
			if data.Teams[i].ID == archived.ID {
				data.Teams[i].ArchivedAt = &now
			}
		}
		for i := range data.Issues {
			issue := &data.Issues[i]
			switch issue.ID {
			case guestIssue.ID:
				issue.Creator = visitor
			case private.ID:
				issue.ParentID = &target.ID
			case cross.ID:
				issue.ParentID = &root.ID
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		issue domain.Issue
		actor func(*http.Request)
		user  string
		code  int
		run   permissionWriteRun
	}{
		{"team-owner", target, owner, subject.ID, 200, permissionWriteRun{}},
		{"parent-team-owner", target, inherited, subject.ID, 200, permissionWriteRun{}},
		{"admin", target, admin, subject.ID, 200, permissionWriteRun{}},
		{"member", target, member, subject.ID, 403, permissionWriteRun{}},
		{"guest-member", target, guest, subject.ID, 403, permissionWriteRun{fallback: true}},
		{"guest", guestIssue, guest, subject.ID, 200, permissionWriteRun{fallback: true}},
		{"guest-hidden-subject", guestIssue, guest, outside.ID, 400, permissionWriteRun{fallback: true}},
		{"key-all", target, outageBearer(all), subject.ID, 200, permissionWriteRun{}},
		{"key-selected", target, outageBearer(selected), outside.ID, 200, permissionWriteRun{}},
		{"key-excluded", target, outageBearer(excluded), subject.ID, 403, permissionWriteRun{denied: true}},
		{"key-empty", target, outageBearer(empty), subject.ID, 403, permissionWriteRun{denied: true}},
		{"suspended", target, owner, suspended.ID, 200, permissionWriteRun{}},
		{"departed", target, owner, departed.ID, 400, permissionWriteRun{}},
		{"foreign", target, owner, other.ID, 400, permissionWriteRun{}},
		{"case", target, owner, strings.ToUpper(subject.ID), 400, permissionWriteRun{}},
		{"archived-team", hidden, workspaceOwner, subject.ID, 403, permissionWriteRun{denied: true}},
		{"trash", trash, owner, subject.ID, 403, permissionWriteRun{denied: true, trash: true}},
		{"private-parent", private, owner, subject.ID, 200, permissionWriteRun{}},
		{"cross-team-parent", cross, owner, subject.ID, 200, permissionWriteRun{fallback: true}},
	} {
		for _, family := range []string{"issues", "issue-records"} {
			t.Run(test.name+"/"+family, func(t *testing.T) {
				path := "/api/" + family + "/" + test.issue.ID + "/permissions"
				body := fmt.Sprintf(`{"permissions":[{"subjectType":"user","subjectId":%q,"role":"viewer"}]}`, test.user)
				steps := []permissionWriteStep{{name: "replace", method: "PUT", body: body, actor: test.actor, code: test.code}}
				suffix := "/issue_permission_user_" + test.user
				if test.code == 403 {
					steps = append(steps,
						permissionWriteStep{"edit", "PATCH", suffix, `{"role":"editor"}`, test.actor, 403, "", nil},
						permissionWriteStep{"delete", "DELETE", suffix, "", test.actor, 403, "", nil})
				}
				if test.code == 200 {
					steps[0].event = "issue.permissions_updated"
					steps = append(steps,
						permissionWriteStep{"edit", "PATCH", suffix, `{"role":"editor"}`, test.actor, 200, "issue.permission_updated", nil},
						permissionWriteStep{"delete", "DELETE", suffix, "", test.actor, 204, "issue.permission_deleted", []deletedIssueSubject{{Type: "user", ID: test.user}}})
				}
				want := make([]any, len(steps))
				for _, complete := range []bool{true, false} {
					run := test.run
					run.complete, run.index = complete, index
					var previous []domain.IssuePermission
					for i, step := range steps {
						var got any
						previous, got = permissionWriteOutcome(t, f, test.issue, path, step, previous, run)
						if complete {
							want[i] = got
						} else if !reflect.DeepEqual(want[i], got) {
							t.Fatalf("%s differs: %s", step.name, policyFirstDifference(want[i], got))
						}
					}
				}
			})
		}
	}
}
