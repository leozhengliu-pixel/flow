package main

import (
	"context"
	"errors"
	"strings"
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
				} else if !errors.Is(err, store.ErrColdMetadataBusy) || !refused() || !strings.Contains(err.Error(), "retry") {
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

func TestToolRequestSlotWait(t *testing.T) {
	l := newToolCallLimiter(1)
	ctx, _ := store.WithInteractiveWrite(t.Context(), time.Now().Add(30*time.Millisecond))
	held, release, err := l.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	guard, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	nested, stop := context.WithTimeout(held, time.Second)
	defer stop()
	_, drop, err := l.acquire(nested)
	if err != nil {
		t.Fatal(err)
	}
	drop()
	left, leave := context.WithCancel(ctx)
	leave()
	if _, _, err := l.acquire(left); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller left: %v", err)
	}
	if _, _, err := l.acquire(guard); err == nil || guard.Err() != nil || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("slot wait did not refuse before caller deadline: %v", err)
	}
	if held.Err() != nil || len(l.slots) != 1 {
		t.Fatal("slot wait affected the running call")
	}
}

func TestToolRequestBusyOrDenied(t *testing.T) {
	ctx, _ := store.WithInteractiveWrite(t.Context(), time.Time{})
	for _, err := range []error{store.ErrColdMetadataBusy, store.ErrMetadataWorkBudget, store.ErrDatabaseUnavailable} {
		got := publicToolError(ctx, "list_views", workspaceProjectionError{cause: err})
		if !errors.Is(got, err) || !strings.Contains(got.Error(), "busy") || !strings.Contains(got.Error(), "retry") {
			t.Errorf("read refusal: %v", got)
		}
	}
	if got := publicToolError(ctx, "list_views", workspaceProjectionError{cause: store.ErrAuthForbidden}); got.Error() != "workspace access denied" {
		t.Fatal(got)
	}
}

func TestToolRequestCredentialCheck(t *testing.T) {
	s, actor := toolWaitFixture(t)
	actor.APIKey.ID = "missing"
	actor.APIKey.SecretHash = "missing"
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := s.callFlowTool(ctx, actor, "list_issues", map[string]any{}); err == nil || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("credential read: %v", err)
	}
	if _, err := s.callFlowTool(t.Context(), actor, "list_issues", map[string]any{}); err == nil || err.Error() != "credential access was revoked" {
		t.Fatalf("missing credential: %v", err)
	}
}
