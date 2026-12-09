package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func memberImage(t *testing.T, repo *store.SQLiteStore, workspace string) string {
	t.Helper()
	var members []domain.WorkspaceMember
	var teamMembers []domain.TeamMember
	if !repo.BoundedMetadataEnabled() {
		data, found := repo.WorkspaceMetadataForRead(t.Context(), workspace)
		if !found {
			t.Fatal("member image workspace missing")
		}
		members, teamMembers = data.Members, data.TeamMembers
	} else {
		read, found, err := repo.BeginInstalledMetadataRead(t.Context(), workspace)
		if err != nil || !found {
			t.Fatal("member image", err)
		}
		defer read.Close()
		for _, field := range []struct {
			name   string
			target any
		}{{"members", &members}, {"teamMembers", &teamMembers}} {
			var raw strings.Builder
			if err := read.StreamFieldJSON(t.Context(), field.name, &raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(raw.String()), field.target); err != nil {
				t.Fatal(err)
			}
		}
	}
	raw, err := json.Marshal([]any{members, teamMembers})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestTriageTeamMoveKeepsStaleMemberSnapshots(t *testing.T) {
	f := scaleTeamMoveSetup(t)
	workspace := f.data.Workspace.URLKey
	seed := f.prepare(scaleTeamMoveOptions{auto: true, triageIssue: true, project: "tm-p-cross"})
	f.scaleTriageWriterFixture.prepare = func(t *testing.T) {
		seed(t)
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw185_members", "", nil, func(data *domain.Bootstrap) error {
			stale := data.Viewer
			stale.Name = "Stored member snapshot"
			for i := range data.Users {
				if data.Users[i].ID == stale.ID {
					data.Users[i] = stale
				}
			}
			data.Members = []domain.WorkspaceMember{{User: stale, Role: "guest", Status: "suspended", JoinedAt: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)}}
			data.TeamMembers = []domain.TeamMember{{TeamID: "tm-parent", UserID: stale.ID, Role: "member", Managed: true, ManagedSource: "stored-snapshot", Origin: "sync"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, phase := range []string{"warm", "reopened"} {
		t.Run(phase, func(t *testing.T) {
			var head int64
			got, _ := f.run(t, phase, func(service *server) *httptest.ResponseRecorder {
				head = issueGoldenHead(t, service.store, workspace)
				before := memberImage(t, service.store, workspace)
				if !strings.Contains(before, "Stored member snapshot") {
					t.Fatal("fixture did not retain its stale member snapshots")
				}
				r := f.literalRequest(f.data.Viewer, nil, nil)
				r, closeOutput := beginRequestResourceReads(r)
				defer closeOutput()
				results, err := service.generateTriageIntelligenceForIssues(r.Context(), workspace, []string{f.triage.ID})
				if err != nil || len(results) != 1 || results[0].ID != f.triage.ID || results[0].Team.ID != "tm-parent" {
					t.Fatalf("generated %d issues, want one move to tm-parent (%v)", len(results), err)
				}
				if after := memberImage(t, service.store, workspace); after != before {
					t.Fatalf("move replaced stored member snapshots: %s", policyFirstDifference(before, after))
				}
				return nil
			})
			if issue := scaleTeamMoveIssue(t, got, f.triage.ID); issue.Team.ID != "tm-parent" {
				t.Fatalf("persisted issue did not move: %s", issue.Team.ID)
			}
			f.checkPublication(t, head, scaleTriageOutcome{State: got.State.scaleTriageState, Webhooks: got.Webhooks, Realtime: got.Realtime}, "issue.suggestions_generated")
		})
	}
}
