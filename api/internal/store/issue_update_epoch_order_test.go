package store

import (
	"context"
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
	// Every attempt locks its target once, by ID.
	target := func(query string) bool {
		return strings.HasPrefix(query, "SELECT data FROM issue_records WHERE workspace_key=") && strings.HasSuffix(query, " FOR UPDATE") && !strings.Contains(query, "LIMIT")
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
		switch {
		case target(query):
			attempts[0]++
		case !crossed && strings.Contains(query, "FROM issue_records") && strings.Contains(query, "LIMIT 1001 FOR UPDATE"):
			// The child is held and its parent comes next.
			crossed = true
			go move()
			awaitRowLockWait(t, f.SQLiteStore, held)
		}
	})
	updated, err := servers[0].UpdateIssueRecord(observed, w, child.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Priority: new(2)}}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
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
		"priority":       {nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Priority: new(2)}}},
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
	ctx := WithSQLStatementObserver(priorityTestPolicy(t, s, w), func(query string) {
		count++
		if strings.Contains(query, "FROM workspace_authz_epochs") {
			epochs++
		}
		if strings.Contains(query, "FROM issue_records") && strings.Contains(query, "FOR UPDATE") {
			last = epochs
		}
	})
	if _, err := s.UpdateIssueRecord(ctx, w, child.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Priority: new(2)}}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
		issue.Priority = 2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d statements, %d of the epoch, %d of them before the last issue lock", count, epochs, last)
	// What the edit took while the policy was checked before the parent.
	if limit := map[string]int{"sqlite": 23, "mysql": 45, "postgres": 36}[f.dialect]; count > limit {
		t.Errorf("%d statements, want at most %d", count, limit)
	}
	if epochs == 0 || last != 0 {
		t.Fatalf("%d of %d epoch reads came before the last issue lock", last, epochs)
	}
}
