package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// issueFamilyFixture stores a parent with one sub-issue and a second team.
func issueFamilyFixture(t *testing.T) (f scaleFixture, parent, child domain.Issue, team string) {
	t.Helper()
	f, child = scaleIssuePersistenceFixture(t, nil, nil)
	parent, team = child, "epoch-team"
	parent.ID, parent.Identifier, parent.Number, parent.Project = "epoch-parent", "P21-2", 2, nil
	child.ParentID, child.Project = &parent.ID, nil
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), f.data.Workspace.URLKey, "epoch.family", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: team, Name: "Second team", Key: "EPT"})
		data.States = append(data.States, domain.WorkflowState{ID: "epoch-state", Name: "Started", Type: "started", TeamID: team})
		stored := &data.Issues[slices.IndexFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == child.ID })]
		stored.ParentID, stored.Project = child.ParentID, nil
		data.Issues = append(data.Issues, parent)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, parent, child, team
}

// A child edit that changes no policy locks its parent as well. A move of the
// parent on another server holds the parent and wants the policy epoch
// exclusively. Neither may hold what the other still needs.
func TestIssueUpdateLocksEpochAfterFamily(t *testing.T) {
	f, parent, child, team := issueFamilyFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	w := f.data.Workspace.URLKey
	servers := [2]*SQLiteStore{scaleIssuePersistenceView(t, f, true, false), scaleIssuePersistenceView(t, f, true, false)}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	policy := func(s *SQLiteStore, neutral bool) context.Context {
		read := priorityTestPolicy(t, s, w).Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead)
		read.pointPolicyNeutral = neutral
		return context.WithValue(ctx, issuePointWritePolicyKey{}, read)
	}
	// Every attempt locks its target, and the parents with it, once by ID.
	target := func(query string) bool {
		return strings.Contains(query, "data FROM issue_records") && strings.HasSuffix(query, " FOR UPDATE") && !strings.Contains(query, "LIMIT")
	}
	attempts := [2]int{}
	childCtx, childTrace := newMutationTrace(policy(servers[0], true), time.Now())
	moveCtx, moveTrace := newMutationTrace(WithIssueRenumbering(policy(servers[1], false)), time.Now())
	held, childDone, parentDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	refused := errors.New("refused")
	move := func() {
		observed := WithSQLStatementObserver(moveCtx, func(query string) {
			if target(query) {
				attempts[1]++
			}
		})
		_, err := servers[1].UpdateIssueRecord(observed, w, parent.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{TeamID: &team}}, func(*domain.Bootstrap, *domain.Issue) error {
			// The parent and the epoch are held. Go on once the child waits.
			once.Do(func() { close(held) })
			awaitRowLockWait(t, f.SQLiteStore, childDone)
			return refused
		})
		parentDone <- err
	}
	crossed := false
	observed := WithSQLStatementObserver(childCtx, func(query string) {
		if !target(query) {
			return
		}
		attempts[0]++
		if !crossed {
			// The child and its parent come next.
			crossed = true
			go move()
			awaitRowLockWait(t, f.SQLiteStore, held)
		}
	})
	updated, err := servers[0].UpdateIssueRecord(observed, w, child.ID, nil, IssueMutationScope{KnownParentID: *child.ParentID, Payload: domain.IssueUpdateInput{Priority: new(2)}}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
		issue.Priority = 2
		return nil
	})
	close(childDone)
	if !crossed {
		t.Fatalf("the child edit never asked for its parent: %v", err)
	}
	if moveErr := <-parentDone; err != nil || updated.Priority != 2 || !errors.Is(moveErr, refused) {
		t.Fatalf("child: priority %d, %v; parent: %v", updated.Priority, err, moveErr)
	}
	deadlocks := 0
	for _, trace := range []*mutationTrace{childTrace, moveTrace} {
		for _, stage := range trace.stages {
			if stage.name == "deadlock-retry" {
				deadlocks++
			}
		}
	}
	t.Logf("child attempts %d, parent attempts %d, deadlocks %d", attempts[0], attempts[1], deadlocks)
	if deadlocks != 0 || attempts != [2]int{1, 1} {
		t.Fatalf("child attempts %d, parent attempts %d, deadlocks %d; want 1, 1, 0", attempts[0], attempts[1], deadlocks)
	}
}

