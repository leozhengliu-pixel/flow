package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// issueLabelDirectorySize is one synthetic label directory: teams beyond the
// fixture's (every third private), labels (workspace, team and unscoped, of
// each resource type, some archived, with groups), and projects and
// initiatives carrying them (their visibility decides the label counts).
type issueLabelDirectorySize struct {
	teams, labels, projects, initiatives int
}

// seedIssueLabelDirectory appends one directory to the fixture's workspace.
// Labels also land on the fixture's public, private and sub-team so each
// principal of the policy fixture sees a different directory.
func seedIssueLabelDirectory(t *testing.T, f policyDifferentialFixture, size issueLabelDirectorySize, at time.Time) {
	t.Helper()
	prefix := idgen.New("label-directory-")
	if err := f.repository.MutateWorkspace(t.Context(), f.data.Workspace.URLKey, "issue_label_directory.seed", "", nil, func(data *domain.Bootstrap) error {
		scopes := []string{"workspace", f.public, " WorkSpace ", ""}
		for _, team := range data.Teams {
			if strings.HasPrefix(team.ID, "m2-private-") || strings.HasPrefix(team.ID, "m2-child-") {
				scopes = append(scopes, team.ID)
			}
		}
		for index := range size.teams {
			id := fmt.Sprintf("%steam-%d", prefix, index)
			data.Teams = append(data.Teams, domain.Team{ID: id, Key: id, Name: id, Private: index%3 == 0})
			if index%3 == 0 {
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id, Access: "private"}
			}
			scopes = append(scopes, id)
		}
		groups := max(1, size.labels/12)
		for index := range groups {
			data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: fmt.Sprintf("%sgroup-%d", prefix, index), Name: fmt.Sprintf("Group %d", index), Scope: scopes[(index*5)%len(scopes)]})
		}
		label := func(index int) string { return fmt.Sprintf("%slabel-%d", prefix, index%size.labels) }
		for index := range size.labels {
			item := domain.IssueLabel{
				ID: label(index), Name: fmt.Sprintf("Label %d", index), Color: fmt.Sprintf("#%06x", index*2654435761%0xffffff),
				Description: "Synthetic label", Scope: scopes[index%len(scopes)], ResourceType: []string{"issue", "project", "initiative", ""}[index%4],
				GroupID: fmt.Sprintf("%sgroup-%d", prefix, index%groups), IssueCount: 1000 + index,
				// Every fifth label shares its predecessor's creation time, so
				// the ID breaks ties across pages.
				CreatedAt: at.Add(time.Duration(index-index%5/4) * time.Minute),
			}
			if index%9 == 4 {
				archived := at.Add(time.Hour)
				item.ArchivedAt = &archived
			}
			data.Labels = append(data.Labels, item)
		}
		if size.labels > 3 {
			// A second occurrence of an ID keeps its own body and position.
			data.Labels = append(data.Labels, domain.IssueLabel{ID: label(3), Name: "Duplicate occurrence", Color: "#abcdef", Scope: f.public, ResourceType: "project", CreatedAt: at.Add(3 * time.Minute)})
		}
		for index := range size.projects {
			project := domain.Project{
				ID: fmt.Sprintf("%sproject-%d", prefix, index), Name: fmt.Sprintf("Project %d", index), SlugID: fmt.Sprintf("%sproject-slug-%d", prefix, index),
				Description: strings.Repeat("Project body ", 40), TeamIDs: []string{scopes[(index*3)%len(scopes)]},
				LabelIDs: []string{label(index), label(index * 7), label(index)}, CreatedAt: at, UpdatedAt: at,
			}
			if project.TeamIDs[0] == "workspace" || strings.TrimSpace(project.TeamIDs[0]) == "" || strings.EqualFold(strings.TrimSpace(project.TeamIDs[0]), "workspace") {
				project.TeamIDs = nil
			}
			if index%11 == 5 {
				project.ArchivedAt = &at
			}
			data.Projects = append(data.Projects, project)
		}
		for index := range size.initiatives {
			initiative := domain.Initiative{
				ID: fmt.Sprintf("%sinitiative-%d", prefix, index), Name: fmt.Sprintf("Initiative %d", index), Creator: data.Viewer,
				LabelIDs: []string{label(index * 3), label(index*3 + 1)}, CreatedAt: at, UpdatedAt: at,
			}
			switch index % 4 {
			case 0:
				initiative.LeadTeamID = scopes[(index+4)%len(scopes)]
			case 1:
				initiative.ContributingTeamIDs = []string{scopes[(index+5)%len(scopes)]}
			case 2:
				initiative.ProjectIDs = []string{fmt.Sprintf("%sproject-%d", prefix, index%max(1, size.projects))}
			}
			if strings.EqualFold(strings.TrimSpace(initiative.LeadTeamID), "workspace") || strings.TrimSpace(initiative.LeadTeamID) == "" {
				initiative.LeadTeamID = ""
			}
			data.Initiatives = append(data.Initiatives, initiative)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), f.repository, f.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
}

