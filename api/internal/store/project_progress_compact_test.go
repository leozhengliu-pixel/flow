package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestProjectProgressCompactDifferential(t *testing.T) {
	rng := rand.New(rand.NewPCG(283, 691))
	for trial := range 120 {
		end := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, rng.IntN(365))
		start := end.AddDate(0, 0, -rng.IntN(365*38))
		states := map[string]domain.WorkflowState{}
		kinds := []string{"backlog", "unstarted", "started", "completed", "canceled", "triage", "duplicate"}
		for _, kind := range kinds {
			states[kind] = domain.WorkflowState{ID: kind, Type: kind}
		}
		var issues []progressIssue
		activities := map[string][]domain.ActivityEvent{}
		for index := range rng.IntN(45) + 1 {
			id := strconv.Itoa(index)
			estimate := float64(rng.IntN(40)) / 4
			created := start.AddDate(0, 0, rng.IntN(int((end.Unix()-start.Unix())/86400)+1))
			issue := progressIssue{id: id, created: created, state: states[kinds[rng.IntN(len(kinds))]]}
			if rng.IntN(2) == 0 {
				issue.estimate = &estimate
			}
			activities[id] = []domain.ActivityEvent{{Type: "issue.updated", CreatedAt: created.AddDate(0, 0, 7), Metadata: domain.ActivityMetadata{"stateBeforeId": kinds[rng.IntN(len(kinds))], "estimateBefore": "1.25"}}}
			issues = append(issues, issue)
		}
		legacy := domain.Project{StartDate: stringPtr(start.Format(time.DateOnly))}
		if trial%2 == 0 {
			legacy.StartDate = nil
		}
		fresh := legacy
		refreshProjectProgress(&legacy, issues, states, activities, nil, end)
		refreshProjectProgressForm(&fresh, issues, states, activities, nil, end, true)
		migrated := legacy
		if !compactStoredProgress(&migrated) || !slices.Equal(migrated.ProgressHistory, fresh.ProgressHistory) {
			t.Fatalf("trial %d: compact writer and legacy compaction differ", trial)
		}
		if len(fresh.ProgressHistory) > maxCompactProgressPoints || !fresh.ProgressHistoryCompact || len(fresh.ScopeHistory) != 0 {
			t.Fatalf("trial %d: invalid compact record", trial)
		}
		for index := 1; index < len(fresh.ProgressHistory)-1; index++ {
			if sameProgressTotals(fresh.ProgressHistory[index-1], fresh.ProgressHistory[index]) {
				t.Fatalf("trial %d: repeated run stored", trial)
			}
		}
		window := ProjectProgressWindow{Limit: ProjectProgressMaxPage, From: end.AddDate(-2, 0, 0)}
		page := newProgressWindowPage(window)
		if err := page.expand(fresh.ProgressHistory); err != nil {
			t.Fatal(err)
		}
		// Check the original fields individually, including those with zero
		// values. This oracle does not use appendPoint's derivation.
		want := newProgressWindowPage(window)
		for _, point := range legacy.ProgressHistory {
			totals := progressTotalsAt(states, activities, issues, point.Date, nil)
			want.append(0, domain.ProjectProgressHistoryPoint{Date: point.Date, Value: float64(totals.scope), ScopeCount: totals.scope, ScopeEstimate: totals.scopeEstimate})
			want.append(1, domain.ProjectProgressHistoryPoint{Date: point.Date, Value: totals.scopeEstimate, ScopeCount: totals.scope, ScopeEstimate: totals.scopeEstimate})
			want.append(2, domain.ProjectProgressHistoryPoint{Date: point.Date, Value: totals.completedEstimate, CompletedEstimate: totals.completedEstimate, CompletedIssueCount: totals.completed})
			want.append(3, domain.ProjectProgressHistoryPoint{Date: point.Date, Value: totals.startedEstimate, StartedEstimate: totals.startedEstimate, StartedIssueCount: totals.started})
			want.append(4, point)
		}
		if !reflect.DeepEqual(page.history(), want.history()) {
			t.Fatalf("trial %d: recent history differs", trial)
		}
	}
}

