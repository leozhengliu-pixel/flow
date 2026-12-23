package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// A tool called with a member's own key needs the workspace permission that the
// same request needs over HTTP.
func TestToolsNeedWorkspacePermission(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Member", idgen.New("tool-member-")+"@example.test", "member", f.public)
	initiative := f.initiative(t, map[string]any{"name": "Shared"})
	key := domain.APIKey{ID: idgen.New("tool-key-"), Name: "Tool key", CreatorID: member.ID, Actor: "user", SecretHash: secretHash(idgen.New("tool-token-")), Scopes: []string{"read", "write"}}
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.scope_key", key.ID, nil, func(data *domain.Bootstrap) error {
		data.APIKeys = append(data.APIKeys, key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	actor := mcpActor{WorkspaceKey: f.key, User: member, APIKey: key}
	ctx := context.WithValue(t.Context(), authUserContextKey{}, actor.User)
	ctx = context.WithValue(ctx, apiKeyContextKey{}, actor.APIKey)
	ctx = context.WithValue(ctx, workspaceKeyContextKey{}, actor.WorkspaceKey)
	ctx = store.ContextWithActor(ctx, actor.User)

	// Each call stores text that names it.
	for _, tool := range []struct {
		when, name, permission string
		args                   func(text string) map[string]any
	}{
		{"create an initiative", "save_initiative", "initiativePermission", func(text string) map[string]any { return map[string]any{"name": text} }},
		{"edit an initiative", "save_initiative", "initiativePermission", func(text string) map[string]any { return map[string]any{"id": initiative, "name": text} }},
	} {
		t.Run(tool.when, func(t *testing.T) {
			stored := func(text string) bool {
				t.Helper()
				data := f.bootstrap(t)
				return slices.ContainsFunc(data.Initiatives, func(item domain.Initiative) bool { return item.Name == text })
			}
			for _, allowed := range []bool{false, true} {
				value := "admins"
				if allowed {
					value = "members"
				}
				f.patch(t, "/api/workspace/preferences", map[string]any{tool.permission: value})
				text := idgen.New("Tool text ")
				_, err := f.peers.servers[0].callFlowTool(ctx, actor, tool.name, tool.args(text))
				if allowed && err != nil || !allowed && (err == nil || !strings.Contains(err.Error(), workspaceRoleRefusal)) {
					t.Errorf("%s only: %v", value, err)
				}
				if got := stored(text); got != allowed {
					t.Errorf("%s only: stored=%t", value, got)
				}
			}
		})
	}
}
