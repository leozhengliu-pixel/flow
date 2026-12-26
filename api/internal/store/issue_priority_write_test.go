package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func priorityTestPolicy(t *testing.T, s *SQLiteStore, w string) context.Context {
	t.Helper()
	stamp, epoch, err := s.accessStampAndEpoch(t.Context(), w)
	if err != nil || epoch == "" {
		t.Fatalf("point policy unavailable %v", err)
	}
	read := &IssueWriteAuthorizationRead{pointPolicy: true, pointPolicyNeutral: true, pointStamp: stamp, pointEpoch: epoch, owner: &ResourceRead{store: s}, query: IssueRecordQuery{Workspace: w}}
	return context.WithValue(t.Context(), issuePointWritePolicyKey{}, read)
}

func TestIssuePriorityPoint(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	s := scaleIssuePersistenceView(t, f, true, false)
	w := f.data.Workspace.URLKey
	ctx, cancel := context.WithTimeout(priorityTestPolicy(t, s, w), 4*time.Second)
	defer cancel()
	input := domain.IssueUpdateInput{Priority: new(2), ExpectedVersion: &issue.Version}
	scope := IssueMutationScope{Payload: input}
	if !s.priorityPointWrite(ctx, w, scope) {
		t.Fatal("point write not selected")
	}
	mixed := input
	mixed.Title = new("title")
	if !s.priorityPointWrite(ctx, w, IssueMutationScope{Payload: mixed}) {
		t.Fatal("title and priority point write not selected")
	}
	mixed.StateID = new("state")
	if s.priorityPointWrite(ctx, w, IssueMutationScope{Payload: mixed}) || s.priorityPointWrite(t.Context(), w, scope) {
		t.Fatal("unreviewed input selected")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	called := 0
	update := func(data *domain.Bootstrap, current *domain.Issue) error { called++; current.Priority = 2; return nil }
	if _, err := s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, func(data *domain.Bootstrap, current *domain.Issue) error { current.Team.ID = "wrong"; return nil }); !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatalf("outside scope: %v", err)
	}
	updated, err := s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, update)
	if err != nil || updated.Priority != 2 || updated.Version != issue.Version+1 {
		t.Fatalf("version=%d priority=%d err=%v", updated.Version, updated.Priority, err)
	}
	if _, err := s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, update); !errors.Is(err, ErrIssueVersion) {
		t.Fatalf("expected stale version: %v", err)
	}
	read := ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead)
	read.pointEpoch = "obsolete"
	if _, err := s.UpdateIssueRecord(ctx, w, issue.ID, nil, scope, update); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("obsolete grant: %v", err)
	}
	var jobs int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind='project_progress'", w).Scan(&jobs); err != nil || jobs != 1 || called != 1 {
		t.Fatalf("jobs=%d callbacks=%d err=%v", jobs, called, err)
	}
}