func TestProjectProgressMixedStorage(t *testing.T) {
	bootstrapProjectionReadSetup(t)
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	end := utcDay(time.Now())
	start := end.AddDate(-20, 0, 0).Format(time.DateOnly)
	stored := domain.Project{ID: "history-mixed", Name: "History mixed", StartDate: &start, TeamIDs: []string{f.data.Teams[0].ID}}
	issue := progressIssue{id: "old-issue", created: end.AddDate(-19, 0, 0), state: domain.WorkflowState{Type: "started"}}
	refreshProjectProgress(&stored, []progressIssue{issue}, nil, nil, nil, end)
	second := stored
	second.ID = "history-untouched"
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	journalScalePut(t, tx, workspace, "projects", stored.ID, stored)
	journalScalePut(t, tx, workspace, "projects", second.ID, second)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	read := func(id string, window ProjectProgressWindow) domain.ProjectProgressHistory {
		t.Helper()
		result, err := f.BeginProjectProgressRead(ctx, workspace, f.data.Viewer.ID, nil, id, window)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		return result.History
	}
	window := ProjectProgressWindow{Limit: 80, From: end.AddDate(-2, 0, 0), To: end}
	var legacy []domain.ProjectProgressHistoryPoint
	for {
		page := read(stored.ID, window)
		legacy = append(slices.Clone(page.ProgressHistory), legacy...)
		if page.Before == "" {
			break
		}
		window.Before, err = time.Parse(time.DateOnly, page.Before)
		if err != nil {
			t.Fatal(err)
		}
	}
	window.Limit, window.Before = ProjectProgressMaxPage, time.Time{}
	before := read(stored.ID, window)
	if !slices.Equal(before.ProgressHistory, legacy) || len(legacy) < 104 {
		t.Fatal("legacy cursor changed the series")
	}
	raw := func(id string) []byte {
		t.Helper()
		var value []byte
		if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, id).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	beforeBytes := len(raw(stored.ID))
	stamp, err := readMetadataStamp(ctx, f.db, workspace)
	if err != nil {
		t.Fatal(err)
	}
	ref := projectProgressRecord{workspace, stored.ID}
	if changed, err := f.rewriteProjectProgress(ctx, ref, false); err != nil || !changed {
		t.Fatalf("compact: %v %v", changed, err)
	}
	afterStamp, err := readMetadataStamp(ctx, f.db, workspace)
	if err != nil || afterStamp.revision <= stamp.revision {
		t.Fatalf("compact revision did not advance: %v %v -> %v", err, stamp, afterStamp)
	}
	if changed, err := f.rewriteProjectProgress(ctx, ref, false); err != nil || changed {
		t.Fatalf("resume: %v %v", changed, err)
	}
	var row domain.Project
	compactBytes := len(raw(stored.ID))
	if err := json.Unmarshal(raw(stored.ID), &row); err != nil || !row.ProgressHistoryCompact || len(row.ProgressHistory) != 3 || compactBytes >= beforeBytes/5 {
		t.Fatalf("unexpected compact storage: %v, %d points, %d -> %d bytes", err, len(row.ProgressHistory), beforeBytes, compactBytes)
	}
	t.Logf("20-year project history record: %d -> %d bytes", beforeBytes, compactBytes)
	for _, id := range []string{stored.ID, second.ID} {
		if actual := read(id, window); !reflect.DeepEqual(actual, before) {
			t.Fatalf("mixed read differs for %s", id)
		}
	}
	if changed, err := f.rewriteProjectProgress(ctx, ref, true); err != nil || !changed {
		t.Fatalf("unpack: %v %v", changed, err)
	}
	row = domain.Project{}
	if err := json.Unmarshal(raw(stored.ID), &row); err != nil || row.ProgressHistoryCompact || len(row.ProgressHistory) != len(stored.ProgressHistory) || !reflect.DeepEqual(read(stored.ID, window), before) {
		t.Fatalf("unpack failed to restore the legacy grid and recent values: %v", err)
	}
	if _, err := f.BeginProjectProgressRead(ctx, workspace, "unknown-member", nil, stored.ID, window); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("nonmember read: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.BeginProjectProgressRead(canceled, workspace, f.data.Viewer.ID, nil, stored.ID, window); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read: %v", err)
	}
}

