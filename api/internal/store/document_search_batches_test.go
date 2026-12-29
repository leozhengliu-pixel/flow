package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func documentSearchBatchReader(t *testing.T, f scaleFixture, docs []domain.Document) (*SQLiteStore, domain.Bootstrap, IssueRecordAccess) {
	t.Helper()
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(ctx, "workspace fixture"), "documents"), workspace, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		data.Documents = docs
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.ResetMetadataCatalogBackfill(ctx, workspace, "documents"); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, workspace)
	if phase, omissions, found := scaleCatalogCheckpoint(t, f, workspace, "documents"); !found || phase != 2 || omissions != 0 {
		t.Fatal("document catalog incomplete")
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	policy, access, err := f.IssueQueryAccess(ctx, workspace, f.data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	return view, policy, access
}

func TestDocumentSearchPageJoinOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	docs := make([]domain.Document, 240)
	for i := range docs {
		id := fmt.Sprintf("garden-%03d", i)
		docs[i] = domain.Document{ID: id, SlugID: id, Title: "Orchard " + id, Content: "Harvest " + id,
			Creator: f.data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at.Add(time.Duration(i%3) * time.Minute)}
	}
	view, policy, access := documentSearchBatchReader(t, f, docs)
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: f.data.Workspace.URLKey, Access: &access},
		Types: map[string]bool{"document": true}, Terms: []string{"orchard", "harvest"}, Limit: 192, SkipSharedCache: true}
	search := func(size int, join string) []domain.Document {
		t.Helper()
		if size == 64 {
			release, err := view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
		}
		var first string
		var args []any
		pages := 0
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(statement string, values []any) {
			if _, ok := searchCatalogPageSelection(statement); ok {
				pages++
				if pages == 1 {
					first, args = statement, slices.Clone(values)
				}
			}
		})
		got, err := view.SearchMetadata(ctx, policy, q)
		if err != nil || len(got.Documents) != q.Limit || pages != q.Limit/size {
			t.Fatalf("size=%d documents=%d pages=%d err=%v", size, len(got.Documents), pages, err)
		}
		if f.dialect == "sqlite" {
			checkSQLiteDocumentSearchPage(t, view, first, args, size, join)
		}
		return got.Documents
	}
	want := search(64, "JOIN")
	got := search(192, "CROSS JOIN")
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Fatalf("document %d differs from the 64-row walk: got %q want %q", i, got[i].ID, want[i].ID)
		}
	}
}

func checkSQLiteDocumentSearchPage(t *testing.T, view *SQLiteStore, statement string, args []any, size int, join string) {
	t.Helper()
	const term = "SELECT s.record_key FROM metadata_search_fts CROSS JOIN metadata_search_documents s ON metadata_search_fts.rowid=s.rowid WHERE s.workspace_key=? AND s.field=? AND metadata_search_fts MATCH ?"
	columns := []string{"p.record_key", "p.sort_value"}
	for _, field := range strings.Fields("id slugId createdAt updatedAt archivedAt title icon color creator teamIds projectIds permissions inheritedTeamIds restricted") {
		columns = append(columns, "json_extract(r.summary, '$."+field+"')")
	}
	want := "SELECT " + strings.Join(columns, ",") + " FROM (SELECT record_key,updated_at AS sort_value FROM " +
		"(SELECT record_key AS match_key FROM (" + term + " UNION " + term + ")) hits CROSS JOIN " +
		"(SELECT workspace_key,field,record_key,summary AS data,created_at,updated_at,archived FROM metadata_catalog) matching_records ON record_key=hits.match_key " +
		"WHERE workspace_key=? AND field=? AND archived=0 AND 1=1 ORDER BY updated_at DESC,record_key ASC LIMIT " + fmt.Sprint(size) +
		") p " + join + " metadata_catalog r ON r.workspace_key=? AND r.field=? AND r.record_key=p.record_key ORDER BY p.sort_value DESC,p.record_key ASC"
	if statement != want {
		t.Errorf("size=%d SQL differs\n got %s\nwant %s", size, statement, want)
	}
	plan, err := sharedLookupRows(t.Context(), view, "EXPLAIN QUERY PLAN "+statement, args)
	if err != nil {
		t.Fatal(err)
	}
	var loops []string
	for row := range slices.Chunk(plan, 4) {
		if row[1] == "0" && (strings.HasPrefix(row[3], "SCAN ") || strings.HasPrefix(row[3], "SEARCH ")) {
			loops = append(loops, row[3])
		}
	}
	if len(loops) != 2 || loops[0] != "SCAN p" || !strings.HasPrefix(loops[1], "SEARCH r USING ") ||
		!strings.Contains(loops[1], "(workspace_key=? AND field=? AND record_key=?)") {
		t.Fatalf("size=%d expected page scan then record key lookup, got %v", size, plan)
	}
}

func TestDocumentSearchBatchSnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	docs := make([]domain.Document, 320)
	for i := range docs {
		id := fmt.Sprintf("garden-%03d", i)
		docs[i] = domain.Document{ID: id, SlugID: id, Title: "Orchard harvest", Content: "original", Creator: f.data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at}
	}
	view, policy, access := documentSearchBatchReader(t, f, docs)
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: workspace, Access: &access}, Types: map[string]bool{"document": true}, Terms: []string{"orchard", "harvest"}, Limit: 160, SkipSharedCache: true}
	t.Run("cancel between chunks", func(t *testing.T) {
		run, cancel := context.WithCancel(t.Context())
		defer cancel()
		chunks, texts := 0, 0
		run = WithSQLStatementObserver(run, func(sql string) {
			if strings.Contains(sql, "record_key,SUBSTR(") {
				texts++
			}
		})
		run = WithSearchMetadataTiming(run, func(phase string, _ time.Duration) {
			if phase == "visibility" {
				chunks++
				cancel()
			}
		})
		_, err := view.SearchMetadata(run, policy, q)
		if !errors.Is(err, context.Canceled) || chunks != 1 || texts != 0 {
			t.Fatalf("chunks=%d text reads=%d err=%v", chunks, texts, err)
		}
	})
	for _, limit := range []int{40, 64, 65, 128, 129, 160, 192, 193, 200, 201, 320} {
		t.Run(fmt.Sprintf("limit-%d", limit), func(t *testing.T) {
			req := q
			req.Limit = limit
			pages, branches, chunks, texts := 0, 0, 0, 0
			run := WithSQLStatementObserver(t.Context(), func(statement string) {
				if page, ok := searchCatalogPageSelection(statement); ok {
					pages++
					if !strings.HasSuffix(page, fmt.Sprintf(" LIMIT %d", (limit+63)/64*64)) {
						t.Error("unexpected catalog limit")
					}
					branches += strings.Count(page, "metadata_search_documents")
					if f.dialect == "mysql" && strings.Count(page, mysqlMetadataTermMatch) != 2 {
						t.Error("expected one MATCH per term")
					}
				}
				if strings.Contains(statement, "record_key,SUBSTR(") {
					texts++
				}
			})
			run = WithSearchMetadataTiming(run, func(phase string, _ time.Duration) {
				if phase == "visibility" {
					chunks++
				}
			})
			got, err := view.SearchMetadata(run, policy, req)
			if err != nil || len(got.Documents) != limit {
				t.Fatalf("documents=%d err=%v", len(got.Documents), err)
			}
			for i, d := range got.Documents {
				if d.ID != docs[i].ID || d.Content != "original" {
					t.Fatalf("changed document %d", i)
				}
			}
			wantChunks := (limit + 63) / 64
			wantPages := 1
			if pages != wantPages || branches != 2*wantPages || chunks != wantChunks || texts != 1 {
				t.Fatalf("pages=%d want %d, term branches=%d, chunks=%d want %d, text reads=%d", pages, wantPages, branches, chunks, wantChunks, texts)
			}
		})
	}
	t.Run("borrowed transaction", func(t *testing.T) {
		opts := metadataReadOptions(f.dialect)
		wantPages := 1
		if f.dialect != "sqlite" {
			opts.Isolation = sql.LevelReadCommitted
			wantPages = 3
		}
		tx, err := view.db.BeginTx(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		pinned := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: view.db, workspace: workspace, reader: tx})
		pages := 0
		run := WithSQLStatementObserver(pinned, func(statement string) {
			if _, ok := searchCatalogPageSelection(statement); ok {
				pages++
			}
		})
		got, err := view.SearchMetadata(run, policy, q)
		if err != nil || pages != wantPages || len(got.Documents) != 160 || got.Documents[159].ID != docs[159].ID {
			t.Fatalf("borrowed pages=%d want %d documents=%d err=%v", pages, wantPages, len(got.Documents), err)
		}
	})
	t.Run("optional work refused", func(t *testing.T) {
		release, err := view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		pages := 0
		run := WithSQLStatementObserver(t.Context(), func(sql string) {
			if page, ok := searchCatalogPageSelection(sql); ok && strings.HasSuffix(page, " LIMIT 64") {
				pages++
			}
		})
		got, err := view.SearchMetadata(run, policy, q)
		if err != nil || pages != 3 || len(got.Documents) != 160 || got.Documents[159].ID != docs[159].ID {
			t.Fatalf("fallback pages=%d documents=%d err=%v", pages, len(got.Documents), err)
		}
	})
	t.Run("decode and reuse", func(t *testing.T) {
		pool := view.db.DB
		if view.db.snapshots != nil {
			pool = view.db.snapshots
		}
		defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
		pool.SetMaxOpenConns(1)
		// A valid JSON value with the wrong type reaches the shell decoder.
		var original []byte
		const predicate = " WHERE workspace_key=? AND field='documents' AND record_key=?"
		if err := f.db.QueryRowContext(ctx, "SELECT summary FROM metadata_catalog"+predicate, workspace, docs[0].ID).Scan(&original); err != nil {
			t.Fatal(err)
		}
		set := func(value []byte) {
			t.Helper()
			if _, err := f.db.ExecContext(ctx, "UPDATE metadata_catalog SET summary=?"+predicate, value, workspace, docs[0].ID); err != nil {
				t.Fatal(err)
			}
		}
		set([]byte(`{"creator":7}`))
		room := view.MetadataWorkReadRoomForTesting()
		_, err := view.SearchMetadata(t.Context(), policy, q)
		var bad *json.UnmarshalTypeError
		if !errors.As(err, &bad) || pool.Stats().InUse != 0 || view.MetadataWorkReadRoomForTesting() != room {
			t.Fatalf("decode err=%v pool=%+v", err, pool.Stats())
		}
		set(original)
		before := pool.Stats().WaitCount
		got, err := view.SearchMetadata(t.Context(), policy, q)
		if err != nil || pool.Stats().WaitCount != before || len(got.Documents) != 160 {
			t.Fatalf("follow-up documents=%d err=%v pool=%+v", len(got.Documents), err, pool.Stats())
		}
	})
	t.Run("peer edit", func(t *testing.T) {
		// Commit from a separate connection after the first visibility pass.
		// Both the next shell and the accepted text must use the first view.
		edited := docs[95]
		edited.Title, edited.Content = "Orchard harvest revised", "revised"
		wrote := false
		run := WithSearchMetadataTiming(t.Context(), func(phase string, _ time.Duration) {
			if phase == "visibility" && !wrote {
				putSearchFixture(t, f, "documents", edited.ID, edited)
				wrote = true
			}
		})
		for _, want := range []domain.Document{docs[95], edited} {
			got, err := view.SearchMetadata(run, policy, q)
			if err != nil || !wrote || len(got.Documents) != 160 {
				t.Fatalf("edit=%t documents=%d err=%v", wrote, len(got.Documents), err)
			}
			if d := got.Documents[95]; d.ID != want.ID || d.Title != want.Title || d.Content != want.Content {
				t.Fatalf("mixed snapshot: %q %q %q", d.ID, d.Title, d.Content)
			}
			run = t.Context()
		}
	})
}

