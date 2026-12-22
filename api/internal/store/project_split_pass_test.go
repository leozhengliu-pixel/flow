package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSplitPassResume(t *testing.T) {
	p := domain.Project{ID: "a"}
	for i := range projectSplitBatchRows + 1 {
		p.Comments = append(p.Comments, domain.Comment{ID: fmt.Sprint(i)})
	}
	f := projectBackfillFixture(t, p, domain.Project{ID: "b"})
	ctx, w := t.Context(), f.data.Workspace
	first, err := f.runProjectSplitPass(ctx, w.URLKey, w.ID, 1, time.Hour)
	if err != nil || first.batches != 1 || first.completed != 0 || first.exhausted || first.written == 0 {
		t.Fatalf("partial %+v: %v", first, err)
	}
	if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state != (projectSplitState{phase: projectSplitBackfill}) {
		t.Fatalf("moved past partial parent %+v: %v", state, err)
	}
	start := time.Now()
	const pause = 15 * time.Millisecond
	next, err := f.runProjectSplitPass(ctx, w.URLKey, w.ID, 5, pause)
	if err != nil || next.completed != 2 || next.batches < 2 || !next.exhausted || next.written+first.written != len(p.Comments)+2 || time.Since(start) < time.Duration(next.batches-1)*pause {
		t.Fatalf("resume %+v after %+v: %v", next, first, err)
	}
	checkProjectChildRows(t, f, p)
	done, err := f.runProjectSplitPass(ctx, w.URLKey, w.ID, 1, time.Hour)
	if err != nil || done != (projectSplitPass{batches: 1, exhausted: true}) {
		t.Fatalf("end %+v: %v", done, err)
	}
	if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state != (projectSplitState{projectSplitBackfill, "b"}) {
		t.Fatalf("unexpected phase %+v: %v", state, err)
	}
}

func TestProjectSplitPassStream(t *testing.T) {
	p := domain.Project{ID: "b", Description: strings.Repeat("x", projectSplitBatchBytes), Comments: []domain.Comment{{ID: "one"}}}
	f := projectBackfillFixture(t, domain.Project{ID: "a"}, p, domain.Project{ID: "c"})
	ctx, w := t.Context(), f.data.Workspace
	pass, err := f.runProjectSplitPass(ctx, w.URLKey, w.ID, 5, time.Millisecond)
	if err != nil || pass != (projectSplitPass{batches: 4, completed: 3, written: 4, exhausted: true}) {
		t.Fatalf("pass %+v: %v", pass, err)
	}
	checkProjectChildRows(t, f, p)
}

func TestProjectSplitPassStop(t *testing.T) {
	p := domain.Project{ID: "a", Comments: []domain.Comment{{ID: "bad"}, {ID: "bad"}}}
	f := projectBackfillFixture(t, p, domain.Project{ID: "b"})
	ctx, w := t.Context(), f.data.Workspace
	for _, tc := range []struct {
		limit int
		pause time.Duration
	}{{0, time.Second}, {1, 0}, {1, -1}} {
		if _, err := f.runProjectSplitPass(ctx, w.URLKey, w.ID, tc.limit, tc.pause); !errors.Is(err, ErrMetadataRecordQuery) {
			t.Fatal(err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.runProjectSplitPass(cancelled, w.URLKey, w.ID, 1, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	pages := 0
	probe := WithSQLStatementObserver(ctx, func(query string) {
		if strings.HasPrefix(query, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'") {
			pages++
		}
	})
	pass, err := f.runProjectSplitPass(probe, w.URLKey, w.ID, 5, time.Millisecond)
	if !errors.Is(err, errProjectChildRows) || pages != 1 || pass != (projectSplitPass{}) {
		t.Fatalf("rejected %+v pages=%d: %v", pass, pages, err)
	}
}

// Stop during the long inter-batch pause, after the only writer
// connection is free. The next invocation must see the committed cursor.
func TestProjectSplitPassCancelBetweenBatches(t *testing.T) {
	f := projectBackfillFixture(t, domain.Project{ID: "one"})
	ctx, w := t.Context(), f.data.Workspace
	f.db.SetMaxOpenConns(1)
	wait, timeout := context.WithTimeout(ctx, 10*time.Second)
	defer timeout()
	run, cancel := context.WithCancel(wait)
	defer cancel()
	checkpoint := make(chan struct{}, 1)
	probe := WithSQLStatementObserver(run, func(q string) {
		if strings.HasPrefix(q, "UPDATE project_split_state SET phase=?") {
			select {
			case checkpoint <- struct{}{}:
			default:
			}
		}
	})
	type answer struct {
		pass projectSplitPass
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		pass, err := f.runProjectSplitPass(probe, w.URLKey, w.ID, 2, time.Hour)
		done <- answer{pass, err}
	}()
	select {
	case <-checkpoint:
	case result := <-done:
		t.Fatalf("returned before checkpoint: %+v", result)
	case <-wait.Done():
		t.Fatal(wait.Err())
	}
	state, err := readProjectSplitState(wait, f.db, w.ID)
	cancel()
	result := <-done
	if err != nil || state != (projectSplitState{projectSplitBackfill, "one"}) || !errors.Is(result.err, context.Canceled) || result.pass != (projectSplitPass{batches: 1, completed: 1, written: 1}) {
		t.Fatalf("checkpoint %+v err=%v pass %+v result=%v", state, err, result.pass, result.err)
	}
	final, err := f.runProjectSplitPass(ctx, w.URLKey, w.ID, 1, time.Hour)
	if err != nil || final != (projectSplitPass{batches: 1, exhausted: true}) {
		t.Fatalf("resume %+v: %v", final, err)
	}
}
