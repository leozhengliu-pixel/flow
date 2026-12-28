package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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

func TestScaleResourceDirectoryPermissionHandoff(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace, viewer := t.Context(), f.data.Workspace.URLKey, f.data.Viewer.ID
	handed, err := f.PagedWorkspaceMetadata(WithColdWork(ctx, "directory projection fixture"), workspace, viewer)
	if err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	start := view.MetadataWorkUsedForTesting()
	named := time.Date(2026, 1, 1, 12, 0, 0, 0, time.FixedZone("fixture", 19800))
	work := func(at time.Time, count int) (held, estimate int) {
		t.Helper()
		// UpdatedAt is outside the policy fields. It makes the whole record
		// unavailable to native readers even when the grants are native.
		doc := domain.Document{ID: "doc", Creator: handed.Viewer, UpdatedAt: named}
		for i := range count {
			doc.Permissions = append(doc.Permissions, domain.DocumentPermission{
				ID: fmt.Sprintf("grant-%03d", i), DocumentID: doc.ID, SubjectType: "user",
				SubjectID: fmt.Sprintf("user-%03d", i), Role: "viewer", CreatedAt: at, UpdatedAt: at,
			})
		}
		handed.Documents = []domain.Document{doc}
		read, err := view.BeginResourceDirectoryRead(ctx, workspace, viewer, nil, "documents", &handed)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			read.Close()
			if got := view.MetadataWorkUsedForTesting(); got != start {
				t.Errorf("handoff left %d bytes of work", got-start)
			}
		}()
		if !read.captured || len(read.nodes["documents"]) != 1 || len(read.Data.Documents) != 1 || len(read.Data.Documents[0].Permissions) != count {
			t.Fatal("missing handed permissions")
		}
		node := read.nodes["documents"][0]
		grants, err := legacyMetadataRecordField(ctx, node, "Permissions")
		if err != nil || !node.unavailable || grants.unavailable != (at == named) {
			t.Fatalf("unexpected timestamp encoding for %v: %v", at, err)
		}
		return view.MetadataWorkUsedForTesting() - start, int(grants.cost) * 8
	}
	// Subtract one grant to isolate the extra grants from the fixed header,
	// source, creator and principal charges on both reads.
	for _, at := range []time.Time{named, named.UTC()} {
		base, first := work(at, 1)
		held, estimate := work(at, 129)
		got, full := held-base, estimate-first
		if at == named && got != full || at != named && (got <= 0 || got >= full) {
			t.Fatalf("%v: 128 additional grants held %d bytes, full estimate %d", at, got, full)
		}
	}
}

func TestScaleResourceDirectoryPolicyWork(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	const count = 160
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "directory.policy_work", "", nil, func(d *domain.Bootstrap) error {
		team := d.Teams[0].ID
		d.LabelGroups = []domain.LabelGroup{{ID: "group", Name: "Group", Scope: "Workspace"}}
		d.Labels = []domain.IssueLabel{{ID: "label", Name: "Label", Scope: "Workspace", GroupID: "group"}}
		d.Projects = []domain.Project{{ID: "project", Name: "Project", TeamIDs: []string{team}, LabelIDs: []string{"label"}}}
		d.Initiatives = []domain.Initiative{{ID: "initiative", Name: "Initiative", ProjectIDs: []string{"project"}}}
		d.Documents = nil
		for i := range count {
			id := fmt.Sprintf("policy-%03d", i)
			d.Documents = append(d.Documents, domain.Document{ID: id, SlugID: id, Title: id, Creator: d.Viewer, TeamIDs: []string{team}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	defer FillDirectoryIndexForTesting(t)()
	defer view.SetMetadataWorkLimitForTesting(8 << 20)()
	start := view.MetadataWorkUsedForTesting()
	begin := func(ctx context.Context) (*ResourceDirectoryRead, error) {
		return view.BeginResourceDirectoryRead(ctx, workspace, "", nil, "documents", nil)
	}
	type admission struct{ held, size int }
	var work []admission
	var rows []int
	stop := view.ObserveMetadataWorkForTesting(func(held, size int, _ bool) {
		if size == 512 {
			rows = append(rows, len(work))
		}
		work = append(work, admission{held, size})
	})
	read, err := begin(ctx)
	stop()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if len(read.Data.Documents) != count {
		t.Fatalf("got %d documents, want %d", len(read.Data.Documents), count)
	}

	// Compare each kind with a standalone decode of the same fields. The
	// estimate must still be held when charging the value, and only the
	// value should remain when reserving the node.
	var retention admission
	for _, kind := range []string{"projects", "initiatives", "labels", "labelGroups", "documents"} {
		nodes := read.nodes[kind]
		if len(nodes) == 0 {
			t.Fatalf("no %s in policy", kind)
		}
		index := len(nodes) / 2
		scratch := &ResourceRead{store: view}
		before := view.MetadataWorkUsedForTesting()
		value, err := (&DocumentDirectoryRead{owner: scratch}).header(ctx, nodes[index], resourceDirectoryPolicy[kind])
		estimate := view.MetadataWorkUsedForTesting() - before
		scratch.Close()
		if err != nil {
			t.Fatal(err)
		}
		kept := int(documentDirectoryHeaderBytes(value))
		if len(rows) < len(nodes) || rows[index] < 2 {
			t.Fatalf("%s: missing policy node admissions", kind)
		}
		i := rows[index]
		rows = rows[len(nodes):]
		decode, retain, node := work[i-2], work[i-1], work[i]
		if decode.size != estimate || retain != (admission{decode.held + estimate, kept}) || node.held != decode.held+kept {
			t.Fatalf("%s: estimate %d, retained %d, admissions %+v", kind, estimate, kept, work[i-2:i+1])
		}
		if kind == "documents" {
			retention = retain
		}
	}
	read.Close()
	if held := view.MetadataWorkUsedForTesting(); held != start {
		t.Fatalf("successful read left %d bytes", held-start)
	}

	// Allow the middle decode, but leave no room to retain its result.
	defer view.SetMetadataWorkLimitForTesting(retention.held)()
	var refused admission
	stop = view.ObserveMetadataWorkForTesting(func(held, size int, denied bool) {
		if denied {
			refused = admission{held, size}
		}
	})
	failed, err := begin(ctx)
	stop()
	if failed != nil || !errors.Is(err, ErrMetadataWorkBudget) || refused != retention || view.MetadataWorkUsedForTesting() != start {
		t.Fatalf("middle refusal %+v: %v, held %d", refused, err, view.MetadataWorkUsedForTesting())
	}
}
