package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

type issueRowFixture struct {
	scaleFixture
	view      *SQLiteStore
	workspace string
	ctx       context.Context
	issue     domain.Issue
	state     domain.WorkflowState // A second state of the issue's team.
}

func newIssueRowFixture(t *testing.T) issueRowFixture {
	t.Helper()
	f, _, ws := coldIncrementalFixture(t)
	member, token := rotationMember(t, f, true)
	var issue domain.Issue
	state := domain.WorkflowState{ID: "row-state", Name: "Next", Type: "started", Position: 90}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.issue_row", "", nil, func(data *domain.Bootstrap) error {
		team := data.Teams[0]
		state.TeamID = team.ID
		data.States = append(data.States, state)
		now := time.Now().UTC()
		issue = domain.Issue{ID: "row-issue", Identifier: team.Key + "-" + "9001", Number: 9001, Title: "Original", Team: team, State: data.States[0], Creator: member, SubscriberIDs: []string{member.ID}, CreatedAt: now, UpdatedAt: now}
		data.Issues = append(data.Issues, issue)
		data.Notifications = append(data.Notifications, domain.Notification{ID: "row-notification", RecipientID: member.ID, IssueID: issue.ID, SourceType: "issue", SourceID: issue.ID, Title: "Assigned", CreatedAt: now, UpdatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	authority := admittedAuthority(t, view, ws, member.ID, token, 30*24*time.Hour, nil)
	return issueRowFixture{f, view, ws, WithWriteAuthority(ContextWithActor(t.Context(), member), authority), issue, state}
}

func (f issueRowFixture) update(ctx context.Context, input domain.IssueUpdateInput, mutate func(*domain.Bootstrap, *domain.Issue) error) (domain.Issue, error) {
	return f.view.UpdateIssueRecord(ctx, f.workspace, f.issue.ID, nil, IssueMutationScope{Payload: input, IncludeFamily: input.StateID != nil}, mutate)
}

// The process-wide lock is another request's reload or install. An admitted
// issue write neither takes it nor waits for it, before or after its commit.
func TestIssueRowWriteWithoutWorkspaceLock(t *testing.T) {
	f := newIssueRowFixture(t)
	f.view.writeMu.Lock()
	defer f.view.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	title := "Renamed"
	got, err := f.update(ctx, domain.IssueUpdateInput{Title: &title, StateID: &f.state.ID}, func(data *domain.Bootstrap, issue *domain.Issue) error {
		issue.Title, issue.State = title, f.state
		return nil
	})
	if err != nil || got.Title != title || got.State.ID != f.state.ID {
		t.Fatalf("title=%q state=%q: %v", got.Title, got.State.ID, err)
	}
}

// The metadata caches are keyed by the metadata revision, so an ordinary issue
// edit must leave it alone.
func TestIssueRowWriteKeepsMetadataRevision(t *testing.T) {
	f := newIssueRowFixture(t)
	revision := func(kind string) int64 {
		t.Helper()
		value, err := f.view.cacheRevision(t.Context(), f.view.db, f.workspace, kind)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	metadata, issues := revision(cacheKindMetadata), revision(cacheKindIssues)
	title := "Renamed"
	if _, err := f.update(f.ctx, domain.IssueUpdateInput{Title: &title, StateID: &f.state.ID}, func(data *domain.Bootstrap, issue *domain.Issue) error {
		issue.Title, issue.State = title, f.state
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if after := revision(cacheKindMetadata); after != metadata {
		t.Fatalf("an issue edit moved the metadata revision from %d to %d", metadata, after)
	}
	if after := revision(cacheKindIssues); after <= issues {
		t.Fatalf("an issue edit left the issue revision at %d", after)
	}
}

// Everything the write refers to is held until it commits, including a state
// that only the callback chose, for which the write starts over once.
func TestIssueRowWriteHoldsReferences(t *testing.T) {
	f := newIssueRowFixture(t)
	if f.db.dialect == "sqlite" {
		t.Skip("one SQLite writer at a time")
	}
	held := func(query string, args ...any) bool {
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var found int
		return tx.QueryRowContext(t.Context(), query+" FOR UPDATE NOWAIT", args...).Scan(&found) != nil
	}
	label := "ci-label-1"
	calls := 0
	if _, err := f.update(f.ctx, domain.IssueUpdateInput{LabelIDs: &[]string{label}}, func(data *domain.Bootstrap, issue *domain.Issue) error {
		calls++
		issue.State, issue.Labels = f.state, []domain.IssueLabel{{ID: label}}
		if !held(`SELECT 1 FROM issue_records WHERE workspace_key=? AND id=?`, f.workspace, issue.ID) {
			t.Error("issue row not held")
		}
		if !held(`SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key=?`, f.workspace, label) {
			t.Error("label row not held")
		}
		if calls == 2 && !held(`SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='states' AND record_key=?`, f.workspace, f.state.ID) {
			t.Error("state row not held")
		}
		return nil
	}); err != nil || calls != 2 {
		t.Fatalf("calls=%d: %v", calls, err)
	}
}

// The issue was deleted after the request was admitted. Only an actor who may
// still write learns that; a suspended one gets the answer of every refusal.
func TestIssueRowWriteMissingIssue(t *testing.T) {
	f := newIssueRowFixture(t)
	title := "Renamed"
	run := func() error {
		_, err := f.update(f.ctx, domain.IssueUpdateInput{Title: &title}, func(*domain.Bootstrap, *domain.Issue) error {
			t.Error("the callback ran without an issue")
			return nil
		})
		return err
	}
	if _, err := f.db.ExecContext(t.Context(), `DELETE FROM issue_records WHERE workspace_key=? AND id=?`, f.workspace, f.issue.ID); err != nil {
		t.Fatal(err)
	}
	if err := run(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing issue: %v", err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_memberships SET status='suspended' WHERE user_id=?`, f.issue.Creator.ID); err != nil {
		t.Fatal(err)
	}
	if err := run(); errors.Is(err, sql.ErrNoRows) || !errors.Is(err, ErrResourceAccessChanged) && !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("suspended member: %v", err)
	}
}

// The recipient archives a notification between the write's read and its
// update of the same notification. Both changes survive.
func TestIssueRowWriteKeepsNotificationChange(t *testing.T) {
	f := newIssueRowFixture(t)
	if f.db.dialect == "sqlite" {
		t.Skip("one SQLite writer at a time")
	}
	at := time.Now().UTC().Truncate(time.Second)
	title := "Renamed"
	calls := 0
	if _, err := f.update(f.ctx, domain.IssueUpdateInput{Title: &title}, func(data *domain.Bootstrap, issue *domain.Issue) error {
		calls++
		if calls == 1 {
			changed := data.Notifications[0]
			changed.ReadAt = &at
			tx, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := writeContentRecord(t.Context(), tx, f.workspace, "notification", issue.ID, changed); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		issue.Title, data.Notifications[0].Title = title, title
		return nil
	}); err != nil || calls != 2 {
		t.Fatalf("calls=%d: %v", calls, err)
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	inboxWork := &ResourceRead{store: f.view}
	defer inboxWork.Close()
	inbox, err := loadIssueInbox(t.Context(), tx, inboxWork, f.workspace, f.issue.ID)
	if err != nil || len(inbox.notifications) != 1 {
		t.Fatalf("%d notifications: %v", len(inbox.notifications), err)
	}
	if got := inbox.notifications[0]; got.Title != title || got.ReadAt == nil || !got.ReadAt.Equal(at) {
		t.Fatalf("title=%q read=%v", got.Title, got.ReadAt)
	}
}

// The database refused COMMIT and rolled back. That is a failure like one
// before COMMIT, not an unknown outcome.
func TestIssueRowWriteCommitRefused(t *testing.T) {
	f := newIssueRowFixture(t)
	if f.db.dialect == "mysql" {
		t.Skip("needs a constraint that is checked at COMMIT")
	}
	for _, statement := range []string{`CREATE TABLE row_commit_parent(id INTEGER PRIMARY KEY)`,
		`CREATE TABLE row_commit_child(id INTEGER REFERENCES row_commit_parent(id) DEFERRABLE INITIALLY DEFERRED)`} {
		if _, err := f.db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	title, calls, refuse := "Renamed", 0, func(tx *sqlTx) {
		if _, err := tx.Tx.ExecContext(t.Context(), `INSERT INTO row_commit_child(id) VALUES(1)`); err != nil {
			t.Error(err)
		}
	}
	run := func() error {
		calls = 0
		_, err := f.update(f.ctx, domain.IssueUpdateInput{Title: &title}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
			calls++
			issue.Title = title
			return nil
		})
		return err
	}
	version := func() (found int64) {
		if err := f.db.QueryRowContext(t.Context(), `SELECT version FROM issue_records WHERE workspace_key=? AND id=?`, f.workspace, f.issue.ID).Scan(&found); err != nil {
			t.Fatal(err)
		}
		return found
	}
	before := version()
	prior := f.view.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if calls == 1 {
			refuse(tx)
		}
	}})
	defer f.view.db.commitHooks.Store(prior)
	if err := run(); err == nil || errors.Is(err, errIssueUpdateUncertain) || !commitRolledBack(err) {
		t.Fatalf("COMMIT: calls=%d: %v", calls, err)
	}
	if after := version(); after != before {
		t.Fatalf("refused COMMIT left version %d, want %d", after, before)
	}
	refuse = func(tx *sqlTx) { tx.writeErr = ErrConcurrentWrite }
	if err := run(); err != nil || calls != 2 {
		t.Fatalf("before COMMIT: calls=%d: %v", calls, err)
	}
}

// The connection is lost at COMMIT, which may have written. It is not run
// again and not reported as busy.
func TestIssueRowWriteCommitLost(t *testing.T) {
	f := newIssueRowFixture(t)
	backend, kill := `SELECT CONNECTION_ID()`, `KILL CONNECTION %d`
	switch f.db.dialect {
	case "sqlite":
		t.Skip("needs a database server")
	case "postgres":
		backend, kill = `SELECT pg_backend_pid()`, `SELECT pg_terminate_backend(%d, 5000)`
	}
	write, calls := &issueRowWrite{store: f.SQLiteStore, workspace: f.workspace}, 0
	err := mutationAttempts(t.Context(), fullMutationAttempts, func(ctx context.Context) error {
		calls++
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var id int64
		if err := tx.QueryRowContext(ctx, backend).Scan(&id); err != nil {
			return err
		}
		if _, err := f.db.ExecContext(ctx, fmt.Sprintf(kill, id)); err != nil {
			return err
		}
		return write.commit(ctx, tx)
	}, nil)
	if !errors.Is(err, errIssueUpdateUncertain) || errors.Is(err, ErrDatabaseWriteBusy) || IsDatabaseConnectionError(err) || calls != 1 {
		t.Fatalf("calls=%d: %v", calls, err)
	}
	if !f.WorkspaceUnpublished(f.workspace) {
		t.Fatal("the installed copy may lack the update and is not marked")
	}
}

// Every field of an update is either known to leave the status alone or reads
// the workflow. A new field reads it.
func TestIssueUpdateReadsStatesByField(t *testing.T) {
	reads := []string{"TeamID", "StateID", "DelegateID", "CycleID"}
	kind := reflect.TypeFor[domain.IssueUpdateInput]()
	for i := range kind.NumField() {
		var input domain.IssueUpdateInput
		field := reflect.ValueOf(&input).Elem().Field(i)
		switch field.Kind() {
		case reflect.Pointer:
			field.Set(reflect.New(field.Type().Elem()))
			if field.Elem().Kind() == reflect.String {
				field.Elem().SetString("value")
			}
		case reflect.Slice:
			field.Set(reflect.MakeSlice(field.Type(), 1, 1))
		case reflect.Map:
			field.Set(reflect.MakeMap(field.Type()))
		default:
			t.Fatalf("%s is neither optional nor a list", kind.Field(i).Name)
		}
		name := kind.Field(i).Name
		if got := issueUpdateReadsStates(input, false); got != slices.Contains(reads, name) {
			t.Errorf("%s reads the workflow: %t", name, got)
		}
		if name == "AssigneeID" && !issueUpdateReadsStates(input, true) {
			t.Error("assigning an agent does not read the workflow")
		}
	}
}

func TestIssueRowWriteNewProjectMilestone(t *testing.T) {
	f := newIssueRowFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("needs a second writer")
	}
	milestone := domain.ProjectMilestone{ID: "first", ProjectID: "ci-project-00", Name: "First"}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), f.workspace, "project.updated", milestone.ProjectID, nil, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			if data.Projects[i].ID == milestone.ProjectID {
				data.Projects[i].Milestones = []domain.ProjectMilestone{milestone}
				return nil
			}
		}
		return errors.New("missing project")
	}); err != nil {
		t.Fatal(err)
	}
	actor := f.issue.Creator
	_, token, err := f.createSession(t.Context(), actor)
	if err != nil {
		t.Fatal(err)
	}
	f.ctx = WithWriteAuthority(ContextWithActor(t.Context(), actor), admittedAuthority(t, f.view, f.workspace, actor.ID, token, 30*24*time.Hour, nil))
	assign := func() {
		_, err := f.update(f.ctx, domain.IssueUpdateInput{ProjectID: &milestone.ProjectID}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
			issue.Project = &domain.ProjectSummary{ID: milestone.ProjectID, Name: "Project 0"}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	reads := 0
	ctx := WithSQLStatementObserver(f.ctx, func(q string) {
		if strings.HasPrefix(q, "SELECT id,data FROM issue_records") {
			reads++
			if reads == 1 {
				assign()
			}
		}
	})
	got, err := f.update(ctx, domain.IssueUpdateInput{ProjectMilestoneID: &milestone.ID}, func(data *domain.Bootstrap, issue *domain.Issue) error {
		for _, p := range data.Projects {
			if issue.Project != nil && p.ID == issue.Project.ID && slices.ContainsFunc(p.Milestones, func(m domain.ProjectMilestone) bool { return m.ID == milestone.ID }) {
				issue.ProjectMilestoneID = &milestone.ID
				return nil
			}
		}
		return errors.New("unknown project milestone")
	})
	if err != nil || reads < 2 || got.ProjectMilestoneID == nil || *got.ProjectMilestoneID != milestone.ID {
		t.Fatalf("locked reads=%d, milestone=%v, err=%v", reads, got.ProjectMilestoneID, err)
	}
}

func TestIssueRowWriteFamilyLimitAuthority(t *testing.T) {
	f := newIssueRowFixture(t)
	parents := make([]domain.Issue, 66)
	for i := range parents {
		parent := f.issue
		parent.ID = fmt.Sprintf("ancestor-%02d", i)
		parent.Number += i + 1
		parent.Identifier = fmt.Sprintf("%s-%d", parent.Team.Key, parent.Number)
		if i > 0 {
			parent.ParentID = &parents[i-1].ID
		}
		parents[i] = parent
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	if err := f.importIssueRecordBatch(t.Context(), tx, f.workspace, parents); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	ancestor := parents[len(parents)-1].ID
	deep := IssueMutationScope{Payload: domain.IssueUpdateInput{ParentID: &ancestor}, NewParentID: ancestor, IncludeFamily: true}
	wide := IssueMutationScope{Payload: domain.IssueUpdateInput{StateID: &f.state.ID}, IncludeFamily: true}
	for i := range 1000 {
		wide.RelatedIDs = append(wide.RelatedIDs, fmt.Sprintf("relative-%d", i))
	}
	var admitted []*issueRowWrite
	for _, scope := range []IssueMutationScope{wide, deep} {
		w, err := f.view.newIssueRowWrite(f.ctx, f.workspace, f.issue.ID, nil, scope, func(*domain.Bootstrap, *domain.Issue) error {
			t.Fatal("unexpected mutation")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.apply(f.ctx, func() {}); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("active member, parent %q: %v", scope.NewParentID, err)
		}
		admitted = append(admitted, w)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, f.issue.Creator.ID); err != nil {
		t.Fatal(err)
	}
	for _, w := range admitted {
		if err := w.apply(f.ctx, func() {}); !errors.Is(err, ErrResourceAccessChanged) && !errors.Is(err, ErrAuthForbidden) {
			t.Fatalf("suspended member, parent %q: %v", w.scope.NewParentID, err)
		}
	}
}

func TestIssueRowWriteKeyExpiry(t *testing.T) {
	f := newIssueRowFixture(t)
	expired := time.Unix(1, 0)
	key := domain.APIKey{ID: "editor", Actor: "user", CreatorID: f.issue.Creator.ID, ExpiresAt: &expired}
	authority := admittedAuthority(t, f.view, f.workspace, key.CreatorID, "", 0, &key)
	title := "Edit"
	_, err := f.update(WithWriteAuthority(f.ctx, authority), domain.IssueUpdateInput{Title: &title}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
		issue.Title = title
		return nil
	})
	if !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("expired key: %v", err)
	}
	if got, err := f.view.IssueRecord(t.Context(), f.workspace, f.issue.ID); err != nil || got.Title != f.issue.Title {
		t.Fatalf("stored title %q: %v", got.Title, err)
	}
}

func TestIssueRowWriteActorBinding(t *testing.T) {
	f := newIssueRowFixture(t)
	ctx := ContextWithActor(f.ctx, f.data.Viewer)
	title := "Edit"
	_, err := f.update(ctx, domain.IssueUpdateInput{Title: &title}, func(*domain.Bootstrap, *domain.Issue) error {
		t.Fatal("callback ran for a different workspace member")
		return nil
	})
	if !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("changed actor: %v", err)
	}
}

