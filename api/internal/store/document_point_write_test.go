package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func documentPointProjects(count, history int, clock time.Time) []domain.Project {
	points := make([]domain.ProjectProgressHistoryPoint, history)
	for point := range points {
		points[point] = domain.ProjectProgressHistoryPoint{Date: clock.AddDate(0, 0, point), Value: float64(point)}
	}
	projects := make([]domain.Project, count)
	for i := range projects {
		id := fmt.Sprintf("project_point_%05d", i)
		projects[i] = domain.Project{ID: id, Name: "Project " + id, Description: strings.Repeat("Unrelated description. ", 40),
			TeamIDs: []string{}, ProgressHistory: points, ScopeHistory: points, CreatedAt: clock,
			Resources: []domain.ProjectResource{{ID: id + "-link", ProjectID: id, Type: "link", Title: "Link", URL: "https://example.com/" + id, PinnedTeamIDs: []string{}, CreatedAt: clock}}}
	}
	if len(projects) > 0 {
		projects[0].Resources = append(projects[0].Resources, domain.ProjectResource{ID: "document_point_linked", ProjectID: projects[0].ID, Type: "document", Title: "Linked",
			URL: "/document/document_point_linked", PinnedTeamIDs: []string{}, CreatedAt: clock})
	}
	return projects
}

func seedDocumentPointDocuments(t *testing.T, f scaleFixture, clock time.Time) {
	t.Helper()
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), f.data.Workspace.URLKey, "document_point.seed", "", nil, func(data *domain.Bootstrap) error {
		for i := range 20 {
			id := fmt.Sprintf("document_point_%02d", i)
			data.Documents = append(data.Documents, domain.Document{ID: id, SlugID: "slug-" + id, Title: "Other " + id,
				Content: strings.Repeat("document body <>& ", 400), Creator: data.Viewer, Version: 1, CreatedAt: clock, UpdatedAt: clock})
		}
		data.Documents = append(data.Documents, domain.Document{ID: "document_point_linked", SlugID: "slug-linked", PreviousSlugIDs: []string{"slug-linked-before"},
			Title: "Linked", ProjectIDs: []string{"project_point_00000"}, Creator: data.Viewer, Version: 1, CreatedAt: clock, UpdatedAt: clock})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// documentPointCompactProject is the differential's project whose progress
// history is stored compact.
const documentPointCompactProject = "project_point_00011"

// documentPointStoredProject decodes a project's stored row.
func documentPointStoredProject(t *testing.T, f scaleFixture, id string) domain.Project {
	t.Helper()
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, f.data.Workspace.URLKey, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var project domain.Project
	if err := json.Unmarshal(raw, &project); err != nil {
		t.Fatal(err)
	}
	return project
}

// documentPointEdit is one document PATCH as the API's callback makes it:
// the document's fields, then its project resources synchronized with its
// project links.
type documentPointEdit struct {
	ref, title, content string
	projects            []string
	favorite            bool
}

func documentPointWrite(repo *SQLiteStore, workspace string, edit documentPointEdit, at time.Time) func(context.Context) error {
	return func(ctx context.Context) error {
		ctx = WithMutationScope(ctx, MutationScope{Resources: []string{edit.ref}})
		ctx = WithDocumentUpdateWrite(ctx, DocumentUpdateWriteRequest{Ref: edit.ref, ProjectIDs: edit.projects, ReadExistingIssue: edit.projects != nil})
		payload := map[string]any{"title": edit.title, "content": edit.content, "projectIds": edit.projects}
		return repo.MutateWorkspace(ctx, workspace, "document.updated", edit.ref, payload, func(data *domain.Bootstrap) error {
			index := slices.IndexFunc(data.Documents, func(document domain.Document) bool { return document.ID == edit.ref || document.SlugID == edit.ref })
			if index < 0 {
				for i, document := range data.Documents {
					if slices.Contains(document.PreviousSlugIDs, edit.ref) {
						index = i
						break
					}
				}
			}
			if index < 0 {
				return fmt.Errorf("document %s not supplied", edit.ref)
			}
			document := &data.Documents[index]
			if edit.title != "" {
				document.Title = edit.title
			}
			if edit.content != "" {
				document.Content = edit.content
			}
			if edit.projects != nil {
				for _, id := range edit.projects {
					if !slices.ContainsFunc(data.Projects, func(project domain.Project) bool { return project.ID == id }) {
						return fmt.Errorf("project %s not supplied", id)
					}
				}
				document.ProjectIDs = slices.Clone(edit.projects)
			}
			if edit.favorite {
				document.Favorite = true
				data.Favorites = append(data.Favorites, domain.Favorite{ID: "favorite-" + document.ID, ResourceType: "document", ResourceID: document.ID, CreatedAt: at})
			}
			document.UpdatedAt = at
			document.Version++
			for i := range data.Projects {
				project := &data.Projects[i]
				linked := slices.Contains(document.ProjectIDs, project.ID)
				position := slices.IndexFunc(project.Resources, func(resource domain.ProjectResource) bool { return resource.ID == document.ID })
				switch {
				case linked && position < 0:
					project.Resources = append(project.Resources, domain.ProjectResource{ID: document.ID, ProjectID: project.ID, Type: "document",
						Title: document.Title, URL: "/document/" + document.ID, PinnedTeamIDs: []string{}, CreatedAt: at})
				case !linked && position >= 0:
					project.Resources = slices.Delete(project.Resources, position, position+1)
				case linked:
					project.Resources[position].Title = document.Title
				}
			}
			return nil
		})
	}
}

// documentPointView is f's bounded metadata view with its installed
// generation loaded from SQL (so the generation knows its stored stamp).
func documentPointView(t *testing.T, f scaleFixture) *SQLiteStore {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	if err := view.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
		t.Fatal(err)
	}
	if err := view.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	return view
}

