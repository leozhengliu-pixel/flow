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

// Keep the original SQL and per-key reservations as the independent control.
func (r *ResourceRead) pointDetailReferences(ctx context.Context, p *resourceAccessPolicy, data *domain.Bootstrap) error {
	s := r.store
	projects, initiatives := map[string]bool{}, map[string]bool{}
	projectIDs, parentIDs, labelIDs := []string{}, []string{}, []string{}
	for _, item := range data.Projects {
		projects[item.ID] = true
		projectIDs = append(projectIDs, item.DependencyIDs...)
		labelIDs = append(labelIDs, item.LabelIDs...)
		if p.selected() || p.key != nil && p.key.Actor == "app" {
			parentIDs = append(parentIDs, item.Initiatives...)
		}
	}
	for _, item := range data.Initiatives {
		initiatives[item.ID] = true
		projectIDs = append(projectIDs, item.ProjectIDs...)
		labelIDs = append(labelIDs, item.LabelIDs...)
		parentIDs = append(parentIDs, item.ParentInitiativeIDs...)
		where := "workspace_key=? AND field='initiativeRelations' AND " + s.jsonText("data", "initiativeId") + "=?"
		if err := r.preflight(ctx, []string{"data"}, where, p.workspace, item.ID); err != nil {
			return err
		}
		rows, err := s.db.QueryContext(ctx, "SELECT data FROM workspace_metadata_records WHERE "+where+" ORDER BY collection_order,record_key", p.workspace, item.ID)
		if err != nil {
			return err
		}
		err = func() error {
			defer rows.Close()
			for rows.Next() {
				var raw []byte
				var relation domain.InitiativeRelation
				if err := rows.Scan(&raw); err != nil {
					return err
				}
				if err := json.Unmarshal(raw, &relation); err != nil {
					return err
				}
				data.InitiativeRelations = append(data.InitiativeRelations, relation)
				if relation.Type == "parent" {
					parentIDs = append(parentIDs, relation.RelatedInitiativeID)
				}
			}
			return rows.Err()
		}()
		if err != nil {
			return err
		}
	}
	point := func(kind, id string, expressions []string, destinations ...any) error {
		where := "workspace_key=? AND field=? AND " + s.metadataRecordKeyEquals("record_key", "?")
		if err := r.preflight(ctx, expressions, where, p.workspace, kind, id); err != nil {
			return err
		}
		return s.db.QueryRowContext(ctx, "SELECT "+strings.Join(expressions, ",")+" FROM workspace_metadata_records WHERE "+where, p.workspace, kind, id).Scan(destinations...)
	}
	for _, id := range parentIDs {
		if initiatives[id] {
			continue
		}
		initiatives[id] = true
		var lead, contributing, linked sql.NullString
		err := point("initiatives", id, []string{s.jsonText("data", "leadTeamId"), s.jsonText("data", "contributingTeamIds"), s.jsonText("data", "projectIds")}, &lead, &contributing, &linked)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		item := domain.Initiative{ID: id, LeadTeamID: lead.String}
		if contributing.Valid {
			if err := json.Unmarshal([]byte(contributing.String), &item.ContributingTeamIDs); err != nil {
				return err
			}
		}
		if linked.Valid {
			if err := json.Unmarshal([]byte(linked.String), &item.ProjectIDs); err != nil {
				return err
			}
		}
		projectIDs = append(projectIDs, item.ProjectIDs...)
		data.Initiatives = append(data.Initiatives, item)
	}
	if p.selected() {
		for _, id := range labelIDs {
			var scope sql.NullString
			err := point("labels", id, []string{s.jsonText("data", "scope")}, &scope)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			data.Labels = append(data.Labels, domain.IssueLabel{ID: id, Scope: scope.String})
		}
	}
	for _, id := range projectIDs {
		if projects[id] {
			continue
		}
		projects[id] = true
		var teams, actual sql.NullString
		err := point("projects", id, []string{s.jsonText("data", "id"), s.jsonText("data", "teamIds")}, &actual, &teams)
		if errors.Is(err, sql.ErrNoRows) || err == nil && actual.String != id {
			where := "workspace_key=? AND field='projects' AND " + s.metadataRecordKeyEquals(s.jsonText("data", "id"), "?")
			if err = r.preflight(ctx, []string{s.jsonText("data", "teamIds")}, where, p.workspace, id); err == nil {
				err = s.db.QueryRowContext(ctx, "SELECT "+s.jsonText("data", "teamIds")+" FROM workspace_metadata_records WHERE "+where+" ORDER BY collection_order,record_key LIMIT 1", p.workspace, id).Scan(&teams)
			}
		}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		item := domain.Project{ID: id}
		if teams.Valid {
			if err := json.Unmarshal([]byte(teams.String), &item.TeamIDs); err != nil {
				return err
			}
		}
		data.Projects = append(data.Projects, item)
	}
	return nil
}

