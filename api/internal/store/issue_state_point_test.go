package store

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func statePointFixture(t *testing.T, child bool) (scaleFixture, *SQLiteStore, domain.Issue, IssueMutationScope) {
	t.Helper()
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	scope := IssueMutationScope{IncludeFamily: true, Payload: domain.IssueUpdateInput{StateID: new("p21-completed")}}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), f.data.Workspace.URLKey, "state.boundaries", "", nil, func(data *domain.Bootstrap) error {
		scope.RelatedIDs = nil // A retried write calls this again.
		if data.TeamSettings == nil {
			data.TeamSettings = make(map[string]domain.TeamSettings)
		}
		data.TeamSettings[issue.Team.ID] = domain.TeamSettings{TeamID: issue.Team.ID, ProgressOrder: "first", TriageEnabled: true}
		for i, id := range []string{"edge-1", "edge-2"} {
			other := issue
			other.ID, other.Identifier, other.Number = id, []string{"P21-2", "P21-3"}[i], i+2
			other.State = domain.WorkflowState{ID: "p21-completed", Type: "completed", Name: "Completed", TeamID: issue.Team.ID}
			other.SortOrder = float64(i + 1)
			if child && i == 0 {
				other.ParentID = &issue.ID
			}
			data.Issues = append(data.Issues, other)
			scope.RelatedIDs = append(scope.RelatedIDs, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, scaleIssuePersistenceView(t, f, true, false), issue, scope
}

func statePointEdit(data *domain.Bootstrap, current *domain.Issue) error {
	for _, state := range data.States {
		if state.TeamID == current.Team.ID && state.ID == "p21-completed" {
			current.State = state
			now := time.Now().UTC()
			current.CompletedAt, current.StatusChangedAt, current.SortOrder = &now, &now, 0
			return nil
		}
	}
	return errors.New("missing target workflow state")
}

func TestIssueStatePoint(t *testing.T) {
	f, s, issue, scope := statePointFixture(t, false)
	w := f.data.Workspace.URLKey
	ctx, cancel := context.WithTimeout(priorityTestPolicy(t, s, w), 10*time.Second)
	defer cancel()
	before, err := readMetadataStamp(ctx, s.db, w)
	if err != nil {
		t.Fatal(err)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	state := scope.Payload.(domain.IssueUpdateInput).StateID
	for _, kind := range []string{"boundary", "project", "request", "team", "state"} {
		_, err := s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, func(data *domain.Bootstrap, current *domain.Issue) error {
			if err := statePointEdit(data, current); err != nil {
				return err
			}
			switch kind {
			case "boundary":
				for i := range data.Issues {
					if data.Issues[i].ID == "edge-1" {
						data.Issues[i].Project.ID = "rewritten"
					}
				}
			case "project":
				current.Project.ID = "rewritten"
			case "request":
				*state = "rewritten"
			case "team":
				current.Team.ID = "rewritten"
			case "state":
				current.State.Type = "started"
			}
			return nil
		})
		*state = "p21-completed"
		if !errors.Is(err, ErrBoundedMetadataCoverage) {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	called := 0
	edit := func(data *domain.Bootstrap, current *domain.Issue) error {
		called++
		if len(data.Issues) != 3 {
			t.Fatalf("missing boundary, issues=%d", len(data.Issues))
		}
		return statePointEdit(data, current)
	}
	updated, err := s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, edit)
	if err != nil || updated.Version != issue.Version+1 || updated.State.ID != *state || len(updated.AffectedIssues) != 0 {
		t.Fatalf("version=%d state=%s affected=%d err=%v", updated.Version, updated.State.ID, len(updated.AffectedIssues), err)
	}
	if _, err := s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, edit); !errors.Is(err, ErrIssueVersion) {
		t.Fatalf("stale version: %v", err)
	}
	ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead).pointEpoch = "obsolete"
	if _, err := s.UpdateIssueRecord(ctx, w, issue.ID, nil, scope, edit); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("stale grant: %v", err)
	}
	if after, err := readMetadataStamp(ctx, s.db, w); err != nil || after != before {
		t.Fatalf("metadata changed: %v %v %v", before, after, err)
	}
	var events, jobs int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='issue.updated' AND aggregate_id=?", f.data.Workspace.ID, issue.ID).Scan(&events); err != nil || events != 1 || called != 1 {
		t.Fatalf("events=%d calls=%d err=%v", events, called, err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?", w, PostCommitProjectProgress).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("progress jobs=%d err=%v", jobs, err)
	}
}

