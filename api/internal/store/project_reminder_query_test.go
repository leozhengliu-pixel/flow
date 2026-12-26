package store

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectReminderFlagsBatch(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	now := time.Now().UTC()
	for index, row := range []struct {
		resource  string
		project   string
		kind      string
		status    string
		deletedAt *time.Time
	}{
		{"one", "one", "projectUpdateReminder", "unread", nil},
		{"", "one", "projectUpdateDueReminder", "read", nil},
		{"two", "two", "projectUpdateDueReminder", "read", nil},
		{"two", "two", "projectUpdateReminder", "read", &now},
		{"two", "one", "projectUpdateReminder", "read", nil},
		{"three", "three", "projectUpdateReminder", "archived", nil},
		{"other", "other", "projectUpdateReminder", "unread", nil},
	} {
		key := ""
		if row.project == "one" {
			key = "reminder:100"
		}
		if row.resource == "" {
			key = "reminder:200"
		}
		raw, err := json.Marshal(domain.Notification{ProjectID: row.project, Type: row.kind, GroupKey: key, DeletedAt: row.deletedAt})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data,status) VALUES(?,'notification',?,?,?,?,?)`,
			workspace, row.resource, string(rune('a'+index)), now.Format(time.RFC3339Nano), raw, row.status); err != nil {
			t.Fatal(err)
		}
	}
	queries := 0
	ctx := WithSQLStatementObserver(t.Context(), func(string) { queries++ })
	flags, err := f.ProjectReminderFlags(ctx, &f.data, []string{"one", "two", "three"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]ProjectUpdateReminderFlags{
		"one": {Missing: true, Due: true, DueUnix: "100", Covered: map[[3]string]bool{
			{"", "projectUpdateReminder", "100"}: true, {"", "projectUpdateDueReminder", "200"}: true, {"", "projectUpdateDueReminder", "*"}: true,
		}},
		"two": {Due: true, DueUnix: "unknown", Covered: map[[3]string]bool{
			{"", "projectUpdateDueReminder", ""}: true, {"", "", ""}: true,
		}},
		"three": {Covered: map[[3]string]bool{}},
	}
	if queries != 1 || !reflect.DeepEqual(flags, want) {
		t.Fatalf("expected both indexed and legacy reminders in one statement; statements=%d, flags=%+v", queries, flags)
	}
}

func TestProjectReminderFlagsRecipients(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, now := f.data.Workspace.URLKey, time.Now().UTC()
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.reminder_seed", "", nil, func(data *domain.Bootstrap) error {
		for i := range 200 {
			id := fmt.Sprintf("member-%d", i)
			n := domain.Notification{ID: id, RecipientID: id, ProjectID: "weekly", SourceID: "weekly", Type: "projectUpdateReminder",
				GroupKey: id + ":project:weekly:update-missing:100", CreatedAt: now, UpdatedAt: now}
			if i == 0 {
				n.ArchivedAt = &now
			}
			data.Notifications = append(data.Notifications, n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	queries := 0
	ctx := WithSQLStatementObserver(t.Context(), func(string) { queries++ })
	flags, err := f.ProjectReminderFlags(ctx, &f.data, []string{"weekly"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	covered := flags["weekly"].Covered
	if queries != 1 || len(covered) != 199 {
		t.Fatalf("got %d statements and %d active recipients, want 1 and 199", queries, len(covered))
	}
	wanted := map[[3]string]string{
		{"weekly", "member-0", "100"}: "projectUpdateReminder",
		{"weekly", "member-0", "200"}: "projectUpdateReminder",
	}
	dismissed, err := f.ProjectReminderFlags(ctx, &f.data, []string{"weekly"}, wanted, nil)
	if err != nil {
		t.Fatal(err)
	}
	if queries != 2 || len(wanted) != 1 || wanted[[3]string{"weekly", "member-0", "200"}] != "projectUpdateReminder" {
		t.Fatalf("expected only the new date to remain after two statements, got %v, queries=%d", wanted, queries)
	}
	// The archive accounted for the single absent recipient at this date.
	if len(dismissed["weekly"].Covered) != 1 || !dismissed["weekly"].Covered[[3]string{"member-0", "", "100"}] {
		t.Fatal("expected only the missing member’s dismissal")
	}
	for i := range 200 {
		id := fmt.Sprintf("member-%d", i)
		if covered[[3]string{id, "projectUpdateReminder", "100"}] != (i != 0) || covered[[3]string{id, "projectUpdateReminder", "200"}] {
			t.Errorf("wrong reminder dates for %s", id)
		}
	}
}
