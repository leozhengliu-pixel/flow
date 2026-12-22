package store

import (
	"errors"
	"testing"
)

// A newly started pool must consult durable state even when the installed
// generation still contains a complete parent.
func TestProjectSplitInstalledAfterRestart(t *testing.T) {
	f, config, p := splitDetailFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	if err := f.switchProjectSplitReads(ctx, w.URLKey, w.ID, &testProjectDeployment{id: w.ID}); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !reopened.db.projectSplitReads.Load() {
		t.Fatal("reopened pool lost split read requirement")
	}
	view := scaleResidentProbe(reopened)
	defer view.releaseMetadataLogicalSources()
	if err := view.reloadResidentWorkspaceLogical(ctx, w.URLKey, true); err != nil {
		t.Fatal(err)
	}
	tx := projectSplitTx(t, f)
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", w.URLKey, projectCommentKind, p.ID, p.Comments[1].ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	read, _, err := view.BeginInstalledResourcePointRead(ctx, w.URLKey, "projects", p.ID)
	defer read.Close()
	if read != nil || !errors.Is(err, errProjectChildRows) {
		t.Fatalf("served incomplete generation: %v", err)
	}
}

func TestProjectSplitColdResource(t *testing.T) {
	f, _, p := splitDetailFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	view := scaleResidentProbe(f.SQLiteStore)
	defer view.releaseMetadataLogicalSources()
	if err := view.loadResidentWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.switchProjectSplitReads(ctx, w.URLKey, w.ID, &testProjectDeployment{id: w.ID}); err != nil {
		t.Fatal(err)
	}
	access, err := view.ResolveAccess(ctx, w.URLKey, f.data.Viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	var seen splitDetailLookups
	read, err := view.BeginResourceRead(seen.observe(ctx), access, "projects", p.SlugID)
	defer read.Close()
	if err != nil || read == nil || !read.Allowed || len(read.Data.Projects) != 1 || read.Data.Projects[0].ID != p.ID || seen != (splitDetailLookups{true, true, true}) {
		t.Fatalf("cold detail reads %+v: %v", seen, err)
	}
}

func TestProjectSplitInstalledStaleStamp(t *testing.T) {
	f, _, p := splitDetailFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	view := splitDetailHotView(t, f)
	enableSplitDetailForTest(t, f, p)
	if _, err := f.db.ExecContext(ctx, `INSERT INTO workspace_cache_revisions(workspace_key,kind,shard,revision) VALUES(?,?,0,1) ON CONFLICT(workspace_key,kind,shard) DO UPDATE SET revision=workspace_cache_revisions.revision+1`, w.URLKey, cacheKindMetadata); err != nil {
		t.Fatal(err)
	}
	var seen splitDetailLookups
	read, _, err := view.BeginInstalledResourcePointRead(seen.observe(ctx), w.URLKey, "projects", p.ID)
	defer read.Close()
	if read != nil || !errors.Is(err, ErrResourceAccessChanged) || seen != (splitDetailLookups{}) {
		t.Fatalf("mixed child generations: %+v, %v", seen, err)
	}
}
