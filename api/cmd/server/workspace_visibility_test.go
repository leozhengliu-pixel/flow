package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type batchDFixture struct {
	repo        *store.SQLiteStore
	srv         *server
	handler     http.Handler
	workspace   string
	workspaceID string
	publicTeam  string
	otherTeam   string
	privateTeam string
	childTeam   string
	users       map[string]domain.User
	tokens      map[string]string
}

func newBatchDFixture(t *testing.T) *batchDFixture {
	t.Helper()
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{73}, 32)))
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	srv := &server{store: repo, uploadPath: t.TempDir()}
	handler := newHandler(srv)
	ctx := t.Context()
	base := repo.Bootstrap()
	workspace := base.Workspace.URLKey
	workspaceID := base.Workspace.ID

	f := &batchDFixture{
		repo:        repo,
		srv:         srv,
		handler:     handler,
		workspace:   workspace,
		workspaceID: workspaceID,
		publicTeam:  "bd_team_public",
		otherTeam:   "bd_team_other",
		privateTeam: "bd_team_private",
		childTeam:   "bd_team_private_child",
		users:       map[string]domain.User{},
		tokens:      map[string]string{},
	}

	register := func(name, email, role string) domain.User {
		u, verifyTok, err := repo.Register(ctx, name, email, "batch-d-password-123")
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.VerifyEmail(ctx, verifyTok); err != nil {
			t.Fatal(err)
		}
		if err := repo.EnsureWorkspaceMembership(ctx, workspaceID, u.ID); err != nil {
			t.Fatal(err)
		}
		if err := repo.UpdateMemberRole(ctx, workspaceID, u.ID, role); err != nil {
			t.Fatal(err)
		}
		_, tok, err := repo.Login(ctx, email, "batch-d-password-123")
		if err != nil {
			t.Fatal(err)
		}
		f.users[name] = u
		f.tokens[name] = tok
		return u
	}

	admin := register("admin", "bd-admin@example.test", "admin")
	adminOutsider := register("adminOutsider", "bd-admin-out@example.test", "admin")
	member := register("member", "bd-member@example.test", "member")
	privateMember := register("privateMember", "bd-priv-member@example.test", "member")
	privateOwner := register("privateOwner", "bd-priv-owner@example.test", "member")

	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), workspace, "batch_d.seed_teams", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams,
			domain.Team{ID: f.publicTeam, Key: "BDP", Name: "BD Public"},
			domain.Team{ID: f.otherTeam, Key: "BDO", Name: "BD Other"},
			domain.Team{ID: f.privateTeam, Key: "BDV", Name: "BD Private", Private: true},
			domain.Team{ID: f.childTeam, Key: "BDC", Name: "BD Private Child"},
		)
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[f.publicTeam] = domain.TeamSettings{TeamID: f.publicTeam, Access: "public", TemplatePermission: "allMembers"}
		data.TeamSettings[f.otherTeam] = domain.TeamSettings{TeamID: f.otherTeam, Access: "public", TemplatePermission: "owners"}
		data.TeamSettings[f.privateTeam] = domain.TeamSettings{TeamID: f.privateTeam, Access: "private", TemplatePermission: "allMembers"}
		data.TeamSettings[f.childTeam] = domain.TeamSettings{TeamID: f.childTeam, Access: "public", ParentTeamID: f.privateTeam, TemplatePermission: "allMembers"}
		if data.TeamParents == nil {
			data.TeamParents = map[string]string{}
		}
		data.TeamParents[f.childTeam] = f.privateTeam
		data.WorkspaceSettings.TemplatePermission = "members"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	addMember := func(teamID, userID, role string) {
		if err := repo.SetTeamMembership(ctx, workspaceID, teamID, userID, role, true); err != nil {
			t.Fatal(err)
		}
	}
	// admin is in all teams; adminOutsider is only in publicTeam; member is only in publicTeam;
	// privateMember is in publicTeam + privateTeam; privateOwner is owner of privateTeam.
	addMember(f.publicTeam, admin.ID, "owner")
	addMember(f.otherTeam, admin.ID, "owner")
	addMember(f.privateTeam, admin.ID, "owner")
	addMember(f.childTeam, admin.ID, "owner")

	addMember(f.publicTeam, adminOutsider.ID, "owner")
	addMember(f.publicTeam, member.ID, "member")
	addMember(f.publicTeam, privateMember.ID, "member")
	addMember(f.privateTeam, privateMember.ID, "member")
	addMember(f.childTeam, privateMember.ID, "member")
	addMember(f.publicTeam, privateOwner.ID, "member")
	addMember(f.privateTeam, privateOwner.ID, "owner")
	return f
}

