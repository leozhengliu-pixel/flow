package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func addFullWritePair(data *domain.Bootstrap) error {
	now := utcDay(time.Now())
	if data.Activities == nil {
		data.Activities = map[string][]domain.ActivityEvent{}
	}
	for range 2 {
		n := len(data.Issues) + 1
		id := fmt.Sprintf("issue_%d", n)
		issue := domain.Issue{ID: id, Number: n, Identifier: fmt.Sprintf("C-%d", n), Version: 1, Title: id, Team: data.Teams[0], State: data.States[0], Creator: data.Viewer, CreatedAt: now, UpdatedAt: now}
		data.Issues = append([]domain.Issue{issue}, data.Issues...)
		data.Activities[id] = []domain.ActivityEvent{{ID: "activity_" + id, Type: "issue.imported", Actor: data.Viewer, CreatedAt: now}}
	}
	return nil
}

func TestFullWriteSearchFindability(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := WithColdWork(t.Context(), "workspace fixture")
	key := f.data.Workspace.URLKey
	projects := make([]domain.Project, 12)
	for i := range projects {
		projects[i] = domain.Project{ID: fmt.Sprintf("find%02d", i), Name: fmt.Sprintf("Kestrel01 Falcon01 note%04d", i), TeamIDs: []string{f.data.Teams[0].ID}}
	}
	seedFullWriteProjects(t, f, projects, 2, utcDay(time.Now()))
	if _, err := f.db.ExecContext(ctx, "UPDATE metadata_search_documents SET content='old' WHERE workspace_key=? AND field='projects' AND record_key IN ('find01','find04','find07','find10')", key); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "DELETE FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key='find06'", key); err != nil {
		t.Fatal(err)
	}
	var updates, inserts int
	work := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.HasPrefix(q, "UPDATE metadata_search_documents SET content=?") && len(args) > 2 && args[2] == "projects" {
			updates++
		}
		if strings.HasPrefix(q, "INSERT INTO metadata_search_documents(") && len(args) > 1 && args[1] == "projects" {
			inserts++
			if f.dialect == "mysql" && (len(args) != 4 || args[2] != "find06" || strings.Contains(q, "ON DUPLICATE")) {
				t.Error("only the missing document should be inserted")
			}
		}
	})
	if err := f.MutateWorkspace(work, key, "import.committed", "cost-result", nil, addFullWritePair); err != nil {
		t.Fatal(err)
	}
	if f.dialect == "mysql" && (updates != 4 || inserts != 1) {
		t.Errorf("project updates=%d inserts=%d", updates, inserts)
	}
	selection, values := f.metadataTermSelection("Kestrel01")
	rows, err := f.db.QueryContext(ctx, selection, append([]any{key, "projects"}, values...)...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		found[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		if !found[p.ID] {
			t.Errorf("search missed %s", p.ID)
		}
	}
}

