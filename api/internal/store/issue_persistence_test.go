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
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func scaleIssuePersistenceFixture(t *testing.T, projects []domain.Project, documents []domain.Document) (scaleFixture, domain.Issue) {
	t.Helper()
	f := journalScaleDatabase(t)
	at := utcDay(time.Now().UTC()).AddDate(0, 0, -15)
	person := domain.User{ID: "p21-person", Name: "Person", Active: true}
	team := domain.Team{ID: "p21-team", Name: "Selected private team", Key: "P21", Private: true}
	state := domain.WorkflowState{ID: "p21-started", Name: "Started", Type: "started", TeamID: team.ID}
	issue := domain.Issue{ID: "p21-issue", Identifier: "P21-1", Number: 1, Version: 1, Title: "Before", Team: team, Creator: person, State: state, CreatedAt: at, UpdatedAt: at, Project: &domain.ProjectSummary{ID: "p21-project", Name: "Selected"}}
	for index := range projects {
		if projects[index].CreatedAt.IsZero() {
			projects[index].CreatedAt = at
		}
		projects[index].Status = domain.ProjectStatus{ID: "p21-project-status", Name: "Planned", Type: "planned"}
	}
	for index := range documents {
		documents[index].CreatedAt = at
	}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), f.data.Workspace.URLKey, "scale_p21.issue_persistence_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Users = append(data.Users, person)
		data.Teams = append(data.Teams, team)
		data.States = append(data.States, state, domain.WorkflowState{ID: "p21-completed", Name: "Completed", Type: "completed", TeamID: team.ID})
		// A team is stored with its settings, so that a later write can change them.
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, Timezone: "Etc/UTC", EstimateType: "notUsed", DefaultStateID: defaultStateID(data, team.ID)}
		data.Projects = append(data.Projects, projects...)
		data.Documents = append(data.Documents, documents...)
		data.Issues = append(data.Issues, issue)
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: "p21-hook", Enabled: true, URL: "https://example.invalid"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, issue
}

