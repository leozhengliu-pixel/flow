package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestAuthorizationJournalRefusalCause(t *testing.T) {
	for _, test := range []struct {
		err   error
		cause string
	}{
		{store.ErrRecordJournalCoverage, "journal_coverage"},
		{store.ErrRecordJournalUnavailable, "journal_unavailable"},
	} {
		t.Run(test.cause, func(t *testing.T) {
			logs := captureServerLogs(t)
			err := fmt.Errorf("authorization: %w", test.err)
			if got := directoryRefusalCause(err); got != test.cause {
				t.Errorf("directory cause = %q, want %q", got, test.cause)
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/users", nil)
			apiErrorEnvelope(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeAuthorizationReadFailure(w, r, err)
			})).ServeHTTP(w, r)
			if !strings.Contains(logs.String(), "cause="+test.cause) {
				t.Errorf("missing authorization cause %q", test.cause)
			}
			body := decodeErrorBody(t, w)
			if w.Code != http.StatusInternalServerError || w.Header().Get("Retry-After") != "" || body["code"] != apiErrorInternal || body["error"] != internalErrorMessage {
				t.Fatalf("response = %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestDirectoryRefusalCause(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, test := range []struct {
		cause string
		write http.HandlerFunc
	}{
		{"work_budget", func(w http.ResponseWriter, r *http.Request) { publicDirectoryError(w, r, store.ErrMetadataWorkBudget) }},
		{"deadline", func(w http.ResponseWriter, r *http.Request) { publicDirectoryError(w, r, context.DeadlineExceeded) }},
		{"resource_access_changed", func(w http.ResponseWriter, r *http.Request) {
			publicDirectoryError(w, r, store.ErrResourceAccessChanged)
		}},
		{"database_unavailable", func(w http.ResponseWriter, _ *http.Request) {
			writeStoreReadUnavailable(w, store.ErrDatabaseUnavailable)
		}},
		{"page_budget", func(w http.ResponseWriter, r *http.Request) {
			writeAuthorizationReadFailure(w, r, store.ErrMetadataPageBudget)
		}},
		{"projection_admission", func(w http.ResponseWriter, r *http.Request) {
			*r = *r.WithContext(context.WithValue(r.Context(), projectionHoldKey{}, &projectionHold{retryAfter: time.Second}))
			writeResourceAuthorizationFailure(w, r)
		}},
	} {
		t.Run(test.cause, func(t *testing.T) {
			logs.Reset()
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/users?first=25", nil)
			apiErrorEnvelope(test.write).ServeHTTP(w, r)
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
				t.Fatalf("refusal = %d %s", w.Code, w.Body.String())
			}
			var found int
			for line := range bytes.SplitSeq(bytes.TrimSpace(logs.Bytes()), []byte{'\n'}) {
				var entry struct{ Msg, Cause, Route string }
				if err := json.Unmarshal(line, &entry); err != nil {
					t.Fatal(err)
				}
				if entry.Msg == "directory read refused" {
					found++
					if entry.Cause != test.cause || entry.Route != r.URL.Path {
						t.Fatalf("refusal event = %+v", entry)
					}
				}
			}
			if found != 1 {
				t.Fatalf("got %d directory refusal events", found)
			}
		})
	}
}

func TestDirectoryWorkflowFamilySeek(t *testing.T) {
	var all []directoryPageItem[store.DirectoryStateHeader]
	families := workflowDirectoryFamilies{headers: map[string][]store.DirectoryStateHeader{}}
	occurrences := map[string]int{}
	for index := range 3 {
		team := fmt.Sprintf("team-%d", index)
		families.sequence = append(families.sequence, team)
		for id := 1000; id > 0; id-- {
			header := store.DirectoryStateHeader{State: domain.WorkflowState{
				ID: fmt.Sprintf("%04d", id), TeamID: team,
			}}
			count := 1
			if id == 500 && index == 1 {
				count = 2
			}
			for i := range count {
				header.State.Position = float64(i)
				families.headers[team] = append(families.headers[team], header)
				occurrences[header.State.ID]++
				all = append(all, directoryPageItem[store.DirectoryStateHeader]{pageKey{ID: header.State.ID, Occurrence: occurrences[header.State.ID]}, header})
			}
		}
	}
	key := func(item directoryPageItem[store.DirectoryStateHeader]) pageKey { return item.key }
	for _, boundary := range []pageKey{{}, {ID: "0500"}, {ID: "0500", Occurrence: 2}, {ID: "0500", Occurrence: 3}, {ID: "0500", Occurrence: 5}, {ID: "1001"}, {ID: "0000"}} {
		for _, backward := range []bool{false, true} {
			for _, before := range []bool{false, true} {
				args := pageArgs{Size: 7, Backward: backward, OrderBy: "createdAt"}
				if boundary.ID != "" {
					cursor, err := decodePageCursor(boundary.cursor(args.OrderBy), args.OrderBy)
					if err != nil {
						t.Fatal(err)
					}
					if before {
						args.Before = cursor
					} else {
						args.After = cursor
					}
				}
				want := paginateConnection(all, key, args)
				page := directoryPage[store.DirectoryStateHeader]{args: args}
				examined := 0
				if err := families.addPage(t.Context(), &page, &examined); err != nil {
					t.Fatal(err)
				}
				if examined > len(families.sequence)*(args.Size+50) {
					t.Fatalf("examined %d of %d states for a %d-node page", examined, len(all), args.Size)
				}
				if !reflect.DeepEqual(want.PageInfo, page.info()) || !slices.EqualFunc(want.Nodes, page.items, func(a, b directoryPageItem[store.DirectoryStateHeader]) bool {
					return reflect.DeepEqual(a.value, b.value)
				}) {
					t.Fatalf("cursor=%+v backward=%t before=%t returned a different page\nwant %+v\ngot %+v", boundary, backward, before, want.Nodes, page.items)
				}
			}
		}
	}
}

// publicDirectoryRoutes are the team, user and workflow-state directories
// with the queries each comparison sends: filters, archive switches, both
// pagination directions and the orderings they accept.
var publicDirectoryRoutes = []struct {
	pattern string
	path    string
	handler func(*server) http.HandlerFunc
}{
	{"GET /api/teams", "/api/teams", func(s *server) http.HandlerFunc { return s.listTeamsConnection }},
	{"GET /api/users", "/api/users", func(s *server) http.HandlerFunc { return s.listUsersConnection }},
	{"GET /api/workflow-states", "/api/workflow-states", func(s *server) http.HandlerFunc { return s.listWorkflowStatesConnection }},
}

// seedPublicDirectory adds workflow states with sub-team inheritance, a team
// parent, an archived team and a retired team to the policy fixture.
func seedPublicDirectory(t *testing.T, f policyDifferentialFixture, prefix string) (private, child string) {
	t.Helper()
	at := time.Date(2025, 4, 5, 6, 7, 8, 9, time.UTC)
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "public_directory.fixture", "", nil, func(data *domain.Bootstrap) error {
		for _, team := range data.Teams {
			switch {
			case strings.HasPrefix(team.ID, "m2-private-"):
				private = team.ID
			case strings.HasPrefix(team.ID, "m2-child-"):
				child = team.ID
			}
		}
		for i := range data.Teams {
			if data.Teams[i].ID == f.public {
				data.Teams[i].Name = "Public directory team"
			}
		}
		settings := data.TeamSettings[child]
		settings.InheritWorkflowStatuses = true
		data.TeamSettings[child] = settings
		if data.TeamParents == nil {
			data.TeamParents = map[string]string{}
		}
		data.TeamParents[child] = private
		data.Teams = append(data.Teams,
			domain.Team{ID: prefix + "archived", Key: prefix + "archived", Name: "Archived team", ArchivedAt: &at, CreatedAt: &at},
			domain.Team{ID: prefix + "retired", Key: prefix + "retired", Name: "Retired team", RetiredAt: &at, UpdatedAt: &at},
		)
		for index, team := range []string{f.public, private, child} {
			for position, kind := range []string{"backlog", "started", "completed"} {
				data.States = append(data.States, domain.WorkflowState{
					ID: fmt.Sprintf("%s%d-%s", prefix, index, kind), TeamID: team, Name: strings.ToUpper(kind[:1]) + kind[1:],
					Color: "#123456", Type: kind, Position: float64(3 - position),
				})
			}
		}
		// A child state is shadowed by inheritance; equal positions order by name.
		data.States = append(data.States, domain.WorkflowState{ID: prefix + "tie", TeamID: f.public, Name: "Another", Type: "started", Position: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if private == "" || child == "" {
		t.Fatal("policy fixture has no private or child team")
	}
	guest := f.principals[3].user.ID
	if err := f.repository.SetTeamMembership(t.Context(), f.data.Workspace.ID, child, guest, "member", true); err != nil {
		t.Fatal(err)
	}
	return private, child
}

func publicDirectoryQueries(path, public, private, child string) []string {
	switch path {
	case "/api/teams":
		return []string{"", "includeArchived=true", "first=2", "last=2&orderBy=updatedAt", "filter=" + url.QueryEscape(`{"private":{"eq":true}}`), "filter=" + url.QueryEscape(`{"parent":{"id":{"eq":"`+private+`"}}}`), "first=0"}
	case "/api/users":
		return []string{"", "includeDisabled=true", "first=2", "last=1", "first=250", "filter=" + url.QueryEscape(`{"isMe":{"eq":true}}`), "filter=" + url.QueryEscape(`{"admin":{"eq":true}}`), "filter=" + url.QueryEscape(`{"app":{"eq":true}}`), "filter=bad"}
	default:
		return []string{"", "teamId=" + child, "teamId=" + public + "," + private, "first=3", "last=2", "filter=" + url.QueryEscape(`{"type":{"eq":"started"}}`), "filter=" + url.QueryEscape(`{"team":{"name":{"eq":"Public directory team"}}}`), "orderBy=updatedAt"}
	}
}

func TestScalePublicDirectoryPageWalk(t *testing.T) {
	issueLabelDirectoryEnv(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	t.Run(config.Driver, func(t *testing.T) {
		f := setupPolicyDifferential(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("directory-walk-")
		private, child := seedPublicDirectory(t, f, prefix)
		repeatedTeam := prefix + "repeated-team"
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "public_directory.page_walk", "", nil, func(data *domain.Bootstrap) error {
			for index, parent := range []string{f.public, f.public, f.public, private, child} {
				id := fmt.Sprintf("%steam-%d", prefix, index)
				data.Teams = append(data.Teams, domain.Team{ID: id, Key: id, Name: id})
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: parent, InheritWorkflowStatuses: true}
				data.TeamParents[id] = parent
			}
			data.Teams = append(data.Teams, domain.Team{ID: repeatedTeam, Key: repeatedTeam, Name: "First team occurrence"})
			for index := range 8 {
				data.States = append(data.States, domain.WorkflowState{
					ID: fmt.Sprintf("zz-%sstate-%d", prefix, index), TeamID: f.public, Name: "Shared status", Type: "started", Position: float64(index),
				})
			}
			for index := range 26 {
				data.Labels = append(data.Labels, domain.IssueLabel{
					ID: fmt.Sprintf("%slabel-%02d", prefix, index), Scope: f.public, Name: "Directory label",
				})
			}
			data.Labels = append(data.Labels, domain.IssueLabel{ID: prefix + "label-02", Scope: private, Name: "Second label occurrence"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
			t.Fatal(err)
		}
		for _, test := range []struct {
			name, path, filter string
			principal          policyFixturePrincipal
			handler            func(*server) http.HandlerFunc
		}{
			{"workflow-states", "/api/workflow-states", "", f.principals[1], func(s *server) http.HandlerFunc { return s.listWorkflowStatesConnection }},
			{"filtered-states", "/api/workflow-states", `{"type":{"eq":"started"}}`, f.principals[2], func(s *server) http.HandlerFunc { return s.listWorkflowStatesConnection }},
			{"teams", "/api/teams", "", f.principals[2], func(s *server) http.HandlerFunc { return s.listTeamsConnection }},
			{"users", "/api/users", "", f.principals[3], func(s *server) http.HandlerFunc { return s.listUsersConnection }},
			{"filtered-users", "/api/users", `{"active":{"eq":true}}`, f.principals[1], func(s *server) http.HandlerFunc { return s.listUsersConnection }},
			{"issue-labels", "/api/issue-labels", "", f.principals[1], func(s *server) http.HandlerFunc { return s.listIssueLabelsConnection }},
		} {
			t.Run(test.name, func(t *testing.T) {
				serve := func(t *testing.T, source *store.SQLiteStore, size, bound, cursor string) connection[json.RawMessage] {
					t.Helper()
					query := url.Values{size: {bound}}
					if test.filter != "" {
						query.Set("filter", test.filter)
					}
					if cursor != "" {
						if size == "first" {
							query.Set("after", cursor)
						} else {
							query.Set("before", cursor)
						}
					}
					r := f.literalRequest(test.principal.user, nil, nil)
					r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, test.path, query.Encode()
					r, closeReads := beginRequestResourceReads(r)
					defer closeReads()
					w := httptest.NewRecorder()
					apiErrorEnvelope(test.handler(&server{store: source})).ServeHTTP(w, r)
					var page connection[json.RawMessage]
					if w.Code != http.StatusOK {
						t.Fatalf("query %s returned %d: %.300s", query, w.Code, w.Body.String())
					}
					if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
						t.Fatal(err)
					}
					return page
				}
				want := serve(t, repo, "first", "250", "")
				if want.PageInfo.HasNextPage || len(want.Nodes) < 2 || test.path == "/api/workflow-states" && len(want.Nodes) <= 25 {
					t.Fatalf("unpaged fixture returned %d rows, hasNextPage=%t", len(want.Nodes), want.PageInfo.HasNextPage)
				}
				for _, size := range []int{1, 2, 25} {
					for _, direction := range []string{"first", "last"} {
						t.Run(fmt.Sprintf("%s=%d", direction, size), func(t *testing.T) {
							cursor := ""
							var got []json.RawMessage
							for {
								page := serve(t, f.probe, direction, fmt.Sprint(size), cursor)
								if count := min(size, len(want.Nodes)-len(got)); len(page.Nodes) != count {
									t.Fatalf("page after %d rows has %d rows, want %d", len(got), len(page.Nodes), count)
								}
								info := page.PageInfo
								if direction == "first" {
									got = append(got, page.Nodes...)
								} else {
									got = append(page.Nodes, got...)
									info.HasNextPage, info.HasPreviousPage = info.HasPreviousPage, info.HasNextPage
									info.EndCursor = info.StartCursor
								}
								if info.HasPreviousPage != (cursor != "") || info.HasNextPage != (len(got) < len(want.Nodes)) || info.EndCursor == nil || *info.EndCursor == cursor {
									t.Fatalf("cursor or page flags after %d of %d rows: %+v", len(got), len(want.Nodes), page.PageInfo)
								}
								if !info.HasNextPage {
									break
								}
								cursor = *info.EndCursor
							}
							for index := range want.Nodes {
								if !bytes.Equal(got[index], want.Nodes[index]) {
									t.Fatalf("row %d differs from unpaged result\ngot  %s\nwant %s", index, got[index], want.Nodes[index])
								}
							}
						})
					}
				}
			})
		}
		t.Run("duplicate-inline-policy", func(t *testing.T) {
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "public_directory.page_walk", "", nil, func(data *domain.Bootstrap) error {
				data.Teams = append(data.Teams, domain.Team{ID: repeatedTeam, Key: repeatedTeam, Name: "Second team occurrence"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
				t.Fatal(err)
			}
			if err := repo.ReloadWorkspace(t.Context(), workspace); !errors.Is(err, store.ErrBoundedMetadataCoverage) {
				t.Fatalf("reload of the historical duplicate policy: %v", err)
			}
			reader := &scaleDatabase{config: config}
			rows := reader.query(t, "SELECT data FROM workspace_states WHERE workspace_key=?", workspace)
			defer reader.reader.Close()
			defer rows.Close()
			var raw []byte
			if !rows.Next() || rows.Scan(&raw) != nil {
				t.Fatal("historical inline policy missing")
			}
			var root struct {
				Teams []domain.Team
			}
			if err := json.Unmarshal(raw, &root); err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, team := range root.Teams {
				if team.ID == repeatedTeam {
					names = append(names, team.Name)
				}
			}
			if !slices.Equal(names, []string{"First team occurrence", "Second team occurrence"}) {
				t.Fatalf("rejected reload changed the historical team order: %v", names)
			}
		})
	})
}

// TestScalePublicDirectoryDifferential compares the team, user and workflow-state
// directories byte for byte across the owner store and its installed test view,
// across roles and credentials, with handoffs, refusals, cancellation,
// development mode and a reloaded source.
func TestScalePublicDirectoryDifferential(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("public-directory-")
		private, child := seedPublicDirectory(t, f, prefix)
		if _, err := repo.EnsureBuiltinApplication(t.Context(), workspace, true); err != nil {
			t.Fatalf("install built-in application: %v", err)
		}
		ctx, closeMembers := beginMetadataOutputReads(t.Context())
		t.Cleanup(closeMembers)
		members, err := repo.ListMembers(ctx, f.data.Workspace.ID)
		if err != nil {
			t.Fatalf("list members for the application principal: %v", err)
		}
		foundApp := false
		for _, member := range members {
			if member.User.BuiltinAgent {
				foundApp = true
				f.principals = append(f.principals, policyFixturePrincipal{"application", member.User})
				break
			}
		}
		if !foundApp {
			t.Fatal("built-in application missing from directory fixture")
		}
		type requestCase struct {
			name, workspace string
			user            domain.User
			key             *domain.APIKey
			development     bool
			handoff         bool
			cancelled       bool
			refused         bool
		}
		var cases []requestCase
		for _, principal := range f.principals {
			for _, credential := range []struct {
				name string
				key  *domain.APIKey
			}{
				{"session", nil},
				{"unrestricted", &domain.APIKey{ID: prefix + "all", Scopes: []string{"read"}}},
				{"selected-empty", &domain.APIKey{ID: prefix + "empty", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{}}},
				{"selected-child", &domain.APIKey{ID: prefix + "child", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{child}}},
				{"selected-set", &domain.APIKey{ID: prefix + "selected", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public, private}}},
				{"app", &domain.APIKey{ID: prefix + "app", Actor: "app", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}},
			} {
				cases = append(cases, requestCase{name: principal.name + "/" + credential.name, workspace: workspace, user: principal.user, key: credential.key})
			}
		}
		cases = append(cases,
			requestCase{name: "missing-workspace", workspace: prefix + "missing", user: f.data.Viewer},
			requestCase{name: "missing-binding", user: f.data.Viewer},
			requestCase{name: "projection-refused", workspace: workspace, user: f.data.Viewer, refused: true},
			requestCase{name: "existing-handoff", workspace: workspace, user: f.principals[3].user, handoff: true},
			requestCase{name: "canceled", workspace: workspace, user: f.data.Viewer, cancelled: true},
			requestCase{name: "development", workspace: workspace, user: f.principals[3].user, development: true},
			requestCase{name: "development-default", user: f.data.Viewer, development: true},
			requestCase{name: "development-canceled", workspace: workspace, user: f.data.Viewer, development: true, cancelled: true},
			requestCase{name: "development-missing", workspace: prefix + "missing", user: f.data.Viewer, development: true},
		)
		comparisons, nonempty := 0, 0
		for _, state := range []string{"warm", "reloaded"} {
			if state == "reloaded" {
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			for _, route := range publicDirectoryRoutes {
				for _, query := range publicDirectoryQueries(route.path, f.public, private, child) {
					for _, test := range cases {
						serve := func(selected *store.SQLiteStore, query string) *scalePublicResourceRecordWriter {
							service := &server{store: selected, authDisabled: test.development}
							r := f.literalRequest(test.user, test.key, nil)
							r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, route.path, query
							r.Header.Set("X-Workspace-Key", test.workspace)
							r.SetPathValue("workspaceKey", test.workspace)
							r.SetPathValue("workspace", test.workspace)
							if test.handoff {
								data, err := repo.PagedWorkspaceMetadata(workspaceFixtureContext(r.Context()), workspace, test.user.ID)
								if err != nil {
									t.Fatal(err)
								}
								for index := range data.Teams {
									data.Teams[index].Name = "Earlier handoff team"
								}
								for index := range data.Users {
									data.Users[index].Name = "Earlier handoff user"
								}
								for index := range data.States {
									data.States[index].Name = "Earlier handoff state"
								}
								handOffPagedMetadata(r, workspace, test.user.ID, data)
							}
							if test.cancelled {
								ctx, cancel := context.WithCancel(r.Context())
								cancel()
								r = r.WithContext(ctx)
							}
							if test.refused {
								r = r.WithContext(context.WithValue(r.Context(), projectionHoldKey{}, &projectionHold{gate: &metadataReadGate{}, retryAfter: time.Second}))
							}
							w := &scalePublicResourceRecordWriter{ResponseRecorder: httptest.NewRecorder(), repo: selected}
							route.handler(service)(w, r)
							return w
						}
						compare := func(query string) *scalePublicResourceRecordWriter {
							decodes := f.probe.WorkspaceMetadataDecodes()
							want, got := serve(repo, query), serve(f.probe, query)
							if got.Code != want.Code || got.Header().Get("Content-Type") != want.Header().Get("Content-Type") || got.Header().Get("Retry-After") != want.Header().Get("Retry-After") || got.Body.String() != want.Body.String() {
								t.Fatalf("directory state=%s route=%s query=%q case=%s\nlegacy=%d %s\nbounded=%d %s", state, route.path, query, test.name, want.Code, want.Body.String(), got.Code, got.Body.String())
							}
							if got.Code == http.StatusOK && !test.handoff && got.held == 0 {
								t.Fatalf("%s %s: directory output was released before encoding", route.path, test.name)
							}
							if f.probe.MetadataWorkUsedForTesting() != 0 || f.probe.WorkspaceMetadataDecodes() != decodes {
								t.Fatalf("%s %s: directory leaked work or decoded full metadata", route.path, test.name)
							}
							if got.Code == http.StatusOK && !strings.Contains(got.Body.String(), `"nodes":[]`) {
								nonempty++
							}
							comparisons++
							return got
						}
						got := compare(query)
						if got.Code == http.StatusOK && (strings.HasPrefix(query, "first=") || strings.HasPrefix(query, "last=")) {
							var page connection[json.RawMessage]
							if err := json.Unmarshal(got.Body.Bytes(), &page); err != nil {
								t.Fatal(err)
							}
							if page.PageInfo.StartCursor != nil && page.PageInfo.EndCursor != nil {
								compare(query + "&after=" + url.QueryEscape(*page.PageInfo.EndCursor))
								compare(query + "&before=" + url.QueryEscape(*page.PageInfo.StartCursor))
							}
						}
					}
				}
			}
		}
		if nonempty < comparisons/3 {
			t.Fatalf("only %d of %d comparisons returned nodes", nonempty, comparisons)
		}
		t.Logf("exact team/user/workflow-state directory comparisons=%d (with nodes %d)", comparisons, nonempty)
	}
}

// TestScalePublicDirectoryDevelopmentBeyondRecordBatch compares the
// development-mode directories with the legacy accessor byte for byte in a
// workspace whose teams, team settings and workflow states (sub-team
// inheritance included) together exceed one metadata record batch
// (store.MetadataRecordBatchMaxKeys): a directory reads whole collections,
// so the bounded reader must not answer 503 where the legacy one answers.
func TestScalePublicDirectoryDevelopmentBeyondRecordBatch(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("public-directory-batch-")
		_, child := seedPublicDirectory(t, f, prefix)
		const teams = store.MetadataRecordBatchMaxKeys/3 + 1
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "public_directory.batch", "", nil, func(data *domain.Bootstrap) error {
			for index := range teams {
				id := fmt.Sprintf("%steam-%03d", prefix, index)
				data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("B%03d", index), Name: "Batch team " + id})
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: f.public, InheritWorkflowStatuses: index%2 == 0}
				for position, kind := range []string{"backlog", "started", "completed"} {
					data.States = append(data.States, domain.WorkflowState{ID: id + "-" + kind, TeamID: id, Name: kind, Type: kind, Position: float64(position)})
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		comparisons := 0
		for _, state := range []string{"warm", "reloaded"} {
			if state == "reloaded" {
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			for _, route := range publicDirectoryRoutes {
				for _, query := range []string{"", "first=250", "includeArchived=true", "teamId=" + child} {
					for _, selected := range []string{workspace, ""} {
						serve := func(source *store.SQLiteStore) *scalePublicResourceRecordWriter {
							r := f.literalRequest(f.data.Viewer, nil, nil)
							r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, route.path, query
							r.Header.Set("X-Workspace-Key", selected)
							r.SetPathValue("workspaceKey", selected)
							r.SetPathValue("workspace", selected)
							w := &scalePublicResourceRecordWriter{ResponseRecorder: httptest.NewRecorder(), repo: source}
							route.handler(&server{store: source, authDisabled: true})(w, r)
							return w
						}
						decodes := f.probe.WorkspaceMetadataDecodes()
						want, got := serve(repo), serve(f.probe)
						if want.Code != http.StatusOK || got.Code != want.Code || got.Header().Get("Content-Type") != want.Header().Get("Content-Type") || got.Body.String() != want.Body.String() {
							t.Fatalf("development directory state=%s route=%s query=%q workspace=%q\nlegacy=%d %.300s\nbounded=%d %.300s", state, route.path, query, selected, want.Code, want.Body.String(), got.Code, got.Body.String())
						}
						if got.held == 0 {
							t.Fatalf("%s %q: directory output was released before encoding", route.path, query)
						}
						if f.probe.MetadataWorkUsedForTesting() != 0 || f.probe.WorkspaceMetadataDecodes() != decodes {
							t.Fatalf("%s %q: directory leaked work or decoded full metadata", route.path, query)
						}
						comparisons++
					}
				}
			}
		}
		t.Logf("exact development directory comparisons beyond one record batch=%d", comparisons)
	}
}

// TestScalePublicDirectoriesIgnoreLegacyViewLane serves the three
// directories in a large synthetic workspace through the production
// HOT/COLD route classifier while the legacy-view lane is held: they answer
// 200 at once, without a whole-workspace decode, refused wait or retained
// work, and their SQL statement count does not grow with the workspace.
func TestScalePublicDirectoriesIgnoreLegacyViewLane(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("public-directory-lane-")
		seedPublicDirectory(t, f, prefix)
		for _, route := range publicDirectoryRoutes {
			if !scaleRouteHot(route.pattern) {
				t.Fatalf("%s is classified %q, want hot", route.pattern, scaleRouteTemperature[route.pattern])
			}
		}
		service := &server{store: f.probe}
		mux := http.NewServeMux()
		for _, route := range publicDirectoryRoutes {
			mux.HandleFunc(route.pattern, route.handler(service))
		}
		handler := service.withColdMetadataRouteMux(mux, mux)
		const laneTimeout = 3 * time.Second
		f.probe.SetLegacyViewQueueForTesting(64, laneTimeout)
		t.Cleanup(func() { f.probe.SetLegacyViewQueueForTesting(64, 15*time.Second) })
		type measurement struct {
			statements int64
			elapsed    time.Duration
			allocated  uint64
		}
		measure := func(phase string) map[string]measurement {
			t.Helper()
			if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			release := f.probe.HoldLegacyViewLaneForTesting()
			defer release()
			refusals, decodes := store.LegacyViewRefusalsForTesting(), f.probe.WorkspaceMetadataDecodes()
			result := map[string]measurement{}
			for _, principal := range []policyFixturePrincipal{f.principals[0], f.principals[3], f.principals[4]} {
				for _, route := range publicDirectoryRoutes {
					var statements atomic.Int64
					r := f.literalRequest(principal.user, nil, nil)
					r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, route.path, "first=50"
					r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { statements.Add(1) }))
					if !service.resourceAllowedLegacy(r, workspace, principal.user.ID) {
						t.Fatalf("%s: directory membership rejected %s", route.path, principal.name)
					}
					if _, loaded := r.Context().Value(issueRequestAccessKey{}).(issueRequestAccess); loaded {
						t.Fatalf("%s: directory membership projected issue policy", route.path)
					}
					recorder := httptest.NewRecorder()
					elapsed, allocated, _ := measureRequest(func() { handler.ServeHTTP(recorder, r) })
					if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"pageInfo"`) {
						t.Fatalf("%s %s %s with the legacy-view lane held: %d after %v %.300s", phase, principal.name, route.path, recorder.Code, elapsed, recorder.Body.String())
					}
					if elapsed >= laneTimeout {
						t.Fatalf("%s %s %s waited %v with the legacy-view lane held", phase, principal.name, route.path, elapsed)
					}
					name := principal.name + " " + route.path
					result[name] = measurement{statements: statements.Load(), elapsed: elapsed, allocated: allocated}
					t.Logf("%s %-28s %-22s 200 in %8.1f ms, %3d SQL statements, %7.1f KB allocated", phase, principal.name, route.path, float64(elapsed.Microseconds())/1000, statements.Load(), float64(allocated)/1024)
				}
			}
			if store.LegacyViewRefusalsForTesting() != refusals || f.probe.WorkspaceMetadataDecodes() != decodes || f.probe.LegacyViewWaitingForTesting() != 0 {
				t.Fatalf("%s: a directory waited on or decoded the legacy view", phase)
			}
			if used := f.probe.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("%s: %d bytes of metadata work retained", phase, used)
			}
			return result
		}
		small := measure("small")
		// Grow every collection the directories do not read by orders of
		// magnitude, and the ones they do read by hundreds of records.
		const teams, batches, perBatch = 300, 3, 400
		body := strings.Repeat("unrelated synthetic body ", 240)
		for batch := range batches {
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "public_directory.scale", "", nil, func(data *domain.Bootstrap) error {
				if batch == 0 {
					for index := range teams {
						id := fmt.Sprintf("%steam-%04d", prefix, index)
						data.Teams = append(data.Teams, domain.Team{ID: id, Key: fmt.Sprintf("S%04d", index), Name: "Scale team " + id, Private: index%3 == 0})
						for _, kind := range []string{"backlog", "unstarted", "started", "completed", "canceled"} {
							data.States = append(data.States, domain.WorkflowState{ID: id + "-" + kind, TeamID: id, Name: kind, Type: kind, Position: float64(len(kind))})
						}
					}
				}
				for index := range perBatch {
					id := fmt.Sprintf("%s%d-%05d", prefix, batch, index)
					data.Projects = append(data.Projects, domain.Project{ID: id + "-project", Name: "Scale project", TeamIDs: []string{f.public}, Description: body})
					data.Documents = append(data.Documents, domain.Document{ID: id + "-document", Title: "Scale document", Content: body})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		large := measure("large")
		for name, before := range small {
			after := large[name]
			if after.statements != before.statements {
				t.Errorf("%s ran %d SQL statements in the large workspace, %d in the small one", name, after.statements, before.statements)
			}
			if after.statements > 32 {
				t.Errorf("%s ran %d SQL statements, budget 32", name, after.statements)
			}
			// The unread collections hold about 14 MB of bodies; one
			// directory read stays far below a single copy of them.
			if after.allocated > 8<<20 {
				t.Errorf("%s allocated %d bytes in the large workspace", name, after.allocated)
			}
		}
	}
}
