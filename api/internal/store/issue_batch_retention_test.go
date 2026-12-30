package store

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueBatchConflictReferenceWork(t *testing.T) {
	f, src := scaleIssuePersistenceFixture(t, nil, nil)
	ws := f.data.Workspace.URLKey
	normalizeIssueRecord(&src)
	src.Labels = make([]domain.IssueLabel, 16)
	for i := range src.Labels {
		id := fmt.Sprintf("area-%02d", i)
		src.Labels[i] = domain.IssueLabel{ID: id, Name: id}
	}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.label_descriptions", "", nil, func(d *domain.Bootstrap) error {
		for _, label := range src.Labels {
			label.Description = strings.Repeat(label.ID+".", 128)
			d.Labels = append(d.Labels, label)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := scaleIssuePersistenceView(t, f, true, false)
	ctx := scaleResourceOutputContext(t)
	conflict := &IssueBatchConflict{Current: []domain.Issue{src}, StaleIDs: []string{src.ID}}
	base := view.MetadataWorkUsedForTesting()
	if err := view.KeepIssueResults(ctx, conflict.Current, nil); err != nil {
		t.Fatal(err)
	}
	if err := conflict.ResolveReferences(ctx, view, ws); err != nil {
		t.Fatal(err)
	}
	held := 0
	for _, label := range conflict.Current[0].Labels {
		held += len(label.Description)
	}
	if held != 16*1024 {
		t.Fatalf("refreshed label descriptions occupy %d bytes", held)
	}
	if charged := view.MetadataWorkUsedForTesting() - base; charged < held {
		t.Fatalf("descriptions alone hold %d bytes, result charged %d", held, charged)
	}
}

func TestIssueBatchRecipientCoverage(t *testing.T) {
	f, view, src, _ := issueBatchTargetFixture(t)
	priority := 2
	err := runIssueBatchTarget(t, view, f.data.Workspace.URLKey, src.ID, domain.IssueUpdateInput{Priority: &priority}, func(data *domain.Bootstrap) error {
		data.IssueReaders(data.Issues[0], []domain.User{{ID: "outside-selected-keys"}})
		return ErrNoMutation
	})
	if !errors.Is(err, ErrBoundedMetadataCoverage) {
		t.Fatalf("recipient outside the batch inputs returned %v", err)
	}
}

func TestIssueBatchLabelResultOwnership(t *testing.T) {
	view := scaleHotLogoStore(t, nil)
	labels := []domain.IssueLabel{{ID: "one"}, {ID: "two", Description: strings.Repeat("b", 1024)}}
	for _, tc := range []struct {
		name   string
		second []domain.IssueLabel
		shared bool
	}{
		{"shared", labels, true},
		{"equal-copy", slices.Clone(labels), false},
		{"longer", labels, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues := []domain.Issue{{ID: "first", Labels: labels}, {ID: "second", Labels: tc.second}}
			if tc.name == "longer" {
				issues[0].Labels = labels[:1]
			}
			metered := slices.Clone(issues)
			if tc.shared {
				metered[1].Labels = nil
			}
			work, err := metadataAggregateNativeCost(t.Context(), reflect.ValueOf(metered), 0)
			if err != nil {
				t.Fatal(err)
			}
			sidecar, err := metadataAggregateNativeCost(t.Context(), reflect.ValueOf([]domain.IssueVersion(nil)), 0)
			if err != nil {
				t.Fatal(err)
			}
			var release func()
			ctx := WithMetadataOutputOwner(t.Context(), func(close func()) bool { release = close; return true })
			if err := view.KeepIssueResults(ctx, issues, nil); err != nil {
				t.Fatal(err)
			}
			if got, want := view.MetadataWorkUsedForTesting(), int(work+sidecar)+4096; got != want {
				t.Errorf("result work %d, want %d", got, want)
			}
			release()
			if view.MetadataWorkUsedForTesting() != 0 || len(issues[1].Labels) != 2 || &issues[1].Labels[0] != &tc.second[0] {
				t.Fatal("result labels changed or work retained")
			}
		})
	}
}

func TestIssueBatchReceiptAfterDeletion(t *testing.T) {
	f, view := groupActivityFixture(t)
	ws := f.data.Workspace.URLKey
	labels := make([]domain.IssueLabel, 640)
	for i := range labels {
		labels[i].ID = fmt.Sprintf("area-%04d", i)
	}
	rows := make([]domain.Issue, 128)
	for i := range rows {
		rows[i] = domain.Issue{ID: fmt.Sprintf("issue-%d", i), Labels: labels}
	}
	ctx := scaleResourceOutputContext(t)
	base := view.MetadataWorkUsedForTesting()
	if err := view.KeepIssueResults(ctx, rows, nil); err != nil {
		t.Fatal(err)
	}
	// A deletion commits between the batch result reservation and receipt projection.
	id := labels[0].ID
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO issue_label_tombstones(workspace_key,label_id,first_label_value,suggested_field) VALUES(?,?,?,?)", ws, id, indexKey(id), indexKey("suggestedLabel:"+id)); err != nil {
		t.Fatal(err)
	}
	if err := view.HideDeletedIssueLabels(ctx, ws, rows); err != nil {
		t.Fatal(err)
	}
	arrays := map[*domain.IssueLabel]bool{}
	one, err := metadataAggregateNativeCost(t.Context(), reflect.ValueOf(labels[1:]), 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if !slices.Equal(row.Labels, labels[1:]) || labels[0].ID != id {
			t.Fatal("incorrect live labels")
		}
		arrays[&row.Labels[0]] = true
	}
	cost := one * uint64(len(arrays))
	if held := view.MetadataWorkUsedForTesting() - base; cost > uint64(held) {
		t.Fatalf("%d projected arrays cost %d work bytes, result owner holds %d", len(arrays), cost, held)
	}
}
