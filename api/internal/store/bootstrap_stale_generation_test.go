package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

const staleGenerationProject = "stale-generation-project-0"

// staleGenerationView is a bounded view whose installed generation (with
// its resident bootstrap image) lacks one committed project rename, as a
// lock-free credential write whose install lost the race to another commit
// leaves it.
func staleGenerationView(t *testing.T) (*SQLiteStore, string, string) {
	t.Helper()
	SetResidentImageWaitCapForTesting(t, time.Minute)
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	team := f.data.Teams[0].ID
	at := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	if err := f.MutateWorkspace(WithColdWork(ctx, "stale generation fixture"), workspace, "test.stale_generation_seed", "", nil, func(data *domain.Bootstrap) error {
		for i := range 50 {
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("stale-generation-project-%d", i+1),
				Name: "Stale generation project", TeamIDs: []string{team}, Description: strings.Repeat("Project notes. ", 50), CreatedAt: at, UpdatedAt: at})
		}
		data.Projects = append(data.Projects, domain.Project{ID: staleGenerationProject, Name: "Before", TeamIDs: []string{team}, CreatedAt: at, UpdatedAt: at})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	viewer := f.data.Viewer.ID
	// The image of the installed generation exists, as after any earlier read.
	warm, err := view.BeginIssueBootstrapRead(WithResidentBootstrap(ctx), workspace, viewer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !warm.Resident() {
		t.Fatal("the warm-up read was not served from the resident image")
	}
	warm.Close()
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	journalScalePut(t, tx, workspace, "projects", staleGenerationProject, domain.Project{ID: staleGenerationProject, Name: "After", TeamIDs: []string{team}, CreatedAt: at, UpdatedAt: at})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	installed := coldDecodeInstalled(t, view, workspace)
	installedStamp := installed.Stamp()
	installed.Release()
	if stored, err := readMetadataStamp(ctx, view.db, workspace); err != nil || stored == installedStamp {
		t.Fatalf("the installed generation is not behind SQL: installed=%v stored=%v err=%v", installedStamp, stored, err)
	}
	return view, workspace, viewer
}

func staleGenerationAssertProject(t *testing.T, data domain.Bootstrap) {
	t.Helper()
	for _, project := range data.Projects {
		if project.ID == staleGenerationProject {
			if project.Name != "After" {
				t.Errorf("the read served project %q, want the snapshot's \"After\"", project.Name)
			}
			return
		}
	}
	t.Error("the read lost the renamed project")
}

func staleGenerationAssertWork(t *testing.T, work, want map[string]int64) {
	t.Helper()
	t.Logf("stale snapshot work: %v", work)
	for name, count := range want {
		if work[name] != count {
			t.Errorf("%s=%d, want %d", name, work[name], count)
		}
	}
}

// A read whose SQL snapshot is ahead of the installed generation derives the
// snapshot's generation from the known publication, reading only the rows
// changed since, instead of every row of its fields: under concurrent OAuth
// flows the full read took about 4 s.
func TestScaleSnapshotRecoveryDerivesFromKnownPublication(t *testing.T) {
	view, workspace, viewer := staleGenerationView(t)
	ctx := t.Context()
	// Writers hold the lock, so the installed generation stays behind.
	view.writeMu.Lock()
	before := SnapshotRecoveryStatsForTesting()
	read, err := view.BeginIssueBootstrapRead(ctx, workspace, viewer, nil)
	after := SnapshotRecoveryStatsForTesting()
	view.writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if err := read.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	staleGenerationAssertWork(t, map[string]int64{
		"full SQL reads":     after["fullReads"] - before["fullReads"],
		"derived recoveries": after["derived"] - before["derived"],
	}, map[string]int64{"full SQL reads": 0, "derived recoveries": 1})
	staleGenerationAssertProject(t, read.Data)
}

// A resident issue bootstrap whose SQL snapshot is ahead of the installed
// generation does bounded work while writers hold the write lock: it binds
// the snapshot's generation at once, patches the image it found with the
// changed fields instead of rebuilding it, and never waits for the writers'
// lock. Under twenty concurrent OAuth flows the read used to retry three
// times (each rebuilding the image of a newer generation), wait its full 2 s
// refresh cap for the lock and then recover the snapshot from SQL in full:
// about 11 s.
func TestScaleIssueBootstrapStaleGenerationBoundedWork(t *testing.T) {
	view, workspace, viewer := staleGenerationView(t)
	ctx := t.Context()
	// Writers hold the lock for the whole read: a wait for it ends refused.
	view.writeMu.Lock()
	images, recoveries, refusals := ResidentImageStatsForTesting(), SnapshotRecoveryStatsForTesting(), writeLockRefusals.Load()
	read, err := view.BeginIssueBootstrapRead(WithResidentBootstrap(ctx), workspace, viewer, nil)
	imagesAfter, recoveriesAfter, refusalsAfter := ResidentImageStatsForTesting(), SnapshotRecoveryStatsForTesting(), writeLockRefusals.Load()
	view.writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if err := read.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	staleGenerationAssertWork(t, map[string]int64{
		"lock waits":         refusalsAfter - refusals,
		"full SQL reads":     recoveriesAfter["fullReads"] - recoveries["fullReads"],
		"derived recoveries": recoveriesAfter["derived"] - recoveries["derived"],
		"image builds":       imagesAfter["builds"] - images["builds"],
		"incremental builds": imagesAfter["incrementalBuilds"] - images["incrementalBuilds"],
	}, map[string]int64{"lock waits": 0, "full SQL reads": 0, "derived recoveries": 1, "image builds": 1, "incremental builds": 1})
	if !read.Resident() {
		t.Error("the stale read did not reuse the resident image")
	}
	staleGenerationAssertProject(t, read.Data)
}
