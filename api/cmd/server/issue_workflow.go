package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

func (s *server) issueWorkflowCatalog(ctx context.Context, workspace string) (domain.Bootstrap, error) {
	data, ok, err := s.store.WorkspaceMetadataFieldsContext(ctx, workspace, "states", "teamSettings")
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if !ok {
		return domain.Bootstrap{}, fmt.Errorf("could not load workspace workflow states")
	}
	return data, nil
}

// The caller has already authorized the target team (or the issue in it).
// Inheritance uses the catalog before team filters drop the parent's records.
func (s *server) issueWorkflow(ctx context.Context, workspace, teamID string) ([]domain.WorkflowState, error) {
	data, err := s.issueWorkflowCatalog(ctx, workspace)
	if err != nil {
		return nil, err
	}
	return statesForTeam(&data, teamID), nil
}

// Issue filters can cover the workflows of several authorized teams at once.
func (s *server) issueWorkflowFilterStates(ctx context.Context, data domain.Bootstrap, teamID string) ([]domain.WorkflowState, error) {
	if teamID != "" {
		if !mcpTeamVisible(data, teamID) {
			return nil, fmt.Errorf("team %q not found", teamID)
		}
		return s.issueWorkflow(ctx, data.Workspace.URLKey, teamID)
	}
	if len(data.Teams) == 0 {
		return nil, nil
	}
	catalog, err := s.issueWorkflowCatalog(ctx, data.Workspace.URLKey)
	if err != nil {
		return nil, err
	}
	specific := map[string]bool{}
	for _, state := range catalog.States {
		specific[state.TeamID] = true
	}
	owners := map[string]bool{}
	for _, team := range data.Teams {
		if owner, ok := domain.WorkflowOwner(catalog.TeamSettings, team.ID); ok {
			if !specific[owner] {
				owner = ""
			}
			owners[owner] = true
		}
	}
	states := slices.DeleteFunc(catalog.States, func(state domain.WorkflowState) bool { return !owners[state.TeamID] })
	sortWorkflowStates(states)
	return states, nil
}

func findWorkflowState(states []domain.WorkflowState, id, name string) *domain.WorkflowState {
	if id != "" {
		if index := slices.IndexFunc(states, func(item domain.WorkflowState) bool { return item.ID == id }); index >= 0 {
			return &states[index]
		}
	}
	if name != "" {
		if index := slices.IndexFunc(states, func(item domain.WorkflowState) bool { return item.Name == name }); index >= 0 {
			return &states[index]
		}
		if index := slices.IndexFunc(states, func(item domain.WorkflowState) bool { return strings.EqualFold(item.Name, name) }); index >= 0 {
			return &states[index]
		}
	}
	return nil
}

func matchWorkflowFilterStates(states []domain.WorkflowState, query string) []domain.WorkflowState {
	if state := findWorkflowState(states, query, query); state != nil {
		if state.ID == query {
			return []domain.WorkflowState{*state}
		}
		matches := []domain.WorkflowState{}
		for _, candidate := range states {
			if strings.EqualFold(candidate.Name, query) && (state.Name != query || candidate.Name == query) {
				matches = append(matches, candidate)
			}
		}
		return matches
	}
	stateType := normalizeFlowStatus(query)
	matches := []domain.WorkflowState{}
	for _, state := range states {
		if strings.EqualFold(state.Type, stateType) {
			matches = append(matches, state)
		}
	}
	return matches
}
