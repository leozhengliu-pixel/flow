package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func drainLabelCascades(t *testing.T, repo *SQLiteStore) {
	t.Helper()
	for range 1000 {
		job, err := repo.ClaimPostCommitJob(t.Context(), time.Now().Add(time.Minute), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if job.ID == "" {
			return
		}
		if err := repo.RunIssueLabelCascadeBatch(t.Context(), job); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("label cascade did not drain")
}

func labelBurstFixture(t *testing.T, labels int) (scaleFixture, []domain.IssueLabel) {
	t.Helper()
	f := journalScaleDatabase(t)
	// Workers claim jobs of every workspace. Tests that ran before on this
	// database leave theirs behind.
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM post_commit_jobs"); err != nil {
		t.Fatal(err)
	}
	values := make([]domain.IssueLabel, labels)
	for i := range values {
		id := fmt.Sprintf("burst-label-%02d", i)
		values[i] = domain.IssueLabel{ID: id, Name: id, Scope: "Workspace", ResourceType: "issue"}
	}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "label burst fixture"), f.data.Workspace.URLKey, "label.created", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, values...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, values
}

func prepareLabelBurstView(t *testing.T, f scaleFixture) *SQLiteStore {
	t.Helper()
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	return coldIncrementalReloadedView(t, f, f.data.Workspace.URLKey)
}

func labelBurstIssue(f scaleFixture, i int) domain.Issue {
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	due := "2026-12-01"
	return domain.Issue{
		ID: fmt.Sprintf("burst-issue-%04d", i), Number: i + 1, Identifier: fmt.Sprintf("BURST-%d", i+1),
		Team: f.data.Teams[0], State: domain.WorkflowState{Type: "backlog"}, Creator: f.data.Viewer,
		Title: "Issue with labels", Description: "Original description", DueDate: &due, Version: 1, CreatedAt: at, UpdatedAt: at,
	}
}

