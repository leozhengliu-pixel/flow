package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDeliverySweep40kIssues(t *testing.T) {
	if os.Getenv("FLOW_SCALE_TEST") != "1" {
		t.Skip("set FLOW_SCALE_TEST=1 for the 40k issue fixture")
	}
	const workspace = "test-workspace"
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			t.Setenv("FLOW_BOUNDED_METADATA", "off")
			t.Setenv("FLOW_RECORD_HYDRATION", "on")
			t.Setenv("FLOW_RECORD_JOURNAL", "on")
			path := filepath.Join(t.TempDir(), "sweep.db")
			fixture, err := store.OpenSQLiteTestFixture(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := fixture.Close(); err != nil {
				t.Fatal(err)
			}
			db := openScaleDatabase(t, "sqlite", path)
			seedTeamScaleFixture(t, db, 40000, 0)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			repo, err := store.OpenSQLiteTestFixture(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = repo.Close() })
			now := time.Now().UTC().Truncate(time.Minute)
			deadline := now.Add(5 * time.Minute)
			if err := repo.MutateWorkspace(store.WithMutationScope(t.Context(), store.MutationScope{}), workspace, "test.sweep_scale", "", nil, func(data *domain.Bootstrap) error {
				data.Settings["sla"] = map[string]any{"enabled": true}
				// A workspace-wide rule must not cause a write to hydrate 40k issues.
				data.SLARules = []domain.SLARule{{ID: "scale-ticker-rule", Enabled: true, TargetMinutes: 60}}
				for n := 1; n <= advancedScheduleSLAIssueBatch+1; n++ {
					data.IssueSLAs = append(data.IssueSLAs, domain.IssueSLA{ID: fmt.Sprintf("scale-ticker-sla-%d", n),
						IssueID: fmt.Sprintf("scale_%d", n), RuleID: "scale-ticker-rule", StartedAt: now, DueAt: deadline, Status: "active"})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if bounded {
				if report, err := repo.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
					t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
				}
				if err := repo.Close(); err != nil {
					t.Fatal(err)
				}
				t.Setenv("FLOW_BOUNDED_METADATA", "on")
				repo, err = store.OpenSQLiteTestFixture(path)
				if err != nil || !repo.BoundedMetadataEnabled() {
					t.Fatalf("open bounded store: %v", err)
				}
			}
			svc := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true}
			for _, pass := range []struct {
				name      string
				at        time.Time
				wantDone  int
				maxSQL    int64
				maxIssues int64
			}{
				{"idle", now, 0, 350, 100},
				// Each SLA can write an activity, notification and journal records.
				{"due", deadline.Add(time.Minute), advancedScheduleSLAIssueBatch, 550 + 50*advancedScheduleSLAIssueBatch, 150},
				{"drain", deadline.Add(2 * time.Minute), advancedScheduleSLAIssueBatch + 1, 550, 130},
			} {
				var sql, issueSQL atomic.Int64
				ctx := store.WithColdWork(store.WithSQLStatementObserver(t.Context(), func(query string) {
					sql.Add(1)
					if strings.Contains(query, "issue_records") {
						issueSQL.Add(1)
					}
				}), "delivery-scheduler")
				start := time.Now()
				if err := svc.processDueDeliveries(ctx, pass.at); err != nil {
					t.Fatal(err)
				}
				t.Logf("%s: %s, %d SQL statements (%d referring to issues)", pass.name, time.Since(start).Round(time.Millisecond), sql.Load(), issueSQL.Load())
				if sql.Load() > pass.maxSQL || issueSQL.Load() > pass.maxIssues {
					t.Errorf("%s exceeded sweep statement budget", pass.name)
				}
				data := advancedScheduleNative(t, repo, workspace)
				done := 0
				for _, sla := range data.IssueSLAs {
					if sla.Status != "active" {
						done++
					}
				}
				if len(data.IssueSLAs) != advancedScheduleSLAIssueBatch+1 || done != pass.wantDone {
					t.Fatalf("%s: %d advanced out of %d SLAs, want %d out of %d", pass.name, done, len(data.IssueSLAs), pass.wantDone, advancedScheduleSLAIssueBatch+1)
				}
			}
		})
	}
}
