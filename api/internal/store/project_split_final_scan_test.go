package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitFinalScan(t *testing.T) {
	p := domain.Project{ID: "parent", TeamIDs: []string{"team"}, Comments: []domain.Comment{{ID: "c", Body: "body"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r", Description: "earlier"}}, Milestones: []domain.ProjectMilestone{{ID: "m"}}, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 7}}}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	splitDetailCompactPhase(t, f, projectSplitReadRows)
	defer f.db.SetMaxOpenConns(f.db.Stats().MaxOpenConnections)
	f.db.SetMaxOpenConns(1)
	for _, from := range []int{projectSplitReadRows, projectSplitCompact} {
		c := ProjectSplitChange{w.URLKey, w.ID, from, from + 1}
		d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: c}
		if from == projectSplitCompact {
			if err := f.switchProjectSplitFinal(ctx, c, d); !errors.Is(err, errProjectSplitMismatch) || d.held || d.releases != 1 {
				t.Fatalf("legacy accepted before compact pass: %v hold=%+v", err, d)
			}
			splitDetailCompactOne(t, f)
		}
		if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("phase-2 diagnostic accepted %d: %v", from, err)
		}
		head := scaleHead(t, f)
		reads := 0
		check := WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "SELECT head,pruned FROM workspace_record_journal_heads") {
				reads++
			}
			if strings.Contains(q, "FOR SHARE") || strings.Contains(q, "FOR UPDATE") || strings.HasPrefix(q, "UPDATE ") || strings.HasPrefix(q, "INSERT ") || strings.HasPrefix(q, "DELETE ") {
				t.Fatal("diagnostic took a write fence")
			}
		})
		if err := f.verifyProjectSplitFinal(check, c); err != nil || reads != 7 {
			t.Fatalf("phase %d snapshots=%d err=%v", from, reads, err)
		}
		if err := f.switchProjectSplitFinal(ctx, c, nil); !errors.Is(err, ErrMetadataRecordQuery) {
			t.Fatalf("missing deployment: %v", err)
		}
		writes := 0
		held := WithSQLStatementObserver(ctx, func(q string) {
			if !d.held {
				t.Fatal("scan outside deployment hold")
			}
			if strings.HasPrefix(q, "UPDATE project_split_state SET phase=?") {
				writes++
			}
		})
		releases := d.releases
		if err := f.switchProjectSplitFinal(held, c, d); err != nil || writes != 1 || d.held || d.releases != releases+1 {
			t.Fatalf("phase %d writes=%d hold=%+v err=%v", from, writes, d, err)
		}
		if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state != (projectSplitState{phase: c.To}) || scaleHead(t, f) != head {
			t.Fatalf("unexpected phase change: %+v %v", state, err)
		}
		if err := f.switchProjectSplitFinal(ctx, c, d); !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("duplicate switch: %v", err)
		}
	}
}

func TestProjectSplitFinalScanReject(t *testing.T) {
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "one", Body: "old"}}}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	splitDetailCompactPhase(t, f, projectSplitReadRows)
	before := projectCompactData(t, f, p.ID)
	put := func(raw []byte) {
		t.Helper()
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, w.URLKey, "projects", p.ID, json.RawMessage(raw))
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	reject := func(from int) {
		t.Helper()
		c := ProjectSplitChange{w.URLKey, w.ID, from, from + 1}
		d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: c}
		state, err := readProjectSplitState(ctx, f.db, w.ID)
		if err != nil {
			t.Fatal(err)
		}
		head := scaleHead(t, f)
		if err := f.switchProjectSplitFinal(ctx, c, d); err == nil || d.held || d.releases != 1 {
			t.Fatalf("phase %d accepted invalid parent: hold=%+v err=%v", from, d, err)
		}
		if got, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || got != state || head != scaleHead(t, f) {
			t.Fatalf("failed switch mutated state %+v err=%v", got, err)
		}
	}
	for _, tc := range [][2]string{{`"teamIds":null,`, ""}, {`"id":"p"`, `"id":"p","descriptionOmitted":true`}, {`"body":"old"`, `"body":"new"`}, {`"body":"old"`, `"body":"old","extra":1`}} {
		raw := strings.Replace(string(before), tc[0], tc[1], 1)
		if raw == string(before) {
			t.Fatal("fixture did not change")
		}
		put([]byte(raw))
		reject(projectSplitReadRows)
	}
	put(before)
	splitDetailCompactPhase(t, f, projectSplitCompact)
	splitDetailCompactOne(t, f)
	compact := projectCompactData(t, f, p.ID)
	// A stale checkpoint cannot authorize a legacy row even if its
	// independent rows match and the codec could compact it.
	put(before)
	reject(projectSplitCompact)
	put(compact)
	splitDetailCompactPhase(t, f, projectSplitReadRows)
	reject(projectSplitReadRows)
	splitDetailCompactPhase(t, f, projectSplitCompact)
	reject(projectSplitCompact) // compact row ahead of cursor
	if _, err := f.db.ExecContext(ctx, "UPDATE project_split_state SET checkpoint=? WHERE workspace_id=?", p.ID, w.ID); err != nil {
		t.Fatal(err)
	}
	c := ProjectSplitChange{w.URLKey, w.ID, projectSplitCompact, projectSplitComplete}
	if err := f.verifyProjectSplitFinal(ctx, c); err != nil {
		t.Fatal(err)
	}
	tx := projectSplitTx(t, f)
	if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, nil, &domain.Project{ID: "orphan"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	reject(projectSplitCompact)
	tx = projectSplitTx(t, f)
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=?", w.URLKey, projectCommentKind, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Expansion itself must fail before the last reverse scan.
	snapshots := 0
	probe := WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "SELECT head,pruned FROM workspace_record_journal_heads") {
			snapshots++
		}
	})
	if err := f.verifyProjectSplitFinal(probe, c); err == nil || snapshots != 2 {
		t.Fatalf("missing comment: snapshots=%d err=%v", snapshots, err)
	}
}