func documentPointStats() (made, fallbacks int64) {
	for key, value := range ResidentWriteStatsForTesting() {
		if key == "made" {
			made = value
		} else if strings.HasPrefix(key, "fallback:") {
			fallbacks += value
		}
	}
	return made, fallbacks
}

// TestScaleDocumentPointWriteBudget measures a document's body save, title
// edit, project link and project unlink as the workspace gains projects with
// 60-point progress and scope histories (1, 400 and 2,000), with the decoded
// workspace image dropped before each edit, as it is for a generation
// another write installed. Each edit is a point write of the document's row
// and the linked project's: it issues the same statements and writes the
// same bytes at every size, reads a fixed amount from the spool, decodes no
// unrelated record and builds no image.
// Before, the edit waited up to 2 s for the image of the whole generation to
// decode (#284). TestScaleDocumentPatchHTTPBudget also covers the API with
// 300-point histories.
func TestScaleDocumentPointWriteBudget(t *testing.T) {

	counts := CountMetadataReadsForTesting()
	type cost struct {
		projectLinkWriteCost
		decoded                 int64
		images, made, fallbacks int64
	}
	steps := []string{"body save", "title edit", "project link", "project unlink"}
	// Check work on every sample. Compare medians for explicit measurements.
	const samples = 3
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	measure := func(t *testing.T, projects int) map[string][]cost {
		f := journalScaleDatabase(t)
		clock := at.Add(-time.Hour)
		seedDocumentPointDocuments(t, f, clock)
		workspace := f.data.Workspace.URLKey
		view := documentPointView(t, f)
		seedStarted := time.Now()
		if err := view.SeedDocumentBudgetProjectsForTesting(t.Context(), workspace, documentPointProjects(projects, 60, clock)); err != nil {
			t.Fatal(err)
		}
		t.Logf("project fixture imported in %s", time.Since(seedStarted).Round(time.Millisecond))
		edits := func(ref string, round int) []documentPointEdit {
			return []documentPointEdit{
				{ref: ref, content: fmt.Sprintf("Saved body %d", round)},
				{ref: ref, title: fmt.Sprintf("Renamed %d", round)},
				{ref: ref, projects: []string{"project_point_00000"}},
				{ref: ref, projects: []string{}},
			}
		}
		for index, edit := range edits("document_point_01", 0) {
			projectLinkWrite(t, documentPointWrite(view, workspace, edit, at.Add(time.Duration(index)*time.Minute)))
		}
		result := map[string][]cost{}
		for round := range samples {
			for index, edit := range edits("document_point_02", round+1) {
				view.ForgetResidentImageForTesting(workspace)
				before, images := counts(), ResidentImageStatsForTesting()["builds"]
				made, fallbacks := documentPointStats()
				editAt := at.Add(time.Duration(10+round*len(steps)+index) * time.Minute)
				c := cost{projectLinkWriteCost: projectLinkWrite(t, documentPointWrite(view, workspace, edit, editAt))}
				c.decoded = counts().DecodedBytes - before.DecodedBytes
				c.images = ResidentImageStatsForTesting()["builds"] - images
				madeAfter, fallbacksAfter := documentPointStats()
				c.made, c.fallbacks = madeAfter-made, fallbacksAfter-fallbacks
				result[steps[index]] = append(result[steps[index]], c)
			}
		}
		if view.WorkspaceMetadataDecodes() != 0 || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("a document edit decoded the workspace or leaked work")
		}
		return result
	}
	sizes := []int{1, 400, 2000}
	results := make([]map[string][]cost, len(sizes))
	for index, size := range sizes {
		// Each size's fixture is released before the next one is seeded.
		t.Run(fmt.Sprintf("%d-projects", size), func(t *testing.T) { results[index] = measure(t, size) })
	}
	if t.Failed() {
		return
	}
	for _, step := range steps {
		var line strings.Builder
		medians := make([]time.Duration, len(sizes))
		for index, size := range sizes {
			measurements := results[index][step]
			var elapsed [samples]time.Duration
			for sample, c := range measurements {
				elapsed[sample] = c.elapsed
				if c.statements == 0 || c.written == 0 {
					t.Errorf("%s sample %d with %d projects observed %d statements and %d written bytes", step, sample+1, size, c.statements, c.written)
				}
				if c.made != 1 || c.fallbacks != 0 || c.images != 0 {
					t.Errorf("%s sample %d with %d projects: point writes %d, fallbacks %d, image builds %d", step, sample+1, size, c.made, c.fallbacks, c.images)
				}
			}
			slices.Sort(elapsed[:])
			medians[index] = elapsed[samples/2]
			c := measurements[0]
			fmt.Fprintf(&line, " | %d projects: SQL %d, written %d bytes, spool read %d bytes, decoded %d bytes, median %s",
				size, c.statements, c.written, c.read, c.decoded, medians[index].Round(time.Millisecond))
		}
		t.Logf("%s%s", step, line.String())
		for index := 1; index < len(sizes); index++ {
			size := sizes[index]
			for sample, c := range results[index][step] {
				small := results[0][step][sample]
				if c.statements != small.statements {
					t.Errorf("%s sample %d issued %d SQL statements with %d projects, %d with %d", step, sample+1, c.statements, size, small.statements, sizes[0])
				}
				// Only the event and journal sequence numbers can grow by a digit.
				if c.written > small.written+256 {
					t.Errorf("%s sample %d wrote %d bytes with %d projects, %d with %d", step, sample+1, c.written, size, small.written, sizes[0])
				}
				if c.decoded > small.decoded+16<<10 {
					t.Errorf("%s sample %d decoded %d bytes with %d projects, %d with %d", step, sample+1, c.decoded, size, small.decoded, sizes[0])
				}
				if c.read > small.read+4<<10 {
					t.Errorf("%s sample %d read %d spool bytes with %d projects, %d with %d", step, sample+1, c.read, size, small.read, sizes[0])
				}
			}
			if limit := 3*medians[0] + 300*time.Millisecond; measureStoreLatency(t) && medians[index] > limit {
				t.Errorf("%s median %s with %d projects, %s with %d", step, medians[index], size, medians[0], sizes[0])
			}
		}
	}
}

