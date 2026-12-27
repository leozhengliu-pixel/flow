package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func issueBatchTargetFixture(t *testing.T) (scaleFixture, *SQLiteStore, domain.Issue, domain.Issue) {
	t.Helper()
	f, src := scaleIssuePersistenceFixture(t, nil, nil)
	neighbor := src
	neighbor.ID, neighbor.Number, neighbor.Identifier, neighbor.SortOrder = "batch-order-only", 2, "P21-2", 175
	neighbor.State = domain.WorkflowState{ID: "p21-completed", Name: "Completed", Type: "completed", TeamID: src.Team.ID}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), f.data.Workspace.URLKey, "scale_p21.issue_batch_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Issues = append(data.Issues, neighbor)
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		data.Comments[neighbor.ID] = []domain.Comment{{ID: "order-comment", Body: "peer", Version: 1, User: src.Creator, CreatedAt: src.CreatedAt}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, scaleIssuePersistenceView(t, f, true, false), src, neighbor
}

func runIssueBatchTarget(t *testing.T, view *SQLiteStore, workspace, id string, update domain.IssueUpdateInput, apply func(*domain.Bootstrap) error) error {
	t.Helper()
	ctx := WithMetadataOutputOwner(t.Context(), func(close func()) bool { t.Cleanup(close); return true })
	ctx = ContextWithIssueBatchUpdate(WithIssueRecordMutations(ctx, id), update)
	return view.mutateBoundedIssueBatch(ctx, workspace, "issue.batch_updated", domain.BatchIssueUpdateInput{IssueIDs: []string{id}, Update: update}, func(data *domain.Bootstrap) (string, error) {
		return "issue_batch_order_test", apply(data)
	})
}

func TestIssueBatchTargetReadOnlyBoundary(t *testing.T) {
	f, view, src, neighbor := issueBatchTargetFixture(t)
	update := domain.IssueUpdateInput{StateID: &neighbor.State.ID}
	for _, action := range []string{"edit", "comment", "parent"} {
		t.Run(action, func(t *testing.T) {
			err := runIssueBatchTarget(t, view, f.data.Workspace.URLKey, src.ID, update, func(data *domain.Bootstrap) error {
				// The same issue is both first and last in the target state.
				if len(data.Issues) != 2 || data.Issues[0].ID != src.ID {
					return fmt.Errorf("unexpected scope of %d issues", len(data.Issues))
				}
				boundary := data.Issues[1]
				if boundary.ID != neighbor.ID || boundary.Team.ID != src.Team.ID || boundary.State.ID != neighbor.State.ID || boundary.SortOrder != neighbor.SortOrder || boundary.Title != "" || len(data.Comments[neighbor.ID]) != 0 {
					return errors.New("missing ordering values or loaded unrelated content")
				}
				switch action {
				case "edit":
					data.Issues[1].Title = "out of scope"
				case "comment":
					data.Comments[neighbor.ID] = []domain.Comment{{ID: "added"}}
				case "parent":
					data.Issues[0].ParentID = &neighbor.ID
				}
				return nil
			})
			if !errors.Is(err, ErrIssueBatchWriteRefused) {
				t.Fatalf("expected scope refusal, got %v", err)
			}
		})
	}
}

