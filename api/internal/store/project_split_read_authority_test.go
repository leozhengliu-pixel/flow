package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitReadAuthority(t *testing.T) {
	f := journalScaleDatabase(t)
	w := f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	ctx := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: f.db, workspace: w, reader: tx})
	view := scaleResidentProbe(f.SQLiteStore)
	view.metadataResidency.work.limit = 2 << 20
	history := make([]domain.ProjectProgressHistoryPoint, 800)
	id := strings.Repeat("p", 188) + "中"
	policy := resourceAccessPolicy{
		pointContent: func(id string) bool { return id != "private" },
		key:          &domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{"visible"}},
	}
	for _, tc := range []struct {
		teams                    []string
		visible, allowed, masked bool
	}{
		{nil, true, false, false},
		{[]string{}, true, false, false},
		{[]string{"private"}, false, false, true},
		{[]string{"null"}, true, false, true},
		{[]string{"visible"}, true, true, false},
		{[]string{"visible", "private", "visible", "中", "null"}, true, true, true},
	} {
		p := domain.Project{ID: id, TeamIDs: tc.teams, Name: "excluded", Description: strings.Repeat("x", 2*MetadataRecordPageMaxBytes),
			IssueCountHistory: history, ScopeHistory: history, CompletedScopeHistory: history, InProgressScopeHistory: history, ProgressHistory: history}
		journalScalePut(t, tx, w, "projects", id, p)
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		// Compare the exact policy inputs with the original progress reader.
		var want domain.Project
		header := &ResourceRead{store: view}
		parser := taskIssueJSON{ctx: ctx, input: bytes.NewReader(raw), owner: header, fields: map[reflect.Type][]string{
			reflect.TypeFor[domain.Project](): {"ID", "TeamIDs"},
		}}
		err = parser.project(metadataCollectionRange{size: int64(len(raw))}, reflect.ValueOf(&want).Elem(), 0)
		header.Close()
		if err != nil {
			t.Fatal(err)
		}
		statements := 0
		scoped := WithSQLStatementObserver(ctx, func(query string) {
			statements++
			if !strings.HasPrefix(query, "SELECT ") || !strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key") ||
				!strings.Contains(query, "record_key") || strings.Contains(query, "FOR UPDATE") || strings.Contains(query, "FOR SHARE") {
				t.Errorf("unexpected policy read %s", query)
			}
		})
		read := &ResourceRead{store: view}
		got, err := read.readProjectSplitAuthority(scoped, tx, w, id)
		used := view.metadataResidency.work.used
		read.Close()
		if err != nil || statements != 1 || !reflect.DeepEqual(got, want) || used == 0 || used > 32<<10 || view.metadataResidency.work.used != 0 {
			t.Fatalf("teams %v, statements %d, retained %d, error %v", tc.teams, statements, used, err)
		}
		allowed := policy.projectAllowed(got) && slices.ContainsFunc(got.TeamIDs, policy.teamAllowed)
		masked := slices.ContainsFunc(got.TeamIDs, func(team string) bool { return !policy.teamAllowed(team) })
		if policy.projectVisible(got) != tc.visible || allowed != tc.allowed || masked != tc.masked {
			t.Fatalf("different progress policy for %v", tc.teams)
		}
	}
}

