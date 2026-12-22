package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitCutoverLossless(t *testing.T) {
	for _, field := range []string{"comments", "descriptionRevisions", "milestones", "progressHistory"} {
		t.Run(field, func(t *testing.T) {
			p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "comment"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "revision"}}, Milestones: []domain.ProjectMilestone{{ID: "milestone"}}, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Value: 7}}}
			f := verifiedProjectFixture(t, p)
			ctx, w := t.Context(), f.data.Workspace
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			prefix := []byte(`"` + field + `":[{`)
			if bytes.Count(raw, prefix) != 1 {
				t.Fatal("missing fixture field")
			}
			put := func(payload []byte) {
				t.Helper()
				tx := projectSplitTx(t, f)
				journalScalePut(t, tx, w.URLKey, "projects", p.ID, json.RawMessage(payload))
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			put(bytes.Replace(raw, prefix, append(bytes.Clone(prefix), []byte(`"future":null,`)...), 1))
			state, err := readProjectSplitState(ctx, f.db, w.ID)
			if err != nil || state.phase != projectSplitBackfill {
				t.Fatal("missing backfill checkpoint", err)
			}
			head := scaleHead(t, f)
			if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); err != nil {
				t.Fatalf("typed control: %v", err)
			}
			if err := f.verifyProjectSplitExact(ctx, w.URLKey, w.ID, p.ID); !errors.Is(err, errProjectSplitMismatch) {
				t.Fatalf("exact control: %v", err)
			}
			d := &testProjectDeployment{id: w.ID}
			err = f.switchProjectSplitReads(ctx, w.URLKey, w.ID, d)
			if err == nil {
				t.Fatal("cutover accepted lossy child")
			}
			if !errors.Is(err, errProjectSplitMismatch) || d.held || d.released != 1 {
				t.Fatalf("deployment hold=%+v error=%v", d, err)
			}
			if got, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || got != state || scaleHead(t, f) != head {
				t.Fatalf("failed switch advanced state %+v error=%v", got, err)
			}
			put(raw)
			repaired := scaleHead(t, f)
			if err := f.switchProjectSplitReads(ctx, w.URLKey, w.ID, d); err != nil || d.held || d.released != 2 {
				t.Fatalf("repaired switch hold=%+v error=%v", d, err)
			}
			if got, err := readProjectSplitState(ctx, f.db, w.ID); err != nil || got != (projectSplitState{phase: projectSplitReadRows}) || scaleHead(t, f) != repaired {
				t.Fatalf("repaired state %+v error=%v", got, err)
			}
		})
	}
}
