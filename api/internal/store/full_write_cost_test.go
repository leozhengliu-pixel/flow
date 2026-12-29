package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Both arms reach the real journal flush. Roll back at the commit hook so
// the second arm sees exactly the same rows, ordinals and version counters.
func fullWriteImage(t *testing.T, tx *sqlTx, workspace, workspaceID, expectedEvent string) map[string][]string {
	t.Helper()
	ctx := t.Context()
	result := map[string][]string{}
	for _, table := range []string{"issue_records", "workspace_content_records", "workspace_metadata_records", "record_versions", "metadata_field_versions", "issue_label_tombstones", "issue_number_sequences", "issue_collection_counts", "metadata_search_documents", "issue_label_records", "issue_attribute_records", "issue_actor_records", "issue_activity_cycles", "issue_subscriber_records", "issue_search_documents", "issue_permission_records"} {
		rows, err := tx.QueryContext(ctx, "SELECT * FROM "+table+" WHERE workspace_key=?", workspace)
		if err != nil {
			t.Fatal(table, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		for rows.Next() {
			raw := make([][]byte, len(cols))
			args := make([]any, len(cols))
			for i := range args {
				args[i] = &raw[i]
			}
			if err := rows.Scan(args...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			encoded, err := json.Marshal(raw)
			if err != nil {
				rows.Close()
				t.Fatal(err)
			}
			result[table] = append(result[table], string(encoded))
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		slices.Sort(result[table])
	}
	// The event ID and wall clock come from mutateFull. Match the event and
	// its journal link, replacing just the generated transaction ID in payload.
	var eventID, kind string
	var payload, previous, actor, field, seq []byte
	if err := tx.QueryRowContext(ctx, `SELECT id,event_type,payload,previous_values,actor_id,aggregate_field,seq FROM domain_events WHERE workspace_id=? AND aggregate_id=?`, workspaceID, "cost-result").Scan(&eventID, &kind, &payload, &previous, &actor, &field, &seq); err != nil {
		t.Fatal(err)
	}
	if kind != expectedEvent {
		t.Fatalf("event type=%q want %q", kind, expectedEvent)
	}
	// The control uses an equally long import event with the same progress
	// checks. Only the committed event selects the optimized writer.
	event, err := json.Marshal([][]byte{[]byte("import.committed"), payload, previous, actor, field, seq})
	if err != nil {
		t.Fatal(err)
	}
	result["event"] = []string{string(event)}
	id := "rje:" + eventID
	var linked string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(journal_id),?) FROM record_journal_events WHERE event_id=? AND workspace_id=?`, id, eventID, workspaceID).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	var journal, epoch, number []byte
	if err := tx.QueryRowContext(ctx, `SELECT payload,authz_epoch,seq FROM record_journal WHERE id=? AND workspace_id=?`, linked, workspaceID).Scan(&journal, &epoch, &number); err != nil {
		t.Fatal(err)
	}
	var change CommittedChange
	if json.Unmarshal(journal, &change) != nil || change.TxID != linked || len(change.Records) == 0 {
		t.Fatal("missing journal records")
	}
	result["journal"] = []string{string(bytes.Replace(journal, []byte(linked), []byte("tx"), 1)), string(epoch), string(number), fmt.Sprint(id == linked)}
	return result
}

type fullWriteImageKey struct{}

func TestFullWriteRowsDifferential(t *testing.T) {
	compareFullWriteRows(t, 14, 1, []string{"plain", "project-label-parent-state-sla", "delete", "reorder", "project-reorder", "old-form", "stale-count", "state-repair"})
}

func TestFullWriteProjectStatements(t *testing.T) {
	compareFullWriteRows(t, 200, 20, []string{"plain"})
	compareFullWriteRows(t, 14, 200, []string{"plain", "mixed"})
}

func compareFullWriteRows(t *testing.T, count, imported int, cases []string) {
	t.Helper()
	f := journalScaleDatabase(t)
	ctx := WithColdWork(t.Context(), "workspace fixture")
	key := f.data.Workspace.URLKey
	now := utcDay(time.Now())
	projects := make([]domain.Project, count)
	for i := range projects {
		id := fmt.Sprintf("p%04d", i)
		projects[i] = domain.Project{ID: id, Name: id, TeamIDs: []string{f.data.Teams[0].ID}}
	}
	if f.dialect == "sqlite" && count == 14 && imported == 1 {
		projects[3].Name = "München"
		cases = append([]string{"text-project"}, cases...)
	}
	seedFullWriteProjects(t, f, projects, imported, now)
	// A missing search row must still be restored when the project matches.
	if _, err := f.db.ExecContext(ctx, `DELETE FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?`, key, projects[3].ID); err != nil {
		t.Fatal(err)
	}
	original := map[string]metadataRecord{}
	rows, err := f.db.QueryContext(ctx, `SELECT record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'`, key)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var data []byte
		var order int
		if err := rows.Scan(&id, &order, &data); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		original[id] = metadataRecord{data: data, order: order}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(original) != count {
		t.Fatalf("project records=%d: %v", len(original), err)
	}
	if f.dialect == "postgres" && count == 14 && imported == 1 {
		cases = append([]string{"head-alias", "tail-alias"}, cases...)
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			const projectStorage = `SELECT typeof(m.data),v.version FROM workspace_metadata_records m
				JOIN record_versions v USING(workspace_key,field,record_key)
				WHERE m.workspace_key=? AND m.field='projects' AND m.record_key=?`
			var version int64
			if name == "text-project" {
				id := projects[3].ID
				const update = "UPDATE workspace_metadata_records SET data=CAST(data AS %s) WHERE workspace_key=? AND field='projects' AND record_key=?"
				cast := func(kind string) {
					if _, err := f.db.ExecContext(ctx, fmt.Sprintf(update, kind), key, id); err != nil {
						t.Fatal(err)
					}
				}
				cast("TEXT")
				defer cast("BLOB")
				var storage string
				if err := f.db.QueryRowContext(ctx, projectStorage, key, id).Scan(&storage, &version); err != nil || storage != "text" {
					t.Fatalf("seed storage=%s: %v", storage, err)
				}
			}
			if name == "old-form" || name == "state-repair" {
				var raw []byte
				if err := f.db.QueryRowContext(ctx, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", key, "hold00000").Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if name == "state-repair" {
					var old domain.Issue
					if err := json.Unmarshal(raw, &old); err != nil {
						t.Fatal(err)
					}
					old.State.Type = "previous"
					var err error
					raw, err = issueRecordDetail(old)
					if err != nil {
						t.Fatal(err)
					}
				}
				if _, err := f.db.ExecContext(ctx, "UPDATE issue_records SET data=? WHERE workspace_key=? AND id=?", append([]byte("  "), raw...), key, "hold00000"); err != nil {
					t.Fatal(err)
				}
			}
			if name == "stale-count" {
				var raw []byte
				if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, key, projects[2].ID).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var project domain.Project
				if err := json.Unmarshal(raw, &project); err != nil {
					t.Fatal(err)
				}
				project.IssueCount = 999
				raw, err := marshalMetadataRecord(project)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.db.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?`, raw, key, project.ID); err != nil {
					t.Fatal(err)
				}
			}
			var want map[string][]string
			for _, control := range []bool{true, false} {
				work := context.WithValue(ctx, fullWriteImageKey{}, true)
				event := "import.committed"
				if control {
					event = "import.reference"
					// Ordinary writes also group stable journal pages. Keep the
					// reference on point deletes, as in compareJournalFlushWrites.
					work = WithRetryableEpochRead(work)
				}
				var mu sync.Mutex
				statements := map[string]int{}
				writes, identical, bodyKeys := 0, 0, 0
				var probes, activities, dirty, variableBytes, searchPages, searchReads, searchWrites int
				work = WithSQLStatementArgsObserverForTesting(work, func(q string, args []any) {
					mu.Lock()
					defer mu.Unlock()
					switch {
					case strings.HasPrefix(q, "SELECT CONCAT(LOWER(SHA2(CONVERT(content USING utf8mb4),256))"):
						searchPages++
						if len(args) > 66 || !strings.HasSuffix(q, " ORDER BY record_key FOR UPDATE") {
							t.Errorf("unexpected search page of %d keys", len(args)-2)
						}
					case strings.HasPrefix(q, "SELECT content<>? FROM metadata_search_documents"):
						searchReads++
					case strings.HasPrefix(q, "INSERT INTO metadata_search_documents(") && len(args) > 1 && args[1] == "projects":
						searchWrites++
					case strings.HasPrefix(q, "SELECT data,record_version FROM workspace_content_records"):
						probes++
					case strings.HasPrefix(q, contentRecordUpsertPrefix) && len(args) > 1 && args[1] == "activity":
						activities++
					case strings.HasPrefix(q, "DELETE") && strings.Contains(q, "FROM record_journal_dirty"):
						dirty++
					case strings.HasPrefix(q, "INSERT INTO issue_records_migrations("):
						variableBytes += len(args[1].(string))
					}
					words := strings.Fields(q)
					if len(words) > 2 {
						switch words[0] {
						case "INSERT", "DELETE", "UPDATE":
							i := 2
							if words[0] == "UPDATE" {
								i = 1
							}
							table, _, _ := strings.Cut(words[i], "(")
							statements[words[0]+" "+table]++
						}
					}
					if strings.HasPrefix(q, "INSERT INTO workspace_metadata_records(") && len(args) > 1 && args[1] == "projects" {
						writes++
						if len(args) == 5 {
							id, _ := args[2].(string)
							raw, _ := args[4].([]byte)
							stored, ok := original[id]
							if ok && args[3] == stored.order && bytes.Equal(stored.data, raw) {
								identical++
							}
						}
					}
					if strings.HasPrefix(q, "SELECT id,data FROM issue_records WHERE workspace_key=? AND ") {
						bodyKeys += len(args) - 1
					}
				})
				var got map[string][]string
				stop := errors.New("captured full write")
				hooks := f.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
					if tx.journalToken == "" || tx.context().Value(fullWriteImageKey{}) == nil {
						return
					}
					got = fullWriteImage(t, tx, key, f.data.Workspace.ID, event)
					if imported == 200 {
						got["transaction bill"] = []string{fmt.Sprint(tx.writtenBytes - variableBytes)}
						if len(noticeResultRows(t, tx, tx.journalToken, "SELECT record_key FROM record_journal_dirty WHERE tx_id=?")) != 0 {
							t.Error("undrained journal keys")
						}
					}
					if name == "text-project" {
						var storage string
						var after int64
						id := projects[3].ID
						if err := tx.QueryRowContext(ctx, projectStorage, key, id).Scan(&storage, &after); err != nil || storage != "blob" || after != version+1 {
							t.Errorf("control=%t storage=%s version=%d want blob/%d: %v", control, storage, after, version+1, err)
						}
						var change CommittedChange
						delta := RecordDelta{Key: RecordKey{Kind: "projects", ID: id}, Version: fmt.Sprint(after)}
						if json.Unmarshal([]byte(got["journal"][0]), &change) != nil || !slices.Contains(change.Records, delta) {
							t.Errorf("control=%t missing project journal delta %+v", control, delta)
						}
					}
					tx.writeErr = stop
				}})
				defer f.db.commitHooks.Store(hooks)
				err := f.MutateWorkspace(work, key, event, "cost-result", map[string]string{"title": "title"}, func(data *domain.Bootstrap) error {
					switch name {
					case "head-alias", "tail-alias", "project-reorder":
						if name == "project-reorder" {
							slices.Reverse(data.Projects)
						} else {
							alias := domain.Project{ID: data.Projects[0].ID + "\x00", Name: "Alias"}
							if name == "head-alias" {
								data.Projects = slices.Insert(data.Projects, 0, alias)
							} else {
								data.Projects = append(data.Projects, alias)
							}
						}
						data.Notifications = append(data.Notifications, domain.Notification{ID: "cost-notice", RecipientID: data.Viewer.ID, CreatedAt: now, UpdatedAt: now})
						return nil
					case "delete":
						data.Issues = data.Issues[1:]
						return nil
					case "reorder":
						slices.Reverse(data.Issues)
						return nil
					}
					j := &data.ImportJobs[0]
					j.Status, j.Rows, j.Imported, j.Progress, j.Checkpoint = "completed", nil, imported, 100, imported
					if name == "mixed" {
						data.Cycles = append(data.Cycles, domain.Cycle{ID: "cost-cycle", TeamID: data.Teams[0].ID, Number: 1, StartsAt: now, EndsAt: now.AddDate(0, 0, 7)})
						if data.Comments == nil {
							data.Comments = map[string][]domain.Comment{}
						}
					}
					added := make([]domain.Issue, imported)
					for i := range imported {
						number := count*10 + i + 1
						issue := domain.Issue{ID: fmt.Sprintf("issue_%d", number), Identifier: fmt.Sprintf("C-%d", number), Number: number, SortOrder: float64(number), SubscriberIDs: []string{data.Viewer.ID}, Version: 1, Title: "Imported", Team: data.Teams[0], State: data.States[0], Creator: data.Viewer, CreatedAt: now, UpdatedAt: now}
						if name == "project-label-parent-state-sla" {
							p := data.Projects[0]
							issue.Project = &domain.ProjectSummary{ID: p.ID, Name: p.Name}
							issue.Labels = []domain.IssueLabel{{ID: "cost-label", Name: "Imported"}}
							data.Labels = append(data.Labels, issue.Labels...)
							issue.State = domain.WorkflowState{ID: "cost-state", Name: "Started", Type: "started", TeamID: issue.Team.ID}
							data.States = append(data.States, issue.State)
							parent := &data.Issues[0]
							issue.ParentID = &parent.ID
							parent.SubIssueIDs = append(parent.SubIssueIDs, issue.ID)
							data.SLARules = append(data.SLARules, domain.SLARule{ID: "rule", Enabled: true, TargetMinutes: 60})
							data.IssueSLAs = append(data.IssueSLAs, domain.IssueSLA{ID: "sla", RuleID: "rule", IssueID: issue.ID, StartedAt: now, DueAt: now.Add(time.Hour), Status: "active"})
							data.SLAEvents = append(data.SLAEvents, domain.SLAEvent{ID: "start", SLAID: "sla", IssueID: issue.ID, Type: "started", CreatedAt: now})
						}
						added[imported-1-i] = issue
						if data.Activities == nil {
							data.Activities = map[string][]domain.ActivityEvent{}
						}
						data.Activities[issue.ID] = []domain.ActivityEvent{{ID: "activity-" + issue.ID, Type: "issue.imported", Actor: data.Viewer, CreatedAt: now, Metadata: domain.ActivityMetadata{"importId": j.ID}}}
						if name == "mixed" {
							item := &added[imported-1-i]
							if i%2 == 0 {
								item.State = domain.WorkflowState{ID: "cost-done", TeamID: issue.Team.ID, Type: "completed", Name: "Done"}
								if i == 0 {
									data.States = append(data.States, item.State)
								}
								item.CompletedAt = &now
							}
							cycle := "cost-cycle"
							item.CycleID = &cycle
							a := data.Activities[issue.ID][0]
							a.Metadata["cycle"], a.Metadata["initialCycle"] = cycle, cycle
							if i%10 == 0 {
								data.Comments[issue.ID] = []domain.Comment{{ID: "comment-" + issue.ID, Body: "Imported", User: data.Viewer, CreatedAt: now}}
							}
							if i == 0 {
								// The second occurrence replaces the first and its cycle links.
								a.Metadata = domain.ActivityMetadata{"cycleBefore": "previous"}
								data.Activities[issue.ID] = append(data.Activities[issue.ID], a)
							}
						}
					}
					data.Issues = append(added, data.Issues...)
					return nil
				})
				f.db.commitHooks.Store(hooks)
				if !errors.Is(err, stop) || got == nil {
					t.Fatalf("capture control=%t: %v", control, err)
				}
				mu.Lock()
				defer mu.Unlock()
				t.Logf("control=%t project writes=%d identical=%d body keys=%d", control, writes, identical, bodyKeys)
				if strings.HasSuffix(name, "-alias") && writes != count+1 {
					t.Errorf("project writes=%d want %d", writes, count+1)
				}
				if count == 200 {
					for _, op := range sortedKeys(statements) {
						t.Logf("%s %d", op, statements[op])
					}
					wantPages, wantReads, wantWrites := 0, 0, 4
					if control {
						wantWrites = count
					} else if f.dialect == "mysql" {
						// Four 64-key pages. Missing key 3 requires a single repair
						// and fresh reads of the remaining keys on its page.
						wantPages, wantReads, wantWrites = 4, 64-3, 1
					}
					if searchPages != wantPages || searchReads != wantReads || searchWrites != wantWrites {
						t.Errorf("project search pages/reads/writes=%d/%d/%d want %d/%d/%d", searchPages, searchReads, searchWrites, wantPages, wantReads, wantWrites)
					}
					if control && (writes != count || identical != count) {
						t.Errorf("expected %d identical project writes", count)
					}
				}
				if imported == 200 && name == "plain" {
					pages := 1
					if f.dialect == "sqlite" {
						pages = 3
					}
					if control {
						pages = imported
					}
					if activities != pages || statements["INSERT issue_actor_records"] != pages || statements["DELETE issue_activity_cycles"] != pages {
						t.Errorf("activity=%d actor=%d cycles=%d want %d", activities, statements["INSERT issue_actor_records"], statements["DELETE issue_activity_cycles"], pages)
					}
					if control && (probes != 200 || dirty < 512) || !control && (probes != 0 || dirty == 0 || dirty > 10) {
						t.Errorf("control=%t content probes=%d dirty deletes=%d", control, probes, dirty)
					}
				}
				if name == "plain" {
					expected := imported
					if control {
						expected += count * 10
					}
					if bodyKeys != expected {
						t.Errorf("body keys=%d want %d", bodyKeys, expected)
					}
				}
				if control {
					want = got
					continue
				}
				if name == "state-repair" && bodyKeys != count*10+imported {
					t.Errorf("expected full state validation, keys=%d", bodyKeys)
				}
				if len(got) != len(want) {
					t.Fatal("changed table set")
				}
				for table, rows := range want {
					if !reflect.DeepEqual(rows, got[table]) {
						t.Errorf("%s differs, rows %d vs %d", table, len(rows), len(got[table]))
					}
				}
				if name == "plain" && writes != 0 || name == "stale-count" && writes != 1 {
					t.Errorf("project writes=%d", writes)
				}
			}
		})
	}
}

// The peer deliberately keeps the issue version. The loaded body still
// determines whether a touched issue has to be retried.
func TestFullWritePeerComparison(t *testing.T) {
	for _, control := range []bool{true, false} {
		t.Run(fmt.Sprint("control=", control), func(t *testing.T) {
			cfg := journalScaleDatabaseConfig(t)
			f := openJournalScaleDatabase(t, cfg)
			key := f.data.Workspace.URLKey
			ctx := WithColdWork(t.Context(), "workspace fixture")
			event := "import.committed"
			if control {
				event = "import.reference"
			}
			now := utcDay(time.Now())
			issue := domain.Issue{ID: "cost-peer", Number: 1, Identifier: "C-1", Title: "Base", Version: 1, Creator: f.data.Viewer, Team: f.data.Teams[0], State: f.data.States[0], CreatedAt: now, UpdatedAt: now}
			if err := f.ImportIssues(ctx, key, []domain.Issue{issue}); err != nil {
				t.Fatal(err)
			}
			other, err := OpenDatabaseContext(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			for _, touch := range []bool{false, true} {
				calls, bodyKeys := 0, 0
				work := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
					if strings.HasPrefix(q, "SELECT id,data FROM issue_records WHERE workspace_key=? AND ") {
						bodyKeys += len(args) - 1
					}
				})
				issue.Title += " peer"
				err := f.MutateWorkspace(work, key, event, "cost-peer", nil, func(data *domain.Bootstrap) error {
					calls++
					if calls == 1 {
						if err := other.ImportIssues(ctx, key, []domain.Issue{issue}); err != nil {
							return err
						}
					}
					if touch {
						data.Issues[0].Description = "local"
					}
					return nil
				})
				want := 1
				if touch {
					want = 2
				}
				if err != nil || calls != want {
					t.Fatalf("touch=%t calls=%d want %d: %v", touch, calls, want, err)
				}
				expected := want
				if !control && !touch {
					expected = 0
				}
				if bodyKeys != expected {
					t.Errorf("peer body keys=%d want %d", bodyKeys, expected)
				}
				stored, err := f.readIssueRecords(ctx, key)
				if err != nil || len(stored) != 1 || stored[0].Title != issue.Title || (stored[0].Description == "local") != touch {
					t.Fatalf("unexpected peer result: %v", err)
				}
			}
			if err := f.MutateWorkspace(ctx, key, "test.full_projects", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = []domain.Project{{ID: "gone", Name: "Gone"}, {ID: "kept", Name: "Kept"}}
				data.Issues[0].Project = &domain.ProjectSummary{ID: "gone", Name: "Gone"}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.ReloadWorkspace(ctx, key); err != nil {
				t.Fatal(err)
			}
			// The peer removes a loaded project before the full writer locks it.
			deleted := false
			err = f.MutateWorkspace(ctx, key, event, "gone", nil, func(data *domain.Bootstrap) error {
				data.Notifications = append(data.Notifications, domain.Notification{ID: "peer-notice", RecipientID: f.data.Viewer.ID, Actor: f.data.Viewer, CreatedAt: now, UpdatedAt: now})
				if deleted {
					return nil
				}
				if len(data.Projects) != 2 || data.Projects[0].ID != "gone" {
					return errors.New("missing loaded project")
				}
				deleted = true
				_, err := other.db.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, key, "gone")
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			var total int
			var survivor string
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(record_key),'') FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'`, key).Scan(&total, &survivor); err != nil || total != 1 || survivor != "kept" {
				t.Fatalf("peer projects=%d survivor=%q: %v", total, survivor, err)
			}
		})
	}
}

