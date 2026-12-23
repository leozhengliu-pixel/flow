package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// issueFamilyFixture stores a parent with one sub-issue.
func issueFamilyFixture(t *testing.T) (f scaleFixture, parent, child domain.Issue) {
	t.Helper()
	f, child = scaleIssuePersistenceFixture(t, nil, nil)
	parent = child
	parent.ID, parent.Identifier, parent.Number, parent.Project = "epoch-parent", "P21-2", 2, nil
	child.ParentID, child.Project = &parent.ID, nil
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), f.data.Workspace.URLKey, "epoch.family", "", nil, func(data *domain.Bootstrap) error {
		stored := &data.Issues[slices.IndexFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == child.ID })]
		stored.ParentID, stored.Project = child.ParentID, nil
		data.Issues = append(data.Issues, parent)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, parent, child
}

func issueEditTestPolicy(t *testing.T, s *SQLiteStore, w string) context.Context {
	t.Helper()
	stamp, epoch, err := s.accessStampAndEpoch(t.Context(), w)
	if err != nil || epoch == "" {
		t.Fatalf("point policy unavailable %v", err)
	}
	read := &IssueWriteAuthorizationRead{pointPolicy: true, pointStamp: stamp, pointEpoch: epoch, owner: &ResourceRead{store: s}, query: IssueRecordQuery{Workspace: w}}
	return context.WithValue(t.Context(), issuePointWritePolicyKey{}, read)
}