// An edit that waits for its parent does not hold its issue: the edit that
// holds the parent may want it next. It does the same for a caller that did
// not know the parent.
func TestIssueUpdateLocksParentFirst(t *testing.T) {
	f, parent, child, _ := issueFamilyFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	if parent.ID > child.ID {
		t.Fatal("the parent must come first in ID order")
	}
	w := f.data.Workspace.URLKey
	s := scaleIssuePersistenceView(t, f, true, false)
	for _, known := range []string{parent.ID, ""} {
		t.Run("known parent "+known, func(t *testing.T) {
			holder, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback()
			lock := func(id, suffix string) {
				t.Helper()
				var found string
				if err := holder.QueryRowContext(t.Context(), `SELECT id FROM issue_records WHERE workspace_key=? AND id=? FOR UPDATE`+suffix, w, id).Scan(&found); err != nil {
					t.Fatalf("lock %s: %v", id, err)
				}
			}
			lock(parent.ID, "")
			title, done := "Known "+known, make(chan struct{})
			var updated domain.Issue
			var editErr error
			go func() {
				defer close(done)
				updated, editErr = s.UpdateIssueRecord(t.Context(), w, child.ID, nil, IssueMutationScope{KnownParentID: known, Payload: domain.IssueUpdateInput{Title: &title}}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
					issue.Title = title
					return nil
				})
			}()
			if !awaitRowLockWait(t, f.SQLiteStore, done) {
				t.Fatalf("the edit did not wait for its parent: %v", editErr)
			}
			lock(child.ID, " NOWAIT")
			if err := holder.Commit(); err != nil {
				t.Fatal(err)
			}
			if <-done; editErr != nil || updated.Title != title {
				t.Fatalf("title %q: %v", updated.Title, editErr)
			}
		})
	}
}

// An edit that loads the family locks it in one pass, in ID order: while it
// waits for a sub-issue that sorts before the parent, it holds neither the
// parent nor its own issue. An issue that joins the family meanwhile is
// locked by the next attempt.
func TestIssueFamilyEditLocksInOnePass(t *testing.T) {
	f, parent, child, _ := issueFamilyFixture(t)
	w := f.data.Workspace.URLKey
	first, joining := child, child
	first.ID, first.Identifier, first.Number = "a-first", "P21-3", 3
	joining.ID, joining.Identifier, joining.Number, joining.ParentID = "b-joining", "P21-4", 4, nil
	if first.ID > parent.ID || joining.ID > parent.ID || parent.ID > child.ID {
		t.Fatal("the fixture's IDs are out of order")
	}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), w, "epoch.first", "", nil, func(data *domain.Bootstrap) error {
		data.Issues = append(data.Issues, first, joining)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := scaleIssuePersistenceView(t, f, true, false)
	edit := func(ctx context.Context, id, known, title string) (seen []string, err error) {
		_, err = s.UpdateIssueRecord(ctx, w, id, nil, IssueMutationScope{IncludeFamily: true, KnownParentID: known, Payload: domain.IssueUpdateInput{Title: &title}}, func(data *domain.Bootstrap, issue *domain.Issue) error {
			seen = nil
			for _, item := range data.Issues {
				seen = append(seen, item.ID)
			}
			issue.Title = title
			return nil
		})
		slices.Sort(seen)
		return seen, err
	}
	for _, target := range []domain.Issue{parent, child} {
		statements := 0
		seen, err := edit(WithSQLStatementObserver(t.Context(), func(string) { statements++ }), target.ID, optionalString(target.ParentID), "Alone")
		if want := []string{first.ID, parent.ID, child.ID}; err != nil || !slices.Equal(seen, want) {
			t.Fatalf("%s: the callback saw %v, want %v: %v", target.ID, seen, want, err)
		}
		t.Logf("%s: %d statements", target.ID, statements)
		// One more than while the family had a lock statement of its own.
		limit := map[string]int{"sqlite": 21, "mysql": 43, "postgres": 34}[f.dialect]
		if target.ParentID != nil {
			limit++ // The walk to the parent.
		}
		if statements > limit {
			t.Errorf("%s: %d statements, want at most %d", target.ID, statements, limit)
		}
	}
	if f.dialect == "sqlite" {
		return // One writer.
	}
	for _, target := range []domain.Issue{child, parent} {
		t.Run(target.ID, func(t *testing.T) {
			holder, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback()
			lock := func(id, suffix string) (raw []byte) {
				t.Helper()
				if err := holder.QueryRowContext(t.Context(), `SELECT data FROM issue_records WHERE workspace_key=? AND id=? FOR UPDATE`+suffix, w, id).Scan(&raw); err != nil {
					t.Fatalf("lock %s: %v", id, err)
				}
				return raw
			}
			lock(first.ID, "")
			done := make(chan struct{})
			var seen []string
			var editErr error
			go func() {
				defer close(done)
				seen, editErr = edit(t.Context(), target.ID, optionalString(target.ParentID), "Waited")
			}()
			if !awaitRowLockWait(t, f.SQLiteStore, done) {
				t.Fatalf("the edit did not wait for %s: %v", first.ID, editErr)
			}
			lock(parent.ID, " NOWAIT")
			lock(child.ID, " NOWAIT")
			want := []string{first.ID, parent.ID, child.ID}
			if target.ID == parent.ID {
				var issue domain.Issue
				if err := json.Unmarshal(lock(joining.ID, " NOWAIT"), &issue); err != nil {
					t.Fatal(err)
				}
				issue.ParentID = &parent.ID
				raw, err := json.Marshal(issue)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := holder.ExecContext(t.Context(), `UPDATE issue_records SET parent_id=?,data=? WHERE workspace_key=? AND id=?`, parent.ID, string(raw), w, joining.ID); err != nil {
					t.Fatal(err)
				}
				want = []string{first.ID, joining.ID, parent.ID, child.ID}
			}
			if err := holder.Commit(); err != nil {
				t.Fatal(err)
			}
			if <-done; editErr != nil || !slices.Equal(seen, want) {
				t.Fatalf("the callback saw %v, want %v: %v", seen, want, editErr)
			}
		})
	}
}

