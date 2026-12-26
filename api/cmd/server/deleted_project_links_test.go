package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (f initiativeLinkFixture) release(t *testing.T, projects, issues []string) domain.Release {
	t.Helper()
	pipeline := authRequest[domain.ReleasePipeline](t, f.admin, http.MethodPost, f.host.URL+"/api/release-pipelines",
		map[string]any{"name": "Deploy", "teamIds": []string{f.public}}, f.key, http.StatusCreated)
	return authRequest[domain.Release](t, f.admin, http.MethodPost, f.host.URL+"/api/releases", map[string]any{
		"name": "Launch", "pipelineId": pipeline.ID, "projectIds": projects, "issueIds": issues,
	}, f.key, http.StatusCreated)
}

func (f initiativeLinkFixture) storedLinks(t *testing.T) domain.Bootstrap {
	t.Helper()
	data, ok, err := f.peers.stores[0].WorkspaceMetadataFieldsContext(workspaceFixtureContext(t.Context()), f.key, "initiatives", "projects", "releases")
	if !ok || err != nil {
		t.Fatalf("reading stored links: found=%t err=%v", ok, err)
	}
	return data
}

func (f initiativeLinkFixture) restoreURL(t *testing.T, id string) string {
	t.Helper()
	for _, entry := range f.bootstrap(t).Trash {
		if entry.ResourceID == id {
			return f.host.URL + "/api/trash/" + entry.ID + "/restore"
		}
	}
	t.Fatalf("missing trash entry for %s", id)
	return ""
}

func TestReleaseEditKeepsUnseenProjects(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	editor, _ := f.join(t, "Editor", "member", f.public)
	seen, gone := f.project(t, "Public", f.public), f.project(t, "Deleted", f.public)
	private, other := f.project(t, "Private", f.private), f.project(t, "Other", f.private)
	release := f.release(t, []string{seen, gone}, nil)
	path := "/api/releases/" + release.ID
	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/projects/"+gone, nil, f.key, http.StatusNoContent)
	read := authRequest[domain.Release](t, editor, http.MethodGet, f.host.URL+path, nil, f.key, http.StatusOK)
	if !slices.Equal(read.ProjectIDs, []string{seen}) {
		t.Fatalf("editor saw %v", read.ProjectIDs)
	}

	// The other server adds a private project after admission, before the edit.
	hook := &changesBeforeWrite{Redis: f.peers.servers[0].coordinator, writes: 1, change: func() error {
		status, _ := f.request(t, f.admin, "", http.MethodPatch, f.peers.second.URL+path, `{"projectIds":["`+seen+`","`+private+`"]}`)
		if status != http.StatusOK {
			return fmt.Errorf("peer edit returned %d", status)
		}
		return nil
	}}
	f.peers.stores[0].SetWorkspaceCoordinator(hook)
	check := func(want ...string) {
		t.Helper()
		rows := f.storedLinks(t).Releases
		i := slices.IndexFunc(rows, func(item domain.Release) bool { return item.ID == release.ID })
		if i < 0 {
			t.Fatalf("missing release %s", release.ID)
		}
		if !slices.Equal(rows[i].ProjectIDs, want) {
			t.Fatalf("stored projects %v, want %v", rows[i].ProjectIDs, want)
		}
	}
	for range 2 {
		answer := authRequest[domain.Release](t, editor, http.MethodPatch, f.host.URL+path, map[string]any{"name": "Renamed", "projectIds": read.ProjectIDs}, f.key, http.StatusOK)
		if !slices.Equal(answer.ProjectIDs, read.ProjectIDs) {
			t.Errorf("edit answered %v, want %v", answer.ProjectIDs, read.ProjectIDs)
		}
		if hook.err != nil || hook.writes != 0 {
			t.Fatalf("peer edit: %v, remaining %d", hook.err, hook.writes)
		}
		check(seen, gone, private)
	}
	authRequest[any](t, editor, http.MethodPatch, f.host.URL+path, map[string]any{"projectIds": []string{other}}, f.key, http.StatusForbidden)
	key := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})
	for range 2 {
		status, body := f.request(t, http.DefaultClient, key, http.MethodPatch, f.host.URL+path, `{"projectIds":[]}`)
		var answer domain.Release
		if status != http.StatusOK || json.Unmarshal([]byte(body), &answer) != nil || answer.ID != release.ID || len(answer.ProjectIDs) != 0 {
			t.Fatalf("clear returned %d, projects %v", status, answer.ProjectIDs)
		}
		check(gone, private)
	}
	authRequest[domain.Project](t, f.admin, http.MethodPost, f.restoreURL(t, gone), nil, f.key, http.StatusOK)
	after := authRequest[domain.Release](t, editor, http.MethodGet, f.host.URL+path, nil, f.key, http.StatusOK)
	if !slices.Equal(after.ProjectIDs, []string{gone}) {
		t.Errorf("after restore got %v, want [%s]", after.ProjectIDs, gone)
	}
}