func scaleIssuePersistenceView(t *testing.T, f scaleFixture, bounded, reload bool) *SQLiteStore {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	if reload {
		f.mu.Lock()
		f.forgetCopyRevisionLocked(workspace)
		f.mu.Unlock()
		if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
	}
	if !bounded {
		return f.SQLiteStore
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	return view
}

type scaleIssuePhysicalField struct {
	Shape string
	Root  json.RawMessage
	Rows  []struct {
		Key   string
		Order int
		Raw   json.RawMessage
	}
}

func scaleIssuePhysical(t *testing.T, repo *SQLiteStore, workspace, name string) scaleIssuePhysicalField {
	t.Helper()
	var raw []byte
	if err := repo.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	var shapes map[string]string
	if err := json.Unmarshal(root[metadataCollectionsKey], &shapes); err != nil {
		t.Fatal(err)
	}
	result := scaleIssuePhysicalField{Shape: shapes[name], Root: root[name]}
	rows, err := repo.db.QueryContext(t.Context(), `SELECT record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field=? ORDER BY collection_order,record_key`, workspace, name)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var item struct {
			Key   string
			Order int
			Raw   json.RawMessage
		}
		if err := rows.Scan(&item.Key, &item.Order, &item.Raw); err != nil {
			t.Fatal(err)
		}
		result.Rows = append(result.Rows, item)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

// scaleIssueNative returns the installed native value of a field. The resident
// image omits project progress histories while the bounded logical source keeps
// the stored series, so projects compare without them; tests read the stored
// series from the physical rows (scaleIssueStoredProjects).
func scaleIssueNative(t *testing.T, repo *SQLiteStore, workspace, name string) any {
	t.Helper()
	var native any
	if !repo.BoundedMetadataEnabled() {
		data, _ := repo.storedWorkspace(workspace)
		index, _, _ := metadataLogicalField(name)
		native = reflect.ValueOf(data).Field(index).Interface()
	} else {
		source, err := repo.retainMetadataLogicalSource(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Release()
		index, _, _ := metadataLogicalField(name)
		value, err := source.fields[index].Value(t.Context(), metadataWorkBytes())
		if err != nil {
			t.Fatal(err)
		}
		native = value.Interface()
	}
	if projects, ok := native.([]domain.Project); ok {
		projects = slices.Clone(projects)
		for index := range projects {
			projects[index].IssueCountHistory, projects[index].ScopeHistory, projects[index].CompletedScopeHistory = nil, nil, nil
			projects[index].InProgressScopeHistory, projects[index].ProgressHistory, projects[index].ProgressHistoryCompact = nil, nil, false
		}
		native = projects
	}
	return native
}

// scaleIssueStoredProjects decodes the stored project records, with their
// progress histories, from a physical projects field.
func scaleIssueStoredProjects(t *testing.T, field scaleIssuePhysicalField) []domain.Project {
	t.Helper()
	var projects []domain.Project
	if len(field.Rows) == 0 {
		if err := json.Unmarshal(field.Root, &projects); err != nil {
			t.Fatal(err)
		}
		return projects
	}
	for _, row := range field.Rows {
		var project domain.Project
		if err := json.Unmarshal(row.Raw, &project); err != nil {
			t.Fatal(err)
		}
		projects = append(projects, project)
	}
	return projects
}

func scaleIssuePersistenceUpdate(t *testing.T, repo *SQLiteStore, workspace string, issue domain.Issue, business bool, contexts ...context.Context) domain.Issue {
	t.Helper()
	ctx := t.Context()
	if len(contexts) != 0 {
		ctx = contexts[0]
	}
	input := domain.IssueUpdateInput{Title: new("Updated"), StateID: new("p21-completed"), Estimate: new(float64(7)), ProjectMilestoneID: new("milestone")}
	updated, err := repo.UpdateIssueRecord(ctx, workspace, issue.ID, &issue.Version, IssueMutationScope{Payload: input}, func(data *domain.Bootstrap, current *domain.Issue) error {
		if !slices.ContainsFunc(data.Projects, func(project domain.Project) bool { return project.ID == current.Project.ID }) {
			t.Fatal("project callback input absent")
		}
		current.Title = *input.Title
		current.Estimate = input.Estimate
		current.ProjectMilestoneID = input.ProjectMilestoneID
		for _, state := range data.States {
			if state.ID == *input.StateID {
				current.State = state
				break
			}
		}
		if business {
			at := issue.CreatedAt.AddDate(0, 0, 1)
			data.Activities[current.ID] = append(data.Activities[current.ID], domain.ActivityEvent{ID: "p21-activity", Type: "issue.updated", Actor: issue.Creator, CreatedAt: at, Metadata: domain.ActivityMetadata{"stateBeforeId": issue.State.ID, "stateBeforeType": issue.State.Type, "estimateBefore": "1", "title": "Updated"}})
			data.Notifications = append(data.Notifications, domain.Notification{ID: "p21-notification", RecipientID: issue.Creator.ID, Actor: issue.Creator, IssueID: current.ID, SourceID: current.ID, SourceType: "issue", Type: "issue", Category: "assigned", CreatedAt: at, UpdatedAt: at})
			data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "p21-delivery", NotificationID: "p21-notification", RecipientID: issue.Creator.ID, Channel: "email", Status: "pending", CreatedAt: at, UpdatedAt: at})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	updated.UpdatedAt = time.Time{}
	return updated
}

func TestScaleIssuePersistenceSplitBusiness(t *testing.T) {
	for _, reload := range []bool{false, true} {
		t.Run(fmt.Sprint("reload=", reload), func(t *testing.T) {
			var physical []scaleIssuePhysicalField
			var native []any
			var issues []domain.Issue
			var effects []map[string][]json.RawMessage
			for _, bounded := range []bool{false, true} {
				f, issue := scaleIssuePersistenceFixture(t, []domain.Project{
					{ID: "p21-project", Name: "Selected", TeamIDs: []string{"p21-team"}, Milestones: []domain.ProjectMilestone{{ID: "milestone"}}},
					{ID: "unrelated-project", Description: strings.Repeat("unrelated body ", 20000)},
				}, nil)
				workspace := f.data.Workspace.URLKey
				repo := scaleIssuePersistenceView(t, f, bounded, reload)
				var webhook []domain.DomainEvent
				var realtime []domain.RealtimeEvent
				repo.SetWebhookSink(func(_ string, event domain.DomainEvent) { webhook = append(webhook, event) })
				repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
					if event.Type == "issue.updated" {
						realtime = append(realtime, event)
					}
				})
				prior := scaleIssuePhysical(t, repo, workspace, "projects").Rows[1].Raw
				issues = append(issues, scaleIssuePersistenceUpdate(t, repo, workspace, issue, true))
				outputs := map[string][]json.RawMessage{}
				rows, err := f.db.QueryContext(t.Context(), `SELECT kind,data FROM workspace_content_records WHERE workspace_key=? AND kind IN ('activity','notification','delivery') ORDER BY kind,id`, workspace)
				if err != nil {
					t.Fatal(err)
				}
				for rows.Next() {
					var kind string
					var raw json.RawMessage
					if err := rows.Scan(&kind, &raw); err != nil {
						rows.Close()
						t.Fatal(err)
					}
					outputs[kind] = append(outputs[kind], raw)
				}
				err = rows.Err()
				rows.Close()
				if err != nil {
					t.Fatal(err)
				}
				for _, kind := range []string{"activity", "notification", "delivery"} {
					if len(outputs[kind]) != 1 {
						t.Fatal("business side effect missing", kind, len(outputs[kind]))
					}
				}
				if len(webhook) != 1 || len(realtime) != 1 || len(webhook[0].PreviousValues) == 0 {
					t.Fatal("issue webhook/realtime/previous-values effects missing")
				}
				outputs["webhook-input"] = []json.RawMessage{webhook[0].Payload, webhook[0].PreviousValues}
				var payload map[string]json.RawMessage
				if err := json.Unmarshal(realtime[0].Payload, &payload); err != nil {
					t.Fatal(err)
				}
				var entity domain.Issue
				if err := json.Unmarshal(payload["entity"], &entity); err != nil {
					t.Fatal(err)
				}
				entity.UpdatedAt = time.Time{}
				payload["entity"], _ = json.Marshal(entity)
				encoded, _ := json.Marshal(payload)
				outputs["realtime"] = []json.RawMessage{encoded}
				var content string
				if err := f.db.QueryRowContext(t.Context(), `SELECT content FROM issue_search_documents WHERE workspace_key=? AND issue_id=?`, workspace, issue.ID).Scan(&content); err != nil {
					t.Fatal(err)
				}
				encoded, _ = json.Marshal(content)
				outputs["issue-search"] = []json.RawMessage{encoded}
				effects = append(effects, outputs)
				if repo.BoundedMetadataEnabled() {
					runProjectProgressFixture(t, repo, workspace)
				}
				state := scaleIssuePhysical(t, repo, workspace, "projects")
				if string(prior) != string(state.Rows[1].Raw) {
					t.Fatal("unrelated project row changed")
				}
				physical = append(physical, state)
				native = append(native, scaleIssueNative(t, repo, workspace, "projects"))
				if bounded && (repo.WorkspaceMetadataDecodes() != 0 || repo.MetadataWorkUsedForTesting() != 0) {
					t.Fatal("bounded writer decoded full metadata or leaked work")
				}
			}
			if !reflect.DeepEqual(physical[0], physical[1]) || !reflect.DeepEqual(native[0], native[1]) || !reflect.DeepEqual(issues[0], issues[1]) || !reflect.DeepEqual(effects[0], effects[1]) {
				t.Fatal("literal/bounded split physical/native/business output differs",
					reflect.DeepEqual(physical[0], physical[1]), reflect.DeepEqual(native[0], native[1]), reflect.DeepEqual(issues[0], issues[1]), reflect.DeepEqual(effects[0], effects[1]))
			}
		})
	}
}

func TestScaleIssuePersistenceInlineProjectShapes(t *testing.T) {
	for _, keepInline := range []bool{false, true} {
		t.Run(fmt.Sprint("keepInline=", keepInline), func(t *testing.T) {
			var physical []scaleIssuePhysicalField
			var native []any
			for _, bounded := range []bool{false, true} {
				projects := []domain.Project{{ID: "p21-project", Name: "First native"}, {ID: "p21-project", Name: "后置项目"}}
				if keepInline {
					projects = append(projects, domain.Project{ID: "sibling", Name: "Sibling one"}, domain.Project{ID: "sibling", Name: "Sibling two"})
				}
				f, issue := scaleIssuePersistenceFixture(t, projects, nil)
				workspace := f.data.Workspace.URLKey
				repo := scaleIssuePersistenceView(t, f, bounded, false)
				before := scaleIssuePhysical(t, repo, workspace, "projects")
				if before.Shape != "" || len(before.Rows) != 0 {
					t.Fatal("duplicate fixture did not start inline")
				}
				scaleIssuePersistenceUpdate(t, repo, workspace, issue, false)
				physical = append(physical, scaleIssuePhysical(t, repo, workspace, "projects"))
				native = append(native, scaleIssueNative(t, repo, workspace, "projects"))
				if bounded && (repo.WorkspaceMetadataDecodes() != 0 || repo.MetadataWorkUsedForTesting() != 0) {
					t.Fatal("inline project writer decoded full metadata or leaked work")
				}
			}
			if !reflect.DeepEqual(physical[0], physical[1]) || !reflect.DeepEqual(native[0], native[1]) {
				t.Fatal("inline physical/native state differs", physical, native)
			}
			// An inline field has no rows to rebase onto: the duplicate entries
			// stay (no first-occurrence removal) and the field stays inline.
			wantCount := 2
			if keepInline {
				wantCount = 4
			}
			if physical[1].Shape != "" || len(native[1].([]domain.Project)) != wantCount {
				t.Fatal("inline duplicates were removed or the shape changed", physical[1].Shape, native[1])
			}
		})
	}
}

func TestScaleIssuePersistenceDocumentChaining(t *testing.T) {
	for _, inlineProjects := range []bool{false, true} {
		for _, inlineDocuments := range []bool{false, true} {
			t.Run(fmt.Sprintf("projectsInline=%t/documentsInline=%t", inlineProjects, inlineDocuments), func(t *testing.T) {
				var physical [][]scaleIssuePhysicalField
				var native [][]any
				for _, reload := range []bool{false, true} {
					projects := []domain.Project{{ID: "p21-project", Name: "Selected"}}
					documents := []domain.Document{{ID: "p21-document", IssueID: "p21-issue", IssueTeamID: "p21-team", InheritedTeamIDs: []string{"p21-team"}, ProjectIDs: []string{"p21-project"}, Title: "文档"}}
					if inlineProjects {
						projects = append(projects, projects[0], domain.Project{ID: "sibling", Name: "A"}, domain.Project{ID: "sibling", Name: "B"})
					}
					if inlineDocuments {
						documents = append(documents, documents[0], domain.Document{ID: "sibling", Title: "A"}, domain.Document{ID: "sibling", Title: "B"})
					}
					f, issue := scaleIssuePersistenceFixture(t, projects, documents)
					workspace := f.data.Workspace.URLKey
					repo := scaleIssuePersistenceView(t, f, true, reload)
					selected, _ := repo.storedWorkspace(workspace)
					selected.Issues = []domain.Issue{issue}
					inputs, err := repo.loadIssueProjectInputs(t.Context(), workspace, &selected, issue, domain.IssueUpdateInput{})
					if err != nil {
						t.Fatal(err)
					}
					defer inputs.close()
					if err := inputs.loadIssueDocuments(t.Context(), map[string]bool{issue.ID: true}); err != nil {
						t.Fatal(err)
					}
					var baseline domain.Bootstrap
					inputs.installProjects(&selected, &baseline)
					var updatedDocuments []domain.Document
					for _, document := range selected.Documents {
						if document.IssueID == issue.ID {
							document.IssueTeamID = "destination"
							document.InheritedTeamIDs = []string{"destination", "p21-team"}
						}
						updatedDocuments = append(updatedDocuments, document)
					}
					updated := issue
					updated.Estimate = new(float64(7))
					repo.writeMu.Lock()
					ctx, _ := repo.watchMetadataWrite(t.Context(), workspace)
					tx, err := repo.db.BeginTx(ctx, repo.recordTxOptions())
					if err != nil {
						repo.writeMu.Unlock()
						t.Fatal(err)
					}
					err = repo.writeIssueRecord(ctx, tx, workspace, updated, selected)
					var publication *metadataLogicalPublication
					if err == nil {
						publication, err = repo.persistSelectedIssueMetadata(ctx, tx, workspace, selected, []domain.Issue{issue}, []domain.Issue{updated}, updatedDocuments, inputs)
					}
					if err == nil && len(tx.progressJobs) > 0 {
						_, err = insertDomainEvent(ctx, tx, domainEventRow{
							ID: idgen.New("evt_"), Type: "issue.updated", AggregateID: issue.ID, Payload: []byte("{}"),
							CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), WorkspaceID: f.data.Workspace.ID, WorkspaceKey: workspace,
						})
					}
					if err == nil {
						err = tx.Commit()
					}
					if err == nil && publication != nil {
						err = publication.Install()
					}
					if publication != nil {
						publication.Close()
					}
					tx.Rollback()
					repo.writeMu.Unlock()
					if err != nil {
						t.Fatal("document/progress transaction failed", reload, err)
					}
					if !inlineProjects {
						runProjectProgressFixture(t, repo, workspace)
					}
					projectRows := scaleIssuePhysical(t, repo, workspace, "projects")
					storedProjects := scaleIssueStoredProjects(t, projectRows)
					if len(storedProjects) != len(projects) || len(storedProjects[0].IssueCountHistory) == 0 {
						t.Fatal("chained write lost project progress or duplicates", reload, len(storedProjects))
					}
					storedDocs := scaleIssueNative(t, repo, workspace, "documents").([]domain.Document)
					if len(storedDocs) != len(documents) || storedDocs[0].ID != documents[0].ID || storedDocs[0].IssueTeamID != "destination" ||
						!slices.Equal(storedDocs[0].InheritedTeamIDs, []string{"destination", "p21-team"}) {
						t.Fatal("chained write lost the document scope or duplicates", reload, len(storedDocs))
					}
					physical = append(physical, []scaleIssuePhysicalField{projectRows, scaleIssuePhysical(t, repo, workspace, "documents")})
					native = append(native, []any{scaleIssueNative(t, repo, workspace, "projects"), storedDocs})
					inputs.close()
					if repo.MetadataWorkUsedForTesting() != 0 || repo.WorkspaceMetadataDecodes() != 0 {
						t.Fatal("document/progress owner leaked or decoded full metadata")
					}
				}
				if !reflect.DeepEqual(physical[0], physical[1]) || !reflect.DeepEqual(native[0], native[1]) {
					t.Fatal("chained physical/native project/document postimages differ",
						reflect.DeepEqual(physical[0], physical[1]), reflect.DeepEqual(native[0], native[1]))
				}
			})
		}
	}
}

func TestScaleIssuePersistenceRollbackAndAdmission(t *testing.T) {
	for _, mode := range []string{"callback", "cancel", "inline-cancel", "quota", "root"} {
		t.Run(mode, func(t *testing.T) {
			projects := []domain.Project{{ID: "p21-project", Name: "Selected"}}
			if mode == "root" || mode == "inline-cancel" {
				projects = append(projects, projects[0])
			}
			f, issue := scaleIssuePersistenceFixture(t, projects, nil)
			workspace := f.data.Workspace.URLKey
			view := scaleIssuePersistenceView(t, f, true, false)
			if mode == "root" {
				var raw []byte
				if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var root map[string]json.RawMessage
				var grown []domain.Project
				if err := json.Unmarshal(raw, &root); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(root["projects"], &grown); err != nil {
					t.Fatal(err)
				}
				for index := range grown {
					grown[index].Description = strings.Repeat("legal oversized inline body ", 20000)
				}
				root["projects"], _ = json.Marshal(grown)
				raw, _ = json.Marshal(root)
				if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_states SET data=? WHERE workspace_key=?`, raw, workspace); err != nil {
					t.Fatal(err)
				}
				f.mu.Lock()
				f.forgetCopyRevisionLocked(workspace)
				f.mu.Unlock()
				if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), f.SQLiteStore, workspace); err != nil {
					t.Fatal(err)
				}
				t.Log("oversized inline root remains admitted until a writer-local quota failure")
			}
			prior := scaleIssuePhysical(t, f.SQLiteStore, workspace, "projects")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "inline-cancel" {
				ctx = WithSQLStatementObserver(ctx, func(query string) {
					if strings.HasPrefix(query, "UPDATE workspace_states SET workspace_id=") {
						cancel()
					}
				})
			}
			limit := view.metadataResidency.work.limit
			want := errors.New("callback rollback")
			_, err := view.UpdateIssueRecord(ctx, workspace, issue.ID, &issue.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{ProjectID: &issue.Project.ID}}, func(data *domain.Bootstrap, current *domain.Issue) error {
				current.Title = "Must roll back"
				switch mode {
				case "callback":
					return want
				case "cancel":
					cancel()
					return ctx.Err()
				case "quota", "root":
					view.metadataResidency.work.limit = view.metadataResidency.work.used
				}
				return nil
			})
			view.metadataResidency.work.limit = limit
			switch mode {
			case "callback":
				if !errors.Is(err, want) {
					t.Fatal(err)
				}
			case "cancel", "inline-cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			default:
				if !errors.Is(err, ErrMetadataWorkBudget) {
					t.Fatal("explicit admission error missing", err)
				}
			}
			stored, readErr := f.IssueRecord(t.Context(), workspace, issue.ID)
			if readErr != nil || stored.Title != issue.Title || stored.Version != issue.Version || !reflect.DeepEqual(prior, scaleIssuePhysical(t, f.SQLiteStore, workspace, "projects")) || view.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("rollback/cancel/admission altered canonical state or leaked", err, readErr)
			}
		})
	}
}

func TestScaleIssuePersistenceInlineDynamicWork(t *testing.T) {
	var physical []scaleIssuePhysicalField
	var native []any
	var peak int
	for _, bounded := range []bool{false, true} {
		projects := []domain.Project{{ID: "p21-project", Name: "First"}, {ID: "p21-project", Name: "Last"}, {ID: "duplicate", Name: "A"}, {ID: "duplicate", Name: "B"}}
		for index := range 80 {
			projects = append(projects, domain.Project{ID: fmt.Sprint("unrelated-", index), Name: "Native header"})
		}
		f, issue := scaleIssuePersistenceFixture(t, projects, nil)
		workspace := f.data.Workspace.URLKey
		repo := scaleIssuePersistenceView(t, f, bounded, false)
		var raw []byte
		if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if len(raw) > MetadataRecordPageMaxBytes {
			t.Fatal("fixture exceeded explicit inline root envelope")
		}
		ctx := WithSQLStatementObserver(t.Context(), func(query string) {
			if bounded && strings.HasPrefix(query, "UPDATE workspace_states SET workspace_id=") {
				peak = max(peak, repo.MetadataWorkUsedForTesting())
			}
		})
		scaleIssuePersistenceUpdate(t, repo, workspace, issue, false, ctx)
		physical = append(physical, scaleIssuePhysical(t, repo, workspace, "projects"))
		native = append(native, scaleIssueNative(t, repo, workspace, "projects"))
		if bounded && repo.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("dynamic inline work leaked")
		}
	}
	if !reflect.DeepEqual(physical[0], physical[1]) || !reflect.DeepEqual(native[0], native[1]) || peak <= metadataLogicalInlineWorkLimit {
		t.Fatal("dynamic inline physical/native equality or >2MiB ownership failed", peak)
	}
	t.Logf("inline_live_admission=%d", peak)
}

func TestScaleIssuePersistenceInlineNativeNoop(t *testing.T) {
	nativeAt := time.Now().UTC()
	var physical []scaleIssuePhysicalField
	var native []any
	for _, reload := range []bool{false, true} {
		f, issue := scaleIssuePersistenceFixture(t, []domain.Project{
			{ID: "p21-project", Name: "First", CreatedAt: nativeAt},
			{ID: "p21-project", Name: "Last", CreatedAt: nativeAt, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Date: utcDay(nativeAt), Value: 7}}},
		}, nil)
		workspace := f.data.Workspace.URLKey
		repo := scaleIssuePersistenceView(t, f, true, reload)
		prior := scaleIssuePhysical(t, repo, workspace, "projects")
		_, err := repo.UpdateIssueRecord(t.Context(), workspace, issue.ID, &issue.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: new("Title only")}}, func(_ *domain.Bootstrap, current *domain.Issue) error {
			current.Title = "Title only"
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		state := scaleIssuePhysical(t, repo, workspace, "projects")
		values := scaleIssueNative(t, repo, workspace, "projects").([]domain.Project)
		// The inline duplicates have no rows to rebase onto, so neither copy
		// is dropped: the first takes the progress refresh like any project
		// and the second keeps its native values.
		stored := scaleIssueStoredProjects(t, state)
		if reflect.DeepEqual(prior, state) || state.Shape != "" || len(values) != 2 || values[0].CreatedAt != nativeAt || len(stored) != 2 ||
			len(stored[0].IssueCountHistory) == 0 || len(stored[1].ProgressHistory) != 1 {
			t.Fatal("inline duplicate/native-time contract changed", reload, state.Shape, len(values))
		}
		physical = append(physical, state)
		native = append(native, values)
		if repo.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("inline no-write owner leaked")
		}
	}
	if !reflect.DeepEqual(physical[0], physical[1]) || !reflect.DeepEqual(native[0], native[1]) {
		t.Fatal("inline no-write physical/native snapshots differ")
	}
}

func TestScaleIssuePersistenceUnknownStamp(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "First"}, {ID: "p21-project", Name: "Last"}}, nil)
	workspace := f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	source, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	unknown, err := source.Transform(t.Context(), func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		return metadataAggregateStoredNode{node}, false, nil
	})
	source.Release()
	if err != nil {
		t.Fatal(err)
	}
	if err := unknown.setStamp(copyStamp{workspaceID: f.data.Workspace.ID, revision: -1}); err != nil {
		unknown.Release()
		t.Fatal(err)
	}
	view.installMetadataLogicalSource(workspace, unknown)
	scaleIssuePersistenceUpdate(t, view, workspace, issue, false)
	source, err = view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	if source.Stamp().revision != -1 || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("unknown source revision was promoted or owner leaked", source.Stamp())
	}
	physical := scaleIssuePhysical(t, f.SQLiteStore, workspace, "projects")
	native := scaleIssueNative(t, view, workspace, "projects").([]domain.Project)
	// The inline duplicates have no rows to rebase onto: both stay, in SQL
	// and in the warm native postimage, and the field stays inline.
	var stored []domain.Project
	if err := json.Unmarshal(physical.Root, &stored); err != nil {
		t.Fatal(err)
	}
	if physical.Shape != "" || len(physical.Rows) != 0 || len(stored) != 2 || len(native) != 2 ||
		stored[0].Name != native[0].Name || stored[1].Name != native[1].Name || len(stored[0].IssueCountHistory) == 0 {
		t.Fatal("unknown-stamp transaction lost inline duplicates or diverged from SQL", physical, native)
	}
}

func TestScaleIssuePersistenceCanonicalPeerRebase(t *testing.T) {
	var physical []scaleIssuePhysicalField
	var native []any
	peerAt, err := time.Parse(time.RFC3339Nano, "2026-11-14T13:22:33.123456789+05:45")
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("canonical peer body ", 150000)
	var peak int
	for _, reload := range []bool{false, true} {
		f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
		workspace := f.data.Workspace.URLKey
		repo := scaleIssuePersistenceView(t, f, false, reload)
		beforeDecodes := repo.WorkspaceMetadataDecodes()
		var raw []byte
		if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key='p21-project'`, workspace).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var project domain.Project
		if err := json.Unmarshal(raw, &project); err != nil {
			t.Fatal(err)
		}
		project.Name, project.Description, project.CreatedAt = "Peer rename", body, peerAt
		raw, err = json.Marshal(project)
		if err != nil {
			t.Fatal(err)
		}
		// A supported SQL producer changes this canonical row while the
		// installed native generation remains the writer's old preimage.
		if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key='p21-project'`, raw, workspace); err != nil {
			t.Fatal(err)
		}
		ctx := WithSQLStatementObserver(t.Context(), func(string) {
			peak = max(peak, repo.MetadataWorkUsedForTesting())
		})
		scaleIssuePersistenceUpdate(t, repo, workspace, issue, false, ctx)
		if repo.BoundedMetadataEnabled() {
			prior := scaleIssuePhysical(t, repo, workspace, "projects")
			if len(prior.Rows) != 1 || string(prior.Rows[0].Raw) != string(raw) {
				t.Fatal("foreground issue update rewrote peer project")
			}
			runProjectProgressFixture(t, repo, workspace)
		}
		state := scaleIssuePhysical(t, repo, workspace, "projects")
		physical = append(physical, state)
		records := scaleIssueNative(t, repo, workspace, "projects").([]domain.Project)
		native = append(native, records)
		stored := scaleIssueStoredProjects(t, state)
		if len(records) != 1 || records[0].Name != project.Name || records[0].Description != body || !records[0].CreatedAt.Equal(peerAt) || len(stored) != 1 || len(stored[0].ProgressHistory) == 0 {
			t.Fatal("canonical peer fields or progress lost")
		}
		source, err := repo.retainMetadataLogicalSource(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		stamp := source.Stamp()
		source.Release()
		want, err := readMetadataStamp(t.Context(), repo.db, workspace)
		if err != nil || stamp != want || repo.MetadataWorkUsedForTesting() != 0 || repo.WorkspaceMetadataDecodes() != beforeDecodes {
			t.Fatal("peer-rebased source lost the committed stamp or leaked work", stamp, want, err)
		}
	}
	if !reflect.DeepEqual(physical[0], physical[1]) || !reflect.DeepEqual(native[0], native[1]) {
		t.Fatal("peer rebase physical/native equality differs")
	}
	// The synchronous rebase formerly admitted at least 8x the peer
	// body. Issue writers must now fit below one copy of that body.
	if peak == 0 || peak >= len(body) {
		t.Fatal("foreground admission includes the canonical project body", peak)
	}
	t.Logf("selected_canonical_bytes=%d live_admission=%d", len(body), peak)
}

func TestScaleIssuePersistenceMixedShapeBoundary(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	root["projects"], _ = json.Marshal([]domain.Project{{ID: "inline-prefix", Name: "Mixed native prefix"}})
	raw, _ = json.Marshal(root)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_states SET data=? WHERE workspace_key=?`, raw, workspace); err != nil {
		t.Fatal(err)
	}
	view := scaleIssuePersistenceView(t, f, true, true)
	prior := scaleIssuePhysical(t, f.SQLiteStore, workspace, "projects")
	_, err := view.UpdateIssueRecord(t.Context(), workspace, issue.ID, &issue.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{ProjectID: &issue.Project.ID}}, func(_ *domain.Bootstrap, current *domain.Issue) error {
		current.Title = "Must roll back"
		return nil
	})
	stored, readErr := f.IssueRecord(t.Context(), workspace, issue.ID)
	if !errors.Is(err, ErrBoundedMetadataCoverage) || readErr != nil || stored.Title != issue.Title ||
		!reflect.DeepEqual(prior, scaleIssuePhysical(t, f.SQLiteStore, workspace, "projects")) || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("mixed physical shape was silently accepted or mutated", err, readErr)
	}
}

func TestScaleIssuePersistenceCanonicalIdentityBoundary(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key='p21-project'`, workspace).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var project domain.Project
	if err := json.Unmarshal(raw, &project); err != nil {
		t.Fatal(err)
	}
	project.ID = "different-native-id"
	raw, _ = json.Marshal(project)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key='p21-project'`, raw, workspace); err != nil {
		t.Fatal(err)
	}
	prior := scaleIssuePhysical(t, f.SQLiteStore, workspace, "projects")
	_, err := view.UpdateIssueRecord(t.Context(), workspace, issue.ID, &issue.Version, IssueMutationScope{Payload: domain.IssueUpdateInput{ProjectID: &issue.Project.ID}}, func(_ *domain.Bootstrap, current *domain.Issue) error {
		current.Title = "Must roll back"
		return nil
	})
	stored, readErr := f.IssueRecord(t.Context(), workspace, issue.ID)
	if !errors.Is(err, ErrBoundedMetadataCoverage) || readErr != nil || stored.Title != issue.Title ||
		!reflect.DeepEqual(prior, scaleIssuePhysical(t, f.SQLiteStore, workspace, "projects")) || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("canonical identity mismatch was silently accepted or mutated", err, readErr)
	}
}

