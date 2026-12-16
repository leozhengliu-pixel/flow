package main

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// tables are the issue side tables a workflow run may change
// besides the issue, content and metadata rows workflow close already compares.
var workflowPointTables = []string{
	"issue_records", "issue_label_records", "issue_subscriber_records", "issue_actor_records",
	"issue_permission_records", "issue_identifier_aliases", "issue_attribute_records",
	"issue_attachment_records", "issue_search_documents", "issue_scope_counts",
	"issue_number_sequences", "issue_collection_counts", "issue_records_migrations",
}

// workflowPointRows dumps every row of those tables for the workspace, in a
// stable order, with the writer's own clock values (inside [started,
// finished], also inside JSON columns) replaced by a marker.
func workflowPointRows(t *testing.T, database *scaleDatabase, started, finished time.Time) map[string][]string {
	t.Helper()
	low, high := started, finished
	var normalize func(any) any
	normalize = func(value any) any {
		switch item := value.(type) {
		case string:
			if clock, err := time.Parse(time.RFC3339Nano, item); err == nil && !clock.Before(low) && !clock.After(high) {
				return "<now>"
			}
			if trimmed := strings.TrimSpace(item); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
				var decoded any
				if json.Unmarshal([]byte(trimmed), &decoded) == nil {
					return normalize(decoded)
				}
			}
		case map[string]any:
			for key, child := range item {
				item[key] = normalize(child)
			}
		case []any:
			for index, child := range item {
				item[index] = normalize(child)
			}
		}
		return value
	}
	result := map[string][]string{}
	for _, table := range workflowPointTables {
		rows := database.query(t, `SELECT * FROM `+table+` WHERE workspace_key=?`, database.key)
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var dumped []string
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for index := range values {
				pointers[index] = &values[index]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			row := map[string]any{}
			for index, column := range columns {
				value := values[index]
				if raw, ok := value.([]byte); ok {
					value = string(raw)
				}
				// Storage CAS revisions and the first-migration time (an
				// earlier mode's write may have set it) are not part of the
				// contract; the row's presence is.
				if column == "record_version" || column == "migrated_at" {
					continue
				}
				row[column] = normalize(value)
			}
			raw, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			dumped = append(dumped, string(raw))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		sort.Strings(dumped)
		result[table] = dumped
	}
	return result
}

// workflowPointInstalled reads the bounded source's installed workflow and
// user fields, then reloads it from SQL and requires the same. Labels are
// compared through their SQL rows (workflow close metadata): a bounded SQL load derives
// IssueCount without the issue records, so it never equals a warm image.
func workflowPointInstalled(t *testing.T, env *workflowCloseEnv, source *store.SQLiteStore) {
	t.Helper()
	fields := []string{"workflowDefinitions", "workflowRuns", "users", "viewer"}
	installed := scaleWriterInstalled(t, env.workspace, source, fields)
	metadataReloadSourceReloadSource(t, env.database, source)
	reloaded := scaleWriterInstalled(t, env.workspace, source, fields)
	nul := strings.NewReplacer(`\u0000`, "")
	if a, b := nul.Replace(string(installed)), nul.Replace(string(reloaded)); a != b {
		t.Fatalf("installed image differs from the SQL reload: %s", policyFirstDifference(a, b))
	}
}