func TestIssueRowWriteVersionAuthority(t *testing.T) {
	f := newIssueRowFixture(t)
	title, version := "Edit", int64(-1)
	conflict := func() error {
		scope := IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}
		_, err := f.view.UpdateIssueRecord(f.ctx, f.workspace, f.issue.ID, &version, scope, func(*domain.Bootstrap, *domain.Issue) error {
			t.Fatal("callback ran on a version conflict")
			return nil
		})
		return err
	}
	if err := conflict(); !errors.Is(err, ErrIssueVersion) {
		t.Fatal("current authority", err)
	}
	if err := f.UpdateMemberRole(t.Context(), f.data.Workspace.ID, f.issue.Creator.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := conflict(); !errors.Is(err, ErrResourceAccessChanged) || errors.Is(err, ErrIssueVersion) {
		t.Fatal("changed authority", err)
	}
}

func TestIssueRowWriteDeadlineAfterEvent(t *testing.T) {
	f := newIssueRowFixture(t)
	authority := writeAuthorityFrom(f.ctx)
	staged := false
	ctx := WithSQLStatementObserver(f.ctx, func(q string) {
		if strings.HasPrefix(q, "INSERT INTO domain_events(") {
			staged = true
			authority.deadline = time.Unix(1, 0)
		}
	})
	title := "Edit"
	_, err := f.update(ctx, domain.IssueUpdateInput{Title: &title}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
		issue.Title = title
		return nil
	})
	if !staged || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("event staged=%t, expired admission: %v", staged, err)
	}
	if got, err := f.view.IssueRecord(t.Context(), f.workspace, f.issue.ID); err != nil || got.Title != f.issue.Title {
		t.Fatalf("stored title %q: %v", got.Title, err)
	}
}

