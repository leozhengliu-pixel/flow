package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func projectProgressFixtureCursor(t *testing.T, f scaleFixture, project string) string {
	t.Helper()
	var seq int64
	if err := f.db.QueryRowContext(t.Context(), `SELECT source_seq FROM project_progress_coverage WHERE workspace_id=? AND project_hash=?`, f.data.Workspace.ID, progressJobKey(f.data.Workspace.ID, project)).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	return strconv.FormatInt(seq, 10)
}

func TestProjectProgressOutboxPrunedSource(t *testing.T) {
	testPrunedProgressSource(t, false)
}

func TestProjectProgressLegacyPruneFloor(t *testing.T) {
	testPrunedProgressSource(t, true)
}

func testPrunedProgressSource(t *testing.T, legacy bool) {
	t.Helper()
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, false)
	job := claimProjectProgressFixture(t, view, workspace)
	want, err := f.RecordJournalEventSeq(ctx, job.Subject)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	scaleEvent(t, f, tx, []byte("{}"))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if scaleHead(t, f) == want {
		t.Fatal("missing unrelated higher cursor")
	}
	if _, err := f.PruneRecordJournal(ctx, f.data.Workspace.ID, time.Now().Add(time.Hour), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.RecordJournalEventSeq(ctx, job.Subject); err == nil {
		t.Fatal("source mapping survived prune")
	}
	var saved int64
	if err := f.db.QueryRowContext(ctx, `SELECT source_seq FROM post_commit_jobs WHERE id=?`, job.ID).Scan(&saved); err != nil || strconv.FormatInt(saved, 10) != want {
		t.Fatalf("retained seq=%d want=%s err=%v", saved, want, err)
	}
	if legacy {
		// Older pruners did not save the source cursor on the queue row.
		if _, err := f.db.ExecContext(ctx, "UPDATE post_commit_jobs SET source_seq=NULL WHERE id=?", job.ID); err != nil {
			t.Fatal(err)
		}
		var floor int64
		wid := f.data.Workspace.ID
		if err := f.db.QueryRowContext(ctx, "SELECT pruned FROM workspace_record_journal_heads WHERE workspace_id=?", wid).Scan(&floor); err != nil || floor <= 0 {
			t.Fatalf("floor=%d err=%v", floor, err)
		}
		want = strconv.FormatInt(floor, 10)
		// A missing mapping alone cannot distinguish an old event from
		// one that is still awaiting its sequence number.
		if _, err := f.db.ExecContext(ctx, "INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)", wid, job.Subject, time.Now().Add(time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		checked := false
		trace := WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "SELECT pruned FROM workspace_record_journal_heads h") {
				checked = true
			}
		})
		if err := view.RunProjectProgressJob(trace, job); !checked || !errors.Is(err, ErrRecordJournalUnavailable) {
			t.Fatalf("floor checked=%t err=%v", checked, err)
		}
		if _, err := f.db.ExecContext(ctx, "DELETE FROM domain_event_sequencing WHERE workspace_id=? AND event_id=?", wid, job.Subject); err != nil {
			t.Fatal(err)
		}
	}
	if err := view.RunProjectProgressJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got := projectProgressFixtureCursor(t, f, "p21-project"); got != want {
		t.Fatalf("covered %s, want exact source %s", got, want)
	}
}

