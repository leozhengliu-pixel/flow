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
	if ok && !triageIntelligenceEnabled(metadata.WorkspaceSettings) {
		s.triageRecoveryCursor.Delete(workspace)
		return nil
	}
	if !ok || agentWorkspacePolicy(metadata.WorkspaceSettings, "") != nil {
		return nil
	}
	// Replace one workspace's pages together. Keep the last successful page
	// on a read error, and omit teams that no longer run recovery.
	type page struct {
		team    string
		pending bool
	}
	// Each replacement has its own identity for the idle sweep.
	type pages map[page]store.TriageRecoveryCursor
	var cursors pages
	if previous, ok := s.triageRecoveryCursor.Load(workspace); ok {
		cursors = *previous.(*pages)
	}
	remaining := make(pages)
	var result error
	for team, settings := range teams {
		if !settings.TriageEnabled {
			continue
		}
		for _, pending := range []bool{true, false} {
			key := page{team, pending}
			age := triageAIUpgradeRetry
			if pending {
				age = s.triageIntelligenceTimeout() + 30*time.Second
			}
			cursor := cursors[key]
			next, err := s.store.QueueTriageRecovery(ctx, workspace, team, pending, now.Add(-age), cursor)
			if err != nil {
				result = errors.Join(result, err)
				next = cursor
			}
			if next.ID != "" {
				remaining[key] = next
			}
		}
	}
	if len(remaining) == 0 {
		s.triageRecoveryCursor.Delete(workspace)
	} else {
		s.triageRecoveryCursor.Store(workspace, &remaining)
	}
	return result
}
