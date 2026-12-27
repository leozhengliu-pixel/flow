package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

type coldLabelMissSnapshot struct {
	view  *SQLiteStore
	tx    *sqlTx
	known coldPublishKnown
	after *coldPublishState
	id    string
	cost  int
}

func coldLabelMissFixture(t *testing.T, badName bool) coldLabelMissSnapshot {
	t.Helper()
	f, view, projects := projectDeltaFixture(t, journalScaleDatabaseConfig(t), 12)
	ctx, ws, id := t.Context(), f.data.Workspace.URLKey, projects[0].ID
	known, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
	if !ok {
		t.Fatal("missing publication base")
	}
	t.Cleanup(known.source.Release)
	// Keep the previous version's empty label list so only the new row needs work.
	cache := newColdLabelUses(view, ws, known.state).cache
	cache.mu.Lock()
	cache.uses[id] = coldLabelUse{id: id, version: known.state.records["projects"][id].version}
	cache.mu.Unlock()
	if badName {
		write := projectFixtureTx(t, f)
		journalScalePut(t, write, ws, "projects", id, map[string]any{"id": id, "name": 1})
		if err := write.Commit(); err != nil {
			t.Fatal(err)
		}
	} else {
		projects[0].Name = "Changed"
		writeProjectFixture(t, f, projects[0])
	}
	tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	after, err := view.readColdPublishState(ctx, tx, ws)
	if err != nil {
		t.Fatal(err)
	}
	record := after.records["projects"][id]
	if record.version == known.state.records["projects"][id].version {
		t.Fatal("expected a new project version")
	}
	raw, err := view.readColdPublishRow(ctx, tx, ws, "projects", id, record, nil)
	if err != nil {
		t.Fatal(err)
	}
	budget := newMetadataHydrationBudget()
	before := budget.work
	if err := budget.consume(raw); err != nil {
		t.Fatal(err)
	}
	return coldLabelMissSnapshot{view, tx, known, after, id, before - budget.work}
}

func TestColdLabelMissChargeEqualsHitPlusOneDecode(t *testing.T) {
	f := coldLabelMissFixture(t, false)
	labels := newColdLabelUses(f.view, f.after.workspace, f.after)
	charge := func(miss bool) int {
		t.Helper()
		start := f.view.MetadataWorkUsedForTesting()
		budget := newMetadataHydrationBudget()
		labels.owner = &ResourceRead{store: f.view, rowBudget: &budget}
		defer labels.owner.Close()
		plan := &coldPublishPlan{rows: map[string]map[string]reflect.Value{}}
		patch := &coldProjectPatch{plan: plan, budget: newMetadataHydrationBudget()}
		defer patch.close()
		project, err := labels.use(t.Context(), f.tx, f.after, f.id, patch)
		if err != nil || project.ID != f.id || plan.rows["projects"][f.id].IsValid() != miss {
			t.Fatalf("miss=%t project=%q err=%v", miss, project.ID, err)
		}
		return f.view.MetadataWorkUsedForTesting() - start
	}
	miss, hit := charge(true), charge(false)
	if miss != hit+f.cost || hit != 0 {
		t.Fatalf("miss=%d hit=%d one decode=%d", miss, hit, f.cost)
	}
}

