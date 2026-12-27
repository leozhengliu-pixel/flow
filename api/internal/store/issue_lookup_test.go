package store

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Every cursor read and every indexed child checks cancellation. Count those
// checks on the edit selector alone, independently of the cost of building.
type issueReadCounter struct {
	context.Context
	checks atomic.Int64
}

func (c *issueReadCounter) Err() error {
	c.checks.Add(1)
	return c.Context.Err()
}

func TestIssueDeadlineSelection(t *testing.T) {
	rows := make([]domain.IssueSLA, 20000)
	for i := range rows {
		rows[i] = domain.IssueSLA{ID: fmt.Sprint(i), IssueID: fmt.Sprint("issue-", i)}
	}
	rows[0].IssueID, rows[1].IssueID, rows[2].IssueID = "", "target", ""
	rows[len(rows)-1].IssueID = "target"
	src := logicalCloneSource(t, domain.Bootstrap{IssueSLAs: rows})
	selectRows := func(ctx context.Context, src *metadataLogicalSource, ids ...string) []domain.IssueSLA {
		var data domain.Bootstrap
		for _, id := range ids {
			data.Issues = append(data.Issues, domain.Issue{ID: id})
		}
		read, err := new(SQLiteStore).loadIssueSelectedInputsFrom(ctx, "", &data, data.Issues[0], domain.IssueUpdateInput{}, src)
		if err != nil {
			t.Fatal(err)
		}
		defer read.close()
		return read.data.IssueSLAs
	}
	cases := [][]string{{"missing"}, {"issue-3"}, {"target", "", "target", "issue-4"}}
	var want [][]domain.IssueSLA
	for _, ids := range cases {
		want = append(want, selectRows(t.Context(), src, ids...))
	}
	field, _, _ := metadataLogicalField("issueSlas")
	frame := src.fields[field]
	if _, ok := frame.issueRows(t.Context(), nil, nil); ok {
		t.Fatal("cold selection built an index")
	}
	key := directoryIndexKey{frame.offset, "IssueID"}
	frame.source.directoryIndexes = map[directoryIndexKey]*directoryFrameIndex{key: {ready: make(chan struct{})}}
	if _, ok := frame.issueRows(t.Context(), nil, nil); ok {
		t.Fatal("unfinished directory")
	}
	delete(frame.source.directoryIndexes, key)
	src.prepareIssueRows(t.Context(), "issueSlas")
	for _, change := range []func(*metadataLogicalNode){
		func(f *metadataLogicalNode) { f.size++ },
		func(f *metadataLogicalNode) { f.generic = true },
		func(f *metadataLogicalNode) { f.unavailable = true },
	} {
		other := frame
		change(&other)
		if _, ok := other.issueRows(t.Context(), nil, nil); ok {
			t.Fatal("mismatched directory")
		}
	}
	for i, ids := range cases {
		count := &issueReadCounter{Context: t.Context()}
		got := selectRows(count, src, ids...)
		if !reflect.DeepEqual(got, want[i]) || count.checks.Load() >= int64(len(rows)) {
			t.Fatalf("%v: selected %+v, want %+v, cursor checks %d", ids, got, want[i], count.checks.Load())
		}
	}
	rows[1].IssueID = "changed"
	changed := logicalCloneSource(t, domain.Bootstrap{IssueSLAs: rows})
	if _, ok := changed.fields[field].issueRows(t.Context(), nil, nil); ok {
		t.Fatal("used another frame")
	}
	// Leave enough space to start reading rows but too little for the
	// collection, then exercise the completely full directory as well.
	for _, free := range []int64{64 << 10, 0} {
		fill := directoryIndexLimit - directoryIndexBytes.Load() - free
		if !reserveMetadataLogicalBytes(&directoryIndexBytes, fill, directoryIndexLimit) {
			t.Fatal("reserve directory")
		}
		defer directoryIndexBytes.Add(-fill)
		for attempt := range 2 {
			build := &issueReadCounter{Context: t.Context()}
			changed.prepareIssueRows(build, "issueSlas")
			// One context check for the directory and two for the slice header.
			if _, ok := changed.fields[field].issueRows(t.Context(), nil, nil); ok || build.checks.Load() > 3 || directoryIndexBytes.Load() != directoryIndexLimit-free {
				t.Fatalf("free %d, attempt %d: ready %v, checks %d", free, attempt, ok, build.checks.Load())
			}
		}
		walk := &issueReadCounter{Context: t.Context()}
		if got := selectRows(walk, changed, "changed"); !reflect.DeepEqual(got, rows[1:2]) || walk.checks.Load() < int64(len(rows)) {
			t.Fatalf("fallback %+v, checks %d", got, walk.checks.Load())
		}
	}
}

