package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectScopedSummaryParallelFence(t *testing.T) {
	for _, mode := range []string{"distinct", "same"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "distinct" && journalScaleDatabaseConfig(t).Driver == "sqlite" {
				t.Skip("needs two concurrent writers")
			}
			f, view, ws := coldIncrementalFixture(t)
			ids := [2]string{summaryProjectID, "ci-project-08"}
			if mode == "same" {
				ids[1] = ids[0]
			}
			values := [2]string{"parallel left", "parallel right"}
			var inputs [2][]string
			var results [2]error
			var entered [2]bool
			var locked [2]int
			var published atomic.Int32
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.Type == "project.updated" {
					published.Add(1)
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ready := make(chan struct{})
			var seen, projected atomic.Int32
			built := make(chan struct{})
			rendezvous := func() {
				if seen.Add(1) == 2 {
					close(ready)
				}
				select {
				case <-ready:
				case <-ctx.Done():
				}
			}
			var group sync.WaitGroup
			var inputsRead, checkpoints [2]int
			for i := range ids {
				group.Go(func() {
					c, tr := startMutationTrace(summaryEditContext(ctx, f.data.Viewer))
					c = WithSQLStatementArgsObserverForTesting(c, func(q string, args []any) {
						if mode == "distinct" && len(args) == 3 && args[1] == "projects" && args[2] == ids[i] && strings.Contains(q, "FROM workspace_metadata_records") && strings.Contains(q, "collection_order") && strings.Contains(q, "LENGTH(") {
							inputsRead[i]++
						}
						if mode == "distinct" && len(args) == 3 && args[2] == "projects" && strings.HasPrefix(q, "UPDATE metadata_catalog_collections SET revision=?") {
							checkpoints[i]++
							if inputsRead[i] != 1 {
								t.Error("catalog input must precede the checkpoint")
								cancel()
								return
							}
							// Neither transaction can finish projection while carrying the
							// other's checkpoint lock. Meet after both complete their inputs.
							if checkpoints[i] == 1 {
								if projected.Add(1) == 2 {
									close(built)
								}
								select {
								case <-built:
								case <-ctx.Done():
									t.Error("distinct catalog builds serialized")
								}
							}
						}

						if tr.holdsLock() {
							locked[i]++
						}
						if !entered[i] && strings.HasPrefix(q, "UPDATE workspace_metadata_records SET data=") {
							entered[i] = true
							if mode == "distinct" {
								rendezvous()
							}
						}
					})
					scope := MetadataRecordScope{Write: []RecordKey{{"projects", ids[i]}}}
					ok, err := view.TryProjectSummary(c, ws, f.data.Workspace.ID, ids[i], domain.ProjectMutationInput{Summary: &values[i]}, scope, func(b *domain.Bootstrap) error {
						if len(b.Projects) != 1 || b.Projects[0].ID != ids[i] {
							return errors.New("wrong selection")
						}
						p := &b.Projects[0]
						inputs[i] = append(inputs[i], p.Summary)
						if mode == "same" && len(inputs[i]) == 1 {
							rendezvous()
						}
						p.Summary = values[i]
						p.UpdatedAt = time.Now().UTC()
						return nil
					})
					if !ok && err == nil {
						err = errors.New("summary path declined")
					}
					results[i] = err
					if err != nil {
						cancel()
					}
				})
			}
			group.Wait()
			t.Logf("arrivals=%d callbacks=%d/%d SQL under writeMu=%v published=%d", seen.Load(), len(inputs[0]), len(inputs[1]), locked, published.Load())
			if results[0] != nil || results[1] != nil || seen.Load() != 2 || !entered[0] || !entered[1] || locked != [2]int{} || published.Load() != 2 {
				t.Fatalf("results=%v entered=%v", results, entered)
			}
			if mode == "distinct" {
				t.Logf("parallel catalog inputs=%v checkpoints=%v", inputsRead, checkpoints)
				if inputsRead != [2]int{1, 1} || checkpoints != [2]int{1, 1} || projected.Load() != 2 {
					t.Fatal("did not reach both checkpoints independently")
				}
			}
			if mode == "same" {
				got := documentPointStoredProject(t, f, ids[0]).Summary
				last := 0
				if got == values[1] {
					last = 1
				}
				if got != values[last] || inputs[0][0] != inputs[1][0] || len(inputs[last]) < 2 || inputs[last][len(inputs[last])-1] != values[1-last] {
					t.Fatal("stale same-project overwrite")
				}
			} else {
				for i, id := range ids {
					if documentPointStoredProject(t, f, id).Summary != values[i] {
						t.Fatal("lost project edit")
					}
				}
			}
			var events int
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id IN (?,?)", f.data.Workspace.ID, ids[0], ids[1]).Scan(&events); err != nil || events != 2 {
				t.Fatalf("events=%d err=%v", events, err)
			}
			if err := view.RefreshInstalledMetadataSource(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			coldIncrementalAssertExact(t, f, view, ws, "after two transactions")
		})
	}
}
