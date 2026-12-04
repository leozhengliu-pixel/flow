package main

import (
	"context"
	"errors"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) queueTriageRecovery(ctx context.Context, workspace string, teams map[string]domain.TeamSettings, now time.Time) error {
	if !s.agent.Enabled {
		return nil
	}
	metadata, ok := s.store.WorkspaceSettingsMetadata(workspace)
	if !ok || !triageIntelligenceEnabled(metadata.WorkspaceSettings) || agentWorkspacePolicy(metadata.WorkspaceSettings, "") != nil {
		return nil
	}
	var result error
	for team, settings := range teams {
		if !settings.TriageEnabled {
			continue
		}
		for _, pending := range []bool{true, false} {
			key := struct {
				workspace, team string
				pending         bool
			}{workspace, team, pending}
			age := triageAIUpgradeRetry
			if pending {
				age = s.triageIntelligenceTimeout() + 30*time.Second
			}
			var cursor store.TriageRecoveryCursor
			if value, ok := s.triageRecoveryCursor.Load(key); ok {
				cursor = value.(store.TriageRecoveryCursor)
			}
			next, err := s.store.QueueTriageRecovery(ctx, workspace, team, pending, now.Add(-age), cursor)
			if err != nil {
				result = errors.Join(result, err)
			} else if next.ID == "" {
				s.triageRecoveryCursor.Delete(key)
			} else {
				s.triageRecoveryCursor.Store(key, next)
			}
		}
	}
	return result
}
