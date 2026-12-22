package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"

	"flow/api/internal/domain"
)

const (
	coldDispatchRead  = "server/oauth_authorized_applications.go:listAuthorizedApplications"
	coldDispatchWrite = "server/settings_features.go:createProjectStatus"
)

func TestColdDispatchRegistrationAndCancellation(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	before := scaleHead(t, f)
	run := func(context.Context, *SQLiteStore) error {
		t.Fatal("refused consumer entered the cold lifetime")
		return nil
	}
	for _, consumer := range []string{"missing", "server/issue_record_aliases.go:buildIssueRecordAuthorizationData"} {
		err := f.WithColdMetadataRead(t.Context(), consumer, run)
		if !errors.Is(err, ErrBoundedMetadataCoverage) {
			t.Fatal("invalid cold registration was admitted", consumer, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := f.WithColdMetadataRead(ctx, coldDispatchRead, run); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cold read returned %v", err)
	}
	if err := f.WithColdMetadataMutation(ctx, coldDispatchWrite, workspace, "project_status.created", nil, run); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cold write returned %v", err)
	}
	if len(f.metadataResidency.coldSlot) != 0 || scaleHead(t, f) != before {
		t.Fatal("cold refusal retained the slot or advanced the journal")
	}
}

func TestColdDispatchNestedAndPublication(t *testing.T) {
	f, view, workspace := scaleColdReadFixture(t)
	// Publish the writer's own native postimage. The path from a known
	// publication needs more work than this fixture admits
	// (TestUnpublishedWriteStaysMarkedUntilRefreshed).
	forgetColdPublications(view.metadataResidency, workspace)
	expected, found := f.WorkspaceMetadata(workspace)
	if !found {
		t.Fatal("owned source missing")
	}
	const event = "project_status.created"
	status := domain.ProjectStatus{ID: "sw191-project-status", Name: "New status", Type: "planned", Position: float64(len(expected.ProjectStatuses))}
	containsStatus := func(data domain.Bootstrap) bool { return slices.Contains(data.ProjectStatuses, status) }
	err := view.WithColdMetadataRead(t.Context(), coldDispatchRead, func(ctx context.Context, facade *SQLiteStore) error {
		if facade == view || facade.BoundedMetadataEnabled() || facade.db != view.db || len(view.metadataResidency.coldSlot) != 1 {
			t.Fatal("cold dispatch changed database ownership or admission")
		}
		actual, found := facade.WorkspaceMetadata(workspace)
		if !found || !reflect.DeepEqual(actual, expected) {
			t.Fatal("cold dispatch changed accepted native inputs")
		}
		if err := facade.WithColdMetadataRead(ctx, coldDispatchRead, func(_ context.Context, nested *SQLiteStore) error {
			if nested != facade || len(view.metadataResidency.coldSlot) != 1 {
				t.Fatal("nested facade read acquired a second lifetime")
			}
			return nil
		}); err != nil {
			return err
		}
		mutated := false
		if err := facade.MutateWorkspace(ctx, workspace, event, status.ID, nil, func(*domain.Bootstrap) error {
			mutated = true
			return nil
		}); !errors.Is(err, ErrBoundedMetadataCoverage) || mutated {
			t.Fatal("read-only cold facade accepted a write", err)
		}
		payload := map[string]any{"name": status.Name}
		return facade.WithColdMetadataMutation(ctx, coldDispatchWrite, workspace, event, payload, func(ctx context.Context, nested *SQLiteStore) error {
			if nested != facade || nested.coldWrite == nil || nested.writeMu.shared != &view.writeMu || len(view.metadataResidency.coldSlot) != 1 {
				t.Fatal("nested cold writer lost its shared publication lifetime")
			}
			if err := nested.MutateWorkspace(ctx, workspace, event, status.ID, payload, func(data *domain.Bootstrap) error {
				data.ProjectStatuses = append(data.ProjectStatuses, status)
				return nil
			}); err != nil {
				return err
			}
			return nested.WithColdMetadataRead(ctx, coldDispatchRead, func(_ context.Context, borrowed *SQLiteStore) error {
				current, found := borrowed.WorkspaceMetadata(workspace)
				if borrowed != facade || !found || !containsStatus(current) {
					t.Fatal("nested cold reader lost the committed postimage")
				}
				return nil
			})
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.metadataResidency.coldSlot) != 0 || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("cold dispatch retained admission after output")
	}
	if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	persisted, _ := f.WorkspaceMetadata(workspace)
	if !containsStatus(persisted) {
		t.Fatal("cold dispatch failed to persist its postimage")
	}
	if err := view.WithColdMetadataRead(t.Context(), coldDispatchRead, func(_ context.Context, facade *SQLiteStore) error {
		current, found := facade.WorkspaceMetadata(workspace)
		if !found || !containsStatus(current) {
			t.Fatal("parent installed generation missed the cold write")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := view.WithColdMetadataMutation(t.Context(), coldDispatchWrite, workspace, "issue.updated", nil, func(context.Context, *SQLiteStore) error {
		t.Fatal("unintegrated issue writer was admitted")
		return nil
	}); !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatal("unintegrated writer changed its refusal", err)
	}
}

type waitingContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestColdDispatchCancellationAndLifetime(t *testing.T) {
	_, view, _ := scaleColdReadFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- view.WithColdMetadataRead(t.Context(), coldDispatchRead, func(context.Context, *SQLiteStore) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	ctx, cancel := context.WithCancel(t.Context())
	waiting := &waitingContext{Context: ctx, waiting: make(chan struct{})}
	second := make(chan error, 1)
	go func() {
		second <- view.WithColdMetadataRead(waiting, coldDispatchRead, func(context.Context, *SQLiteStore) error {
			t.Error("cancelled cold waiter entered the callback")
			return nil
		})
	}()
	<-waiting.waiting
	cancel()
	if err := <-second; !errors.Is(err, context.Canceled) || len(view.metadataResidency.coldSlot) != 1 {
		close(release)
		<-first
		t.Fatal("cancelled wait released another operation's lifetime", err)
	}
	close(release)
	if err := <-first; err != nil || len(view.metadataResidency.coldSlot) != 0 || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("cold output lifetime leaked admission", err)
	}
}
