package store

import (
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestColdIncrementalInitiativeLabelInputs(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	check := func(name string, rebuilds int64, edit func(*domain.Bootstrap)) {
		t.Helper()
		plans := ColdPublishFieldPlansForTesting()
		inc, full, _ := ColdPublishCountsForTesting()
		// Count the point reads of project bodies for label counts, excluding
		// the journal's scan of keys and versions.
		reads := 0
		ctx := WithSQLStatementArgsObserverForTesting(WithColdWork(t.Context(), "workspace fixture"), func(query string, args []any) {
			if len(args) == 4 && args[2] == "projects" && strings.Contains(query, "ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?") {
				reads++
			}
		})
		if err := view.coldLegacyMutation(ctx, workspace, "initiative.updated", nil, func(data *domain.Bootstrap) (string, error) {
			edit(data)
			return "", nil
		}); err != nil {
			t.Fatal(name, err)
		}
		next, reloads, _ := ColdPublishCountsForTesting()
		if next-inc != 1 || reloads != full {
			t.Fatalf("%s: incremental=%d full=%d", name, next-inc, reloads-full)
		}
		after := ColdPublishFieldPlansForTesting()
		for _, field := range []string{"labels", "issues"} {
			if n := after[field][1] - plans[field][1]; n != rebuilds {
				t.Errorf("%s: %s rebuilt %d times, want %d", name, field, n, rebuilds)
			}
		}
		got := coldIncrementalAssertExact(t, f, view, workspace, name)
		if rebuilds == 0 && reads != 0 {
			t.Errorf("%s: read %d project bodies, want none", name, reads)
		}
		if name == "add label" && reads != len(got.Projects) {
			t.Errorf("first recount read %d project bodies, want %d", reads, len(got.Projects))
		}
	}
	// The fixture ends with a labeled initiative and an unlabeled one.
	first := func(data *domain.Bootstrap) *domain.Initiative {
		return &data.Initiatives[len(data.Initiatives)-2]
	}
	check("project list", 0, func(data *domain.Bootstrap) {
		first(data).ProjectIDs = []string{"ci-project-00"}
	})
	stale := coldIncrementalReloadedView(t, f, workspace)
	check("add label", 1, func(data *domain.Bootstrap) {
		first(data).LabelIDs = []string{"ci-label-1", "ci-label-2"}
	})
	check("same distinct labels", 0, func(data *domain.Bootstrap) {
		first(data).LabelIDs = []string{"ci-label-2", "", "ci-label-1", "ci-label-2"}
	})
	check("remove label", 1, func(data *domain.Bootstrap) {
		first(data).LabelIDs = []string{"ci-label-2"}
	})
	check("replace label", 1, func(data *domain.Bootstrap) {
		first(data).LabelIDs = []string{"ci-label-0"}
	})
	// Initiatives have a status, but no archive timestamp. Status does not
	// remove a labeled initiative from the counts.
	check("archived status", 0, func(data *domain.Bootstrap) {
		first(data).Status = "archived"
	})
	// The latest edit alone was neutral. The older image still needs the
	// intervening change from label 1 to label 0.
	before := residentReloadIncrementals.Load()
	if err := stale.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	if residentReloadIncrementals.Load()-before != 1 {
		t.Fatal("expected an incremental reload across several commits")
	}
	coldIncrementalAssertExact(t, f, stale, workspace, "older base")

	check("several initiatives", 1, func(data *domain.Bootstrap) {
		first(data).Name += " edited"
		data.Initiatives[len(data.Initiatives)-1].LabelIDs = []string{"ci-label-1"}
	})
	check("create without labels", 0, func(data *domain.Bootstrap) {
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "empty", Name: "Empty"})
	})
	check("delete without labels", 0, func(data *domain.Bootstrap) {
		data.Initiatives = data.Initiatives[:len(data.Initiatives)-1]
	})
	labeled := domain.Initiative{ID: "labeled", Name: "Labeled", LabelIDs: []string{"ci-label-2"}}
	add := func(data *domain.Bootstrap) {
		data.Initiatives = append(data.Initiatives, labeled)
	}
	check("create with labels", 1, add)
	check("delete", 1, func(data *domain.Bootstrap) {
		data.Initiatives = data.Initiatives[:len(data.Initiatives)-1]
	})
	check("restore", 1, add)
	check("project list and label deletion", 1, func(data *domain.Bootstrap) {
		data.Initiatives[len(data.Initiatives)-1].ProjectIDs = []string{"ci-project-01"}
		data.Labels = slices.DeleteFunc(data.Labels, func(label domain.IssueLabel) bool { return label.ID == "ci-label-3" })
	})
}
