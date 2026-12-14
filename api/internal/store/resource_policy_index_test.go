package store

import (
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Directory reads of one collection frame share its policy headers: the
// first read builds the index, later reads of the frame (in this generation or
// a later one that kept the frame) read none of its headers again, and every
// read lists what a read without the index lists.
func TestScaleResourceDirectoryPolicyIndexShared(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace, viewer, prefix := f.data.Workspace.URLKey, f.data.Viewer.ID, idgen.New("policy-index-")
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "directory.policy_index", "", nil, func(data *domain.Bootstrap) error {
		team := data.Teams[0].ID
		for i := range 48 {
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("%sproject-%d", prefix, i), Name: fmt.Sprintf("Project %d", i), Description: strings.Repeat("body ", 64), TeamIDs: []string{team}, LabelIDs: []string{prefix + "label"}})
		}
		for i := range 12 {
			data.Documents = append(data.Documents, domain.Document{ID: fmt.Sprintf("%sdocument-%d", prefix, i), Title: fmt.Sprintf("Document %d", i), Content: strings.Repeat("text ", 64), Creator: data.Viewer, TeamIDs: []string{team}})
		}
		data.Labels = append(data.Labels, domain.IssueLabel{ID: prefix + "label", Name: "Policy label", Scope: team})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	list := func(kind, principal string) string {
		t.Helper()
		view, err := f.BoundedMetadataViewForTesting(ctx)
		if err != nil {
			t.Fatal(err)
		}
		read, err := view.BeginResourceDirectoryRead(ctx, workspace, principal, nil, kind, nil)
		if err != nil {
			t.Fatal(kind, err)
		}
		var got []any
		err = read.Visit(ctx, func(header *ResourceDirectoryValue) error {
			value, err := read.Load(ctx, header.Token)
			if err != nil {
				return err
			}
			got = append(got, resourceDirectoryValue(value, kind))
			value.Close()
			return nil
		})
		read.Close()
		if err != nil {
			t.Fatal(kind, err)
		}
		if view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal(kind, "directory read leaked admitted work")
		}
		return scaleDirectoryJSON(t, got)
	}
	unindexed := func(kind, principal string) string {
		t.Helper()
		resourcePolicyIndexOff.Store(true)
		defer resourcePolicyIndexOff.Store(false)
		builds, reads := ResourcePolicyIndexStats()
		listed := list(kind, principal)
		if after, served := ResourcePolicyIndexStats(); after != builds || served != reads {
			t.Fatal(kind, "a read without the index used one")
		}
		return listed
	}
	for _, kind := range []string{"projects", "documents"} {
		for _, principal := range []string{"", viewer} {
			want := unindexed(kind, principal)
			builds, reads := ResourcePolicyIndexStats()
			for _, pass := range []string{"indexed", "shared"} {
				if got := list(kind, principal); got != want {
					t.Fatalf("%s principal=%q %s read differs\nwant=%s\ngot=%s", kind, principal, pass, want, got)
				}
			}
			after, served := ResourcePolicyIndexStats()
			if served-reads < 2 {
				t.Fatalf("%s principal=%q: %d of 2 reads used the policy index", kind, principal, served-reads)
			}
			// Each policy collection's index is built once at most.
			if after-builds > 5 {
				t.Fatalf("%s principal=%q built %d indexes for two reads", kind, principal, after-builds)
			}
		}
	}
	// A write of the projects frame: its new index lists the write.
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "directory.policy_index_project", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: prefix + "project-new", Name: "New project", TeamIDs: []string{data.Teams[0].ID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := unindexed("projects", viewer)
	if !strings.Contains(want, prefix+"project-new") {
		t.Fatal("the unindexed directory missed the new project")
	}
	if got := list("projects", viewer); got != want {
		t.Fatalf("the index of the written frame differs\nwant=%s\ngot=%s", want, got)
	}
	builds, _ := ResourcePolicyIndexStats()
	if got := list("projects", viewer); got != want {
		t.Fatal("a repeated read differs")
	}
	if after, _ := ResourcePolicyIndexStats(); after != builds {
		t.Fatalf("a read of an indexed generation built %d indexes", after-builds)
	}
	// A write of another collection keeps the projects frame and its index.
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "directory.policy_index_label", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, domain.IssueLabel{ID: prefix + "label-new", Name: "Other label", Scope: data.Teams[0].ID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	builds, _ = ResourcePolicyIndexStats()
	if got := list("projects", viewer); got != want {
		t.Fatalf("a read after a label write differs\nwant=%s\ngot=%s", want, got)
	}
	after, _ := ResourcePolicyIndexStats()
	t.Logf("a label write rebuilt %d policy indexes for the next project read", after-builds)
	if after-builds >= 4 {
		t.Fatalf("a label write rebuilt %d of the project read's policy indexes", after-builds)
	}
}