// A stale server can hold a source but no directory for a delta. The state
// change and other row writers must rebuild it instead of refusing for ever.
// With a directory, a conflict costs a delta and never a full rebuild.
func TestRowWritesRecoverLostPublication(t *testing.T) {
	for _, test := range []struct {
		write string
		lost  bool
	}{{"state", true}, {"state", false}, {"small-record", true}, {"small-record", false}} {
		write := test.write
		t.Run(fmt.Sprintf("%s/lost=%t", write, test.lost), func(t *testing.T) {
			f, _, issue, scope := statePointFixture(t, false)
			w := f.data.Workspace.URLKey
			s := coldIncrementalReloadedView(t, f, w)
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), w, "state.peer", "", nil, func(data *domain.Bootstrap) error {
				data.Projects[0].Name = "Renamed by a peer"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if test.lost {
				forgetColdPublications(s.metadataResidency, w)
			}
			if err := s.checkResidentMutationCopy(t.Context(), w); !errors.Is(err, errMutationCopyStale) {
				t.Fatalf("the source is not stale: %v", err)
			}
			var trace WorkspaceReloadTrace
			ctx := WithWorkspaceReloadTrace(priorityTestPolicy(t, s, w), &trace)
			calls := 0
			var err error
			if write == "state" {
				if s.pointStateID(ctx, w, scope) == "" {
					t.Fatal("state change did not select the row writer")
				}
				_, err = s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, func(data *domain.Bootstrap, current *domain.Issue) error {
					calls++
					return statePointEdit(data, current)
				})
			} else {
				err = s.smallRecordWrite(ctx, w, true, func(ctx context.Context, a *smallRecordAttempt) error {
					calls++
					return a.current(ctx)
				})
			}
			if err != nil || calls != 1 {
				t.Fatalf("write on a stale server: calls=%d err=%v", calls, err)
			}
			full, delta := 0, 1
			if test.lost {
				full, delta = 1, 0
			}
			if trace.FullAttempts != full || trace.DeltaAttempts != delta {
				t.Fatalf("refresh used %d full builds and %d deltas, want %d and %d", trace.FullAttempts, trace.DeltaAttempts, full, delta)
			}
		})
	}
}