// TestWorkflowPointWriterBounded: the bounded workflow-run
// writer's SQL work does not grow with the workspace's issues and content,
// and it never falls back to the full-image writer for ordinary runs.
func TestWorkflowPointWriterBounded(t *testing.T) {
	cases := []workflowCloseCase{
		{name: "schedule-notify", trigger: "schedule", dueOnly: true, defTrigger: "schedule", schedule: "* * * * *",
			actions: workflowCloseActions(workflowCloseAction("notify")), want: "succeeded"},
		{name: "retry-issue-multi-action", trigger: "retry", dueOnly: true, defTrigger: "issueCreated", issue: true,
			actions: func(env *workflowCloseEnv) []domain.WorkflowAction {
				actions := allActions(env)
				return actions
			}, seed: func(env *workflowCloseEnv, data *domain.Bootstrap) {
				data.WorkflowRuns = []domain.WorkflowRun{env.priorRun("due", env.workflowID, "failed", 1, &env.past)}
			}, want: "succeeded"},
	}
	// extra seeds n unrelated issues, each with a comment and a notification.
	extra := func(env *workflowCloseEnv, n int) func(*domain.Bootstrap) {
		return func(data *domain.Bootstrap) {
			number := 0
			for _, issue := range data.Issues {
				number = max(number, issue.Number)
			}
			template := data.Issues[0]
			for index := range n {
				number++
				issue := template
				issue.ID, issue.Number = fmt.Sprintf("%sbulk-%04d", env.prefix, index), number
				issue.Identifier = fmt.Sprintf("%sBULK-%d", env.prefix, index)
				issue.Title = fmt.Sprintf("Bulk %d", index)
				issue.Description = strings.Repeat("bulk ", 200)
				data.Issues = append(data.Issues, issue)
				data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{ID: issue.ID + "-comment",
					Body: "bulk comment", User: env.viewer, Reactions: map[string][]string{}, CreatedAt: env.fixtureClock})
				data.Notifications = append(data.Notifications, domain.Notification{ID: issue.ID + "-notification", RecipientID: env.viewer.ID,
					Type: "comment", IssueID: issue.ID, Actor: env.viewer, CreatedAt: env.fixtureClock, UpdatedAt: env.fixtureClock})
			}
		}
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			statements := map[int]int{}
			for _, size := range []int{0, 400} {
				// The first workflow run initializes its collection's catalog.
				// Start each measurement with the same catalog state.
				env := workflowCloseSetup(t)
				test := test
				seed := test.seed
				test.seed = func(env *workflowCloseEnv, data *domain.Bootstrap) {
					extra(env, size)(data)
					if seed != nil {
						seed(env, data)
					}
				}
				env.reset(t, test, nil)
				source := env.repo
				resourceType, resourceID := "", ""
				if test.issue {
					resourceType, resourceID = "issue", env.issue.ID
				}
				service := &server{store: source}
				fallbacks := store.WorkflowRunFullImageAttemptsForTesting()
				result := env.outcome(t, source, workflowCloseCall{aggregates: []string{env.workflowID}, schedules: []string{test.schedule},
					run: func(ctx context.Context) (domain.WorkflowRun, error) {
						return service.runWorkflow(ctx, env.workspace, env.workflowID, test.trigger, resourceType, resourceID, test.dueOnly)
					}})
				if result.err != nil || result.run.Status != "succeeded" || result.events != 1 {
					t.Fatal("bounded workflow run failed", size, result.err, result.run.Status, result.run.Error, result.events)
				}
				if len(result.newRuns) != 1 || !reflect.DeepEqual(result.newRuns[0], result.run) {
					t.Fatalf("workflow run was not stored in history for %d unrelated issues", size)
				}
				if store.WorkflowRunFullImageAttemptsForTesting() != fallbacks {
					t.Fatal("ordinary workflow run fell back to the full-image writer", size)
				}
				workflowPointInstalled(t, env, source)
				if !test.issue {
					// It changes no issue, so it reads none: one SQL
					// statement can still scan every issue under the lock.
					if scans := workflowPointIssueScans(result.queries); len(scans) != 0 {
						t.Fatalf("resource-free run scanned the workspace's issues (%d extra issues): %q", size, scans)
					}
				}
				statements[size] = result.statements
				t.Logf("workflow point case=%s extra issues=%d SQL=%d", test.name, size, result.statements)
			}
			if statements[400] != statements[0] {
				t.Fatalf("workflow point writer SQL grew with the workspace: %v", statements)
			}
		})
	}
}

// workflowPointIssueScans returns the statements that read issue rows other
// than by ID: aggregates and joins over the workspace's issues.
func workflowPointIssueScans(queries []string) []string {
	var scans []string
	for _, query := range queries {
		query = strings.ToLower(strings.Join(strings.Fields(query), " "))
		if !strings.HasPrefix(query, "select") && !strings.HasPrefix(query, "with") {
			continue
		}
		for _, table := range []string{"issue_records", "issue_label_records"} {
			if strings.Contains(query, "from "+table) && !strings.Contains(query, "id=?") {
				scans = append(scans, query)
				break
			}
		}
	}
	return scans
}

// workflowPointEqual reports the first differing table between two dumps.
func workflowPointEqual(want, got map[string][]string) string {
	if reflect.DeepEqual(want, got) {
		return ""
	}
	for _, table := range workflowPointTables {
		if !reflect.DeepEqual(want[table], got[table]) {
			a, _ := json.Marshal(want[table])
			b, _ := json.Marshal(got[table])
			return fmt.Sprintf("%s\nwarm:     %.3000s\nreloaded: %.3000s", table,
				workflowCloseFirstDifference(a, b), workflowCloseFirstDifference(b, a))
		}
	}
	return "table set differs"
}