func TestInitiativeEditKeepsDeletedProject(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seen, gone := f.project(t, "Public", f.public), f.project(t, "Deleted", f.public)
	private := f.project(t, "Private", f.private)
	id := f.initiative(t, map[string]any{"name": "Shared", "leadTeamId": f.public, "projectIds": []string{gone, seen, private}})
	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/projects/"+gone, nil, f.key, http.StatusNoContent)
	editor, _ := f.join(t, "Editor", "member", f.public)
	for range 2 {
		answer := authRequest[domain.Initiative](t, editor, http.MethodPatch, f.host.URL+"/api/initiatives/"+id, map[string]any{"projectIds": []string{}}, f.key, http.StatusOK)
		data := f.storedLinks(t)
		stored, err := initiativeByID(&data, id)
		if err != nil || !slices.Equal(stored.ProjectIDs, []string{gone, private}) || len(answer.ProjectIDs) != 0 {
			t.Fatalf("expected only deleted and private links in storage, got %v in the answer", answer.ProjectIDs)
		}
		checkInitiativeLink(t, "visible", data, seen, id, false)
		checkInitiativeLink(t, "private", data, private, id, true)
	}
}

func TestReleaseArrayCountsSelectedTeamIssues(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	first, second := f.issueOf(t, f.public), f.issueOf(t, f.public)
	launch := f.release(t, nil, []string{f.issueOf(t, f.private), first})
	follow := authRequest[domain.Release](t, f.admin, http.MethodPost, f.host.URL+"/api/releases", map[string]any{
		"name": "Follow-up", "pipelineId": launch.PipelineID, "issueIds": []string{second, f.issueOf(t, f.private)},
	}, f.key, http.StatusCreated)
	want := map[string]string{launch.ID: first, follow.ID: second}
	key := scaleKey(t, f.scalePlatformFixture, []string{"read"}, []string{f.public})
	status, raw := f.request(t, http.DefaultClient, key, http.MethodGet, f.host.URL+"/api/releases?pipelineId="+launch.PipelineID, "")
	var rows []domain.Release
	if status != http.StatusOK || json.Unmarshal([]byte(raw), &rows) != nil || len(rows) != len(want) {
		t.Fatalf("release list status %d, got %d releases", status, len(rows))
	}
	for _, row := range rows {
		if issue, ok := want[row.ID]; !ok || !slices.Equal(row.IssueIDs, []string{issue}) || row.IssueCount != 1 {
			t.Errorf("release %s: issues %v, count %d, want [%s] and 1", row.ID, row.IssueIDs, row.IssueCount, issue)
		}
		delete(want, row.ID)
	}
}