func TestProjectProgressOutboxLateSequencing(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	if f.dialect == "sqlite" {
		t.Skip("SQLite numbers records in the writer transaction")
	}
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	prior := scaleIssuePhysical(t, view, workspace, "projects")
	f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) { tx.sequencing = nil }})
	defer f.db.commitHooks.Store(nil)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, false)
	f.db.commitHooks.Store(nil)
	job := claimProjectProgressFixture(t, view, workspace)
	// A fresh commit remains its writer's responsibility. Keep the claim
	// intact until the source transaction really has a journal cursor.
	if _, err := f.db.ExecContext(ctx, `UPDATE domain_event_sequencing SET created_ms=? WHERE workspace_id=?`, time.Now().Add(time.Hour).UnixMilli(), f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	if err := view.RunProjectProgressJob(ctx, job); !errors.Is(err, ErrRecordJournalUnavailable) {
		t.Fatalf("unnumbered source: %v", err)
	}
	if !reflect.DeepEqual(prior, scaleIssuePhysical(t, view, workspace, "projects")) {
		t.Fatal("progress changed before a source cursor was available")
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE domain_event_sequencing SET created_ms=0 WHERE workspace_id=?`, f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	if err := view.RunProjectProgressJob(ctx, job); err != nil {
		t.Fatalf("rescue required another scheduler pass: %v", err)
	}
	want, err := f.RecordJournalEventSeq(ctx, job.Subject)
	if err != nil {
		t.Fatal(err)
	}
	if got := projectProgressFixtureCursor(t, f, "p21-project"); got != want {
		t.Fatalf("covered %s after rescue, want %s", got, want)
	}
}

func prepareProgressFixturePage(t *testing.T, view *SQLiteStore, job PostCommitJob) (*ResourceRead, progressPage) {
	t.Helper()
	owner := &ResourceRead{store: view}
	input := &issueHotInputs{store: view}
	t.Cleanup(owner.Close)
	t.Cleanup(input.close)
	if err := owner.reserve(t.Context(), 2<<20); err != nil {
		t.Fatal(err)
	}
	page, err := view.projectProgressPage(t.Context(), job, owner, input)
	if err != nil {
		t.Fatal(err)
	}
	return owner, page
}

func TestProjectProgressOutboxOlderPageCannotOverwriteNewer(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	updated := scaleIssuePersistenceUpdate(t, view, workspace, issue, false)
	older := claimProjectProgressFixture(t, view, workspace)
	owner, stale := prepareProgressFixturePage(t, view, older)
	estimate := float64(17)
	if _, err := view.UpdateIssueRecord(ctx, workspace, issue.ID, &updated.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{Estimate: &estimate}}, func(_ *domain.Bootstrap, current *domain.Issue) error { current.Estimate = &estimate; return nil }); err != nil {
		t.Fatal(err)
	}
	newer := claimProjectProgressFixture(t, view, workspace)
	if older.ID == newer.ID {
		t.Fatal("second job was not independently claimed")
	}
	if err := view.RunProjectProgressJob(ctx, newer); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	if err := view.publishProjectProgress(ctx, older, owner, stale); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("stale publication: %v", err)
	}
	if err := view.RunProjectProgressJob(ctx, older); err != nil {
		t.Fatal(err)
	}
	project := documentPointStoredProject(t, f, issue.Project.ID)
	if len(project.ProgressHistory) == 0 || project.ProgressHistory[len(project.ProgressHistory)-1].CompletedEstimate != estimate || scaleHead(t, f) != head {
		t.Fatal("replay changed the current result or published twice")
	}
}

func TestProjectProgressOutboxRecreatedProject(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, false)
	job := claimProjectProgressFixture(t, view, workspace)
	owner, stale := prepareProgressFixturePage(t, view, job)
	if _, err := f.db.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, issue.Project.ID); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	today := utcDay(time.Now().UTC()).Format("2006-01-02")
	journalScalePut(t, tx, workspace, "projects", issue.Project.ID, domain.Project{ID: issue.Project.ID, Name: "Replacement", StartDate: &today})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := view.publishProjectProgress(ctx, job, owner, stale); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("stale project version: %v", err)
	}
	replacement := documentPointStoredProject(t, f, issue.Project.ID)
	if replacement.Name != "Replacement" || len(replacement.ProgressHistory) != 0 {
		t.Fatal("stale page affected replacement")
	}
	if err := view.RunProjectProgressJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	replacement = documentPointStoredProject(t, f, issue.Project.ID)
	if replacement.Name != "Replacement" || len(replacement.ProgressHistory) != 1 {
		t.Fatal("replay did not use replacement start date")
	}
}

func TestProjectProgressOutboxMigration(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	// A previous server version only names the original columns.
	id := "legacy_" + f.data.Workspace.ID
	if _, err := f.db.ExecContext(ctx, `INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,data) VALUES(?,?,?,?,?)`, id, workspace, PostCommitDiscard, int64(0), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := f.createProjectProgressCoverage(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM post_commit_jobs WHERE id=? AND source_seq IS NULL`, id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("legacy row n=%d err=%v", n, err)
	}
}