// Walk the fixture itself in the original 64-row order. No SQL selection,
// continuation cursor or projected row from the implementation is reused.
func TestDocumentSearchOrderedKeys(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	base := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	docs := make([]domain.Document, 4400)
	for i := range docs {
		id := fmt.Sprintf("orchard-%04d", i)
		team := "other"
		if i%10 == 0 {
			team = "tenth"
		}
		if i == len(docs)-1 {
			team = "last"
		}
		docs[i] = domain.Document{ID: id, SlugID: id, Title: fmt.Sprintf("Apricot %02d", i%17), Content: "Harvest " + id,
			TeamIDs: []string{team}, Version: 1, CreatedAt: base.Add(time.Duration(i%7) * time.Minute), UpdatedAt: base}
	}
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(ctx, "workspace fixture"), "documents"), ws, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		data.Documents = slices.Clone(docs)
		slices.Reverse(data.Documents)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.ResetMetadataCatalogBackfill(ctx, ws, "documents"); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, ws)
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	policy := domain.Bootstrap{Workspace: f.data.Workspace, Teams: []domain.Team{{ID: "tenth"}, {ID: "last"}, {ID: "other"}}}
	for _, tc := range []struct {
		name, order, direction string
		teams                  []string
		terms, lists, shells   int
	}{
		{"all", "updatedAt", "asc", nil, 1, 0, 0},
		{"every tenth", "updatedAt", "desc", []string{"tenth"}, 2, 1, 22},
		{"none", "createdAt", "asc", []string{}, 3, 2, 66},
		{"peer edit", "updatedAt", "desc", []string{"tenth"}, 1, 1, 22},
		{"only last", "updatedAt", "desc", []string{"last"}, 1, 2, 66},
		{"titles", "title", "asc", []string{"last"}, 3, 0, 0},
		{"dates", "createdAt", "desc", []string{"tenth"}, 2, 1, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const limit = 160
			ordered := slices.Clone(docs)
			slices.SortStableFunc(ordered, func(a, b domain.Document) int {
				switch tc.order {
				case "title":
					return strings.Compare(a.Title, b.Title)
				case "createdAt":
					if tc.direction == "asc" {
						return a.CreatedAt.Compare(b.CreatedAt)
					}
					return b.CreatedAt.Compare(a.CreatedAt)
				}
				return 0
			})
			var want []domain.Document
			chunks := 0
			for page := range slices.Chunk(ordered, 64) {
				chunks++
				for _, doc := range page {
					if tc.teams == nil || slices.Contains(tc.teams, doc.TeamIDs[0]) {
						want = append(want, doc)
					}
					if len(want) == limit {
						break
					}
				}
				if len(want) == limit {
					break
				}
			}
			q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: ws, AllowedTeamIDs: tc.teams, Sort: tc.order, Direction: tc.direction},
				Types: map[string]bool{"document": true}, Terms: []string{"apricot", "harvest", "orchard"}[:tc.terms], Limit: limit, SkipSharedCache: true}
			evaluations, lists, shells, texts := 0, 0, 0, 0
			run := WithSQLStatementObserver(t.Context(), func(sql string) {
				switch {
				case strings.Contains(sql, "metadata_catalog) matching_records"):
					evaluations++
					if branches := strings.Count(sql, "metadata_search_documents"); branches != tc.terms {
						t.Errorf("evaluation %d term branches=%d want %d", evaluations, branches, tc.terms)
					}
					if tc.order == "title" {
						if page, ok := searchCatalogPageSelection(sql); !ok || !strings.HasSuffix(page, " LIMIT 64") {
							t.Error("expected a 64-row title page")
						}
					}
					if strings.HasSuffix(sql, " LIMIT 4096") {
						lists++
					}
				case strings.Contains(sql, " AS sort_value FROM metadata_catalog WHERE"):
					shells++
					if strings.Contains(sql, "metadata_search_documents") || strings.Contains(sql, "archived=0") || !strings.Contains(sql, "record_key IN (") {
						t.Error("shell read should only select by key")
					}
				case strings.Contains(sql, "record_key,SUBSTR("):
					texts++
				}
			})
			var edited domain.Document
			batches := 0
			if tc.name == "peer edit" {
				// Edit a key already selected, since a later InnoDB MATCH can omit the old version.
				original := want[len(want)-1]
				defer putSearchFixture(t, f, "documents", original.ID, original)
				edited = original
				edited.Title, edited.Content = "Apricot revised", "Harvest revised"
				run = WithSearchMetadataTiming(run, func(phase string, _ time.Duration) {
					if phase == "visibility" {
						batches++
						if batches == 4 {
							if lists != 1 || shells != 1 {
								t.Fatalf("before edit lists=%d shells=%d", lists, shells)
							}
							putSearchFixture(t, f, "documents", edited.ID, edited)
						}
					}
				})
			}
			room := view.MetadataWorkReadRoomForTesting()
			got, err := view.SearchMetadata(run, policy, q)
			if err != nil || len(got.Documents) != len(want) || view.MetadataWorkReadRoomForTesting() != room {
				t.Fatalf("documents=%d want %d err=%v", len(got.Documents), len(want), err)
			}
			for i, d := range got.Documents {
				if d.ID != want[i].ID || d.Title != want[i].Title || d.Content != want[i].Content {
					t.Fatalf("document %d got %q want %q", i, d.ID, want[i].ID)
				}
			}
			if tc.name == "peer edit" {
				fresh, err := view.SearchMetadata(t.Context(), policy, q)
				if err != nil || batches != chunks || len(fresh.Documents) != limit {
					t.Fatalf("fresh search batches=%d documents=%d err=%v", batches, len(fresh.Documents), err)
				}
				if d := fresh.Documents[limit-1]; d.ID != edited.ID || d.Title != edited.Title || d.Content != edited.Content {
					t.Fatalf("expected updated document %s at the end of the fresh search, got %s", edited.ID, d.ID)
				}
			}
			wantShells, wantEvaluations := chunks-3, 1+tc.lists
			if tc.order == "title" {
				wantShells, wantEvaluations = 0, chunks
			}
			if lists != tc.lists || shells != wantShells || tc.shells >= 0 && shells != tc.shells || evaluations != wantEvaluations || texts != min(1, len(want)) {
				t.Fatalf("%s lists=%d shells=%d chunks=%d evaluations=%d want %d texts=%d", f.dialect, lists, shells, chunks, evaluations, wantEvaluations, texts)
			}
		})
	}
}

