package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

type reloadCancelTestKey struct{}

func TestWorkspaceReloadCanceledAtCommit(t *testing.T) {
	for dialect, pair := range peerStoreSets(t) {
		t.Run(dialect, func(t *testing.T) {
			writer := pair[1]
			workspace, _ := peerWorkspace(t, writer)
			before, err := writer.retainMetadataLogicalSource(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer before.Release()
			const labelID = "reload-cancel-label"
			if err := pair[0].MutateWorkspace(WithColdWork(t.Context(), "reload cancellation fixture"), workspace, "label.created", labelID, nil, func(data *domain.Bootstrap) error {
				data.Labels = append(data.Labels, domain.IssueLabel{ID: labelID, Name: "Reload cancellation"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			// With one connection, a successful ping after cancellation
			// proves database/sql already rolled the read transaction back.
			writer.db.SetMaxOpenConns(1)
			ctx, cancel := context.WithCancel(context.WithValue(t.Context(), reloadCancelTestKey{}, true))
			defer cancel()
			entered, resume := make(chan struct{}), make(chan struct{})
			defer close(resume)
			writer.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
				if tx.context().Value(reloadCancelTestKey{}) == true {
					close(entered)
					<-resume
				}
			}})
			defer writer.db.commitHooks.Store(nil)

			done := make(chan error, 1)
			go func() { done <- writer.ReloadWorkspace(ctx, workspace) }()
			select {
			case err := <-done:
				t.Fatalf("reload returned before commit: %v", err)
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("the workspace reload did not reach commit")
			}
			cancel()
			pingCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			if err := writer.db.PingContext(pingCtx); err != nil {
				t.Fatalf("canceled reload did not return its connection: %v", err)
			}
			resume <- struct{}{}
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("reload returned %v, want context.Canceled", err)
			}
			after, err := writer.retainMetadataLogicalSource(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			after.Release()
			if after != before {
				t.Fatal("canceled reload installed a generation")
			}
			if err := writer.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			data, ok := writer.WorkspaceMetadataFields(workspace, "labels")
			if !ok || !slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == labelID && label.Name == "Reload cancellation" }) {
				t.Fatal("retry did not recover the committed label")
			}
		})
	}
}