// issueLabelDirectoryEnv runs the literal store with bounded metadata off
// (its probe turns it on) and sizes metadata memory from a fixed 1 GiB
// ceiling instead of the host's physical memory.
func issueLabelDirectoryEnv(t *testing.T) {
	t.Helper()
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	t.Setenv("FLOW_METADATA_MEMORY_BYTES", "1073741824")
}

type issueLabelPage struct {
	Nodes    []json.RawMessage `json:"nodes"`
	PageInfo struct {
		HasNextPage     bool    `json:"hasNextPage"`
		HasPreviousPage bool    `json:"hasPreviousPage"`
		StartCursor     *string `json:"startCursor"`
		EndCursor       *string `json:"endCursor"`
	} `json:"pageInfo"`
}

func serveIssueLabels(t *testing.T, f policyDifferentialFixture, service *server, user domain.User, key *domain.APIKey, query string, observe func(string)) (*httptest.ResponseRecorder, issueLabelPage) {
	t.Helper()
	r := f.literalRequest(user, key, nil)
	if observe != nil {
		r = r.WithContext(store.WithSQLStatementObserver(r.Context(), observe))
	}
	r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, "/api/issue-labels", query
	w := httptest.NewRecorder()
	service.listIssueLabelsConnection(w, r)
	var page issueLabelPage
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatalf("query=%s: %v", query, err)
		}
	}
	return w, page
}

