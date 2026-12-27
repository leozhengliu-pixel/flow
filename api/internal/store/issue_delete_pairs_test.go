package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueDeleteLinkedWriterPairs(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	for _, field := range []string{"releases", "issueSuggestions", "issueSlas"} {
		t.Run(field, func(t *testing.T) {
			f := newIssueDeleteFixture(t, nil)
			ws, id := f.data.Workspace.URLKey, f.selection.ID
			const key = "linked"
			now := time.Now().UTC()
			if err := f.store.MutateWorkspace(WithColdWork(t.Context(), "linked issue fixture"), ws, "test.links", id, nil, func(d *domain.Bootstrap) error {
				switch field {
				case "releases":
					d.Releases = []domain.Release{{ID: key, IssueIDs: []string{id}, CreatedAt: now, UpdatedAt: now}}
				case "issueSuggestions":
					d.IssueSuggestions = []domain.IssueSuggestion{{ID: key, IssueID: id, State: "pending", CreatedAt: now, UpdatedAt: now}}
				case "issueSlas":
					d.IssueSLAs = []domain.IssueSLA{{ID: key, IssueID: id, StartedAt: now, Status: "active"}}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			// Use the family entry directly so the edit can hold the target
			// from the start, including during discovery.
			ctx, cancel := context.WithTimeout(WithIssueRecordMutations(ContextWithActor(t.Context(), f.data.Viewer), id), 30*time.Second)
			defer cancel()
			edit, editTrace := newMutationTrace(ctx, now)
			remove, deleteTrace := newMutationTrace(ctx, now)
			held, proceed, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(proceed) })
			crossed := false
			attempts := 0
			f.store.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, run func() error) error {
				attempts++
				err := run()
				if attempts == 1 {
					if !crossed || databaseDeadlock(err) || !errors.Is(err, ErrConcurrentWrite) || f.callbacks != 0 {
						t.Errorf("first attempt: crossed=%t callbacks=%d err=%v", crossed, f.callbacks, err)
					}
					// The edit must commit after this rollback, before another attempt.
					resume()
					<-done
				}
				return err
			}))

			var editErr error
			var calls int
			go func() {
				defer close(done)
				owner := &ResourceRead{store: f.store}
				defer owner.Close()
				edit = owner.metadataOutputContext(edit)
				event, aggregate := "issue.releases_updated", id
				var payload any
				switch field {
				case "releases":
					edit = ContextWithIssueReleasesMutation(edit, id, nil)
				case "issueSuggestions":
					event, aggregate = "issue.suggestion_dismissed", key
					edit = ContextWithIssueSuggestionWrite(edit, IssueSuggestionWrite{})
				case "issueSlas":
					event, aggregate = "issue.batch_updated", "batch"
					state := "state_done"
					update := domain.IssueUpdateInput{StateID: &state}
					payload = domain.BatchIssueUpdateInput{IssueIDs: []string{id}, Update: update}
					edit = ContextWithIssueBatchUpdate(edit, update)
				}
				editErr = f.store.MutateWorkspace(edit, ws, event, aggregate, payload, func(d *domain.Bootstrap) error {
					calls++
					if calls == 1 {
						close(held)
						select {
						case <-proceed:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					switch field {
					case "releases":
						if len(d.Releases) == 1 && len(d.Releases[0].IssueIDs) == 1 {
							d.Releases[0].IssueIDs = nil
							if d.Activities == nil {
								d.Activities = map[string][]domain.ActivityEvent{}
							}
							d.Activities[id] = append(d.Activities[id], domain.ActivityEvent{ID: "unlink", Type: event, Actor: d.Viewer, CreatedAt: now})
							return nil
						}
					case "issueSuggestions":
						if len(d.IssueSuggestions) == 1 {
							d.IssueSuggestions[0].State = "dismissed"
							return nil
						}
					case "issueSlas":
						for _, state := range d.States {
							if state.ID == "state_done" && len(d.IssueSLAs) == 1 && len(d.Issues) == 1 {
								d.Issues[0].State, d.Issues[0].CompletedAt = state, &now
								d.Issues[0].Version++
								d.IssueSLAs[0].Status, d.IssueSLAs[0].CompletedAt = "completed", &now
								return nil
							}
						}
					}
					return errors.New("missing linked edit input")
				})
			}()
			defer func() { resume(); <-done }()
			select {
			case <-held:
			case <-done:
				t.Fatalf("edit did not reach callback: %v", editErr)
			}

			checkHeld := func(row rowLock) {
				probe := beginFenceTx(t, f.store)
				defer probe.Rollback()
				if err := lockRows(ctx, probe, row.query+" FOR UPDATE NOWAIT", row.args...); err == nil || deleteLockError(err) != ErrConcurrentWrite {
					t.Errorf("expected locked row %s: %v", row.query, err)
				}
			}
			checkHeld(pairIssueRow(ws, id))
			remove = WithSQLStatementObserver(remove, func(q string) {
				if !crossed && strings.Contains(q, "FROM issue_records ") && strings.Contains(q, "FOR UPDATE") {
					checkHeld(pairMetadataRow(ws, field, key))
					crossed = true
					resume()
				}
			})
			err := f.remove(remove, func(d *domain.Bootstrap) error {
				switch field {
				case "releases":
					if len(d.Releases) != 0 {
						return errors.New("delete selected removed release link")
					}
				case "issueSuggestions":
					if len(d.IssueSuggestions) != 1 || d.IssueSuggestions[0].State != "dismissed" {
						return errors.New("missing dismissed suggestion")
					}
					d.IssueSuggestions = nil
				case "issueSlas":
					if len(d.IssueSLAs) != 1 || d.IssueSLAs[0].CompletedAt == nil {
						return errors.New("missing completed SLA")
					}
					d.IssueSLAs = nil
				}
				return nil
			})
			resume()
			<-done
			if editErr != nil || err != nil || calls != 1 || attempts != 2 {
				t.Fatalf("edit=%v calls=%d delete=%v attempts=%d", editErr, calls, err, attempts)
			}
			for _, trace := range []*mutationTrace{editTrace, deleteTrace} {
				for _, stage := range trace.stages {
					if stage.name == "deadlock-retry" {
						t.Fatal("unexpected deadlock retry")
					}
				}
			}
			f.check(t, 1, 1)
		})
	}
}

func TestIssueDeleteLinkedRetryLimit(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	f := newLinkedIssueDeleteFixture(t)
	ws, id := f.data.Workspace.URLKey, f.selection.ID
	ctx, cancel := context.WithTimeout(WithIssueRecordMutations(ContextWithActor(t.Context(), f.data.Viewer), id), 10*time.Second)
	defer cancel()
	editor := beginFenceTx(t, f.store)
	defer editor.Rollback()
	var locked string
	issue := pairIssueRow(ws, id)
	if err := editor.QueryRowContext(ctx, issue.query+" FOR UPDATE", issue.args...).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	link := pairMetadataRow(ws, "slaEvents", "sla_event_created_0")
	attempts := 0
	f.store.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, run func() error) error {
		attempts++
		err := run()
		probe := beginFenceTx(t, f.store)
		defer probe.Rollback()
		if err := probe.QueryRowContext(ctx, link.query+" FOR UPDATE NOWAIT", link.args...).Scan(&locked); err != nil {
			t.Fatalf("linked row after attempt %d: %v", attempts, err)
		}
		return err
	}))
	err := f.remove(ctx, nil)
	if !errors.Is(err, ErrDatabaseWriteBusy) || databaseDeadlock(err) || attempts != fullMutationAttempts {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
	f.check(t, 0, 0)
}
