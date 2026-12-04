package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// webhookEventTeamScope collects the teams named by the subject and the
// mutation. Moves must account for the previous team as well as the new one.
// An empty set is workspace-wide. Nil means the scope could not be established.
func (s *server) webhookEventTeamScope(ctx context.Context, workspace string, event domain.DomainEvent, teams []string, input, entity map[string]any) []string {
	prefix, _, _ := strings.Cut(event.Type, ".")
	ids := append([]string{}, teams...)
	var previous map[string]any
	_ = json.Unmarshal(event.PreviousValues, &previous)
	known := len(ids) > 0 || prefix == "user" || prefix == "member" || prefix == "workspace_member" || prefix == "customer"
	addIssue := func(id string) bool {
		issue, err := s.store.IssueRecord(ctx, workspace, id)
		if err != nil || issue.Team.ID == "" {
			return false
		}
		ids = append(ids, issue.Team.ID)
		return true
	}
	if event.Type == "issue.relation_added" || event.Type == "issue.relation_removed" {
		if target, _ := input["relatedIssueId"].(string); !addIssue(target) {
			return nil
		}
	}
	for _, fields := range []map[string]any{entity, previous, input} {
		ids = append(ids, webhookEntityTeams(fields)...)
		add := func(key string) {
			if id, ok := fields[key].(string); ok && id != "" {
				ids = append(ids, id)
			}
		}
		addList := func(key string) {
			if values, ok := fields[key].([]any); ok {
				for _, value := range values {
					if id, ok := value.(string); ok {
						ids = append(ids, id)
					}
				}
			}
		}
		switch prefix {
		case "label":
			if scope, _ := fields["scope"].(string); !workspaceScope(scope) {
				ids = append(ids, scope)
			}
		case "document":
			add("issueTeamId")
			addList("inheritedTeamIds")
		case "initiative":
			add("leadTeamId")
			addList("contributingTeamIds")
		case "release":
			if id, _ := fields["pipelineId"].(string); id != "" {
				data, _, err := s.store.WorkspaceMetadataFieldsScoped(ctx, workspace, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "releasePipelines", ID: id}}}, "releasePipelines")
				index := slices.IndexFunc(data.ReleasePipelines, func(pipeline domain.ReleasePipeline) bool { return pipeline.ID == id })
				if err != nil || index < 0 {
					return nil
				}
				ids = append(ids, data.ReleasePipelines[index].TeamIDs...)
			}
		case "customer_request":
			if id, _ := fields["issueId"].(string); id != "" && !addIssue(id) {
				return nil
			}
			if id, _ := fields["projectId"].(string); id != "" {
				data, _, err := s.store.WorkspaceMetadataFieldsScoped(ctx, workspace, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "projects", ID: id}}}, "projects")
				index := slices.IndexFunc(data.Projects, func(project domain.Project) bool { return project.ID == id })
				if err != nil || index < 0 {
					return nil
				}
				ids = append(ids, data.Projects[index].TeamIDs...)
			}
		}
	}
	if event.Type == "issue.deleted" {
		if records, ok := input["issueAccess"].([]any); ok {
			for _, record := range records {
				fields, _ := record.(map[string]any)
				id, _ := fields["teamId"].(string)
				ids = append(ids, id)
			}
		}
	}
	if entity == nil && strings.HasSuffix(event.Type, ".deleted") {
		entity = previous
	}
	if entity != nil {
		switch prefix {
		case "label", "customer_request", "release":
			known = true
		case "project", "document":
			_, known = entity["teamIds"]
		case "initiative":
			_, known = entity["contributingTeamIds"]
		}
	}
	if !known && len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}