// TestScaleIssueLabelConnectionWorkBudget pins the bounded label directory's
// page cost: a fixed number of SQL statements and authority checks however
// large the page or the workspace, and source loads only for the page's own
// items. Growing the workspace several-fold (ten times the labels and groups,
// five times the projects and initiatives) leaves every one of them
// unchanged.
func TestScaleIssueLabelConnectionWorkBudget(t *testing.T) {
	issueLabelDirectoryEnv(t)
	const statementBudget = 30
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		at := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		bounded := &server{store: f.probe}
		type cost struct{ statements, authority, loads, nodes int }
		measure := func(principal policyFixturePrincipal, query string) cost {
			t.Helper()
			var spent cost
			loads := store.ResourceDirectoryLoadsForTesting()
			w, page := serveIssueLabels(t, f, bounded, principal.user, nil, query, func(statement string) {
				spent.statements++
				if strings.Contains(statement, "SUM(revision)") || strings.Contains(statement, "workspace_authz_epochs") {
					spent.authority++
				}
			})
			if w.Code != http.StatusOK {
				t.Fatalf("principal=%s query=%s status=%d %s", principal.name, query, w.Code, w.Body.String())
			}
			spent.loads, spent.nodes = int(store.ResourceDirectoryLoadsForTesting()-loads), len(page.Nodes)
			return spent
		}
		baseline := map[string]cost{}
		for step, size := range []issueLabelDirectorySize{
			{teams: 40, labels: 300, projects: 300, initiatives: 60},
			{teams: 0, labels: 2700, projects: 1500, initiatives: 300},
		} {
			seedIssueLabelDirectory(t, f, size, at.Add(time.Duration(step)*24*time.Hour))
			for _, principal := range f.principals {
				var pageCost cost
				for _, first := range []int{1, 25, 250} {
					query := fmt.Sprintf("first=%d&resourceType=all&includeArchived=true", first)
					started := time.Now()
					spent := measure(principal, query)
					elapsed := time.Since(started)
					// A guest or a member outside private teams may see fewer
					// labels than the largest page.
					if spent.nodes == 0 || spent.nodes > first || first == 1 && spent.nodes != 1 {
						t.Fatalf("principal=%s query=%s returned %d nodes", principal.name, query, spent.nodes)
					}
					// Selection reads no label body: the page loads exactly
					// its own items, once each.
					if spent.loads != spent.nodes {
						t.Fatalf("principal=%s query=%s loaded %d records for %d nodes", principal.name, query, spent.loads, spent.nodes)
					}
					if spent.statements > statementBudget {
						t.Fatalf("principal=%s query=%s ran %d SQL statements, budget %d", principal.name, query, spent.statements, statementBudget)
					}
					// Authority is checked per page, not per item.
					if first == 1 {
						pageCost = spent
					} else if spent.statements != pageCost.statements || spent.authority != pageCost.authority {
						t.Fatalf("principal=%s query=%s: %d statements (%d authority) vs %d (%d) for one item", principal.name, query, spent.statements, spent.authority, pageCost.statements, pageCost.authority)
					}
					t.Logf("step=%d principal=%s first=%d statements=%d authority=%d loads=%d elapsed=%v", step, principal.name, first, spent.statements, spent.authority, spent.loads, elapsed)
				}
				// A name filter loads candidate headers, never the workspace.
				filtered := measure(principal, "first=5&resourceType=all&filter="+url.QueryEscape(`{"name":{"contains":"Label 1"}}`))
				if filtered.nodes == 0 || filtered.statements != pageCost.statements {
					t.Fatalf("principal=%s filtered page: nodes=%d statements=%d", principal.name, filtered.nodes, filtered.statements)
				}
				if step == 0 {
					baseline[principal.name] = pageCost
				} else if before := baseline[principal.name]; pageCost.statements != before.statements || pageCost.authority != before.authority {
					t.Fatalf("principal=%s page cost grew with the workspace: %d statements (%d authority) vs %d (%d)", principal.name, pageCost.statements, pageCost.authority, before.statements, before.authority)
				}
			}
		}
		if f.probe.MetadataWorkUsedForTesting() != 0 || f.probe.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("label connection leaked work or hydrated complete metadata")
		}
	}
}

// TestScaleIssueLabelConnectionDifferential walks every page of the bounded
// label directory forwards and backwards for the owner, an admin, a member
// outside a private team, a guest and a sub-team member, with and without a
// team-restricted key, and compares each page with the literal connection.
// It also compares the label projection and selection keys with the full
// directory projection and the per-label header path they replace.
func TestScaleIssueLabelConnectionDifferential(t *testing.T) {
	issueLabelDirectoryEnv(t)
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		seedIssueLabelDirectory(t, f, issueLabelDirectorySize{teams: 9, labels: 220, projects: 160, initiatives: 48}, time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC))
		workspace := f.data.Workspace.URLKey
		literal, bounded := &server{store: repo}, &server{store: f.probe}
		keys := []*domain.APIKey{
			nil,
			{ID: "label-directory-selected", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}},
			{ID: "label-directory-empty", Scopes: []string{"read"}, TeamRestriction: "selected"},
			{ID: "label-directory-app", Actor: "app", Scopes: []string{"read"}},
			{ID: "label-directory-app-selected", Actor: "app", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}},
			{ID: "label-directory-app-initiatives", Actor: "app", Scopes: []string{"read", "initiative:read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}},
		}
		queries := []string{
			"",
			"resourceType=all&includeArchived=true",
			"resourceType=project&teamId=" + f.public + "&includeWorkspace=false",
			"resourceType=all&teamId=" + f.public,
			"resourceType=all&includeArchived=true&filter=" + url.QueryEscape(`{"or":[{"name":{"contains":"7"}},{"color":{"startsWith":"#1"}}]}`),
		}
		pages := 0
		for _, principal := range f.principals {
			for _, key := range keys {
				for _, base := range queries {
					for _, direction := range []string{"first", "last"} {
						cursor := ""
						for step := 0; ; step++ {
							query := fmt.Sprintf("%s=29", direction)
							if base != "" {
								query += "&" + base
							}
							if cursor != "" {
								if direction == "first" {
									query += "&after=" + url.QueryEscape(cursor)
								} else {
									query += "&before=" + url.QueryEscape(cursor)
								}
							}
							want, wantPage := serveIssueLabels(t, f, literal, principal.user, key, query, nil)
							got, gotPage := serveIssueLabels(t, f, bounded, principal.user, key, query, nil)
							if want.Code != got.Code || want.Body.String() != got.Body.String() {
								for i := 0; i < min(len(wantPage.Nodes), len(gotPage.Nodes)); i++ {
									if string(wantPage.Nodes[i]) != string(gotPage.Nodes[i]) {
										t.Fatalf("principal=%s key=%v query=%s node=%d\nliteral=%s\nbounded=%s", principal.name, key, query, i, wantPage.Nodes[i], gotPage.Nodes[i])
									}
								}
								t.Fatalf("principal=%s key=%v query=%s status=%d/%d nodes=%d/%d pageInfo=%+v/%+v", principal.name, key, query, want.Code, got.Code, len(wantPage.Nodes), len(gotPage.Nodes), wantPage.PageInfo, gotPage.PageInfo)
							}
							pages++
							more := wantPage.PageInfo.HasNextPage
							next := wantPage.PageInfo.EndCursor
							if direction == "last" {
								more, next = wantPage.PageInfo.HasPreviousPage, wantPage.PageInfo.StartCursor
							}
							if want.Code != http.StatusOK || !more || next == nil {
								break
							}
							if step > 40 {
								t.Fatalf("principal=%s query=%s did not finish paging", principal.name, query)
							}
							cursor = *next
							_ = gotPage
						}
					}
				}
			}
			compareIssueLabelDirectoryRead(t, f, workspace, principal)
		}
		if f.probe.MetadataWorkUsedForTesting() != 0 || f.probe.WorkspaceMetadataDecodes() != 0 {
			t.Fatal("label connection leaked work or hydrated complete metadata")
		}
		t.Logf("label connection pages compared=%d", pages)
	}
}