func TestProjectProgressOutboxInlineRecovery(t *testing.T) {
	for _, stage := range []string{"restore", "reorder", "missing", "mixed"} {
		t.Run(stage, func(t *testing.T) {
			f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
			ctx, workspace, id := t.Context(), f.data.Workspace.URLKey, issue.Project.ID
			view := scaleIssuePersistenceView(t, f, true, false)
			scaleIssuePersistenceUpdate(t, view, workspace, issue, false)
			job := claimProjectProgressFixture(t, view, workspace)
			change := func(projects []domain.Project) {
				t.Helper()
				err := f.MutateWorkspace(WithColdWork(ctx, "inline progress fixture"), workspace, "test.progress_transition", "", nil, func(data *domain.Bootstrap) error {
					data.Projects = projects
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			pending := func(want int) {
				t.Helper()
				var n int
				if err := view.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE id=?", job.ID).Scan(&n); err != nil || n != want {
					t.Fatalf("pending=%d want=%d err=%v", n, want, err)
				}
			}
			if stage == "mixed" {
				var raw []byte
				if err := view.db.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", workspace).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var root map[string]json.RawMessage
				if err := json.Unmarshal(raw, &root); err != nil {
					t.Fatal(err)
				}
				root["projects"] = json.RawMessage(`[{"id":"prefix"}]`)
				raw, err := json.Marshal(root)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = view.db.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", raw, workspace); err != nil {
					t.Fatal(err)
				}
				if err = view.RunProjectProgressJob(ctx, job); !errors.Is(err, ErrBoundedMetadataCoverage) {
					t.Fatalf("mixed storage accepted: %v", err)
				}
				pending(1)
				return
			}
			first := domain.Project{ID: id, Name: "Restored"}
			second := domain.Project{ID: id, Name: "Other", Description: "untouched"}
			if stage == "restore" || stage == "missing" {
				change([]domain.Project{{ID: "other", Name: "Remaining"}})
				owner, empty := prepareProgressFixturePage(t, view, job)
				if empty.project.ID != "" {
					t.Fatal("expected missing project")
				}
				if stage == "missing" {
					if err := view.publishProjectProgress(ctx, job, owner, empty); err != nil {
						t.Fatal(err)
					}
					pending(0)
					return
				}
				change([]domain.Project{first, second})
				if err := view.publishProjectProgress(ctx, job, owner, empty); !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("stale deletion acknowledged: %v", err)
				}
				pending(1)
			} else {
				change([]domain.Project{second, first})
				owner, old := prepareProgressFixturePage(t, view, job)
				change([]domain.Project{first, second})
				if err := view.publishProjectProgress(ctx, job, owner, old); !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("stale order acknowledged: %v", err)
				}
				pending(1)
			}
			if inline, err := metadataFieldStoredInline(ctx, view.db, view.dialect, workspace, "projects"); err != nil || !inline {
				t.Fatalf("inline=%v err=%v", inline, err)
			}
			read := func() []domain.Project {
				t.Helper()
				tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				rows, err := readFullProjectRecords(ctx, tx, workspace, true)
				if err != nil || len(rows) != 2 {
					t.Fatalf("projects=%d err=%v", len(rows), err)
				}
				return rows
			}
			before := read()
			if err := view.RunProjectProgressJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			pending(0)
			after := read()
			h := after[0].ProgressHistory
			if after[0].Name != first.Name || len(h) == 0 || h[len(h)-1].CompletedEstimate != 7 || !reflect.DeepEqual(after[1], before[1]) {
				t.Fatalf("wrong occurrence or history: name=%s history=%d other changed=%v", after[0].Name, len(h), !reflect.DeepEqual(after[1], before[1]))
			}
		})
	}
}

func TestProjectProgressOutboxSourcePrecedence(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	prefix := "pg" + progressJobKey(workspace.ID, "project") + ":"
	job := PostCommitJob{ID: prefix + "claimed", Workspace: workspace.URLKey, Kind: PostCommitProjectProgress, Token: "held", Subject: "claimed", IDs: []string{"project"}}
	peer := prefix + "another"
	journalID := progressJobKey(workspace.ID, "source")
	const insert = "INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,claim_token,data) VALUES(?,?,?,1,?,?)"
	exec(insert, job.ID, job.Workspace, job.Kind, job.Token, []byte(`{"subject":"claimed","ids":["project"]}`))
	exec(insert, peer, job.Workspace, job.Kind, "", []byte("{"))
	exec("INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,NULL,'0',?,?)", journalID, workspace.ID, []byte("{}"), formatStoredTime(time.Now()))
	exec("INSERT INTO record_journal_events(event_id,journal_id,workspace_id) VALUES(?,?,?)", job.Subject, journalID, workspace.ID)
	collect := func(token string, want error) progressPage {
		t.Helper()
		page := progressPage{workspaceID: workspace.ID}
		claim := job
		claim.Token = token
		reads := 0
		path := WithSQLStatementObserver(ctx, func(string) { reads++ })
		if err := page.collect(path, tx, claim, prefix); !errors.Is(err, want) {
			t.Fatalf("collect: %v, want %v", err, want)
		}
		if f.dialect == "mysql" && (want == ErrPostCommitLeaseLost || want == nil) && reads != 1 {
			t.Errorf("collect: %d statements, want only the claim page", reads)
		}
		return page
	}
	collect("lost", ErrPostCommitLeaseLost)
	collect("held", ErrRecordJournalUnavailable)
	exec("UPDATE post_commit_jobs SET source_seq=8,data=? WHERE id=?", []byte(`{"subject":"another","ids":["project"]}`), peer)
	collect("held", ErrRecordJournalUnavailable)
	exec("UPDATE record_journal SET seq=9 WHERE id=?", journalID)
	mixed := progressPage{workspaceID: workspace.ID}
	if err := mixed.collect(ctx, tx, job, prefix); err != nil || mixed.seq != 9 || len(mixed.jobs) != 1 || mixed.jobs[0] != peer {
		t.Fatalf("mixed page: cursor %d, jobs %v: %v", mixed.seq, mixed.jobs, err)
	}
	exec("UPDATE post_commit_jobs SET source_seq=7 WHERE id=?", job.ID)
	exec("DELETE FROM record_journal_events WHERE journal_id=?", journalID)
	exec("DELETE FROM record_journal WHERE id=?", journalID)
	page := collect("held", nil)
	if page.seq != 8 || len(page.jobs) != 1 || page.jobs[0] != peer {
		t.Fatalf("retained page: cursor %d, jobs %v", page.seq, page.jobs)
	}
}