func TestIssueBatchTargetNewParent(t *testing.T) {
	f, view, src, parent := issueBatchTargetFixture(t)
	workspace := f.data.Workspace.URLKey
	missing := "missing-parent"
	update := domain.IssueUpdateInput{ParentID: &missing}
	businessErr := errors.New("no such parent")
	if err := runIssueBatchTarget(t, view, workspace, src.ID, update, func(*domain.Bootstrap) error { return businessErr }); !errors.Is(err, businessErr) {
		t.Fatalf("lost callback error: %v", err)
	}
	if err := runIssueBatchTarget(t, view, workspace, src.ID, update, func(data *domain.Bootstrap) error {
		data.Issues[0].ParentID = &missing
		return nil
	}); !errors.Is(err, ErrIssueBatchWriteRefused) {
		t.Fatalf("accepted absent parent: %v", err)
	}
	// Direct callers need not duplicate the new parent in the list of children.
	// A simultaneous state update also encounters that row as a sort boundary.
	update = domain.IssueUpdateInput{ParentID: &parent.ID, StateID: &parent.State.ID}
	if err := runIssueBatchTarget(t, view, workspace, src.ID, update, func(data *domain.Bootstrap) error {
		if len(data.Issues) != 2 || data.Issues[1].ID != parent.ID || data.Issues[1].Title != parent.Title || len(data.Comments[parent.ID]) != 1 {
			return errors.New("expected the full locked parent")
		}
		data.Issues[0].ParentID = &parent.ID
		data.Issues[0].Version++
		data.Issues[1].SubIssueIDs = append(data.Issues[1].SubIssueIDs, src.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := f.db.QueryRowContext(t.Context(), `SELECT parent_id FROM issue_records WHERE workspace_key=? AND id=?`, workspace, src.ID).Scan(&got); err != nil || got != parent.ID {
		t.Fatalf("parent %q: %v", got, err)
	}
}

func TestIssueBatchTargetPeerDelete(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires concurrent transactions with row locks")
	}
	f, view, src, neighbor := issueBatchTargetFixture(t)
	workspace := f.data.Workspace.URLKey
	update := domain.IssueUpdateInput{StateID: &neighbor.State.ID}
	err := runIssueBatchTarget(t, view, workspace, src.ID, update, func(data *domain.Bootstrap) error {
		// Commit the peer deletion after the batch read and before content sync.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		result, err := f.db.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=?`, workspace, neighbor.ID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("deleted %d comments: %v", n, err)
		}
		data.Issues[0].State = neighbor.State
		data.Issues[0].Version++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=?`, workspace, neighbor.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("peer comments after batch: %d, %v", n, err)
	}
}

func TestIssueWriterMembershipOutage(t *testing.T) {
	repo, _ := scaleStoreAt(t, scaleConfig(t))
	f := seedJournalScaleDatabase(t, repo)
	view := documentPointView(t, f)
	ws := f.data.Workspace
	ctx := WithIssueRecordMutations(ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer), "issue")
	ctx = context.WithValue(ctx, failScaleQueryKey{}, "role,status FROM workspace_memberships")
	mutate := func(*domain.Bootstrap) (string, error) {
		return "", errors.New("unexpected mutation")
	}
	for _, kind := range []string{"batch", "reaction", "attachment", "delete"} {
		t.Run(kind, func(t *testing.T) {
			var err error
			switch kind {
			case "batch":
				err = view.mutateBoundedIssueBatch(ctx, ws.URLKey, "issue.batch_updated", nil, mutate)
			case "reaction":
				err = view.mutateBoundedIssueReaction(ctx, ws.URLKey, "issue.reaction_toggled", nil, mutate)
			case "attachment":
				err = view.mutateBoundedIssueAttachment(ContextWithIssueAttachmentMutation(ctx), ws.URLKey, "attachment.created", nil, mutate)
			case "delete":
				tx, beginErr := view.db.BeginTx(ctx, view.recordTxOptions())
				if beginErr != nil {
					t.Fatal(beginErr)
				}
				defer tx.Rollback()
				_, err = (&issueDeleteImage{}).actorRole(ctx, tx, ws.ID, f.data.Viewer.ID)
			}
			if !errors.Is(err, ErrDatabaseUnavailable) || errors.Is(err, ErrAuthForbidden) {
				t.Fatalf("interrupted membership check returned %v", err)
			}
		})
	}
}

func TestIssueBatchVersionsWriters(t *testing.T) {
	f, view, src, other := issueBatchTargetFixture(t)
	ws := f.data.Workspace.URLKey
	title, priority := "New title", 2
	ids := []string{other.ID, src.ID}
	seen := map[string]int64{src.ID: src.Version, other.ID: other.Version}
	var authority *WriteAuthority
	run := func(legacy bool, update domain.IssueUpdateInput, mutate func(*domain.Bootstrap) (string, error)) error {
		ctx := WithIssueRecordMutations(ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer), ids...)
		ctx = WithWriteAuthority(ctx, authority)
		input := domain.BatchIssueUpdateInput{IssueIDs: ids, Update: update}
		ctx = WithIssueBatchVersions(ctx, domain.BatchIssueUpdateInput{IssueIDs: ids, Update: update, ExpectedVersions: seen})
		if !legacy {
			return view.mutateBoundedIssueBatch(ContextWithIssueBatchUpdate(ctx, update), ws, "issue.batch_updated", input, mutate)
		}
		return f.coldLegacyWrite(WithColdWork(ctx, "batch version fixture"), ws, func(ctx context.Context, facade *SQLiteStore) error {
			if facade.BoundedMetadataEnabled() {
				t.Fatal("expected legacy writer")
			}
			return facade.mutateIssueScope(ctx, ws, "issue.batch_updated", input, mutate)
		})
	}
	if err := run(true, domain.IssueUpdateInput{Title: &title}, func(data *domain.Bootstrap) (string, error) {
		for i := range data.Issues {
			if data.Issues[i].ID == src.ID {
				data.Issues[i].Title = title
				data.Issues[i].Version++
			}
		}
		return "batch-title", nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []bool{true, false} {
		called := false
		check := func(*domain.Bootstrap) (string, error) {
			called = true
			return "", ErrNoMutation
		}
		err := run(legacy, domain.IssueUpdateInput{Title: &title}, check)
		var conflict *IssueBatchConflict
		if called || !errors.As(err, &conflict) || len(conflict.StaleIDs) != 1 || conflict.StaleIDs[0] != src.ID ||
			len(conflict.Current) != 1 || conflict.Current[0].Title != title || conflict.Current[0].Version != src.Version+1 {
			t.Fatalf("legacy=%t: expected only the edited row before callback, got %v", legacy, err)
		}
		epoch, err := f.AuthzEpoch(t.Context(), f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, invalid := range []WriteAuthority{
			{epoch: epoch, deadline: time.Now().Add(-time.Minute)},
			{epoch: epoch + "-old"},
		} {
			invalid.workspace, invalid.workspaceID, invalid.actor = ws, f.data.Workspace.ID, f.data.Viewer.ID
			authority = &invalid
			err = run(legacy, domain.IssueUpdateInput{Title: &title}, check)
			if called || !errors.Is(err, ErrAuthForbidden) || errors.As(err, &conflict) {
				t.Fatalf("legacy=%t: invalid authority returned %v", legacy, err)
			}
		}
		authority = nil
		err = run(legacy, domain.IssueUpdateInput{Priority: &priority}, check)
		if !called || err != nil && !errors.Is(err, ErrNoMutation) {
			t.Fatalf("legacy=%t: disjoint update refused: %v", legacy, err)
		}
	}
}