func TestReleaseWriteAnswersMatchRead(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	editor, _ := f.join(t, "Editor", "member", f.public)
	seen, gone := f.project(t, "Public", f.public), f.project(t, "Deleted", f.public)
	private := f.project(t, "Private", f.private)
	publicIssue := f.issueOf(t, f.public)
	release := f.release(t, []string{gone, private, seen}, []string{f.issueOf(t, f.private), publicIssue})
	url := f.host.URL + "/api/releases/" + release.ID
	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/projects/"+gone, nil, f.key, http.StatusNoContent)
	check := func(when string, client *http.Client, answer domain.Release) {
		t.Helper()
		read := authRequest[domain.Release](t, client, http.MethodGet, url, nil, f.key, http.StatusOK)
		if client == editor && (!slices.Equal(read.ProjectIDs, []string{seen}) || !slices.Equal(read.IssueIDs, []string{publicIssue})) {
			t.Fatalf("%s: unexpected editor view %v, %v", when, read.ProjectIDs, read.IssueIDs)
		}
		if answer.ID != release.ID || !slices.Equal(answer.ProjectIDs, read.ProjectIDs) || !slices.Equal(answer.IssueIDs, read.IssueIDs) {
			t.Errorf("%s: got projects %v and issues %v, read projects %v and issues %v", when, answer.ProjectIDs, answer.IssueIDs, read.ProjectIDs, read.IssueIDs)
		}
	}
	key := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})
	for _, method := range []string{http.MethodGet, http.MethodPatch} {
		body := ""
		if method == http.MethodPatch {
			body = `{"name":"Scoped"}`
		}
		status, raw := f.request(t, http.DefaultClient, key, method, url, body)
		var row domain.Release
		if status != http.StatusOK || json.Unmarshal([]byte(raw), &row) != nil || !slices.Equal(row.IssueIDs, []string{publicIssue}) {
			t.Errorf("limited key %s status %d issues %v", method, status, row.IssueIDs)
		}
	}
	for _, when := range []string{"edit", "unchanged edit"} {
		check(when, editor, authRequest[domain.Release](t, editor, http.MethodPatch, url, map[string]string{"name": "Edited"}, f.key, http.StatusOK))
	}
	rows := authRequest[[]domain.Release](t, editor, http.MethodPost, f.host.URL+"/api/releases/reorder",
		map[string]any{"pipelineId": release.PipelineID, "ids": []string{release.ID}}, f.key, http.StatusOK)
	if len(rows) != 1 {
		t.Fatalf("reorder returned %d releases", len(rows))
	}
	check("reorder", editor, rows[0])
	authRequest[any](t, f.admin, http.MethodDelete, url, nil, f.key, http.StatusNoContent)
	outside, _ := f.join(t, "Outside", "admin", f.public)
	check("restore", outside, authRequest[domain.Release](t, outside, http.MethodPost, f.restoreURL(t, release.ID), nil, f.key, http.StatusOK))
	authRequest[domain.Project](t, f.admin, http.MethodPost, f.restoreURL(t, gone), nil, f.key, http.StatusOK)
	restored := authRequest[domain.Release](t, f.admin, http.MethodGet, url, nil, f.key, http.StatusOK)
	if !slices.Equal(restored.ProjectIDs, release.ProjectIDs) || !slices.Equal(restored.IssueIDs, release.IssueIDs) {
		t.Error("expected original links after both restores")
	}
}