func TestProjectSplitReadAuthorityInvalid(t *testing.T) {
	f := journalScaleDatabase(t)
	w := f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	snapshot := workspaceRead{database: f.db, workspace: w, reader: tx}
	ctx := context.WithValue(t.Context(), workspaceReadKey{}, snapshot)
	view := scaleResidentProbe(f.SQLiteStore)
	read := &ResourceRead{store: view}
	defer read.Close()
	check := func(ctx context.Context, id string, want error, count int) {
		t.Helper()
		calls := 0
		got, err := read.readProjectSplitAuthority(WithSQLStatementObserver(ctx, func(string) { calls++ }), tx, w, id)
		if !errors.Is(err, want) || !reflect.DeepEqual(got, domain.Project{}) || calls != count || view.metadataResidency.work.used != 0 {
			t.Fatalf("got %v, want %v in %d calls, observed %d, retained %d", err, want, count, calls, view.metadataResidency.work.used)
		}
	}
	check(t.Context(), "p", ErrResourceAccessChanged, 0)
	for _, snap := range []workspaceRead{
		{database: f.db, workspace: w},
		{workspace: w, reader: tx},
		{database: f.db, workspace: "another", reader: tx},
		{database: f.db, workspace: w, reader: &sqlTx{database: f.db}},
	} {
		check(context.WithValue(ctx, workspaceReadKey{}, snap), "p", ErrResourceAccessChanged, 0)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	check(stopped, "p", context.Canceled, 0)
	check(ctx, "p\x00", ErrMetadataRecordQuery, 0)
	check(ctx, "", ErrMetadataRecordQuery, 0)
	check(ctx, "absent", sql.ErrNoRows, 1)
	for _, row := range []string{
		`{"id":"another","teamIds":[]}`, `{"teamIds":[]}`, `{"id":"p"}`, `{"id":2,"teamIds":[]}`,
		`{"id":"p","teamIds":"null"}`, `{"id":"p","teamIds":{}}`, `{"id":"p","teamIds":[1]}`,
		`{"id":"p","teamIds":[null]}`, `{"id":"p","teamIds":[""]}`, `{"id":"p","TeamIDs":["private"]}`,
		`{"id":"p","teamIds":[],"TEAMIDS":["private"]}`, `{"id":"p","ID":"other","teamIds":null}`,
		`{"id":"p","teamIds":null,"teamIdſ":["private"]}`,
	} {
		journalScalePut(t, tx, w, "projects", "p", json.RawMessage(row))
		check(ctx, "p", errProjectChildRows, 1)
	}
	if tx.dialect != "mysql" {
		journalScalePut(t, tx, w, "projects", "p", json.RawMessage(`{"id":"p","teamIds":[],"teamIds":["private"]}`))
		check(ctx, "p", errProjectChildRows, 1)
	}
}

func TestProjectSplitReadAuthorityBound(t *testing.T) {
	f := journalScaleDatabase(t)
	w := f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	ctx := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: f.db, workspace: w, reader: tx})
	p := domain.Project{ID: "p", TeamIDs: make([]string, 1500)}
	for i := range p.TeamIDs {
		p.TeamIDs[i] = strings.Repeat("x", 191)
	}
	journalScalePut(t, tx, w, "projects", p.ID, p)
	view := scaleResidentProbe(f.SQLiteStore)
	for _, tc := range []struct {
		limit, statements int
		want              error
	}{
		{MetadataRecordPageMaxBytes, 0, ErrMetadataWorkBudget},
		{2 << 20, 1, ErrMetadataWorkBudget},
		{16 << 20, 2, nil},
	} {
		view.metadataResidency.work.limit = tc.limit
		read := &ResourceRead{store: view}
		statements := 0
		got, err := read.readProjectSplitAuthority(WithSQLStatementObserver(ctx, func(string) { statements++ }), tx, w, p.ID)
		read.Close()
		if !errors.Is(err, tc.want) || statements != tc.statements || view.metadataResidency.work.used != 0 {
			t.Fatalf("limit %d, statements %d, retained %d, error %v", tc.limit, statements, view.metadataResidency.work.used, err)
		}
		if err == nil && !reflect.DeepEqual(got, p) || err != nil && !reflect.DeepEqual(got, domain.Project{}) {
			t.Fatal("partial or mismatched header")
		}
	}
}

func TestProjectSplitReadAuthoritySQLiteAlias(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite storage classes")
	}
	f := journalScaleDatabase(t)
	w := f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	ctx := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: f.db, workspace: w, reader: tx})
	journalScalePut(t, tx, w, "projects", "p", domain.Project{ID: "p"})
	// A connection-local fixture avoids journal triggers rejecting legacy keys.
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE workspace_metadata_records AS
		SELECT workspace_key,field,record_key,data FROM main.workspace_metadata_records
		WHERE workspace_key=? AND field='projects' AND record_key='p'`, w); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO temp.workspace_metadata_records
		SELECT workspace_key,field,CAST(record_key AS BLOB),data FROM temp.workspace_metadata_records`); err != nil {
		t.Fatal(err)
	}
	read := &ResourceRead{store: f.SQLiteStore}
	defer read.Close()
	if _, err := read.readProjectSplitAuthority(ctx, tx, w, "p"); !errors.Is(err, errProjectChildRows) {
		t.Fatalf("accepted alias: %v", err)
	}
}