func TestProjectSearchOrderedKeys(t *testing.T) {
	f := journalScaleDatabase(t)
	at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	projects := make([]domain.Project, 300)
	team := f.data.Teams[0].ID
	for i := range projects {
		id := fmt.Sprintf("garden-%03d", i)
		teams := []string{team}
		if i < 192 {
			teams = nil
		}
		projects[i] = domain.Project{ID: id, Name: "Orchard " + id, TeamIDs: teams, Description: "Harvest " + id, CreatedAt: at, UpdatedAt: at}
	}
	view, policy, access := searchCatalogPageReader(t, f, projects)
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: f.data.Workspace.URLKey, Access: &access, Sort: "updatedAt", AllowedTeamIDs: []string{team}},
		Types: map[string]bool{"project": true}, Terms: []string{"orchard", "harvest"}, Limit: 160, SkipSharedCache: true}
	lists, shells, first := 0, 0, 0
	firstLimit := 192
	if f.dialect == "mysql" {
		firstLimit = q.Limit
	}
	run := WithSQLStatementObserver(t.Context(), func(sql string) {
		if page, ok := searchCatalogPageSelection(sql); ok && strings.HasSuffix(page, fmt.Sprintf(" LIMIT %d", firstLimit)) {
			first++
		} else if strings.Contains(sql, "metadata_catalog) matching_records") && strings.HasSuffix(sql, " LIMIT 4096") {
			lists++
		} else if strings.Contains(sql, " AS sort_value FROM metadata_catalog WHERE") {
			shells++
		}
	})
	got, err := view.SearchMetadata(run, policy, q)
	if err != nil || len(got.Projects) != 108 {
		t.Fatalf("projects=%d err=%v", len(got.Projects), err)
	}
	for i, item := range got.Projects {
		if want := projects[i+192]; item.ID != want.ID || item.Description != want.Description {
			t.Fatalf("project %d got %s want %s", i, item.ID, want.ID)
		}
	}
	wantLists := 1
	if f.dialect == "mysql" {
		wantLists = 0 // SQL already filters project teams.
	}
	if first != 1 || lists != wantLists || shells != 2*wantLists {
		t.Fatalf("%s first=%d lists=%d shells=%d", f.dialect, first, lists, shells)
	}
}