func TestIssueProgressChecksEveryProject(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{
		{ID: "p21-project", Name: "Selected"}, {ID: "destination", Name: "Destination"}, {ID: "other", Name: "Other"},
	}, nil)
	ws := f.data.Workspace.URLKey
	view := scaleIssuePersistenceView(t, f, true, false)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "project.deleted", "destination", nil, func(data *domain.Bootstrap) error {
		data.Projects = slices.DeleteFunc(data.Projects, func(p domain.Project) bool { return p.ID == "destination" || p.ID == "other" })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Exercise progress independently of the request's earlier reference locks.
	tx, err := view.db.BeginTx(t.Context(), view.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	queued, err := view.deferIssueProgress(t.Context(), tx, ws, []string{issue.Project.ID, "destination", "other", "unknown"}, nil,
		[]domain.Issue{{ID: issue.ID, Project: &domain.ProjectSummary{ID: "other"}}})
	if queued || len(tx.progressJobs) != 0 {
		t.Fatal("queued progress for a partial project set")
	}
	_ = tx.Rollback()
	if !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("expected concurrent project change, got %v", err)
	}
	keys, ok := conflictedMetadataKeys(err)
	want := []metadataRecordKey{{"projects", "destination"}, {"projects", "other"}}
	if !ok || !slices.Equal(keys, want) {
		t.Fatalf("refresh keys=%v, want %v", keys, want)
	}
	var project string
	if err := f.db.QueryRowContext(t.Context(), "SELECT project_id FROM issue_records WHERE workspace_key=? AND id=?", ws, issue.ID).Scan(&project); err != nil || project != issue.Project.ID {
		t.Fatalf("stored project=%q err=%v", project, err)
	}
}