// The policy is checked after the reads that can refuse an edit. A revoked
// request must still learn nothing from them, and its callback must not run.
func TestIssueUpdateRevokedPolicyAnswersFirst(t *testing.T) {
	f, _, child, _ := issueFamilyFixture(t)
	w := f.data.Workspace.URLKey
	s := scaleIssuePersistenceView(t, f, true, false)
	stale, title, state := child.Version+7, "Changed", "missing-state"
	for name, test := range map[string]struct {
		expected *int64
		scope    IssueMutationScope
	}{
		"edit":           {nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}},
		"priority":       {nil, IssueMutationScope{KnownParentID: *child.ParentID, Payload: domain.IssueUpdateInput{Priority: new(2)}}},
		"old version":    {&stale, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}},
		"missing parent": {nil, IssueMutationScope{NewParentID: "no-such-issue", IncludeFamily: true, RelatedIDs: []string{"no-such-issue"}, Payload: domain.IssueUpdateInput{ParentID: new("no-such-issue")}}},
		"stored parent":  {nil, IssueMutationScope{NewParentID: *child.ParentID, IncludeFamily: true, RelatedIDs: []string{*child.ParentID}, Payload: domain.IssueUpdateInput{ParentID: child.ParentID}}},
		"missing state":  {nil, IssueMutationScope{IncludeFamily: true, Payload: domain.IssueUpdateInput{StateID: &state}}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := priorityTestPolicy(t, s, w)
			ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead).pointEpoch = "obsolete"
			got, err := s.UpdateIssueRecord(ctx, w, child.ID, test.expected, test.scope, func(*domain.Bootstrap, *domain.Issue) error {
				t.Error("the callback ran for a revoked request")
				return nil
			})
			if !errors.Is(err, ErrAuthForbidden) || errors.Is(err, ErrIssueVersion) || got.ID != "" {
				t.Fatalf("issue %q, error %v", got.ID, err)
			}
		})
	}
	if stored, err := s.IssueRecord(t.Context(), w, child.ID); err != nil || stored.Version != child.Version {
		t.Fatalf("stored version %d, want %d: %v", stored.Version, child.Version, err)
	}
}