func TestIssuePriorityParallel(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires concurrent writers")
	}
	f, issue := scaleIssuePersistenceFixture(t, nil, nil)
	w := f.data.Workspace.URLKey
	other := issue
	other.ID, other.Identifier, other.Number, other.Project = "p21-other", "P21-2", 2, nil
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), w, "priority.seed", "", nil, func(data *domain.Bootstrap) error { data.Issues = append(data.Issues, other); return nil }); err != nil {
		t.Fatal(err)
	}
	s := scaleIssuePersistenceView(t, f, true, false)
	a, b := priorityTestPolicy(t, s, w), priorityTestPolicy(t, s, w)
	ctx, cancel := context.WithTimeout(a, 10*time.Second)
	defer cancel()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	scope := IssueMutationScope{Payload: domain.IssueUpdateInput{Priority: new(2)}}
	go func() {
		_, err := s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, func(data *domain.Bootstrap, target *domain.Issue) error {
			select {
			case <-entered:
			default:
				close(entered)
			}
			select {
			case <-release:
				target.Priority = 2
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("callback not reached: %v", err)
	}
	b, stop := context.WithTimeout(b, 4*time.Second)
	defer stop()
	second, err := s.UpdateIssueRecord(b, w, other.ID, &other.Version, scope, func(data *domain.Bootstrap, target *domain.Issue) error { target.Priority = 2; return nil })
	close(release)
	first := <-done
	if first != nil || err != nil || second.Priority != 2 {
		t.Fatalf("blocked writes first=%v second=%v", first, err)
	}
}

func TestIssueTitlePriorityPoint(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, nil, nil)
	s := scaleIssuePersistenceView(t, f, true, false)
	w := f.data.Workspace.URLKey
	ctx, cancel := context.WithTimeout(priorityTestPolicy(t, s, w), 4*time.Second)
	defer cancel()
	input := domain.IssueUpdateInput{Priority: new(2), ExpectedVersion: &issue.Version}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	for _, title := range []*string{nil, new("  requested  ")} {
		input.Title = title
		scope := IssueMutationScope{Payload: input}
		_, err := s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, func(_ *domain.Bootstrap, current *domain.Issue) error {
			if title != nil {
				*title = "unrequested"
			}
			current.Title = "unrequested"
			return nil
		})
		if !errors.Is(err, ErrBoundedMetadataCoverage) {
			t.Fatalf("unexpected title change: %v", err)
		}
	}
	input.Title = new("  requested  ")
	scope := IssueMutationScope{Payload: input}
	calls := 0
	update := func(_ *domain.Bootstrap, current *domain.Issue) error {
		calls++
		current.Title = "requested"
		current.Priority = 2
		return nil
	}
	got, err := s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, update)
	if err != nil || got.Title != "requested" || got.Priority != 2 || got.Version != issue.Version+1 {
		t.Fatalf("version=%d err=%v", got.Version, err)
	}
	if _, err := s.UpdateIssueRecord(ctx, w, issue.ID, &issue.Version, scope, update); !errors.Is(err, ErrIssueVersion) {
		t.Fatalf("stale title version: %v", err)
	}
	read := ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead)
	read.pointEpoch = "obsolete"
	if _, err := s.UpdateIssueRecord(ctx, w, issue.ID, nil, scope, update); !errors.Is(err, ErrAuthForbidden) || calls != 1 {
		t.Fatalf("revoked: calls=%d err=%v", calls, err)
	}
}

func TestIssuePriorityCurrentCycleSettings(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, nil, nil)
	ws, team := f.data.Workspace.URLKey, issue.Team.ID
	cycle := domain.Cycle{ID: "priority-cycle", TeamID: team, Status: "current"}
	set := func(enabled bool) {
		t.Helper()
		err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "cycle.settings_updated", team, nil, func(data *domain.Bootstrap) error {
			if enabled {
				data.Cycles = append(data.Cycles, cycle)
			}
			data.CycleSettings[team] = domain.CycleSettings{Enabled: enabled, AutoAddStarted: true}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	set(true)
	s := scaleIssuePersistenceView(t, f, true, false)
	ctx := ContextWithActor(priorityTestPolicy(t, s, ws), f.data.Viewer)
	changed := false
	// The actor lookup follows retention of the point image and precedes BeginTx.
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if !changed && strings.Contains(q, "SELECT role,status FROM workspace_memberships") {
			changed = true
			set(false)
		}
	})
	scope := IssueMutationScope{Payload: domain.IssueUpdateInput{Priority: new(2)}}
	calls := 0
	got, err := s.UpdateIssueRecord(ctx, ws, issue.ID, nil, scope, func(data *domain.Bootstrap, target *domain.Issue) error {
		calls++
		target.Priority = 2
		settings := data.CycleSettings[team]
		if settings.Enabled && settings.AutoAddStarted && target.State.Type == "started" {
			target.CycleID = &cycle.ID
		}
		return nil
	})
	if !changed || err != nil || calls != 1 || got.Priority != 2 || got.CycleID != nil {
		t.Fatalf("settings changed=%t callbacks=%d priority=%d assigned=%t err=%v", changed, calls, got.Priority, got.CycleID != nil, err)
	}
}

