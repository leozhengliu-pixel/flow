package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func projectScrubLockFixture(t *testing.T, n int) (scaleFixture, *SQLiteStore, domain.Project, domain.User) {
	t.Helper()
	person := domain.User{ID: idgen.New("scrub-"), Name: "writer", DisplayName: "Writer", Email: "writer@example.test"}
	p := domain.Project{ID: "scrub", Comments: make([]domain.Comment, n)}
	for i := range p.Comments {
		p.Comments[i].ID = fmt.Sprint(i)
	}
	p.Comments[0].User, p.Comments[n-1].User = person, person
	f := projectBackfillFixture(t, p)
	// Exercise the bounded SQL transaction without installing a recovered workspace.
	view := &SQLiteStore{db: f.db, dialect: f.dialect, metadataResidency: newMetadataResidency()}
	return f, view, p, domain.DeletedUserIdentity(person.ID)
}

func checkProjectScrubParent(t *testing.T, f scaleFixture, key string, p domain.Project) {
	t.Helper()
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", key, p.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var got domain.Project
	if err := json.Unmarshal(raw, &got); err != nil || !reflect.DeepEqual(got.Comments, p.Comments) {
		t.Fatalf("wrong embedded comments in %q, decode error %v", key, err)
	}
}

func TestProjectSplitScrubLockIdentity(t *testing.T) {
	f, view, p, anonymous := projectScrubLockFixture(t, 2)
	ctx, w := t.Context(), f.data.Workspace
	other, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Scrub other", idgen.New("scrub-other-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	foreign := other.Workspace
	t.Cleanup(func() {
		if err := f.DeleteWorkspace(context.Background(), foreign.URLKey); err != nil {
			t.Error(err)
		}
	})
	seed := projectSplitTx(t, f)
	journalScalePut(t, seed, foreign.URLKey, "projects", p.ID, p)
	if _, err := seed.lockProjectSplitState(ctx, foreign.ID); err != nil {
		t.Fatal(err)
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}

	// Both identifiers exist, but together they cannot authorize a scrub.
	head := scaleHead(t, f)
	if count, err := view.scrubPersonCopiesBounded(ctx, w.URLKey, foreign.ID, anonymous); count != 0 || !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("mismatched identity changed %d values, error %v", count, err)
	}
	if head != scaleHead(t, f) {
		t.Fatal("identity mismatch published a write")
	}
	checkProjectScrubParent(t, f, w.URLKey, p)
	if f.dialect != "sqlite" {
		holder := projectSplitTx(t, f)
		var id string
		if err := holder.QueryRowContext(ctx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=? FOR SHARE NOWAIT", foreign.URLKey).Scan(&id); err != nil || id != foreign.ID {
			t.Fatalf("foreign identity lock %q, error %v", id, err)
		}
		if _, err := holder.lockProjectSplitState(ctx, foreign.ID); err != nil {
			t.Fatal(err)
		}
		defer holder.Rollback()
	}
	if count, err := view.scrubPersonCopiesBounded(ctx, w.URLKey, w.ID, anonymous); err != nil || count != 1 {
		t.Fatalf("isolated scrub changed %d values, error %v", count, err)
	}
	checkProjectScrubParent(t, f, foreign.URLKey, p)
	p.Comments[0].User, p.Comments[1].User = anonymous, anonymous
	checkProjectScrubParent(t, f, w.URLKey, p)
	if page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1); err != nil || page.completed != 1 {
		t.Fatalf("backfill after scrub %+v, error %v", page, err)
	}
	checkProjectChildRows(t, f, p)
}

