package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type projectPagePath int

const (
	projectPageViewer projectPagePath = iota
	projectPageGeneral
	projectPageGuarded
	projectPageInvalidMember
	projectPageInvalidPosition
	projectPageInvalidInstallation
)

type projectPageQueries struct{ viewer, grants, sized, full int }

func (got *projectPageQueries) observe(q string) {
	switch {
	case projectViewerSize(q):
		got.viewer++
	case strings.Contains(q, "projection_work") && strings.Contains(q, "team_default_favorites"):
		got.sized++
	case strings.Contains(q, "ORDER BY lower(u.display_name),u.id"):
		got.full++
	case strings.Contains(q, "FROM team_memberships m") && strings.Contains(q, "scim_team_memberships") && strings.Contains(q, "m.user_id=?"):
		got.grants++
	}
}

type projectPageComparisons struct {
	viewer, fallback, refused int
}

func (c *projectPageComparisons) report(t *testing.T, want projectPageComparisons) {
	t.Helper()
	t.Logf("compared %d project pages: viewer=%d fallback=%d refused=%d", c.viewer+c.fallback+c.refused, c.viewer, c.fallback, c.refused)
	if *c != want {
		t.Errorf("project page comparisons: got %+v, want %+v", *c, want)
	}
}

// Compare the encoded page, including signed fields, cursors and totals.
// A viewer sizing query alone can still lead to the general projection.
func (c *projectPageComparisons) compare(t *testing.T, s *server, request func() *http.Request, path projectPagePath) connection[domain.Project] {
	t.Helper()
	general := projectPageQueries{sized: 1, full: 1}
	if path == projectPageInvalidPosition {
		general.full = 0 // Default positions are scanned before member profiles.
	}
	want := general
	switch path {
	case projectPageViewer:
		want = projectPageQueries{viewer: 1, grants: 1}
	case projectPageInvalidInstallation:
		want = projectPageQueries{viewer: 1} // Installation checks precede team loading.
	case projectPageGuarded, projectPageInvalidMember, projectPageInvalidPosition:
		want.viewer = 1
	}
	read := func(h http.Handler, expected projectPageQueries) *httptest.ResponseRecorder {
		t.Helper()
		r := request()
		var got projectPageQueries
		ctx := store.WithSQLStatementObserver(r.Context(), got.observe)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r.WithContext(ctx))
		if used := s.store.MetadataWorkUsedForTesting(); used != 0 {
			t.Fatalf("retained %d", used)
		}
		if got != expected {
			t.Fatalf("%s status=%d queries=%+v want=%+v", r.URL.RawQuery, w.Code, got, expected)
		}
		return w
	}
	control := read(projectPageControl(s), general)
	w := read(s.authenticate(http.HandlerFunc(s.listProjectsConnection)), want)
	refused := path == projectPageInvalidMember || path == projectPageInvalidPosition || path == projectPageInvalidInstallation
	if w.Code != control.Code || !bytes.Equal(w.Body.Bytes(), control.Body.Bytes()) || (w.Code == http.StatusOK) == refused {
		t.Fatalf("comparison %d: status %d vs %d, lengths %d vs %d, refused=%t", c.viewer+c.fallback+c.refused+1, w.Code, control.Code, w.Body.Len(), control.Body.Len(), refused)
	}
	var page connection[domain.Project]
	if refused {
		c.refused++
		return page
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if path == projectPageViewer {
		c.viewer++
	} else {
		c.fallback++
	}
	return page
}

