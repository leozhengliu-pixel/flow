package store

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestVisibleIssueTeamsMatchesPrivateHierarchyPolicy(t *testing.T) {
	for _, role := range []string{"admin", "owner", "member", "guest"} {
		for _, rootAccess := range []string{"", "public", "private", "restricted"} {
			for _, childAccess := range []string{"", "public", "private", "restricted"} {
				for _, membership := range []string{"", "member", "owner"} {
					data := domain.Bootstrap{Teams: []domain.Team{{ID: "root"}, {ID: "child"}, {ID: "leaf", Private: true}, {ID: "public"}}, TeamSettings: map[string]domain.TeamSettings{
						"root": {Access: rootAccess}, "child": {ParentTeamID: "root", Access: childAccess}, "leaf": {ParentTeamID: "child"},
					}}
					if membership != "" {
						data.TeamMembers = []domain.TeamMember{{TeamID: "root", UserID: "viewer", Role: membership}, {TeamID: "public", UserID: "other", Role: "owner"}}
					}
					// Admins see every team row, but read a private team's
					// content only inside the private boundaries they joined.
					adminReads := func(id string) bool {
						for current, seen := id, map[string]bool{}; current != "" && !seen[current]; current = data.TeamSettings[current].ParentTeamID {
							seen[current] = true
							settings, private := data.TeamSettings[current], false
							for _, team := range data.Teams {
								private = private || team.ID == current && team.Private
							}
							if private || settings.Access == "private" || settings.Access == "restricted" && settings.ParentTeamID == "" {
								return membership != "" && current == "root"
							}
						}
						return true
					}
					want := []string{}
					for _, team := range data.Teams {
						if teamVisibleToUser(data, team.ID, "viewer", role) && (!isWorkspaceAdminRole(role) || adminReads(team.ID) || membership != "" && team.ID == "root") {
							want = append(want, team.ID)
						}
					}
					got := visibleIssueTeams(data, "viewer", role)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("role=%s root=%s child=%s membership=%s: got %v want %v", role, rootAccess, childAccess, membership, got, want)
					}
				}
			}
		}
	}
}

