package main

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Model a database whose default changed after catalog migration 25.
// Only the disposable schema created here may be converted.
func projectCollationDatabase(t *testing.T, upgraded bool) store.DatabaseConfig {
	t.Helper()
	config := store.DatabaseConfig{Driver: "mysql", URL: scratchWorkspaceMySQLURL(t, "collation"), MaxOpenConns: 4}
	db := (&scaleDatabase{config: config}).sqlDB(t)
	defer db.Close()
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, "ALTER DATABASE CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci"); err != nil {
		t.Fatal(err)
	}
	if !upgraded {
		return config
	}
	repo, err := store.OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	// Keep the journal and subsequent migrations at the new default. The body
	// and checkpoint tables stay with the documents they are joined to.
	rows, err := db.QueryContext(ctx, `SELECT table_name FROM information_schema.tables
 WHERE table_schema=DATABASE() AND table_type='BASE TABLE'
 AND table_name NOT LIKE 'record_journal%'
 AND table_name NOT IN ('workspace_record_journal_heads','workspace_authz_epochs','record_versions','metadata_field_versions',
 'bounded_metadata_write_stage','bounded_metadata_write_chunks','document_checkpoint_rollout','post_commit_jobs','issue_label_tombstones',
 'project_progress_coverage','metadata_search_index_rules') ORDER BY table_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, table)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// Both sides of a foreign key change here, one table at a time.
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "SET SESSION foreign_key_checks=0"); err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE `"+strings.ReplaceAll(table, "`", "``")+"` CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
			t.Fatalf("convert %s: %v", table, err)
		}
	}
	for table, want := range map[string]string{"workspace_states": "utf8mb4_unicode_ci", "workspace_authz_epochs": "utf8mb4_0900_ai_ci", "workspace_record_journal_heads": "utf8mb4_0900_ai_ci"} {
		var got string
		if err := db.QueryRowContext(ctx, `SELECT collation_name FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=? AND column_name='workspace_id'`, table).Scan(&got); err != nil || got != want {
			t.Fatalf("%s workspace ID collation %q: %v", table, got, err)
		}
	}
	return config
}