// Every issue row is locked before the first read of the policy epoch, and
// the edit needs no more statements for it.
func TestIssueUpdateChecksPolicyAfterLocks(t *testing.T) {
	f, _, child, _ := issueFamilyFixture(t)
	w := f.data.Workspace.URLKey
	s := scaleIssuePersistenceView(t, f, true, false)
	count, epochs, last := 0, 0, 0
	locked := false
	ctx := WithSQLStatementObserver(priorityTestPolicy(t, s, w), func(query string) {
		count++
		if strings.Contains(query, "FROM workspace_authz_epochs") {
			epochs++
		}
		if strings.Contains(query, "FROM issue_records") && strings.Contains(query, "FOR UPDATE") {
			locked = true
			last = epochs
		}
	})
	if _, err := s.UpdateIssueRecord(ctx, w, child.ID, nil, IssueMutationScope{KnownParentID: *child.ParentID, Payload: domain.IssueUpdateInput{Priority: new(2)}}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
		issue.Priority = 2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d statements, %d of the epoch, %d of them before the last issue lock", count, epochs, last)
	// One less than with a lock of its own for the parents.
	if limit := map[string]int{"sqlite": 22, "mysql": 44, "postgres": 35}[f.dialect]; count > limit {
		t.Errorf("%d statements, want at most %d", count, limit)
	}
	if f.dialect != "sqlite" && !locked {
		t.Fatal("missing issue row lock")
	}
	if epochs == 0 || last != 0 {
		t.Fatalf("%d of %d epoch reads came before the last issue lock", last, epochs)
	}
}

func TestIssueMetadataRootLockScope(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("one writer")
	}
	project := domain.Project{ID: "p21-project", Name: "Selected"}
	for _, tc := range []struct {
		name     string
		projects []domain.Project
		held     bool
	}{
		{"empty", nil, false},
		{"split", []domain.Project{project}, false},
		{"inline", []domain.Project{project, project}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := scaleIssuePersistenceFixture(t, tc.projects, nil)
			ctx, workspace := t.Context(), f.data.Workspace.URLKey
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := f.lockIssueMetadataTargets(ctx, tx, workspace, nil); err != nil {
				t.Fatal(err)
			}
			peer := beginFenceTx(t, f.SQLiteStore)
			var id string
			err = peer.QueryRowContext(ctx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=? FOR UPDATE NOWAIT", workspace).Scan(&id)
			if tc.held {
				if code := DatabaseErrorCode(err); code != "mysql_3572" && code != "postgres_55P03" {
					t.Fatalf("expected locked inline root, got %v", err)
				}
			} else if err != nil || id != f.data.Workspace.ID {
				t.Fatalf("expected free root, got %q, %v", id, err)
			}
		})
	}
}

func TestIssueTeamMoveLocksDocumentBeforeIssue(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, []domain.Document{{ID: "p21-document", IssueID: "p21-issue", IssueTeamID: "p21-team", Title: "Attached"}})
	w := f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	scope := IssueMutationScope{Payload: domain.IssueUpdateInput{TeamID: &f.data.Teams[0].ID}}
	requireLockOrder(t, f, rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", []any{w, "p21-document"}},
		rowLock{"SELECT id FROM issue_records WHERE workspace_key=? AND id=?", []any{w, issue.ID}}, func() error {
			_, err := view.UpdateIssueRecord(WithIssueRenumbering(t.Context()), w, issue.ID, nil, scope, func(*domain.Bootstrap, *domain.Issue) error { return ErrNoMutation })
			return err
		})
}

func TestIssueUpdateLocksEpochAfterInbox(t *testing.T) {
	f, _, child, _ := issueFamilyFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("one writer")
	}
	w := f.data.Workspace.URLKey
	s := scaleIssuePersistenceView(t, f, true, false)
	locked, content := false, false
	ctx := WithSQLStatementObserver(priorityTestPolicy(t, s, w), func(q string) {
		if strings.Contains(q, "FROM workspace_authz_epochs") && strings.Contains(q, "FOR SHARE") {
			locked = true
		}
		if strings.Contains(q, "INSERT INTO workspace_content_records") {
			content = true
			if locked {
				t.Error("locked epoch before content")
			}
		}
	})
	title := "Inbox order"
	_, err := s.UpdateIssueRecord(ctx, w, child.ID, nil, IssueMutationScope{KnownParentID: *child.ParentID, Payload: domain.IssueUpdateInput{Title: &title}}, func(data *domain.Bootstrap, issue *domain.Issue) error {
		issue.Title = title
		data.Notifications = append(data.Notifications, domain.Notification{ID: "edit-order", IssueID: issue.ID, SourceID: issue.ID, RecipientID: f.data.Viewer.ID, CreatedAt: time.Now().UTC()})
		return nil
	})
	if err != nil || !content || !locked {
		t.Fatalf("content=%t locked=%t err=%v", content, locked, err)
	}
}

func TestIssueUpdateInlineProjectRootOrder(t *testing.T) {
	project := domain.Project{ID: "p21-project", Name: "Selected"}
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{project, project}, nil)
	view := scaleIssuePersistenceView(t, f, true, false)
	root, target := false, false
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "FROM workspace_states") && strings.HasSuffix(q, " FOR UPDATE") {
			root = true
		}
		if strings.Contains(q, "data FROM issue_records") && strings.HasSuffix(q, " FOR UPDATE") {
			target = true
			if !root {
				t.Error("issue locked before inline project root")
			}
		}
	})
	scaleIssuePersistenceUpdate(t, view, f.data.Workspace.URLKey, issue, false, ctx)
	if f.dialect != "sqlite" && (!root || !target) {
		t.Fatalf("root=%t target=%t", root, target)
	}
}
