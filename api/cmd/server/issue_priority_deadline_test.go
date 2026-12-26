package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestIssuePriorityDeadlineInputs(t *testing.T) {
	for _, tc := range []struct {
		change            string
		attempts, minutes int
	}{
		{"changed", 2, 30},
		{"added", 2, 60},
		{"removed", 2, 120},
		{"reordered", 2, 120},
		{"other team", 1, 60},
		{"disabled", 2, 0},
		{"triage", 2, 60},
		{"team triage", 2, 60},
		{"timezone", 2, 240},
		{"work week", 2, 48 * 60},
		{"existing deadline", 2, 90},
		{"added deadline", 1, 60},
	} {
		t.Run(tc.change, func(t *testing.T) {
			repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			f := resourceAccessScaleFixture(t, repo)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
				map[string]any{"title": "Priority deadline", "teamId": team, "priority": 3}, ws, http.StatusCreated)
			now := time.Date(2026, time.June, 1, 10, 0, 0, 0, time.UTC)
			first := domain.SLARule{ID: "first", Enabled: true, TeamIDs: []string{team}, Filters: map[string]any{"priority": 2}, TargetMinutes: 60}
			if tc.change == "team triage" {
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.backlog", issue.ID, nil, func(data *domain.Bootstrap) error {
					state := stateForTeamByType(data, team, "backlog")
					if state == nil {
						t.Fatal("missing backlog state")
					}
					for i := range data.Issues {
						if data.Issues[i].ID == issue.ID {
							data.Issues[i].State, data.Issues[i].TriagedAt = *state, nil
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.change == "timezone" || tc.change == "work week" {
				// Friday at 10 UTC is before business hours in New York.
				now = time.Date(2026, time.June, 5, 10, 0, 0, 0, time.UTC)
				first.BusinessHours = true
			}
			second := domain.SLARule{ID: "second", Enabled: true, TargetMinutes: 120, Filters: first.Filters}
			other := domain.SLARule{ID: "other", Enabled: true, TeamIDs: []string{"another-team"}, TargetMinutes: 10}
			prior := domain.IssueSLA{ID: "prior", IssueID: issue.ID, RuleID: first.ID, Status: "active", StartedAt: now, DueAt: now.Add(90 * time.Minute)}
			write := func(seed bool) {
				t.Helper()
				seedCtx := store.WithMetadataFields(workspaceFixtureContext(t.Context()), "cycleSettings", "slaRules", "issueSlas", "settings", "workspaceSettings", "teamSettings")
				err := repo.MutateWorkspace(seedCtx, ws, "sla_settings.updated", "workspace", nil, func(data *domain.Bootstrap) error {
					if seed {
						// Keep the cycle shape explicit so only deadline or
						// triage changes can account for another attempt.
						if data.CycleSettings == nil {
							data.CycleSettings = map[string]domain.CycleSettings{}
						}
						data.CycleSettings[team] = domain.CycleSettings{Enabled: false}
						data.SLARules = []domain.SLARule{first, second, other}
						if tc.change == "existing deadline" {
							data.IssueSLAs = []domain.IssueSLA{prior}
							data.IssueSLAs[0].DueAt = now.Add(45 * time.Minute)
						}
						if tc.change == "added" {
							data.SLARules = data.SLARules[1:]
						}
						if data.Settings == nil {
							data.Settings = map[string]any{}
						}
						data.Settings["sla"] = map[string]any{"enabled": true}
						data.WorkspaceSettings.FeatureFlags = map[string]bool{"triage-intelligence": tc.change == "team triage"}
						if first.BusinessHours || tc.change == "team triage" {
							if data.TeamSettings == nil {
								data.TeamSettings = map[string]domain.TeamSettings{}
							}
							settings := data.TeamSettings[team]
							settings.TeamID, settings.Timezone, settings.TriageEnabled = team, "Etc/UTC", false
							data.TeamSettings[team] = settings
						}
						return nil
					}
					switch tc.change {
					case "timezone", "team triage":
						settings := data.TeamSettings[team]
						if tc.change == "timezone" {
							settings.Timezone = "America/New_York"
						} else {
							settings.TriageEnabled = true
						}
						data.TeamSettings[team] = settings
					case "work week":
						data.Settings["sla"] = map[string]any{"enabled": true, "workWeek": slaWorkWeekSunThu}
					case "changed":
						data.SLARules[0].TargetMinutes = 30
					case "added":
						data.SLARules = append([]domain.SLARule{first}, data.SLARules...)
					case "removed":
						data.SLARules = data.SLARules[1:]
					case "reordered":
						data.SLARules[0], data.SLARules[1] = data.SLARules[1], data.SLARules[0]
					case "other team":
						data.SLARules[2].TargetMinutes++
					case "disabled":
						data.Settings["sla"] = map[string]any{"enabled": false}
					case "triage":
						data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
					case "existing deadline":
						data.IssueSLAs[0].DueAt = prior.DueAt
					case "added deadline":
						data.IssueSLAs = append(data.IssueSLAs, prior)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			write(true)
			auth, err := repo.BeginIssueWriteAuthorizationRead(t.Context(), f.data.Viewer.ID, nil, store.IssueWriteAuthorizationRequest{
				Query: store.IssueRecordQuery{Workspace: ws}, IDs: []string{issue.ID}, PointPolicy: true, PolicyNeutral: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer auth.Close()
			ctx, err := auth.Context(store.ContextWithActor(t.Context(), f.data.Viewer))
			if err != nil || !auth.HasPointPolicy() {
				t.Fatalf("point authorization: %v", err)
			}
			before, err := repo.WorkspacePeerState(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			attempts, calls := 0, 0
			ctx = store.WithSQLStatementObserver(ctx, func(q string) {
				// Each attempt retains its image before looking up the actor.
				if strings.Contains(q, "SELECT role,status FROM workspace_memberships") {
					attempts++
					if attempts == 1 {
						write(false)
						after, err := repo.WorkspacePeerState(t.Context(), ws)
						if err != nil || after.MetadataRevision <= before.MetadataRevision || after.AuthzEpoch != before.AuthzEpoch {
							t.Fatalf("expected a metadata change with unchanged policy: %v", err)
						}
					}
				}
			})
			var due time.Time
			var triage bool
			scope := store.IssueMutationScope{Payload: domain.IssueUpdateInput{Priority: new(2)}}
			got, err := repo.UpdateIssueRecord(ctx, ws, issue.ID, nil, scope, func(data *domain.Bootstrap, target *domain.Issue) error {
				calls++
				target.Priority = 2
				applySLARules(data, target, now)
				triage = triageIntelligenceEnabled(data.WorkspaceSettings)
				if tc.change == "team triage" && !isTriageIssue(data, target) {
					t.Error("priority callback missed team triage")
				}
				for _, sla := range data.IssueSLAs {
					if sla.IssueID == issue.ID && sla.Status == "active" {
						due = sla.DueAt
					}
				}
				return nil
			})
			var want time.Time
			if tc.minutes > 0 {
				want = now.Add(time.Duration(tc.minutes) * time.Minute)
			}
			if err != nil || got.Priority != 2 || attempts != tc.attempts || calls != 1 || !due.Equal(want) || triage != (tc.change == "triage" || tc.change == "team triage") {
				t.Fatalf("attempts=%d calls=%d priority=%d deadline=%v triage=%t err=%v", attempts, calls, got.Priority, due, triage, err)
			}
			// The edit rechecks deadlines it retained. Its callback can compute
			// a new deadline, but the ticker sees only the stored agreement.
			if tc.change == "existing deadline" || tc.change == "added deadline" {
				if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
				stored := advancedScheduleNative(t, repo, ws).IssueSLAs
				if len(stored) != 1 || stored[0].ID != prior.ID || stored[0].IssueID != issue.ID ||
					stored[0].RuleID != first.ID || stored[0].Status != "active" || !stored[0].DueAt.Equal(prior.DueAt) {
					t.Fatalf("stored deadlines: %+v", stored)
				}
			}
		})
	}
}
