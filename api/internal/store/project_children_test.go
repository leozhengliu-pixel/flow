package store

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func (c ProjectChildren) DeleteRevision(id string) {
	c.project.DescriptionRevisions = slices.DeleteFunc(c.Revisions(), func(item domain.ProjectDescriptionRevision) bool {
		return item.ID == id
	})
}

func TestProjectChildrenDifferential(t *testing.T) {
	const id = "project"
	var project domain.Project
	project.ID = id
	project.Summary = "keep"
	want := project
	children := ChildrenOf(&project)
	check := func(step string) {
		t.Helper()
		got, err := json.Marshal(project)
		if err != nil {
			t.Fatal(err)
		}
		expected, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, expected) {
			t.Fatalf("%s changed project JSON", step)
		}
	}
	check("nil collections")
	if children.Comment("missing") != nil || children.Milestone("missing") != nil {
		t.Fatal("found missing child")
	}
	if !children.ReorderMilestones(nil) {
		t.Fatal("empty reorder refused")
	}
	want.Milestones = []domain.ProjectMilestone{}
	check("empty order")
	root := "root"
	for _, comment := range []domain.Comment{{ID: root, Version: 1}, {ID: "second"}, {ID: "reply", ParentID: &root}, {ID: "last"}} {
		children.AddComment(comment)
		want.Comments = append(want.Comments, comment)
	}
	children.Comment("reply").Body = "edited"
	want.Comments[2].Body = "edited"
	check("comment update")
	children.DeleteComment(root)
	want.Comments = []domain.Comment{want.Comments[1], want.Comments[3]}
	check("thread removal")
	for _, name := range []string{"start", "middle", "end"} {
		m := domain.ProjectMilestone{ID: name, ProjectID: id, Name: name}
		children.AddMilestone(m)
		want.Milestones = append(want.Milestones, m)
	}
	for _, name := range []string{"one", "two"} {
		r := domain.ProjectDescriptionRevision{ID: name, ProjectID: id, Description: name}
		children.AddRevision(r)
		want.DescriptionRevisions = append([]domain.ProjectDescriptionRevision{r}, want.DescriptionRevisions...)
		AddMilestoneRevision(children.Milestone("middle"), r)
		want.Milestones[1].DescriptionRevisions = append([]domain.ProjectDescriptionRevision{r}, want.Milestones[1].DescriptionRevisions...)
	}
	check("newest first")
	children.DeleteRevision("two")
	want.DescriptionRevisions = want.DescriptionRevisions[1:]
	check("revision removal")
	for _, order := range [][]string{{"start"}, {"end", "end", "start"}, {"end", "start", "missing"}} {
		if children.ReorderMilestones(order) {
			t.Fatalf("accepted invalid order %v", order)
		}
		check("invalid order")
	}
	if !children.ReorderMilestones([]string{"end", "start", "middle"}) {
		t.Fatal("valid reorder refused")
	}
	want.Milestones = []domain.ProjectMilestone{want.Milestones[2], want.Milestones[0], want.Milestones[1]}
	check("reorder")
	if _, index := children.DeleteMilestone("missing"); index != -1 {
		t.Fatal("missing milestone had a position")
	}
	check("missing milestone")
	removed, index := children.DeleteMilestone("middle")
	if index != 2 || removed.ID != "middle" || len(removed.DescriptionRevisions) != 2 {
		t.Fatal("lost milestone event preimage")
	}
	want.Milestones = want.Milestones[:2]
	check("milestone removal")
}

// An intervening edit invalidates the selected project. A retry must bind to
// the new project, preserving the peer's children and only the committed edit.
func TestProjectChildrenRetry(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	ctx := WithScopedSelectionWrite(t.Context())
	scope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: id}}}
	peer := domain.Comment{ID: "peer", Body: "earlier", Version: 1, User: f.data.Viewer}
	restore := SetResidentWriteBeforeCommitForTesting(func() {
		if err := view.MutateWorkspaceScoped(ctx, workspace, "project.test_peer", id, nil, scope, func(data *domain.Bootstrap) error {
			p := &data.Projects[0]
			ChildrenOf(p).AddComment(peer)
			p.Description = "peer description"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	defer restore()
	var seen []int
	err := view.MutateWorkspaceScoped(ctx, workspace, "project.updated", id, nil, scope, func(data *domain.Bootstrap) error {
		if len(data.Projects) != 1 || data.Projects[0].ID != id {
			t.Fatal("wrong project selection")
		}
		project := &data.Projects[0]
		children := ChildrenOf(project)
		seen = append(seen, len(children.Comments()))
		children.AddRevision(domain.ProjectDescriptionRevision{ID: "revision", ProjectID: id, Description: project.Description, Author: f.data.Viewer})
		project.Description = "new"
		children.AddMilestone(domain.ProjectMilestone{ID: "milestone", ProjectID: id, Name: "Release"})
		children.AddComment(domain.Comment{ID: "mine", Body: "later", Version: 1, User: f.data.Viewer})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seen, []int{0, 1}) {
		t.Fatalf("comment counts by attempt %v", seen)
	}
	stored := documentPointStoredProject(t, f, id)
	if len(stored.Comments) != 2 || stored.Comments[0].ID != peer.ID || stored.Comments[1].ID != "mine" ||
		len(stored.DescriptionRevisions) != 1 || stored.DescriptionRevisions[0].Description != "peer description" ||
		len(stored.Milestones) != 1 || stored.Milestones[0].ID != "milestone" || stored.Description != "new" {
		t.Fatal("stored children do not reflect only the successful attempt")
	}
	coldIncrementalAssertExact(t, f, view, workspace, "children after retry")
	if used := view.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("retained %d work bytes", used)
	}
}