func TestProjectSplitFinalScanOversized(t *testing.T) {
	p := domain.Project{ID: "p", Description: strings.Repeat("x", projectSplitBatchBytes)}
	f := projectBackfillFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	if _, err := f.backfillLargeProjectSplit(ctx, w.URLKey, w.ID); err != nil {
		t.Fatal(err)
	}
	splitDetailCompactPhase(t, f, projectSplitReadRows)
	c := ProjectSplitChange{w.URLKey, w.ID, projectSplitReadRows, projectSplitCompact}
	if err := f.verifyProjectSplitFinal(ctx, c); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatalf("oversized compact output: %v", err)
	}
}

func TestProjectSplitFinalScanLateChange(t *testing.T) {
	p := domain.Project{ID: "p", Summary: "old"}
	f := projectCompactFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	splitDetailCompactOne(t, f)
	c := ProjectSplitChange{w.URLKey, w.ID, projectSplitCompact, projectSplitComplete}
	d := &phaseDeploymentProbe{pool: f.SQLiteStore, change: c}
	original := string(projectCompactData(t, f, p.ID))
	replaced := strings.Replace(original, `"old"`, `"new"`, 1)
	if replaced == original {
		t.Fatal("expected equal-size summary change")
	}
	for _, action := range []string{"head", "cursor", "cancel"} {
		trigger := "SELECT phase,checkpoint FROM project_split_state WHERE workspace_id=? FOR UPDATE NOWAIT"
		if f.dialect == "sqlite" {
			trigger = "UPDATE project_split_state SET phase=phase"
		}
		if action == "cancel" {
			trigger = "UPDATE project_split_state SET phase=?"
		}
		injected := false
		run, cancel := context.WithCancel(ctx)
		probe := WithSQLStatementObserver(run, func(q string) {
			if injected || !strings.HasPrefix(q, trigger) {
				return
			}
			injected = true
			if action == "cancel" {
				cancel()
				return
			}
			tx := projectSplitTx(t, f)
			if action == "cursor" {
				if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{projectSplitCompact, p.ID}, projectSplitState{projectSplitCompact, "q"}); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := tx.lockProjectSplitState(ctx, w.ID); err != nil {
					t.Fatal(err)
				}
				journalScalePut(t, tx, w.URLKey, "projects", p.ID, json.RawMessage(replaced))
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		})
		err := f.switchProjectSplitFinal(probe, c, d)
		cancel()
		if err == nil || !injected || d.held {
			t.Fatalf("%s injected=%t held=%t err=%v", action, injected, d.held, err)
		}
		if action != "cancel" && !errors.Is(err, ErrConcurrentWrite) && !errors.Is(err, ErrRecordJournalCoverage) {
			t.Fatalf("%s conflict: %v", action, err)
		}
		if state, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || state.phase != projectSplitCompact {
			t.Fatalf("%s %+v: %v", action, state, err)
		}
	}
}
