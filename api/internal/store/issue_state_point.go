package store

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

var errStateNeedsInstall = errors.New("issue state needs the family or metadata writer")

// The HTTP handler asks for the family and supplies up to two ordering
// boundaries in the destination state. Keep both, even if they name one row.
func (s *SQLiteStore) pointStateID(ctx context.Context, workspace string, scope IssueMutationScope) string {
	input, ok := scope.Payload.(domain.IssueUpdateInput)
	if s.coordinator == nil || !ok || input.StateID == nil || *input.StateID == "" || !scope.IncludeFamily ||
		scope.NewParentID != "" || len(scope.RelatedIDs) > 2 || issueRenumbering(ctx) ||
		ChatMutationKey(ctx) != "" || !s.BoundedMetadataEnabled() || !s.RecordJournalReady() {
		return ""
	}
	read, _ := ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead)
	if !read.HasPointPolicy() || !read.pointPolicyNeutral || read.pointEpoch == "" || read.owner == nil ||
		read.owner.store != s || read.query.Workspace != workspace ||
		!reflect.DeepEqual(input, domain.IssueUpdateInput{StateID: input.StateID, ExpectedVersion: input.ExpectedVersion}) {
		return ""
	}
	return *input.StateID
}

// Match the workflow owner's team-specific catalog before shared defaults.
// No backlog transitions (triage), automatic assignment or related writes.
func pointWorkflowState(data *domain.Bootstrap, issue domain.Issue, stateID string) (domain.WorkflowState, bool) {
	team := issue.Team.ID
	if team == "" || issue.ParentID != nil || len(issue.SubIssueIDs) != 0 || issue.State.Type == "backlog" ||
		data.TeamSettings[team].AutoCloseSubIssues {
		return domain.WorkflowState{}, false
	}
	owner, ok := domain.WorkflowOwner(data.TeamSettings, team)
	if !ok {
		return domain.WorkflowState{}, false
	}
	if !slices.ContainsFunc(data.States, func(state domain.WorkflowState) bool { return state.TeamID == owner }) {
		owner = ""
	}
	for _, state := range data.States {
		if state.TeamID == owner && state.ID == stateID {
			// applyCycleAutomation cannot assign an already scheduled issue.
			// Neither supported transition activates a started-only rule.
			cycles := data.CycleSettings[team]
			if issue.CycleID == nil && cycles.Enabled && (cycles.AutoAddCompleted && state.Type == "completed" ||
				cycles.AutoAddDueDate && issue.DueDate != nil) {
				return domain.WorkflowState{}, false
			}
			return state, state.Type == "unstarted" || state.Type == "completed"
		}
	}
	return domain.WorkflowState{}, false
}

// Sample the workflow versions before the authoritative stamp. The shared
// target row excludes a delete that would otherwise count references before
// this writer commits. The counters exclude changes to workflow inheritance.
func lockPointWorkflow(ctx context.Context, tx *sqlTx, workspace, stateID string, source *metadataLogicalSource) error {
	binding := issueCreateSession{workspace: workspace, target: issueCreateProjectTarget{state: stateID}}
	versions, err := binding.readWorkflowVersions(ctx, tx, "")
	if err != nil {
		return err
	}
	stamp, err := readMetadataStampWithCoverage(ctx, tx, workspace)
	if err != nil {
		return err
	}
	if source.behind.Load() || source.Stamp() != stamp {
		return errMutationCopyStale
	}
	if len(versions) != 2 {
		return errStateNeedsInstall
	}
	err = binding.lockWorkflow(ctx, tx, versions)
	if errors.Is(err, errFieldVersionConflict) {
		// A peer may have deleted the state after our first stamp check.
		current, readErr := readMetadataStampWithCoverage(ctx, tx, workspace)
		if readErr != nil {
			return readErr
		}
		if current != stamp {
			return errMutationCopyStale
		}
		return errStateNeedsInstall
	}
	return err
}

// Only the state type can change a contribution. Include unchanged boundary
// rows for the first history point of any other project, as the full path does.
func (s *SQLiteStore) prepareStateProgress(ctx context.Context, tx *sqlTx, workspace string, data *domain.Bootstrap, inputs *issueHotInputs, id string, state domain.WorkflowState) error {
	if inputs == nil {
		return nil
	}
	after := slices.Clone(data.Issues)
	for i := range after {
		if after[i].ID == id {
			after[i].State = state
		}
	}
	projects, err := inputs.progressProjects(ctx, data.Issues, after, data.TeamSettings, nil)
	if err != nil || len(projects) == 0 {
		return err
	}
	queued, err := s.deferIssueProgress(ctx, tx, workspace, projects)
	if err != nil {
		return err
	}
	if !queued {
		return errStateNeedsInstall
	}
	return nil
}

func pointStatePostimage(previous map[string]domain.Issue, issues []domain.Issue, target *domain.Issue, original domain.Issue, state domain.WorkflowState) bool {
	if len(issues) != len(previous) || target.ID != original.ID || target.State != state {
		return false
	}
	seen := make(map[string]bool, len(issues))
	for i := range issues {
		item := &issues[i]
		before, ok := previous[item.ID]
		if !ok || seen[item.ID] {
			return false
		}
		seen[item.ID] = true
		if item.ID == original.ID {
			if item != target {
				return false
			}
			before = original
			before.State, before.StatusChangedAt = state, item.StatusChangedAt
			before.UpdatedAt, before.SortOrder = item.UpdatedAt, item.SortOrder
			before.CompletedAt, before.CanceledAt = item.CompletedAt, item.CanceledAt
			before.SLABreachesAt, before.SLAType = item.SLABreachesAt, item.SLAType
		}
		if !reflect.DeepEqual(&before, item) {
			return false
		}
	}
	return seen[original.ID]
}
