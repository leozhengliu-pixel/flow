package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestInitiativeProjectSplitLinks(t *testing.T) {
	f, _, ws := summaryCompactFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	const compact, embedded = "ci-project-02", "ci-project-10"
	// Both rows are in a single link batch, on opposite sides of the
	// compaction checkpoint. Avoid rows with escaped legacy member names.
	for _, phase := range []int{projectSplitCompact, projectSplitComplete} {
		if phase == projectSplitComplete {
			pass, err := f.runProjectCompactPass(ctx, ws, w.ID, 64, time.Millisecond)
			if err != nil || !pass.exhausted {
				t.Fatalf("compact remaining parents: %+v %v", pass, err)
			}
			splitDetailCompactPhase(t, f, phase)
		}
		view := coldIncrementalReloadedView(t, f, ws)
		base, reason := view.captureColdPublishBase(ctx, ws)
		if base == nil {
			t.Fatal(reason)
		}
		defer base.release()
		facade := &SQLiteStore{coldWrite: &coldFullWrite{source: base.source, publishBase: base}}
		var before, after []domain.Project
		var raw, want [][]byte
		for _, id := range []string{compact, embedded} {
			data := projectCompactData(t, f, id)
			if bytes.Contains(data, []byte(projectSplitCompactKey)) != (id == compact || phase == projectSplitComplete) {
				t.Fatalf("unexpected parent shape for %s", id)
			}
			var p domain.Project
			if err := json.Unmarshal(data, &p); err != nil {
				t.Fatal(err)
			}
			before = append(before, p)
			old, _ := json.Marshal(p.Initiatives)
			p.Initiatives = []string{"ci-initiative-0"}
			if phase == projectSplitComplete {
				p.Initiatives = nil
			}
			after = append(after, p)
			next, _ := json.Marshal(p.Initiatives)
			raw = append(raw, data)
			want = append(want, bytes.Replace(data, []byte(`,"initiatives":`+string(old)+`,`), []byte(`,"initiatives":`+string(next)+`,`), 1))
		}
		if phase == projectSplitCompact {
			for _, tc := range []struct {
				phase      int
				checkpoint string
			}{{phase, embedded}, {projectSplitComplete, ""}, {projectSplitEmbedded, ""}} {
				tx := projectSplitTx(t, f)
				if _, err := tx.ExecContext(ctx, "UPDATE project_split_state SET phase=?,checkpoint=? WHERE workspace_id=?", tc.phase, tc.checkpoint, w.ID); err != nil {
					t.Fatal(err)
				}
				if ok, err := facade.writeInitiativeProjectLinks(ctx, tx, ws, before, after); ok || !errors.Is(err, errProjectChildRows) {
					t.Fatalf("invalid phase %d checkpoint %q accepted: patched=%t err=%v", tc.phase, tc.checkpoint, ok, err)
				}
				if err := tx.Commit(); !errors.Is(err, errProjectChildRows) {
					t.Fatalf("invalid phase committed: %v", err)
				}
				for i, p := range before {
					if !bytes.Equal(raw[i], projectCompactData(t, f, p.ID)) {
						t.Fatal("partial link batch survived rollback")
					}
				}
			}
		}
		head := scaleHead(t, f)
		tx := projectSplitTx(t, f)
		if ok, err := facade.writeInitiativeProjectLinks(ctx, tx, ws, before, after); err != nil || !ok || tx.projectSplit == nil || tx.projectSplit.phase != phase {
			t.Fatalf("phase %d patch=%t pin=%+v err=%v", phase, ok, tx.projectSplit, err)
		}
		if tx.dialect != "sqlite" {
			probe := projectSplitTx(t, f)
			_, err := queryProjectSplitState(ctx, probe, w.ID, " FOR UPDATE NOWAIT")
			if !databaseLockWait(err) && DatabaseErrorCode(err) != "mysql_3572" {
				t.Fatalf("phase not protected: %v", err)
			}
			if err := probe.Rollback(); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		page, err := f.ReadCommittedChanges(ctx, w.ID, head, 4, MetadataRecordPageMaxBytes)
		if err != nil || page.ResyncRequired || page.HasMore || len(page.Transactions) != 1 || len(page.Transactions[0].Records) != 2 || len(page.Transactions[0].Invalidations) != 0 {
			t.Fatalf("unexpected journal page %+v: %v", page, err)
		}
		for i, p := range after {
			if bytes.Equal(raw[i], want[i]) || !bytes.Equal(want[i], projectCompactData(t, f, p.ID)) {
				t.Fatalf("incorrect patch for %s", p.ID)
			}
		}
	}
}

func TestInitiativeProjectSplitReceipt(t *testing.T) {
	state := func(version int64) *coldPublishState {
		return &coldPublishState{records: map[string]map[string]coldPublishRecord{"projects": {"p": {version: version}}}}
	}
	links := initiativeProjectLinks{"p": {ids: []string{"initiative"}}}
	change := &coldPublishChange{keys: []string{"p"}}
	if !links.matches(change, state(1), state(2)) {
		t.Fatal("lost single-write receipt")
	}
	if links.matches(change, state(1), state(3)) {
		t.Fatal("second increment may be a later peer archive")
	}
}