func TestFullWriteEventScope(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := WithColdWork(t.Context(), "workspace fixture")
	key := f.data.Workspace.URLKey
	now := utcDay(time.Now())
	projects := []domain.Project{{ID: "first", Name: "First"}, {ID: "second", Name: "Second"}, {ID: "last", Name: "Last"}}
	for i := range projects {
		projects[i].TeamIDs = []string{f.data.Teams[0].ID}
	}
	seedFullWriteProjects(t, f, projects, 1, now)
	revisions := func() [3]int64 {
		t.Helper()
		var out [3]int64
		for i, kind := range []string{cacheKindMetadata, cacheKindSearchIndex, cacheKindIssues} {
			n, err := f.cacheRevision(ctx, f.db, key, kind)
			if err != nil {
				t.Fatal(err)
			}
			out[i] = n
		}
		return out
	}
	for _, id := range []string{"current", "missing"} {
		if id == "missing" {
			if _, err := f.db.ExecContext(ctx, "DELETE FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key='first'", key); err != nil {
				t.Fatal(err)
			}
		}
		want := revisions()
		if f.dialect != "mysql" {
			want[0]++
		}
		want[2]++
		var writes, bodies int
		work := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.HasPrefix(q, "INSERT INTO workspace_metadata_records(") && len(args) > 1 && args[1] == "projects" {
				writes++
			}
			if strings.HasPrefix(q, "SELECT id,data FROM issue_records WHERE workspace_key=? AND ") {
				bodies += len(args) - 1
			}
		})
		if err := f.MutateWorkspace(work, key, "coding.approval_requested", id, nil, func(data *domain.Bootstrap) error {
			data.Notifications = append(data.Notifications, domain.Notification{ID: "notice-" + id, RecipientID: f.data.Viewer.ID, Actor: f.data.Viewer, CreatedAt: now, UpdatedAt: now})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got := revisions(); got != want || writes != len(projects) || bodies != 10*len(projects) {
			t.Errorf("%s revisions=%v want %v projects=%d body keys=%d", id, got, want, writes, bodies)
		}
		var n int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key='first'", key).Scan(&n); err != nil || n != 1 {
			t.Fatalf("search documents=%d: %v", n, err)
		}
		if err := f.ReloadWorkspace(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFullWriteContentAliases(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := WithColdWork(t.Context(), "workspace fixture")
	key := f.data.Workspace.URLKey
	for _, tc := range []struct{ name, r1, r2, a, b string }{
		{"fold", "i1", "I1", "A", "a"},
		{"resource", "i1", "I1", "one", "two"},
		{"unicode", "i1", "i2", "one", "é"},
		{"resource-nul", "r", "r\x00", "one", "two"},
		{"id-nul", "r", "s", "one", "two\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			activities := map[string][]domain.ActivityEvent{}
			comments := map[string][]domain.Comment{}
			for i, id := range []string{tc.a, tc.b, "regular"} {
				r := []string{tc.r1, tc.r2, "plain"}[i]
				ar := r
				if tc.name == "fold" && i == 1 {
					ar = "i2"
				}
				activities[ar] = []domain.ActivityEvent{{ID: id, Type: "issue.updated", Actor: f.data.Viewer, CreatedAt: utcDay(time.Now()), Metadata: domain.ActivityMetadata{"cycle": fmt.Sprintf("c%d", i)}}}
				if tc.name == "resource-nul" && i == 1 {
					id = tc.a
				}
				comments[r] = []domain.Comment{{ID: id, Body: r, User: f.data.Viewer, CreatedAt: utcDay(time.Now())}}
			}
			singles := map[string]int{}
			work := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if strings.HasPrefix(q, "SELECT data,record_version FROM workspace_content_records") {
					singles[args[1].(string)]++
				}
			})
			work = context.WithValue(work, importContentKey{}, f.SQLiteStore)
			base := map[contentRecordKey]recordFingerprint{}
			if err := syncContentRecordsFrom(work, tx, key, "activity", activities, f.data, base); err != nil {
				t.Fatal(err)
			}
			if err := syncContentRecordsFrom(work, tx, key, "comment", comments, f.data, base); err != nil {
				t.Fatal(err)
			}
			if f.dialect == "mysql" || f.dialect == "postgres" && strings.HasSuffix(tc.name, "-nul") {
				if singles["activity"] != 3 || singles["comment"] != 3 {
					t.Errorf("whole-kind fallback reads=%v", singles)
				}
			}
			var links, distinct int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(DISTINCT activity_id) FROM issue_activity_cycles WHERE workspace_key=?", key).Scan(&links, &distinct); err != nil || links != distinct || links < 2 {
				t.Fatalf("cycle rows=%d distinct=%d: %v", links, distinct, err)
			}
		})
	}
}