// Every save stores the changed project in a new generation that borrows all
// other rows from older ones. An older generation kept only for its rows must
// not keep its project index: together they would use up the memory for these
// indexes, and later saves would have to search all projects.
func TestDocumentSavesKeepProjectIndex(t *testing.T) {
	f := journalScaleDatabase(t)
	clock := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	seedDocumentPointDocuments(t, f, clock)
	workspace := f.data.Workspace.URLKey
	view := documentPointView(t, f)
	if err := view.SeedDocumentBudgetProjectsForTesting(t.Context(), workspace, documentPointProjects(2500, 1, clock)); err != nil {
		t.Fatal(err)
	}
	field, _, _ := metadataLogicalField("projects")
	const saves = 80
	var first int64
	for i := range saves {
		// One document moves from project to project, so every index has
		// nearly the same size: only the changed rows are charged anew.
		edit := documentPointEdit{ref: "document_point_01", projects: []string{fmt.Sprintf("project_point_%05d", 1+i*31)}}
		projectLinkWrite(t, documentPointWrite(view, workspace, edit, clock.Add(time.Duration(i+1)*time.Minute)))
		source, err := view.retainMetadataLogicalSource(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		index := source.fields[field].documentProjectIndex()
		source.Release()
		used := documentProjectIndexBytes.Load()
		if index == nil {
			t.Fatalf("no project index after save %d, %d of %d bytes in use", i+1, used, documentProjectIndexLimit)
		}
		if i == 0 {
			first = used
			if index.bytes*saves < 2*documentProjectIndexLimit {
				t.Fatalf("%d indexes of %d bytes cannot fill the limit", saves, index.bytes)
			}
		}
		if i == saves-1 {
			t.Logf("project indexes use %d bytes after the first save and %d after save %d, one index %d", first, used, saves, index.bytes)
			if used > first+index.bytes/2 {
				t.Fatal("older generations kept their project indexes")
			}
		}
	}
}

func TestDocumentPointWriteGolden(t *testing.T) {
	clock := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	edits := []documentPointEdit{
		{ref: "document_point_03", content: "A new body"},
		{ref: "document_point_03", title: "Renamed three"},
		{ref: "slug-document_point_04", title: "Renamed by slug"},
		{ref: "document_point_04", projects: []string{"project_point_00007"}},
		{ref: "document_point_04", projects: []string{"project_point_00007", "project_point_00011"}, title: "Linked twice"},
		{ref: "document_point_linked", title: "Linked renamed"},
		{ref: "slug-linked-before", content: "Linked body by its previous slug"},
		{ref: "document_point_linked", projects: []string{}},
		{ref: "document_point_04", projects: []string{"project_point_00011"}},
		{ref: "document_point_05", title: "Favorite", favorite: true},
		{ref: "document_point_05", content: "After the favorite"},
	}
	{
		f := journalScaleDatabase(t)
		workspace := f.data.Workspace.URLKey
		seedTime := clock.Add(-2 * time.Hour)
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "document_point.seed", "", nil, func(data *domain.Bootstrap) error {
			projects := documentPointProjects(40, 30, seedTime)
			project := &projects[1]
			// The document's first edit must remove this resource even
			// though the document does not name its project.
			project.Resources = append(project.Resources, domain.ProjectResource{ID: "document_point_03", ProjectID: project.ID,
				Type: "document", Title: "Stale link", URL: "/document/document_point_03", PinnedTeamIDs: []string{}, CreatedAt: seedTime})
			data.Projects = projects
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		seedDocumentPointDocuments(t, f, seedTime)
		// One linked and unlinked project keeps its progress history in
		// the compact storage; the edits must keep it there.
		if changed, err := f.rewriteProjectProgress(t.Context(), projectProgressRecord{workspace, documentPointCompactProject}, false); err != nil || !changed {
			t.Fatalf("compact the project's progress history: %v %v", changed, err)
		}
		compactBefore := documentPointStoredProject(t, f, documentPointCompactProject)
		if !compactBefore.ProgressHistoryCompact {
			t.Fatal("the project's progress history is not stored compact")
		}
		repo := documentPointView(t, f)
		var realtime []domain.RealtimeEvent
		repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
			realtime = append(realtime, event)
		})
		made, fallbacks := documentPointStats()
		ids := []string{"document_point_03", "document_point_03", "document_point_04", "document_point_04", "document_point_04", "document_point_linked", "document_point_linked", "document_point_linked", "document_point_04", "document_point_05", "document_point_05"}
		versions := map[string]int64{}
		for index, edit := range edits {
			if index%3 == 1 {
				// Some edits find no decoded image of their generation.
				repo.ForgetResidentImageForTesting(workspace)
			}
			at := clock.Add(time.Duration(index) * time.Minute)
			projectLinkWrite(t, documentPointWrite(repo, workspace, edit, at))
			if repo.WorkspaceMetadataDecodes() != 0 {
				t.Fatal("a document edit hydrated the workspace", index)
			}
			id := ids[index]
			versions[id]++
			var raw []byte
			err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, id).Scan(&raw)
			if err != nil {
				t.Fatal(err)
			}
			var doc domain.Document
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			if doc.ID != id || doc.Version != versions[id]+1 || doc.Creator.ID != f.data.Viewer.ID || !doc.UpdatedAt.Equal(at) {
				t.Fatalf("step %d stored %s v%d with creator %s at %s", index, doc.ID, doc.Version, doc.Creator.ID, doc.UpdatedAt)
			}
			if edit.title != "" && doc.Title != edit.title || edit.content != "" && doc.Content != edit.content || edit.projects != nil && !slices.Equal(doc.ProjectIDs, edit.projects) || edit.favorite && !doc.Favorite {
				t.Fatalf("step %d did not persist the edit", index)
			}
			if len(realtime) != index+1 || realtime[index].Type != "document.updated" || realtime[index].AggregateID != edit.ref || realtime[index].ID == "" || index > 0 && realtime[index].ID == realtime[index-1].ID {
				t.Fatalf("step %d did not publish the matching update in order", index)
			}
		}
		for projectID, docID := range map[string]string{
			"project_point_00000": "document_point_linked", "project_point_00001": "document_point_03", "project_point_00007": "document_point_04",
		} {
			project := documentPointStoredProject(t, f, projectID)
			if slices.ContainsFunc(project.Resources, func(resource domain.ProjectResource) bool { return resource.ID == docID }) {
				t.Fatalf("project %s retained removed link %s", projectID, docID)
			}
		}
		madeAfter, fallbacksAfter := documentPointStats()
		// The favorite still requires the scoped writer.
		if madeAfter-made != int64(len(edits))-1 || fallbacksAfter-fallbacks != 1 {
			t.Fatalf("point writes %d, fallbacks %d of %d edits (%v)", madeAfter-made, fallbacksAfter-fallbacks, len(edits), ResidentWriteStatsForTesting())
		}
		compactAfter := documentPointStoredProject(t, f, documentPointCompactProject)
		if !compactAfter.ProgressHistoryCompact || !reflect.DeepEqual(compactAfter.ProgressHistory, compactBefore.ProgressHistory) ||
			!reflect.DeepEqual(compactAfter.ScopeHistory, compactBefore.ScopeHistory) || !slices.ContainsFunc(compactAfter.Resources, func(resource domain.ProjectResource) bool {
			return resource.ID == "document_point_04" && resource.ProjectID == compactAfter.ID && resource.Title == "Linked twice"
		}) {
			t.Fatal("the compact project lost its history or reciprocal document link")
		}
		if events := projectLinkEvents(t, f); len(events) != len(edits) {
			t.Fatalf("stored update count=%d, want %d", len(events), len(edits))
		}
		for id, version := range versions {
			want := fmt.Sprintf("documents/%s v%d deleted=0", id, version+1)
			if !slices.Contains(projectLinkJournal(t, f), want) {
				t.Errorf("missing record journal head %s", want)
			}
		}
		installed := scaleHotDocumentInstalled(t, repo, workspace)
		if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		if reloaded := scaleHotDocumentInstalled(t, repo, workspace); !reflect.DeepEqual(reloaded, installed) {
			t.Fatalf("installed data after SQL reload: %s", scaleHotDocumentDiff(installed, reloaded, ""))
		}
		if repo.metadataResidency.work.used != 0 {
			t.Fatal("a document edit leaked work")
		}
	}
}

