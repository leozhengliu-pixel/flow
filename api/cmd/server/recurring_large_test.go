package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestRecurringFourMiBDescriptionRequiredSuccess(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 29, 15, 0, 0, 0, time.UTC)
	body := strings.Repeat("x", 4<<20)
	test := recurringOccurrenceCase{
		name: "required-four-MiB-description", want: 4,
		edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, _ time.Time) {
			for index := range data.Issues {
				if data.Issues[index].ID == f.recurringOccurrenceId("source") {
					data.Issues[index].Description = body
					return
				}
			}
			t.Fatal("owned recurring source missing")
		},
	}
	for _, reload := range []bool{false, true} {
		t.Run(fmt.Sprintf("sql-reloaded=%t", reload), func(t *testing.T) {
			recurringOccurrenceSeed(t, f, test, now, false)
			source := f.repository
			if reload {
				source = reopenRecurringFixture(t, f)
			}
			before := discussionWriteSql(t, f.notificationsFixture)
			sequence := f.recurringOccurrenceRows(t, `SELECT last_number FROM issue_number_sequences WHERE workspace_key=?`, f.data.Workspace.URLKey)
			metadata := automationCycleScheduleMetadata(t, f)
			journal := recurringOccurrenceJournal(t, source, f.data.Workspace.ID, "")
			got := recurringOccurrenceRun(t, f, source, recurringOccurrenceCall(f, test, now))
			checkRecurringOccurrence(t, f, source, test, now, before, sequence, metadata, journal, got)
			created := got.Created.(*domain.Issue)
			if created.Description != body {
				t.Fatal("returned occurrence lost the four MiB description")
			}
			checked := 0
			for _, value := range got.Rows.Issues {
				row := value.([]any)
				if row[0] != created.ID && row[0] != f.recurringOccurrenceId("source") {
					continue
				}
				var issue domain.Issue
				if err := json.Unmarshal(row[3].(json.RawMessage), &issue); err != nil || issue.Description != body {
					t.Fatalf("persisted description lost for %s: %v", row[0], err)
				}
				checked++
			}
			if checked != 2 {
				t.Fatal("missing source or occurrence row")
			}
		})
	}
}