func TestProjectSearchPageCap(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	projects := make([]domain.Project, 160)
	for i := range projects {
		id := fmt.Sprintf("orchard-%03d", i)
		name := "Garden " + id
		if i < 41 {
			name += " apricot quince"
		}
		projects[i] = domain.Project{ID: id, Name: name, TeamIDs: []string{team}, CreatedAt: at, UpdatedAt: at}
	}
	view, policy, access := searchCatalogPageReader(t, f, projects)
	check := func(t *testing.T, terms []string, limit int) {
		t.Helper()
		pages, chunks := 0, 0
		wantLimit, wantPages := limit, 1
		if f.dialect != "mysql" {
			// Only the 160-result case needs more than one page, with no room for reuse.
			wantLimit, wantPages = 64, (limit+63)/64
		}
		run := WithSQLStatementObserver(t.Context(), func(statement string) {
			if page, ok := searchCatalogPageSelection(statement); ok {
				pages++
				if !strings.HasSuffix(page, fmt.Sprintf(" LIMIT %d", wantLimit)) {
					t.Errorf("wrong SQL cap for %d projects", limit)
				}
			}
		})
		run = WithSearchMetadataTiming(run, func(phase string, _ time.Duration) {
			if phase == "shell_decode" {
				chunks++
			}
		})
		got, err := view.SearchMetadata(run, policy, SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: ws, Access: &access}, Types: map[string]bool{"project": true}, Terms: terms, Limit: limit, SkipSharedCache: true})
		if err != nil || len(got.Projects) != limit || pages != wantPages || chunks != wantPages {
			t.Fatalf("limit %d projects=%d statements=%d decodes=%d err=%v", limit, len(got.Projects), pages, chunks, err)
		}
		for i, project := range got.Projects {
			if project.ID != projects[i].ID {
				t.Fatalf("project %d=%s", i, project.ID)
			}
		}
	}
	t.Run("no optional room", func(t *testing.T) {
		free, err := view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting())
		if err != nil {
			t.Fatal(err)
		}
		defer free()
		check(t, []string{"orchard", "garden"}, 160)
	})
	if f.dialect == "mysql" {
		// The 41st shell stays team-visible but its lead cannot decode as a user.
		raw, err := json.Marshal(map[string]any{"id": projects[40].ID, "teamIds": []string{team}, "lead": 7})
		if err != nil {
			t.Fatal(err)
		}
		changed, err := f.db.ExecContext(t.Context(), "UPDATE metadata_catalog SET summary=? WHERE workspace_key=? AND field='projects' AND record_key=?", raw, ws, projects[40].ID)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := changed.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("changed rows=%d err=%v", n, err)
		}
		_, err = view.SearchMetadata(t.Context(), policy, SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: ws, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{"apricot", "quince"}, Limit: 41, SkipSharedCache: true})
		var mismatch *json.UnmarshalTypeError
		if !errors.As(err, &mismatch) {
			t.Fatalf("expected an unreadable 41st project, got %v", err)
		}
	}
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("forty-refused-%t", refused), func(t *testing.T) {
			if refused {
				free, err := view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting())
				if err != nil {
					t.Fatal(err)
				}
				defer free()
			}
			check(t, []string{"apricot", "quince"}, 40)
		})
	}
}
