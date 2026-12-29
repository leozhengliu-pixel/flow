package main

import (
	"context"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) queueTriageRecovery(ctx context.Context, workspace string, teams map[string]domain.TeamSettings, now time.Time) error {
	if !s.agent.Enabled {
		return nil
	}
	metadata, ok := s.store.WorkspaceSettingsMetadata(workspace)
	if ok && !triageIntelligenceEnabled(metadata.WorkspaceSettings) {
		s.triageRecoveryCursor.Delete(workspace)
		return nil
	}
	if !ok || agentWorkspacePolicy(metadata.WorkspaceSettings, "") != nil {
		return nil
	}
	var cursors store.TriageRecoveryPages
	if previous, ok := s.triageRecoveryCursor.Load(workspace); ok {
		cursors = *previous.(*store.TriageRecoveryPages)
	}
	remaining, err := s.store.QueueTriageRecoveryPages(ctx, workspace, teams, now.Add(-s.triageIntelligenceTimeout()-30*time.Second), now.Add(-triageAIUpgradeRetry), cursors)
	// Each replacement has its own identity for the idle sweep.
	if len(remaining) == 0 {
		s.triageRecoveryCursor.Delete(workspace)
	} else {
		s.triageRecoveryCursor.Store(workspace, &remaining)
	}
	return err
}
