package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectDirectoryEmptyMilestones(t *testing.T) {
	// Three groups, nonempty siblings and a visible row beyond the page.
	projects := []domain.Project{{ID: "a", TeamIDs: []string{"t"}, Milestones: []domain.ProjectMilestone{{ID: "m", Name: "keep"}}}}
	for i := range 18 {
		p := domain.Project{ID: fmt.Sprintf("b%02d", i), TeamIDs: []string{"t"}}
		if i > 0 && i < 16 && i%3 == 0 {
			p.Milestones = []domain.ProjectMilestone{{ID: "same", Name: p.ID}}
		} else if i%2 == 0 {
			p.Milestones = []domain.ProjectMilestone{}
		}
		projects = append(projects, p)
	}
	projects = append(projects, domain.Project{ID: "z", TeamIDs: []string{"hidden"}})
	f := projectCompactFixture(t, projects...)
	ctx, w := t.Context(), f.data.Workspace
	if pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, len(projects), time.Millisecond); err != nil || pass.written != len(projects) {
		t.Fatalf("compact %+v: %v", pass, err)
	}
	query := ProjectRecordQuery{Workspace: w.URLKey, AllowedTeamIDs: []string{"t"}, Limit: 18}
	readPage := func(ctx context.Context, tx *sqlTx) (ProjectRecordPage, error) {
		t.Helper()
		read, err := newProjectDirectoryQueryRead(ctx, f.SQLiteStore, query)
		if err != nil {
			return ProjectRecordPage{}, err
		}
		defer read.Close()
		if err := read.queryRecords(ctx, tx, query, "workspace_metadata_records", "data"); err != nil {
			return ProjectRecordPage{}, err
		}
		return read.Page, nil
	}

	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	// Neither a hidden corruption nor the first unselected visible row
	// belongs to the page, including when the total is requested.
	orphan := func(id, child string) {
		t.Helper()
		journalScalePut(t, tx, w.URLKey, projectMilestoneField, projectMilestoneKey(id, child).ID, domain.ProjectMilestone{ID: child})
	}
	orphan("z", "bad")
	orphan("b17", "bad")
	for _, total := range []bool{false, true} {
		query.IncludeTotal = total
		batches, probes := 0, 0
		observed := WithSQLStatementObserver(ctx, func(q string) {
			const probe = " AS child_body FROM workspace_metadata_records WHERE "
			if strings.Contains(q, probe) {
				batches++
				probes += strings.Count(q, probe)
			}
		})
		page, err := readPage(observed, tx)
		if err != nil || len(page.Items) != 18 || !page.HasMore || page.NextCursor == "" || total && page.Total != 19 {
			t.Fatalf("total=%t count=%d more=%t total=%d: %v", total, len(page.Items), page.HasMore, page.Total, err)
		}
		if batches != 3 || probes != 18 {
			t.Fatalf("got %d groups covering %d selected parents", batches, probes)
		}
		for i, item := range page.Items {
			if item.ID != projects[i].ID || !reflect.DeepEqual(item.Milestones, projects[i].Milestones) {
				t.Fatalf("item %d: id=%q milestones=%#v", i, item.ID, item.Milestones)
			}
		}
	}
	// The last partial group must run even when the pager stops early.
	// Only a reader on this transaction can observe these uncommitted rows.
	query.IncludeTotal = false
	orphan("b16", strings.Repeat("x", 191))
	if _, err := readPage(ctx, tx); !errors.Is(err, errProjectMilestoneRow) {
		t.Fatalf("accepted long-key orphan: %v", err)
	}
	query.Limit = 2
	orphan("b00", "short")
	if _, err := readPage(ctx, tx); !errors.Is(err, errProjectMilestoneRow) {
		t.Fatalf("accepted short-key orphan: %v", err)
	}
}

