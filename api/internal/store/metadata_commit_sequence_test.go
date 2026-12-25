package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// The first writer holds its final shard read while two other writers
// commit and install in sequence. SQLite runs the same writes serially.
func TestMetadataCommitDelayedWriter(t *testing.T) {
	t.Run("confirmed", func(t *testing.T) { checkDelayedMetadataWriter(t, false) })
	t.Run("failed-check", func(t *testing.T) { checkDelayedMetadataWriter(t, true) })
}

func checkDelayedMetadataWriter(t *testing.T, failCheck bool) {
	f, view, ws := coldIncrementalFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	prepareMetadataShards(t, ctx, f.db, ws)
	base := view.metadataResidency.logical[ws].Stamp()
	var run func(int)
	var index, captures int
	overlap := f.dialect != "sqlite"
	checks := 0
	hooks := &commitHooks{
		beforeMetadataCheck: func(tx *sqlTx, stop context.CancelFunc) {
			checks++
			if failCheck && index == 0 {
				stop()
			}
		},
		metadataShard: func(*sqlTx, string) int { return []int{3, 11, 6}[index] },
		afterMetadataStamps: func(tx *sqlTx) {
			c := tx.metadataCommitStamps[ws]
			if c == nil || c.ready || index != captures {
				t.Fatal("unexpected capture order")
			}
			captures++
			want := base
			want.revision += int64(index + 1)
			if overlap && index != 0 {
				want.revision--
			}
			if c.value != want {
				t.Fatalf("writer %d captured %v, want %v", index, c.value, want)
			}
			if overlap && index == 0 {
				for i := 1; i <= 2; i++ {
					run(i)
					src := view.metadataResidency.logical[ws]
					if c.ready || src.Stamp() != want || src.behind.Load() || view.WorkspaceUnpublished(ws) {
						t.Fatalf("writer %d installed %v, want exact %v", i, src.Stamp(), want)
					}
					want.revision++
				}
			}
		},
	}
	prior := f.db.commitHooks.Swap(hooks)
	defer f.db.commitHooks.Store(prior)
	run = func(i int) {
		t.Helper()
		prev := index
		index = i
		defer func() { index = prev }()
		// The journal locks one catalog checkpoint per collection until
		// COMMIT. Only the two sequential writers may share a checkpoint.
		if i == 0 {
			renameMetadataRecord(t, ctx, view, ws, "apiKeys", "ci-key-0", true)
		} else {
			renameMetadataRecord(t, ctx, view, ws, "savedViews", fmt.Sprintf("ci-view-%d", i), true)
		}
	}
	run(0)
	if !overlap {
		run(1)
		run(2)
	}
	f.db.commitHooks.Store(prior)
	final, err := readMetadataStamp(ctx, f.db, ws)
	if err != nil || captures != 3 || final.revision != base.revision+3 {
		t.Fatal("expected three committed edits", final, err)
	}
	src := view.metadataResidency.logical[ws]
	if overlap && !view.WorkspaceUnpublished(ws) && !src.behind.Load() {
		t.Fatalf("delayed commit left an unmarked copy at %v, SQL at %v", src.Stamp(), final)
	}
	if overlap && (checks != 3 || !view.WorkspaceUnpublished(ws) || !src.behind.Load()) {
		t.Fatalf("checks=%d marked=%t behind=%t", checks, view.WorkspaceUnpublished(ws), src.behind.Load())
	}
	if err := view.RefreshUnpublishedWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	data := coldIncrementalAssertExact(t, f, view, ws, "delayed writer")
	if !slices.ContainsFunc(data.APIKeys, func(k domain.APIKey) bool { return k.ID == "ci-key-0" && k.Name == "Renamed" }) {
		t.Fatal("missing delayed edit")
	}
	for i := 1; i <= 2; i++ {
		id := fmt.Sprintf("ci-view-%d", i)
		found := false
		for _, v := range data.SavedViews {
			if v.ID == id && v.Name == "Renamed" {
				found = true
			}
		}
		if !found {
			t.Fatal("missing edit", id)
		}
	}
}