func seedFullWriteProjects(t *testing.T, f scaleFixture, projects []domain.Project, imported int, now time.Time) {
	t.Helper()
	ctx := WithColdWork(t.Context(), "workspace fixture")
	key := f.data.Workspace.URLKey
	issues := make([]domain.Issue, 10*len(projects))
	for i := range issues {
		project := projects[i/10]
		id := fmt.Sprintf("hold%05d", i)
		team := f.data.Teams[0]
		issues[i] = domain.Issue{ID: id, Number: i + 1, Identifier: fmt.Sprintf("%s-%d", team.Key, i+1), Title: id, Version: 1,
			Team: domain.Team{ID: team.ID, Key: team.Key}, State: domain.WorkflowState{ID: f.data.States[0].ID, Type: f.data.States[0].Type},
			Creator: domain.User{ID: f.data.Viewer.ID}, Project: &domain.ProjectSummary{ID: project.ID, Name: project.Name},
			CreatedAt: now.AddDate(0, 0, -7), UpdatedAt: now.AddDate(0, 0, -1)}
	}
	for part := range slices.Chunk(issues, 1000) {
		if err := f.ImportIssues(ctx, key, part); err != nil {
			t.Fatal(err)
		}
		var rows []contentRecordRow
		for _, issue := range part {
			row, err := contentRecordRowFor(key, "activity", issue.ID, domain.ActivityEvent{ID: "a" + issue.ID, Type: "issue.updated", CreatedAt: issue.UpdatedAt, Actor: f.data.Viewer, Metadata: domain.ActivityMetadata{"titleBefore": "old"}})
			if err != nil {
				t.Fatal(err)
			}
			rows = append(rows, row)
		}
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeContentRecordRows(ctx, tx, rows); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.MutateWorkspace(ctx, key, "test.full_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = projects
		refreshProjectProgressHistories(data, now, f.db.projectProgressCompaction)
		input := make([]map[string]string, imported)
		for i := range input {
			input[i] = map[string]string{"title": "Imported"}
		}
		data.ImportJobs = []domain.ImportJob{{ID: "cost-result", UserID: data.Viewer.ID, Status: "running", CreatedAt: now, UpdatedAt: now, Rows: input, RowsTotal: imported}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.MutateWorkspace(ctx, key, "issue.updated", "hold00000", nil, func(*domain.Bootstrap) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := f.ReloadWorkspace(ctx, key); err != nil {
		t.Fatal(err)
	}
}

func TestFullWriteImportRollback(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := WithColdWork(t.Context(), "workspace fixture")
	key := f.data.Workspace.URLKey
	now := utcDay(time.Now())
	activities := map[string][]domain.ActivityEvent{}
	comments := map[string][]domain.Comment{}
	issues := make([]domain.Issue, 200)
	for i := range issues {
		id := fmt.Sprintf("added-%03d", i)
		issues[i] = domain.Issue{ID: id, Identifier: fmt.Sprintf("C-%d", i+1), Number: i + 1, Title: id, Version: 1, Team: f.data.Teams[0], State: f.data.States[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
		activities[id] = []domain.ActivityEvent{{ID: "event-" + id, Type: "issue.imported", Actor: f.data.Viewer, CreatedAt: now, Metadata: domain.ActivityMetadata{"cycle": "test-cycle"}}}
		comments[id] = []domain.Comment{{ID: "comment-" + id, Body: id, User: f.data.Viewer, CreatedAt: now}}
	}
	head := scaleHead(t, f)
	baseline := f.MetadataWorkUsedForTesting()
	check := func(t *testing.T) {
		t.Helper()
		if used := f.MetadataWorkUsedForTesting(); used != baseline {
			t.Errorf("work after rollback=%d want %d", used, baseline)
		}
		for _, q := range []string{
			"issue_records WHERE workspace_key=?",
			"workspace_content_records WHERE workspace_key=? AND kind IN ('activity','comment','issue_field_history')",
			"issue_actor_records WHERE workspace_key=?",
			"issue_activity_cycles WHERE workspace_key=?",
			"record_versions WHERE workspace_key=? AND field IN ('issues','activities','comments','issue_field_history')",
			"record_journal_dirty WHERE workspace_key=?",
		} {
			var n int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+q, key).Scan(&n); err != nil || n != 0 {
				t.Fatalf("%s: %d after rollback: %v", q, n, err)
			}
		}
		if scaleHead(t, f) != head {
			t.Fatal("journal advanced after rollback")
		}
	}
	t.Run("collision", func(t *testing.T) {
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		// Supply a conflicting key after the comparison, halfway through the
		// page. The same transaction makes the collision deterministic on SQLite.
		injected := false
		work := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if injected || !strings.HasPrefix(q, contentRecordUpsertPrefix) || len(args) < 30 || args[1] != "activity" {
				return
			}
			injected = true
			start := (len(args) / 10 / 2) * 10
			if _, err := tx.ExecContext(ctx, contentRecordUpsertPrefix+contentRecordTuple, args[start:start+10]...); err != nil {
				t.Fatal(err)
			}
		})
		work = context.WithValue(work, importContentKey{}, f.SQLiteStore)
		err = syncContentRecordsFrom(work, tx, key, "activity", activities, f.data, map[contentRecordKey]recordFingerprint{})
		if !injected || !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("injected=%t conflict=%v", injected, err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		check(t)
	})
	t.Run("comment", func(t *testing.T) {
		// The mention check runs after the comment page and all activity
		// pages have been written. Exercise the full transaction rollback.
		var mentions []any
		for i := range 21 {
			mentions = append(mentions, map[string]any{"type": "mention", "attrs": map[string]any{"id": fmt.Sprintf("app_%d", i)}})
		}
		comments[issues[100].ID][0].BodyData = map[string]any{"content": mentions}
		var written, commentPage int
		work := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if !strings.HasPrefix(q, contentRecordUpsertPrefix) || len(args) < 10 {
				return
			}
			switch args[1] {
			case "activity":
				written += len(args) / 10
			case "comment":
				commentPage = len(args) / 10
			}
		})
		err := f.MutateWorkspace(work, key, "import.committed", "rollback", nil, func(data *domain.Bootstrap) error {
			data.Issues, data.Activities, data.Comments = issues, activities, comments
			return nil
		})
		if !errors.Is(err, ErrIssueQuery) || written != len(issues) || commentPage < 2 {
			t.Fatalf("activities=%d comment page=%d: %v", written, commentPage, err)
		}
		check(t)
	})
}