func TestIssueReferenceKeyRefresh(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{
		{ID: "p21-project", Name: "Selected"}, {ID: "destination", Name: "Destination"},
	}, nil)
	ws := f.data.Workspace.URLKey
	ctx := WithColdWork(t.Context(), "workspace fixture")
	if err := f.MutateWorkspace(ctx, ws, "cycles.seeded", "", nil, func(data *domain.Bootstrap) error {
		data.Cycles = append(data.Cycles, domain.Cycle{ID: "destination", TeamID: issue.Team.ID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	bounded := scaleIssuePersistenceView(t, f, true, false)
	data, ok := f.BootstrapForContext(ctx, ws)
	if !ok {
		t.Fatal("missing workspace")
	}
	legacy := f.coldReceiver()
	legacy.setWorkspaceLocked(ws, collectionMetadata(data))
	if err := f.MutateWorkspace(ctx, ws, "references.removed", "", nil, func(data *domain.Bootstrap) error {
		data.Cycles = slices.DeleteFunc(data.Cycles, func(c domain.Cycle) bool { return c.ID == "destination" })
		data.Projects = slices.DeleteFunc(data.Projects, func(p domain.Project) bool { return p.ID == "destination" })
		data.States = slices.DeleteFunc(data.States, func(s domain.WorkflowState) bool { return s.ID == "p21-completed" })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, view := range []*SQLiteStore{bounded, legacy} {
		t.Run(fmt.Sprint("bounded=", view.BoundedMetadataEnabled()), func(t *testing.T) {
			input := domain.IssueUpdateInput{CycleID: new("destination"), ProjectID: new("destination"), StateID: new("p21-completed")}
			var locks []string
			ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records") && strings.Contains(q, "record_key IN (?) ORDER BY") && len(args) == 3 {
					locks = append(locks, fmt.Sprint(args[1])+q[strings.LastIndex(q, " "):])
				}
			})
			calls := 0
			_, err := view.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, IssueMutationScope{Payload: input}, func(data *domain.Bootstrap, _ *domain.Issue) error {
				calls++
				if view.dialect != "sqlite" && (slices.ContainsFunc(data.Cycles, func(c domain.Cycle) bool { return c.ID == *input.CycleID }) ||
					slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return p.ID == *input.ProjectID }) ||
					slices.ContainsFunc(data.States, func(s domain.WorkflowState) bool { return s.ID == *input.StateID })) {
					t.Fatal("callback received a removed target")
				}
				return ErrInvalidValue
			})
			project := "projects SHARE"
			if !view.BoundedMetadataEnabled() || !view.RecordJournalReady() {
				project = "projects UPDATE"
			}
			want := []string{"cycles SHARE", project, "states SHARE", "cycles SHARE", project, "states SHARE"}
			if view.dialect == "sqlite" {
				want = nil
			}
			if calls != 1 || !errors.Is(err, ErrInvalidValue) || !slices.Equal(locks, want) {
				t.Fatalf("calls=%d err=%v locks=%v, want %v", calls, err, locks, want)
			}
			// The missing project must not hide the original creation receipt.
			var receipt string
			projectLinkWrite(t, func(ctx context.Context) error {
				ctx = WithIssueCreationKey(WithIssueRecordMutations(ContextWithActor(ctx, f.data.Viewer)), issue.ID)
				create := domain.IssueCreateInput{Title: issue.Title, TeamID: issue.Team.ID, ProjectID: input.ProjectID}
				return view.createIssueRecords(ctx, ws, create, func(data *domain.Bootstrap) (string, error) {
					receipt = ""
					for _, saved := range data.Issues {
						if saved.ID == issue.ID {
							receipt = saved.ID
							return receipt, ErrNoMutation
						}
					}
					return "", errors.New("missing creation receipt")
				})
			})
			if receipt != issue.ID {
				t.Fatal("did not replay the original creation")
			}
		})
	}
}

