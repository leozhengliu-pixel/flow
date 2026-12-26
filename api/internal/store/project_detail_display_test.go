package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Exercise both detail entry points after an account-only rename and a scoped
// edit, with a second project that has never been rewritten.
func TestProjectDetailDisplayAfterScopedEdit(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer
	ctx := t.Context()
	team := f.data.Teams[0].ID
	if err := f.MutateWorkspace(WithColdWork(ctx, "project detail display fixture"), ws, "test.project_detail_display", "", nil, func(data *domain.Bootstrap) error {
		for _, id := range []string{"d3-edited", "d3-unchanged"} {
			data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{team}, Status: data.ProjectStatuses[0], Lead: &owner, Creator: &owner, CreatorID: owner.ID})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := documentPointView(t, f)
	updated, err := f.UpdateProfile(ctx, owner.ID, "D3 renamed", owner.Name, owner.AvatarURL)
	if err != nil {
		t.Fatal(err)
	}
	write, _ := WithPostCommitPlan(ContextWithActor(ctx, updated), "project.updated")
	summary := "changed"
	scope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: "d3-edited"}}}
	if err := view.MutateWorkspaceScoped(WithScopedSelectionWrite(write), ws, "project.updated", "d3-edited", domain.ProjectMutationInput{Summary: &summary}, scope, func(data *domain.Bootstrap) error {
		if len(data.Projects) != 1 || data.Projects[0].ID != "d3-edited" {
			t.Fatal("wrong scoped selection")
		}
		data.Projects[0].Summary = summary
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for _, get := range []struct {
		name string
		read func(context.Context, string, string, *domain.APIKey, string) (*ResourceRead, AccessContext, error)
	}{
		{"point", view.PreparePointProjectRead}, {"snapshot", view.PrepareProjectRead},
	} {
		for _, id := range []string{"d3-edited", "d3-unchanged"} {
			result, access, err := get.read(ctx, ws, owner.ID, nil, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := view.ValidateAccess(ctx, access); err != nil {
				result.Close()
				t.Fatal(err)
			}
			if !result.Allowed || len(result.Data.Projects) != 1 {
				result.Close()
				t.Fatal("expected one authorized result")
			}
			p := result.Data.Projects[0]
			if p.ID != id || p.Lead == nil || p.Creator == nil || p.Lead.ID != owner.ID || p.Creator.ID != owner.ID || p.Lead.DisplayName != updated.DisplayName || p.Creator.DisplayName != updated.DisplayName {
				t.Errorf("%s %s did not resolve both renamed references", get.name, id)
			}
			if p.Lead != nil {
				p.Lead.DisplayName = "mutated response"
			}
			if p.Creator != nil && p.Creator.DisplayName == "mutated response" {
				t.Error("lead aliases creator")
			}
			result.Close()
		}
	}
	if used := view.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("detail retained %d work bytes", used)
	}
}

// The directory's last duplicate wins. Redaction belongs to the response, as
// does any later caller mutation. Missing references stay intact.
func TestProjectDetailDisplayInstalledOwnership(t *testing.T) {
	f := journalScaleDatabase(t)
	view := documentPointView(t, f)
	visible := f.data.Teams[0].ID
	users := []domain.User{{ID: "lead", DisplayName: "first"}, {ID: "lead", DisplayName: "last", AppTeamIDs: []string{visible, "hidden"}}}
	source, err := captureMetadataLogicalSource(t.Context(), domain.Bootstrap{Users: users}, copyStamp{workspaceID: f.data.Workspace.ID, revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	r := &ResourceRead{store: view, source: source}
	defer r.Close()
	old := domain.User{ID: "lead", DisplayName: "old"}
	missing := domain.User{ID: "absent", DisplayName: "preserved"}
	policy := &resourceAccessPolicy{pointContent: func(string) bool { return true }, key: &domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{visible}}}
	for range 2 {
		items := []domain.Project{{Lead: &old, Creator: &old}, {Lead: &missing}}
		if err := r.overlayInstalledProjectDetail(t.Context(), items); err != nil {
			t.Fatal(err)
		}
		if items[1].Creator != nil || items[1].Lead != &missing || old.DisplayName != "old" {
			t.Fatal("changed missing, nil or shared reference")
		}
		got := projectDetailProjection(policy, domain.Bootstrap{}, items[0])
		if got.Lead.DisplayName != "last" || got.Creator.DisplayName != "last" || !slices.Equal(got.Lead.AppTeamIDs, []string{visible}) || !slices.Equal(got.Creator.AppTeamIDs, []string{visible}) {
			t.Fatal("wrong directory precedence or team scope")
		}
		got.Lead.AppTeamIDs[0] = "changed"
		if got.Creator.AppTeamIDs[0] != visible || len(items[0].Lead.AppTeamIDs) != 2 || items[0].Lead.AppTeamIDs[0] != visible {
			t.Fatal("response retained directory aliases")
		}
	}
}

func TestPostgresProjectDisplayNUL(t *testing.T) {
	s := projectLinkRecords(t)
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const ws = "display"
	for _, id := range []string{"lead", "creator"} {
		journalScalePut(t, tx, ws, "users", id, domain.User{ID: id, DisplayName: "current"})
	}
	ctx := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: s.db, workspace: ws, reader: tx})
	r := &ResourceRead{store: s}
	defer r.Close()
	p := domain.Project{Lead: &domain.User{ID: "le\x00ad", DisplayName: "embedded"}, Creator: &domain.User{ID: "creator"}}
	if err := r.overlaySQLProjectDetail(ctx, tx, ws, &p); err != nil || p.Lead.DisplayName != "embedded" || p.Creator.DisplayName != "current" {
		t.Errorf("detail display: %v", err)
	}
	var found []string
	err = r.projectPageUsers(ctx, tx, ws, projectDetailUserIDs(&p), func(user domain.User) error { found = append(found, user.ID); return nil })
	if err != nil || !slices.Equal(found, []string{"creator"}) {
		t.Errorf("directory IDs %q err=%v", found, err)
	}
}

func TestProjectDetailDisplaySQLBatch(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	view := documentPointView(t, f)
	f.db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, id := range []string{"lead", "creator"} {
		journalScalePut(t, tx, ws, "users", id, domain.User{ID: id, DisplayName: "new " + id})
	}
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: f.db, workspace: ws, reader: tx})
	for _, creator := range []string{"lead", "creator"} {
		p := domain.Project{Lead: &domain.User{ID: "lead"}, Creator: &domain.User{ID: creator}}
		statements := 0
		read := WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "workspace_metadata_records") {
				statements++
			}
		})
		r := &ResourceRead{store: view}
		err := r.overlaySQLProjectDetail(read, tx, ws, &p)
		if err != nil {
			r.Close()
			t.Fatal(err)
		}
		if statements != 2 || p.Lead.DisplayName != "new lead" || p.Creator.DisplayName != "new "+creator {
			t.Errorf("expected one preflight and one batch for both users, statements=%d", statements)
		}
		r.Close()
	}
	if used := view.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("batch retained %d work bytes", used)
	}
	var one int
	if err := tx.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("borrowed snapshot closed: %v", err)
	}
}
