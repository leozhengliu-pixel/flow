package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Compare the bulk recovery entry with an ordinary expansion on the exact
// same transaction. A single-item page has no progress prefetch.
func TestProjectSplitColdParentWindows(t *testing.T) {
	short := domain.Project{ID: "tiny", Comments: []domain.Comment{{ID: "remark", Body: "same child"}}}
	long := domain.Project{ID: "large", Description: strings.Repeat("界", 2*metadataRecordChunkBytes)}
	f := projectCompactFixture(t, long, short)
	ctx, w := t.Context(), f.data.Workspace
	pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 3, time.Millisecond)
	if err != nil || pass.written != 2 || !pass.exhausted {
		t.Fatalf("compact %+v: %v", pass, err)
	}
	view := scaleResidentProbe(f.SQLiteStore)
	check := func(phase int, opts *sql.TxOptions, id string, windows int) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		expand := func(cold bool) ([]byte, int) {
			t.Helper()
			calls := 0
			observe := WithSQLStatementObserver(ctx, func(q string) {
				// Content header prefetch has its own independent assertion.
				if !strings.Contains(q, " FROM workspace_content_records WHERE ") {
					calls++
				}
				if strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") {
					t.Fatal("locking read during expansion")
				}
				if strings.Contains(q, "SUBSTR(p.data") && view.MetadataWorkUsedForTesting() != 6<<20 {
					t.Fatal("parent window was not charged exactly once")
				}
			})
			var out bytes.Buffer
			r := &ResourceRead{store: view}
			defer r.Close()
			var err error
			if cold {
				err = r.transcodeProjectSplitRows(observe, tx, w.URLKey, id, phase, false, &out, nil, nil, nil)
			} else {
				err = r.writeExpandedProject(observe, tx, w.URLKey, id, phase, &out)
			}
			if err != nil {
				t.Fatal(err)
			}
			return out.Bytes(), calls
		}
		ref, before := expand(false)
		got, after := expand(true)
		want := 0
		if phase == projectSplitComplete && tx.repeatableRead {
			want = 2
		}
		t.Logf("phase=%d fixed=%t windows=%d SQL=%d -> %d", phase, tx.repeatableRead, windows, before, after)
		if len(ref) == 0 || !bytes.Equal(ref, got) || before-after != want || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("equal=%t savings=%d want=%d retained=%d", bytes.Equal(ref, got), before-after, want, view.MetadataWorkUsedForTesting())
		}
	}
	fixed := metadataReadOptions(f.dialect)
	check(projectSplitCompact, fixed, short.ID, 1)
	if _, err := f.db.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", projectSplitComplete, w.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{short.ID, long.ID} {
		windows := canonicalMetadataReadQueries(int64(len(projectCompactData(t, f, id))))
		if windows < 1 || (id == short.ID) != (windows == 1) {
			t.Fatalf("fixture %q uses %d windows", id, windows)
		}
		check(projectSplitComplete, fixed, id, windows)
		check(projectSplitComplete, nil, id, windows)
	}
}

func TestProjectSplitColdParentRefusals(t *testing.T) {
	p := domain.Project{ID: "current"}
	f := compactProgressFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	view := scaleResidentProbe(f.SQLiteStore)
	read := func(ctx context.Context, id string, want error) {
		t.Helper()
		tx, err := f.db.BeginTx(t.Context(), metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		r := &ResourceRead{store: view}
		defer r.Close()
		var out bytes.Buffer
		err = r.transcodeProjectSplitRows(ctx, tx, w.URLKey, id, projectSplitComplete, false, &out, nil, nil, nil)
		if !errors.Is(err, want) || out.Len() != 0 || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("read=%v want=%v output=%d used=%d", err, want, out.Len(), view.MetadataWorkUsedForTesting())
		}
	}
	read(ctx, p.ID, ErrConcurrentWrite)
	read(ctx, "missing", sql.ErrNoRows)
	if _, err := f.db.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", projectSplitComplete, w.ID); err != nil {
		t.Fatal(err)
	}
	stop, cancel := context.WithCancel(ctx)
	defer cancel()
	cancel()
	read(stop, p.ID, context.Canceled)
	limit := view.metadataResidency.work.limit
	defer func() { view.metadataResidency.work.limit = limit }()
	view.metadataResidency.work.limit = 1
	checked := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "SUBSTR") {
			t.Fatal("read body before admission")
		}
	})
	read(checked, "missing", sql.ErrNoRows)
	read(checked, p.ID, ErrMetadataWorkBudget)
}