// compareIssueLabelDirectoryRead compares one principal's label directory
// read with the paths it narrows: its label projection with the full
// directory projection (a project directory read of the same generation),
// its selection keys with Visit's label headers, and each page item with
// Load's output node.
func compareIssueLabelDirectoryRead(t *testing.T, f policyDifferentialFixture, workspace string, principal policyFixturePrincipal) {
	t.Helper()
	ctx := t.Context()
	labels, err := f.probe.BeginResourceDirectoryRead(ctx, workspace, principal.user.ID, nil, "labels", nil)
	if err != nil {
		t.Fatal(principal.name, err)
	}
	defer labels.Close()
	full, err := f.probe.BeginResourceDirectoryRead(ctx, workspace, principal.user.ID, nil, "projects", nil)
	if err != nil {
		t.Fatal(principal.name, err)
	}
	defer full.Close()
	if len(labels.Data.Labels) == 0 || !reflect.DeepEqual(labels.Data.Labels, full.Data.Labels) || !reflect.DeepEqual(labels.Data.LabelGroups, full.Data.LabelGroups) || !reflect.DeepEqual(labels.Data.Teams, full.Data.Teams) {
		t.Fatalf("principal=%s label projection differs from the full projection\nlabels=%+v\nfull=%+v", principal.name, labels.Data.Labels, full.Data.Labels)
	}
	var headers []domain.IssueLabel
	if err := labels.Visit(ctx, func(value *store.ResourceDirectoryValue) error {
		item := value.Label
		item.Name, item.Color = "", ""
		headers = append(headers, item)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var keys []domain.IssueLabel
	var tokens []store.ResourceDirectoryToken
	if err := labels.VisitLabelKeys(ctx, func(value *store.ResourceDirectoryValue) error {
		keys, tokens = append(keys, value.Label), append(tokens, value.Token)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(headers, keys) {
		t.Fatalf("principal=%s selection keys differ from label headers", principal.name)
	}
	for _, token := range tokens {
		before, err := labels.Load(ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		after, err := labels.LoadPageItem(ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before.Label, after.Label) {
			t.Fatalf("principal=%s page item %+v differs from %+v", principal.name, after.Label, before.Label)
		}
		before.Close()
		after.Close()
	}
}
