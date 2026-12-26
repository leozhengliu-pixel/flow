package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// inlineCollections adds an entry that cannot be a row of its own to each
// field, so that the workspace's own row keeps the field's whole collection.
func inlineCollections(t *testing.T, f initiativeLinkFixture, db *sql.DB, id string, fields ...string) {
	t.Helper()
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.inline_collections", "", nil, func(data *domain.Bootstrap) error {
		for _, field := range fields {
			for range 2 {
				switch field {
				case "teams":
					data.Teams = append(data.Teams, domain.Team{ID: id, Name: "Repeated team", Key: "RPT"})
				case "documents":
					data.Documents = append(data.Documents, domain.Document{ID: id, Title: "Not a row", Creator: data.Viewer})
				case "projects":
					data.Projects = append(data.Projects, domain.Project{ID: id, Name: "Not a row"})
				case "cycles":
					data.Cycles = append(data.Cycles, domain.Cycle{ID: id, Name: "Not a row", TeamID: f.public})
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	storedInline(t, f, db, fields...)
	var raw []byte
	if err := db.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key='`+f.key+`'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	for _, field := range fields {
		var entries []json.RawMessage
		if err := json.Unmarshal(root[field], &entries); err != nil || len(entries) < 2 {
			t.Fatalf("%s not stored inline: %v", field, err)
		}
	}
}

func storedInline(t *testing.T, f initiativeLinkFixture, db *sql.DB, fields ...string) {
	t.Helper()
	for _, field := range fields {
		var rows int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key='`+f.key+`' AND field='`+field+`'`).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("%s have %d rows: %v", field, rows, err)
		}
	}
}

// Documents that the workspace's own row holds are created and edited like
// others, once each.
func TestDocumentWritesOfInlineDocuments(t *testing.T) {
	for name, id := range map[string]string{"repeated ID": "document_repeated", "empty ID": ""} {
		t.Run(name, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			t.Cleanup(func() { _ = db.Close() })
			kept := f.document(t, map[string]any{"title": "Kept", "content": "Text", "teamIds": []string{f.public}})
			inlineCollections(t, f, db, id, "documents")
			member, _ := f.join(t, "Member", "member", f.public)
			outside, _ := f.join(t, "Outside", "admin", f.public)
			private := f.document(t, map[string]any{"title": "Private", "teamIds": []string{f.private}})
			before := store.ResidentWriteStatsForTesting()["installed-copy.used"]
			for _, request := range []struct{ method, path, body string }{
				{http.MethodPost, "/api/documents", `{"title":"Created","teamIds":["` + f.public + `"]}`},
				{http.MethodPatch, "/api/documents/" + kept, `{"icon":"Document"}`},
				{http.MethodPatch, "/api/documents/" + kept, `{"title":"Edited"}`},
				{http.MethodPatch, "/api/documents/" + kept, `{"content":"Edited text"}`},
			} {
				if w := f.serve(t.Context(), member, "", request.method, request.path, request.body); w.Code >= 300 {
					t.Errorf("%s %s: %d %s", request.method, request.body, w.Code, w.Body)
				}
			}
			if w := f.serve(t.Context(), outside, "", http.MethodPatch, "/api/documents/"+private, `{"teamIds":[]}`); w.Code != http.StatusForbidden {
				t.Errorf("an admin outside the team: %d %s", w.Code, w.Body)
			}
			if store.ResidentWriteStatsForTesting()["installed-copy.used"] != before {
				t.Error("prepared a save from the copy with inline documents")
			}
			storedInline(t, f, db, "documents")
			titles := map[string]int{}
			for _, document := range f.bootstrap(t).Documents {
				titles[document.Title]++
			}
			if titles["Created"] != 1 || titles["Edited"] != 1 || titles["Kept"] != 0 {
				t.Errorf("stored titles %v", titles)
			}
			if stored := f.storedDocument(t, kept); stored.Icon != "Document" || stored.Content != "Edited text" {
				t.Errorf("stored icon %q, text %q", stored.Icon, stored.Content)
			}
		})
	}
}

// The projects of a document and the project and cycle of an issue are found
// where the workspace's own row holds them.
func TestWritesNamingInlineProjectsAndCycles(t *testing.T) {
	for name, id := range map[string]string{"repeated ID": "record_repeated", "empty ID": ""} {
		t.Run(name, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			t.Cleanup(func() { _ = db.Close() })
			project, private := f.project(t, "Project", f.public), f.project(t, "Private", f.private)
			const cycle = "cycle_kept"
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.cycle", "", nil, func(data *domain.Bootstrap) error {
				data.Cycles = append(data.Cycles, domain.Cycle{ID: cycle, Name: "Cycle", Number: 1, TeamID: f.public})
				settings := data.CycleSettings[f.public]
				settings.Enabled = true
				data.CycleSettings[f.public] = settings
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			document := f.document(t, map[string]any{"teamIds": []string{f.public}})
			issue := f.issueOf(t, f.public)
			inlineCollections(t, f, db, id, "projects", "cycles")
			member, _ := f.join(t, "Member", "member", f.public)
			before := store.ResidentWriteStatsForTesting()["installed-copy.used"]
			for _, request := range []struct {
				method, path, body string
				allowed            bool
			}{
				{http.MethodPost, "/api/documents", `{"title":"Created","projectIds":["` + project + `"]}`, true},
				{http.MethodPatch, "/api/documents/" + document, `{"projectIds":["` + project + `"]}`, true},
				{http.MethodPatch, "/api/documents/" + document, `{"title":"Edited"}`, true},
				{http.MethodPatch, "/api/issue-records/" + issue, `{"projectId":"` + project + `"}`, true},
				{http.MethodPatch, "/api/issue-records/" + issue, `{"cycleId":"` + cycle + `"}`, true},
				{http.MethodPost, "/api/documents", `{"title":"Refused","projectIds":["` + private + `"]}`, false},
				{http.MethodPatch, "/api/documents/" + document, `{"projectIds":["` + private + `"]}`, false},
				{http.MethodPatch, "/api/issue-records/" + issue, `{"projectId":"` + private + `"}`, false},
			} {
				if w := f.serve(t.Context(), member, "", request.method, request.path, request.body); request.allowed != (w.Code < 300) || !request.allowed && w.Code != http.StatusForbidden {
					t.Errorf("%s %s: %d %s", request.method, request.body, w.Code, w.Body)
				}
			}
			if store.ResidentWriteStatsForTesting()["installed-copy.used"] != before {
				t.Error("prepared a save from the copy with inline projects")
			}
			storedInline(t, f, db, "projects", "cycles")
			created := 0
			for _, stored := range f.bootstrap(t).Documents {
				if stored.Title == "Refused" {
					t.Error("the refused document is stored")
				}
				if stored.Title == "Created" && slices.Equal(stored.ProjectIDs, []string{project}) {
					created++
				}
			}
			if created != 1 {
				t.Errorf("%d documents created", created)
			}
			if stored := f.storedDocument(t, document); stored.Title != "Edited" || !slices.Equal(stored.ProjectIDs, []string{project}) {
				t.Errorf("stored document %q of %v", stored.Title, stored.ProjectIDs)
			}
			stored := authRequest[domain.Issue](t, f.admin, http.MethodGet, f.host.URL+"/api/issue-records/"+issue, nil, f.key, http.StatusOK)
			if stored.Project == nil || stored.Project.ID != project || stored.CycleID == nil || *stored.CycleID != cycle {
				t.Errorf("stored issue has project %v and cycle %v", stored.Project, stored.CycleID)
			}
		})
	}
}

// A workspace row from before it had documents says nothing about them.
func TestFirstDocumentOfAnOldWorkspaceRow(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	db := rtSQL(t, config)
	t.Cleanup(func() { _ = db.Close() })
	member, _ := f.join(t, "Member", "member", f.public)
	storedInline(t, f, db, "documents")
	without := `CAST(json_remove(CAST(data AS TEXT),'$.documents','$._flowCollections.documents') AS BLOB)`
	switch config.Driver {
	case "mysql":
		without = `JSON_REMOVE(CONVERT(data USING utf8mb4),'$.documents','$._flowCollections.documents')`
	case "postgres", "postgresql":
		without = `convert_to(((flow_utf8(data)::jsonb - 'documents') #- '{_flowCollections,documents}')::text,'UTF8')`
	}
	if result, err := db.ExecContext(t.Context(), `UPDATE workspace_states SET data=`+without+` WHERE workspace_key='`+f.key+`'`); err != nil {
		t.Fatal(err)
	} else if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		t.Fatalf("changed %d rows: %v", rows, err)
	}
	// As when a server starts on such a row.
	if report, err := f.peers.stores[0].PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	for _, repository := range f.peers.stores {
		if err := repository.ReloadWorkspace(t.Context(), f.key); err != nil {
			t.Fatal(err)
		}
	}
	for _, title := range []string{"First", "Second"} {
		if w := f.serve(t.Context(), member, "", http.MethodPost, "/api/documents", `{"title":"`+title+`","teamIds":["`+f.public+`"]}`); w.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", title, w.Code, w.Body)
		}
	}
	titles := map[string]int{}
	for _, document := range f.bootstrap(t).Documents {
		titles[document.Title]++
	}
	if len(titles) != 2 || titles["First"] != 1 || titles["Second"] != 1 {
		t.Errorf("stored titles %v", titles)
	}
}

func TestDocumentSavesWithInlineTeams(t *testing.T) {
	// Keep the serving admission check on a disposable database even if
	// fixture teardown itself fails.
	if config := platformDatabaseFixtureScaleDatabaseConfig(t); config.Driver != "sqlite" {
		t.Setenv("FLOW_TEST_DATABASE_URL", metadataPrepareDatabase(t).URL)
	}
	f := newInitiativeLinkFixture(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	db := rtSQL(t, config)
	defer db.Close()
	id := f.document(t, map[string]any{"teamIds": []string{f.public}})
	// After shutdown, purge the owned workspace by its installed identity.
	// Coordinated deletion first reloads the entire catalog.
	stop := f.resources.stopServer
	f.resources.stopServer = func() error {
		if err := stop(); err != nil {
			return err
		}
		f.repository.SetWorkspaceCoordinator(nil)
		return nil
	}
	inlineCollections(t, f, db, "team_repeated", "teams")

	// Teams are policy. Serving admission requires them to be split, even
	// when a legacy write stored repeated IDs in the workspace row.
	reader := &scaleDatabase{config: config, reader: db, key: f.key, workspaceID: f.data.Workspace.ID}
	before := hotMutationRows(t, reader)
	for _, tc := range []struct {
		name, method, path string
		input              map[string]any
	}{
		{"create", http.MethodPost, "/api/documents", map[string]any{"title": "Document", "teamIds": []string{f.public}}},
		{"update", http.MethodPatch, "/api/documents/" + id, map[string]any{"icon": "Document"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := authRequest[apiErrorBody](t, f.admin, tc.method, f.host.URL+tc.path, tc.input, f.key, http.StatusInternalServerError)
			if reply.Code != apiErrorInternal {
				t.Errorf("error code %q", reply.Code)
			}
			if !reflect.DeepEqual(before, hotMutationRows(t, reader)) {
				t.Error("refused save changed stored rows or events")
			}
		})
	}
	checkCoverage := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, store.ErrBoundedMetadataCoverage) || !strings.Contains(err.Error(), `unsplit field "teams"`) {
			t.Fatalf("expected team coverage refusal, got %v", err)
		}
		for _, want := range []string{`workspace "` + f.key + `"`, `duplicate team ID "team_repeated" occurs 2 times`, "byte-for-byte identical copies", "docs/bounded-metadata-activation.md#duplicate-team-ids"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("missing %q in %v", want, err)
			}
		}
		if strings.Contains(err.Error(), "Repeated team") {
			t.Error("team name in coverage error")
		}
	}
	t.Run("reload", func(t *testing.T) {
		captured := &workspaceCreationRequestLog{}
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(captured, nil)))
		t.Cleanup(func() { slog.SetDefault(previous) })
		checkCoverage(t, f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), f.key))
		line := captured.String()
		if !strings.Contains(line, f.key) || !strings.Contains(line, "team_repeated") || !strings.Contains(line, "occurs 2 times") ||
			!strings.Contains(line, "byte-for-byte identical copies") || !strings.Contains(line, "#duplicate-team-ids") || strings.Contains(line, "Repeated team") {
			t.Error("expected a duplicate ID diagnostic without team names in the reload log")
		}
	})
	t.Run("open", func(t *testing.T) {
		reopened, err := store.OpenDatabaseContext(t.Context(), config)
		if err == nil {
			defer reopened.Close()
		}
		checkCoverage(t, err)
	})
}
