package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func toolWaitFixture(t *testing.T) (*server, mcpActor) {
	t.Helper()
	repo, err := store.OpenDatabase(platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	view, err := repo.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	actor := mcpActor{WorkspaceKey: f.data.Workspace.URLKey, User: f.data.Viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	return &server{store: view, uploadPath: t.TempDir()}, actor
}

func TestToolRequestViewWait(t *testing.T) {
	s, actor := toolWaitFixture(t)
	view := s.store
	for _, tc := range []struct {
		name, tool string
		limit      int
		wait       time.Duration
	}{
		{"cancel", "list_issues", 1, time.Minute},
		{"timeout", "list_issues", 1, 30 * time.Millisecond},
		{"full", "list_issues", 0, time.Minute},
		{"compatibility", "list_views", 0, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view.SetLegacyViewQueueForTesting(tc.limit, tc.wait)
			ctx, refused, end := store.WithLegacyViewBusyRecorder(t.Context())
			defer end()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			release := sync.OnceFunc(view.HoldLegacyViewLaneForTesting())
			defer release()
			done := make(chan error, 1)
			go func() { _, err := s.callFlowTool(ctx, actor, tc.tool, map[string]any{}); done <- err }()
			if tc.name == "cancel" {
				scaleWait(t, func() bool { return view.LegacyViewWaitingForTesting() == 1 })
				cancel()
			}
			select {
			case err := <-done:
				release()
				if tc.name == "cancel" {
					if !errors.Is(err, context.Canceled) || refused() {
						t.Fatalf("cancel: %v, refused=%v", err, refused())
					}
				} else if !errors.Is(err, store.ErrColdMetadataBusy) || !refused() {
					t.Fatalf("wait: %v, refused=%v", err, refused())
				}
			case <-time.After(time.Second):
				release()
				<-done
				t.Fatal("tool still waiting for a held view lane")
			}
		})
	}
	if _, err := s.callFlowTool(t.Context(), actor, "list_views", map[string]any{}); err != nil {
		t.Fatal(err)
	}
}
