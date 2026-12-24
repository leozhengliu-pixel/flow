package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Each pair uses a fresh family. The children sort before the parent
// in the "a" cases and after it in the "z" cases.
func TestIssueFamilyWriterPairs(t *testing.T) {
	f, base := scaleIssuePersistenceFixture(t, nil, nil)
	if f.dialect == "sqlite" {
		t.Skip("requires concurrent writers")
	}
	w := f.data.Workspace.URLKey
	base.Project = nil
	base.Team = f.data.Teams[0]
	base.Creator = f.data.Viewer
	base.State = f.data.States[0]
	completed := base.State
	completed.Type = "completed"
	for _, state := range f.data.States {
		if state.Type == "completed" {
			completed = state
			break
		}
	}
	const rounds = 4
	type pair struct {
		name                   string
		parent, child, sibling domain.Issue
	}
	var pairs []pair
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), w, "issue.family.fixture", "", nil, func(d *domain.Bootstrap) error {
		next := 10
		add := func(id string, parent *string) domain.Issue {
			next++
			issue := base
			issue.ID, issue.Identifier, issue.Number, issue.ParentID = id, fmt.Sprintf("%s-%d", base.Team.Key, next), next, parent
			d.Issues = append(d.Issues, issue)
			return issue
		}
		for _, kind := range []string{"parent-create", "child-create", "parent-batch", "parent-delete"} {
			for _, order := range []string{"a", "z"} {
				for range rounds {
					key := fmt.Sprintf("-%03d", next)
					parent := add("p"+key, nil)
					child := add(order+key, &parent.ID)
					sibling := add(order+key+"-s", &parent.ID)
					pairs = append(pairs, pair{kind + "/" + order, parent, child, sibling})
				}
			}
		}
		d.NextIssueNumber = next + 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	left, right := scaleIssuePersistenceView(t, f, true, false), scaleIssuePersistenceView(t, f, true, false)
	for group := range slices.Chunk(pairs, rounds) {
		t.Run(group[0].name, func(t *testing.T) {
			retries, failures := 0, 0
			run := func(p pair) {
				target := p.parent
				if strings.HasPrefix(p.name, "child-") {
					target = p.child
				}
				ctx := ContextWithActor(t.Context(), f.data.Viewer)
				var closers []func()
				defer func() {
					for _, close := range slices.Backward(closers) {
						close()
					}
				}()
				peer, traceR := newMutationTrace(WithMetadataOutputOwner(ctx, func(close func()) bool { closers = append(closers, close); return true }), time.Now())
				edit, traceL := newMutationTrace(ctx, time.Now())
				// Begin the edit when the other writer holds its first issue rows.
				// Keep that writer there until SQL says the edit is waiting.
				held, release := make(chan struct{}), make(chan struct{})
				defer func() {
					select {
					case <-release:
					default:
						close(release)
					}
				}()
				locking, paused := false, false
				peer = WithSQLStatementObserver(peer, func(q string) {
					if paused {
						return
					}
					if locking {
						paused = true
						close(held)
						<-release
						return
					}
					locking = strings.Contains(q, "FROM issue_records") && strings.Contains(q, "FOR UPDATE")
				})
				change := domain.IssueUpdateInput{StateID: &completed.ID}
				other := make(chan error, 1)
				go func() {
					switch strings.Split(p.name, "/")[0] {
					case "parent-create", "child-create":
						id := "new-" + p.child.ID
						input := domain.IssueCreateInput{TeamID: base.Team.ID, ParentID: &p.parent.ID, Title: id}
						other <- right.MutateWorkspaceWithAggregate(WithIssueRecordMutations(peer), w, "issue.created", input, func(d *domain.Bootstrap) (string, error) {
							issue := base
							issue.ID, issue.Identifier, issue.Title, issue.ParentID, issue.Number = id, "NEW-"+id, id, input.ParentID, d.NextIssueNumber
							d.NextIssueNumber++
							d.Issues = append(d.Issues, issue)
							return id, nil
						})
					case "parent-batch":
						ids := []string{p.child.ID, p.sibling.ID}
						input := domain.BatchIssueUpdateInput{IssueIDs: ids, Update: change}
						batch := ContextWithIssueBatchUpdate(WithIssueRecordMutations(peer, ids...), change)
						other <- right.MutateWorkspace(batch, w, "issue.batch_updated", "batch-"+p.child.ID, input, func(d *domain.Bootstrap) error {
							for i := range d.Issues {
								if slices.Contains(ids, d.Issues[i].ID) {
									d.Issues[i].State = completed
								}
							}
							return nil
						})
					case "parent-delete":
						id := p.child.ID
						other <- right.DeleteIssueScoped(WithIssueRecordMutations(peer, id), w, IssueDeleteSelection{ID: id, Principal: f.data.Viewer.ID}, map[string]string{"id": id},
							func(d domain.Bootstrap, target domain.Issue) bool { return target.ID == id && d.ViewerRole == "owner" },
							func(d *domain.Bootstrap, _ []string) error {
								d.Trash = append(d.Trash, domain.TrashEntry{ID: "trash-" + id, ResourceType: "issue", ResourceID: id, DeletedAt: time.Now().UTC()})
								d.Issues = slices.DeleteFunc(d.Issues, func(i domain.Issue) bool { return i.ID == id })
								return nil
							})
					}
				}()
				select {
				case <-held:
				case err := <-other:
					t.Fatalf("writer did not lock: %v", err)
				}
				done := make(chan struct{})
				var editErr error
				go func() {
					defer close(done)
					_, editErr = left.UpdateIssueRecord(edit, w, target.ID, nil, IssueMutationScope{IncludeFamily: true, Payload: change}, func(_ *domain.Bootstrap, i *domain.Issue) error { i.State = completed; return nil })
				}()
				waiting := awaitRowLockWait(t, f.SQLiteStore, done)
				close(release)
				<-done
				peerErr := <-other
				if !waiting {
					t.Fatalf("edit did not wait: edit=%v peer=%v", editErr, peerErr)
				}
				for _, trace := range []*mutationTrace{traceL, traceR} {
					for _, stage := range trace.stages {
						if stage.name == "deadlock-retry" {
							retries++
						}
					}
				}
				for _, err := range []error{editErr, peerErr} {
					if err != nil {
						t.Logf("request: %v", err)
						failures++
					}
				}
			}
			for _, p := range group {
				run(p)
			}
			t.Logf("pairs %s runs=%d retries=%d failed=%d", group[0].name, rounds, retries, failures)
			if failures > 0 || retries > rounds || strings.HasPrefix(group[0].name, "parent-create") && retries != 0 {
				t.Error("unexpected issue write conflict")
			}
		})
	}
}

func awaitRowLockWait(t *testing.T, repo *SQLiteStore, done <-chan struct{}) bool {
	t.Helper()
	// Every account may read this counter; data_lock_waits needs a grant.
	query := "SELECT CAST(VARIABLE_VALUE AS SIGNED) FROM performance_schema.global_status WHERE VARIABLE_NAME='Innodb_row_lock_current_waits'"
	if repo.dialect == "postgres" {
		query = "SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'"
	}
	deadline := time.After(20 * time.Second)
	for {
		var waiting int
		if err := repo.db.QueryRowContext(t.Context(), query).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return true
		}
		select {
		case <-done:
			return false
		case <-deadline:
			t.Fatal("no transaction reached the row lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
