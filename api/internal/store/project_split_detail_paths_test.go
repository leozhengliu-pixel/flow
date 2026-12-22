package store

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Match the request handoff and the two getProjectRecord fallbacks. Only
// trusted installed reads (auth disabled) omit the principal and delivery
// check. No route is given a preexisting SQL snapshot or a cold source.
type splitDetailPath struct {
	name string
	read func(context.Context, *domain.APIKey) (*ResourceRead, AccessContext, error)
}

func splitDetailPaths(view *SQLiteStore, f scaleFixture, ref string) []splitDetailPath {
	w, user := f.data.Workspace.URLKey, f.data.Viewer.ID
	return []splitDetailPath{
		{"point", func(ctx context.Context, key *domain.APIKey) (*ResourceRead, AccessContext, error) {
			return view.PreparePointProjectRead(ctx, w, user, key, ref)
		}},
		{"canonical", func(ctx context.Context, key *domain.APIKey) (*ResourceRead, AccessContext, error) {
			return view.PrepareProjectRead(ctx, w, user, key, ref)
		}},
		{"projected-installed", func(ctx context.Context, key *domain.APIKey) (*ResourceRead, AccessContext, error) {
			access, err := view.ResolveAccess(ctx, w, user, key)
			if err != nil {
				return nil, AccessContext{}, err
			}
			read, err := view.BeginProjectedInstalledResourcePointRead(ctx, access, "projects", ref)
			return read, access, err
		}},
		{"trusted-installed", func(ctx context.Context, _ *domain.APIKey) (*ResourceRead, AccessContext, error) {
			read, found, err := view.BeginInstalledResourcePointRead(ctx, w, "projects", ref)
			if err == nil && !found {
				err = ErrBoundedMetadataCoverage
			}
			return read, AccessContext{}, err
		}},
	}
}

// The fixture inserts the parent in SQL. Recover that actual generation
// instead of copying the fixture owner's potentially older installed copy.
func splitDetailHotView(t *testing.T, f scaleFixture) *SQLiteStore {
	t.Helper()
	view := scaleResidentProbe(f.SQLiteStore)
	t.Cleanup(view.releaseMetadataLogicalSources)
	if err := view.reloadResidentWorkspaceLogical(t.Context(), f.data.Workspace.URLKey, true); err != nil {
		t.Fatal(err)
	}
	return view
}

type splitDetailLookups struct {
	comments, revisions, milestones bool
}

func (q *splitDetailLookups) observe(ctx context.Context) context.Context {
	return WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		for _, arg := range args {
			name, ok := arg.(string)
			if !ok {
				continue
			}
			switch name {
			case projectCommentKind:
				q.comments = q.comments || strings.Contains(query, "FROM workspace_content_records")
			case projectRevisionKind:
				q.revisions = q.revisions || strings.Contains(query, "FROM workspace_content_records")
			case projectMilestoneField:
				// Ignore manifest checks which only test the field name.
				q.milestones = q.milestones || strings.Contains(query, "FROM workspace_metadata_records") && strings.Contains(query, "record_key")
			}
		}
	})
}

func (path splitDetailPath) detail(t *testing.T, view *SQLiteStore, id string, split bool) []byte {
	t.Helper()
	var seen splitDetailLookups
	read, access, err := path.read(seen.observe(t.Context()), nil)
	defer read.Close()
	if err != nil || read == nil || !read.Allowed || len(read.Data.Projects) != 1 || read.Data.Projects[0].ID != id {
		t.Fatalf("%s: expected project %q, error %v", path.name, id, err)
	}
	if path.name != "trusted-installed" {
		if err := view.ValidateAccess(t.Context(), access); err != nil {
			t.Fatal(err)
		}
	}
	if seen != (splitDetailLookups{split, split, split}) {
		t.Errorf("%s: independent reads %+v, expected split=%v", path.name, seen, split)
	}
	return scaleInstalledPointJSON(t, read.Data, "projects", id)
}