func TestReleaseProjectVisibilityMatchesRead(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	admin, _ := f.join(t, "Outside", "admin", f.public)
	guest, _ := f.join(t, "Guest", "guest", f.public)
	archived := f.newTeam(t, map[string]any{})
	public, private := f.project(t, "Public", f.public), f.project(t, "Private", f.private)
	other := f.project(t, "Other", f.newTeam(t, map[string]any{}))
	retired, teamless := f.project(t, "Archived", archived), f.project(t, "Teamless", f.public)
	release := f.release(t, []string{public, private, other, retired, teamless}, nil)
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.teamless_project", teamless, nil, func(data *domain.Bootstrap) error {
		project, err := fullProjectByID(data, teamless)
		if err != nil {
			return err
		}
		project.TeamIDs = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/workspaces/"+f.key+"/teams/"+archived, nil, "", http.StatusNoContent)
	key := scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})
	for _, tc := range []struct {
		name   string
		client *http.Client
		token  string
		want   []string
	}{
		{"member of archived team", f.admin, "", []string{public, private, other, teamless}},
		{"admin outside private team", admin, "", []string{public, other, teamless}},
		{"guest", guest, "", []string{public, teamless}},
		{"selected team key", http.DefaultClient, key, []string{public}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodPatch} {
				body := ""
				if method == http.MethodPatch {
					body = `{"name":"` + tc.name + `"}`
				}
				status, raw := f.request(t, tc.client, tc.token, method, f.host.URL+"/api/releases/"+release.ID, body)
				var row domain.Release
				if status != http.StatusOK || json.Unmarshal([]byte(raw), &row) != nil || row.ID != release.ID || !slices.Equal(row.ProjectIDs, tc.want) {
					t.Errorf("%s status %d projects %v, want %v", method, status, row.ProjectIDs, tc.want)
				}
			}
		})
	}
	if !slices.ContainsFunc(f.storedLinks(t).Releases, func(row domain.Release) bool {
		return row.ID == release.ID && slices.Equal(row.ProjectIDs, release.ProjectIDs)
	}) {
		t.Error("expected all original project links in storage")
	}
}

func TestReleaseReorderVisibilityQueries(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	editor, _ := f.join(t, "Editor", "member", f.public)
	public, private := f.issueOf(t, f.public), f.issueOf(t, f.private)
	release := f.release(t, nil, []string{private, public})
	body := `{"pipelineId":"` + release.PipelineID + `","ids":["` + release.ID + `"]}`
	for _, tc := range []struct {
		client  *http.Client
		queries int64
		want    []string
	}{
		{f.admin, 0, []string{private, public}},
		{editor, 1, []string{public}},
	} {
		var queries atomic.Int64
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if strings.Contains(query, "SELECT i.id FROM issue_records i") {
				queries.Add(1)
			}
		})
		w := f.serve(ctx, tc.client, "", http.MethodPost, "/api/releases/reorder", body)
		var rows []domain.Release
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != 1 || !slices.Equal(rows[0].IssueIDs, tc.want) {
			t.Fatalf("reorder status %d, want links %v", w.Code, tc.want)
		}
		if queries.Load() != tc.queries {
			t.Errorf("visibility queries %d, want %d", queries.Load(), tc.queries)
		}
	}
}

func TestReleaseRepliesUseWriteSnapshot(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	public, private := f.project(t, "Public", f.public), f.project(t, "Private", f.private)
	release := f.release(t, []string{public, private}, []string{f.issueOf(t, f.public)})
	path := "/api/releases/" + release.ID
	check := func(event, method, path, body string) {
		t.Helper()
		var written, reread atomic.Bool
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
			if strings.Contains(query, "INSERT INTO domain_events(") && len(args) > 1 && args[1] == event {
				written.Store(true)
			}
			if written.Load() && strings.Contains(query, "FROM team_memberships m WHERE") {
				reread.Store(true)
			}
		})
		w := f.serve(ctx, f.admin, "", method, path, body)
		if w.Code != http.StatusOK || !written.Load() || reread.Load() {
			t.Errorf("%s status %d, event written %t, memberships reread %t", event, w.Code, written.Load(), reread.Load())
		}
	}
	// A stage-only application receives the release with its team's project.
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
	ctx = context.WithValue(ctx, authUserContextKey{}, f.data.Viewer)
	ctx = context.WithValue(ctx, apiKeyContextKey{}, domain.APIKey{
		Actor: "app", Scopes: []string{"releaseStage:update"}, TeamRestriction: "selected", TeamIDs: []string{f.public},
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodPatch, path, strings.NewReader(`{"stageFrozen":false}`))
	r.SetPathValue("id", release.ID)
	r.Header.Set("X-Workspace-Key", f.key)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.peers.servers[0].updateRelease(w, r)
	var answer domain.Release
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer.ID != release.ID ||
		!slices.Equal(answer.ProjectIDs, []string{public}) || !slices.Equal(answer.IssueIDs, release.IssueIDs) {
		t.Errorf("stage-only update status %d, release %q, projects %v, issues %v", w.Code, answer.ID, answer.ProjectIDs, answer.IssueIDs)
	}
	check("release.updated", http.MethodPatch, path, `{"name":"Edited"}`)
	check("release.reordered", http.MethodPost, "/api/releases/reorder", `{"pipelineId":"`+release.PipelineID+`","ids":["`+release.ID+`"]}`)
	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+path, nil, f.key, http.StatusNoContent)
	check("trash.restored", http.MethodPost, strings.TrimPrefix(f.restoreURL(t, release.ID), f.host.URL), "")
}