func TestFullWriteContentBudget(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := WithColdWork(t.Context(), "workspace fixture")
	key := f.data.Workspace.URLKey
	baseline := f.MetadataWorkUsedForTesting()
	for _, mode := range []string{"cancel", "refuse", "success"} {
		t.Run(mode, func(t *testing.T) {
			work, cancel := context.WithCancel(ctx)
			defer cancel()
			var held, requested, flushed, probes int
			var denied bool
			// Limit just the optional page, leaving cold reads and publication their usual room.
			restore := func() {}
			defer func() { restore() }()
			stop := f.ObserveMetadataWorkForTesting(func(used, n int, refused bool) {
				if n >= issueContentPageBytes && n <= issueContentPageBytes+4096 {
					held, requested, denied = used, n, refused
				}
			})
			defer stop()
			work = WithSQLStatementArgsObserverForTesting(work, func(q string, args []any) {
				if mode == "refuse" && q == "SELECT resource_id,id,data FROM workspace_content_records WHERE workspace_key=? AND kind=?" && args[1] == "activity" {
					restore = f.SetMetadataWorkLimitForTesting(issueContentPageBytes - 1)
				}
				if strings.HasPrefix(q, "SELECT data,record_version FROM workspace_content_records") {
					restore()
					probes++
				}
				if strings.HasPrefix(q, contentRecordUpsertPrefix) && len(args) == 20 && args[1] == "activity" {
					flushed = f.MetadataWorkUsedForTesting()
					if mode == "cancel" {
						cancel()
					}
				}
			})
			err := f.MutateWorkspace(work, key, "import.committed", "pair", nil, addFullWritePair)
			stop()
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if requested == 0 || denied != (mode == "refuse") || denied && (flushed != 0 || probes != 2) || !denied && flushed < held+requested {
				t.Fatalf("held=%d requested=%d denied=%v flush=%d probes=%d", held, requested, denied, flushed, probes)
			}
			if used := f.MetadataWorkUsedForTesting(); used != baseline {
				t.Fatalf("work after %s=%d want %d", mode, used, baseline)
			}
		})
	}
}

// MySQL only. Pruning checks binary canonical keys, while the search primary
// key can also match a different spelling. Hold the prune's DELETE open until
// the import reaches the row, then check the committed full-text index.
func TestFullWriteMySQLSearchPrune(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("MySQL search locking and full-text index")
	}
	for _, size := range []string{"short", "long"} {
		t.Run(size, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx := WithColdWork(t.Context(), "workspace fixture")
			key := f.data.Workspace.URLKey
			projects := []domain.Project{{ID: "prune", Name: "Kestrel01"}, {ID: "other", Name: "Other"}, {ID: "last", Name: "Last"}}
			for i := range projects {
				projects[i].TeamIDs = []string{f.data.Teams[0].ID}
			}
			if size == "long" {
				projects[0].Description = strings.Repeat("界", 900)
			}
			seedFullWriteProjects(t, f, projects, 2, utcDay(time.Now()))
			const row = " FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key='prune'"
			// Use the alias on case-insensitive indexes and the exact key otherwise.
			set := "record_key=IF(record_key='PRUNE','PRUNE',record_key)"
			if size == "long" {
				set += ",content='old'"
			}
			if _, err := f.db.ExecContext(ctx, "UPDATE metadata_search_documents SET "+set+" WHERE workspace_key=? AND field='projects' AND record_key='prune'", key); err != nil {
				t.Fatal(err)
			}
			waitForImport := fixtureLockWait(t, ctx, f.SQLiteStore)
			prune, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			if err := writeSearchIndexRepair(ctx, prune, key, "DELETE"+row, key); err != nil {
				prune.Rollback()
				t.Fatal(err)
			}
			var locked bool
			work := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if strings.HasPrefix(q, "SELECT ") && strings.Contains(q, " FROM metadata_search_documents") {
					for _, arg := range args {
						if arg == "prune" && strings.HasSuffix(q, " FOR UPDATE") {
							locked = true
						}
					}
				}
			})
			done := make(chan struct{})
			var importErr error
			go func() {
				defer close(done)
				importErr = f.MutateWorkspace(work, key, "import.committed", "cost-result", nil, addFullWritePair)
			}()
			defer func() {
				prune.Rollback()
				<-done
			}()
			if !waitForImport(done) {
				t.Error("import completed before the search row was released")
			}
			if err := prune.Commit(); err != nil {
				t.Fatal(err)
			}
			<-done
			if importErr != nil {
				t.Fatal(importErr)
			}
			if !locked {
				t.Error("expected a locking search read for the pruned project")
			}
			selection, values := f.metadataTermSelection("Kestrel01")
			ids, err := queryStrings(ctx, f.db, selection, append([]any{key, "projects"}, values...)...)
			if err != nil || len(ids) != 1 || ids[0] != "prune" {
				t.Fatalf("committed project hits=%v: %v", ids, err)
			}
		})
	}
}

