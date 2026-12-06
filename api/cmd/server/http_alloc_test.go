//go:build loadtest

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"

	"flow/api/internal/domain"
)

// Measure a warmed writer without peer reads between requests.
func TestScaleHTTPAllocations(t *testing.T) {
	peers, _, client, team, issue := writeLoadFixture(t)
	peers.stopListening(1)
	writes := loadEnvInt("FLOW_LOAD_WRITES", 20)
	if writes < 1 {
		t.Fatal("FLOW_LOAD_WRITES must be positive")
	}
	report := map[string]float64{}
	for _, kind := range []string{"issue", "comment", "team"} {
		write := func(index int) {
			text := fmt.Sprintf("P04 allocation %03d", index)
			switch kind {
			case "issue":
				got := authRequest[domain.Issue](t, client, http.MethodPatch, peers.second.URL+"/api/issues/"+issue.ID, map[string]string{"title": text}, "test-workspace", http.StatusOK)
				if got.ID != issue.ID || got.Title != text {
					t.Fatal("issue title edit was not returned")
				}
			case "comment":
				got := authRequest[domain.Comment](t, client, http.MethodPost, peers.second.URL+"/api/issue-records/"+issue.ID+"/comments", map[string]string{"body": text}, "test-workspace", http.StatusCreated)
				if got.ID == "" || got.Body != text {
					t.Fatal("created comment was not returned")
				}
			case "team":
				got := authRequest[domain.Team](t, client, http.MethodPatch, peers.second.URL+"/api/workspaces/test-workspace/teams/"+team.ID, map[string]string{"name": text}, "", http.StatusOK)
				if got.ID != team.ID || got.Name != text {
					t.Fatal("team name edit was not returned")
				}
			}
		}
		for i := range 3 {
			write(-i - 1)
		}
		var bytes uint64
		for i := range writes {
			cost := measureWrite(t, peers, func() { write(i) })
			if cost.decodes != 0 {
				t.Fatalf("%s write decoded %d workspaces", kind, cost.decodes)
			}
			bytes += cost.bytes
		}
		report[kind] = float64(bytes) / float64(writes)
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("whole-request allocation bytes/op (%d writes per operation):\n%s", writes, raw)
	if path := os.Getenv("FLOW_P04_ALLOCATION_REPORT"); path != "" {
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
