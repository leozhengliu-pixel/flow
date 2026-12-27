package store

import (
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestResidentRecordSingleParent(t *testing.T) {
	scope := MetadataRecordScope{Fields: []string{"teamSettings"}, Write: []RecordKey{{"projects", "first"}, {"projects", "second"}}}
	if residentRecordWriterReady(WithMetadataRecords(t.Context(), scope), "project.comment_resolved") {
		t.Fatal("two thread parents require the complete selection")
	}
}

func TestStreamedDirectoryLockOrder(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	const group = "label_group_directory"
	for _, tc := range []struct {
		event, field, id string
		fields           []string
		probeLabel       bool
	}{
		{"project.updated", "projects", "ci-project-00", []string{"labels", "labelGroups", "teams", "teamSettings", "teamParents"}, false},
		{"api_key.updated", "apiKeys", "ci-key-0", []string{"teams"}, false},
		{"label_group.updated", "labelGroups", group, []string{"labels"}, false},
		{"label_group.updated", "labelGroups", group, []string{"labels"}, true},
	} {
		name := tc.event + "/account"
		if tc.probeLabel {
			name = tc.event + "/label"
		}
		t.Run(name, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "directory fixture"), ws, "test.group", group, nil, func(data *domain.Bootstrap) error {
				data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: group, Name: "Group"})
				data.Labels = append(data.Labels, domain.IssueLabel{ID: "directory-label", Name: "Child", GroupID: group})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			selectedExtraWorkspace(t, f, ws+"-selected")
			ctx := ContextWithActor(t.Context(), f.data.Viewer)
			var payload any
			if tc.event == "project.updated" {
				ctx = WithScopedSelectionWrite(ctx)
				payload = domain.ProjectMutationInput{LabelIDs: []string{"ci-label-1"}}
			}
			scope := MetadataRecordScope{Fields: tc.fields, Write: []RecordKey{{tc.field, tc.id}}}
			later := rowLock{"SELECT id FROM account_state WHERE id=1", nil}
			if tc.probeLabel {
				later = pairMetadataRow(ws, "labels", "directory-label")
			}
			requireLockOrder(t, f, pairMetadataRow(ws, tc.field, tc.id), later, func() error {
				return f.MutateWorkspaceScoped(ctx, ws, tc.event, tc.id, payload, scope, func(d *domain.Bootstrap) error {
					switch tc.field {
					case "projects":
						d.Projects[0].LabelIDs = []string{"ci-label-1"}
					case "apiKeys":
						d.APIKeys[0].TeamIDs = []string{d.Teams[0].ID}
						d.APIKeys[0].TeamRestriction = "selected"
					case "labelGroups":
						at := time.Now().UTC()
						d.LabelGroups[0].ArchivedAt = &at
						for i := range d.Labels {
							if d.Labels[i].GroupID == group {
								d.Labels[i].ArchivedAt = &at
								return nil
							}
						}
						return errors.New("missing group label")
					}
					return nil
				})
			})
			var selected string
			if err := f.db.QueryRowContext(ctx, "SELECT last_workspace_key FROM account_state WHERE id=1").Scan(&selected); err != nil || selected != ws {
				t.Fatalf("workspace selection after edit = %q, error = %v", selected, err)
			}
		})
	}
}