func TestIssueRowWriteReplayVersion(t *testing.T) {
	f := newIssueRowFixture(t)
	initial, err := f.view.IssueRecord(t.Context(), f.workspace, f.issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithChatMutationKey(f.ctx, "row-edit")
	var rebase int64
	calls := 0
	edit := func() domain.Issue {
		t.Helper()
		title := "First"
		scope := IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}, RebaseVersion: &rebase}
		got, err := f.view.UpdateIssueRecord(ctx, f.workspace, initial.ID, &initial.Version, scope, func(_ *domain.Bootstrap, issue *domain.Issue) error {
			calls++
			issue.Title = title
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := edit()
	if rebase != first.Version || rebase != initial.Version+1 {
		t.Fatalf("first version=%d rebase=%d", first.Version, rebase)
	}
	title := "Later"
	later, err := f.update(f.ctx, domain.IssueUpdateInput{Title: &title}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
		issue.Title = title
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rebase = 0
	if got := edit(); calls != 1 || got.Title != title || got.Version != later.Version || rebase != first.Version {
		t.Fatalf("replay: calls=%d title=%q version=%d rebase=%d", calls, got.Title, got.Version, rebase)
	}
}

func TestIssueRowWriteUnchangedReceipt(t *testing.T) {
	f := newIssueRowFixture(t)
	ctx := WithChatMutationKey(f.ctx, "row-unchanged")
	calls, events := 0, 0
	f.view.SetRealtimeSink(func(string, domain.RealtimeEvent) { events++ })
	for range 2 {
		got, err := f.update(ctx, domain.IssueUpdateInput{Title: &f.issue.Title}, func(*domain.Bootstrap, *domain.Issue) error {
			calls++
			return ErrNoMutation
		})
		if err != nil || got.Title != f.issue.Title || calls != 1 || events != 0 {
			t.Fatalf("unchanged edit: title=%q calls=%d events=%d err=%v", got.Title, calls, events, err)
		}
	}
}
