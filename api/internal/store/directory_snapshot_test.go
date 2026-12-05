package store

import (
	"errors"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestDirectoryReadsRecoverSQLSnapshot(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace, viewer, teamID := f.data.Workspace.URLKey, f.data.Viewer.ID, f.data.Teams[0].ID
	prefix := idgen.New("directory-refresh-")
	snapshotReadSeed(t, f, prefix, "Old body")
	if err := f.MutateWorkspace(ctx, workspace, "directory.seed", "", nil, func(data *domain.Bootstrap) error {
		data.States = append(data.States, domain.WorkflowState{ID: prefix + "state", TeamID: teamID, Name: "Old state", Type: "started"})
		data.Labels = append(data.Labels, domain.IssueLabel{ID: prefix + "label", Scope: "workspace", Name: "Old label"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if report, err := f.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	before, epoch, err := view.accessStampAndEpoch(ctx, workspace)
	if err != nil || view.metadataResidency.logical[workspace].Stamp() != before {
		t.Fatal("fixture did not pin the installed revision", err)
	}
	if err := f.MutateWorkspace(ctx, workspace, "directory.presentation", "", nil, func(data *domain.Bootstrap) error {
		data.Teams[0].Name = "Current team"
		data.States[len(data.States)-1].Name = "Current state"
		data.Labels[len(data.Labels)-1].Name = "Current label"
		data.Projects[0].Name, data.Projects[0].Description = "Current project", "Current body"
		data.Projects[0].Milestones[0].Name = "Current milestone"
		data.Initiatives[0].Name = "Current initiative"
		data.Documents[0].Title, data.Documents[0].Content = "Current document", "Current body"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after, currentEpoch, err := view.accessStampAndEpoch(ctx, workspace)
	if err != nil || before == after || epoch == "" || epoch != currentEpoch {
		t.Fatalf("expected only the metadata revision to advance: %+v / %+v, %q / %q, %v", before, after, epoch, currentEpoch, err)
	}
	for _, kind := range []string{"users", "teams", "states"} {
		t.Run(kind, func(t *testing.T) {
			installed, found, err := view.BeginInstalledMetadataRead(ctx, workspace)
			if err != nil || !found {
				t.Fatal("installed directory unavailable", err)
			}
			defer installed.Close()
			read, err := installed.ProjectedDirectory(ctx, viewer, kind)
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			switch kind {
			case "users":
				users, err := read.Users([]string{viewer})
				if err != nil || users[viewer].ID != viewer {
					t.Fatal("missing viewer from SQL user page", err)
				}
			case "teams":
				var name string
				if err := read.VisitTeams(ctx, func(header DirectoryTeamHeader) {
					if header.Team.ID == teamID {
						item, err := read.Team(ctx, header)
						if err != nil {
							t.Fatal(err)
						}
						name = item.Name
					}
				}); err != nil || name != "Current team" {
					t.Fatalf("team name = %q, %v", name, err)
				}
			case "states":
				_, families, err := read.EffectiveWorkflowHeaders(ctx, func(team domain.Team) bool { return team.ID == teamID })
				if err != nil {
					t.Fatal(err)
				}
				var name string
				for _, header := range families[teamID] {
					if header.State.ID == prefix+"state" {
						item, err := read.WorkflowState(ctx, header)
						if err != nil {
							t.Fatal(err)
						}
						name = item.Name
					}
				}
				if name != "Current state" {
					t.Fatalf("workflow state name = %q", name)
				}
			}
			read.FinishSQL()
			if err := read.Validate(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, tc := range []struct{ kind, suffix, name string }{
		{"projects", "project", "Current project"},
		{"projectMilestones", "mile", "Current milestone"},
		{"initiatives", "initiative", "Current initiative"},
		{"documents", "document", "Current document"},
		{"labels", "label", "Current label"},
		{"label page", "label", "Current label"},
	} {
		t.Run("resource/"+tc.kind, func(t *testing.T) {
			var read *ResourceDirectoryRead
			var err error
			if tc.kind == "label page" {
				read, err = view.BeginIssueLabelDirectoryRead(ctx, workspace, viewer, nil, nil)
			} else {
				read, err = view.BeginResourceDirectoryRead(ctx, workspace, viewer, nil, tc.kind, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			found := false
			if err := read.Visit(ctx, func(header *ResourceDirectoryValue) error {
				id := prefix + tc.suffix
				if header.Project.ID != id && header.Milestone.ID != id && header.Initiative.ID != id && header.Document.ID != id && header.Label.ID != id {
					return nil
				}
				item, err := read.Load(ctx, header.Token)
				if err != nil {
					return err
				}
				defer item.Close()
				name := item.Project.Name + item.Initiative.Name + item.Document.Title + item.Label.Name
				if tc.kind == "projectMilestones" {
					name = item.Milestone.Name
				}
				if name != tc.name || tc.kind == "projects" && item.Project.Description != "Current body" {
					t.Fatalf("resource came from the old source: name=%q", name)
				}
				found = true
				return nil
			}); err != nil || !found {
				t.Fatal("missing resource from SQL snapshot", err)
			}
		})
	}
	t.Run("document list", func(t *testing.T) {
		read, err := view.BeginDocumentDirectoryRead(ctx, workspace, viewer, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if len(read.Entries) != 1 || read.Entries[0].Document.Title != "Current document" {
			t.Fatal("document directory did not load the current header")
		}
		item, err := read.Load(ctx, read.Entries[0].Ordinal)
		if err != nil {
			t.Fatal(err)
		}
		defer item.Close()
		if item.Document.Content != "Current body" {
			t.Fatal("document directory did not load the current body")
		}
		if err := f.MutateWorkspace(ctx, workspace, "directory.later", "", nil, func(data *domain.Bootstrap) error {
			data.Documents[0].Content = "Later body"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := read.Validate(ctx); err != nil {
			t.Fatal("a later content write invalidated a coherent directory", err)
		}
		if _, err := f.db.ExecContext(ctx, `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, viewer); err != nil {
			t.Fatal(err)
		}
		if err := read.Validate(ctx); !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatal("recovered directory accepted a policy change", err)
		}
	})
}
