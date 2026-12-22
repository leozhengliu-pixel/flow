package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Replay the three issue creates in realtime probe setup. All three use
// the same ordinary session. Only the first has a project and state.
func TestIssueCreateProjectAfterTeamUnlocked(t *testing.T) {
	f, _, ws := summaryCompactFixture(t)
	w, actor := f.data.Workspace, f.data.Viewer
	ctx := ContextWithActor(t.Context(), actor)
	pass, err := f.runProjectCompactPass(ctx, ws, w.ID, 64, time.Millisecond)
	if err != nil || !pass.exhausted {
		t.Fatalf("compact remaining parents: %+v %v", pass, err)
	}
	splitDetailCompactPhase(t, f, projectSplitComplete)
	_, token, err := f.createSession(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	var coordinated int
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
		coordinated++
		return apply()
	}))

	team := f.data.Teams[0]
	private := domain.Team{ID: "after-team-private", Key: "PRVRIG", Name: "Probe private", Private: true}
	project, state := "after-team-project", "ci-state-0"
	input := domain.ProjectMutationInput{Name: &project, TeamIDs: []string{team.ID}}
	err = view.CreateProjectRecord(ctx, ws, input, func(data *domain.Bootstrap, position *float64) (string, error) {
		if position == nil || len(data.ProjectStatuses) == 0 {
			return "", ErrBoundedMetadataCoverage
		}
		now := time.Now().UTC()
		data.Projects = []domain.Project{{ID: project, Name: project, TeamIDs: input.TeamIDs, Position: *position, Status: data.ProjectStatuses[0], CreatedAt: now, UpdatedAt: now}}
		return project, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = view.CreateTeamRecords(ctx, ws, map[string]any{"private": true}, TeamCreateWrite{TeamID: private.ID}, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, private)
		data.States = append(data.States, domain.WorkflowState{ID: "after-team-state", TeamID: private.ID, Type: "unstarted", Name: "Ready"})
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[private.ID] = domain.TeamSettings{TeamID: private.ID, Access: "private"}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := view.ChangeTeamMembership(ctx, TeamMembershipChangeRequest{WorkspaceID: w.ID, TeamID: private.ID, UserID: actor.ID, Member: true, Role: "owner", RetryConcurrentWrites: true}); err != nil {
		t.Fatal(err)
	}

	var delivered []string
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "issue.created" {
			delivered = append(delivered, event.AggregateID)
		}
	})
	for i, in := range []domain.IssueCreateInput{
		{Title: "Project probe", TeamID: team.ID, StateID: &state, ProjectID: &project},
		{Title: "Search probe", TeamID: team.ID},
		{Title: "Private probe", TeamID: private.ID},
	} {
		id := fmt.Sprintf("probe-%d", i)
		callbacks, held := 0, false
		locks, full, locked := coordinated, residentReloadFulls.Load(), lockedFullReloads.Load()
		var trace WorkspaceReloadTrace
		projectLinkWrite(t, func(ctx context.Context) error {
			ctx = WithWorkspaceReloadTrace(ContextWithActor(ctx, actor), &trace)
			ctx, err := view.WithIssueCreateSession(ctx, ws, w.ID, token, in, allowProjectFixtureMethod)
			if err != nil {
				return err
			}
			ctx, _ = WithPostCommitPlan(WithIssueRecordMutations(ctx), "issue.created")
			return view.MutateWorkspaceWithAggregate(ctx, ws, "issue.created", in, func(data *domain.Bootstrap) (string, error) {
				callbacks++
				if view.writeMu.TryLock() {
					view.writeMu.Unlock()
				} else {
					held = true
				}
				j := slices.IndexFunc(data.Teams, func(v domain.Team) bool { return v.ID == in.TeamID })
				if j < 0 || data.Viewer.ID != actor.ID {
					return "", fmt.Errorf("missing team or actor for %s", id)
				}
				target := data.Teams[j]
				now := time.Now().UTC()
				n := data.NextIssueNumber
				issue := domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", target.Key, n), Number: n, Version: 1, Team: target, Title: in.Title, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now}
				if len(data.States) == 0 {
					return "", fmt.Errorf("missing workflow for %s", id)
				}
				issue.State = data.States[0]
				if in.ProjectID != nil {
					k := slices.IndexFunc(data.States, func(s domain.WorkflowState) bool { return s.ID == state })
					if k < 0 || len(data.Projects) != 1 || data.Projects[0].ID != project {
						return "", fmt.Errorf("missing state or project for %s", id)
					}
					issue.State = data.States[k]
					issue.Project = &domain.ProjectSummary{ID: project, Name: project}
				}
				data.Issues = append(data.Issues, issue)
				return id, nil
			})
		})
		if callbacks != 1 || len(delivered) != i+1 || delivered[i] != id {
			t.Fatalf("%s callbacks=%d events=%v", id, callbacks, delivered)
		}
		full, locked = residentReloadFulls.Load()-full, lockedFullReloads.Load()-locked
		if held || coordinated != locks || full != 0 || locked != 0 || trace.FullAttempts != 0 {
			t.Errorf("%s callback locked=%t coordinator=%d full reloads=%d locked reloads=%d trace=%+v", id, held, coordinated-locks, full, locked, trace)
		}
		var count int
		err = f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type=? AND aggregate_id=?", w.ID, "issue.created", id).Scan(&count)
		if err != nil || count != 1 {
			t.Fatalf("%s committed events=%d err=%v", id, count, err)
		}
		if i == 0 {
			var source string
			if err := f.db.QueryRowContext(ctx, "SELECT id FROM domain_events WHERE workspace_id=? AND event_type=? AND aggregate_id=?", w.ID, "issue.created", id).Scan(&source); err != nil {
				t.Fatal(err)
			}
			want := "pg" + progressJobKey(w.ID, project) + ":" + source
			var job string
			if err := f.db.QueryRowContext(ctx, "SELECT id FROM post_commit_jobs WHERE workspace_key=? AND kind=? AND id=?", ws, PostCommitProjectProgress, want).Scan(&job); err != nil || job != want {
				t.Fatalf("missing progress job for issue %s: %v", id, err)
			}
		}
	}
}