func TestProjectSplitDetailPaths(t *testing.T) {
	for _, fixture := range []string{"hot", "inline-references", "legacy-team-key"} {
		t.Run(fixture, func(t *testing.T) {
			f, _, p := splitDetailFixture(t)
			ctx, w := t.Context(), f.data.Workspace.URLKey
			switch fixture {
			case "inline-references":
				// Duplicate initiative IDs force this collection inline. The
				// project itself still has an unambiguous canonical key.
				tx := projectSplitTx(t, f)
				data := domain.Bootstrap{Workspace: f.data.Workspace, Initiatives: []domain.Initiative{
					{ID: "duplicate", Name: "first"}, {ID: "duplicate", Name: "second"},
				}}
				if err := f.writeInlineMetadataFields(ctx, tx, w, data, []string{"initiatives"}); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if fields, err := f.inlineMetadataFields(ctx, f.db, w, "projects", "initiatives"); err != nil || !slices.Equal(fields, []string{"initiatives"}) {
					t.Fatalf("inline fixture %v: %v", fields, err)
				}
			case "legacy-team-key":
				// Legacy imports can have a different physical key from the
				// JSON team ID. Keep the permission, member and project intact.
				tx := projectSplitTx(t, f)
				var row metadataRecord
				if err := tx.QueryRowContext(ctx, "SELECT collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field='teams' AND record_key=?", w, p.TeamIDs[0]).Scan(&row.order, &row.data); err != nil {
					t.Fatal(err)
				}
				if err := deleteMetadataRecordRow(ctx, tx, w, metadataRecordKey{"teams", p.TeamIDs[0]}); err != nil {
					t.Fatal(err)
				}
				if err := writeMetadataRecordRow(ctx, tx, w, metadataRecordKey{"teams", "other-physical-key"}, row, nil); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			view := splitDetailHotView(t, f)
			paths := splitDetailPaths(view, f, p.SlugID)
			before := make(map[string][]byte)
			for _, path := range paths {
				before[path.name] = path.detail(t, view, p.ID, false)
			}
			enableSplitDetailForTest(t, f, p)
			// A phase transition alone need not invalidate the installed copy.
			// Prove that point authorization could still take the warm path.
			source, err := view.retainMetadataLogicalSource(ctx, w)
			if err != nil {
				t.Fatal(err)
			}
			stamp, epoch, err := view.accessStampAndEpoch(ctx, w)
			current := !source.behind.Load() && source.Stamp() == stamp
			source.Release()
			if err != nil || !current || epoch == "" {
				t.Fatalf("expected a current installed source: %v", err)
			}
			for _, path := range paths {
				t.Run(path.name, func(t *testing.T) {
					got := path.detail(t, view, p.ID, true)
					if !bytes.Equal(got, before[path.name]) {
						t.Error("project detail changed at cutover")
					}
					if path.name == "trusted-installed" {
						return
					}
					denied := &domain.APIKey{ID: "limited", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{"other"}}
					var seen splitDetailLookups
					blocked, _, err := path.read(seen.observe(t.Context()), denied)
					defer blocked.Close()
					if err != nil && !errors.Is(err, ErrAuthForbidden) || blocked != nil && (blocked.Allowed || len(blocked.Data.Projects) != 0) || seen != (splitDetailLookups{}) {
						t.Fatalf("denied read fetched children or returned data: %+v, %v", seen, err)
					}
				})
			}
			// Remove only the tail. Both the installed copy and the embedded
			// parent still contain it. Neither may satisfy a phase-3 detail.
			tx := projectSplitTx(t, f)
			result, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", w, projectCommentKind, p.ID, p.Comments[1].ID)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("deleted %d comments: %v", n, err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			for _, path := range paths {
				t.Run(path.name+"-missing", func(t *testing.T) {
					var seen splitDetailLookups
					read, _, err := path.read(seen.observe(t.Context()), nil)
					defer read.Close()
					if read != nil || !errors.Is(err, errProjectChildRows) || !seen.comments {
						t.Fatalf("missing independent comment: reads=%+v, returned=%v, error=%v", seen, read != nil, err)
					}
				})
			}
			if fixture == "inline-references" {
				// The missing project child must not affect initiative reads.
				read, found, err := view.BeginInstalledResourcePointRead(ctx, w, "initiatives", "duplicate")
				defer read.Close()
				if err != nil || !found || read == nil || !read.Allowed || len(read.Data.Initiatives) != 1 || read.Data.Initiatives[0].Name != "first" {
					t.Fatalf("changed initiative selection: %v", err)
				}
			}
		})
	}
}

func TestProjectSplitDetailPathsInlineProject(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	const id = "inline-duplicate"
	if err := f.MutateWorkspace(WithColdWork(ctx, "inline project detail fixture"), w.URLKey, "test.inline_project_detail", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = []domain.Project{{ID: id, Name: "first"}, {ID: id, Name: "second"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if inline, err := metadataFieldStoredInline(ctx, f.db, f.dialect, w.URLKey, "projects"); err != nil || !inline {
		t.Fatalf("expected inline projects: %v", err)
	}
	view := splitDetailHotView(t, f)
	paths := splitDetailPaths(view, f, id)
	before := make(map[string][]byte)
	// Simulate an inconsistent phase-3 marker in this isolated fixture.
	// Duplicate project IDs cannot be mapped to a unique set of children.
	for phase := projectSplitEmbedded; phase <= projectSplitReadRows; phase++ {
		if phase != projectSplitEmbedded {
			tx := projectSplitTx(t, f)
			if err := tx.advanceProjectSplitState(ctx, w.ID, projectSplitState{phase: phase - 1}, projectSplitState{phase: phase}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		for _, path := range paths {
			if phase < projectSplitReadRows {
				got := path.detail(t, view, id, false)
				if phase == projectSplitEmbedded {
					before[path.name] = got
				} else if !bytes.Equal(got, before[path.name]) {
					t.Errorf("%s: inline detail changed at phase %d", path.name, phase)
				}
				continue
			}
			t.Run(path.name, func(t *testing.T) {
				var seen splitDetailLookups
				read, _, err := path.read(seen.observe(t.Context()), nil)
				defer read.Close()
				if read != nil || !errors.Is(err, ErrBoundedMetadataCoverage) || seen != (splitDetailLookups{}) {
					t.Fatalf("ambiguous inline parent: reads=%+v, returned=%v, error=%v", seen, read != nil, err)
				}
			})
		}
	}
}
