package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Each probe after a refresh finds another edit. A reader needs the first
// edit and any subsequent policy change, even if SQL has moved on again.
func TestRequestDuringSteadyPeerWrites(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	for _, tc := range []struct {
		method   string
		policy   bool
		want     int
		expected string
	}{
		{http.MethodGet, false, 2, "first"},
		{http.MethodGet, true, 3, "policy change"},
		{http.MethodHead, false, 2, "first"},
		{http.MethodPatch, false, 6, "later 5"},
	} {
		t.Run(fmt.Sprintf("%s/policy=%t", tc.method, tc.policy), func(t *testing.T) {
			f := scaleNewFixture(t, 1)
			scaleRename(t, f, "first")
			probes := 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if !strings.Contains(q, "FROM workspace_states w LEFT JOIN workspace_record_journal_heads") {
					return
				}
				probes++
				if probes == 2 && tc.policy {
					if err := f.writer.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), f.owner)), f.workspace, "project.updated", "p11-project-0", nil, func(data *domain.Bootstrap) error {
						data.Projects[0].TeamIDs = []string{data.Teams[0].ID}
						data.Projects[0].Name = "policy change"
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				} else if probes >= 2 && probes <= 5 {
					scaleRename(t, f, fmt.Sprintf("later %d", probes))
				}
			})
			req := httptest.NewRequestWithContext(ctx, tc.method, "/api/projects/p11-project-0", nil)
			w := httptest.NewRecorder()
			if !f.service.requireCurrentWorkspace(w, req, f.workspace) {
				t.Fatalf("refresh: %d: %s", w.Code, w.Body)
			}
			if name := scaleName(t, f); name != tc.expected || probes != tc.want {
				t.Fatalf("installed %q after %d probes, want %q after %d", name, probes, tc.expected, tc.want)
			}
			if err := f.service.ensureCurrentWorkspace(t.Context(), f.workspace); err != nil {
				t.Fatal(err)
			}
			if name := scaleName(t, f); name != fmt.Sprintf("later %d", min(tc.want, 5)) {
				t.Fatalf("next request saw %q", name)
			}
		})
	}
}