func TestLabelDeletionBatchesReferencedIssues(t *testing.T) {
	f, labels := labelBurstFixture(t, 2)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	const count = 2*issueLabelCascadeBatchSize + 1
	issueAt := func(i int) domain.Issue {
		issue := labelBurstIssue(f, i)
		if i%2 == 0 {
			issue.Labels = labels
		}
		issue.SuggestedLabelIDs = []string{labels[0].ID}
		if i == 2 {
			// Exercise the cascade on a large list projection.
			issue.Team.Name = strings.Repeat("team name ", 1800)
		}
		return issue
	}
	for start := 0; start < count; start += 500 {
		var issues []domain.Issue
		for i := start; i < min(count, start+500); i++ {
			issues = append(issues, issueAt(i))
		}
		if err := f.ImportIssues(ctx, workspace, issues); err != nil {
			t.Fatal(err)
		}
		if start == 0 {
			// The cascade must merge into an existing field checkpoint.
			edited := issues[0]
			edited.Version++
			edited.Title = "Edited before deletion"
			if err := f.ImportIssues(ctx, workspace, []domain.Issue{edited}); err != nil {
				t.Fatal(err)
			}
		}
	}
	view := prepareLabelBurstView(t, f)
	// Install a legacy row after preparation so startup cannot repair it.
	if _, err := f.db.ExecContext(ctx, `UPDATE issue_records SET list_data=NULL WHERE workspace_key=? AND id=?`, workspace, issueAt(3).ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=?`, workspace, issueFieldHistoryKind, issueAt(1).ID); err != nil {
		t.Fatal(err)
	}
	journalKey := RecordKey{Kind: "issues", ID: labelBurstIssue(f, 0).ID}
	before, deleted, err := view.RecordVersion(ctx, workspace, journalKey)
	if err != nil || before == "" || deleted {
		t.Fatalf("issue journal before cascade: version=%q deleted=%t (%v)", before, deleted, err)
	}
	var issueStatements []string
	request := WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "issue_records ") || strings.Contains(query, "issue_label_records ") || strings.Contains(query, "issue_attribute_records ") {
			issueStatements = append(issueStatements, query)
		}
	})
	head, err := view.RecordJournalHead(ctx, f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = view.MutateLabelDeletion(request, workspace, "label.deleted", labels[0].ID, false, removeTestLabel(labels[0].ID))
	if err != nil {
		t.Fatal(err)
	}
	if len(issueStatements) != 0 {
		t.Fatalf("delete request accessed issue rows: %v", issueStatements)
	}
	checkLabelBurstRefs(t, f, labels[0].ID, (count+1)/2, count, 1)
	committed, err := view.ReadCommittedChanges(ctx, f.data.Workspace.ID, head, 20, 1<<20)
	if err != nil || len(committed.Transactions) != 1 || !slices.Contains(committed.Transactions[0].Invalidations, "issues") {
		t.Fatalf("delete journal must invalidate issue projections immediately: %+v (%v)", committed, err)
	}
	if got, deleted, err := view.RecordVersion(ctx, workspace, journalKey); err != nil || deleted || got != before {
		t.Fatalf("request changed issue journal version: before=%q got=%q (%v)", before, got, err)
	}
	assertLabelHiddenBeforeDrain(t, view, f, labels[0], labels[1], count)
	drainLabelCascades(t, view)
	committed, err = view.ReadCommittedChanges(ctx, f.data.Workspace.ID, committed.Next, 20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	// Part 2's synchronous cascade emitted an issue upsert at the new
	// record version for every touched issue. Only the transaction boundaries
	// and time-dependent version hashes differ in this golden comparison.
	deltas := map[string][]RecordDelta{}
	for _, change := range committed.Transactions {
		for _, delta := range change.Records {
			if delta.Key.Kind == "issues" {
				deltas[delta.Key.ID] = append(deltas[delta.Key.ID], delta)
			}
		}
	}
	if len(deltas) != count {
		t.Fatalf("got upserts for %d issues, want %d", len(deltas), count)
	}
	for i := range count {
		key := RecordKey{Kind: "issues", ID: issueAt(i).ID}
		version, deleted, err := view.RecordVersion(ctx, workspace, key)
		want := []RecordDelta{{Key: key, Version: version}}
		if err != nil || deleted || version == "" || !slices.Equal(deltas[key.ID], want) {
			t.Fatalf("journal upserts for %s: got %v, want %v (%v)", key.ID, deltas[key.ID], want, err)
		}
	}
	checkLabelBurstRefs(t, f, labels[0].ID, 0, 0, 1)
	checkLabelBurstRefs(t, f, labels[1].ID, (count+1)/2, 0, 0)
	after, deleted, err := view.RecordVersion(ctx, workspace, journalKey)
	if err != nil || after == "" || after == before || deleted {
		t.Fatalf("issue journal after cascade: version=%q deleted=%t (%v)", after, deleted, err)
	}
	for i := range 3 {
		issue := issueAt(i)
		if i == 0 {
			issue.Version++
			issue.Title = "Edited before deletion"
		}
		got, err := view.IssueRecord(ctx, workspace, issue.ID)
		if err != nil || got.Version != issue.Version+1 || got.Title != issue.Title || got.Description != issue.Description || len(got.SuggestedLabelIDs) != 0 {
			t.Fatalf("cascaded issue %s: version=%d title=%q description=%q suggestions=%v (%v)", issue.ID, got.Version, got.Title, got.Description, got.SuggestedLabelIDs, err)
		}
		var raw []byte
		if err := f.db.QueryRowContext(ctx, `SELECT list_data FROM issue_records WHERE workspace_key=? AND id=?`, workspace, issue.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var list domain.Issue
		if err := json.Unmarshal(raw, &list); err != nil || list.Version != got.Version || !list.UpdatedAt.Equal(got.UpdatedAt) || !slices.EqualFunc(list.Labels, got.Labels, func(a, b domain.IssueLabel) bool { return a.ID == b.ID }) || len(list.SuggestedLabelIDs) != 0 {
			t.Fatalf("list/detail mismatch for %s: %v", issue.ID, err)
		}
		if list.Team.Name != issue.Team.Name {
			t.Fatalf("cascade changed the stored team for %s", issue.ID)
		}
		var first, due, pending string
		if err := f.db.QueryRowContext(ctx, `SELECT
			COALESCE(MAX(CASE WHEN field='firstLabel' THEN value END),''),
			MAX(CASE WHEN field='dueDate' THEN value END),MAX(CASE WHEN field=? THEN value END)
			FROM issue_attribute_records WHERE workspace_key=? AND issue_id=?`, triageRecoveryField(issue.Team.ID, true), workspace, issue.ID).Scan(&first, &due, &pending); err != nil {
			t.Fatal(err)
		}
		if (i%2 == 0 && first != labels[1].ID) || (i%2 != 0 && first != "") || due != *issue.DueDate || pending != got.UpdatedAt.Format(issueRecordTimestamp) {
			t.Fatalf("stale attributes for %s: first %q, due %q, pending %q", issue.ID, first, due, pending)
		}
		if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=?`, workspace, issueFieldHistoryKind, issue.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var history issueFieldHistory
		// Golden checkpoints from the synchronous cascade: hint-only rows
		// advance Version without recording a user-editable field change.
		want := issueFieldHistory{Version: got.Version, BaseVersion: 1, Fields: map[string]int64{}}
		if i%2 == 0 {
			want.Fields = map[string]int64{"labelIds": got.Version, "description": 1, "dueDate": 1, "teamId": 1, "title": issue.Version}
		}
		if err := json.Unmarshal(raw, &history); err != nil || history.Version != want.Version || history.BaseVersion != want.BaseVersion || !maps.Equal(history.Fields, want.Fields) {
			t.Fatalf("field history for %s: got %+v, want %+v (%v)", issue.ID, history, want, err)
		}
	}
	legacy, err := view.IssueRecord(ctx, workspace, issueAt(3).ID)
	if err != nil || legacy.Version != 2 || len(legacy.SuggestedLabelIDs) != 0 {
		t.Fatalf("cascade without a stored list projection: version=%d suggestions=%v (%v)", legacy.Version, legacy.SuggestedLabelIDs, err)
	}
	updated, err := view.IssueRecord(ctx, workspace, issueAt(0).ID)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(ctx, view.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, check := range []struct {
		input domain.IssueUpdateInput
		want  error
	}{
		{domain.IssueUpdateInput{LabelIDs: new([]string{labels[0].ID})}, ErrIssueVersion},
		{domain.IssueUpdateInput{Title: new("Older title")}, ErrIssueVersion},
		{domain.IssueUpdateInput{Priority: new(2)}, nil},
	} {
		if err := checkIssueFieldVersion(ctx, tx, workspace, updated, 1, check.input); !errors.Is(err, check.want) {
			t.Fatalf("field CAS after cascade with %+v: got %v, want %v", check.input, err, check.want)
		}
	}
}

func checkLabelBurstRefs(t *testing.T, f scaleFixture, label string, applied, suggested, events int) {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	for _, check := range []struct {
		query string
		args  []any
		want  int
	}{
		{`SELECT COUNT(*) FROM issue_label_records WHERE workspace_key=? AND label_id=?`, []any{workspace, label}, applied},
		{`SELECT COUNT(*) FROM issue_attribute_records WHERE workspace_key=? AND field=?`, []any{workspace, indexKey("suggestedLabel:" + label)}, suggested},
		{`SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='label.deleted' AND aggregate_id=?`, []any{f.data.Workspace.ID, label}, events},
	} {
		var got int
		if err := f.db.QueryRowContext(t.Context(), check.query, check.args...).Scan(&got); err != nil || got != check.want {
			t.Fatalf("%s: %s returned %d, want %d (%v)", label, check.query, got, check.want, err)
		}
	}
}

func TestLabelDeletionCascadeResumesAfterRestart(t *testing.T) {
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	path := filepath.Join(t.TempDir(), "labels.db")
	repo, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	data := repo.Bootstrap()
	ctx, workspace := t.Context(), data.Workspace.URLKey
	label := addDeletionLabel(t, repo, "issue")
	const count = issueLabelCascadeBatchSize + 1
	issues := make([]domain.Issue, count)
	for i := range issues {
		issues[i] = labelBurstIssue(scaleFixture{data: data}, i)
		issues[i].Labels = []domain.IssueLabel{label}
	}
	if err := repo.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	deletedAt := time.Now().UTC()
	deleteCtx, plan := WithPostCommitPlan(ctx, "label.deleted")
	plan.Add(PostCommitJob{Kind: PostCommitPrune, Subject: "label", IDs: []string{label.ID}, Before: deletedAt})
	if err := repo.MutateLabelDeletion(deleteCtx, workspace, "label.deleted", label.ID, false, removeTestLabel(label.ID)); err != nil {
		t.Fatal(err)
	}
	claimAt := time.Now().Add(time.Minute)
	first, err := repo.ClaimPostCommitJob(ctx, claimAt, time.Second)
	if err != nil || first.Kind != PostCommitCascadeIssueLabels {
		t.Fatalf("first claim: %+v (%v)", first, err)
	}
	if err := repo.RunIssueLabelCascadeBatch(ctx, first); err != nil {
		t.Fatal(err)
	}
	checkLabelBurstRefs(t, scaleFixture{repo, data}, label.ID, 1, 0, 1)
	claimAt = claimAt.Add(time.Second)
	interrupted, err := repo.ClaimPostCommitJob(ctx, claimAt, time.Second)
	if err != nil || interrupted.ID != first.ID || interrupted.Token == first.Token {
		t.Fatalf("next claim: %+v (%v)", interrupted, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	repo.db.commitHooks.Store(&commitHooks{beforeCommit: func(*sqlTx) { cancel() }})
	err = repo.RunIssueLabelCascadeBatch(cancelled, interrupted)
	repo.db.commitHooks.Store(nil)
	cancel()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted batch: %v", err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	checkLabelBurstRefs(t, scaleFixture{reopened, data}, label.ID, 1, 0, 1)
	if job, err := reopened.ClaimPostCommitJob(ctx, claimAt, time.Second); err != nil || job.ID != "" {
		t.Fatalf("claimed an unexpired lease: %+v (%v)", job, err)
	}
	resumed, err := reopened.ClaimPostCommitJob(ctx, claimAt.Add(2*time.Second), time.Second)
	if err != nil || resumed.ID != first.ID || resumed.Token == interrupted.Token {
		t.Fatalf("recovered claim: %+v (%v)", resumed, err)
	}
	if err := reopened.RunIssueLabelCascadeBatch(ctx, interrupted); !errors.Is(err, ErrPostCommitLeaseLost) {
		t.Fatalf("stale worker could apply a batch: %v", err)
	}
	if err := reopened.RunIssueLabelCascadeBatch(ctx, resumed); err != nil {
		t.Fatal(err)
	}
	if err := reopened.RunIssueLabelCascadeBatch(ctx, resumed); !errors.Is(err, ErrPostCommitLeaseLost) {
		t.Fatalf("completed batch could run twice: %v", err)
	}
	checkLabelBurstRefs(t, scaleFixture{reopened, data}, label.ID, 0, 0, 1)
	prune, err := reopened.ClaimPostCommitJob(ctx, time.Now().Add(time.Minute), time.Minute)
	if err != nil || prune.Kind != PostCommitPrune || prune.ID != first.ID || prune.Subject != "label" || !prune.Before.Equal(deletedAt) {
		t.Fatalf("prune after cascade: %+v (%v)", prune, err)
	}
	for _, before := range issues {
		after, err := reopened.IssueRecord(ctx, workspace, before.ID)
		if err != nil || after.Version != before.Version+1 || len(after.Labels) != 0 {
			t.Fatalf("issue %s after restart: version=%d labels=%v (%v)", before.ID, after.Version, after.Labels, err)
		}
	}
}

func assertLabelHiddenBeforeDrain(t *testing.T, view *SQLiteStore, f scaleFixture, deleted, keep domain.IssueLabel, count int) {
	t.Helper()
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	assertLive := func(issue domain.Issue) {
		t.Helper()
		if slices.ContainsFunc(issue.Labels, func(label domain.IssueLabel) bool { return label.ID == deleted.ID }) || slices.Contains(issue.SuggestedLabelIDs, deleted.ID) {
			t.Fatalf("delete is visible on issue %s: %v, %v", issue.ID, issue.Labels, issue.SuggestedLabelIDs)
		}
	}
	id := labelBurstIssue(f, 0).ID
	point, err := view.IssueRecord(ctx, workspace, id)
	if err != nil || point.Version != 2 || len(point.Labels) != 1 || point.Labels[0].ID != keep.ID {
		t.Fatalf("point projection before drain: version=%d labels=%v (%v)", point.Version, point.Labels, err)
	}
	assertLive(point)
	want := map[string]int{"label": (count + 1) / 2, "labels": (count + 1) / 2}
	for group, total := range want {
		query := IssueRecordQuery{Workspace: workspace, GroupBy: group}
		groups, err := view.QueryIssueGroups(ctx, query)
		if err != nil || len(groups) != 2 {
			t.Fatalf("%s groups before drain: %v (%v)", group, groups, err)
		}
		for _, group := range groups {
			if group.Value == deleted.ID || group.Value == keep.ID && int(group.Count) != total {
				t.Fatalf("stale group: %+v", group)
			}
		}
		query.GroupValue = &keep.ID
		page, err := view.QueryIssueRecords(ctx, query)
		if err != nil || len(page.Items) == 0 {
			t.Fatalf("%s surviving group items: %d (%v)", group, len(page.Items), err)
		}
		for _, issue := range page.Items {
			assertLive(issue)
		}
	}
	for _, field := range []string{"labels", "firstLabel", "suggestedLabel:" + deleted.ID, "suggested:label"} {
		value := deleted.ID
		if strings.HasPrefix(field, "suggested") {
			value = "true"
		}
		page, err := view.QueryIssueRecords(ctx, IssueRecordQuery{Workspace: workspace, Filter: IssueFilter{Field: field, Values: []string{value}}})
		if err != nil || len(page.Items) != 0 {
			t.Fatalf("%s filter still matched %d issues (%v)", field, len(page.Items), err)
		}
	}
	readCtx, closeRead, err := f.BeginWorkspaceRead(WithColdWork(ctx, "label burst outline fixture"), workspace)
	if err != nil {
		t.Fatal(err)
	}
	var outlined int
	err = view.walkBoundedBootstrapIssueOutlines(readCtx, workspace, func(issue domain.Issue) error {
		assertLive(issue)
		outlined++
		return nil
	})
	closeRead()
	if err != nil || outlined != count {
		t.Fatalf("bootstrap outline: got %d issues (%v)", outlined, err)
	}
	query := IssueRecordQuery{Workspace: workspace, Limit: 10}
	var streamed int
	err = view.WalkIssueRecords(ctx, query, func(issue domain.Issue) error {
		assertLive(issue)
		streamed++
		return nil
	})
	if err != nil || streamed != count {
		t.Fatalf("standalone issue stream: got %d issues (%v)", streamed, err)
	}
	var found int
	for _, labels := range [][]string{nil, {deleted.ID}, {keep.ID}} {
		found = 0
		text := ""
		if len(labels) == 0 {
			text = "Original description"
		}
		if err := view.SearchIssueCandidates(ctx, query, text, labels, 10, func(issue domain.Issue) error {
			assertLive(issue)
			found++
			return nil
		}); err != nil || (found == 0) != slices.Contains(labels, deleted.ID) {
			t.Fatalf("search with labels %v returned %d issues (%v)", labels, found, err)
		}
	}
	version, err := view.RealtimeSourceVersion(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	source, err := view.ReadRealtimeIssueSource(ctx, workspace, []string{id}, version)
	if err != nil {
		t.Fatal(err)
	}
	issues := source.project(IssueRecordQuery{Workspace: workspace}, []string{id})
	if len(issues) != 1 {
		t.Fatalf("realtime projection: got %d issues", len(issues))
	}
	assertLive(issues[0])
}

func TestLabelDeletionCountCacheScopeAndRevision(t *testing.T) {
	f, labels := labelBurstFixture(t, 3)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	public := labelBurstIssue(f, 0)
	shared := labelBurstIssue(f, 1)
	shared.Team.ID = "count-scope-private"
	shared.Permissions = []domain.IssuePermission{{SubjectType: "user", SubjectID: "count-scope-viewer", Role: "viewer"}}
	public.Labels, shared.Labels = []domain.IssueLabel{labels[2], labels[0], labels[1]}, labels[:1]
	if err := f.ImportIssues(ctx, workspace, []domain.Issue{public, shared}); err != nil {
		t.Fatal(err)
	}
	// Rows written before field checkpoints must still get a baseline on
	// cascade alongside rows that already have a checkpoint.
	if _, err := f.db.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, issueFieldHistoryKind, shared.ID, shared.ID); err != nil {
		t.Fatal(err)
	}
	peer := prepareLabelBurstView(t, f)
	if _, err := f.db.ExecContext(ctx, `UPDATE workspace_content_records SET record_version=0 WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, issueFieldHistoryKind, public.ID, public.ID); err != nil {
		t.Fatal(err)
	}
	reader := coldIncrementalReloadedView(t, f, workspace)
	label := labels[0].ID
	countQueries := 0
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "COUNT(*) FROM") && strings.Contains(query, "issue_label_records l") {
			countQueries++
		}
	})
	check := func(access IssueRecordAccess, selected []string, want int) {
		t.Helper()
		access.WorkspaceID = f.data.Workspace.ID
		counts, err := reader.VisibleLabelIssueCounts(ctx, workspace, &access, selected)
		if err != nil || counts[label] != want {
			t.Fatalf("counts for %+v with selected teams %v: got %d, want %d (%v)", access, selected, counts[label], want, err)
		}
	}
	admin := IssueRecordAccess{Admin: true, UserID: f.data.Viewer.ID}
	check(admin, nil, 2)
	check(IssueRecordAccess{Admin: true, UserID: "another-admin"}, nil, 2)
	if countQueries != 1 {
		t.Fatalf("two unrestricted reads at the same revision ran %d count queries", countQueries)
	}
	check(admin, []string{public.Team.ID}, 1)
	check(admin, []string{}, 0)
	check(IssueRecordAccess{Admin: true, ArchivedTeamIDs: []string{shared.Team.ID}}, nil, 1)
	check(IssueRecordAccess{UserID: "count-scope-viewer"}, nil, 1)
	check(IssueRecordAccess{UserID: "count-scope-outsider"}, nil, 0)
	if err := peer.MutateLabelDeletion(ctx, workspace, "label.deleted", label, false, removeTestLabel(label)); err != nil {
		t.Fatal(err)
	}
	beforeDeleteCounts := countQueries
	check(admin, nil, 0)
	check(IssueRecordAccess{UserID: "count-scope-viewer"}, nil, 0)
	if countQueries != beforeDeleteCounts {
		t.Fatalf("tombstone discarded physical counts: queries=%d, want %d", countQueries, beforeDeleteCounts)
	}
	drainLabelCascades(t, peer)
	for _, check := range []struct {
		before domain.Issue
		labels []domain.IssueLabel
	}{{public, []domain.IssueLabel{labels[2], labels[1]}}, {shared, []domain.IssueLabel{}}} {
		id := check.before.ID
		var detailRaw, listRaw []byte
		if err := f.db.QueryRowContext(ctx, `SELECT data,list_data FROM issue_records WHERE workspace_key=? AND id=?`, workspace, id).Scan(&detailRaw, &listRaw); err != nil {
			t.Fatal(err)
		}
		var detail, list domain.Issue
		for i, raw := range [][]byte{detailRaw, listRaw} {
			issue := []*domain.Issue{&detail, &list}[i]
			if err := json.Unmarshal(raw, issue); err != nil || issue.Version != 2 || issue.Labels == nil || !slices.EqualFunc(issue.Labels, check.labels, func(a, b domain.IssueLabel) bool {
				return a.ID == b.ID && a.Name == b.Name
			}) {
				t.Fatalf("applied-only cascade on %s projection %d: version=%d labels=%+v (%v)", id, i, issue.Version, issue.Labels, err)
			}
		}
		if detail.Description != check.before.Description || !detail.UpdatedAt.Equal(list.UpdatedAt) {
			t.Fatalf("applied-only cascade changed %s body or diverged from the list projection", id)
		}
		var raw []byte
		var recordVersion int
		if err := f.db.QueryRowContext(ctx, `SELECT data,record_version FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`, workspace, issueFieldHistoryKind, id, id).Scan(&raw, &recordVersion); err != nil {
			t.Fatal(err)
		}
		var history issueFieldHistory
		if err := json.Unmarshal(raw, &history); err != nil || recordVersion != 1 || history.ID != id || history.Version != 2 || history.BaseVersion != 1 || history.Fields["labelIds"] != 2 {
			t.Fatalf("applied-only history for %s: record version %d, %+v (%v)", id, recordVersion, history, err)
		}
		if id == public.ID && (history.Fields["title"] != 1 || !history.CreatedAt.Equal(detail.UpdatedAt)) {
			t.Fatalf("applied-only cascade lost the existing checkpoint for %s: %+v", id, history)
		}
	}
	check(admin, nil, 0)
	check(IssueRecordAccess{UserID: "count-scope-viewer"}, nil, 0)
	if countQueries != beforeDeleteCounts {
		t.Fatalf("label cleanup discarded the live counts: queries=%d, want %d", countQueries, beforeDeleteCounts)
	}
}

func TestLabelDeletionBurstAndCancelledCommit(t *testing.T) {
	const deletes, referenced = 45, 23
	f, labels := labelBurstFixture(t, deletes+1)
	if f.dialect == "mysql" {
		f.db.SetMaxOpenConns(20)
	}
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	keep := labels[deletes]
	if err := f.MutateWorkspace(WithColdWork(ctx, "label directory fixture"), workspace, "directory.seed", "", nil, func(data *domain.Bootstrap) error {
		name := strings.Repeat("project name ", 360)
		for i := range 128 {
			project := domain.Project{ID: fmt.Sprintf("burst-project-%03d", i), Name: name}
			if i == 0 {
				project.LabelIDs = []string{keep.ID}
			}
			data.Projects = append(data.Projects, project)
		}
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "burst-initiative", ProjectIDs: []string{"burst-project-001"}, LabelIDs: []string{keep.ID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i := range referenced {
		issue := labelBurstIssue(f, i)
		issue.Labels = []domain.IssueLabel{labels[i], labels[(i+1)%referenced], keep}
		issue.SuggestedLabelIDs = []string{labels[i].ID, keep.ID}
		if err := f.ImportIssues(ctx, workspace, []domain.Issue{issue}); err != nil {
			t.Fatal(err)
		}
	}
	view := prepareLabelBurstView(t, f)
	reader := coldIncrementalReloadedView(t, f, workspace)
	// Keep the reader's installed generation stale even if it opens its
	// first snapshot before any of the concurrent deletes have committed.
	if err := f.MutateWorkspace(WithColdWork(ctx, "label directory fixture"), workspace, "label.updated", keep.ID, nil, func(data *domain.Bootstrap) error {
		for i := range data.Labels {
			if data.Labels[i].ID == keep.ID {
				data.Labels[i].Name = "Surviving label"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Two concurrent readers have room for a parser each. Neither can
	// retain a reservation for every catalog header in the SQL snapshot.
	t.Cleanup(reader.SetMetadataWorkLimitForTesting(6 << 20))
	var mu sync.Mutex
	published := map[string]int{}
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		mu.Lock()
		defer mu.Unlock()
		published[event.AggregateID]++
	})
	issueID := labelBurstIssue(f, 0).ID
	const historyQuery = `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`
	var historyBefore, historyAfter []byte
	if err := f.db.QueryRowContext(ctx, historyQuery, workspace, issueFieldHistoryKind, issueID, issueID).Scan(&historyBefore); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	f.db.commitHooks.Store(&commitHooks{beforeCommit: func(*sqlTx) { cancel() }})
	err := view.MutateLabelDeletion(cancelled, workspace, "label.deleted", labels[0].ID, false, removeTestLabel(labels[0].ID))
	f.db.commitHooks.Store(nil)
	cancel()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled delete: %v", err)
	}
	checkLabelBurstRefs(t, f, labels[0].ID, 2, 1, 0)
	if job, err := view.ClaimPostCommitJob(ctx, time.Now().Add(time.Minute), time.Minute); err != nil || job.ID != "" {
		t.Fatalf("cancelled delete enqueued a job: %+v (%v)", job, err)
	}
	if len(published) != 0 {
		t.Fatalf("cancelled delete published %v", published)
	}
	if err := f.db.QueryRowContext(ctx, historyQuery, workspace, issueFieldHistoryKind, issueID, issueID).Scan(&historyAfter); err != nil || !slices.Equal(historyBefore, historyAfter) {
		t.Fatalf("cancelled delete changed field history: %v", err)
	}
	issue, err := view.IssueRecord(ctx, workspace, issueID)
	if err != nil || issue.Version != 1 || len(issue.Labels) != 3 || !slices.Equal(issue.SuggestedLabelIDs, []string{labels[0].ID, keep.ID}) {
		t.Fatalf("cancelled delete changed the issue projection: version=%d labels=%v suggestions=%v (%v)", issue.Version, issue.Labels, issue.SuggestedLabelIDs, err)
	}
	readLabels := func(page bool) (err error) {
		begin := reader.BeginLegacyLabelDirectoryRead
		if page {
			begin = reader.BeginIssueLabelDirectoryRead
		}
		headers, contributionChecks := 0, 0
		observed := WithSQLStatementObserver(ctx, func(query string) {
			if strings.HasPrefix(query, "SELECT summary FROM metadata_catalog WHERE") {
				headers++
			}
			if strings.HasPrefix(query, "SELECT EXISTS(SELECT 1 FROM metadata_catalog_relations") {
				contributionChecks++
			}
		})
		read, err := begin(observed, workspace, f.data.Viewer.ID, nil, nil)
		if err != nil {
			return err
		}
		defer read.Close()
		if headers != 2 || contributionChecks != 1 {
			return fmt.Errorf("stale label directory ran %d catalog header scans and %d contribution checks, want 2 and 1", headers, contributionChecks)
		}
		var tokens []ResourceDirectoryToken
		if err := read.Visit(ctx, func(row *ResourceDirectoryValue) error {
			if row.Label.ID == keep.ID {
				tokens = append(tokens, row.Token)
			}
			return nil
		}); err != nil {
			return err
		}
		if len(tokens) != 1 {
			return fmt.Errorf("surviving label appeared %d times", len(tokens))
		}
		if err := read.CountLabelPage(ctx, tokens, true); err != nil {
			return err
		}
		label, err := read.Load(ctx, tokens[0])
		if err != nil {
			return err
		}
		defer label.Close()
		if label.Label.IssueCount != 2 {
			return fmt.Errorf("surviving label has %d portfolio references, want 2", label.Label.IssueCount)
		}
		return read.Validate(ctx)
	}
	start := make(chan struct{})
	results := make(chan error, deletes+2)
	for _, label := range labels[:deletes] {
		go func() {
			<-start
			results <- view.MutateLabelDeletion(ctx, workspace, "label.deleted", label.ID, false, removeTestLabel(label.ID))
		}()
	}
	for _, page := range []bool{false, true} {
		go func() {
			<-start
			for range 3 {
				if err := readLabels(page); err != nil {
					results <- fmt.Errorf("label read (paged=%t): %w", page, err)
					return
				}
			}
			results <- nil
		}()
	}
	close(start)
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	drainLabelCascades(t, view)
	for _, label := range labels[:deletes] {
		checkLabelBurstRefs(t, f, label.ID, 0, 0, 1)
		if published[label.ID] != 1 {
			t.Errorf("label %s published %d events", label.ID, published[label.ID])
		}
	}
	checkLabelBurstRefs(t, f, keep.ID, referenced, referenced, 0)
	for i := range referenced {
		issue, err := view.IssueRecord(ctx, workspace, labelBurstIssue(f, i).ID)
		if err != nil || issue.Version != 3 || len(issue.Labels) != 1 || issue.Labels[0].ID != keep.ID || !slices.Equal(issue.SuggestedLabelIDs, []string{keep.ID}) {
			t.Fatalf("issue %d after overlapping deletes: version=%d labels=%v suggestions=%v (%v)", i, issue.Version, issue.Labels, issue.SuggestedLabelIDs, err)
		}
	}
}

func TestLabelDeletionFencesStaleIssueAssignments(t *testing.T) {
	f, labels := labelBurstFixture(t, 1)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	label := labels[0]
	assigned, unassigned := labelBurstIssue(f, 0), labelBurstIssue(f, 1)
	assigned.Labels = []domain.IssueLabel{label}
	if err := f.ImportIssues(ctx, workspace, []domain.Issue{assigned, unassigned}); err != nil {
		t.Fatal(err)
	}
	view := prepareLabelBurstView(t, f)
	if err := view.MutateLabelDeletion(ctx, workspace, "label.deleted", label.ID, false, removeTestLabel(label.ID)); err != nil {
		t.Fatal(err)
	}
	update := func(id string, apply func(*domain.Issue)) (domain.Issue, error) {
		return view.UpdateIssueRecord(ctx, workspace, id, nil, IssueMutationScope{}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
			apply(issue)
			return nil
		})
	}
	if _, err := update(unassigned.ID, func(issue *domain.Issue) { issue.Labels = []domain.IssueLabel{label} }); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("stale label assignment committed: %v", err)
	}
	got, err := update(assigned.ID, func(issue *domain.Issue) { issue.Title = "Still editable" })
	if err != nil || got.Title != "Still editable" || len(got.Labels) != 0 || got.Version != assigned.Version+1 {
		t.Fatalf("unrelated edit with the cascade pending: %+v (%v)", got, err)
	}
	checkLabelBurstRefs(t, f, label.ID, 1, 0, 1)
	drainLabelCascades(t, view)
	checkLabelBurstRefs(t, f, label.ID, 0, 0, 1)
	got, err = view.IssueRecord(ctx, workspace, assigned.ID)
	if err != nil || got.Title != "Still editable" || len(got.Labels) != 0 || got.Version != assigned.Version+2 {
		t.Fatalf("cascade lost the edit: %+v (%v)", got, err)
	}
}

func TestIssueLabelProjection(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	label := domain.IssueLabel{ID: "label-projection", Name: "Current name", Scope: "workspace", ResourceType: "issue"}
	issue := labelBurstIssue(f, 0)
	issue.Labels = []domain.IssueLabel{{ID: label.ID}}
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "fixture.seeded", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, label)
		data.Issues = append(data.Issues, issue)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refs, err := f.readIssueReferences(ctx, ws, []string{label.ID})
	if err != nil || refs.labels[label.ID].IssueCount != 1 {
		t.Fatalf("directory label = %+v, error = %v", refs.labels[label.ID], err)
	}
	query := IssueRecordQuery{Workspace: ws, Access: &IssueRecordAccess{UserID: f.data.Viewer.ID, WorkspaceID: f.data.Workspace.ID, VisibleTeamIDs: []string{issue.Team.ID}}}
	check := func(path string, got domain.Issue, err error) {
		t.Helper()
		if err != nil || got.ID != issue.ID || len(got.Labels) != 1 || got.Labels[0].Name != label.Name || got.Labels[0].IssueCount != 0 {
			t.Errorf("%s issue labels = %+v, error = %v", path, got.Labels, err)
		}
	}
	detail, err := f.AuthorizedIssueRecord(ctx, query, issue.ID)
	check("detail", detail, err)
	record, err := f.IssueRecord(ctx, ws, issue.ID)
	check("record", record, err)
	pageQuery := query
	pageQuery.Summary = true
	pageQuery.Filter = IssueFilter{Field: "id", Values: []string{issue.ID}}
	page, err := f.QueryIssueRecords(ctx, pageQuery)
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("list items = %d, error = %v", len(page.Items), err)
	}
	check("list", page.Items[0], nil)
	counts, err := f.VisibleLabelIssueCounts(ctx, ws, query.Access, nil)
	if err != nil || counts[label.ID] != 1 {
		t.Fatalf("visible label count = %d, error = %v", counts[label.ID], err)
	}
	version, err := f.RealtimeSourceVersion(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{issue.ID}
	source, err := f.ReadRealtimeIssueSource(ctx, ws, ids, version)
	if err != nil {
		t.Fatal(err)
	}
	items, err := source.Project(query, ids)
	if err != nil || len(items) != 1 {
		t.Fatalf("event items = %d, error = %v", len(items), err)
	}
	var entity domain.Issue
	if err := json.Unmarshal(items[0], &entity); err != nil {
		t.Fatal(err)
	}
	check("event", entity, nil)
	if strings.Contains(string(items[0]), `"issueCount"`) {
		t.Error("unexpected issueCount in event")
	}
}