func TestFullWriteMySQLSearchPage(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("MySQL search packet and collation checks")
	}
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	for _, tc := range []struct {
		name                   string
		packet, pages, singles int
		first, body            string
	}{
		{"settled", 64 << 10, 1, 0, "first", "one"},
		{"small-packet", (64 << 10) - 1, 0, 2, "first", "one"},
		{"alias", 64 << 10, 1, 2, "LAST", "changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, `INSERT INTO metadata_search_documents(workspace_key,field,record_key,content)
				VALUES(?,'projects','first','one'),(?,'projects','last','two')`, workspace, workspace); err != nil {
				t.Fatal(err)
			}
			// Exercise both sides of the cached session limit without changing the server.
			tx.importPacket = tc.packet
			before := tx.writtenBytes
			pages, singles := 0, 0
			work := WithSQLStatementObserver(ctx, func(q string) {
				switch {
				case strings.HasPrefix(q, "SELECT CONCAT(LOWER(SHA2(CONVERT(content USING utf8mb4),256))"):
					pages++
				case strings.HasPrefix(q, "SELECT content<>? FROM metadata_search_documents"):
					singles++
				default:
					return
				}
				if !strings.HasSuffix(q, " FOR UPDATE") {
					t.Error("unlocked search read")
				}
			})
			page := []any{workspace, "projects", tc.first, tc.body, workspace, "projects", "last", "two"}
			if err := repairImportProjectSearchPage(work, tx, workspace, page); err != nil {
				t.Fatal(err)
			}
			bill := 2 * len(metadataSQLStageLegacySearchSQL("mysql"))
			for _, arg := range page {
				bill += len(arg.(string))
			}
			if pages != tc.pages || singles != tc.singles || tx.writtenBytes-before != bill {
				t.Fatalf("pages=%d singles=%d charge=%d want %d/%d/%d", pages, singles, tx.writtenBytes-before, tc.pages, tc.singles, bill)
			}
			// If LAST and last match, the second repair must restore the original text.
			var content string
			if err := tx.QueryRowContext(ctx, "SELECT content FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key='last'", workspace).Scan(&content); err != nil || content != "two" {
				t.Fatalf("last document=%q: %v", content, err)
			}
		})
	}
}

// The same bytes are different text in another character set.
func TestFullWriteMySQLSearchCharset(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("MySQL character set check")
	}
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// A temporary table hides the real one on this connection only.
	if _, err := tx.ExecContext(ctx, `CREATE TEMPORARY TABLE metadata_search_documents(
		workspace_key VARCHAR(191), field VARCHAR(64), record_key VARCHAR(191), content TEXT,
		PRIMARY KEY(workspace_key,field,record_key)) DEFAULT CHARACTER SET latin1 COLLATE latin1_bin`); err != nil {
		t.Fatal(err)
	}
	defer tx.ExecContext(context.Background(), "DROP TEMPORARY TABLE metadata_search_documents")
	if _, err := tx.ExecContext(ctx, `INSERT INTO metadata_search_documents VALUES
		(?,'projects','p',_latin1 X'C3A9'),(?,'projects',_latin1 X'C3A9','same')`, workspace, workspace); err != nil {
		t.Fatal(err)
	}
	page := []any{workspace, "projects", "p", "\u00e9", workspace, "projects", "\u00e9", "same"}
	if err := repairImportProjectSearchPage(ctx, tx, workspace, page); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(page); i += 4 {
		var content string
		if err := tx.QueryRowContext(ctx, "SELECT content FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?", workspace, page[i+2]).Scan(&content); err != nil || content != page[i+3] {
			t.Errorf("document %q=%q: %v", page[i+2], content, err)
		}
	}
}
