package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
)

type updateHealthResult struct {
	Health    string
	UpdatedAt time.Time
}

func TestImportedUpdateHealth(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	api := f.host.URL + "/api/"
	mapped := authRequest[domain.Project](t, f.admin, http.MethodPost, api+"projects",
		map[string]any{"name": "Existing", "teamIds": []string{team}}, ws, http.StatusCreated)
	mappedURL := api + "projects/" + mapped.ID + "/updates"
	existing := authRequest[domain.ProjectUpdate](t, f.admin, http.MethodPost, mappedURL,
		map[string]string{"body": "Existing", "health": "onTrack"}, ws, http.StatusCreated)

	jan := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	march := jan.AddDate(0, 2, 0)
	bundle := domain.MigrationBundle{
		Workspace: domain.Workspace{ID: "source"},
		Projects: []domain.Project{
			{ID: "p", Name: "Imported", TeamIDs: []string{"source-team"}, Status: f.data.ProjectStatuses[0], Health: "offTrack"},
			{ID: "mapped", Name: mapped.Name},
		},
		ProjectUpdates: map[string][]domain.ProjectUpdate{
			"p": {
				{Body: "January", CreatedAt: jan, Health: "onTrack"},
				{Body: "March", CreatedAt: march, Health: "offTrack"},
				{Body: "Tie", CreatedAt: march, Health: "onTrack"},
			},
			"mapped": {
				{Body: "Tie", CreatedAt: existing.CreatedAt, Health: "atRisk"},
				{Body: "Later", CreatedAt: existing.CreatedAt.Add(time.Hour), Health: "offTrack"},
			},
		},
		Initiatives: []domain.Initiative{{ID: "i", Name: "Imported initiative", Status: "active", Health: "offTrack"}},
		InitiativeUpdates: map[string][]domain.InitiativeUpdate{
			"i": {
				{Body: "January", CreatedAt: jan, Health: "onTrack"},
				{Body: "March", CreatedAt: march, Health: "offTrack"},
				{Body: "Tie", CreatedAt: march, Health: "onTrack"},
			},
		},
	}
	w := sizePreview(t, t.Context(), f, "/api/migrations/preview", "bundle.json", string(jsonSnapshot(bundle)), "")
	var job domain.MigrationJob
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &job) != nil || job.ID == "" {
		t.Fatalf("migration preview HTTP %d", w.Code)
	}
	job = authRequest[domain.MigrationJob](t, f.admin, http.MethodPost, api+"migrations/"+job.ID+"/execute",
		map[string]string{"target": "flow", "targetTeamId": team}, ws, http.StatusOK)
	if job.Status != "completed" || findMigrationMapping(&job, "project", "mapped").TargetID != mapped.ID {
		t.Fatal("expected a completed import into the existing project")
	}
	merged := authRequest[[]domain.ProjectUpdate](t, f.admin, http.MethodGet, mappedURL, nil, ws, http.StatusOK)
	if len(merged) != 3 || merged[0].Body != "Later" || merged[1].ID != existing.ID || merged[2].Body != "Tie" {
		t.Error("expected the existing update between the newer and equally dated imports")
	}
	for _, tc := range []struct{ kind, source string }{{"project", "p"}, {"initiative", "i"}} {
		t.Run(tc.kind, func(t *testing.T) {
			url := api + tc.kind + "s/" + findMigrationMapping(&job, tc.kind, tc.source).TargetID
			updates := authRequest[[]struct{ Body string }](t, f.admin, http.MethodGet, url+"/updates", nil, ws, http.StatusOK)
			if len(updates) != 3 || updates[0].Body != "March" || updates[1].Body != "Tie" || updates[2].Body != "January" {
				t.Errorf("imported update order = %v", updates)
			}
			post := authRequest[struct{ ID string }](t, f.admin, http.MethodPost, url+"/updates",
				map[string]string{"body": "Latest", "health": "atRisk"}, ws, http.StatusCreated)
			authRequest[any](t, f.admin, http.MethodDelete, url+"/updates/"+post.ID, nil, ws, http.StatusNoContent)
			got := authRequest[updateHealthResult](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
			if got.Health != "offTrack" || !got.UpdatedAt.Equal(march) {
				t.Fatalf("expected March offTrack, got %+v", got)
			}
		})
	}
}