func TestInitiativeEditClearsLastLiveProject(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	live, gone := f.project(t, "Live", f.public), f.project(t, "Deleted", f.public)
	id := f.initiative(t, map[string]any{"name": "Launch", "projectIds": []string{live, gone, live}})
	read := func(want ...string) {
		t.Helper()
		data := f.bootstrap(t)
		got, err := initiativeByID(&data, id)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.ProjectIDs, want) {
			t.Errorf("read projects %v, want %v", got.ProjectIDs, want)
		}
	}
	read(live, gone)
	f.patch(t, "/api/initiatives/"+id, map[string]any{"projectIds": []string{gone, live, gone}})
	read(gone, live)
	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/projects/"+gone, nil, f.key, http.StatusNoContent)
	f.patch(t, "/api/initiatives/"+id, map[string]any{"projectIds": []string{}})
	read()
	data := f.storedLinks(t)
	item, err := initiativeByID(&data, id)
	if err != nil || len(item.ProjectIDs) != 0 {
		t.Fatal("expected a workspace initiative without project links")
	}
}

func TestReleaseEditKeepsUnseenIssues(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	editor, user := f.join(t, "Editor", "member", f.public)
	first, second := f.issueOf(t, f.private), f.issueOf(t, f.private)
	visible, shared := f.issueOf(t, f.public), f.issueOf(t, f.private)
	authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/issues/"+shared+"/permissions", map[string]any{
		"permissions": []map[string]string{{"subjectType": "user", "subjectId": user.ID, "role": "viewer"}},
	}, f.key, http.StatusOK)
	release := f.release(t, nil, []string{first, visible, second, shared})
	url := f.host.URL + "/api/releases/" + release.ID
	read := authRequest[domain.Release](t, editor, http.MethodGet, url, nil, f.key, http.StatusOK)
	if !slices.Equal(read.IssueIDs, []string{visible, shared}) {
		t.Fatalf("read issues %v", read.IssueIDs)
	}
	for _, sent := range [][]string{{visible, visible}, {visible}, {}, {}} {
		got := authRequest[domain.Release](t, editor, http.MethodPatch, url, map[string]any{"issueIds": sent}, f.key, http.StatusOK)
		want, stored := []string{}, []string{first, second}
		if len(sent) != 0 {
			want, stored = []string{visible}, []string{first, visible, second}
		}
		owner := authRequest[domain.Release](t, f.admin, http.MethodGet, url, nil, f.key, http.StatusOK)
		if !slices.Equal(got.IssueIDs, want) || !slices.Equal(owner.IssueIDs, stored) || got.IssueCount != len(want) {
			t.Fatalf("sent %v, reply %v count %d, owner %v", sent, got.IssueIDs, got.IssueCount, owner.IssueIDs)
		}
	}
}

