package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// This opt-in integration measurement keeps seeding outside the measured open.
// 1x is 2,000 projects, 500 documents and 500 trash records; 10x grows counts,
// project memberships, subscriptions and history together, with unchanged body sizes.
func TestScaleColdStartMeasurement(t *testing.T) {
	path := os.Getenv("FLOW_P21_COLD_DATABASE")
	if path == "" {
		t.Skip("set FLOW_P21_COLD_DATABASE for the cold-start measurement")
	}
	config := DatabaseConfig{Driver: "sqlite", Path: filepath.Clean(path)}
	if os.Getenv("FLOW_P21_COLD_SEED") == "1" {
		repo, err := OpenDatabase(config)
		if err != nil {
			t.Fatal(err)
		}
		defer repo.Close()
		user, token, err := repo.Register(t.Context(), "P21 measurement", fmt.Sprintf("p21-%d@example.test", time.Now().UnixNano()), "p21-measurement-password")
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.VerifyEmail(t.Context(), token); err != nil {
			t.Fatal(err)
		}
		user.EmailVerified = true
		data, err := repo.CreateWorkspace(ContextWithActor(t.Context(), user), "P21 measurement", fmt.Sprintf("p21-%d", time.Now().UnixNano()), "us")
		if err != nil {
			t.Fatal(err)
		}
		workspace := data.Workspace.URLKey
		// Materialize the collection headers through the canonical writer.
		ctx := WithColdWork(t.Context(), "seed the startup measurement")
		if err := repo.MutateWorkspace(ctx, workspace, "scale_p21.seed", "", nil, func(data *domain.Bootstrap) error {
			data.Projects, data.Documents, data.Trash = []domain.Project{}, []domain.Document{}, []domain.TrashEntry{}
			data.Subscriptions = []domain.Subscription{}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		body := strings.Repeat("p21 body ", 900)
		now := time.Now().UTC()
		for first := 0; first < 20000; first += 128 {
			tx, err := repo.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			for i := first; i < min(first+128, 20000); i++ {
				id := fmt.Sprintf("p21-%06d", i)
				project := domain.Project{ID: id, Name: id, Description: body, TeamIDs: []string{data.Teams[i%len(data.Teams)].ID}, MemberIDs: []string{user.ID}, CreatedAt: now, UpdatedAt: now,
					DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: id + "-revision", ProjectID: id, Description: body, Author: user, CreatedAt: now}},
					Comments:             []domain.Comment{{ID: id + "-comment", Body: "project discussion", User: user, CreatedAt: now}}}
				scaleSeedRow(t, tx, workspace, "projects", id, i, project)
				scaleSeedRow(t, tx, workspace, "subscriptions", id, i, domain.Subscription{ID: id, UserID: user.ID, ResourceType: "project", ResourceID: id, Events: []string{"all"}, CreatedAt: now})
				if i < 5000 {
					scaleSeedRow(t, tx, workspace, "documents", id, i, domain.Document{ID: id, Title: id, Content: body, Creator: user, TeamIDs: project.TeamIDs, CreatedAt: now, UpdatedAt: now})
					payload, _ := json.Marshal(project)
					scaleSeedRow(t, tx, workspace, "trash", id, i, domain.TrashEntry{ID: id, ResourceType: "project", ResourceID: id, Payload: payload, DeletedBy: user, DeletedAt: now, ExpiresAt: now.AddDate(1, 0, 0)})
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("seeded 10x cold-start fixture: %s", path)
		return
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	began := time.Now()
	repo, err := OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(began)
	runtime.GC()
	runtime.ReadMemStats(&after)
	measurement := map[string]any{"elapsed_ms": elapsed.Milliseconds(), "allocated_bytes": after.TotalAlloc - before.TotalAlloc, "retained_heap_bytes": after.HeapAlloc - min(after.HeapAlloc, before.HeapAlloc), "heap_bytes": after.HeapAlloc, "heap_inuse": after.HeapInuse, "heap_sys": after.HeapSys, "heap_idle": after.HeapIdle, "heap_released": after.HeapReleased, "full_metadata_decodes": repo.WorkspaceMetadataDecodes(), "workspaces": len(repo.WorkspaceKeys())}
	encoded, _ := json.Marshal(measurement)
	t.Logf("P21_COLD_START %s", encoded)
	if path := os.Getenv("FLOW_P21_HEAP_PROFILE"); path != "" {
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := pprof.WriteHeapProfile(file); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	runtime.KeepAlive(repo)
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
}

// Run the required startup path against a copy of the recovery probe seed.
func TestScaleRecoveryStartupGolden(t *testing.T) {
	path := os.Getenv("FLOW_P21_RECOVERY_DATABASE")
	if path == "" {
		t.Skip("set FLOW_P21_RECOVERY_DATABASE to a quiescent recovery seed")
	}
	copyPath := filepath.Join(t.TempDir(), "recovery.db")
	copyDatabase(t, filepath.Clean(path), copyPath)
	ctx := t.Context()
	db, err := sql.Open("sqlite", sqliteDSN(copyPath))
	if err != nil {
		t.Fatal(err)
	}
	var seededWorkspaces int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_states`).Scan(&seededWorkspaces)
	_ = db.Close()
	if err != nil || seededWorkspaces != 1 {
		t.Fatalf("invalid recovery seed: %d workspaces, %v", seededWorkspaces, err)
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	began := time.Now()
	repo, err := OpenDatabaseContext(ctx, DatabaseConfig{Path: copyPath})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	elapsed := time.Since(began)
	runtime.GC()
	runtime.ReadMemStats(&after)
	var readiness BoundedMetadataPreparation
	if err := repo.boundedMetadataReadiness(ctx, &readiness); err != nil || !readiness.Ready || !repo.RecordJournalReady() {
		t.Fatalf("recovery seed coverage = %+v, %v", readiness, err)
	}
	workspaces, decodes := len(repo.WorkspaceKeys()), repo.WorkspaceMetadataDecodes()
	if workspaces != seededWorkspaces || decodes != 0 || repo.MetadataWorkUsedForTesting() != 0 {
		t.Fatalf("recovery startup workspaces=%d (want %d), full decodes=%d, work retained=%d", workspaces, seededWorkspaces, decodes, repo.MetadataWorkUsedForTesting())
	}
	if elapsed > 90*time.Second || after.HeapAlloc-min(after.HeapAlloc, before.HeapAlloc) > 64<<20 {
		t.Errorf("recovery startup exceeded its time or heap budget: elapsed=%s retained_heap=%d", elapsed, after.HeapAlloc-min(after.HeapAlloc, before.HeapAlloc))
	}
	for _, workspace := range repo.WorkspaceKeys() {
		id, err := repo.WorkspaceIDForKey(ctx, workspace)
		if err != nil {
			t.Fatal(err)
		}
		head, err := repo.RecordJournalHead(ctx, id)
		if err != nil || head == "" {
			t.Fatalf("recovered workspace has no journal head: %v", err)
		}
		page, err := repo.ReadCommittedChanges(ctx, id, head, 1, 4096)
		if err != nil || page.ResyncRequired || len(page.Transactions) != 0 {
			t.Fatalf("recovered cursor was not current: %+v %v", page, err)
		}
	}
	measurement := map[string]any{"elapsed_ms": elapsed.Milliseconds(), "allocated_bytes": after.TotalAlloc - before.TotalAlloc, "retained_heap_bytes": after.HeapAlloc - min(after.HeapAlloc, before.HeapAlloc), "heap_bytes": after.HeapAlloc, "full_metadata_decodes": decodes, "workspaces": workspaces}
	encoded, _ := json.Marshal(measurement)
	t.Logf("P21_RECOVERY_STARTUP %s", encoded)
	runtime.KeepAlive(repo)
}

func scaleSeedRow(t *testing.T, tx *sqlTx, workspace, field, key string, order int, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeMetadataRecordRow(context.Background(), tx, workspace, metadataRecordKey{field, key}, metadataRecord{order: order, data: raw}, nil); err != nil {
		t.Fatal(err)
	}
}
