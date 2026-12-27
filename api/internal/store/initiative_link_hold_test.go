package store

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func seedInitiativeLinkHold(t *testing.T, f scaleFixture) {
	t.Helper()
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	at := f.data.Workspace.CreatedAt
	labels := make([]domain.IssueLabel, 200)
	for i := range labels {
		labels[i] = domain.IssueLabel{ID: fmt.Sprintf("label_%03d", i), Name: fmt.Sprintf("Label %d", i),
			Scope: "Workspace", ResourceType: "issue", Color: "#112233", CreatedAt: at}
	}
	projects := make([]domain.Project, 500)
	for i := range projects {
		projects[i] = domain.Project{ID: fmt.Sprintf("project_%03d", i), Name: fmt.Sprintf("Project %d", i),
			SlugID: fmt.Sprintf("project-%d-%012x", i, i), Status: f.data.ProjectStatuses[0],
			LabelIDs: []string{labels[i%len(labels)].ID}, CreatedAt: at, UpdatedAt: at}
	}
	projects[0].Initiatives = []string{"initiative_one"}
	projects[1].Initiatives = []string{"initiative_two"}
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), workspace, "scale.publication_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects, data.Labels = projects, labels
		data.Initiatives = []domain.Initiative{
			{ID: "initiative_one", Name: "First", Creator: data.Viewer, LabelIDs: []string{labels[0].ID}, ProjectIDs: []string{}},
			{ID: "initiative_two", Name: "Second", Creator: data.Viewer, LabelIDs: []string{labels[1].ID}, ProjectIDs: []string{}},
		}
		for i := range 50 {
			data.Webhooks = append(data.Webhooks, domain.Webhook{
				ID: fmt.Sprintf("webhook_%02d", i), Name: fmt.Sprintf("Hook %02d", i), URL: "https://example.test/hook",
				ManagedBy: "application", ApplicationID: fmt.Sprintf("app_%02d", i), ApplicationClientID: fmt.Sprintf("client_%02d", i),
				TeamIDs: []string{data.Teams[0].ID}, TeamRestriction: "selected", ResourceTypes: []string{"Issue"},
				Enabled: true, CreatorID: data.Viewer.ID, CreatedAt: at, UpdatedAt: at,
			})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// External issue records stay external. Do not put them into the
	// metadata image to amplify the measurement.
	for start := 0; start < 20_000; start += 500 {
		batch := make([]domain.Issue, 500)
		for j := range batch {
			i := start + j
			issue := labelBurstIssue(f, i)
			project := projects[i%len(projects)]
			issue.Project = &domain.ProjectSummary{ID: project.ID, Name: project.Name}
			issue.Labels = []domain.IssueLabel{labels[i%len(labels)]}
			batch[j] = issue
		}
		if err := f.ImportIssues(ctx, workspace, batch); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM issue_records WHERE workspace_key=?", workspace).Scan(&count); err != nil || count != 20_000 {
		t.Fatalf("external issues = %d, err = %v", count, err)
	}
	scaleCompleteWorkspaceCatalog(t, f, workspace)
}

// Run alone on both revisions. The parent lock includes publication during
// the facade's Unlock. Use a fresh view (and project label cache) each time.
func TestInitiativeLinkRepairHold(t *testing.T) {
	f := journalScaleDatabase(t)
	seedInitiativeLinkHold(t, f)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	poolWait := func() time.Duration {
		wait := f.db.Stats().WaitDuration
		if f.db.critical != nil {
			wait += f.db.critical.Stats().WaitDuration
		}
		return wait
	}
	var holds []time.Duration
	for trial := range 3 {
		view := coldIncrementalReloadedView(t, f, workspace)
		if pending, err := view.pendingInitiativeLinks(ctx, workspace); err != nil || pending != 2 {
			t.Fatalf("expected two missing links, got %d (%v)", pending, err)
		}
		view.SetWebhookSink(func(string, domain.DomainEvent) {})
		plans, locks := ColdPublishFieldPlansForTesting(), WriteLockHoldsSnapshot()
		inc, full, _ := ColdPublishCountsForTesting()
		published, wait := coldWritePublishNanos.Load(), poolWait()
		start := time.Now()
		if err := view.RepairInitiativeLinks(ctx); err != nil {
			t.Fatal(err)
		}
		elapsed := time.Since(start)
		name := writeLockHolderName(view.writeMu.holder)
		before, after := locks[name], WriteLockHoldsSnapshot()[name]
		next, reloads, _ := ColdPublishCountsForTesting()
		if after[0]-before[0] != 1 || next-inc != 1 || reloads != full {
			t.Fatalf("holds=%d incremental=%d full=%d", after[0]-before[0], next-inc, reloads-full)
		}
		held := time.Duration(after[1] - before[1])
		holds = append(holds, held)
		fields := ColdPublishFieldPlansForTesting()
		t.Logf("trial=%d call=%v held=%v publication=%v pool_wait=%v labels=%d issues=%d", trial+1, elapsed, held,
			time.Duration(coldWritePublishNanos.Load()-published), poolWait()-wait,
			fields["labels"][1]-plans["labels"][1], fields["issues"][1]-plans["issues"][1])

		got := coldIncrementalAssertExact(t, f, view, workspace, "after two links")
		if len(got.Projects) != 500 || len(got.Labels) != 200 || len(got.Initiatives) != 2 {
			t.Fatalf("projects=%d labels=%d initiatives=%d", len(got.Projects), len(got.Labels), len(got.Initiatives))
		}
		for _, initiative := range got.Initiatives {
			project := map[string]string{"initiative_one": "project_000", "initiative_two": "project_001"}[initiative.ID]
			if project == "" || !slices.Equal(initiative.ProjectIDs, []string{project}) {
				t.Fatalf("unexpected project list for %s: %v", initiative.ID, initiative.ProjectIDs)
			}
		}
		if trial < 2 {
			write := WithColdWork(WithMetadataFields(WithoutIssueRecordMutations(ctx), "projects", "initiatives"), "workspace fixture")
			if err := view.MutateWorkspace(write, workspace, "workspace.initiative_links_repaired", "", nil, func(data *domain.Bootstrap) error {
				for i := range data.Initiatives {
					data.Initiatives[i].ProjectIDs = []string{}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	slices.Sort(holds)
	t.Logf("%s median held=%v", f.dialect, holds[1])
}