func TestUnsortedUpdateHealth(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	jan := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	march, april := jan.AddDate(0, 2, 0), jan.AddDate(0, 3, 0)
	// Seed the order stored by earlier imports, with the latest update last.
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.update_history", "", nil, func(data *domain.Bootstrap) error {
		data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
		for _, id := range []string{"latest", "older"} {
			p, i := "project-"+id, "initiative-"+id
			data.Projects = append(data.Projects, domain.Project{ID: p, Name: p, TeamIDs: []string{team}, Status: data.ProjectStatuses[0], Health: "atRisk", UpdatedAt: april})
			data.Initiatives = append(data.Initiatives, domain.Initiative{ID: i, Name: i, Status: "active", Health: "atRisk", UpdatedAt: april})
			for _, u := range []struct {
				name, health string
				at           time.Time
			}{{"jan", "onTrack", jan}, {"march", "offTrack", march}, {"tie", "onTrack", march}, {"april", "atRisk", april}} {
				data.ProjectUpdates[p] = append(data.ProjectUpdates[p], domain.ProjectUpdate{ID: p + "-" + u.name, ProjectID: p, Body: u.name, Health: u.health, CreatedAt: u.at, User: f.data.Viewer})
				data.InitiativeUpdates[i] = append(data.InitiativeUpdates[i], domain.InitiativeUpdate{ID: i + "-" + u.name, InitiativeID: i, Body: u.name, Health: u.health, CreatedAt: u.at, User: f.data.Viewer})
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"project", "initiative"} {
		base := f.host.URL + "/api/" + kind + "s/" + kind + "-"
		t.Run(kind+"/latest", func(t *testing.T) {
			url := base + "latest"
			authRequest[any](t, f.admin, http.MethodDelete, url+"/updates/"+kind+"-latest-april", nil, ws, http.StatusNoContent)
			got := authRequest[updateHealthResult](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
			if got.Health != "offTrack" || !got.UpdatedAt.Equal(march) {
				t.Fatalf("expected first March update, got %+v", got)
			}
		})
		t.Run(kind+"/older", func(t *testing.T) {
			url := base + "older"
			manual := authRequest[updateHealthResult](t, f.admin, http.MethodPatch, url, map[string]string{"health": "onTrack"}, ws, http.StatusOK)
			authRequest[any](t, f.admin, http.MethodDelete, url+"/updates/"+kind+"-older-jan", nil, ws, http.StatusNoContent)
			got := authRequest[updateHealthResult](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
			if manual.Health != "onTrack" || got.Health != manual.Health || !got.UpdatedAt.Equal(manual.UpdatedAt) {
				t.Fatalf("expected manual health %+v, got %+v", manual, got)
			}
		})
	}
}

func TestHealthAfterPostBehindImportedClock(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	api := f.host.URL + "/api/"
	ahead := time.Now().UTC().Add(time.Hour)
	bundle := domain.MigrationBundle{
		Workspace:         domain.Workspace{ID: "source"},
		Projects:          []domain.Project{{ID: "p", Name: "Clock project", TeamIDs: []string{"source-team"}, Status: f.data.ProjectStatuses[0], Health: "offTrack"}},
		ProjectUpdates:    map[string][]domain.ProjectUpdate{"p": {{Body: "Imported", CreatedAt: ahead, Health: "offTrack"}}},
		Initiatives:       []domain.Initiative{{ID: "i", Name: "Clock initiative", Status: "active", Health: "offTrack"}},
		InitiativeUpdates: map[string][]domain.InitiativeUpdate{"i": {{Body: "Imported", CreatedAt: ahead, Health: "offTrack"}}},
	}
	w := sizePreview(t, t.Context(), f, "/api/migrations/preview", "bundle.json", string(jsonSnapshot(bundle)), "")
	var job domain.MigrationJob
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &job) != nil || job.ID == "" {
		t.Fatalf("preview HTTP %d", w.Code)
	}
	job = authRequest[domain.MigrationJob](t, f.admin, http.MethodPost, api+"migrations/"+job.ID+"/execute", map[string]string{"target": "flow", "targetTeamId": team}, ws, http.StatusOK)
	if job.Status != "completed" {
		t.Fatal(job.Status)
	}
	for _, tc := range []struct{ kind, source string }{{"project", "p"}, {"initiative", "i"}} {
		t.Run(tc.kind, func(t *testing.T) {
			url := api + tc.kind + "s/" + findMigrationMapping(&job, tc.kind, tc.source).TargetID
			post := authRequest[struct {
				ID        string
				CreatedAt time.Time
			}](t, f.admin, http.MethodPost, url+"/updates", map[string]string{"body": "Local", "health": "atRisk"}, ws, http.StatusCreated)
			if !post.CreatedAt.Before(ahead) {
				t.Fatal("expected local clock behind imported update")
			}
			authRequest[any](t, f.admin, http.MethodDelete, url+"/updates/"+post.ID, nil, ws, http.StatusNoContent)
			remaining := authRequest[[]struct{ ID, Health string }](t, f.admin, http.MethodGet, url+"/updates", nil, ws, http.StatusOK)
			got := authRequest[updateHealthResult](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
			if len(remaining) != 1 || remaining[0].Health != "offTrack" || got.Health != "offTrack" || !got.UpdatedAt.Equal(ahead) {
				t.Fatalf("remaining %v, parent %+v", remaining, got)
			}
			manual := authRequest[updateHealthResult](t, f.admin, http.MethodPatch, url, map[string]string{"health": "onTrack"}, ws, http.StatusOK)
			authRequest[any](t, f.admin, http.MethodDelete, url+"/updates/"+remaining[0].ID, nil, ws, http.StatusNoContent)
			got = authRequest[updateHealthResult](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
			if manual.Health != "onTrack" || got.Health != manual.Health || !got.UpdatedAt.Equal(manual.UpdatedAt) {
				t.Fatalf("expected manual health %+v, got %+v", manual, got)
			}
		})
	}
}

func TestHealthAfterReorderedEdit(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws := f.data.Workspace.URLKey
	ahead := time.Now().UTC().Add(time.Hour)
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.update_history", "", nil, func(d *domain.Bootstrap) error {
		d.Projects = append(d.Projects, domain.Project{ID: "edited", Name: "Edited", TeamIDs: []string{d.Teams[0].ID}, Status: d.ProjectStatuses[0], Health: "offTrack", UpdatedAt: ahead})
		d.Initiatives = append(d.Initiatives, domain.Initiative{ID: "edited", Name: "Edited", Status: "active", Health: "offTrack", UpdatedAt: ahead})
		d.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		d.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
		for i, id := range []string{"ahead", "older"} {
			at := ahead.Add(-time.Duration(2*i) * time.Hour)
			d.ProjectUpdates["edited"] = append(d.ProjectUpdates["edited"], domain.ProjectUpdate{ID: "p-" + id, ProjectID: "edited", Body: id, Health: "offTrack", CreatedAt: at, User: d.Viewer})
			d.InitiativeUpdates["edited"] = append(d.InitiativeUpdates["edited"], domain.InitiativeUpdate{ID: "i-" + id, InitiativeID: "edited", Body: id, Health: "offTrack", CreatedAt: at, User: d.Viewer})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"project", "initiative"} {
		t.Run(kind, func(t *testing.T) {
			url := f.host.URL + "/api/" + kind + "s/edited"
			updates := url + "/updates"
			local := authRequest[struct{ ID string }](t, f.admin, http.MethodPost, updates, map[string]string{"body": "Local", "health": "onTrack"}, ws, http.StatusCreated)
			edited := authRequest[struct{ EditedAt *time.Time }](t, f.admin, http.MethodPatch, updates+"/"+local.ID, map[string]string{"health": "atRisk"}, ws, http.StatusOK)
			authRequest[any](t, f.admin, http.MethodDelete, updates+"/"+kind[:1]+"-older", nil, ws, http.StatusNoContent)
			before := authRequest[updateHealthResult](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
			if edited.EditedAt == nil || before.Health != "atRisk" || !before.UpdatedAt.Equal(*edited.EditedAt) {
				t.Fatalf("expected edited health, got %+v", before)
			}
			authRequest[any](t, f.admin, http.MethodDelete, updates+"/"+local.ID, nil, ws, http.StatusNoContent)
			got := authRequest[updateHealthResult](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
			if got.Health != "offTrack" || !got.UpdatedAt.Equal(ahead) {
				t.Fatalf("expected remaining imported health, got %+v", got)
			}
		})
	}
}

func TestHealthAfterUnsortedImports(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws := f.data.Workspace.URLKey
	ahead := time.Now().UTC().Add(time.Hour)
	old := ahead.Add(-2 * time.Hour)
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.history", "", nil, func(d *domain.Bootstrap) error {
		d.Projects = append(d.Projects, domain.Project{ID: "clock", Name: "Clock", TeamIDs: []string{d.Teams[0].ID}, Status: d.ProjectStatuses[0], Health: "atRisk", UpdatedAt: ahead.Add(time.Hour)})
		d.Initiatives = append(d.Initiatives, domain.Initiative{ID: "clock", Name: "Clock", Status: "active", Health: "atRisk", UpdatedAt: ahead.Add(time.Hour)})
		d.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		d.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
		for i, id := range []string{"old", "other", "ahead", "manual"} {
			at, health := []time.Time{old, old.Add(-time.Hour), ahead, ahead.Add(time.Hour)}[i], []string{"onTrack", "atRisk", "offTrack", "offTrack"}[i]
			d.ProjectUpdates["clock"] = append(d.ProjectUpdates["clock"], domain.ProjectUpdate{ID: "p-" + id, ProjectID: "clock", User: d.Viewer, CreatedAt: at, Body: id, Health: health})
			d.InitiativeUpdates["clock"] = append(d.InitiativeUpdates["clock"], domain.InitiativeUpdate{ID: "i-" + id, InitiativeID: "clock", User: d.Viewer, CreatedAt: at, Body: id, Health: health})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"project", "initiative"} {
		url := f.host.URL + "/api/" + kind + "s/clock"
		posts := url + "/updates"
		remove := func(id string) {
			authRequest[any](t, f.admin, http.MethodDelete, posts+"/"+id, nil, ws, http.StatusNoContent)
		}
		check := func(health string, at time.Time) {
			t.Helper()
			got := authRequest[updateHealthResult](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
			if got.Health != health || !at.IsZero() && !got.UpdatedAt.Equal(at) {
				t.Fatalf("%s got %+v want %s %v", kind, got, health, at)
			}
		}
		remove(kind[:1] + "-manual")
		check("atRisk", ahead.Add(time.Hour))
		local := authRequest[struct{ ID string }](t, f.admin, http.MethodPost, posts, map[string]string{"body": "local", "health": "onTrack"}, ws, http.StatusCreated)
		edit := authRequest[struct{ EditedAt time.Time }](t, f.admin, http.MethodPatch, posts+"/"+local.ID, map[string]string{"health": "atRisk"}, ws, http.StatusOK)
		remove(kind[:1] + "-other")
		check("atRisk", edit.EditedAt)
		rows := authRequest[[]struct{ Body string }](t, f.admin, http.MethodGet, posts, nil, ws, http.StatusOK)
		if len(rows) != 3 || rows[0].Body != "local" || rows[1].Body != "old" || rows[2].Body != "ahead" {
			t.Fatal(kind, rows)
		}
		remove(local.ID)
		check("offTrack", ahead)
		remove(kind[:1] + "-ahead")
		check("onTrack", old)
		remove(kind[:1] + "-old")
		check("noUpdate", time.Time{})
	}
}
