package main

import (
	"fmt"
	"net/http"
	"testing"

	"flow/api/internal/domain"
)

// A bulk edit that brings an issue back under a rule restarts its clock.
func TestBulkEditRestartsSLA(t *testing.T) {
	p := newIssueUpdatePeers(t)
	reader := openScaleServerTestStore(t, p.config)
	cookie := outageCookie(p.workspace, sessionTokenOf(t, p.admin, p.host.URL))
	if err := p.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), p.workspace, "test.sla", "", nil, func(data *domain.Bootstrap) error {
		data.Settings["sla"] = map[string]any{"enabled": true}
		data.SLARules = priorityRuleSet()[:1]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.seed(t, "edit-team", [2]string{"sla-restart"})
	var clocks []domain.IssueSLA
	for _, priority := range []int{3, 1, 3, 1} {
		w := outageRequest{http.MethodPost, "/api/issues/batch", fmt.Sprintf(`{"issueIds":["sla-restart"],"update":{"priority":%d}}`, priority), cookie}.serve(t.Context(), p.host.Config.Handler)
		if w.Code != http.StatusOK {
			t.Fatalf("priority %d: HTTP %d", priority, w.Code)
		}
		if err := reader.ReloadWorkspaceFromSQLForTesting(t.Context(), p.workspace); err != nil {
			t.Fatal(err)
		}
		data, _ := reader.BootstrapFor(p.workspace)
		if len(data.IssueSLAs) > 1 {
			t.Fatalf("priority %d: clocks %+v", priority, data.IssueSLAs)
		}
		clocks = append(clocks, data.IssueSLAs...)
	}
	if len(clocks) != 3 || clocks[0].Status != "active" || clocks[1].Status != "removed" || clocks[2].Status != "active" ||
		clocks[2].ID != clocks[0].ID || !clocks[2].StartedAt.After(clocks[0].StartedAt) {
		t.Fatalf("start, removal, restart: %+v", clocks)
	}
}
