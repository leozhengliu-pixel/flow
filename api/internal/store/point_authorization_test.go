package store

import (
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestPointAuthorizationRecoversSQLSnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect == "sqlite" {
		f.db.SetMaxOpenConns(1)
	}
	ctx := t.Context()
	fixtureCtx := WithColdWork(ctx, "point authorization fixture")
	workspace, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
	const id = "point-snapshot-project"
	if err := f.MutateWorkspace(fixtureCtx, workspace, "test.point_seed", id, nil, func(data *domain.Bootstrap) error {
		data.Projects = []domain.Project{{ID: id, Name: "Before", SlugID: id + "-old", TeamIDs: []string{data.Teams[0].ID}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if report, err := f.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	before, epoch, err := f.accessStampAndEpoch(ctx, workspace)
	if err != nil || epoch == "" || view.metadataResidency.logical[workspace].Stamp() != before {
		t.Fatal("fixture did not pin the installed revision and policy epoch", err)
	}
	writeName := func(name string) {
		t.Helper()
		if err := f.MutateWorkspace(fixtureCtx, workspace, "test.point_edit", id, nil, func(data *domain.Bootstrap) error {
			data.Projects[0].Name, data.Projects[0].SlugID = name, id+"-"+name
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		stamp, currentEpoch, err := f.accessStampAndEpoch(ctx, workspace)
		if err != nil || stamp == before || currentEpoch != epoch {
			t.Fatalf("edit did not advance only the metadata revision: %v %q %v", stamp, currentEpoch, err)
		}
		before = stamp
	}
	writeName("current")
	point, err := view.BeginPointAuthorization(ctx, workspace, viewer, nil, "projects")
	if err != nil {
		t.Fatal("point authorization refused a revision-only change", err)
	}
	defer point.Close()
	projects, _, _ := metadataLogicalField("projects")
	if point.owner.source.fields[projects].documentProjectIndex() != nil {
		t.Fatal("point authorization indexed every project of a request's private source")
	}
	if allowed, err := point.ProjectAllowed(ctx, id+"-current"); err != nil || !allowed {
		t.Fatal("point authorization did not find the current alias", allowed, err)
	}
	detail, access, err := view.PreparePointProjectRead(ctx, workspace, viewer, nil, id+"-current")
	if err != nil {
		t.Fatal(err)
	}
	defer detail.Close()
	if len(detail.Data.Projects) != 1 || detail.Data.Projects[0].Name != "current" {
		t.Fatal("project detail did not use the recovered source")
	}
	writeName("later")
	if err := point.Validate(ctx); err != nil {
		t.Fatal("delivery rejected a subsequent revision-only change", err)
	}
	if err := view.ValidateAccess(ctx, access); err != nil {
		t.Fatal("detail delivery rejected a subsequent revision-only change", err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, viewer); err != nil {
		t.Fatal(err)
	}
	if err := point.Validate(ctx); !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("delivery accepted a changed policy", err)
	}
	if err := view.ValidateAccess(ctx, access); !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("detail delivery accepted a changed policy", err)
	}
	detail.Close()
	point.Close()
	if used := view.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("point authorization retained %d work bytes", used)
	}
}