func TestProjectSplitColdParentPage(t *testing.T) {
	a, b := domain.Project{ID: "Alpha"}, domain.Project{ID: "Beta"}
	f := projectCompactFixture(t, a, b)
	ctx, w := t.Context(), f.data.Workspace
	pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 3, time.Millisecond)
	if err != nil || pass.written != 2 {
		t.Fatalf("compact %+v err=%v", pass, err)
	}
	splitDetailCompactPhase(t, f, projectSplitComplete)
	view := scaleResidentProbe(f.SQLiteStore)
	for _, name := range []string{"full", "budget", "missing", "alias", "phase", "moving", "cancel", "wrong-tx", "closed"} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if n := view.MetadataWorkUsedForTesting(); n != 0 {
					t.Fatalf("retained %d", n)
				}
			}()
			tx, err := f.db.BeginTx(ctx, metadataReadOptions(f.dialect))
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			tx.repeatableRead = true
			ids := []string{b.ID, a.ID}
			r := metadataLogicalRecovery{store: view, ctx: ctx, workspace: w.URLKey, tx: tx}
			page, err := r.coldProgressRows(projectSplitComplete, ids)
			if err != nil || page == nil {
				t.Fatal("progress page", err)
			}
			defer page.close()
			phase := projectSplitComplete
			calls, want := 0, 0
			var failure error
			switch name {
			case "full":
				want = 1
			case "missing", "alias":
				want = 1
				delete(page.rows, a.ID)
				ids[1] = "absent"
				if name == "alias" {
					ids[1] = "alpha"
				}
				page.rows[ids[1]] = nil
			case "cancel":
				stop, cancel := context.WithCancel(ctx)
				cancel()
				r.ctx, failure = stop, context.Canceled
			case "budget":
				defer view.SetMetadataWorkLimitForTesting(coldProgressPageWork + coldParentPageWork + projectParentWork - 1)()
			case "moving":
				tx.repeatableRead = false
			case "phase":
				phase = projectSplitCompact
			case "wrong-tx":
				page.tx = &sqlTx{}
			case "closed":
				page.close()
			}
			r.ctx = WithSQLStatementObserver(r.ctx, func(q string) {
				calls++
				if !strings.Contains(q, "SUBSTR(p.data") || view.MetadataWorkUsedForTesting() != coldProgressPageWork+coldParentPageWork+projectParentWork {
					t.Fatal("unexpected parent page query or admission")
				}
			})
			err = page.loadParents(&r, phase, ids)
			if !errors.Is(err, failure) || calls != want || (name == "full") != (len(page.parents.windows) == 2) {
				t.Fatalf("calls=%d want=%d windows=%d err=%v", calls, want, len(page.parents.windows), err)
			}
			if name == "full" {
				if view.MetadataWorkUsedForTesting() != coldProgressPageWork+coldParentPageWork {
					t.Fatal("transient charge leaked")
				}
				page.tx = &sqlTx{}
				points := 0
				read := WithSQLStatementObserver(ctx, func(q string) {
					if strings.HasPrefix(q, projectParentIdentity) {
						points++
					}
				})
				owner := &ResourceRead{store: view}
				defer owner.Close()
				spool, err := owner.projectParentSpool(read, tx, w.URLKey, a.ID, phase, true, page)
				if err != nil {
					t.Fatal(err)
				}
				spool.Close()
				if points != 1 {
					t.Fatal("reused a window from another transaction")
				}
			}
			page.close()
			if page.parents.windows != nil {
				t.Fatal("retained parent windows after close")
			}
		})
	}
}