func TestProjectDirectoryEmptyMilestonesRanges(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	read := &ProjectDirectoryQueryRead{owner: &ResourceRead{store: f.SQLiteStore}}
	defer read.Close()
	pager := newProjectDirectoryPager(read, ProjectRecordQuery{Workspace: workspace})
	verify := func(ctx context.Context) error {
		pager.pendingMilestones = nil
		for _, id := range []string{"x", "x:y", "中文"} {
			reader := projectSplitMilestoneReader{owner: read.owner, tx: tx, workspace: pager.query.Workspace, project: id}
			pager.pendingMilestones = append(pager.pendingMilestones, projectDirectoryMilestone{reader: reader})
		}
		return pager.loadPendingMilestones(ctx)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := verify(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("ignored cancellation: %v", err)
	}
	// The two prefixes must not include siblings, even when IDs contain
	// the separator used by short keys.
	for _, id := range []string{"xy", "x:y:z", "中"} {
		journalScalePut(t, tx, workspace, projectMilestoneField, projectMilestoneKey(id, "m").ID, domain.ProjectMilestone{ID: "m"})
	}
	if err := verify(ctx); err != nil {
		t.Fatal(err)
	}
	journalScalePut(t, tx, workspace, projectMilestoneField, projectMilestoneKey("x:y", "m").ID, domain.ProjectMilestone{ID: "m"})
	if err := verify(ctx); !errors.Is(err, errProjectMilestoneRow) {
		t.Fatalf("accepted sibling orphan: %v", err)
	}
	pager.query.Workspace = workspace + "-other"
	if err := verify(ctx); err != nil {
		t.Fatalf("counted an orphan in another workspace: %v", err)
	}
	pager.query.Workspace = workspace
	if f.dialect != "sqlite" {
		return
	}
	// Legacy aliases can exist independently in all three key columns.
	if _, err := tx.ExecContext(ctx, "CREATE TEMP TABLE workspace_metadata_records(workspace_key,field,record_key,collection_order,data)"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"m", strings.Repeat("m", 191)} {
		for mask := range 8 {
			args := []any{workspace, projectMilestoneField, projectMilestoneKey("中文", id).ID}
			for i, v := range args {
				if mask&(1<<i) != 0 {
					args[i] = []byte(v.(string))
				}
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO temp.workspace_metadata_records VALUES (?,?,?,0,'{}')", args...); err != nil {
				t.Fatal(err)
			}
			if err := verify(ctx); !errors.Is(err, errProjectMilestoneRow) {
				t.Fatalf("key length %d alias mask %d accepted: %v", len(id), mask, err)
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM temp.workspace_metadata_records"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestProjectDirectorySingleMilestone(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	const id = "first"
	const second = "second"
	const child = "id"
	long := strings.Repeat("x", 190)
	one := domain.ProjectMilestone{ID: child, Name: "one"}
	two := domain.ProjectMilestone{ID: long, Name: "two"}
	key := projectMilestoneKey(id, child)
	put := func(p, k string, v projectMilestoneRow) {
		t.Helper()
		journalScalePut(t, tx, w, projectMilestoneField, projectMilestoneKey(p, k).ID, v)
	}
	check := func(wantErr bool, bodyReads int) {
		t.Helper()
		before := f.MetadataWorkUsedForTesting()
		r := &ProjectDirectoryQueryRead{owner: &ResourceRead{store: f.SQLiteStore}}
		defer r.Close()
		pager := newProjectDirectoryPager(r, ProjectRecordQuery{Workspace: w})
		for i, p := range []string{id, second} {
			r.Page.Items = append(r.Page.Items, domain.Project{ID: p})
			pager.pendingMilestones = append(pager.pendingMilestones, projectDirectoryMilestone{
				reader: projectSplitMilestoneReader{owner: r.owner, tx: tx, workspace: w, project: p}, index: i, count: 1})
		}
		queries := 0
		err := pager.loadPendingMilestones(WithSQLStatementObserver(ctx, func(q string) { queries++ }))
		if wantErr {
			if !errors.Is(err, errProjectMilestoneRow) {
				t.Fatalf("expected row refusal, got %v", err)
			}
		} else if err != nil || queries != 1+bodyReads || !reflect.DeepEqual(r.Page.Items[0].Milestones, []domain.ProjectMilestone{one}) || !reflect.DeepEqual(r.Page.Items[1].Milestones, []domain.ProjectMilestone{two}) {
			t.Fatalf("projection mismatch, queries=%d err=%v", queries, err)
		}
		r.Close()
		if after := f.MetadataWorkUsedForTesting(); after != before {
			t.Fatalf("work retained: before %d, after %d", before, after)
		}
	}
	put(id, child, projectMilestoneRow{id, one})
	check(true, 0) // missing second row
	put(second, long, projectMilestoneRow{second, two})
	check(false, 1) // only the digest-key row needs a separate body query
	wide := one
	wide.Description = strings.Repeat("body", 16<<10)
	put(id, child, projectMilestoneRow{id, wide})
	check(false, 2)
	for _, bad := range []projectMilestoneRow{{"wrong", one}, {id, domain.ProjectMilestone{ID: "other"}}, {id, domain.ProjectMilestone{ID: child, ProjectID: "other"}}} {
		put(id, child, bad)
		check(true, 0)
	}
	put(id, child, projectMilestoneRow{id, one})
	put(second, long, projectMilestoneRow{"other", two})
	check(true, 0)
	put(second, long, projectMilestoneRow{second, two})
	for _, position := range []int{1, 0} {
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET collection_order=? WHERE workspace_key=? AND field=? AND record_key=?", position, w, key.Kind, key.ID); err != nil {
			t.Fatal(err)
		}
		check(position != 0, 1)
	}
	put(id, "extra", projectMilestoneRow{id, domain.ProjectMilestone{ID: "extra"}})
	check(true, 0)
}

// The first batch pins the transaction before another connection changes
// a later project. A new snapshot must reject the now-extra child.
func TestProjectDirectoryMilestoneSnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect == "sqlite" {
		t.Skip("requires two independent connections")
	}
	ctx, w := t.Context(), f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run := func(ctx context.Context, tx *sqlTx) error {
		read := &ProjectDirectoryQueryRead{owner: &ResourceRead{store: f.SQLiteStore}}
		defer read.Close()
		pager := newProjectDirectoryPager(read, ProjectRecordQuery{Workspace: w})
		for i := range 9 {
			reader := projectSplitMilestoneReader{owner: read.owner, tx: tx, workspace: w, project: fmt.Sprint(i)}
			pager.pendingMilestones = append(pager.pendingMilestones, projectDirectoryMilestone{reader: reader})
		}
		return pager.loadPendingMilestones(ctx)
	}
	calls := 0
	key := projectMilestoneKey("8", "m")
	observed := WithSQLStatementObserver(ctx, func(query string) {
		if !strings.Contains(query, " AS child_body FROM ") {
			return
		}
		calls++
		if calls == 2 {
			writer := projectSplitTx(t, f)
			journalScalePut(t, writer, w, key.Kind, key.ID, projectMilestoneRow{"8", domain.ProjectMilestone{ID: "m"}})
			if err := writer.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	})
	if err := run(observed, tx); err != nil || calls != 2 {
		t.Fatalf("snapshot batches=%d: %v", calls, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	fresh := projectSplitTx(t, f)
	defer fresh.Rollback()
	if err := run(ctx, fresh); !errors.Is(err, errProjectMilestoneRow) {
		t.Fatalf("fresh snapshot missed extra child: %v", err)
	}
}

func TestProjectDirectoryMilestoneBudget(t *testing.T) {
	owner := &ResourceRead{}
	for _, n := range []int{-1, metadataWorkBytes()/2048 + 1} {
		if _, err := reserveDirectoryMilestones(t.Context(), owner, projectSplitParentShape{milestones: n}); !errors.Is(err, ErrMetadataWorkBudget) {
			t.Fatalf("count %d: %v", n, err)
		}
	}
}
