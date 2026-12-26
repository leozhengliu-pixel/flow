package main

import (
	"net/http"
	"testing"

	"flow/api/internal/domain"
)

func TestStoredViewerAcrossSummarySwitch(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			host, admin, database := newOwnedAuthServerForStore(t, repo)
			team := database.bootstrap(t).Teams[0]
			editor, user := database.join(t, host.URL, admin, "Summary editor", "member", team.ID)
			project := authRequest[domain.Project](t, admin, http.MethodPost, host.URL+"/api/projects",
				map[string]any{"name": "Shared", "teamIds": []string{team.ID}}, database.key, http.StatusCreated)
			before := storedViewer(t, repo, database.key)
			if before == "" || before == user.ID {
				t.Fatal("expected a separate stored viewer")
			}
			other := authRequest[domain.Bootstrap](t, admin, http.MethodPost, host.URL+"/api/workspaces",
				map[string]any{"name": "Other", "urlKey": database.key + "-other", "tutorial": false}, "", http.StatusCreated)
			database.workspaces = append(database.workspaces, other.Workspace.URLKey)
			updated := authRequest[domain.Project](t, editor, http.MethodPatch, host.URL+"/api/projects/"+project.ID,
				map[string]string{"summary": "After switch"}, database.key, http.StatusOK)
			if updated.Summary != "After switch" {
				t.Fatal("summary was not edited")
			}
			if got := storedViewer(t, repo, database.key); got != before {
				t.Errorf("stored viewer changed from %s to %s", before, got)
			}
		})
	}
}
