package store

import (
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func TestScaleReviewListCollectionOrder(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	if err := f.MutateWorkspace(WithMetadataFields(ctx, "reviews"), workspace, "test.review_list_order", "", nil, func(data *domain.Bootstrap) error {
		data.Reviews = []domain.CodeReview{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE workspace_metadata_records SET collection_order=-1 WHERE workspace_key=? AND field='reviews' AND record_key IN ('a','b','c')`, workspace); err != nil {
		t.Fatal(err)
	}
	want := []string{"a", "b", "c", "d"}
	var ids []string
	cursor := ""
	for range len(want) {
		page, err := f.ReviewListPage(ctx, workspace, "", nil, true, 1, cursor)
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("page %d read %d reviews, err = %v", len(ids)+1, len(page.Items), err)
		}
		ids = append(ids, page.Items[0].ID)
		cursor = page.NextCursor
		if cursor == "" {
			break
		}
	}
	if !slices.Equal(ids, want) || cursor != "" {
		t.Fatalf("ordered reviews = %v, want %v and end of collection", ids, want)
	}
}
