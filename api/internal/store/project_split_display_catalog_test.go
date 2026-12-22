package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitDisplayCatalog(t *testing.T) {
	ctx := t.Context()
	user := domain.User{ID: "display-one", DisplayName: "Alice", AppTeamIDs: []string{"t", "private"}}
	a := domain.Project{ID: "a", TeamIDs: []string{"t"}, Lead: &user, Creator: &user, Milestones: []domain.ProjectMilestone{{ID: "first", Name: "Release"}}, Comments: []domain.Comment{{ID: "child", Body: "detail"}}}
	b := domain.Project{ID: "b", TeamIDs: []string{"t"}, Lead: &user, Milestones: []domain.ProjectMilestone{{ID: "second", Name: "Release"}}}
	c := domain.Project{ID: "c", Name: projectCatalogDisplayKey, TeamIDs: []string{"t"}, CreatorID: user.ID}
	f := projectCompactFixture(t, a, b, c)
	w := f.data.Workspace.URLKey
	put := func() {
		t.Helper()
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, w, "users", user.ID, user)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	put()
	splitDetailCompactOne(t, f)
	raw := projectCompactData(t, f, a.ID)
	if !bytes.Contains(raw, []byte("v2:")) {
		t.Fatal("first project did not compact display references")
	}
	var summary []byte
	var version string
	if err := f.db.QueryRowContext(ctx, "SELECT version,summary FROM metadata_catalog WHERE workspace_key=? AND field='projects' AND record_key=?", w, a.ID).Scan(&version, &summary); err != nil {
		t.Fatal(err)
	}
	if version != metadataFingerprint(raw) || bytes.Contains(summary, []byte("Alice")) || !bytes.Contains(summary, []byte(projectCatalogDisplayKey)) {
		t.Fatal("catalog did not preserve physical digest and ID-only roles")
	}
	user.DisplayName = "Carol"
	put()
	defer f.db.SetMaxOpenConns(f.db.Stats().MaxOpenConnections)
	f.db.SetMaxOpenConns(1)
	for _, catalog := range []bool{false, true} {
		query := ProjectRecordQuery{Workspace: w, Admin: true, Limit: 1, IncludeTotal: true, Filters: []ProjectDirectoryFilter{{Field: "lead", Values: []string{user.ID}}, {Field: "milestones", Values: []string{"Release"}}}}
		page := func() ProjectRecordPage {
			t.Helper()
			tx := projectSplitTx(t, f)
			defer tx.Rollback()
			r, err := newProjectDirectoryQueryRead(ctx, f.SQLiteStore, query)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			table, column := "workspace_metadata_records", "data"
			if catalog {
				table, column = "metadata_catalog", "summary"
			}
			if err := r.queryRecords(ctx, tx, query, table, column); err != nil {
				t.Fatal(err)
			}
			if err := r.overlayProjectDirectory(ctx, tx, w); err != nil {
				t.Fatal(err)
			}
			return r.Page
		}
		first := page()
		if first.Total != 2 || !first.HasMore || first.NextCursor == "" || len(first.Items) != 1 || first.Items[0].ID != "a" {
			t.Fatalf("catalog=%v first %+v", catalog, first)
		}
		p := first.Items[0]
		if p.Lead == nil || p.Creator == nil || p.CreatorID != "" || p.Lead.DisplayName != "Carol" || p.Creator.DisplayName != "Carol" || len(p.Lead.AppTeamIDs) != 2 {
			t.Fatalf("catalog=%v missing fresh roles", catalog)
		}
		p.Lead.AppTeamIDs[0] = "changed"
		if !slices.Equal(p.Creator.AppTeamIDs, user.AppTeamIDs) {
			t.Fatal("aliased roles")
		}
		query.Cursor = first.NextCursor
		if next := page(); next.Total != 2 || next.HasMore || len(next.Items) != 1 || next.Items[0].ID != "b" {
			t.Fatalf("catalog=%v next %+v", catalog, next)
		}
		q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: w}, catalogFields: map[string]bool{"projects": catalog}}
		for _, id := range []string{"a", "b", "c"} {
			q.Recent = append(q.Recent, domain.RecentResource{ResourceType: "project", ResourceID: id})
		}
		for _, value := range []string{user.ID, "none"} {
			q.Scope.Filter = IssueFilter{Field: "assigneeId", Values: []string{value}}
			result, err := f.searchMetadataCollection(ctx, f.data, q, map[string]bool{"t": true}, nil, nil, searchMetadataKinds[0], 10)
			if err != nil {
				t.Fatal(err)
			}
			rows := result.Projects
			if value == "none" {
				if len(rows) != 1 || rows[0].ID != "c" {
					t.Fatalf("catalog=%v empty lead %+v", catalog, rows)
				}
			} else if len(rows) != 2 || rows[0].ID != "a" || rows[0].Lead == nil || rows[0].Lead.ID != user.ID || rows[0].Lead.DisplayName != "" || rows[1].ID != "b" {
				t.Fatalf("catalog=%v search %+v", catalog, rows)
			}
		}
	}
	policy := &resourceAccessPolicy{workspace: w, key: &domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{"t"}}, pointContent: func(string) bool { return true }}
	keys := []RecordKey{{Kind: "projects", ID: "a"}}
	read := func(projection string) (RecordBatch, error) {
		return f.readRecordBatch(ctx, AccessContext{policy: policy}, keys, projection)
	}
	for _, projection := range []string{"summary", "detail"} {
		batch, err := read(projection)
		if err != nil {
			t.Fatal(err)
		}
		item := batch.Items[0]
		var p domain.Project
		if err := json.Unmarshal(item.Data, &p); err != nil {
			t.Fatal(err)
		}
		if p.Lead == nil || p.Creator == nil || p.CreatorID != "" || p.Lead.DisplayName != "Carol" || !slices.Equal(p.Creator.AppTeamIDs, []string{"t"}) || !slices.Equal(p.Lead.AppTeamIDs, []string{"t"}) || bytes.Contains(item.Data, []byte("_flowProject")) {
			t.Fatalf("projection=%s leaked or lost identity", projection)
		}
		if (projection == "summary") != item.Omitted || (projection == "detail") != (len(p.Comments) == 1) {
			t.Fatalf("projection=%s comments=%d omitted=%v", projection, len(p.Comments), item.Omitted)
		}
	}
	if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='users' AND record_key=?", w, user.ID); err != nil {
		t.Fatal(err)
	}
	keys[0].ID = "c"
	if batch, err := read("summary"); err != nil || len(batch.Items) != 1 || batch.Items[0].Missing {
		t.Fatalf("legacy name misidentified as a display flag: %v", err)
	}
	keys[0].ID = "a"
	policy.key.TeamIDs = []string{"private"}
	if batch, err := read("detail"); err != nil || len(batch.Items) != 1 || !batch.Items[0].Missing {
		t.Fatalf("hidden identity lookup %+v %v", batch, err)
	}
	policy.key.TeamIDs = []string{"t"}
	if _, err := read("summary"); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("missing identity fallback: %v", err)
	}
}