func TestIssueDeadlineLenderRelease(t *testing.T) {
	src := logicalCloneSource(t, domain.Bootstrap{IssueSLAs: []domain.IssueSLA{{IssueID: "a"}}})
	field, _, _ := metadataLogicalField("issueSlas")
	storage := src.fields[field].source
	if err := storage.retain(true); err != nil {
		t.Fatal(err)
	}
	defer storage.release(true)
	before := directoryIndexBytes.Load()
	src.prepareIssueRows(t.Context(), "issueSlas")
	if directoryIndexBytes.Load() <= before {
		t.Fatal("missing directory charge")
	}
	src.Release()
	if directoryIndexBytes.Load() != before || len(storage.directoryIndexes) != 0 {
		t.Fatal("directory retained by loan")
	}
}

func TestIssueRowWriteDeadlineLookup(t *testing.T) {
	f := newIssueRowCopyFixture(t, false)
	issue := f.seedIssue(t, "deadline-target", 9180, nil)
	other := f.seedIssue(t, "deadline-related", 9182, nil)
	due := time.Now().UTC().Truncate(time.Second)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "deadline"), f.workspace, "test.deadline", issue.ID, nil, func(data *domain.Bootstrap) error {
		data.IssueSLAs = []domain.IssueSLA{{ID: "deadline", IssueID: issue.ID, DueAt: due}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.reloadView(t)
	field, _, _ := metadataLogicalField("issueSlas")
	// Single-row edits persist the issue deadline but isolate callback changes to the SLA slice.
	var original metadataLogicalNode
	func() {
		src, err := f.view.retainMetadataLogicalSource(t.Context(), f.workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Release()
		original = src.fields[field]
		next := due.Add(time.Hour)
		date, title := next.Format(time.RFC3339), "second edit"
		for i, input := range []domain.IssueUpdateInput{{SLABreachesAt: &date}, {Title: &title}} {
			var obs issueRowSQLObserver
			got, err := f.view.UpdateIssueRecord(obs.observe(f.authCtx(t)), f.workspace, issue.ID, nil, IssueMutationScope{Payload: input}, func(data *domain.Bootstrap, item *domain.Issue) error {
				if len(data.IssueSLAs) != 1 || !data.IssueSLAs[0].DueAt.Equal(due) {
					return fmt.Errorf("deadline input %+v", data.IssueSLAs)
				}
				if i == 0 {
					item.SLABreachesAt = &next
					data.IssueSLAs[0].DueAt = next
				} else {
					item.Title = title
				}
				return nil
			})
			if _, ok := src.fields[field].issueRows(t.Context(), nil, nil); !ok {
				t.Fatalf("edit %d did not prepare lookup, err=%v", i, err)
			}
			if err != nil || got.SLABreachesAt == nil || !got.SLABreachesAt.Equal(next) || obs.snapshot().rootBody != 0 {
				t.Fatalf("edit %d: %+v, %v", i, got, err)
			}
		}
	}()
	// The batch writer publishes SLA changes. The following edit loads the
	// changed issue as a related row on the same store, without a reload.
	updated := due.Add(2 * time.Hour)
	date := updated.Format(time.RFC3339)
	err := runIssueBatchTarget(t, f.view, f.workspace, issue.ID, domain.IssueUpdateInput{SLABreachesAt: &date}, func(data *domain.Bootstrap) error {
		if len(data.Issues) != 1 || data.Issues[0].ID != issue.ID || len(data.IssueSLAs) != 1 || !data.IssueSLAs[0].DueAt.Equal(due) {
			return fmt.Errorf("batch deadline input %+v", data.IssueSLAs)
		}
		data.IssueSLAs[0].DueAt = updated
		data.Issues[0].SLABreachesAt = &updated
		data.Issues[0].Version++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	src, err := f.view.retainMetadataLogicalSource(t.Context(), f.workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Release()
	frame := src.fields[field]
	if _, ok := frame.issueRows(t.Context(), nil, nil); ok || frame == original {
		t.Fatal("expected an unindexed replacement deadline frame")
	}
	var obs issueRowSQLObserver
	var observed, ready bool
	ctx := WithSQLStatementObserver(f.authCtx(t), func(query string) {
		obs.record(query)
		if strings.HasPrefix(query, "SELECT id,data FROM issue_records") && !observed {
			observed = true
			read := &issueHotInputs{store: f.view}
			defer read.close()
			rows, ok := frame.issueRows(t.Context(), read, map[string]bool{issue.ID: true})
			ready = ok && len(rows) == 1 && rows[0].node.source == frame.source
		}
	})
	title := "related issue edit"
	scope := IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}, RelatedIDs: []string{issue.ID}}
	got, err := f.view.UpdateIssueRecord(ctx, f.workspace, other.ID, nil, scope, func(data *domain.Bootstrap, item *domain.Issue) error {
		if !ready || len(data.IssueSLAs) != 1 || data.IssueSLAs[0].IssueID != issue.ID || !data.IssueSLAs[0].DueAt.Equal(updated) {
			return fmt.Errorf("ready before lock %t, related deadline %+v", ready, data.IssueSLAs)
		}
		item.Title = title
		return nil
	})
	if err != nil || got.ID != other.ID || got.Title != title || obs.snapshot().rootBody != 0 {
		t.Fatalf("related edit: %q %q %v", got.ID, got.Title, err)
	}
}