func TestProjectPageViewerParity(t *testing.T) {
	scaleOptions(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	db, _, _ := candidatePools(repo, config.Driver)
	f := apiKeyScopeFixture(t, repo)
	ws := f.data.Workspace
	ctx := t.Context()
	join := func(role string) (*http.Client, domain.User) {
		return resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", role, "scope-public")
	}
	client, user := join("member")
	guest, _ := join("guest")
	admin, _ := join("admin")
	_, other := join("member")
	if err := repo.SuspendMember(ctx, ws.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	leaves := []domain.Team{{ID: "hr:org:node:a"}, {ID: "external", ExternalSource: "hr:org:dc:b"}, {ID: "by-key", Key: "hr:org:node:c"}, {ID: "retired", RetiredAt: &at}, {ID: "archived", ArchivedAt: &at}}
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "test.project_viewer", "", nil, func(d *domain.Bootstrap) error {
		for _, team := range append(leaves, domain.Team{ID: "boundary"}, domain.Team{ID: "child"}, domain.Team{ID: "private-child"}, domain.Team{ID: "members"}, domain.Team{ID: "owners"}, domain.Team{ID: "cycle-a"}, domain.Team{ID: "cycle-b"}) {
			d.Teams = append(d.Teams, team)
			d.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, Access: "public"}
			d.Projects = append(d.Projects, domain.Project{ID: "project-" + team.ID, Name: team.ID, TeamIDs: []string{team.ID}})
		}
		for id, parent := range map[string]string{"child": "boundary", "private-child": "scope-private", "cycle-a": "cycle-b", "cycle-b": "cycle-a"} {
			d.TeamSettings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: parent, Access: "public"}
		}
		d.TeamSettings["boundary"] = domain.TeamSettings{TeamID: "boundary", Access: "restricted"}
		for _, id := range []string{"members", "owners"} {
			d.TeamSettings[id] = domain.TeamSettings{TeamID: id, MembershipRestriction: id}
		}
		// Joining can already have added this account to the directory.
		d.Users = slices.DeleteFunc(d.Users, func(u domain.User) bool { return u.ID == other.ID })
		d.Users = append(d.Users, domain.User{ID: other.ID, Name: "Catalog", AvatarURL: "/uploads/catalog.png"})
		lead := domain.User{ID: other.ID, Name: "Embedded", DisplayName: "Saved", Email: "saved@example.test", AvatarURL: "/uploads/stored.png"}
		d.Projects = append(d.Projects,
			domain.Project{ID: "teamless", Name: "Open", Description: "/uploads/read.png", CreatorID: "missing", Lead: &lead, MemberIDs: []string{"member-only", "member-only"}, BotActor: &domain.ActorBot{ID: "app_past", Name: "Bot", AvatarURL: "/uploads/bot.png"}, CreatedAt: at},
			domain.Project{ID: "history", TeamIDs: []string{"scope-public"}, Creator: &domain.User{ID: "gone", Deleted: true, Name: "Historical"}, Lead: &domain.User{ID: "app_past", App: true}, ArchivedAt: &at})
		for i := range d.Projects {
			p := &d.Projects[i]
			if p.ID != "scope-project" {
				continue
			}
			p.Lead, p.Creator, p.Progress = &lead, &lead, 0.75
			for _, subject := range []string{"user", "team", "workspace", "hidden"} {
				id := "link-" + subject
				doc := domain.Document{ID: id, Creator: d.Viewer, Restricted: true, TeamIDs: []string{"scope-public"}, InheritedTeamIDs: []string{"scope-public"}}
				if subject != "hidden" {
					doc.Permissions = []domain.DocumentPermission{{ID: id, DocumentID: id, SubjectType: subject, SubjectID: map[string]string{"user": user.ID, "team": "scope-public", "workspace": ws.ID}[subject], Role: "viewer"}}
				}
				d.Documents = append(d.Documents, doc)
				p.Resources = append(p.Resources, domain.ProjectResource{ID: id, ProjectID: p.ID, Type: "document"})
			}
		}
		for i := range d.Issues {
			if issue := &d.Issues[i]; issue.ID == "scope-hidden-issue" {
				// The issue on this page inherits its grants from an issue
				// whose project is private and absent from the selected page.
				parent := domain.Issue{ID: "off-page-parent", Number: 91, Identifier: "SCH-91", Title: "Parent", Team: issue.Team, State: issue.State,
					Project: &domain.ProjectSummary{ID: "scope-hidden-project"}, Creator: d.Viewer, CreatedAt: at, UpdatedAt: at}
				issue.ParentID = ptr(parent.ID)
				for subject, id := range map[string]string{"user": user.ID, "team": "scope-public", "workspace": ws.ID} {
					parent.Permissions = append(parent.Permissions, domain.IssuePermission{ID: "share-" + subject, IssueID: parent.ID, SubjectType: subject, SubjectID: id, Role: "viewer", CreatedAt: at, UpdatedAt: at})
				}
				d.Issues = append(d.Issues, parent)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ReplaceTeamDefaultFavorites(ctx, ws.URLKey, "scope-public", []domain.TeamDefaultFavorite{{ResourceType: "project", ResourceID: "scope-project"}, {ResourceType: "initiative", ResourceID: "scope-initiative"}}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetTeamDefaultFavoriteOverride(ctx, ws.URLKey, user.ID, "project", "scope-project", true); err != nil {
		t.Fatal(err)
	}
	prepare := func() {
		t.Helper()
		prepareProjectPageFixture(t, repo, ws.URLKey)
	}
	prepare()
	const all = "first=100&includeArchived=true"
	var compared projectPageComparisons
	want := projectPageComparisons{viewer: 27, fallback: 7, refused: 2}
	if config.Driver == "sqlite" {
		want.fallback += 2
		want.refused += 2
	}
	defer compared.report(t, want)
	compare := func(who *http.Client, token, query string, path projectPagePath) connection[domain.Project] {
		t.Helper()
		if err := repo.RefreshInstalledMetadataSource(ctx, ws.URLKey); err != nil {
			t.Fatal(err)
		}
		source := f
		if who != nil {
			source.admin = who
		}
		return compared.compare(t, f.service, func() *http.Request {
			signing := &hydratedURLSigning{key: []byte("fixture"), base: "https://example.test", expires: at, signer: fileSigner{Subject: user.ID, Workspace: ws.URLKey}}
			r := scaleSmallReadRequest(source, "/api/projects?"+query).WithContext(context.WithValue(ctx, hydratedURLSigningKey{}, signing))
			if token != "" {
				r.Header.Del("Cookie")
				r.Header.Set("Authorization", "Bearer "+token)
			}
			return r
		}, path)
	}
	member := func(q string) connection[domain.Project] { return compare(client, "", q, projectPageViewer) }
	page := member(all)
	raw, _ := json.Marshal(page.Nodes)
	if !bytes.Contains(raw, []byte("/api/files/signed/read.png")) || bytes.Contains(raw, []byte("scope-hidden-project")) {
		t.Fatal("expected signed public project and hidden private project")
	}
	mixed := member("first=1&filter=" + url.QueryEscape(`{"id":{"eq":"scope-project"}}`))
	if len(mixed.Nodes) != 1 || mixed.Nodes[0].IssueCount != 2 || !bytes.Contains(raw, []byte("link-user")) || bytes.Contains(raw, []byte("link-hidden")) {
		t.Fatal("expected inherited issue access and filtered document links")
	}
	for _, q := range []string{"first=2", "last=2"} {
		p := member(q)
		if p.PageInfo.EndCursor == nil || p.PageInfo.StartCursor == nil {
			t.Fatal("missing cursor")
		}
		member("first=2&after=" + url.QueryEscape(*p.PageInfo.EndCursor))
		member("last=2&before=" + url.QueryEscape(*p.PageInfo.StartCursor))
		for _, filter := range []string{`{"members":{"some":{"id":{"eq":"member-only"}}}}`, `{"lead":{"name":{"eq":"Catalog"}}}`, `{"lead":{"displayName":{"eq":"Saved"}}}`, `{"lead":{"email":{"eq":"saved@example.test"}}}`, `{"teams":{"name":{"eq":"Public"}}}`, `{"id":{"eq":"absent"}}`} {
			p := member(q + "&filter=" + url.QueryEscape(filter))
			if strings.Contains(filter, "member-only") && (len(p.Nodes) != 1 || p.Nodes[0].ID != "teamless" || p.Nodes[0].Creator != nil) {
				t.Fatal("member-only filter or missing creator")
			}
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("DELETE FROM team_memberships WHERE workspace_id=? AND user_id=?", ws.ID, user.ID)
	prepare()
	member(all)
	grant := func(team, id, role string) {
		exec("INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,?,'2026-01-01','scim')", ws.ID, team, id, role)
	}
	for _, team := range leaves {
		grant(team.ID, user.ID, "member")
	}
	grant("boundary", user.ID, "")
	grant("scope-private", user.ID, "owner")
	group := idgen.New("group-")
	exec("INSERT INTO scim_team_memberships(workspace_id,team_id,group_id,user_id,managed,updated_at) VALUES(?,'scope-private',?,?,1,'2026-01-01')", ws.ID, group, user.ID)
	defer exec("DELETE FROM scim_team_memberships WHERE workspace_id=? AND group_id=?", ws.ID, group)
	prepare()
	member(all)
	for _, who := range []*http.Client{guest, admin, f.admin} {
		compare(who, "", all, projectPageGeneral)
	}
	for _, teams := range [][]string{nil, {}, {"scope-public"}} {
		restriction := "selected"
		if teams == nil {
			restriction = "all"
		}
		token, _ := apiKeyScopeCredential(t, f, "user", restriction, teams, []string{"read"})
		compare(nil, token, all, projectPageGeneral)
	}
	// Keep the membership foreign key even for noncanonical storage and
	// collations that distinguish differently cased values.
	alias := func(id any) {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM auth_users WHERE id=?", id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			exec("INSERT INTO auth_users(id,name,display_name,avatar_url,password_hash,active,created_at,updated_at) VALUES(?,'Alias','Alias','','',1,'2026-01-01','2026-01-01')", id)
			t.Cleanup(func() {
				if _, err := db.Exec("DELETE FROM auth_users WHERE id=?", id); err != nil {
					t.Error(err)
				}
			})
		}
	}
	if config.Driver == "sqlite" {
		exec("UPDATE auth_users SET active='invalid' WHERE id=?", other.ID)
		prepare()
		compare(client, "", all, projectPageInvalidMember)
		exec("UPDATE auth_users SET active=1 WHERE id=?", other.ID)
		grant("scope-public", user.ID, "member")
		exec("UPDATE team_default_favorites SET position='invalid' WHERE workspace_key=? AND team_id='scope-public'", ws.URLKey)
		prepare()
		compare(client, "", all, projectPageInvalidPosition)
		exec("UPDATE team_default_favorites SET position=0 WHERE workspace_key=? AND team_id='scope-public'", ws.URLKey)
		exec("DELETE FROM team_memberships WHERE workspace_id=? AND team_id='scope-public' AND user_id=?", ws.ID, user.ID)
		prepare()
		blob := []byte(user.ID)
		alias(blob)
		// SQLite copies the BLOB into the marker. Repair binds text keys.
		// Keep the membership itself in its original storage class.
		prepareBlob := func() {
			t.Helper()
			exec("UPDATE record_journal_dirty SET record_key=CAST(record_key AS TEXT) WHERE workspace_key=? AND field='@authz' AND record_key=?", ws.URLKey, blob)
			prepare()
		}
		exec("INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,'members',?,'member','2026-01-01')", ws.ID, blob)
		prepareBlob()
		compare(client, "", all, projectPageGuarded)
		exec("DELETE FROM team_memberships WHERE workspace_id=? AND user_id=?", ws.ID, blob)
		exec("INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at) VALUES(?,?,'member','active','2026-01-01')", ws.ID, blob)
		prepareBlob()
		compare(client, "", all, projectPageGuarded)
		exec("DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?", ws.ID, blob)
		prepareBlob()
	}
	upper := strings.ToUpper(user.ID)
	alias(upper)
	grant("members", upper, "member")
	prepare()
	member(all)
	exec("DELETE FROM team_memberships WHERE workspace_id=? AND team_id='members' AND user_id=?", ws.ID, upper)
	prepare()
	if err := repo.EditInstalledMetadataFixtureForTesting(ctx, ws.URLKey, []string{"projects"}, func(d *domain.Bootstrap) {
		for i := range d.Projects {
			if d.Projects[i].ID == "teamless" {
				dup := d.Projects[i]
				dup.Name = "Second occurrence"
				d.Projects = append(d.Projects, dup)
				return
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if p := member("first=5&filter=" + url.QueryEscape(`{"id":{"eq":"teamless"}}`)); len(p.Nodes) != 2 {
		t.Fatalf("duplicate occurrences: %d", len(p.Nodes))
	}
	if err := repo.ReloadWorkspaceFromSQLForTesting(ctx, ws.URLKey); err != nil {
		t.Fatal(err)
	}
	token, app := apiKeyScopeCredential(t, f, "app", "selected", []string{"scope-public"}, []string{"read"})
	compare(nil, token, all, projectPageGeneral)
	member(all)
	exec("UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", ws.ID, app.SubjectID())
	prepare()
	member(all)
	var original []byte
	if err := db.QueryRow("SELECT data FROM application_installations WHERE user_id=?", app.SubjectID()).Scan(&original); err != nil {
		t.Fatal(err)
	}
	const change = "UPDATE application_installations SET data=? WHERE user_id=?"
	defer prepare()
	defer exec(change, original, app.SubjectID())
	exec(change, append([]byte(strings.Repeat(" ", 17<<10)), original...), app.SubjectID())
	prepare()
	member(all)

	// A joined account still needs an installation even when it is suspended.
	const move = "UPDATE application_installations SET user_id=? WHERE user_id=?"
	temporary := idgen.New("app_other_")
	exec(move, temporary, app.SubjectID())
	defer exec(move, app.SubjectID(), temporary)
	prepare()
	compare(client, "", all, projectPageInvalidInstallation)

	// PostgreSQL checks both JSON bodies on update. Insert a separate
	// malformed fixture so the directory reader sees the same bytes everywhere.
	id := idgen.New("installation-")
	exec("INSERT INTO application_installations(id,workspace_key,client_id,user_id,data,webhook_secret) VALUES(?,?,?,?,?,'')", id, ws.URLKey, idgen.New("client-"), app.SubjectID(), []byte("{"))
	defer exec("DELETE FROM application_installations WHERE id=?", id)
	prepare()
	compare(client, "", all, projectPageInvalidInstallation)
}
