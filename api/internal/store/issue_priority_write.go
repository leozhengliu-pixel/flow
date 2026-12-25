package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"

	"flow/api/internal/domain"
)

var errPriorityNeedsInstall = errors.New("issue priority requires synchronous progress initialization")

// Only the point handler carries the policy epoch checked by the transaction.
// Comparing the whole input keeps new fields on the serialized path by default.
func (s *SQLiteStore) priorityPointWrite(ctx context.Context, workspace string, scope IssueMutationScope) bool {
	input, ok := scope.Payload.(domain.IssueUpdateInput)
	if !ok || input.Priority == nil || len(scope.RelatedIDs) != 0 || scope.IncludeFamily || scope.NewParentID != "" ||
		!s.BoundedMetadataEnabled() || !s.RecordJournalReady() || issueRenumbering(ctx) || ChatMutationKey(ctx) != "" {
		return false
	}
	read, _ := ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead)
	return read.HasPointPolicy() && read.pointPolicyNeutral && read.pointEpoch != "" && read.owner != nil &&
		read.owner.store == s && read.query.Workspace == workspace &&
		reflect.DeepEqual(input, domain.IssueUpdateInput{Title: input.Title, Priority: input.Priority, ExpectedVersion: input.ExpectedVersion})
}

// Take the policy and a retained source under the same installation barrier.
// No database call or traversal under mu. All selectors use this one source.
func (s *SQLiteStore) issuePointImage(ctx context.Context, workspace string, archive bool) (domain.Bootstrap, *metadataLogicalSource, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	data, found, err := s.storedWorkspaceForReadLocked(ctx, workspace)
	if err != nil {
		return domain.Bootstrap{}, nil, err
	}
	if !found {
		return domain.Bootstrap{}, nil, sql.ErrNoRows
	}
	src, err := s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	if err != nil {
		return domain.Bootstrap{}, nil, err
	}
	if archive {
		if src.behind.Load() || src.Stamp().revision < 0 || data.Workspace.ID == "" || src.Stamp().workspaceID != data.Workspace.ID {
			src.Release()
			return domain.Bootstrap{}, nil, errMutationCopyStale
		}
		return data, src, nil
	}
	read := ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead)
	if src.behind.Load() || data.Workspace.ID != read.pointStamp.workspaceID || src.Stamp().workspaceID != data.Workspace.ID {
		src.Release()
		return domain.Bootstrap{}, nil, errPriorityNeedsInstall
	}
	return data, src, nil
}

func (s *SQLiteStore) issueInputSource(ctx context.Context, workspace string, src *metadataLogicalSource) (*metadataLogicalSource, error) {
	if src == nil {
		return s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	}
	if err := src.Retain(); err != nil {
		return nil, err
	}
	return src, nil
}

// Cycle settings can change without advancing the authorization epoch.
// For priority edits read both the epoch and the retained image's revision
// after locking the issue, before running any automation.
func (s *SQLiteStore) issuePointEpoch(ctx context.Context, tx *sqlTx, read *IssueWriteAuthorizationRead, priority *metadataLogicalSource) (string, error) {
	if priority == nil {
		return readAuthzEpoch(ctx, tx, read.pointStamp.workspaceID)
	}
	stamp, epoch, err := s.accessStampAndEpochFrom(ctx, tx, read.query.Workspace)
	if err == nil && stamp.workspaceID != read.pointStamp.workspaceID {
		return "", ErrAuthForbidden
	}
	if err == nil && (priority.behind.Load() || priority.Stamp() != stamp) {
		return "", errMutationCopyStale
	}
	return epoch, err
}

// A priority edit leaves progress contributions unchanged. An empty history
// still needs its first point. Schedule it before the callback or roll back
// and use the synchronous writer, never replay a callback for this fallback.
func (s *SQLiteStore) preparePriorityProgress(ctx context.Context, tx *sqlTx, workspace string, data *domain.Bootstrap, inputs *issueHotInputs) error {
	if inputs == nil {
		return nil
	}
	projects, err := inputs.progressProjects(ctx, data.Issues, data.Issues, data.TeamSettings, nil)
	if err != nil || len(projects) == 0 {
		return err
	}
	queued, err := s.deferIssueProgress(ctx, tx, workspace, projects, nil, nil)
	if err != nil {
		return err
	}
	if !queued {
		return errPriorityNeedsInstall
	}
	return nil
}

// The callback may also apply cycle automation or update SLA display fields.
// It cannot move, renumber or change the contribution of any issue.
func priorityPostimage(previous map[string]domain.Issue, issues []domain.Issue, id string, title *string) bool {
	if len(previous) != len(issues) {
		return false
	}
	found := false
	for i := range issues {
		issue := &issues[i]
		before, ok := previous[issue.ID]
		if !ok {
			return false
		}
		if issue.ID == id {
			if found {
				return false
			}
			found = true
			// A title edit has no effect on the project contribution. Accept
			// exactly the normalized request value on the locked target row.
			if title != nil {
				before.Title = *title
			}
			before.Priority, before.PriorityLabel = issue.Priority, issue.PriorityLabel
			before.UpdatedAt, before.CycleID = issue.UpdatedAt, issue.CycleID
			before.SLABreachesAt, before.SLAType = issue.SLABreachesAt, issue.SLAType
		}
		if !reflect.DeepEqual(&before, issue) {
			return false
		}
	}
	return found
}