func TestReleaseDelegatedReply(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, member := f.join(t, "Member", "member", f.public)
	other := f.newTeam(t, map[string]any{})
	public := f.project(t, "Public", f.public)
	issue := f.issueOf(t, f.public)
	release := f.release(t, []string{public, f.project(t, "Application", f.private), f.project(t, "Member", other)},
		[]string{issue, f.issueOf(t, f.private), f.issueOf(t, other)})
	_, key := f.applicationIn(t, []string{f.public, f.private}, "read", "write", "release:read", "releaseStage:update")
	ctx, finish := beginMetadataOutputReads(t.Context())
	defer finish()
	app, err := f.repository.UserByID(ctx, key.SubjectUserID)
	if err != nil {
		t.Fatal(err)
	}
	actor := mcpActor{WorkspaceKey: f.key, User: app, APIKey: key, AuthorizationUserID: member.ID}
	result, err := f.peers.servers[0].callFlowTool(mcpRouteContext(t.Context(), actor), actor, "save_release", map[string]any{"id": release.ID, "stage": "In Progress"})
	if err != nil {
		t.Fatal(err)
	}
	var row domain.Release
	if err := jsonClone(result, &row); err != nil || row.ID != release.ID || !slices.Equal(row.ProjectIDs, []string{public}) || !slices.Equal(row.IssueIDs, []string{issue}) {
		t.Fatalf("delegated reply projects %v, issues %v, err %v", row.ProjectIDs, row.IssueIDs, err)
	}
}

func TestReleaseLinksWithoutSignIn(t *testing.T) {
	repo, _, _ := newMCPToolTestContext(t)
	handler := newHandler(&server{store: repo, uploadPath: t.TempDir(), authDisabled: true})
	team := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK).Teams[0].ID
	project := requestJSON[domain.Project](t, handler, http.MethodPost, "/api/projects", map[string]any{"name": "Deleted", "teamIds": []string{team}}, http.StatusCreated)
	release := requestJSON[domain.Release](t, handler, http.MethodPost, "/api/releases", map[string]any{"name": "Launch", "projectIds": []string{project.ID}}, http.StatusCreated)
	requestJSON[any](t, handler, http.MethodDelete, "/api/projects/"+project.ID, nil, http.StatusNoContent)
	path := "/api/releases/" + release.ID
	read := requestJSON[domain.Release](t, handler, http.MethodGet, path, nil, http.StatusOK)
	reply := requestJSON[domain.Release](t, handler, http.MethodPatch, path, map[string]string{"name": "Changed"}, http.StatusOK)
	if !slices.Equal(reply.ProjectIDs, read.ProjectIDs) || !slices.Equal(read.ProjectIDs, release.ProjectIDs) {
		t.Fatalf("read projects %v, edited %v", read.ProjectIDs, reply.ProjectIDs)
	}
}