func TestIssueAccessMetadataDoesNotCopyUnrelatedEntities(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	base := repo.Bootstrap()
	key := base.Workspace.URLKey
	repo.mu.Lock()
	data := repo.workspaces[key]
	data.Documents = []domain.Document{{ID: "large-document", Content: strings.Repeat("x", 8<<20)}}
	repo.workspaces[key] = data
	repo.mu.Unlock()
	metadata, access, err := repo.IssueQueryAccess(ctx, key, base.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if access.UserID != base.Viewer.ID || len(metadata.Documents) != 0 || len(metadata.Projects) != 0 || len(metadata.Users) != 0 || len(metadata.Issues) != 0 {
		t.Fatal("query authorization retained the full directory")
	}
	for _, member := range metadata.TeamMembers {
		if member.UserID != base.Viewer.ID {
			t.Fatal("loaded another user's memberships")
		}
	}
}

func TestIssueReferenceMetadataRedactsHiddenScopesUsingRecordIDs(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	workspace := repo.Bootstrap().Workspace.URLKey
	insert := func(field, id string, value any) {
		raw, _ := json.Marshal(value)
		if _, err := repo.db.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,?,?,0,?)`, workspace, field, id, raw); err != nil {
			t.Fatal(err)
		}
	}
	insert("projects", "visible-project", map[string]any{"teamIds": []string{"visible", "hidden"}, "description": strings.Repeat("x", 1<<20)})
	insert("projects", "hidden-project", map[string]any{"teamIds": []string{"hidden"}})
	insert("projects", "unscoped-project", map[string]any{"teamIds": []string{}})
	insert("labels", "visible-label", map[string]any{"scope": "visible"})
	insert("labels", "hidden-label", map[string]any{"scope": "hidden"})
	insert("labels", "workspace-label", map[string]any{"scope": "workspace"})
	issues := []domain.Issue{}
	for _, id := range []string{"visible-project", "hidden-project", "unscoped-project"} {
		issues = append(issues, domain.Issue{Project: &domain.ProjectSummary{ID: id}, Labels: []domain.IssueLabel{{ID: "visible-label"}, {ID: "hidden-label"}, {ID: "workspace-label"}}})
	}
	query := IssueRecordQuery{Workspace: workspace, Access: &IssueRecordAccess{VisibleTeamIDs: []string{"visible"}}}
	metadata, err := repo.IssueReferenceMetadata(ctx, query, issues)
	if err != nil {
		t.Fatal(err)
	}
	if len(metadata.Projects) != 2 || len(metadata.Labels) != 2 {
		t.Fatalf("bad reference projection: %+v", metadata)
	}
	for _, project := range metadata.Projects {
		if project.ID == "hidden-project" || project.Description != "" {
			t.Fatal("copied hidden project or description")
		}
	}
	query.AllowedTeamIDs = []string{"visible"}
	metadata, err = repo.IssueReferenceMetadata(ctx, query, issues)
	if err != nil || len(metadata.Projects) != 1 || metadata.Projects[0].ID != "visible-project" {
		t.Fatal("API key scope exposed unscoped or hidden project", err)
	}
}

func BenchmarkIssueAccessMetadataLargeDirectory(b *testing.B) {
	data := domain.Bootstrap{Workspace: domain.Workspace{ID: "workspace", URLKey: "workspace"}, TeamSettings: map[string]domain.TeamSettings{}}
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("team-%d", i)
		data.Teams = append(data.Teams, domain.Team{ID: id})
		data.TeamSettings[id] = domain.TeamSettings{TeamID: id}
	}
	for i := 0; i < 10000; i++ {
		data.Users = append(data.Users, domain.User{ID: fmt.Sprintf("user-%d", i)})
		data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("project-%d", i), Description: strings.Repeat("x", 1024)})
	}
	for _, full := range []bool{false, true} {
		name := "policy-only"
		if full {
			name = "previous-full-metadata"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if full {
					_ = cloneBootstrap(data)
				} else {
					_ = issueAccessMetadata(data)
				}
			}
		})
	}
}

// Agents (including third-party application agents) receive the trimmed issue
// context, which must keep the team's guidance and skills.
func TestIssueAccessMetadataKeepsTeamAgentContext(t *testing.T) {
	skills := []domain.TeamAgentSkill{{ID: "skill_1", Name: "Triage", Instructions: "Label bugs."}}
	data := domain.Bootstrap{Teams: []domain.Team{{ID: "team"}}, TeamSettings: map[string]domain.TeamSettings{
		"team": {AgentGuidance: "Answer briefly.", AgentSkills: skills},
	}}
	got := issueAccessMetadata(data).TeamSettings["team"]
	if got.AgentGuidance != "Answer briefly." || !reflect.DeepEqual(got.AgentSkills, skills) {
		t.Fatalf("team agent context lost: %+v", got)
	}
	got.AgentSkills[0].Name = "changed"
	if data.TeamSettings["team"].AgentSkills[0].Name != "Triage" {
		t.Fatal("metadata shares the skills slice with the workspace state")
	}
}

func TestIssueAccessMetadataKeepsCycleEstimates(t *testing.T) {
	data := domain.Bootstrap{TeamSettings: map[string]domain.TeamSettings{
		"parent": {EstimateType: "fibonacci", EstimateExtended: true, EstimateAllowZero: true, EstimateCountUnestimated: new(false)},
		"child":  {ParentTeamID: "parent", InheritIssueEstimation: true, EstimateType: "notUsed"},
	}}
	short := issueAccessMetadata(data)
	short.ProjectEstimates()
	delete(short.TeamSettings, "parent")
	got := short.TeamSettings["child"]
	if got.EstimateType != "fibonacci" || !got.EstimateExtended || !got.EstimateAllowZero || got.EstimateCountUnestimated == nil || *got.EstimateCountUnestimated {
		t.Fatal("missing estimate options for cycle capacity")
	}
	*got.EstimateCountUnestimated = true
	if *data.TeamSettings["parent"].EstimateCountUnestimated {
		t.Fatal("shared estimate option with source")
	}
}
