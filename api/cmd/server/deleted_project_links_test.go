package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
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
			t.Errorf("%s: got projects %v and issues %v, read %v and %v", when, answer.ProjectIDs, answer.IssueIDs, read.ProjectIDs, read.IssueIDs)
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
	check("restore", f.admin, authRequest[domain.Release](t, f.admin, http.MethodPost, f.restoreURL(t, release.ID), nil, f.key, http.StatusOK))
	authRequest[domain.Project](t, f.admin, http.MethodPost, f.restoreURL(t, gone), nil, f.key, http.StatusOK)
	restored := authRequest[domain.Release](t, f.admin, http.MethodGet, url, nil, f.key, http.StatusOK)
	if !slices.Equal(restored.ProjectIDs, release.ProjectIDs) || !slices.Equal(restored.IssueIDs, release.IssueIDs) {
		t.Error("expected original links after both restores")
	}
}