func TestReleaseLinksOnIssueAndTimestampEdits(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	editor, user := f.join(t, "Editor", "member", f.public)
	public, private := f.project(t, "Public", f.public), f.project(t, "Private", f.private)
	issue, hidden := f.issueOf(t, f.public), f.issueOf(t, f.private)
	release := f.release(t, []string{public, private}, []string{hidden})
	url := f.host.URL + "/api/releases/" + release.ID
	check := func(when string, row domain.Release) {
		t.Helper()
		got := authRequest[domain.Release](t, editor, http.MethodGet, url, nil, f.key, http.StatusOK)
		if row.ID != release.ID || !slices.Equal(row.IssueIDs, got.IssueIDs) || !slices.Equal(row.ProjectIDs, got.ProjectIDs) ||
			!slices.Equal(got.IssueIDs, []string{issue}) || !slices.Equal(got.ProjectIDs, []string{public}) {
			t.Errorf("%s projects %v, issues %v, read %v and %v", when, row.ProjectIDs, row.IssueIDs, got.ProjectIDs, got.IssueIDs)
		}
	}
	for _, route := range []string{"issue-records", "issues"} {
		rows := authRequest[[]domain.Release](t, editor, http.MethodPut, f.host.URL+"/api/"+route+"/"+issue+"/releases", map[string]any{"releaseIds": []string{release.ID}}, f.key, http.StatusOK)
		if len(rows) != 1 {
			t.Fatalf("%s returned %d releases", route, len(rows))
		}
		check(route, rows[0])
	}
	actor := mcpActor{WorkspaceKey: f.key, User: user, APIKey: domain.APIKey{Actor: "user", Scopes: []string{"read", "write"}}}
	result, err := f.peers.servers[0].callFlowTool(mcpRouteContext(t.Context(), actor), actor, "save_release", map[string]any{"id": release.ID, "startDate": "2026-12-01"})
	if err != nil {
		t.Fatal(err)
	}
	var row domain.Release
	if err := jsonClone(result, &row); err != nil || row.StartDate == nil || *row.StartDate != "2026-12-01" {
		t.Fatalf("expected the saved start date, err %v", err)
	}
	check("timestamp", row)
	owner := authRequest[domain.Release](t, f.admin, http.MethodGet, url, nil, f.key, http.StatusOK)
	if !slices.Equal(owner.ProjectIDs, release.ProjectIDs) || !slices.Equal(owner.IssueIDs, []string{hidden, issue}) {
		t.Error("expected both projects and both issues in storage")
	}
}

func TestProjectEditClearsLastLiveLink(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	first, last := f.project(t, "First", f.public), f.project(t, "Last", f.public)
	gone := f.project(t, "Deleted", f.public)
	id := f.initiative(t, map[string]any{"name": "Launch", "projectIds": []string{first, gone, last}})
	authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/projects/"+gone, nil, f.key, http.StatusNoContent)
	f.patch(t, "/api/initiatives/"+id, map[string]any{"projectIds": []string{first, last}})
	check := func(data domain.Bootstrap, want ...string) {
		t.Helper()
		item, err := initiativeByID(&data, id)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(item.ProjectIDs, want) {
			t.Fatalf("initiative projects %v, want %v", item.ProjectIDs, want)
		}
	}
	check(f.storedLinks(t), first, gone, last)
	f.patch(t, "/api/projects/"+first, map[string]any{"initiatives": []string{}})
	check(f.storedLinks(t), gone, last)
	f.patch(t, "/api/projects/"+last, map[string]any{"initiatives": []string{}})
	check(f.storedLinks(t))
	check(f.bootstrap(t))
}

func TestInitiativeProjectTrashLookupGuard(t *testing.T) {
	entry := func(id string, links ...string) domain.TrashEntry {
		payload, err := json.Marshal(deletedProjectPayload{Project: domain.Project{ID: id, Initiatives: links}})
		if err != nil {
			t.Fatal(err)
		}
		return domain.TrashEntry{ResourceType: "project", ResourceID: id, Payload: payload}
	}
	data := domain.Bootstrap{
		Projects: []domain.Project{{ID: "live"}},
		Trash:    []domain.TrashEntry{entry("b", "launch"), entry("removed"), entry("a", "launch"), entry("removed", "launch")},
	}
	stored := []string{"a", "b", "live", "removed", "missing"}
	got := initiativeProjectLinks(&data, "launch", stored, []string{"live"}, func(string) bool { return true })
	if !slices.Equal(got, stored[:3]) {
		t.Fatalf("expected the newest reciprocal links in stored order, got %v", got)
	}
	pkg := parseBootstrapLeavesPackage(t)
	for _, name := range []string{"projectRecordScope", "initiativeProjectLinks"} {
		fn := pkg.function(t, name)
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			loop, ok := node.(*ast.RangeStmt)
			if !ok {
				return true
			}
			if collection, ok := loop.X.(*ast.SelectorExpr); ok && collection.Sel.Name == "Trash" {
				t.Errorf("%s walks trash inside link selection at %s", name, pkg.fset.Position(loop.Pos()))
			}
			return true
		})
	}
}