func TestProjectSplitDisplayCatalogFlags(t *testing.T) {
	for _, creator := range []bool{false, true} {
		for _, scalar := range []bool{false, true} {
			marker := projectSplitCompactMarker{v2: true}
			if creator {
				marker.flags |= displayCreatorPointer
			}
			if scalar {
				marker.flags |= displayCreatorScalar
			}
			fields := map[string]json.RawMessage{}
			if creator || scalar {
				fields["creatorId"] = json.RawMessage(`"u"`)
			}
			if _, err := catalogProjectDisplay(marker, fields, []byte(`"lead"`), false, 100); err != nil {
				t.Fatal(err)
			}
			if creator != (fields["creator"] != nil) || scalar != (fields["creatorId"] != nil) || string(fields["lead"]) != `{"id":"lead"}` {
				t.Fatalf("creator=%v scalar=%v fields=%s", creator, scalar, fields)
			}
			if _, err := catalogProjectDisplay(marker, fields, []byte(`"lead"`), false, 100); !errors.Is(err, errProjectSplitMismatch) {
				t.Fatal("mixed physical shapes accepted")
			}
		}
	}
}

func TestProjectSplitDisplayCatalogBudget(t *testing.T) {
	w := projectRecordSink{limit: 8}
	if n, err := w.Write([]byte("first")); err != nil || n != 5 {
		t.Fatal(n, err)
	}
	if n, err := w.Write([]byte("next")); !errors.Is(err, errProjectRecordFull) || n != 0 || w.data.String() != "first" {
		t.Fatal(n, err)
	}
}