func TestIssueExistingProjectProgressRead(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	view := scaleIssuePersistenceView(t, f, true, false)
	reads := 0
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "SELECT record_key,") && strings.Contains(q, "field='projects'") {
			reads++
			if strings.Contains(q, " FOR SHARE") || strings.Contains(q, " FOR UPDATE") {
				t.Error("existing membership took a project row lock")
			}
		}
	})
	scaleIssuePersistenceUpdate(t, view, f.data.Workspace.URLKey, issue, false, ctx)
	if reads != 1 {
		t.Fatalf("progress reads=%d, want 1", reads)
	}
}

func TestIssueCallbackCycleEdit(t *testing.T) {
	for _, shape := range []string{"edit", "batch"} {
		t.Run(shape, func(t *testing.T) {
			f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
			ws := f.data.Workspace.URLKey
			cycle := domain.Cycle{ID: "current-cycle", TeamID: issue.Team.ID, Status: "current"}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "cycles.seeded", "", nil, func(data *domain.Bootstrap) error {
				data.Cycles = append(data.Cycles, cycle)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := scaleIssuePersistenceView(t, f, true, false)
			input := domain.IssueUpdateInput{StateID: new("p21-completed")}
			assign := func(data *domain.Bootstrap, target *domain.Issue) error {
				target.State = domain.WorkflowState{ID: *input.StateID, TeamID: issue.Team.ID, Type: "completed", Name: "Completed"}
				target.CycleID = &cycle.ID
				return nil
			}
			write := func() error {
				if shape == "batch" {
					return runIssueBatchTarget(t, view, ws, issue.ID, input, func(data *domain.Bootstrap) error {
						return assign(data, &data.Issues[0])
					})
				}
				_, err := view.UpdateIssueRecord(t.Context(), ws, issue.ID, &issue.Version, IssueMutationScope{Payload: input}, assign)
				return err
			}
			if f.dialect != "sqlite" {
				writer := beginFenceTx(t, f.SQLiteStore)
				var id string
				if err := writer.QueryRowContext(t.Context(), "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='cycles' AND record_key=? FOR UPDATE", ws, cycle.ID).Scan(&id); err != nil {
					t.Fatal(err)
				}
				err := write()
				if releaseErr := writer.Rollback(); releaseErr != nil {
					t.Fatal(releaseErr)
				}
				if !errors.Is(err, ErrConcurrentWrite) || databaseLockWait(err) {
					t.Fatalf("held cycle: %v", err)
				}
			}
			if err := write(); err != nil {
				t.Fatal(err)
			}
			var stored string
			if err := f.db.QueryRowContext(t.Context(), "SELECT cycle_id FROM issue_records WHERE workspace_key=? AND id=?", ws, issue.ID).Scan(&stored); err != nil || stored != cycle.ID {
				t.Fatalf("stored cycle=%q err=%v", stored, err)
			}
			ctx := WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "field='cycles' AND record_key=?") {
					t.Error("unchanged cycle checked again")
				}
			})
			_, err := view.UpdateIssueRecord(ctx, ws, issue.ID, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: new("Renamed")}}, func(_ *domain.Bootstrap, target *domain.Issue) error { target.Title = "Renamed"; return nil })
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Remove the listed row inside the test transaction so every dialect sees
// the same missing preimage at the second read, including SQLite.
func TestDeleteRechecksListedRows(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	t.Run("metadata delete", func(t *testing.T) {
		tx := beginFenceTx(t, f.SQLiteStore)
		key := metadataRecordKey{"projects", issue.Project.ID}
		if err := deleteMetadataRecordRow(t.Context(), tx, workspace, key); err != nil {
			t.Fatal(err)
		}
		if err := deleteMetadataRecordRow(t.Context(), tx, workspace, key); !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("second delete should retry, got %v", err)
		}
	})
	t.Run("project edit", func(t *testing.T) {
		tx := beginFenceTx(t, f.SQLiteStore)
		if err := deleteMetadataRecordRow(t.Context(), tx, workspace, metadataRecordKey{"projects", issue.Project.ID}); err != nil {
			t.Fatal(err)
		}
		if err := lockResidentRecordWrites(t.Context(), tx, workspace, &MetadataRecordScope{Write: []RecordKey{{"projects", issue.Project.ID}}}); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("a deleted project should be reported missing, got %v", err)
		}
	})
	t.Run("issue", func(t *testing.T) {
		base := newRecordBase()
		if _, err := f.readIssueRecordsWithBase(t.Context(), workspace, base); err != nil {
			t.Fatal(err)
		}
		tx := beginFenceTx(t, f.SQLiteStore)
		removed := false
		ctx := WithSQLStatementObserver(t.Context(), func(q string) {
			if !removed && strings.HasPrefix(q, "SELECT data FROM issue_records WHERE") {
				removed = true
				if _, err := tx.ExecContext(t.Context(), "DELETE FROM issue_records WHERE workspace_key=? AND id=?", workspace, issue.ID); err != nil {
					t.Fatal(err)
				}
			}
		})

		err := f.replaceIssueRecords(ctx, tx, workspace, nil, f.data, base)
		if !removed || !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("removed=%v, want retry, got %v", removed, err)
		}
	})
	t.Run("metadata", func(t *testing.T) {
		tx := beginFenceTx(t, f.SQLiteStore)
		removed := false
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if !removed && strings.HasPrefix(q, "SELECT data FROM workspace_metadata_records WHERE") && args[2] == issue.Project.ID {
				removed = true
				if _, err := tx.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", args...); err != nil {
					t.Fatal(err)
				}
			}
		})
		err := syncMetadataRecords(ctx, tx, workspace, newIssueReferences(f.data), map[string]string{"projects": "array"}, nil, []string{"projects"}, map[metadataRecordKey]metadataRecord{})
		if !removed || !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("removed=%v, want retry, got %v", removed, err)
		}
	})
}