func TestIssuePriorityUnrelatedProject(t *testing.T) {
	for _, change := range []string{"none", "project", "cycle", "absent"} {
		t.Run(change, func(t *testing.T) {
			f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: summaryProjectID, Name: "Other project"}}, nil)
			ws, team := f.data.Workspace.URLKey, issue.Team.ID
			cycle := domain.Cycle{ID: "priority-current", TeamID: team, Status: "current"}
			seed := WithColdWork(t.Context(), "workspace fixture")
			if change == "absent" {
				for _, field := range []string{"cycleSettings", "teamSettings", "cycles"} {
					if _, err := f.db.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=?", ws, field); err != nil {
						t.Fatal(err)
					}
					rootCollection(t, f.SQLiteStore, ws, field, nil)
				}
			} else if err := f.MutateWorkspace(seed, ws, "cycle.created", cycle.ID, nil, func(data *domain.Bootstrap) error {
				data.CycleSettings[team] = domain.CycleSettings{Enabled: true, AutoAddStarted: true}
				data.Cycles = append(data.Cycles, cycle)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			scaleCompleteWorkspaceCatalog(t, f, ws)
			f.db.boundedCatalog.Store(true)
			t.Cleanup(func() { f.db.boundedCatalog.Store(false) })
			s := coldIncrementalReloadedView(t, f, ws)
			ctx := ContextWithActor(priorityTestPolicy(t, s, ws), f.data.Viewer)
			before := ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead).pointStamp
			attempts, calls, probes := 0, 0, 0
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if strings.Contains(q, "field='cycleSettings'") {
					probes++
				}
				// The callback follows validation, so it cannot count attempts
				// discarded before validation. Count the actor read as well.
				if !strings.Contains(q, "SELECT role,status FROM workspace_memberships") {
					return
				}
				attempts++
				if attempts != 1 || change == "none" {
					return
				}
				var err error
				if change == "project" || change == "absent" {
					err = editSummary(summaryEditContext(t.Context(), f.data.Viewer), s, ws, "Changed", nil)
				} else {
					err = f.MutateWorkspace(seed, ws, "cycle.updated", cycle.ID, nil, func(data *domain.Bootstrap) error {
						for i := range data.Cycles {
							if data.Cycles[i].ID == cycle.ID {
								data.Cycles[i].Status = "completed"
							}
						}
						return nil
					})
				}
				if err != nil {
					t.Fatal(err)
				}
				after, err := readMetadataStamp(t.Context(), s.db, ws)
				if err != nil || before == after {
					t.Fatalf("expected a committed metadata change: %v", err)
				}
			})
			scope := IssueMutationScope{Payload: domain.IssueUpdateInput{Priority: new(2)}}
			got, err := s.UpdateIssueRecord(ctx, ws, issue.ID, nil, scope, func(data *domain.Bootstrap, target *domain.Issue) error {
				calls++
				target.Priority = 2
				for _, c := range data.Cycles {
					if c.TeamID == team && c.Status == "current" {
						target.CycleID = &c.ID
						break
					}
				}
				return nil
			})
			wantAttempts, wantProbes, wantCycle := 1, 1, cycle.ID
			if change == "none" {
				wantProbes = 0
			} else if change == "absent" {
				wantCycle = ""
			} else if change == "cycle" {
				wantAttempts, wantCycle = 2, ""
			}
			if err != nil || calls != 1 || attempts != wantAttempts || got.Priority != 2 || optionalString(got.CycleID) != wantCycle {
				t.Fatalf("attempts=%d callbacks=%d priority=%d cycle=%q err=%v", attempts, calls, got.Priority, optionalString(got.CycleID), err)
			}
			if probes != wantProbes {
				t.Fatalf("team input reads=%d want %d", probes, wantProbes)
			}
		})
	}
}

// A title edit uses the general writer even with a neutral point policy.
func TestIssueUpdatePolicyBinding(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	s := scaleIssuePersistenceView(t, f, true, false)
	ws := f.data.Workspace.URLKey
	for _, name := range []string{"workspace", "store", "current"} {
		ctx := priorityTestPolicy(t, s, ws)
		read := ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead)
		switch name {
		case "workspace":
			read.query.Workspace += "-other"
		case "store":
			read.owner.store = f.SQLiteStore
		}
		loaded, calls := false, 0
		ctx = WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "FROM workspace_content_records WHERE workspace_key=? AND kind='notification'") {
				loaded = true
			}
		})
		scope := IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &name}}
		got, err := s.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, scope, func(_ *domain.Bootstrap, current *domain.Issue) error {
			calls++
			current.Title = name
			return nil
		})
		if !loaded || name == "current" && (err != nil || calls != 1 || got.Title != name) || name != "current" && (!errors.Is(err, ErrAuthForbidden) || calls != 0 || got.ID != "") {
			t.Fatalf("%s loaded=%t callbacks=%d issue=%q err=%v", name, loaded, calls, got.ID, err)
		}
	}
}