func TestDocumentProjectIndexTracksUserDirectory(t *testing.T) {
	ctx := t.Context()
	lead := domain.User{ID: "lead", Name: "Project lead"}
	data := domain.Bootstrap{
		Users:    []domain.User{lead},
		Projects: []domain.Project{{ID: "project", Lead: &lead}},
	}
	base, err := captureMetadataLogicalSource(ctx, data, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	field, _, _ := metadataLogicalField("projects")
	frame := base.fields[field]
	defer func() {
		base.Release()
		if frame.documentProjectIndex() != nil {
			t.Error("discarded frame kept its project index")
		}
	}()

	residency := &metadataResidency{}
	check := func(source *metadataLogicalSource, current bool) *documentProjectIndex {
		t.Helper()
		index, err := buildDocumentProjectIndex(ctx, source, nil, nil, true)
		if err != nil || index == nil {
			t.Fatalf("project index unavailable: %v", err)
		}
		got, err := residency.documentPointDisplayCurrent(ctx, "workspace", source)
		if err != nil || got != current {
			t.Fatalf("project display current = %v, want %v: %v", got, current, err)
		}
		return index
	}
	index := check(base, true)
	data.Users[0].Name = "Renamed lead"
	next, err := metadataLogicalReplaceFields(ctx, base, data, []string{"users"})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Release()
	if check(next, false) != index || check(base, true) != index {
		t.Fatal("changing the users frame replaced the shared project index")
	}
}

func TestResidentDocumentCallbackWithInstalledCopyRequested(t *testing.T) {
	want := domain.Bootstrap{
		Documents:   []domain.Document{{ID: "document_target"}},
		Members:     []domain.WorkspaceMember{{User: domain.User{ID: "reader"}}},
		TeamMembers: []domain.TeamMember{{TeamID: "team", UserID: "reader"}},
		Favorites:   []domain.Favorite{{ID: "favorite", ResourceType: "document", ResourceID: "document_target"}},
		AuditLog:    []domain.AuditLogEntry{{ID: "audit"}},
	}
	view, source := bootstrapBodyProjectionSource(t, want)
	owner := &ResourceRead{store: view}
	defer owner.Close()
	request := DocumentUpdateWriteRequest{Ref: "document_target", InstalledCopy: true}
	base, err := readDocumentPointBase(t.Context(), owner, source, request, false)
	if err != nil {
		t.Fatal(err)
	}
	edit := residentDocumentEdit{base: base, profile: &documentUpdateImageProfile{request: request}}
	got := edit.inputs(domain.User{}, false)
	if !reflect.DeepEqual(got.Members, want.Members) || !reflect.DeepEqual(got.TeamMembers, want.TeamMembers) ||
		!reflect.DeepEqual(got.Favorites, want.Favorites) || !reflect.DeepEqual(got.AuditLog, want.AuditLog) {
		t.Fatal("resident document callback did not receive the stored collections")
	}
}