func TestMySQLMixedCollationWrites(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") != "mysql" {
		t.Skip("MySQL collations")
	}
	for _, layout := range []string{"ordinary", "upgraded"} {
		t.Run(layout, func(t *testing.T) {
			config := projectCollationDatabase(t, layout == "upgraded")
			db := (&scaleDatabase{config: config}).sqlDB(t)
			defer db.Close()
			repo := openScaleServerTestStore(t, config)
			if !repo.SmallRecordWritesEnabled() || !repo.RecordJournalReady() {
				t.Fatal("expected journaled record writes")
			}
			f := resourceAccessScaleFixture(t, repo)
			ctx := t.Context()
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			api := f.host.URL + "/api/"
			doc := authRequest[domain.Document](t, f.admin, "POST", api+"documents", map[string]string{"title": "Plan", "content": "Draft"}, ws, 201)
			path := api + "documents/" + doc.ID
			saved := authRequest[domain.Document](t, f.admin, "PATCH", path, map[string]string{"content": "Ready"}, ws, 200)
			read := authRequest[domain.Document](t, f.admin, "GET", path, nil, ws, 200)
			docs := authRequest[[]domain.Document](t, f.admin, "GET", api+"documents", nil, ws, 200)
			if saved.Content != "Ready" || read.Content != saved.Content || !slices.ContainsFunc(docs, func(d domain.Document) bool { return d.ID == doc.ID }) {
				t.Fatal("document save or directory mismatch")
			}

			project := authRequest[domain.Project](t, f.admin, "POST", api+"projects", map[string]any{"name": "Delivery", "teamIds": []string{team}}, ws, 201)
			detail := api + "projects/" + project.ID
			updated := authRequest[domain.Project](t, f.admin, "PATCH", detail, map[string]string{"summary": "On track"}, ws, 200)
			projects := authRequest[store.ProjectRecordPage](t, f.admin, "GET", api+"projects", nil, ws, 200)
			if updated.Summary != "On track" || !slices.ContainsFunc(projects.Items, func(p domain.Project) bool { return p.ID == project.ID }) {
				t.Fatal("project summary or directory mismatch")
			}
			links := detail + "/resources"
			link := authRequest[domain.ProjectResource](t, f.admin, "POST", links, map[string]string{"title": "Plan", "url": "https://example.test/plan"}, ws, 201)
			edited := authRequest[domain.ProjectResource](t, f.admin, "PATCH", links+"/"+link.ID, map[string]string{"title": "Revised"}, ws, 200)
			opened := authRequest[domain.Project](t, f.admin, "GET", detail, nil, ws, 200)
			if edited.Title != "Revised" || !slices.ContainsFunc(opened.Resources, func(r domain.ProjectResource) bool { return r.ID == link.ID && r.Title == edited.Title }) {
				t.Fatal("project resource mismatch")
			}
			authRequest[any](t, f.admin, "DELETE", links+"/"+link.ID, nil, ws, 204)

			issue := authRequest[domain.Issue](t, f.admin, "POST", api+"issue-records", map[string]string{"title": "Follow up", "teamId": team, "projectId": project.ID}, ws, 201)
			target := api + "issue-records/" + issue.ID
			changed := authRequest[domain.Issue](t, f.admin, "PATCH", target, map[string]string{"title": "Review"}, ws, 200)
			comment := authRequest[domain.Comment](t, f.admin, "POST", target+"/comments", map[string]string{"body": "Reviewed"}, ws, 201)
			if changed.Title != "Review" || comment.Body != "Reviewed" {
				t.Fatal("issue edit or comment mismatch")
			}
			authRequest[any](t, f.admin, "DELETE", target, nil, ws, 204)
			authRequest[any](t, f.admin, "DELETE", path, nil, ws, 204)
			entry := authRequest[domain.TrashEntry](t, f.admin, "GET", api+"resource-windows/trash?resourceId="+doc.ID, nil, ws, 200)
			restored := authRequest[domain.Document](t, f.admin, "POST", api+"trash/"+entry.ID+"/restore", nil, ws, 200)
			if restored.ID != doc.ID || restored.Content != saved.Content {
				t.Fatal("wrong restored document")
			}
			_, member := resourceAccessScaleJoin(t, f, "Reviewer", ws+"@example.test", "member", team)
			promoted := authRequest[domain.WorkspaceMember](t, f.admin, "PATCH", api+"workspaces/"+ws+"/members/"+member.ID, map[string]string{"role": "admin"}, "", 200)
			if promoted.Role != "admin" {
				t.Fatal("wrong member role")
			}

			now := time.Now().UTC()
			if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), ws, "test.maintenance", "", nil, func(data *domain.Bootstrap) error {
				settings := data.TeamSettings[team]
				settings.AutoArchiveMonths = 1
				data.TeamSettings[team] = settings
				data.CycleSettings = map[string]domain.CycleSettings{team: {Enabled: true, AutoCreate: true, DurationWeeks: 2, UpcomingCount: 2}}
				data.Cycles = []domain.Cycle{{ID: "cycle_due", TeamID: team, Number: 1, Status: "upcoming", StartsAt: now.AddDate(0, 0, -2), EndsAt: now.AddDate(0, 0, 11), CreatedAt: now, UpdatedAt: now}}
				for i := range data.Projects {
					if data.Projects[i].ID == project.ID {
						data.Projects[i].Status = domain.ProjectStatus{Type: "completed"}
						data.Projects[i].UpdatedAt = now.AddDate(-1, 0, 0)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.service.maintainTeamSettings(ctx, ws, now); err != nil {
				t.Fatal(err)
			}
			archived := authRequest[domain.Project](t, f.admin, "GET", detail, nil, ws, 200)
			if archived.ArchivedAt == nil || len(archived.Resources) != 0 {
				t.Fatal("expected archived project without resources")
			}
			if err := f.service.maintainCycleSchedule(ctx, ws, now); err != nil {
				t.Fatal(err)
			}
			if err := repo.ReloadWorkspace(ctx, ws); err != nil {
				t.Fatal(err)
			}
			cycles, found, err := repo.BeginCycleScheduleRead(ctx, ws)
			if err != nil || !found {
				t.Fatalf("cycle read: %v", err)
			}
			defer cycles.Close()
			if currentCycle(&cycles.Data, team) == nil {
				t.Fatal("missing current cycle")
			}
			// Events are numbered after their commit. A reload in between is
			// complete, but its journal boundary ends before the last number.
			current, reloads := repo.InstalledWorkspaceCurrent(ctx, ws), 0
			for deadline := time.Now().Add(5 * time.Second); !current && time.Now().Before(deadline); reloads++ {
				time.Sleep(50 * time.Millisecond)
				if err := repo.ReloadWorkspace(ctx, ws); err != nil {
					t.Fatal(err)
				}
				current = repo.InstalledWorkspaceCurrent(ctx, ws)
			}
			t.Logf("journal boundary current=%t after %d further reloads", current, reloads)
			if !current {
				state, err := repo.WorkspacePeerState(ctx, ws)
				var dirty, unnumbered, events, sequencing int
				if scan := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM record_journal_dirty),
 (SELECT COUNT(*) FROM record_journal WHERE seq IS NULL),(SELECT COUNT(*) FROM record_journal_event_pending),
 (SELECT COUNT(*) FROM domain_event_sequencing)`).Scan(&dirty, &unnumbered, &events, &sequencing); scan != nil {
					t.Error(scan)
				}
				t.Errorf("reloaded journal boundary is not current: state=%+v err=%v dirty=%d unnumbered=%d events=%d sequencing=%d", state, err, dirty, unnumbered, events, sequencing)
			}
			if n, err := repo.PruneRecordJournal(ctx, f.data.Workspace.ID, now.Add(time.Hour), 0); err != nil || n == 0 {
				t.Fatalf("pruned %d journal entries: %v", n, err)
			}
		})
	}
}
