package store

import (
	"encoding/json"
	"errors"
	"testing"

	"flow/api/internal/domain"
)

// Force the scoped writer even in a stack that has a separate summary fast
// path. Only a committed, installed and published attempt may supply a name.
func TestProjectDisplayReceiptCommit(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer
	ctx := t.Context()
	const id = "d3-receipt-commit"
	const event = "project.updated"
	if err := f.MutateWorkspace(WithColdWork(ctx, "display receipt fixture"), ws, "test.display_receipt", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, Summary: "before", TeamIDs: []string{data.Teams[0].ID}, Status: data.ProjectStatuses[0], Lead: &owner, Creator: &owner, CreatorID: owner.ID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := documentPointView(t, f)
	actor, err := f.UpdateProfile(ctx, owner.ID, "D3 committed", owner.Name, owner.AvatarURL)
	if err != nil {
		t.Fatal(err)
	}
	write, plan := WithPostCommitPlan(ContextWithActor(ctx, actor), event)
	scope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: id}}}
	summary := "changed"
	retryNoop, retried := false, false
	edit := func() error {
		return view.MutateWorkspaceScopedWithAggregate(WithScopedSelectionWrite(write), ws, event, domain.ProjectMutationInput{Summary: &summary}, scope, func(data *domain.Bootstrap) (string, error) {
			plan.Reset()
			if len(data.Projects) != 1 || data.Projects[0].ID != id {
				t.Fatal("wrong scoped input")
			}
			if retryNoop {
				if plan.projectDisplay != (projectDisplayReceipt{}) {
					t.Error("retry saw a previous receipt")
				}
				retried = true
				return id, ErrNoMutation
			}
			if data.Projects[0].Summary == summary {
				return id, ErrNoMutation
			}
			data.Projects[0].Summary = summary
			return id, nil
		})
	}
	check := func(summary, name string) {
		t.Helper()
		var project domain.Project
		var user domain.User
		for _, row := range []struct {
			field, id string
			dest      any
		}{{"projects", id, &project}, {"users", owner.ID, &user}} {
			var raw []byte
			if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", ws, row.field, row.id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, row.dest); err != nil {
				t.Fatal(err)
			}
		}
		if project.Summary != summary || user.DisplayName != name {
			t.Fatal("unexpected stored summary or user")
		}
	}
	check("before", owner.DisplayName)
	empty := projectDisplayReceipt{}
	published := 0
	view.SetRealtimeSink(func(workspace string, e domain.RealtimeEvent) {
		if workspace != ws || e.Type != event || e.AggregateID != id {
			return
		}
		published++
		if plan.projectDisplay != empty {
			t.Error("display escaped before publication completed")
		}
	})
	defer view.SetRealtimeSink(nil)
	failure := errors.New("reject display transaction")
	inject := failure
	view.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if !tx.metadataWritten {
			return
		}
		if plan.projectDisplay != empty {
			t.Error("display escaped before commit")
		}
		if inject != nil {
			tx.writeErr = inject
			retryNoop = errors.Is(inject, ErrConcurrentWrite)
		}
	}})
	defer view.db.commitHooks.Store(nil)
	if err := edit(); !errors.Is(err, failure) {
		t.Fatalf("expected failed commit, got %v", err)
	}
	if published != 0 || plan.projectDisplay != empty {
		t.Fatal("failed attempt published a receipt or event")
	}
	check("before", owner.DisplayName)
	// Roll back at the same late boundary, this time with a retryable
	// conflict. Simulate an edit that is a no-op on its second callback.
	inject = ErrConcurrentWrite
	if err := edit(); err != nil {
		t.Fatal(err)
	}
	if !retried || published != 0 || plan.projectDisplay != empty {
		t.Fatal("conflicted attempt escaped a no-op retry")
	}
	check("before", owner.DisplayName)
	retryNoop, inject = false, nil
	if err := edit(); err != nil {
		t.Fatal(err)
	}
	check(summary, actor.DisplayName)
	receipt := plan.projectDisplay
	if published != 1 || receipt.actor != owner.ID || receipt.name != actor.DisplayName || receipt.project != id || receipt.workspace != ws || !receipt.lead || !receipt.creator {
		t.Fatal("successful edit did not publish one event and a matching receipt")
	}
	if err := edit(); err != nil {
		t.Fatal(err)
	}
	if published != 1 || plan.projectDisplay != empty {
		t.Fatal("unchanged edit retained a receipt or emitted another event")
	}
}
