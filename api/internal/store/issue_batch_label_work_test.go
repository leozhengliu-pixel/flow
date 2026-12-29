package store

import (
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueBatchLabelMixedResultOrder(t *testing.T) {
	view := scaleHotLogoStore(t, nil)
	shared := []domain.IssueLabel{{ID: "area", Description: strings.Repeat("x", 4096)}}
	unchanged := slices.Clone(shared)
	work := func(a, b, c []domain.IssueLabel) int {
		t.Helper()
		rows := []domain.Issue{{ID: "a", Labels: a}, {ID: "b", Labels: b}, {ID: "c", Labels: c}}
		var release func()
		ctx := WithMetadataOutputOwner(t.Context(), func(close func()) bool { release = close; return true })
		if err := view.KeepIssueResults(ctx, rows, nil); err != nil {
			t.Fatal(err)
		}
		defer release()
		if &rows[0].Labels[0] != &a[0] || &rows[1].Labels[0] != &b[0] || &rows[2].Labels[0] != &c[0] {
			t.Fatal("metering changed the returned views")
		}
		return view.MetadataWorkUsedForTesting()
	}
	first := work(unchanged, shared, shared)
	last := work(shared, shared, unchanged)
	distinct := work(unchanged, shared, slices.Clone(shared))
	if first != last || last >= distinct {
		t.Fatalf("unchanged issue first %d, last %d, all distinct %d", first, last, distinct)
	}
	wide := append(slices.Clone(shared), domain.IssueLabel{})
	if got := work(wide[:1], wide[:1:1], wide[:1]); got != last {
		t.Fatalf("different capacities charged %d, want %d", got, last)
	}
}
