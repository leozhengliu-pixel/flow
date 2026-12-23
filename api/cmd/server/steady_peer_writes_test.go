package main

import (
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Each probe after a refresh finds another edit. A reader needs the first
// edit and any subsequent policy change, even if SQL has moved on again.
func TestRequestDuringSteadyPeerWrites(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "on")
	for _, policy := range []bool{false, true} {
		t.Run(fmt.Sprintf("policy=%t", policy), func(t *testing.T) {
			f := scaleNewFixture(t, 1)
			scaleRename(t, f, "first")
			probes := 0
			want := 2
			if policy {
				want = 3
			}
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if !strings.Contains(q, "FROM workspace_states w LEFT JOIN workspace_record_journal_heads") {
					return
				}
				probes++
				if probes == 2 && policy {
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
			if err := f.service.ensureCurrentWorkspace(ctx, f.workspace); err != nil {
				t.Fatal(err)
			}
			expected := "first"
			if policy {
				expected = "policy change"
			}
			if name := scaleName(t, f); name != expected || probes != want {
				t.Fatalf("installed %q after %d probes, want %q after %d", name, probes, expected, want)
			}
			if err := f.service.ensureCurrentWorkspace(t.Context(), f.workspace); err != nil {
				t.Fatal(err)
			}
			if name := scaleName(t, f); name != fmt.Sprintf("later %d", want) {
				t.Fatalf("next request saw %q", name)
			}
		})
	}
}