func TestColdLabelMissBudgetAfterSuccessErrorCancel(t *testing.T) {
	for _, outcome := range []string{"success", "error", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			f := coldLabelMissFixture(t, outcome == "error")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			start := f.view.MetadataWorkUsedForTesting()
			owner := &ResourceRead{store: f.view}
			defer owner.Close()
			key := snapshotRecoveryKey{workspace: f.after.workspace, stamp: f.after.stamp, normalize: true}
			if outcome == "cancel" {
				stop := func() {
					if used := f.view.MetadataWorkUsedForTesting(); used < start+(2<<20)+f.cost {
						t.Errorf("only %d bytes held before normalization", used-start)
					}
					cancel()
				}
				defer coldBeforeNormalize.Store(coldBeforeNormalize.Swap(&stop))
			}
			f.view.MetadataWorkPeakForTesting()
			err := owner.recoverDirectorySourceAlone(ctx, f.tx, nil, key)
			if peak := f.view.MetadataWorkPeakForTesting(); peak < start+(2<<20)+f.cost {
				t.Errorf("expected parser and decoded row, peak=%d", peak-start)
			}
			switch outcome {
			case "success":
				if err != nil || owner.source == nil || !owner.source.snapshotDerived || f.view.MetadataWorkUsedForTesting() != start+f.cost {
					t.Fatalf("expected one charged snapshot row, err=%v", err)
				}
			case "error":
				var bad *json.UnmarshalTypeError
				if !errors.As(err, &bad) {
					t.Fatalf("expected project decode error, got %v", err)
				}
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected canceled normalization, got %v", err)
				}
			}
			owner.Close()
			if used := f.view.MetadataWorkUsedForTesting(); used != start {
				t.Fatalf("work before=%d after=%d", start, used)
			}
		})
	}
}

func TestColdLabelMissTwoReaders(t *testing.T) {
	f := coldLabelMissFixture(t, false)
	ctx := t.Context()
	start := f.view.MetadataWorkUsedForTesting()
	key := snapshotRecoveryKey{workspace: f.after.workspace, stamp: f.after.stamp, normalize: true}
	flights := &f.view.metadataResidency.snapshotRecoveries
	flight, first := flights.join(key)
	waiter, second := flights.join(key)
	if !first || second || flight != waiter {
		t.Fatal("expected one shared recovery")
	}
	leader := &ResourceRead{store: f.view}
	defer leader.Close()
	if err := leader.leadSnapshotRecovery(ctx, f.tx, nil, key, flight); err != nil {
		t.Fatal(err)
	}
	shared := leader.source
	if got := f.view.MetadataWorkUsedForTesting() - start; got != f.cost || sourceRefs(shared) != 2 {
		t.Errorf("two readers hold %d bytes and %d references, want %d bytes and two references", got, sourceRefs(shared), f.cost)
	}
	leader.Close()
	source, _, err := flights.wait(ctx, waiter)
	if err != nil {
		t.Fatal(err)
	}
	reader := &ResourceRead{store: f.view, source: source}
	defer reader.Close()
	if source != shared || !source.snapshotDerived || source.Stamp() != f.after.stamp {
		t.Fatal("waiter did not receive the same derived snapshot")
	}
	if got := f.view.MetadataWorkUsedForTesting() - start; got != f.cost {
		t.Errorf("waiter holds %d bytes, want %d", got, f.cost)
	}
	reader.Close()
	if got := f.view.MetadataWorkUsedForTesting(); got != start {
		t.Errorf("work before=%d after=%d", start, got)
	}
}

func TestColdLabelMissFitsOneDecode(t *testing.T) {
	f := coldLabelMissFixture(t, false)
	release, err := f.view.HoldMetadataReadWorkForTesting(f.view.MetadataWorkReadRoomForTesting() - f.cost)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	start := f.view.MetadataWorkUsedForTesting()
	budget := newMetadataHydrationBudget()
	owner := &ResourceRead{store: f.view, rowBudget: &budget}
	defer owner.Close()
	changes := diffColdPublishStates(f.known.state, f.after)
	plan, err := f.view.planColdPublish(t.Context(), f.tx, f.after.workspace, f.known.source, f.known.state, f.after, changes, nil, owner)
	if err != nil {
		t.Fatal(err)
	}
	row := plan.rows["projects"][f.id]
	if !row.IsValid() || row.Interface().(domain.Project).Name != "Changed" || f.view.MetadataWorkUsedForTesting() != start+f.cost {
		t.Fatal("expected the updated project with one row charged")
	}
}