func TestProjectSplitScrubLockPartialBackfill(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	f, view, p, anonymous := projectScrubLockFixture(t, projectSplitBatchRows+1)
	ctx, w := t.Context(), f.data.Workspace
	partial := projectSplitTx(t, f)
	page, err := f.runProjectSplitBatch(ctx, partial, w.URLKey, w.ID, 1, nil)
	if err != nil || page.written == 0 || page.written >= len(p.Comments) || page.completed != 0 || page.checkpoint != "" {
		t.Fatalf("expected partial backfill, got %+v, error %v", page, err)
	}
	isRootLock := func(query string) bool {
		// A later header scan also locks workspace_states, but filters by data.
		query = strings.Join(strings.Fields(query), " ")
		return strings.Contains(query, " FROM workspace_states ") && strings.Contains(query, "FOR UPDATE NOWAIT") && !strings.Contains(query, " LIKE ")
	}
	expectConflict := func(name string) {
		t.Helper()
		// The deadline only breaks a hung implementation. The holder never
		// releases its lock during the call, including during retries.
		guard, cancel := context.WithTimeout(ctx, raceWatchdog(30*time.Second))
		defer cancel()
		attempts, phases := 0, 0
		observed := WithSQLStatementObserver(guard, func(query string) {
			if isRootLock(query) {
				attempts++
			}
			if strings.Contains(query, "project_split_state") && strings.Contains(query, "FOR UPDATE NOWAIT") {
				phases++
				if phases != attempts {
					t.Fatalf("%s took phase lock out of order (root %d, phase %d)", name, attempts, phases)
				}
			}
		})
		count, err := view.scrubPersonCopiesBounded(observed, w.URLKey, w.ID, anonymous)
		if count != 0 || !errors.Is(err, ErrConcurrentWrite) || guard.Err() != nil {
			t.Fatalf("%s changed %d values, error %v, guard %v", name, count, err, guard.Err())
		}
		if attempts != 3 {
			t.Fatalf("persistent %s conflict took %d root lock attempts, want 3", name, attempts)
		}
		wantPhases := attempts
		if name == "workspace" || name == "uncommitted partial backfill" {
			wantPhases = 0
		}
		if phases != wantPhases {
			t.Fatalf("%s conflict took %d phase lock attempts, want %d", name, phases, wantPhases)
		}
	}
	expectConflict("uncommitted partial backfill")
	if err := partial.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	locks := []struct {
		name  string
		query string
		args  []any
	}{
		{"workspace", "SELECT workspace_id FROM workspace_states WHERE workspace_key=?", []any{w.URLKey}},
		{"phase", "SELECT workspace_id FROM project_split_state WHERE workspace_id=?", []any{w.ID}},
		{"comment", "SELECT id FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", []any{w.URLKey, projectCommentKind, p.ID, p.Comments[0].ID}},
		{"parent", "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", []any{w.URLKey, p.ID}},
	}
	// The parent conflict comes after the child rewrite. Its rollback must
	// discard the child rewrite and any associated journal changes as well.
	for _, lock := range locks {
		holder := projectSplitTx(t, f)
		var id string
		if err := holder.QueryRowContext(ctx, lock.query+" FOR SHARE NOWAIT", lock.args...).Scan(&id); err != nil {
			t.Fatalf("hold %s lock: %v", lock.name, err)
		}
		expectConflict(lock.name)
		if err := holder.Rollback(); err != nil {
			t.Fatal(err)
		}
		if head != scaleHead(t, f) {
			t.Fatalf("scrub committed despite held %s lock", lock.name)
		}
	}
	checkProjectScrubParent(t, f, w.URLKey, p)
	checkProjectChildRows(t, f, domain.Project{ID: p.ID, Comments: p.Comments[:page.written]})

	// Hold the root until the second attempt is about to execute. This
	// synchronously exercises a successful retry without a timing window.
	blocker := projectSplitTx(t, f)
	var id string
	if err := blocker.QueryRowContext(ctx, locks[0].query+" FOR SHARE NOWAIT", w.URLKey).Scan(&id); err != nil {
		t.Fatal(err)
	}
	attempts := 0
	checked := false
	guard, cancel := context.WithTimeout(ctx, raceWatchdog(30*time.Second))
	defer cancel()
	observed := WithSQLStatementObserver(guard, func(query string) {
		if isRootLock(query) {
			attempts++
			if attempts == 2 {
				if err := blocker.Rollback(); err != nil {
					t.Fatal(err)
				}
			}
		}
		// Invert the ordering. Before the first chunk is read, the workspace,
		// phase and candidate must already exclude a second connection's reader.
		if checked || !strings.HasPrefix(query, "SELECT SUBSTR(") || !strings.Contains(query, " FROM workspace_content_records ") {
			return
		}
		checked = true
		for _, lock := range locks[:3] {
			probe := projectSplitTx(t, f)
			var id string
			err := probe.QueryRowContext(ctx, lock.query+" FOR SHARE NOWAIT", lock.args...).Scan(&id)
			if !databaseLockWait(err) && DatabaseErrorCode(err) != "mysql_3572" {
				t.Fatalf("missing exclusive %s lock before chunk read, error %v", lock.name, err)
			}
			if err := probe.Rollback(); err != nil {
				t.Fatal(err)
			}
		}
	})
	if count, err := view.scrubPersonCopiesBounded(observed, w.URLKey, w.ID, anonymous); err != nil || !checked || count != 2 || attempts != 2 {
		t.Fatalf("partial scrub changed %d values, checked=%v, attempts=%d, error %v", count, checked, attempts, err)
	}
	p.Comments[0].User, p.Comments[len(p.Comments)-1].User = anonymous, anonymous
	checkProjectScrubParent(t, f, w.URLKey, p)
	checkProjectChildRows(t, f, domain.Project{ID: p.ID, Comments: p.Comments[:page.written]})
	if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state != (projectSplitState{phase: projectSplitBackfill}) {
		t.Fatalf("scrub moved checkpoint %+v, error %v", state, err)
	}
	if done, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, 1); err != nil || done.completed != 1 {
		t.Fatalf("resume after scrub %+v, error %v", done, err)
	}
	checkProjectChildRows(t, f, p)
}
