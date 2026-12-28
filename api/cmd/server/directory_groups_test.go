package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDirectoryGroupsStatements(t *testing.T) {
	directoryCosts(t, true, func(t *testing.T, n int, c directoryCounts) {
		// A full page needs a final empty read. Each walk returns every team once.
		for _, kind := range []string{"keys", "headers", "bodies"} {
			if c.statements[kind] != n/50+1 || c.rows[kind] != n {
				t.Errorf("%s: %d statements, %d rows for %d teams", kind, c.statements[kind], c.rows[kind], n)
			}
		}
		if c.statements["maxKey"] != 1 || c.rows["maxKey"] != 1 {
			t.Error("missing key admission read")
		}
	})
}

func (f referenceFixture) directoryState(t *testing.T) any {
	t.Helper()
	reader := &scaleTriageWriterFixture{reader: &scaleDatabase{config: store.DatabaseConfig{Driver: f.db.driver}, reader: f.db.DB}}
	ws := f.data.Workspace.URLKey
	return []any{
		f.syncState(t),
		reader.rows(t, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key", ws),
		reader.rows(t, "SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('teams','documents','trash','notifications','auditLog') ORDER BY field,record_key", ws),
	}
}

func TestDirectoryGroupsDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	f := seedReferenceRows(t, 3, 2, 5, referenceSeedOptions{seedWorkspace: func(d *domain.Bootstrap, _ domain.User, _ []string) {
		directoryTeams(d, 105)
		at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		d.Teams[1].Private = true
		d.Teams[2].ArchivedAt = &at
		d.Teams[48].Name, d.Teams[50].Name = "Across A", "Across B"
		d.Teams[49].Key, d.Teams[50].Key = "ſcope", "SCOPE"
		d.Teams[51].Name = strings.Repeat("large team ", 5000)
		d.Teams[101].Key = strings.Repeat("界", 400)
		d.WorkspaceSettings.SCIMTeamGroupMapping = map[string]string{d.Teams[100].ID: "  mapped  "}
	}})
	ws := f.data.Workspace
	for _, spec := range [][2]string{{"K003", "Mapped"}, {"scope", "Folded"}, {"DIRECTORY-103", "By ID"}, {"missing", "Unknown"}} {
		g, err := f.repository.CreateSCIMGroup(t.Context(), ws.ID, spec[0], spec[1], "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.repository.DeleteSCIMGroup(context.Background(), ws.ID, g.ID); err != nil {
				t.Error(err)
			}
		})
	}
	request := directoryGroupRequest(t, f.scalePlatformFixture)
	cold, scope := store.WithColdScope(t.Context(), "GET /scim/v2/{workspace}/Groups")
	defer scope.Close()
	legacy, err := f.repository.ColdRequestView(cold, ws.URLKey)
	if err != nil || legacy.BoundedMetadataEnabled() {
		t.Fatalf("legacy reader: %v", err)
	}
	before := f.directoryState(t)
	across := "filter=" + filterQuery(`displayName sw "Across "`) + "&sortBy=displayName"
	for _, tc := range []struct {
		query  string
		status int
	}{
		{"count=50", 200}, {"startIndex=51&count=50", 200}, {"startIndex=101&count=50", 200},
		{across, 200},
		{"attributes=id,displayName&sortBy=displayName&sortOrder=descending&startIndex=45&count=10", 200},
		{"excludedAttributes=members&count=0", 200}, {"filter=bad%20operator", 400}, {"", 401},
	} {
		read := func(source *store.SQLiteStore) *httptest.ResponseRecorder {
			r, w := request(tc.query), httptest.NewRecorder()
			r.SetPathValue("workspace", ws.URLKey)
			if tc.status == 401 {
				r.Header.Del("Authorization")
			}
			(&server{store: source}).scimGroups(w, r)
			return w
		}
		want, got := read(legacy), read(f.repository)
		if want.Code != tc.status || got.Code != want.Code || got.Body.String() != want.Body.String() {
			t.Errorf("query %q: responses differ or status unexpected, legacy=%d current=%d", tc.query, want.Code, got.Code)
		}
		if tc.query == across {
			var list struct {
				TotalResults int
				Resources    []struct{ ID string }
			}
			if json.Unmarshal(got.Body.Bytes(), &list) != nil || list.TotalResults != 2 || len(list.Resources) != 2 ||
				list.Resources[0].ID != "directory-048" || list.Resources[1].ID != "directory-050" {
				t.Errorf("filter across team pages returned %+v", list)
			}
		}
	}
	if !reflect.DeepEqual(before, f.directoryState(t)) {
		t.Error("listing changed records, versions, history, counts or events")
	}
}
