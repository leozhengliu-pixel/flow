package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitRebaseRows(t *testing.T) {
	for _, mode := range []string{"mixed", "compact", "complete", "scoped", "same-length", "rollback", "conflict", "insert"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			base := domain.Project{ID: "rebase", TeamIDs: []string{"team"}, Name: "initial", Comments: []domain.Comment{{ID: "comment", Body: "alpha"}}, Milestones: []domain.ProjectMilestone{{ID: "mile", Name: "one"}}}
			peer, ours := base, base
			peer.Comments = []domain.Comment{{ID: "comment", Body: "bravo"}}
			ours.Milestones = []domain.ProjectMilestone{{ID: "mile", Name: "two"}}
			var initial []domain.Project
			if mode != "insert" {
				initial = []domain.Project{peer}
			}
			f := projectCompactFixture(t, initial...)
			ws := f.data.Workspace.URLKey
			phase := projectSplitCompact
			if mode != "insert" && mode != "mixed" {
				splitDetailCompactOne(t, f)
			}
			if mode == "complete" {
				phase = projectSplitComplete
				splitDetailCompactPhase(t, f, phase)
			}
			var rawBefore []byte
			if mode != "insert" {
				rawBefore = projectCompactData(t, f, base.ID)
			}
			head := scaleHead(t, f)
			old := splitWriteRecord(t, base).data
			want := ours
			want.Comments = peer.Comments
			if mode == "insert" {
				old = nil
				want = ours
			}
			if mode == "conflict" {
				ours.Comments = []domain.Comment{{ID: "comment", Body: "other"}}
			}
			changes := []metadataRecordChange{{field: "projects", key: base.ID, base: old, raw: splitWriteRecord(t, ours).data, insert: mode == "insert"}}
			tx := projectSplitTx(t, f)
			var err error
			if mode == "scoped" {
				err = scaleWriteChanges(ctx, tx, ws, newIssueReferences(f.data), changes)
			} else {
				if tx.dialect != "sqlite" {
					tx.journalCatalogInputs = map[recordJournalDirty]recordJournalCatalogInput{}
				}
				err = writeMetadataRecordChanges(ctx, tx, ws, newIssueReferences(f.data), changes)
			}
			if mode == "conflict" {
				var conflict *metadataConflictError
				if !errors.As(err, &conflict) {
					t.Fatalf("expected same child conflict: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if mode == "rollback" || mode == "conflict" {
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(rawBefore, projectCompactData(t, f, base.ID)) || scaleHead(t, f) != head {
					t.Fatal("rollback changed parent or journal")
				}
				checkProjectChildRows(t, f, peer)
				assertMilestoneRows(t, f, peer)
				return
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if !changes[0].merged && mode != "insert" {
				t.Fatal("peer comment omitted from merged image")
			}
			after := projectCompactData(t, f, base.ID)
			if !bytes.Contains(after, []byte(projectSplitCompactKey)) || bytes.Contains(after, []byte("comment")) {
				t.Fatal("non-compact stored row")
			}
			if mode == "same-length" && (len(after) != len(rawBefore) || bytes.Equal(after, rawBefore) || head == scaleHead(t, f)) {
				t.Fatal("same-length child edit did not advance parent")
			}
			var n int
			var version string
			if err := f.db.QueryRowContext(ctx, "SELECT body_bytes,version FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?", ws, base.ID).Scan(&n, &version); err != nil || n != len(after) || version != metadataFingerprint(after) {
				t.Fatalf("physical catalog mismatch: %d vs %d, err=%v", n, len(after), err)
			}
			checkProjectChildRows(t, f, want)
			assertMilestoneRows(t, f, want)
			tx = projectSplitTx(t, f)
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			var expanded bytes.Buffer
			if err := owner.writeExpandedProject(ctx, tx, ws, base.ID, phase, &expanded); err != nil {
				t.Fatal(err)
			}
			for _, raw := range [][]byte{expanded.Bytes(), changes[0].raw} {
				var got domain.Project
				if err := json.Unmarshal(raw, &got); err != nil || !reflect.DeepEqual(got.Comments, want.Comments) || !reflect.DeepEqual(got.Milestones, want.Milestones) {
					t.Fatalf("logical children mismatch: %v", err)
				}
			}
		})
	}
}

func TestProjectSplitRebaseInsertRace(t *testing.T) {
	for _, mode := range []string{"scoped", "team"} {
		t.Run(mode, func(t *testing.T) {
			f := projectCompactFixture(t)
			ctx, ws := t.Context(), f.data.Workspace.URLKey
			p := domain.Project{ID: "race", TeamIDs: []string{"team"}}
			peer := p
			peer.Name = "peer"
			tx := projectSplitTx(t, f)
			injected := false
			observed := WithSQLStatementObserver(ctx, func(q string) {
				if !injected && strings.HasPrefix(q, "SELECT collection_order") {
					injected = true
					if err := writeMetadataRecordRow(ctx, tx, ws, metadataRecordKey{"projects", p.ID}, splitWriteRecord(t, peer), nil); err != nil {
						t.Fatal(err)
					}
				}
			})
			changes := []metadataRecordChange{{field: "projects", key: p.ID, raw: splitWriteRecord(t, p).data, insert: true}}
			write := writeMetadataRecordChanges
			if mode == "scoped" {
				write = scaleWriteChanges
			}
			err := write(observed, tx, ws, newIssueReferences(f.data), changes)
			if !injected || !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("injection=%v conflict=%v", injected, err)
			}
			if err := tx.Commit(); !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("conflicting insert committed: %v", err)
			}
		})
	}
}

