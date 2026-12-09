package main

import (
	"context"
	"time"
)

// generateRecurringWorkspaceTick owns occurrences through their publications.
func (s *server) generateRecurringWorkspaceTick(ctx context.Context, key string, now time.Time) error {
	ctx, closeOutputs := beginIndependentMetadataOutputReads(ctx)
	defer closeOutputs()
	_, err := s.generateWorkspaceRecurringIssues(ctx, key, now)
	return err
}