func detailStoredState(t *testing.T, f scaleFixture) []any {
	t.Helper()
	ws := f.data.Workspace.URLKey
	tx := projectFixtureTx(t, f)
	defer tx.Rollback()
	return []any{
		noticeResultRows(t, tx, ws, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key"),
		noticeResultRows(t, tx, ws, "SELECT kind,resource_id,id,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id"),
		noticeResultRows(t, tx, ws, "SELECT scope_type,scope_id,state_id,state_type,priority,archived,total FROM issue_scope_counts WHERE workspace_key=? ORDER BY scope_type,scope_id,state_id,state_type,priority,archived"),
		noticeResultRows(t, tx, ws, "SELECT id,event_type,payload FROM domain_events WHERE workspace_id=(SELECT workspace_id FROM workspace_states WHERE workspace_key=?) ORDER BY id"),
		noticeResultRows(t, tx, ws, "SELECT field,record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('projects','initiatives','labels') ORDER BY field,record_key"),
	}
}

func TestDetailReferenceDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	f := journalScaleDatabase(t)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	view := documentPointView(t, f)
	tx := projectFixtureTx(t, f)
	at := time.Unix(12345, 0).UTC()
	put := func(key, id, scope string) {
		p := domain.Project{ID: id, TeamIDs: []string{scope}}
		if id == "archived" {
			p.ArchivedAt = &at
			p.Description = strings.Repeat("body", 128<<10)
		}
		journalScalePut(t, tx, ws, "projects", key, p)
	}
	put("public", "public", team)
	put("hidden", "hidden", "other")
	put("archived", "archived", team)
	put("mismatch", "different", "other")
	put("first", "mismatch", team)
	put("second", "mismatch", "other")
	put("stored", "alias", team)
	put("deleted", "deleted", team)
	if _, err := tx.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, "deleted"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"one", "two"} {
		journalScalePut(t, tx, ws, "initiatives", id, domain.Initiative{ID: id, LeadTeamID: team, ContributingTeamIDs: []string{team}, ProjectIDs: []string{"archived"}})
	}
	journalScalePut(t, tx, ws, "initiativeRelations", "parent-link", domain.InitiativeRelation{ID: "parent-link", Type: "parent", InitiativeID: "child", RelatedInitiativeID: "one"})
	journalScalePut(t, tx, ws, "labels", "all", domain.IssueLabel{ID: "all", Scope: "workspace"})
	journalScalePut(t, tx, ws, "labels", "restricted", domain.IssueLabel{ID: "restricted", Scope: "other"})
	links := []string{"public", "hidden", "archived", "alias", "mismatch", "deleted", "PUBLIC", "public"}
	labels := []string{"all", "restricted", "all"}
	parents := []string{"two", "one", "two"}
	root := domain.Project{ID: "root", TeamIDs: []string{team}, DependencyIDs: links, LabelIDs: labels, Initiatives: parents, IssueCount: 8, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "earlier", Description: "first"}}}
	journalScalePut(t, tx, ws, "projects", root.ID, root)
	long := make([]string, 101)
	for i := range long {
		long[i] = fmt.Sprintf("%0185d", i)
		put(long[i], long[i], team)
	}
	tx.queueCacheRevision(ws, cacheKindMetadata)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	before, head := detailStoredState(t, f), scaleHead(t, f)
	if state, err := view.WorkspacePeerState(t.Context(), ws); err != nil || state.Current {
		t.Fatalf("want stale installation: %v", err)
	}
	key := &domain.APIKey{ID: "limited", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{team}}
	want := []string{"public", "archived", "alias", "mismatch", "public"}
	if got := snapshotProject(t, f, view, key, "root"); !slices.Equal(got.DependencyIDs, want) || !slices.Equal(got.LabelIDs, []string{"all", "all"}) || got.IssueCount != 0 {
		t.Fatalf("pinned projection: dependencies=%v labels=%v count=%d", got.DependencyIDs, got.LabelIDs, got.IssueCount)
	}
	snap, err := view.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	ctx, access, err := view.ResolveSyncChangesAccess(snap.Context(), ws, f.data.Viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		read, err := view.ReadSyncMetadataSource(ctx, access, RecordKey{Kind: "projects", ID: root.ID})
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		control := &ResourceRead{store: view}
		defer control.Close()
		raw, err := control.jsonRecord(ctx, ws, "projects", root.ID)
		if err != nil {
			t.Fatal(err)
		}
		var stored domain.Project
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatal(err)
		}
		data := domain.Bootstrap{Projects: []domain.Project{stored}}
		if err := control.pointDetailReferences(ctx, &resourceAccessPolicy{workspace: ws}, &data); err != nil {
			t.Fatal(err)
		}
		if read.Pulse == nil || !reflect.DeepEqual(read.Pulse.Projects, data.Projects) {
			t.Fatal("pinned sync references differ")
		}
	}()
	initiative := domain.Initiative{ID: "child", LeadTeamID: team, ProjectIDs: links, LabelIDs: labels, ParentInitiativeIDs: parents, Description: strings.Repeat("body", 128<<10)}
	for _, test := range []struct {
		name, kind, role string
		key              *domain.APIKey
		data             domain.Bootstrap
	}{
		{"project", "projects", "member", nil, domain.Bootstrap{Projects: []domain.Project{root}}},
		{"selected", "projects", "member", key, domain.Bootstrap{Projects: []domain.Project{root}}},
		{"initiative", "initiatives", "member", key, domain.Bootstrap{Initiatives: []domain.Initiative{initiative}}},
		{"guest", "initiatives", "guest", nil, domain.Bootstrap{Initiatives: []domain.Initiative{initiative}}},
		{"key spelling", "projects", "member", key, domain.Bootstrap{Projects: []domain.Project{{ID: "root", DependencyIDs: []string{"public", "pu\x00blic", "public ", strings.Repeat("z", (16<<10)+1)}, LabelIDs: []string{"all", "a\x00ll"}}}}},
		{"wide keys", "projects", "member", nil, domain.Bootstrap{Projects: []domain.Project{{ID: "root", DependencyIDs: long}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := &resourceAccessPolicy{store: view, workspace: ws, key: test.key, metadata: domain.Bootstrap{ViewerRole: test.role}, pointContent: func(id string) bool { return id == team }}
			ref := "root"
			if test.kind == "initiatives" {
				ref = "child"
			}
			type result struct {
				source, output domain.Bootstrap
				allowed        bool
				held           int
				err            error
			}
			run := func(control bool) result {
				r := &ResourceRead{store: view}
				defer r.Close()
				ctx := snap.Context()
				pages := map[string]int{}
				if !control {
					ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
						if !strings.Contains(q, " FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND ") {
							return
						}
						group := args[1].(string)
						if strings.HasPrefix(q, "SELECT COUNT(*),") {
							group += " preflight"
						}
						pages[group]++
						size := 0
						for _, arg := range args[2:] {
							size += len(arg.(string))
						}
						if size > 16<<10 && (len(args) != 3 || !strings.Contains(q, "AND record_key=")) || len(args)-2 > 100 {
							t.Fatalf("page: %d keys / %d bytes", len(args)-2, size)
						}
					})
				}
				base := view.MetadataWorkUsedForTesting()
				got := result{source: test.data}
				if control {
					got.err = r.pointDetailReferences(ctx, p, &got.source)
				} else {
					got.err = r.references(ctx, p, &got.source)
				}
				got.held = view.MetadataWorkUsedForTesting() - base
				if got.err == nil {
					if !control {
						for _, suffix := range []string{"", " preflight"} {
							if test.name == "wide keys" && pages["projects"+suffix] != 2 {
								t.Fatalf("expected two wide key pages: %v", pages)
							}
							if test.name == "selected" && (pages["initiatives"+suffix] != 1 || pages["labels"+suffix] != 2 || pages["projects"+suffix] != 1) {
								t.Fatalf("selected reference pages: %v", pages)
							}
						}
					}
					got.output, got.allowed, got.err = resourceReadMetadata(p, got.source, test.kind, ref)
				}
				return got
			}
			base := view.MetadataWorkUsedForTesting()
			control := run(true)
			if control.err != nil || control.held == 0 || control.allowed != (test.role != "guest") {
				t.Fatalf("point control: allowed=%t held=%d err=%v", control.allowed, control.held, control.err)
			}
			if got := run(false); !reflect.DeepEqual(got, control) {
				t.Fatalf("different references, projection or admission: held=%d want=%d err=%v", got.held, control.held, got.err)
			}
			restore := view.SetMetadataWorkLimitForTesting(base + control.held - 1)
			defer restore()
			refused := run(true)
			got := run(false)
			if !errors.Is(refused.err, ErrMetadataWorkBudget) || !errors.Is(got.err, ErrMetadataWorkBudget) || MetadataWorkContended(refused.err) != MetadataWorkContended(got.err) || view.MetadataWorkUsedForTesting() != base {
				t.Fatalf("budget: control=%v page=%v held=%d", refused.err, got.err, view.MetadataWorkUsedForTesting()-base)
			}
		})
	}
	snap.Close()
	if state, err := view.WorkspacePeerState(t.Context(), ws); err != nil || state.Current {
		t.Fatalf("pinned read changed installation: %v", err)
	}
	if !reflect.DeepEqual(before, detailStoredState(t, f)) || scaleHead(t, f) != head {
		t.Fatal("detail changed stored records, versions, counts, history or events")
	}
}
