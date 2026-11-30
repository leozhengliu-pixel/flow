package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDocumentDetailAndTeamSettingsSQLBudget(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	db := newScaleDatabase(t)
	seed, found := db.repo.BootstrapFor(db.key)
	if !found {
		t.Fatal("workspace fixture missing")
	}
	owner := seed.Viewer
	member := db.users[slices.IndexFunc(db.users, func(user domain.User) bool { return user.ID != owner.ID })]
	_, token, err := db.repo.Login(t.Context(), member.Email, scalePassword)
	if err != nil {
		t.Fatal(err)
	}
	const teamID, docID, previousSlug = "budget-team", "budget-document", "budget-previous-slug"
	const privateTeamID = "budget-parent-0/private"
	const issueTemplateID, hiddenIssueTemplateID, hiddenProjectTemplateID = "budget-issue-template", "budget-hidden-issue-template", "budget-hidden-project-template"
	if err := db.repo.MutateWorkspace(t.Context(), db.key, "test.document_team_budget", "", nil, func(data *domain.Bootstrap) error {
		parent := ""
		for i := range 10 {
			id := fmt.Sprintf("budget-parent-%d", i)
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("BP%d", i)})
			data.TeamSettings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: parent, InheritIssueEstimation: parent != "", EstimateType: "fibonacci"}
			parent = id
		}
		data.Teams = append(data.Teams, domain.Team{ID: teamID, Key: "BDG"}, domain.Team{ID: privateTeamID, Key: "BPR", Private: true})
		data.TeamSettings[teamID] = domain.TeamSettings{
			TeamID: teamID, ParentTeamID: parent, InheritIssueEstimation: true, Description: "original",
			DefaultIssueTemplateForMembersID: issueTemplateID, DefaultIssueTemplateForNonMembersID: hiddenIssueTemplateID,
			DefaultProjectTemplateID: hiddenProjectTemplateID,
		}
		data.IssueTemplates = append(data.IssueTemplates,
			domain.IssueTemplate{ID: issueTemplateID, TeamID: teamID, Name: "Visible issue template"},
			domain.IssueTemplate{ID: hiddenIssueTemplateID, VisibilityTeamID: privateTeamID, Name: "Private issue template"},
		)
		data.ProjectTemplates = append(data.ProjectTemplates, domain.ProjectTemplate{ID: hiddenProjectTemplateID, TeamIDs: []string{privateTeamID}, Name: "Private project template"})
		now := time.Now().UTC()
		data.Documents = append(data.Documents,
			domain.Document{ID: "budget-secret", SlugID: previousSlug, TeamIDs: []string{privateTeamID}, Creator: owner},
			domain.Document{ID: docID, SlugID: "budget-current-000000000052", PreviousSlugIDs: []string{previousSlug}, Title: "Selected", Content: "selected body", Creator: owner,
				Permissions: []domain.DocumentPermission{{SubjectType: "workspace", Role: "viewer"}},
				Revisions:   []domain.DocumentRevision{{ID: "budget-revision", Content: "historical body", CreatedAt: now}}},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.SetTeamMembership(t.Context(), db.workspaceID, "budget-parent-0", member.ID, "owner", true); err != nil {
		t.Fatal(err)
	}

	for _, size := range []string{"small", "enlarged"} {
		t.Run(size, func(t *testing.T) {
			if size == "enlarged" {
				// The bounded view wrote to the same database. Refresh the legacy
				// copy before measuring a patch without a write conflict.
				if err := db.repo.ReloadWorkspace(t.Context(), db.key); err != nil {
					t.Fatal(err)
				}
				if err := db.repo.MutateWorkspace(t.Context(), db.key, "test.document_team_noise", "", nil, func(data *domain.Bootstrap) error {
					body := strings.Repeat("unrelated fixture content ", 256)
					for i := range 100 {
						id := fmt.Sprintf("budget-noise-%d", i)
						data.Documents = append(data.Documents, domain.Document{ID: id, Content: body, Creator: owner})
						data.Projects = append(data.Projects, domain.Project{ID: id, Description: body})
						data.IssueTemplates = append(data.IssueTemplates, domain.IssueTemplate{ID: id, Body: body})
						data.UserSettings[id] = domain.UserSettings{UserID: id, AgentInstructions: body}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			for _, mode := range []string{"off", "on"} {
				t.Run(mode, func(t *testing.T) {
					repo := db.repo
					if mode == "on" {
						if err := db.repo.ReloadWorkspace(t.Context(), db.key); err != nil {
							t.Fatal(err)
						}
						var err error
						repo, err = db.repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), db.key)
						if err != nil {
							t.Fatal(err)
						}
					}
					service := &server{store: repo, uploadPath: t.TempDir()}
					handler := newHandler(service)
					// Measure request work without asynchronous event deliveries.
					<-service.backgroundWork().stop()
					detailPath := "/api/documents/" + previousSlug
					teamPath := "/api/teams/" + teamID + "/settings"
					read := func(path string, document bool, status int) *httptest.ResponseRecorder {
						t.Helper()
						return observeDocumentTeamRequest(t, service, handler, db.key, token, http.MethodGet, path, "", status, document)
					}
					doc := decodeSettingsRead[domain.Document](t, read(detailPath, true, http.StatusOK))
					if doc.ID != docID || doc.Content != "selected body" || len(doc.Revisions) != 1 || doc.Revisions[0].Content != "historical body" {
						t.Fatal("detail did not return the visible document and its history")
					}
					summary := decodeSettingsRead[scaleDocumentSummary](t, read("/api/documents/stale-000000000052?history=summary", true, http.StatusOK))
					if summary.ID != docID || summary.Content != "selected body" || len(summary.Revisions) != 1 || !summary.Revisions[0].BodyOmitted {
						t.Fatal("summary did not return the current body and revision headers")
					}
					read("/api/documents/budget-secret", true, http.StatusNotFound)
					settings := decodeSettingsRead[domain.TeamSettings](t, read(teamPath, false, http.StatusOK))
					if settings.TeamID != teamID || settings.EstimateType != "fibonacci" {
						t.Fatal("settings did not preserve inheritance")
					}
					if settings.DefaultIssueTemplateForMembersID != issueTemplateID || settings.DefaultIssueTemplateForNonMembersID != "" || settings.DefaultProjectTemplateID != "" {
						t.Fatal("settings did not filter default templates by visibility")
					}
					observeDocumentTeamRequest(t, service, handler, db.key, token, http.MethodHead, teamPath, "", http.StatusOK, false)
					observeDocumentTeamRequest(t, service, handler, db.key, token, http.MethodPatch, "/api/teams/budget-parent-0%2Fprivate/settings", `{"description":"denied"}`, http.StatusForbidden, false)
					description := size + "-" + mode
					patch := fmt.Sprintf(`{"description":%q}`, description)
					observeDocumentTeamRequest(t, service, handler, db.key, token, http.MethodPatch, teamPath, patch, http.StatusOK, false)
					settings = decodeSettingsRead[domain.TeamSettings](t, read(teamPath, false, http.StatusOK))
					if settings.Description != description {
						t.Fatal("team patch was not published")
					}
				})
			}
		})
	}
}

func observeDocumentTeamRequest(t *testing.T, s *server, handler http.Handler, workspace, session, method, path, body string, status int, document bool) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	request.Header.Set("X-Workspace-Key", workspace)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	statements, memberships, writerMemberships, workspaceRoles := 0, 0, 0, 0
	patch := method == http.MethodPatch && status == http.StatusOK
	request = request.WithContext(store.WithSQLStatementObserver(request.Context(), func(query string) {
		statements++
		compact := strings.Join(strings.Fields(query), " ")
		switch {
		case patch && strings.Contains(compact, "FROM team_memberships WHERE workspace_id=? AND user_id=? AND team_id IN (") &&
			strings.Contains(compact, "FROM workspace_memberships WHERE workspace_id=? AND user_id=?"):
			writerMemberships++
		case strings.Contains(compact, "FROM team_memberships WHERE workspace_id=? AND user_id=?"):
			memberships++
		case document && strings.Contains(compact, "LEFT JOIN team_memberships t ON"):
			memberships++
		case strings.Contains(compact, "FROM workspace_memberships WHERE workspace_id=? AND user_id=?"):
			workspaceRoles++
		case strings.Contains(compact, "FROM auth_sessions WHERE token_hash=?"), strings.Contains(compact, "FROM auth_users WHERE id=?"),
			strings.Contains(compact, "FROM auth_session_security WHERE token_hash=?"), strings.Contains(compact, "r.field='identityProviders'"):
		case document && (strings.Contains(compact, "FROM workspace_states CROSS JOIN record_journal_mode") || strings.Contains(compact, "FROM team_default_favorites d")):
		case patch && teamSettingsPatchStatement(compact):
		default:
			t.Errorf("%s %s accessed unrelated SQL: %s", method, path, compact)
		}
	}))
	clones, decodes, work := store.WorkspaceMetadataClonesForTesting(), s.store.WorkspaceMetadataDecodes(), s.store.MetadataWorkUsedForTesting()
	projection, coldProjection := s.projectionGate.served.Load(), s.coldGate().served.Load()
	coldSlots := store.ColdSlotAcquisitionsForTesting()
	coldFields := store.ColdDecodeCacheStatsForTesting()["fieldDecodes"]
	_, fullPublications, _ := store.ColdPublishCountsForTesting()
	publicationFields := store.ColdPublishFieldPlansForTesting()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	if w.Code != status {
		t.Fatalf("%s %s returned %d, want %d", method, path, w.Code, status)
	}
	budget := 7 // Cookie authentication, sign-in policy, workspace role and team grants.
	if document {
		budget += 3 // Installed generation and epoch checks, selected default favorite.
	}
	wantColdSlots := int64(0)
	wantWriterMemberships := 0
	if patch {
		budget, wantWriterMemberships = 24, 1 // Includes the writer's scoped role and grant check, changed records and event.
		if s.store.BoundedMetadataEnabled() {
			budget = 48 // Includes publication of the team and settings changes.
			wantColdSlots = 1
		}
	}
	if statements > budget || memberships != 1 || workspaceRoles != 1 || writerMemberships != wantWriterMemberships {
		t.Errorf("%s %s used %d statements (budget %d), %d workspace roles (want 1), %d team grants queries (want 1) and %d scoped writer checks (want %d)", method, path, statements, budget, workspaceRoles, memberships, writerMemberships, wantWriterMemberships)
	}
	if clones, decodes, workDelta := store.WorkspaceMetadataClonesForTesting()-clones, s.store.WorkspaceMetadataDecodes()-decodes, s.store.MetadataWorkUsedForTesting()-work; clones != 0 || decodes != 0 || workDelta != 0 {
		t.Errorf("%s %s changed workspace cost counters: clones=%d full decodes=%d work=%d", method, path, clones, decodes, workDelta)
	}
	if s.projectionGate.served.Load() != projection || s.coldGate().served.Load() != coldProjection {
		t.Errorf("%s %s acquired a workspace projection slot", method, path)
	}
	if got := store.ColdSlotAcquisitionsForTesting() - coldSlots; got != wantColdSlots {
		t.Errorf("%s %s acquired %d COLD slots, want %d", method, path, got, wantColdSlots)
	}
	if got := store.ColdDecodeCacheStatsForTesting()["fieldDecodes"] - coldFields; got > 9*wantColdSlots {
		t.Errorf("%s %s decoded %d COLD fields, want at most %d", method, path, got, 9*wantColdSlots)
	}
	if _, full, _ := store.ColdPublishCountsForTesting(); full != fullPublications {
		t.Errorf("%s %s republished the workspace in full", method, path)
	}
	for field, counts := range store.ColdPublishFieldPlansForTesting() {
		if counts != publicationFields[field] && !slices.Contains([]string{"teams", "teamSettings", "cycleSettings"}, field) {
			t.Errorf("%s %s republished unrelated field %s", method, path, field)
		}
	}
	return w
}

func teamSettingsPatchStatement(query string) bool {
	for _, prefix := range []string{
		"SELECT payload FROM chat_integrations WHERE workspace_key=? LIMIT 2",
		"SELECT json_extract(data, '$._flowCollections.teamSettings')",
		"SELECT json_extract(data, '$._flowCollections.teams')",
		"SELECT record_key,data,collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key IN",
		"SELECT collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?",
		"INSERT INTO workspace_metadata_records(",
		"UPDATE workspace_event_seq SET head=head+1 WHERE workspace_id=?",
		"SELECT head FROM workspace_event_seq WHERE workspace_id=?",
		"INSERT INTO domain_events(",
		"INSERT INTO account_state(",
		"INSERT INTO record_journal_commit_v3(",
		"SELECT workspace_id,(SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions",
		"SELECT enabled,capturing,generation FROM record_journal_mode WHERE id=1",
		"SELECT LENGTH(CAST(data AS BLOB)),CASE WHEN LENGTH(CAST(data AS BLOB))<=? THEN data ELSE NULL END FROM workspace_states",
		"SELECT r.field,r.record_key,r.collection_order,COALESCE(v.version,-1)",
		"SELECT LENGTH(CAST(data AS BLOB)),CASE WHEN LENGTH(CAST(data AS BLOB))<=? THEN CAST(data AS BLOB) ELSE NULL END FROM workspace_metadata_records",
		"SELECT field FROM workspace_metadata_records WHERE workspace_key=? AND NOT (field IN",
		"SELECT MAX(LENGTH(CAST(record_key AS BLOB))) FROM workspace_metadata_records WHERE workspace_key=? AND field=?",
		"SELECT record_key,collection_order,LENGTH(CAST(data AS BLOB))",
		"SELECT record_key,CASE WHEN typeof(record_key)='blob' THEN 1 ELSE 0 END,CASE WHEN LENGTH(CAST(data AS BLOB))<=? THEN data END FROM workspace_metadata_records",
		"SELECT COALESCE(MAX(head),0) FROM workspace_record_journal_heads WHERE workspace_id=?",
	} {
		if strings.HasPrefix(query, prefix) {
			return true
		}
	}
	return false
}
