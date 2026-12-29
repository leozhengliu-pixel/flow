package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestLiveIssueReadsDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	parent, child, other := labelBurstIssue(f, 0), labelBurstIssue(f, 1), labelBurstIssue(f, 2)
	parent.Permissions = []domain.IssuePermission{{SubjectType: "user", SubjectID: "guest", Role: "viewer"}}
	child.ParentID = &parent.ID
	child.SuggestedRelatedIDs = []string{other.ID}
	child.Assignee = &f.data.Viewer
	child.Labels = []domain.IssueLabel{{ID: "removed"}}
	child.SuggestedLabelIDs = []string{"removed"}
	child.Project = &domain.ProjectSummary{ID: "live-project", Name: "old"}
	other.Team = domain.Team{ID: "second"}
	other.Creator.Name = "old"
	large, agent := labelBurstIssue(f, 3), labelBurstIssue(f, 4)
	large.Description = strings.Repeat("x", 600<<10)
	agent.AgentSessionID = "session"
	// Each half fits the reference budget. Together the descriptions alone
	// cost more than 1 MiB after the reference decoder's threefold charge.
	left, right := labelBurstIssue(f, 5), labelBurstIssue(f, 6)
	var labels []domain.IssueLabel
	for i := range 26 {
		id := fmt.Sprintf("live-label-%02d", i)
		item := domain.IssueLabel{ID: id, Name: id, Scope: "Workspace", ResourceType: "issue"}
		if i%2 == 0 {
			left.Labels = append(left.Labels, item)
		} else {
			right.Labels = append(right.Labels, item)
		}
		item.Description = strings.Repeat("d", 14<<10)
		labels = append(labels, item)
	}
	if err := f.MutateWorkspace(WithColdWork(ctx, "live issue fixture"), ws, "test.live_issue_references", "", nil, func(d *domain.Bootstrap) error {
		d.Labels = append(d.Labels, labels...)
		d.Projects = append(d.Projects, domain.Project{ID: "live-project", Name: "current", TeamIDs: []string{parent.Team.ID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.ImportIssues(ctx, ws, []domain.Issue{parent, child, other, large, agent, left, right}); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tombstoneIssueLabels(ctx, tx, ws, []string{"removed"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if report, err := f.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("prepare: %v", err)
	}
	if err := f.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	version, err := f.RealtimeSourceVersion(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	stored := func() [][][]string {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return [][][]string{
			noticeResultRows(t, tx, ws, "SELECT id,version,data FROM issue_records WHERE workspace_key=? ORDER BY id"),
			noticeResultRows(t, tx, ws, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key"),
			noticeResultRows(t, tx, ws, "SELECT id,data FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' ORDER BY resource_id,id"),
			noticeResultRows(t, tx, ws, "SELECT total FROM issue_collection_counts WHERE workspace_key=?"),
			noticeResultRows(t, tx, f.data.Workspace.ID, "SELECT id,event_type,payload FROM domain_events WHERE workspace_id=? ORDER BY id"),
			noticeResultRows(t, tx, f.data.Workspace.ID, "SELECT id,seq,payload FROM record_journal WHERE workspace_id=? ORDER BY seq,id"),
		}
	}
	before := stored()
	// An extra occurrence keeps the original individual reads, with the
	// same distinct keys and byte accounting as the requested change.
	compare := func(ctx context.Context, v EventSourceVersion, refusal error, ids ...string) {
		t.Helper()
		var points int
		individual := WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "FROM issue_records WHERE workspace_key=? AND id=?") && strings.Contains(q, "LENGTH(data)") {
				points++
			}
		})
		want, oldErr := f.ReadRealtimeIssueSource(individual, ws, append(slices.Clone(ids), ids[0]), v)
		if points == 0 {
			t.Fatal("missing individual body reads")
		}
		got, err := f.ReadRealtimeIssueSource(ctx, ws, ids, v)
		if !errors.Is(oldErr, refusal) || !errors.Is(err, refusal) || !reflect.DeepEqual(got, want) {
			t.Fatalf("source mismatch for %v: individual=%v grouped=%v", ids, oldErr, err)
		}
		if refusal != nil {
			if got != nil {
				t.Fatal("partial source on refusal")
			}
			return
		}
		for _, access := range []*IssueRecordAccess{nil, {UserID: "guest"}, {UserID: "member", VisibleTeamIDs: []string{other.Team.ID}}, {UserID: "outside"}} {
			q := IssueRecordQuery{Workspace: ws, Access: access}
			a, err := want.Project(q, ids)
			if err != nil {
				t.Fatal(err)
			}
			b, err := got.Project(q, ids)
			if err != nil || !reflect.DeepEqual(a, b) || want.ProjectionKey(q) != got.ProjectionKey(q) {
				t.Fatal("receiver projection or order changed")
			}
		}
		if issue, ok := got.issues[child.ID]; ok && (len(issue.Labels) != 0 || len(issue.SuggestedLabelIDs) != 0 || issue.Project == nil || issue.Project.Name != "current" || got.RecordVersion(child.ID) == "") {
			t.Fatal("missing version or stale project or label")
		}
	}
	ids := []string{other.ID, child.ID, parent.ID}
	compare(ctx, version, nil, ids...)
	compare(ctx, version, nil, child.ID, other.ID)
	compare(ctx, version, nil, child.ID, "missing", strings.ToUpper(other.ID))
	compare(ctx, version, nil, left.ID, right.ID)
	compare(ctx, version, nil, child.ID, large.ID)
	compare(ctx, version, ErrEventSourceBudget, large.ID, child.ID)
	compare(ctx, version, ErrEventSourceBudget, child.ID, agent.ID)
	stale := version
	stale.Issues++
	compare(ctx, stale, ErrAuthForbidden, ids...)
	func() {
		snapshot, err := f.BeginIssueReadSnapshot(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer snapshot.Close()
		pinned, access, err := f.ResolveSyncChangesAccess(snapshot.Context(), ws, f.data.Viewer.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		compare(pinned, access.SourceVersion(), nil, ids...)
		compare(pinned, stale, ErrPeerSnapshotRequired, ids...)
	}()
	if !reflect.DeepEqual(before, stored()) {
		t.Fatal("live reads changed issues, versions, history, counts or events")
	}
}