func (f *batchDFixture) call(t *testing.T, principal, method, path string, body any, headers map[string]string) (int, string) {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", f.workspace)
	if tok := f.tokens[principal]; tok != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func (f *batchDFixture) callKey(t *testing.T, secret, method, path string, body any, headers map[string]string) (int, string) {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", f.workspace)
	r.Header.Set("Authorization", "Bearer "+secret)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// AIDP-20496: Issue template read, edit/delete, move, and apply team authorization.
func TestSecurityBatchDIssueTemplateAuthorization(t *testing.T) {
	f := newBatchDFixture(t)
	now := time.Now().UTC()
	if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "batch_d.seed_issue_templates", "", nil, func(data *domain.Bootstrap) error {
		data.IssueTemplates = append(data.IssueTemplates,
			domain.IssueTemplate{ID: "bd_itpl_pub", Name: "Public Tpl", TeamID: f.publicTeam, Scope: "team", LabelIDs: []string{}, CreatedAt: now, UpdatedAt: now},
			domain.IssueTemplate{ID: "bd_itpl_priv", Name: "Private Tpl", TeamID: f.privateTeam, Scope: "team", LabelIDs: []string{}, CreatedAt: now, UpdatedAt: now},
			domain.IssueTemplate{ID: "bd_itpl_narrow", Name: "Narrowed Private", TeamID: f.publicTeam, VisibilityTeamID: f.privateTeam, Scope: "team", LabelIDs: []string{}, CreatedAt: now, UpdatedAt: now},
			domain.IssueTemplate{ID: "bd_itpl_subpriv", Name: "Sub Private", TeamID: f.publicTeam, Scope: "workspace", LabelIDs: []string{}, SubIssues: []domain.TemplateSubIssue{{ID: "bd_sub_1", Title: "Secret child", TeamID: f.privateTeam}}, CreatedAt: now, UpdatedAt: now},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Read: non-member cannot list private team templates or see private templates in workspace list or MCP.
	if code, body := f.call(t, "member", http.MethodGet, "/api/teams/"+f.privateTeam+"/templates", nil, nil); code != http.StatusForbidden {
		t.Fatalf("non-member GET private team templates: got %d %s, want 403", code, body)
	}
	if code, body := f.call(t, "member", http.MethodGet, "/api/issue-templates", nil, nil); code != http.StatusOK {
		t.Fatalf("member GET workspace templates: got %d %s", code, body)
	} else if strings.Contains(body, "bd_itpl_priv") || strings.Contains(body, "bd_itpl_narrow") || strings.Contains(body, "bd_itpl_subpriv") {
		t.Fatalf("member GET /api/issue-templates leaked private template: %s", body)
	}
	if code, body := f.call(t, "privateMember", http.MethodGet, "/api/teams/"+f.privateTeam+"/templates", nil, nil); code != http.StatusOK || !strings.Contains(body, "bd_itpl_priv") {
		t.Fatalf("privateMember GET private team templates: got %d %s", code, body)
	}

	// MCP list_templates enforces IssueTemplateTeamsVisible (AND across TeamID, VisibilityTeamID, SubIssues).
	projected, _, err := f.repo.BootstrapForUser(t.Context(), f.workspace, f.users["member"].ID)
	if err != nil {
		t.Fatal(err)
	}
	// Even if a narrowed/sub-issue template were present in the slice, listMCPTemplates must hide it.
	projected.IssueTemplates = append(projected.IssueTemplates,
		domain.IssueTemplate{ID: "bd_itpl_narrow_check", Name: "Narrowed Check", TeamID: f.publicTeam, VisibilityTeamID: f.privateTeam, Scope: "team"},
		domain.IssueTemplate{ID: "bd_itpl_sub_check", Name: "Sub Check", TeamID: f.publicTeam, Scope: "workspace", SubIssues: []domain.TemplateSubIssue{{ID: "s", Title: "S", TeamID: f.privateTeam}}},
	)
	mcpRes, err := listMCPTemplates(projected, map[string]any{"type": "issue"})
	if err != nil {
		t.Fatal(err)
	}
	mcpJSON, _ := json.Marshal(mcpRes)
	if strings.Contains(string(mcpJSON), "bd_itpl_narrow_check") || strings.Contains(string(mcpJSON), "bd_itpl_sub_check") {
		t.Fatalf("listMCPTemplates leaked private-scoped issue template: %s", string(mcpJSON))
	}

	// 2. Edit/Delete/Move: non-member cannot mutate private team templates or inject/move into otherTeam (owners-only).
	if code, body := f.call(t, "member", http.MethodPost, "/api/teams/"+f.privateTeam+"/templates", map[string]any{"name": "Inject"}, nil); code != http.StatusForbidden {
		t.Fatalf("non-member create private template: got %d %s, want 403", code, body)
	}
	if code, body := f.call(t, "member", http.MethodPatch, "/api/teams/"+f.privateTeam+"/templates/bd_itpl_priv", map[string]any{"name": "Hacked"}, nil); code != http.StatusForbidden {
		t.Fatalf("non-member patch private template: got %d %s, want 403", code, body)
	}
	if code, body := f.call(t, "member", http.MethodDelete, "/api/teams/"+f.privateTeam+"/templates/bd_itpl_priv", nil, nil); code != http.StatusForbidden {
		t.Fatalf("non-member delete private template: got %d %s, want 403", code, body)
	}
	// Cross-team injection/move via teamId on publicTeam route into otherTeam (where member is not allowed to manage templates).
	if code, body := f.call(t, "member", http.MethodPost, "/api/teams/"+f.publicTeam+"/templates", map[string]any{"name": "CrossInject", "teamId": f.otherTeam}, nil); code != http.StatusForbidden {
		t.Fatalf("member cross-team template injection: got %d %s, want 403", code, body)
	}
	if code, body := f.call(t, "member", http.MethodPatch, "/api/teams/"+f.publicTeam+"/templates/bd_itpl_pub", map[string]any{"teamId": f.otherTeam}, nil); code != http.StatusForbidden {
		t.Fatalf("member cross-team template move: got %d %s, want 403", code, body)
	}
	// Promoting a team template to workspace template when workspace templatePermission is "admins".
	if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "batch_d.ws_tpl_admins", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.TemplatePermission = "admins"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, "member", http.MethodPatch, "/api/teams/"+f.publicTeam+"/templates/bd_itpl_pub", map[string]any{"visibilityTeamId": ""}, nil); code != http.StatusForbidden {
		t.Fatalf("member promoting team template to workspace template under admins-only policy: got %d %s, want 403", code, body)
	}

	// Authorized privateMember can create, edit, and delete in privateTeam.
	code, body := f.call(t, "privateMember", http.MethodPost, "/api/teams/"+f.privateTeam+"/templates", map[string]any{"name": "Allowed Priv"}, nil)
	if code != http.StatusCreated {
		t.Fatalf("privateMember create template: got %d %s, want 201", code, body)
	}
	var created domain.IssueTemplate
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, "privateMember", http.MethodPatch, "/api/teams/"+f.privateTeam+"/templates/"+created.ID, map[string]any{"name": "Allowed Priv v2"}, nil); code != http.StatusOK {
		t.Fatalf("privateMember patch template: got %d %s, want 200", code, body)
	}
	if code, body := f.call(t, "privateMember", http.MethodDelete, "/api/teams/"+f.privateTeam+"/templates/"+created.ID, nil, nil); code != http.StatusNoContent {
		t.Fatalf("privateMember delete template: got %d %s, want 204", code, body)
	}

	// 3. Apply: non-member and admin-outsider cannot create issues in privateTeam via template; privateMember succeeds.
	if code, body := f.call(t, "member", http.MethodPost, "/api/issues", map[string]any{"title": "Leak", "teamId": f.privateTeam, "templateId": "bd_itpl_priv"}, nil); code != http.StatusForbidden {
		t.Fatalf("member issue from private template in private team: got %d %s, want 403", code, body)
	}
	if code, body := f.call(t, "adminOutsider", http.MethodPost, "/api/issues", map[string]any{"title": "AdminLeak", "teamId": f.privateTeam, "templateId": "bd_itpl_priv"}, nil); code != http.StatusForbidden {
		t.Fatalf("adminOutsider issue from private template in private team: got %d %s, want 403", code, body)
	}
	if code, body := f.call(t, "privateMember", http.MethodPost, "/api/issues", map[string]any{"title": "Valid Priv Issue", "teamId": f.privateTeam, "templateId": "bd_itpl_priv"}, nil); code != http.StatusCreated {
		t.Fatalf("privateMember issue from private template: got %d %s, want 201", code, body)
	}
}

// AIDP-20502: Document template bootstrap visibility and create/edit/delete team authorization.
func TestSecurityBatchDDocumentTemplateAuthorization(t *testing.T) {
	f := newBatchDFixture(t)
	now := time.Now().UTC()
	if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "batch_d.seed_doc_templates", "", nil, func(data *domain.Bootstrap) error {
		data.DocumentTemplates = append(data.DocumentTemplates,
			domain.DocumentTemplate{ID: "bd_dtpl_ws", Name: "WS Doc Tpl", CreatedAt: now, UpdatedAt: now},
			domain.DocumentTemplate{ID: "bd_dtpl_pub", Name: "Pub Doc Tpl", TeamID: f.publicTeam, CreatedAt: now, UpdatedAt: now},
			domain.DocumentTemplate{ID: "bd_dtpl_priv", Name: "Priv Doc Tpl", TeamID: f.privateTeam, CreatedAt: now, UpdatedAt: now},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Bootstrap visibility across full, lean, and issue-records bootstrap.
	for _, tc := range []struct {
		name, path string
		headers    map[string]string
	}{
		{"full", "/api/bootstrap", nil},
		{"lean", "/api/bootstrap", map[string]string{"X-Flow-Projection": "lean"}},
		{"issue-records", "/api/issue-records/bootstrap", nil},
	} {
		code, body := f.call(t, "member", http.MethodGet, tc.path, nil, tc.headers)
		if code != http.StatusOK {
			t.Fatalf("member %s: got %d %s", tc.name, code, body)
		}
		if strings.Contains(body, "bd_dtpl_priv") {
			t.Fatalf("member %s leaked private document template", tc.name)
		}
		if !strings.Contains(body, "bd_dtpl_pub") || !strings.Contains(body, "bd_dtpl_ws") {
			t.Fatalf("member %s missing expected visible document templates", tc.name)
		}
		code, body = f.call(t, "privateMember", http.MethodGet, tc.path, nil, tc.headers)
		if code != http.StatusOK || !strings.Contains(body, "bd_dtpl_priv") {
			t.Fatalf("privateMember %s should see private document template: %d", tc.name, code)
		}
	}

	// Non-member cannot create, edit, delete, or apply private team document templates.
	if code, body := f.call(t, "member", http.MethodPost, "/api/document-templates", map[string]any{"name": "Inject", "teamId": f.privateTeam}, nil); code != http.StatusBadRequest {
		t.Fatalf("non-member create private doc template: got %d %s, want 400", code, body)
	}
	if code, body := f.call(t, "member", http.MethodPatch, "/api/document-templates/bd_dtpl_priv", map[string]any{"name": "Hacked"}, nil); code != http.StatusNotFound {
		t.Fatalf("non-member patch private doc template: got %d %s, want 404", code, body)
	}
	if code, body := f.call(t, "member", http.MethodDelete, "/api/document-templates/bd_dtpl_priv", nil, nil); code != http.StatusNotFound {
		t.Fatalf("non-member delete private doc template: got %d %s, want 404", code, body)
	}
	if code, body := f.call(t, "member", http.MethodPatch, "/api/document-templates/bd_dtpl_pub", map[string]any{"teamId": f.privateTeam}, nil); code != http.StatusBadRequest {
		t.Fatalf("non-member move doc template to private team: got %d %s, want 400", code, body)
	}
	if code, body := f.call(t, "member", http.MethodPost, "/api/documents", map[string]any{"title": "Leak Doc", "templateId": "bd_dtpl_priv"}, nil); code != http.StatusBadRequest {
		t.Fatalf("non-member create doc from private template: got %d %s, want 400", code, body)
	}

	// Team owners-only templatePermission enforced independently of workspace templatePermission.
	if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "batch_d.priv_tpl_owners", "", nil, func(data *domain.Bootstrap) error {
		settings := data.TeamSettings[f.privateTeam]
		settings.TemplatePermission = "owners"
		data.TeamSettings[f.privateTeam] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, "privateMember", http.MethodPatch, "/api/document-templates/bd_dtpl_priv", map[string]any{"name": "Denied"}, nil); code != http.StatusForbidden {
		t.Fatalf("privateMember under owners-only policy: got %d %s, want 403", code, body)
	}
	if code, body := f.call(t, "privateOwner", http.MethodPatch, "/api/document-templates/bd_dtpl_priv", map[string]any{"name": "Owner Renamed"}, nil); code != http.StatusOK {
		t.Fatalf("privateOwner under owners-only policy: got %d %s, want 200", code, body)
	}
}

// AIDP-20497: Incremental sync / Sync V2 document metadata credential team scope, cursor resume, and revocation.
func TestSecurityBatchDSyncV2DocumentCredentialScope(t *testing.T) {
	f := newBatchDFixture(t)

	// Create documents via API as admin so journal records committed deltas.
	createDoc := func(title string, teamIDs []string) domain.Document {
		payload := map[string]any{"title": title, "content": "Body of " + title}
		if teamIDs != nil {
			payload["teamIds"] = teamIDs
		}
		code, body := f.call(t, "admin", http.MethodPost, "/api/documents", payload, nil)
		if code != http.StatusCreated {
			t.Fatalf("create doc %s: %d %s", title, code, body)
		}
		var doc domain.Document
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	docA := createDoc("Sync Doc Public", []string{f.publicTeam})
	docB := createDoc("Sync Doc Private", []string{f.privateTeam})
	docShared := createDoc("Sync Doc Shared", []string{f.publicTeam, f.privateTeam})
	docWS := createDoc("Sync Doc Workspace", nil)
	// Update docA and docB so each has a pure document record upsert in the journal.
	if code, body := f.call(t, "admin", http.MethodPatch, "/api/documents/"+docA.ID, map[string]any{"title": "Sync Doc Public v2"}, nil); code != http.StatusOK {
		t.Fatalf("patch docA: %d %s", code, body)
	}
	if code, body := f.call(t, "admin", http.MethodPatch, "/api/documents/"+docB.ID, map[string]any{"title": "Sync Doc Private v2"}, nil); code != http.StatusOK {
		t.Fatalf("patch docB: %d %s", code, body)
	}

	// Create team-scoped API key for admin restricted to publicTeam only.
	code, body := f.call(t, "admin", http.MethodPost, "/api/api-keys", map[string]any{
		"name":            "Scoped Public Key",
		"scopes":          []string{"read"},
		"teamRestriction": "selected",
		"teamIds":         []string{f.publicTeam},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create api key: %d %s", code, body)
	}
	var keyA struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal([]byte(body), &keyA); err != nil {
		t.Fatal(err)
	}

	// 1. Sync V2 delta changes with keyA must include docA and scrubbed docShared, never docB or docWS.
	code, body = f.callKey(t, keyA.Secret, http.MethodGet, "/api/sync/changes?after=0", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("sync changes keyA: %d %s", code, body)
	}
	if strings.Contains(body, docB.ID) || strings.Contains(body, "Sync Doc Private") {
		t.Fatalf("sync changes keyA leaked private docB: %s", body)
	}
	if strings.Contains(body, docWS.ID) || strings.Contains(body, "Sync Doc Workspace") {
		t.Fatalf("sync changes keyA leaked workspace docWS: %s", body)
	}
	if !strings.Contains(body, docA.ID) || !strings.Contains(body, docShared.ID) {
		t.Fatalf("sync changes keyA missing in-scope docA or docShared: %s", body)
	}
	if strings.Contains(body, f.privateTeam) {
		t.Fatalf("sync changes keyA leaked privateTeam ID via shared doc: %s", body)
	}

	// 2. Sync V2 delta changes for adminOutsider must NEVER expose private team docB.
	code, body = f.call(t, "adminOutsider", http.MethodGet, "/api/sync/changes?after=0", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("sync changes adminOutsider: %d %s", code, body)
	}
	if strings.Contains(body, docB.ID) || strings.Contains(body, "Sync Doc Private") {
		t.Fatalf("sync changes adminOutsider leaked private docB: %s", body)
	}

	// 3. Unrestricted admin session sees both docA and docB (no regression).
	code, body = f.call(t, "admin", http.MethodGet, "/api/sync/changes?after=0", nil, nil)
	if code != http.StatusOK || !strings.Contains(body, docA.ID) || !strings.Contains(body, docB.ID) {
		t.Fatalf("sync changes admin should see both docs: %d %s", code, body)
	}

	// 4. Resource-window pagination + cursor invalidation on credential scope change + batch check + revocation.
	code, body = f.call(t, "admin", http.MethodPost, "/api/api-keys", map[string]any{
		"name":            "Narrowable Key",
		"scopes":          []string{"read"},
		"teamRestriction": "selected",
		"teamIds":         []string{f.publicTeam, f.privateTeam},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create narrowable key: %d %s", code, body)
	}
	var keyAB struct {
		APIKey struct {
			ID string `json:"id"`
		} `json:"key"`
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal([]byte(body), &keyAB)

	// Warm up keyAB's first-use lastUsedAt stamp before paging.
	_, _ = f.callKey(t, keyAB.Secret, http.MethodGet, "/api/sync/changes?after=0", nil, nil)
	code, body = f.callKey(t, keyAB.Secret, http.MethodGet, "/api/sync/records?surface=resource-window&kind=documents&limit=1", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("sync records page 1: %d %s", code, body)
	}
	var page1 store.RecordPage
	if err := json.Unmarshal([]byte(body), &page1); err != nil || !page1.HasMore || page1.Next == "" {
		t.Fatalf("expected paged documents with cursor, got %+v", page1)
	}

	// Narrow keyAB's team scope to publicTeam only via the API.
	if code, body := f.call(t, "admin", http.MethodPatch, "/api/api-keys/"+keyAB.APIKey.ID, map[string]any{
		"teamRestriction": "selected",
		"teamIds":         []string{f.publicTeam},
	}, nil); code != http.StatusOK {
		t.Fatalf("narrow keyAB via PATCH /api/api-keys: %d %s", code, body)
	}

	// Old cursor from before scope narrowing must be rejected.
	code, body = f.callKey(t, keyAB.Secret, http.MethodGet, "/api/sync/records?surface=resource-window&kind=documents&limit=1&cursor="+page1.Next, nil, nil)
	if code == http.StatusOK {
		t.Fatalf("old cursor succeeded after credential team scope narrowed: %s", body)
	}

	// Batch read for docB under narrowed keyAB must mark it missing and never leak title.
	code, body = f.callKey(t, keyAB.Secret, http.MethodPost, "/api/sync/batch?surface=resource-window", map[string]any{
		"projection": "detail",
		"keys":       []map[string]any{{"kind": "documents", "id": docB.ID}, {"kind": "documents", "id": docA.ID}},
	}, nil)
	if code != http.StatusOK || strings.Contains(body, "Sync Doc Private") || !strings.Contains(body, "Sync Doc Public") {
		t.Fatalf("sync batch under narrowed key leaked or missed expected doc: %d %s", code, body)
	}

	// Revoke keyAB and confirm delta sync refuses it.
	if code, body := f.call(t, "admin", http.MethodDelete, "/api/api-keys/"+keyAB.APIKey.ID, nil, nil); code != http.StatusNoContent && code != http.StatusOK {
		t.Fatalf("revoke keyAB: %d %s", code, body)
	}
	if code, body := f.callKey(t, keyAB.Secret, http.MethodGet, "/api/sync/changes?after=0", nil, nil); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("revoked keyAB sync changes: got %d %s, want 401/403", code, body)
	}
}

// AIDP-20501: Workspace bootstrap private-team resource filtering across all projection modes & after revocation.
func TestSecurityBatchDBootstrapPrivateTeamFiltering(t *testing.T) {
	f := newBatchDFixture(t)
	now := time.Now().UTC()
	ctx := t.Context()

	if err := f.repo.MutateWorkspace(workspaceFixtureContext(ctx), f.workspace, "batch_d.seed_bootstrap_private", "", nil, func(data *domain.Bootstrap) error {
		privTeam := domain.Team{ID: f.privateTeam, Key: "BDV", Name: "BD Private", Private: true}
		pubTeam := domain.Team{ID: f.publicTeam, Key: "BDP", Name: "BD Public"}
		state := data.States[0]
		data.Issues = append(data.Issues,
			domain.Issue{ID: "bd_issue_priv", Identifier: "BDV-1", Number: 9001, Title: "Secret Priv Issue", Team: privTeam, State: state, Creator: f.users["admin"], CreatedAt: now, UpdatedAt: now},
			domain.Issue{ID: "bd_issue_pub", Identifier: "BDP-1", Number: 9002, Title: "Visible Pub Issue", Team: pubTeam, State: state, Creator: f.users["admin"], CreatedAt: now, UpdatedAt: now},
		)
		data.Projects = append(data.Projects,
			domain.Project{ID: "bd_proj_priv", Name: "Secret Priv Project", TeamIDs: []string{f.privateTeam}, CreatedAt: now, UpdatedAt: now},
			domain.Project{ID: "bd_proj_pub", Name: "Visible Pub Project", TeamIDs: []string{f.publicTeam}, CreatedAt: now, UpdatedAt: now},
		)
		data.Documents = append(data.Documents,
			domain.Document{ID: "bd_doc_priv", SlugID: "bd-doc-priv", Title: "Secret Priv Doc", TeamIDs: []string{f.privateTeam}, Creator: f.users["admin"], CreatedAt: now, UpdatedAt: now},
			domain.Document{ID: "bd_doc_shared", SlugID: "bd-doc-shared", Title: "Shared Pub Priv Doc", TeamIDs: []string{f.publicTeam, f.privateTeam}, ProjectIDs: []string{"bd_proj_pub", "bd_proj_priv"}, IssueID: "bd_issue_priv", Creator: f.users["admin"], CreatedAt: now, UpdatedAt: now},
		)
		data.Cycles = append(data.Cycles, domain.Cycle{ID: "bd_cycle_priv", TeamID: f.privateTeam, Name: "Secret Cycle", StartsAt: now, EndsAt: now.Add(24 * time.Hour)})
		data.Labels = append(data.Labels, domain.IssueLabel{ID: "bd_label_priv", Name: "Secret Label", Scope: f.privateTeam})
		data.SavedViews = append(data.SavedViews, domain.SavedView{ID: "bd_view_priv", Name: "Secret View", Scope: "team", TeamID: f.privateTeam, OwnerID: f.users["admin"].ID})
		data.Loops = append(data.Loops, domain.Loop{ID: "bd_loop_priv", Name: "Secret Loop", TeamID: f.privateTeam, Status: "active", CreatedAt: now, UpdatedAt: now})
		data.IssueTemplates = append(data.IssueTemplates, domain.IssueTemplate{ID: "bd_itpl_priv_boot", Name: "Secret Issue Tpl", TeamID: f.privateTeam, Scope: "team"})
		data.DocumentTemplates = append(data.DocumentTemplates, domain.DocumentTemplate{ID: "bd_dtpl_priv_boot", Name: "Secret Doc Tpl", TeamID: f.privateTeam})
		data.ProjectTemplates = append(data.ProjectTemplates,
			domain.ProjectTemplate{ID: "bd_ptpl_priv", Name: "Secret Proj Tpl", TeamIDs: []string{f.privateTeam}},
			domain.ProjectTemplate{ID: "bd_ptpl_shared", Name: "Shared Proj Tpl", TeamIDs: []string{f.publicTeam, f.privateTeam}},
		)
		data.WorkflowDefinitions = append(data.WorkflowDefinitions, domain.WorkflowDefinition{ID: "bd_wf_priv", Name: "Secret WF", TeamID: f.privateTeam})
		data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{ID: "bd_wfrun_priv", WorkflowID: "bd_wf_priv", ResourceType: "issue", ResourceID: "bd_issue_priv", Status: "completed"})
		data.TriageResponsibilities = append(data.TriageResponsibilities, domain.TriageResponsibility{ID: "bd_tresp_priv", TeamID: f.privateTeam})
		data.TriageRoutingRules = append(data.TriageRoutingRules, domain.TriageRoutingRule{ID: "bd_trule_priv", TeamID: f.privateTeam, Name: "Secret Rule"})
		data.TriageAssignments = append(data.TriageAssignments, domain.TriageAssignment{ID: "bd_tassign_priv", IssueID: "bd_issue_priv", RuleID: "bd_trule_priv", ResponsibilityID: "bd_tresp_priv"})
		data.EmailIntakeAddresses = append(data.EmailIntakeAddresses, domain.EmailIntakeAddress{ID: "bd_intake_priv", TeamID: f.privateTeam, Address: "secret@intake.test"})
		data.EmailIntakeMessages = append(data.EmailIntakeMessages, domain.EmailIntakeMessage{ID: "bd_inmsg_priv", AddressID: "bd_intake_priv", Subject: "Secret Customer Email", IssueID: "bd_issue_priv"})
		data.JiraLinks = append(data.JiraLinks, domain.JiraLink{ID: "bd_jira_priv", TeamID: f.privateTeam, JiraProjectKey: "SEC"})
		data.AIConversations = append(data.AIConversations, domain.AIConversation{ID: "bd_aiconv_priv", UserID: f.users["privateMember"].ID, Title: "Private AI Chat"})
		data.AIPromptProgress = append(data.AIPromptProgress, domain.AIPromptProgress{ID: "bd_aiprog_priv", ConversationID: "bd_aiconv_priv", Message: "Secret AI Progress"})
		data.MigrationJobs = append(data.MigrationJobs, domain.MigrationJob{ID: "bd_mig_priv", UserID: f.users["privateMember"].ID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	forbiddenTokens := []string{
		f.privateTeam, f.childTeam,
		"bd_issue_priv", "bd_proj_priv", "bd_doc_priv",
		"bd_cycle_priv", "bd_label_priv", "bd_view_priv", "bd_loop_priv",
		"bd_itpl_priv_boot", "bd_dtpl_priv_boot", "bd_ptpl_priv",
		"bd_wf_priv", "bd_wfrun_priv",
		"bd_tresp_priv", "bd_trule_priv", "bd_tassign_priv",
		"bd_intake_priv", "bd_inmsg_priv", "Secret Customer Email",
		"bd_jira_priv", "bd_aiconv_priv", "bd_aiprog_priv", "bd_mig_priv",
	}

	checkBootstrapClean := func(principal string) {
		t.Helper()
		for _, mode := range []struct {
			name, path string
			headers    map[string]string
		}{
			{"full", "/api/bootstrap", nil},
			{"lean", "/api/bootstrap", map[string]string{"X-Flow-Projection": "lean"}},
			{"project-list", "/api/bootstrap", map[string]string{"X-Flow-Projection": "project-list"}},
			{"issue-records", "/api/issue-records/bootstrap", nil},
		} {
			code, body := f.call(t, principal, http.MethodGet, mode.path, nil, mode.headers)
			if code != http.StatusOK {
				t.Fatalf("%s %s: got %d %s", principal, mode.name, code, body)
			}
			for _, secret := range forbiddenTokens {
				if strings.Contains(body, secret) {
					t.Errorf("%s %s leaked private resource/reference %q", principal, mode.name, secret)
				}
			}
		}
	}

	// Non-member must never see any private team resource or dangling reference across all modes.
	checkBootstrapClean("member")

	// Authorized privateMember sees private resources before revocation.
	code, body := f.call(t, "privateMember", http.MethodGet, "/api/bootstrap", nil, nil)
	if code != http.StatusOK || !strings.Contains(body, "bd_wfrun_priv") || !strings.Contains(body, "bd_inmsg_priv") || !strings.Contains(body, "bd_jira_priv") {
		t.Fatalf("privateMember should see private team resources before revocation: %d", code)
	}

	// Remove privateMember from childTeam first, then privateTeam, then confirm all bootstrap modes drop private resources.
	if err := f.repo.SetTeamMembership(ctx, f.workspaceID, f.childTeam, f.users["privateMember"].ID, "", false); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.SetTeamMembership(ctx, f.workspaceID, f.privateTeam, f.users["privateMember"].ID, "", false); err != nil {
		t.Fatal(err)
	}
	// After revocation, privateMember still owns their own personal AIConversation/MigrationJob, so check team-scoped secrets.
	code, body = f.call(t, "privateMember", http.MethodGet, "/api/bootstrap", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("privateMember bootstrap after revocation: %d %s", code, body)
	}
	for _, secret := range []string{
		f.privateTeam, f.childTeam, "bd_issue_priv", "bd_proj_priv", "bd_doc_priv",
		"bd_wfrun_priv", "bd_tassign_priv", "bd_inmsg_priv", "bd_jira_priv",
	} {
		if strings.Contains(body, secret) {
			t.Errorf("privateMember bootstrap after revocation leaked %q", secret)
		}
	}
}

// AIDP-20503: Private document mention & comment notifications check each recipient's OWN visibility and re-check on revocation.
func TestSecurityBatchDPrivateDocumentMentionNotifications(t *testing.T) {
	f := newBatchDFixture(t)
	ctx := t.Context()

	// Create a private team document as admin.
	code, body := f.call(t, "admin", http.MethodPost, "/api/documents", map[string]any{
		"title":   "Top Secret Spec",
		"teamIds": []string{f.privateTeam},
		"content": "Initial draft",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create private doc: %d %s", code, body)
	}
	var privDoc domain.Document
	_ = json.Unmarshal([]byte(body), &privDoc)

	// Create a private issue and a linked document (no direct teamIds, inherits privateTeam from issue).
	code, body = f.call(t, "admin", http.MethodPost, "/api/issues", map[string]any{
		"title":  "Private Linked Issue",
		"teamId": f.privateTeam,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create private issue: %d %s", code, body)
	}
	var privIssue domain.Issue
	_ = json.Unmarshal([]byte(body), &privIssue)

	code, body = f.call(t, "admin", http.MethodPost, "/api/documents", map[string]any{
		"title":   "Linked Private Doc",
		"issueId": privIssue.ID,
		"content": "Initial linked",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create linked doc: %d %s", code, body)
	}
	var linkedDoc domain.Document
	_ = json.Unmarshal([]byte(body), &linkedDoc)

	mentionDoc := func(userIDs ...string) map[string]any {
		nodes := make([]any, 0, len(userIDs))
		for _, id := range userIDs {
			nodes = append(nodes, map[string]any{"type": "mention", "attrs": map[string]any{"id": id, "label": id}})
		}
		return map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": nodes}}}
	}
	countDocNotifications := func(userID, docID string) int {
		data := f.repo.Bootstrap()
		n := 0
		for _, item := range data.Notifications {
			if item.RecipientID == userID && item.SourceType == "document" && item.SourceID == docID {
				n++
			}
		}
		return n
	}

	outsiderID := f.users["member"].ID
	adminOutsiderID := f.users["adminOutsider"].ID
	privMemberID := f.users["privateMember"].ID

	// 1. Body mention on private team doc: privateMember gets notified (warms cache); outsider & adminOutsider get ZERO.
	if code, body := f.call(t, "admin", http.MethodPatch, "/api/documents/"+privDoc.ID, map[string]any{
		"content":     "Ping all",
		"contentData": mentionDoc(outsiderID, adminOutsiderID, privMemberID),
	}, nil); code != http.StatusOK {
		t.Fatalf("patch privDoc mention: %d %s", code, body)
	}
	if got := countDocNotifications(privMemberID, privDoc.ID); got == 0 {
		t.Fatalf("expected privateMember to receive document mention notification")
	}
	if got := countDocNotifications(outsiderID, privDoc.ID); got != 0 {
		t.Fatalf("outsider received %d private document notifications, want 0", got)
	}
	if got := countDocNotifications(adminOutsiderID, privDoc.ID); got != 0 {
		t.Fatalf("adminOutsider received %d private document notifications, want 0", got)
	}

	// 2. Comment mention on private team doc: outsider & adminOutsider get ZERO.
	if code, body := f.call(t, "admin", http.MethodPost, "/api/documents/"+privDoc.ID+"/comments", map[string]any{
		"body":     "Review this",
		"bodyData": mentionDoc(outsiderID, adminOutsiderID),
	}, nil); code != http.StatusCreated {
		t.Fatalf("create privDoc comment: %d %s", code, body)
	}
	if got := countDocNotifications(outsiderID, privDoc.ID); got != 0 {
		t.Fatalf("outsider received comment mention on private doc")
	}
	if got := countDocNotifications(adminOutsiderID, privDoc.ID); got != 0 {
		t.Fatalf("adminOutsider received comment mention on private doc")
	}

	// 3. Body mention on private-team-linked doc: adminOutsider & outsider get ZERO.
	if code, body := f.call(t, "admin", http.MethodPatch, "/api/documents/"+linkedDoc.ID, map[string]any{
		"content":     "Ping linked",
		"contentData": mentionDoc(outsiderID, adminOutsiderID, privMemberID),
	}, nil); code != http.StatusOK {
		t.Fatalf("patch linkedDoc mention: %d %s", code, body)
	}
	if got := countDocNotifications(privMemberID, linkedDoc.ID); got == 0 {
		t.Fatalf("expected privateMember to receive linked private document mention")
	}
	if got := countDocNotifications(outsiderID, linkedDoc.ID); got != 0 {
		t.Fatalf("outsider received notification for private-team-linked doc")
	}
	if got := countDocNotifications(adminOutsiderID, linkedDoc.ID); got != 0 {
		t.Fatalf("adminOutsider received notification for private-team-linked doc")
	}

	// 4. Immediately revoke privateMember from childTeam & privateTeam after cache warm, then mention them in a comment.
	beforeCount := countDocNotifications(privMemberID, privDoc.ID)
	if err := f.repo.SetTeamMembership(ctx, f.workspaceID, f.childTeam, privMemberID, "", false); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.SetTeamMembership(ctx, f.workspaceID, f.privateTeam, privMemberID, "", false); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, "admin", http.MethodPost, "/api/documents/"+privDoc.ID+"/comments", map[string]any{
		"body":     "Post-revocation ping",
		"bodyData": mentionDoc(privMemberID),
	}, nil); code != http.StatusCreated {
		t.Fatalf("post-revocation comment: %d %s", code, body)
	}
	afterCount := countDocNotifications(privMemberID, privDoc.ID)
	if afterCount != beforeCount {
		t.Fatalf("revoked member received new private document comment mention notification: before=%d after=%d", beforeCount, afterCount)
	}
	// Also verify no new comment-mention notification exists for revoked member.
	data := f.repo.Bootstrap()
	if slices.ContainsFunc(data.Notifications, func(item domain.Notification) bool {
		return item.RecipientID == privMemberID && item.SourceID == privDoc.ID && item.Type == notificationDocumentCommentMention
	}) {
		t.Fatalf("revoked member received documentCommentMention notification after team removal")
	}
}