func TestProjectSplitRebaseBudget(t *testing.T) {
	ctx := t.Context()
	p := domain.Project{ID: "budget", TeamIDs: []string{"team"}, Comments: []domain.Comment{{ID: "comment", Body: strings.Repeat("abc", 32000)}}}
	f := projectCompactFixture(t, p)
	ws := f.data.Workspace.URLKey
	splitDetailCompactOne(t, f)
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	budget := view.metadataResidency.work
	limit := budget.limit
	defer func() { budget.limit = limit }()
	for _, small := range []bool{false, true} {
		budget.limit = limit
		if small {
			budget.limit = 8 << 20
		}
		owner := &ResourceRead{store: view}
		tx := projectSplitTx(t, f)
		before := view.MetadataWorkUsedForTesting()
		got, err := lockMetadataRecords(withLegacyMetadataDeltaReadBudget(ctx, owner), tx, ws, "projects", []string{p.ID})
		owner.Close()
		if e := tx.Rollback(); e != nil {
			t.Fatal(e)
		}
		if view.MetadataWorkUsedForTesting() != before {
			t.Fatal("leaked merge image work")
		}
		if small {
			if !errors.Is(err, ErrMetadataWorkBudget) || got != nil {
				t.Fatalf("undercharged children: %v", err)
			}
			continue
		}
		if err != nil || !bytes.Contains(got[p.ID], []byte(p.Comments[0].Body)) {
			t.Fatalf("missing child in locked row: %v", err)
		}
	}
}

func TestProjectSplitRebaseLostState(t *testing.T) {
	ctx := t.Context()
	p := domain.Project{ID: "lost", TeamIDs: []string{"team"}, Comments: []domain.Comment{{ID: "comment", Body: "retained"}}}
	f := projectCompactFixture(t, p)
	ws := f.data.Workspace.URLKey
	splitDetailCompactOne(t, f)
	before := projectCompactData(t, f, p.ID)
	if _, err := f.db.ExecContext(ctx, "DELETE FROM project_split_state WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	ours := p
	ours.Name = "edited"
	changes := []metadataRecordChange{{field: "projects", key: p.ID, base: splitWriteRecord(t, p).data, raw: splitWriteRecord(t, ours).data}}
	tx := projectSplitTx(t, f)
	if err := writeMetadataRecordChanges(ctx, tx, ws, newIssueReferences(f.data), changes); !errors.Is(err, errProjectChildRows) {
		t.Fatalf("missing phase accepted: %v", err)
	}
	if err := tx.Commit(); !errors.Is(err, errProjectChildRows) {
		t.Fatalf("committed after lost phase: %v", err)
	}
	if !bytes.Equal(before, projectCompactData(t, f, p.ID)) {
		t.Fatal("parent changed after lost phase")
	}
	checkProjectChildRows(t, f, p)
}