func TestIssueReferenceMetadataPages(t *testing.T) {
	projects := make([]domain.Project, 51)
	ids := make([]string, len(projects))
	names := IssueMilestoneNames{}
	for i := range projects {
		id := fmt.Sprintf("ref-%02d", i)
		ids[i] = id
		projects[i] = domain.Project{ID: id, Name: id, Description: strings.Repeat("界", 2048), Milestones: []domain.ProjectMilestone{{ID: "next", Name: "next " + id}}}
		names[[2]string{id, "next"}] = ""
	}
	projects[50].Description = strings.Repeat("界", MetadataRecordPageMaxBytes/3+1)
	f, _ := scaleIssuePersistenceFixture(t, projects, nil)
	ws := f.data.Workspace.URLKey
	pages := 0
	ctx := WithSQLStatementArgsObserverForTesting(names.Context(t.Context()), func(q string, args []any) {
		if strings.Contains(q, "FROM workspace_metadata_records") && strings.Contains(q, "record_key IN (") {
			pages++
			if len(args)-1 > MetadataRecordBatchMaxKeys {
				t.Errorf("page bound %d keys", len(args)-1)
			}
		}
	})
	refs, err := f.readIssueReferences(ctx, ws, ids)
	if err != nil {
		t.Fatal(err)
	}
	if pages < 3 {
		t.Fatalf("expected a split for 50 projects exceeding one page, got %d reads", pages)
	}
	for _, id := range ids {
		if refs.projects[id].Name != id || names[[2]string{id, "next"}] != "next "+id {
			t.Fatalf("missing projection for %s", id)
		}
	}
	other, err := f.readIssueReferences(WithDeliveryWorkspace(t.Context(), "different"), ws, ids[50:])
	if err != nil || len(other.projects) != 0 {
		t.Fatal("workspace mismatch", err)
	}
	t.Run("caller snapshot", func(t *testing.T) {
		tx, err := f.db.BeginTx(t.Context(), metadataReadOptions(f.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		ctx := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: f.db, workspace: ws, reader: tx})
		var starts atomic.Int64
		ctx = WithSQLTransactionCountForTesting(ctx, &starts)
		id := ids[50]
		key := [2]string{id, "next"}
		names := IssueMilestoneNames{key: ""}
		refs, err := f.readIssueReferences(names.Context(ctx), ws, []string{id})
		if err != nil || refs.projects[id].Name != id || names[key] != "next "+id || starts.Load() != 0 {
			t.Fatalf("wide reference in caller snapshot: project=%q milestone=%q starts=%d err=%v", refs.projects[id].Name, names[key], starts.Load(), err)
		}
		var one int
		if err := tx.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
			t.Fatalf("caller snapshot after projection: %v", err)
		}
	})
}

