package store

import (
	"context"

	"flow/api/internal/domain"
)

// The plan belongs to one HTTP mutation, including its retries. Only the
// committed attempt can provide the ID used by the live lookup.
type projectJournalReceipt struct {
	project, viewer, workspaceID, eventID string
}

func (p *PostCommitPlan) RequestProjectBarrier(project, viewer string) {
	if p.event == "project.updated" && project != "" && viewer != "" {
		p.projectBarrier = &projectJournalReceipt{project: project, viewer: viewer}
	}
}

func recordProjectJournalCommit(ctx context.Context, workspaceID, viewer string, event domain.DomainEvent) {
	plan, _ := ctx.Value(postCommitPlanKey{}).(*PostCommitPlan)
	if plan == nil || plan.projectBarrier == nil || event.Type != plan.event {
		return
	}
	receipt := plan.projectBarrier
	if event.AggregateID == receipt.project && receipt.viewer == viewer {
		receipt.workspaceID, receipt.eventID = workspaceID, event.ID
	}
}

// Resolve only after the scoped writer returned success and released its
// transaction, write lock and coordinator. A no-op has no new position.
func (s *SQLiteStore) ProjectJournalBarrier(ctx context.Context, workspace string, plan *PostCommitPlan) (JournalBarrier, error) {
	if plan == nil || plan.projectBarrier == nil || plan.projectBarrier.eventID == "" {
		return JournalBarrier{}, ErrRecordJournalUnavailable
	}
	receipt := plan.projectBarrier
	return s.ReadJournalBarrier(ctx, workspace, receipt.workspaceID, receipt.viewer, receipt.eventID)
}
