package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

const previewIssueCount = 300

// The SQL observer sees bindings, not result sets. Count each verified fixture
// collection once per workspace, including metadata copied from installed data.
type previewReads struct {
	issues, content, projects, documents int
}

func (p *previewReads) observe(query string, args []any) {
	switch {
	case strings.Contains(query, "FROM issue_records WHERE workspace_key=? ORDER BY"):
		p.issues = previewIssueCount
	case strings.Contains(query, "FROM workspace_content_records WHERE workspace_key=? AND kind=? ORDER BY"):
		if slices.Contains(args, any("comment")) {
			p.content = previewIssueCount
		}
	case strings.Contains(query, " workspace_metadata_records "):
		if slices.Contains(args, any("projects")) {
			p.projects = 1
		}
		if slices.Contains(args, any("documents")) {
			p.documents = 1
		}
	}
}

func TestInviteLinkPreviewReadsNoRecords(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	peer := openScaleServerTestStore(t, config)
	peer.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	resources := platformDatabaseFixtureScaleTrackResources(t, writer)
	owner := (&scaleDatabase{repo: writer}).register(t, "Preview owner")
	resources.users = append(resources.users, owner)
	suspended := domain.User{ID: "suspended", Email: "suspended@example.test"}
	prefix := idgen.New("preview-")
	keys := []string{prefix + "-a", prefix + "-b"}
	tokens := []string{prefix + "-disabled", prefix + "-enabled"}
	for i, key := range keys {
		_, err := writer.CreateWorkspaceWith(store.ContextWithActor(t.Context(), owner), "Preview", key, "us", func(data *domain.Bootstrap) error {
			now, team := data.Workspace.CreatedAt, data.Teams[0]
			data.WorkspaceInviteLink = &domain.WorkspaceInviteLink{Token: tokens[i], Enabled: i == 1}
			data.WorkspaceSettings.InviteLinksEnabled = true
			data.WorkspaceSettings.GoogleAuthEnabled = true
			data.WorkspaceSettings.EmailAuthEnabled = true
			data.Members = []domain.WorkspaceMember{
				{User: owner, Role: "owner", Status: "active", JoinedAt: now},
				{User: suspended, Role: "member", Status: "suspended", JoinedAt: now},
			}
			// A complete directory can exceed a point selection's record limit.
			for n := range store.MetadataRecordBatchMaxKeys {
				u := domain.User{ID: fmt.Sprintf("extra-%d", n)}
				data.Members = append(data.Members, domain.WorkspaceMember{User: u, Role: "member", Status: "active", JoinedAt: now})
			}
			data.Projects = []domain.Project{{ID: key + "-project", Name: "Plan", TeamIDs: []string{team.ID}}}
			data.Documents = []domain.Document{{ID: key + "-doc", Title: "Notes", Creator: owner, TeamIDs: []string{team.ID}}}
			for n := 1; n <= previewIssueCount; n++ {
				id := fmt.Sprintf("%s-%d", key, n)
				data.Issues = append(data.Issues, domain.Issue{ID: id, Number: n, Identifier: fmt.Sprintf("%s-%d", team.Key, n), Title: id, Creator: owner, Team: team, State: data.States[0], CreatedAt: now, UpdatedAt: now})
				data.Comments[id] = []domain.Comment{{ID: "comment-" + id, Body: id, User: owner, CreatedAt: now}}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		resources.workspaces = append(resources.workspaces, key)
	}
	view, err := writer.BoundedMetadataViewForWorkspacesForTesting(t.Context(), keys...)
	if err != nil {
		t.Fatal(err)
	}
	var workspace domain.Workspace
	var controls [2]previewReads
	for i, key := range keys {
		control := &controls[i]
		var accessor string
		view.SetSkeletalReadObserverForTesting(func(name string) { accessor = name })
		data, ok := view.BootstrapForContext(store.WithSQLStatementArgsObserverForTesting(t.Context(), control.observe), key)
		view.SetSkeletalReadObserverForTesting(nil)
		if !ok || accessor != "BootstrapFor" || control.issues != previewIssueCount || control.content != previewIssueCount ||
			len(data.Issues) != previewIssueCount || len(data.Projects) != 1 || len(data.Documents) != 1 {
			t.Fatalf("incomplete bootstrap control for %s: %+v", key, control)
		}
		for _, issue := range data.Issues {
			if len(data.Comments[issue.ID]) != 1 {
				t.Fatal("missing fixture comment")
			}
		}
		control.projects, control.documents = len(data.Projects), len(data.Documents)
		workspace = data.Workspace
	}

	check := func(t *testing.T, ctx context.Context, svc *server, token string, status int, member bool) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/invite-links/preview/"+token, nil)
		req.SetPathValue("token", token)
		w := httptest.NewRecorder()
		svc.inviteLinkPreview(w, req)
		var want any = map[string]string{"error": "This invite link is invalid or has expired"}
		if status == http.StatusOK {
			want = inviteLinkPreview{Token: token, Workspace: workspace, AllowedAuthServices: []string{"google", "email"}, AlreadyMember: member}
		}
		if status == http.StatusServiceUnavailable {
			want = map[string]string{"error": databaseUnavailableMessage}
			if w.Header().Get("Retry-After") == "" {
				t.Error("missing Retry-After")
			}
		}
		body, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("HTTP %d %s", w.Code, w.Body.String())
		if w.Code != status || w.Body.String() != string(body)+"\n" {
			t.Errorf("want HTTP %d %s", status, body)
		}
	}
	for _, tc := range []struct {
		name, token string
		user        domain.User
		dev         bool
		status      int
		member      bool
	}{
		{"anonymous", tokens[1], domain.User{}, false, http.StatusOK, false},
		{"wrong", "missing", owner, false, http.StatusNotFound, false},
		{"disabled", tokens[0], owner, false, http.StatusNotFound, false},
		{"id", tokens[1], domain.User{ID: owner.ID, Email: "other@example.test"}, false, http.StatusOK, true},
		{"email", tokens[1], domain.User{ID: "other", Email: strings.ToUpper(owner.Email)}, false, http.StatusOK, true},
		{"suspended", tokens[1], suspended, false, http.StatusOK, false},
		{"development", tokens[1], domain.User{}, true, http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads [2]previewReads
			ctx := context.WithValue(t.Context(), authUserContextKey{}, tc.user)
			ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
				for i, key := range keys {
					if slices.Contains(args, any(key)) {
						reads[i].observe(query, args)
						if strings.Contains(query, " issue_records ") || strings.Contains(query, " workspace_content_records ") {
							t.Errorf("unexpected record statement: %s", query)
						}
					}
				}
			})
			// BootstrapFor starts a background context. The installed accessor
			// observer still sees each full read in the isolated view's key order.
			full, directories := 0, 0
			view.SetSkeletalReadObserverForTesting(func(accessor string) {
				switch accessor {
				case "BootstrapFor":
					if full >= len(controls) {
						t.Error("repeated bootstrap")
						return
					}
					reads[full] = controls[full]
					full++
				case "WorkspaceMetadata", "WorkspaceMetadataFields(projects)", "WorkspaceMetadataFields(documents)":
					t.Errorf("unexpected %s", accessor)
				case "WorkspaceMetadataFields(members)", "WorkspaceMetadataFields(users)":
					directories++
				}
			})
			defer view.SetSkeletalReadObserverForTesting(nil)
			check(t, ctx, &server{store: view, authDisabled: tc.dev}, tc.token, tc.status, tc.member)
			total := previewReads{}
			for _, p := range reads {
				total.issues += p.issues
				total.content += p.content
				total.projects += p.projects
				total.documents += p.documents
			}
			t.Logf("distinct rows %+v", total)
			if total != (previewReads{}) {
				t.Errorf("preview read %+v", total)
			}
			if directories > 1 || directories > 0 && (tc.status != http.StatusOK || tc.user.ID == "" && !tc.dev) {
				t.Errorf("read %d member directories", directories)
			}
		})
	}
	t.Run("member directory unavailable", func(t *testing.T) {
		view.SetLegacyViewQueueForTesting(0, time.Minute)
		defer view.HoldLegacyViewLaneForTesting()()
		ctx, refused, end := store.WithLegacyViewBusyRecorder(t.Context())
		defer end()
		check(t, context.WithValue(ctx, authUserContextKey{}, owner), &server{store: view}, tokens[1], http.StatusServiceUnavailable, false)
		if !refused() {
			t.Error("expected a refused directory read")
		}
	})
	t.Run("peer and pending installation", func(t *testing.T) {
		svc := &server{store: peer}
		check(t, t.Context(), svc, tokens[1], http.StatusOK, false)
		for i, key := range keys {
			if err := peer.WithdrawInstalledWorkspaceForTesting(key); err != nil {
				t.Fatal(err)
			}
			check(t, t.Context(), svc, tokens[1], []int{http.StatusOK, http.StatusServiceUnavailable}[i], false)
		}
	})
}