func TestIssueReferenceStatementCounts(t *testing.T) {
	repo := openCachedStore(t)
	ws := repo.Bootstrap().Workspace.URLKey
	largeReads, largeRetries, mixedReads, mixedRetries := 1, 0, 1, 0
	if repo.dialect == "postgres" {
		largeReads, largeRetries, mixedReads, mixedRetries = 8, 43, 4, 3
	}
	for _, tc := range []struct {
		name                                   string
		size, large, largeSize, reads, retries int
	}{
		{"ordinary", 2 << 10, 0, 0, 1, 0},
		{"full page", 4 << 10, 1, 52 << 10, 1, 0},
		{"large", 32 << 10, 0, 0, largeReads, largeRetries},
		{"large display", 32 << 10, 0, 0, 8, 43},
		{"mixed", 2 << 10, 3, 200 << 10, mixedReads, mixedRetries},
		{"mixed display", 2 << 10, 3, 200 << 10, 4, 3},
		{"over page", 2 << 10, 3, 300 << 10, 4, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := IssueRecordQuery{Workspace: ws, Limit: 50, Summary: true}
			items := make([]domain.Issue, q.Limit)
			for i := range items {
				id := fmt.Sprintf("page-ref-%02d", i)
				size := tc.size
				if i%17 == 0 && i/17 < tc.large {
					size = tc.largeSize
				}
				project := domain.Project{ID: id, Name: id}
				raw, err := json.Marshal(project)
				if err != nil {
					t.Fatal(err)
				}
				padding := strings.Repeat("x", size-len(raw))
				if strings.HasSuffix(tc.name, " display") {
					project.Color = padding
				} else {
					project.Description = padding
				}
				if got := len(catalogScalePut(t, repo, ws, "projects", id, i, project)); got != size {
					t.Fatalf("project %s has %d bytes, want %d", id, got, size)
				}
				items[i] = domain.Issue{ID: id, Project: &domain.ProjectSummary{ID: id}}
			}
			_, key, _ := repo.cacheGetIssueQuery(t.Context(), q)
			repo.cacheSetIssueQuery(t.Context(), key, IssueRecordPage{Items: items})
			reads := 0
			visits := map[string]int{}
			ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if strings.Contains(q, "workspace_metadata_records") {
					reads++
					for _, arg := range args {
						switch value := arg.(type) {
						case string:
							visits[value]++
						case []byte:
							visits[string(value)]++
						}
					}
				}
			})
			page, err := repo.QueryIssueRecords(ctx, q)
			if err != nil || len(page.Items) != len(items) || reads != tc.reads {
				t.Fatalf("items=%d err=%v, %d reference statements, want %d", len(page.Items), err, reads, tc.reads)
			}
			retried := 0
			for i, issue := range page.Items {
				id := items[i].ID
				if issue.Project == nil || issue.Project.Name != id || visits[id] < 1 || visits[id] > 2 {
					t.Fatalf("%s project=%+v visits=%d", id, issue.Project, visits[id])
				}
				if visits[id] == 2 {
					retried++
					if tc.large > 0 && i%17 != 0 {
						t.Fatalf("read accepted project %s twice", id)
					}
				}
			}
			if retried != tc.retries {
				t.Fatalf("retried %d keys, want %d", retried, tc.retries)
			}
		})
	}
	t.Run("shared key", func(t *testing.T) {
		const id = "shared-reference"
		catalogScalePut(t, repo, ws, "teams", id, 0, domain.Team{ID: id, Name: "Team"})
		catalogScalePut(t, repo, ws, "projects", id, 0, domain.Project{ID: id, Name: "Project", Color: strings.Repeat("x", 180<<10)})
		catalogScalePut(t, repo, ws, "projects", "other", 1, domain.Project{ID: "other", Name: "Other", Color: strings.Repeat("x", 100<<10)})
		var reads [][]any
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if strings.Contains(q, "workspace_metadata_records") {
				reads = append(reads, slices.Clone(args))
			}
		})
		refs, err := repo.readIssueReferences(ctx, ws, []string{id, "other", id})
		if err != nil || refs.teams[id].Name != "Team" || refs.projects[id].Name != "Project" || refs.projects["other"].Name != "Other" {
			t.Fatalf("references missing for shared key, err=%v", err)
		}
		if len(reads) != 2 || !reflect.DeepEqual(reads[1], []any{ws, "projects", id}) {
			t.Fatalf("expected one retry for just the larger project, got %v", reads)
		}
	})
}