// Writers that queued behind a full rebuild share its directory. A write that
// landed in between costs them a delta, not a rebuild each.
func TestQueuedRefreshSharesRebuiltDirectory(t *testing.T) {
	f, _, _, _ := statePointFixture(t, false)
	w := f.data.Workspace.URLKey
	s := coldIncrementalReloadedView(t, f, w)
	rename := func(name string) {
		t.Helper()
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), w, "state.peer", "", nil, func(data *domain.Bootstrap) error {
			data.Projects[0].Name = name
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	const reason = "refresh without directory"
	count := func() int64 {
		counter, ok := coldPublishFallbackReasons.Load(reason)
		if !ok {
			return 0
		}
		return counter.(*atomic.Int64).Load()
	}
	rename("First")
	forgetColdPublications(s.metadataResidency, w)
	before := count()
	var first WorkspaceReloadTrace
	if err := s.refreshCoordinatedSource(WithWorkspaceReloadTrace(t.Context(), &first), w); err != nil {
		t.Fatal(err)
	}
	if first.FullAttempts != 1 || count() != before+1 {
		t.Fatalf("first writer used %d full builds, %d counted", first.FullAttempts, count()-before)
	}
	rename("Second")
	var queued WorkspaceReloadTrace
	// Both writers found no directory. This one gets the slot second.
	if err := s.recoverCoordinatedSource(WithWorkspaceReloadTrace(t.Context(), &queued), w, false, nil, errMutationCopyStale); err != nil {
		t.Fatal(err)
	}
	if queued.FullAttempts != 0 || queued.DeltaAttempts != 1 || count() != before+1 {
		t.Fatalf("queued writer used %d full builds and %d deltas, %d counted", queued.FullAttempts, queued.DeltaAttempts, count()-before)
	}
	if err := s.checkResidentMutationCopy(t.Context(), w); err != nil {
		t.Fatal("queued writer left a stale source", err)
	}
}

func TestIssueStatePointFamilyFallback(t *testing.T) {
	f, s, issue, scope := statePointFixture(t, true)
	w := f.data.Workspace.URLKey
	ctx := priorityTestPolicy(t, s, w)
	calls := 0
	_, err := s.UpdateIssueRecord(ctx, w, issue.ID, nil, scope, func(data *domain.Bootstrap, current *domain.Issue) error {
		calls++
		for i := range data.Issues {
			if data.Issues[i].ParentID != nil && *data.Issues[i].ParentID == current.ID {
				data.Issues[i].Version++
				return statePointEdit(data, current)
			}
		}
		return errors.New("missing child")
	})
	if err != nil || calls != 1 {
		t.Fatalf("family calls=%d err=%v", calls, err)
	}
}

func TestIssueStatePointWorkflowContention(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	f, s, issue, scope := statePointFixture(t, false)
	w := f.data.Workspace.URLKey
	ctx, cancel := context.WithTimeout(priorityTestPolicy(t, s, w), 15*time.Second)
	defer cancel()
	calls := 0
	edit := func(data *domain.Bootstrap, current *domain.Issue) error {
		calls++
		return statePointEdit(data, current)
	}
	for _, query := range []string{
		"SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='states' AND record_key='p21-completed' FOR UPDATE",
		"SELECT 1 FROM metadata_field_versions WHERE workspace_key=? AND field='teamSettings' FOR UPDATE",
		"SELECT 1 FROM issue_records WHERE workspace_key=? AND id='edge-2' FOR UPDATE",
	} {
		writer := beginFenceTx(t, f.SQLiteStore)
		defer writer.Rollback()
		var one int
		if err := writer.QueryRowContext(ctx, query, w).Scan(&one); err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpdateIssueRecord(ctx, w, issue.ID, nil, scope, edit); !errors.Is(err, ErrConcurrentWrite) || calls != 0 {
			t.Fatalf("contended %s: calls=%d err=%v", query, calls, err)
		}
		if err := writer.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, edit); err != nil || calls != 1 {
		t.Fatalf("release: calls=%d err=%v", calls, err)
	}
}

func TestIssueStatePointScope(t *testing.T) {
	issue := domain.Issue{Team: domain.Team{ID: "team"}, State: domain.WorkflowState{Type: "unstarted"}}
	data := domain.Bootstrap{
		States:        []domain.WorkflowState{{ID: "done", Type: "completed"}, {ID: "started", Type: "started"}, {ID: "backlog", Type: "backlog"}},
		CycleSettings: map[string]domain.CycleSettings{"team": {Enabled: true, AutoAddStarted: true}},
		TeamSettings:  map[string]domain.TeamSettings{"team": {TeamID: "team", TriageEnabled: true}},
	}
	if _, ok := pointWorkflowState(&data, issue, "done"); !ok {
		t.Fatal("shared workflow should be available")
	}
	for _, id := range []string{"started", "backlog", "missing"} {
		if _, ok := pointWorkflowState(&data, issue, id); ok {
			t.Fatalf("unreviewed state %q", id)
		}
	}
	data.CycleSettings["team"] = domain.CycleSettings{Enabled: true, AutoAddCompleted: true}
	if _, ok := pointWorkflowState(&data, issue, "done"); ok {
		t.Fatal("cycle assignment bypassed")
	}
	delete(data.CycleSettings, "team")
	issue.State.Type = "backlog"
	if _, ok := pointWorkflowState(&data, issue, "done"); ok {
		t.Fatal("triage bypassed")
	}
	issue.State.Type = "unstarted"
	data.TeamSettings["team"] = domain.TeamSettings{TeamID: "team", AutoCloseSubIssues: true}
	if _, ok := pointWorkflowState(&data, issue, "done"); ok {
		t.Fatal("child automation bypassed")
	}
	data.TeamSettings["team"] = domain.TeamSettings{TeamID: "team", InheritWorkflowStatuses: true, ParentTeamID: "owner"}
	data.States = append(data.States, domain.WorkflowState{ID: "specific", TeamID: "owner", Type: "unstarted"})
	if _, ok := pointWorkflowState(&data, issue, "done"); ok {
		t.Fatal("shared state shadows inherited workflow")
	}
	if _, ok := pointWorkflowState(&data, issue, "specific"); !ok {
		t.Fatal("missing inherited state")
	}
}