// These store fixtures have no dispatcher. A single worker page covers all
// pending events for their one project, including an earlier label edit.
func publishProgressThroughIssueUpdate(t *testing.T, f scaleFixture, project string) {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	want := scaleHead(t, f)
	runProjectProgressFixture(t, f.SQLiteStore, workspace)
	var pending int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind='project_progress'`, workspace).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if got := projectProgressFixtureCursor(t, f, project); pending != 0 || got != want {
		t.Fatalf("progress jobs remaining=%d covered=%s want=%s", pending, got, want)
	}
}

func TestProjectProgressCompactWriter(t *testing.T) {
	bootstrapProjectionReadSetup(t)
	f := journalScaleDatabase(t)
	f.db.projectProgressCompaction = true
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	today := utcDay(time.Now())
	start := today.AddDate(-5, 0, 0).Format(time.DateOnly)
	project := domain.Project{ID: "compact-writer-project", Name: "Compact writer", TeamIDs: []string{f.data.Teams[0].ID}, StartDate: &start}
	started := domain.WorkflowState{ID: "progress-started", Type: "started"}
	completed := domain.WorkflowState{ID: "progress-completed", Type: "completed"}
	issue := domain.Issue{ID: "compact-writer-issue", Title: "Issue", Identifier: "PROG-1", Number: 1, Version: 1,
		Team: f.data.Teams[0], Project: &domain.ProjectSummary{ID: project.ID, Name: project.Name}, State: started,
		CreatedAt: today.AddDate(-3, 0, 0), UpdatedAt: today, Creator: f.data.Viewer}
	if err := f.MutateWorkspace(WithColdWork(ctx, "project progress fixture"), workspace, "issue.created", issue.ID, nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, project)
		data.States = append(data.States, started, completed)
		data.Issues = append(data.Issues, issue)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check := func() domain.ProjectProgressHistory {
		t.Helper()
		var raw []byte
		if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, project.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var row domain.Project
		if err := json.Unmarshal(raw, &row); err != nil || !row.ProgressHistoryCompact || len(row.ProgressHistory) > maxCompactProgressPoints || len(row.ScopeHistory) != 0 {
			t.Fatalf("writer did not store only compact progress: %v, %d samples, marker %t", err, len(row.ProgressHistory), row.ProgressHistoryCompact)
		}
		read, err := f.BeginProjectProgressRead(ctx, workspace, f.data.Viewer.ID, nil, project.ID, ProjectProgressWindow{Limit: ProjectProgressMaxPage, From: today.AddDate(-2, 0, 0)})
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		return read.History
	}
	before := check()
	if last := before.ProgressHistory[len(before.ProgressHistory)-1]; last.StartedIssueCount != 1 || last.CompletedIssueCount != 0 {
		t.Fatalf("full writer missed issue: %+v", last)
	}
	if _, err := f.UpdateIssueRecord(ctx, workspace, issue.ID, nil, IssueMutationScope{}, func(data *domain.Bootstrap, issue *domain.Issue) error {
		// The worker replays the same transition the issue handler records.
		// Without it every earlier sample would use today's completed state.
		previous := issue.State
		issue.State = completed
		data.Activities[issue.ID] = append(data.Activities[issue.ID], domain.ActivityEvent{
			ID: "compact-writer-completed", Type: "issue.updated", CreatedAt: today, Actor: issue.Creator,
			Metadata: domain.ActivityMetadata{"stateBeforeId": previous.ID, "stateBeforeType": previous.Type,
				"stateId": completed.ID, "stateType": completed.Type},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	publishProgressThroughIssueUpdate(t, f, project.ID)
	after := check()
	last := after.ProgressHistory[len(after.ProgressHistory)-1]
	if last.CompletedIssueCount != 1 || last.StartedIssueCount != 0 || !slices.Equal(after.ProgressHistory[:len(after.ProgressHistory)-1], before.ProgressHistory[:len(before.ProgressHistory)-1]) {
		t.Fatalf("incremental writer changed the weekly prefix or missed the new state: %+v", last)
	}
	newStart := today.AddDate(0, 0, -10)
	input := domain.ProjectMutationInput{StartDate: stringPtr(newStart.Format(time.DateOnly))}
	if err := f.UpdatePortfolioProject(scaleResourceOutputContext(t), workspace, project.ID, input, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			if data.Projects[i].ID == project.ID {
				data.Projects[i].StartDate = input.StartDate
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := check().ProgressHistory; len(got) != 3 || !got[0].Date.Equal(newStart) || got[len(got)-1] != last {
		t.Fatalf("start date edit did not rebuild compact grid: %d samples", len(got))
	}
}

func TestProjectProgressCompactionMaintenance(t *testing.T) {
	bootstrapProjectionReadSetup(t)
	s, config, data := inlineRebaseStore(t)
	ctx, workspace := t.Context(), data.Workspace.URLKey
	end := utcDay(time.Now())
	start := end.AddDate(-3, 0, 0).Format(time.DateOnly)
	project := domain.Project{ID: "compact-maintenance", Name: "Compact maintenance", StartDate: &start}
	refreshProjectProgress(&project, nil, nil, nil, nil, end)
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	journalScalePut(t, tx, workspace, "projects", project.ID, project)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var report ProjectProgressMaintenanceReport
	if err := s.CompactProjectProgress(ctx, func(got ProjectProgressMaintenanceReport) { report = got }); err != nil || report.Examined != 0 {
		t.Fatalf("disabled compaction: %+v %v", report, err)
	}
	s.db.projectProgressCompaction = true
	head, err := s.RecordJournalHead(ctx, data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CompactProjectProgress(ctx, func(got ProjectProgressMaintenanceReport) { report = got }); err != nil || report.Converted < 1 || report.Deferred != 0 {
		t.Fatalf("compaction: %+v %v", report, err)
	}
	if next, err := s.RecordJournalHead(ctx, data.Workspace.ID); err != nil || next == head {
		t.Fatalf("compaction did not advance journal: %q -> %q %v", head, next, err)
	}
	if err := s.CompactProjectProgress(ctx, func(got ProjectProgressMaintenanceReport) { report = got }); err != nil || report.Examined != 0 {
		t.Fatalf("resumed compaction: %+v %v", report, err)
	}
	// The offline commands use a separate connection and startup lock.
	for _, check := range []bool{true, false, true} {
		report, err = UnpackProjectProgress(ctx, config, check, nil)
		if err != nil || report.Deferred != 0 {
			t.Fatalf("unpack check=%v: %+v %v", check, report, err)
		}
		if !check && report.Converted == 0 {
			t.Fatal("unpack skipped the compact row")
		}
	}
	if report.Examined != 0 {
		t.Fatalf("compact rows remain: %+v", report)
	}
	read, err := s.BeginProjectProgressRead(ctx, workspace, data.Viewer.ID, nil, project.ID, ProjectProgressWindow{Limit: ProjectProgressMaxPage, From: end.AddDate(-2, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	want := project.ProgressHistory[len(project.ProgressHistory)-len(read.History.ProgressHistory):]
	if len(want) < 104 || !slices.Equal(read.History.ProgressHistory, want) {
		t.Fatal("rollback changed the recent weekly points")
	}
}

func TestProjectProgressInlineHistoryRebase(t *testing.T) {
	bootstrapProjectionReadSetup(t)
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	point := func(value float64) []domain.ProjectProgressHistoryPoint {
		return []domain.ProjectProgressHistoryPoint{{Date: utcDay(time.Now()), Value: value}}
	}
	mutate := func(fn func(*domain.Bootstrap)) {
		t.Helper()
		if err := f.MutateWorkspace(WithColdWork(ctx, "inline progress fixture"), workspace, "test.inline_progress", "", nil, func(data *domain.Bootstrap) error { fn(data); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	mutate(func(data *domain.Bootstrap) {
		data.Projects = []domain.Project{
			{ID: "duplicate", Name: "First", ProgressHistory: point(1)},
			{ID: "duplicate", Name: "Second", ProgressHistory: point(2)},
		}
	})
	if err := f.ReloadWorkspace(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	check := func(want float64) {
		t.Helper()
		read, err := f.BeginProjectProgressRead(ctx, workspace, f.data.Viewer.ID, nil, "duplicate", ProjectProgressWindow{Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if got := read.History.ProgressHistory; len(got) != 1 || got[0].Value != want {
			t.Fatalf("history went to the wrong occurrence: %v, want %g", got, want)
		}
	}
	check(1)
	mutate(func(data *domain.Bootstrap) { slices.Reverse(data.Projects) })
	check(2)
	mutate(func(data *domain.Bootstrap) { data.Projects = data.Projects[1:] })
	check(1)
	mutate(func(data *domain.Bootstrap) { data.Projects = nil })
	if _, err := f.BeginProjectProgressRead(ctx, workspace, f.data.Viewer.ID, nil, "duplicate", ProjectProgressWindow{Limit: 1}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("removed project still present: %v", err)
	}
}

func TestProjectProgressStoreAuthorization(t *testing.T) {
	bootstrapProjectionReadSetup(t)
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	public, private := f.data.Teams[0].ID, "progress-private"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.progress_access", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: private, Key: "PPH", Private: true})
		for id, teams := range map[string][]string{"public": {public}, "private": {private}, "shared": {public, private}} {
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: teams, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Date: utcDay(time.Now()), Value: 1}}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	invite := func(role string, teams ...string) string {
		t.Helper()
		ctx := t.Context()
		email := idgen.New("progress-") + "@example.test"
		user, verification, err := f.Register(ctx, "Progress reader", email, "fixture-progress-password")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.EraseAccount(context.Background(), user.ID) })
		if err := f.VerifyEmail(ctx, verification); err != nil {
			t.Fatal(err)
		}
		invitation, err := f.Invite(ctx, f.data.Workspace.ID, f.data.Viewer.ID, email, role, teams)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.AcceptInvitation(ctx, invitation.Token, user.ID); err != nil {
			t.Fatal(err)
		}
		return user.ID
	}
	owner, member, guest := f.data.Viewer.ID, invite("member", private), invite("guest", public)
	key := &domain.APIKey{ID: "history-reader", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{public}}
	for _, test := range []struct {
		principal, project string
		key                *domain.APIKey
		err                error
		count              int
	}{
		{owner, "public", nil, nil, 1}, {member, "private", nil, nil, 1}, {guest, "public", nil, nil, 1},
		{guest, "private", nil, sql.ErrNoRows, 0}, {member, "private", key, ErrAuthForbidden, 0}, {member, "shared", key, nil, 0},
	} {
		result, err := f.BeginProjectProgressRead(t.Context(), workspace, test.principal, test.key, test.project, ProjectProgressWindow{Limit: 1})
		if result != nil {
			result.Close()
		}
		if !errors.Is(err, test.err) || err == nil && len(result.History.ProgressHistory) != test.count {
			t.Fatalf("%s: history access (%v, %v), want (%d, %v)", test.project, result, err, test.count, test.err)
		}
	}
}