// awaitRowLockWait returns once a transaction waits for another one's row
// lock, or when done closes first. The database itself is the barrier.
func awaitRowLockWait(t *testing.T, repo *SQLiteStore, done <-chan struct{}) bool {
	t.Helper()
	query := "SELECT COUNT(DISTINCT REQUESTING_ENGINE_TRANSACTION_ID) FROM performance_schema.data_lock_waits"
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

// An edit that waits for its parent does not hold its issue: the edit that
// holds the parent may want it next.
func TestIssueUpdateLocksParentFirst(t *testing.T) {
	f, parent, child := issueFamilyFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	if parent.ID > child.ID {
		t.Fatal("the parent must come first in ID order")
	}
	w := f.data.Workspace.URLKey
	s := scaleIssuePersistenceView(t, f, true, false)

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
	title, done := "New title", make(chan struct{})
	var updated domain.Issue
	var editErr error
	go func() {
		defer close(done)
		updated, editErr = s.UpdateIssueRecord(t.Context(), w, child.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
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
}

// Count the edit and the separate post-commit numbering transaction
// independently. A typical edit locks one batch, regardless of family size.
type issueEditSQL struct {
	edit, numbering, locks, children int
}

func (c *issueEditSQL) observe(q string) {
	if c.numbering > 0 || strings.HasPrefix(q, "SELECT COUNT(*) FROM domain_events WHERE seq IS NULL") || strings.HasPrefix(q, "SELECT pg_advisory_xact_lock(") {
		c.numbering++
		return
	}
	c.edit++
	if strings.Contains(q, "data FROM issue_records") && strings.Contains(q, "ORDER BY id") {
		c.locks++
	}
	if strings.HasPrefix(q, "SELECT id FROM issue_records") && strings.Contains(q, "parent_id") {
		c.children++
	}
}

func (c issueEditSQL) check(t *testing.T, dialect string, family bool) {
	t.Helper()
	children := 0
	if family {
		children = 2
	}
	t.Logf("edit %d statements, post-commit numbering %d, lock passes %d, family scans %d", c.edit, c.numbering, c.locks, c.children)
	if c.locks != 1 || c.children != children {
		t.Errorf("want one ordered issue lock pass and %d family scans", children)
	}
	if c.numbering > map[string]int{"sqlite": 0, "mysql": 14, "postgres": 2}[dialect] {
		t.Errorf("unexpected numbering cost: %d", c.numbering)
	}
}

// An edit that loads the family locks it in one pass, in ID order: while it
// waits for a sub-issue that sorts before the parent, it holds neither the
// parent nor its own issue. An issue that joins the family meanwhile is
// locked by the next attempt.
func TestIssueFamilyEditLocksInOnePass(t *testing.T) {
	f, parent, child := issueFamilyFixture(t)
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
	edit := func(ctx context.Context, target domain.Issue, title string) (seen []string, err error) {
		_, err = s.UpdateIssueRecord(ctx, w, target.ID, nil, IssueMutationScope{KnownParentID: new(optionalValue(target.ParentID)), IncludeFamily: true, Payload: domain.IssueUpdateInput{Title: &title}}, func(data *domain.Bootstrap, issue *domain.Issue) error {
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
		var sql issueEditSQL
		seen, err := edit(WithSQLStatementObserver(t.Context(), sql.observe), target, "Alone")
		if want := []string{first.ID, parent.ID, child.ID}; err != nil || !slices.Equal(seen, want) {
			t.Fatalf("%s: the callback saw %v, want %v: %v", target.ID, seen, want, err)
		}
		sql.check(t, f.dialect, true)
		// One more than while the family had a lock statement of its own.
		limit := map[string]int{"sqlite": 21, "mysql": 43, "postgres": 34}[f.dialect]
		if target.ParentID != nil {
			limit++ // The walk to the parent.
		}
		if sql.edit > limit {
			t.Errorf("%s: %d statements, want at most %d", target.ID, sql.edit, limit)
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
				seen, editErr = edit(t.Context(), target, "Waited")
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
	f, _, child := issueFamilyFixture(t)
	w := f.data.Workspace.URLKey
	s := scaleIssuePersistenceView(t, f, true, false)
	stale, title, state := child.Version+7, "Changed", "missing-state"
	for name, test := range map[string]struct {
		expected *int64
		scope    IssueMutationScope
	}{
		"edit":           {nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}},
		"priority":       {nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Priority: new(2)}}},
		"old version":    {&stale, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}},
		"missing parent": {nil, IssueMutationScope{NewParentID: "no-such-issue", IncludeFamily: true, RelatedIDs: []string{"no-such-issue"}, Payload: domain.IssueUpdateInput{ParentID: new("no-such-issue")}}},
		"stored parent":  {nil, IssueMutationScope{NewParentID: *child.ParentID, IncludeFamily: true, RelatedIDs: []string{*child.ParentID}, Payload: domain.IssueUpdateInput{ParentID: child.ParentID}}},
		"missing state":  {nil, IssueMutationScope{IncludeFamily: true, Payload: domain.IssueUpdateInput{StateID: &state}}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := issueEditTestPolicy(t, s, w)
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
	f, _, child := issueFamilyFixture(t)
	w := f.data.Workspace.URLKey
	s := scaleIssuePersistenceView(t, f, true, false)
	editing := false
	var sql issueEditSQL
	epochs, last, passes := 0, 0, 0
	ctx := WithSQLStatementObserver(issueEditTestPolicy(t, s, w), func(query string) {
		sql.observe(query)
		if strings.Contains(query, "FROM workspace_authz_epochs") {
			epochs++
		}
		if !editing && strings.Contains(query, "data FROM issue_records") && (f.dialect == "sqlite" || strings.Contains(query, "FOR UPDATE")) {
			passes++
			last = epochs
		}
	})
	if _, err := s.UpdateIssueRecord(ctx, w, child.ID, nil, IssueMutationScope{KnownParentID: child.ParentID, Payload: domain.IssueUpdateInput{Priority: new(2)}}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
		editing = true
		issue.Priority = 2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sql.check(t, f.dialect, false)
	// One less than with a lock of its own for the parents.
	if limit := map[string]int{"sqlite": 22, "mysql": 44, "postgres": 35}[f.dialect]; sql.edit > limit {
		t.Errorf("%d statements, want at most %d", sql.edit, limit)
	}
	if passes != 1 {
		t.Errorf("issue body lock passes = %d, want one", passes)
	}
	if epochs == 0 || last != 0 {
		t.Fatalf("%d of %d epoch reads came before the last issue lock", last, epochs)
	}
}

// Two independent writers repeatedly edit opposite ends of the same family.
// One has a request policy and the other uses the tool path.
func TestConcurrentIssueFamilyEdits(t *testing.T) {
	f, parent, child := issueFamilyFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	w := f.data.Workspace.URLKey
	// Rendezvous at the first lock of every edit. Once the commits
	// serialize, a single start signal need not overlap any later pair.
	var ready [400][2]chan struct{}
	for i := range ready {
		ready[i] = [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	}
	ctxAll, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 2)
	for i, target := range []domain.Issue{parent, child} {
		s := scaleIssuePersistenceView(t, f, true, false)
		ctx := t.Context()
		if i == 0 {
			ctx = issueEditTestPolicy(t, s, w)
		}
		ctx, trace := newMutationTrace(ctx, time.Now())
		go func() {
			failures := 0
			for n := range ready {
				first := true
				observed := WithSQLStatementObserver(ctx, func(q string) {
					if !first || !strings.Contains(q, "FROM issue_records") || !strings.Contains(q, "FOR UPDATE") {
						return
					}
					first = false
					close(ready[n][i])
					select {
					case <-ready[n][1-i]:
					case <-ctxAll.Done():
					}
				})
				title := fmt.Sprintf("Edit %d", n)
				_, err := s.UpdateIssueRecord(observed, w, target.ID, nil, IssueMutationScope{IncludeFamily: true, Payload: domain.IssueUpdateInput{Title: &title}}, func(_ *domain.Bootstrap, issue *domain.Issue) error { issue.Title = title; return nil })
				if first {
					cancel()
					t.Errorf("no issue lock for %s", target.ID)
				}
				if err != nil {
					if failures == 0 {
						t.Errorf("%s: %v", target.ID, err)
					}
					failures++
				}
			}
			deadlocks := 0
			for _, stage := range trace.stages {
				if stage.name == "deadlock-retry" {
					deadlocks++
				}
			}
			if deadlocks != 0 {
				t.Errorf("%s: %d deadlock retries", target.ID, deadlocks)
			}
			done <- failures
		}()
	}
	if failures := (<-done) + (<-done); failures != 0 {
		t.Fatalf("%d of 800 edits failed", failures)
	}
}
