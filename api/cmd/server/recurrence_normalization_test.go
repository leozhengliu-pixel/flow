package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func recurrenceNormalizationRows(t *testing.T, reader *scaleDatabase, workspace string) discussionWriteRows {
	t.Helper()
	result := discussionWriteRows{}
	rows := reader.query(t, `SELECT id,version,collection_order,data FROM issue_records WHERE workspace_key=? ORDER BY collection_order,id`, workspace)
	defer rows.Close()
	for rows.Next() {
		var id string
		var version, order int64
		var raw []byte
		if err := rows.Scan(&id, &version, &order, &raw); err != nil {
			t.Fatal(err)
		}
		result.Issues = append(result.Issues, []any{id, version, order, json.RawMessage(raw)})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestRecurringNormalizationTickerOutcomes(t *testing.T) {
	for _, zone := range []string{"America/New_York", "Asia/Tokyo"} {
		if _, err := time.LoadLocation(zone); err != nil {
			t.Skip("recurrence fixture requires tzdata", zone)
		}
	}
	f := newRecurringFixture(t)
	repo, workspace := f.repository, f.key
	reader := &scaleDatabase{config: store.DatabaseConfig{Driver: "sqlite", Path: f.path}}
	t.Cleanup(func() {
		if reader.reader != nil {
			_ = reader.reader.Close()
		}
	})
	baseline, ok := repo.BootstrapFor(workspace)
	if !ok || len(baseline.Issues) < 2 {
		t.Fatal("recurring fixture requires two issues")
	}
	saved, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	prefix := idgen.New("sw156-")
	// Keep the captured tick outside generated event-clock normalization.
	tick := time.Date(2026, 10, 1, 10, 11, 12, 345678000, time.UTC)
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	instant := func(value string) *time.Time {
		t.Helper()
		if value == "" {
			return nil
		}
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			t.Fatal(err)
		}
		return &parsed
	}
	type schedule struct {
		due, next, zone, wantDue, wantNext string
		clear, changed                     bool
	}
	tests := []struct {
		name                        string
		schedules                   []schedule
		changeZone, missing, cancel bool
		missingTeamSettings         bool
	}{
		{name: "legacy-without-due", schedules: []schedule{{next: "2026-10-05T00:00:00Z", zone: "UTC", wantDue: "2026-10-05", wantNext: "2026-10-06T00:01:00Z", changed: true}}},
		{name: "legacy-existing-due", schedules: []schedule{{due: "2026-09-28", next: "2026-10-05T00:00:00Z", zone: "UTC", wantDue: "2026-09-28", wantNext: "2026-09-29T00:01:00Z", changed: true}}},
		{name: "spring-dst", schedules: []schedule{{due: "2026-03-08", next: "2026-03-08T05:00:00Z", zone: "America/New_York", wantDue: "2026-03-08", wantNext: "2026-03-09T04:01:00Z", changed: true}}},
		{name: "fall-dst", schedules: []schedule{{due: "2026-11-01", next: "2026-11-01T04:00:00Z", zone: "America/New_York", wantDue: "2026-11-01", wantNext: "2026-11-02T05:01:00Z", changed: true}}},
		{name: "timezone-change-after-noop", changeZone: true, schedules: []schedule{{due: "2026-03-08", next: "2026-03-09T00:01:00Z", zone: "UTC", wantDue: "2026-03-08", wantNext: "2026-03-09T04:01:00Z", changed: true}}},
		{name: "multiple-teams", schedules: []schedule{
			{due: "2026-03-08", next: "2026-03-08T00:00:00Z", zone: "America/New_York", wantDue: "2026-03-08", wantNext: "2026-03-09T04:01:00Z", changed: true},
			{due: "2026-03-08", next: "2026-03-08T00:00:00Z", zone: "Asia/Tokyo", wantDue: "2026-03-08", wantNext: "2026-03-08T15:01:00Z", changed: true},
		}},
		{name: "already-current-noop", schedules: []schedule{{due: "2026-03-08", next: "2026-03-09T04:01:00Z", zone: "America/New_York", wantDue: "2026-03-08", wantNext: "2026-03-09T04:01:00Z"}}},
		{name: "cleared-recurrence-indexed-next", schedules: []schedule{{due: "2026-10-05", next: "2026-10-05T00:00:00Z", zone: "UTC", wantDue: "2026-10-05", clear: true, changed: true}}},
		{name: "missing-team-settings-utc", missingTeamSettings: true, schedules: []schedule{{due: "2026-10-05", next: "2026-10-05T00:00:00Z", zone: "UTC", wantDue: "2026-10-05", wantNext: "2026-10-06T00:01:00Z", changed: true}}},
		{name: "missing-workspace", missing: true, schedules: []schedule{{next: "2026-10-05T00:00:00Z", zone: "UTC", changed: true}}},
		{name: "canceled", cancel: true, schedules: []schedule{{next: "2026-10-05T00:00:00Z", zone: "UTC", changed: true}}},
	}
	mutate := func(t *testing.T, change func(*domain.Bootstrap)) {
		t.Helper()
		err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw156_fixture", "", nil, func(data *domain.Bootstrap) error {
			change(data)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range tests {
		for _, reload := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reload=%t", test.name, reload), func(t *testing.T) {
				mutate(t, func(data *domain.Bootstrap) {
					var restored domain.Bootstrap
					if err := json.Unmarshal(saved, &restored); err != nil {
						t.Fatal(err)
					}
					*data = restored
					for index := range data.Issues {
						data.Issues[index].Recurrence, data.Issues[index].NextOccurrenceAt = "", nil
					}
					for index, input := range test.schedules {
						target := &data.Issues[index]
						if index > 0 {
							team := target.Team
							team.ID, team.Key, team.Name = prefix+"second-team", prefix+"second-team", "Second recurrence team"
							data.Teams = append(data.Teams, team)
							target.Team = team
						}
						target.Version, target.UpdatedAt = 40, stamp
						target.DueDate = nil
						if input.due != "" {
							value := input.due
							target.DueDate = &value
						}
						target.Recurrence, target.NextOccurrenceAt = "daily", instant(input.next)
						if input.clear {
							target.Recurrence = ""
						}
						target.ArchivedAt = nil
						settings := teamSettings(data, target.Team.ID)
						settings.Timezone = input.zone
						data.TeamSettings[target.Team.ID] = settings
						if test.missingTeamSettings {
							delete(data.TeamSettings, target.Team.ID)
						}
					}
				})
				source := repo
				if reload {
					source, err = store.OpenSQLiteTestFixture(f.path)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = source.Close() })
				}
				service := &server{store: source}
				if test.changeZone {
					beforeWarm := recurrenceNormalizationRows(t, reader, workspace)
					if err := service.normalizeLegacyRecurringIssues(t.Context(), workspace, tick.Add(-time.Minute)); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(beforeWarm, recurrenceNormalizationRows(t, reader, workspace)) {
						t.Fatal("UTC schedule was not a no-op before timezone change")
					}
					mutate(t, func(data *domain.Bootstrap) {
						settings := teamSettings(data, data.Issues[0].Team.ID)
						settings.Timezone = "America/New_York"
						data.TeamSettings[data.Issues[0].Team.ID] = settings
					})
					if err := source.ReloadWorkspace(t.Context(), workspace); err != nil {
						t.Fatal(err)
					}
				}
				before := recurrenceNormalizationRows(t, reader, workspace)
				journal := recurringOccurrenceJournal(t, source, baseline.Workspace.ID, "")
				decodes := source.WorkspaceMetadataDecodes()
				preimage := f.issues()
				priorIDs := map[string]bool{}
				for _, issue := range preimage {
					events, err := repo.Events(t.Context(), issue.ID)
					if err != nil {
						t.Fatal(err)
					}
					for _, event := range events {
						priorIDs[event.ID] = true
					}
				}
				var hooks []domain.DomainEvent
				var live []domain.RealtimeEvent
				checkPublication := func() {
					if source.MetadataWorkUsedForTesting() == 0 {
						t.Error("recurrence publication lost mutation output ownership")
					}
				}
				source.SetWebhookSink(func(_ string, event domain.DomainEvent) {
					checkPublication()
					hooks = append(hooks, event)
				})
				source.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
					checkPublication()
					live = append(live, event)
				})
				defer source.SetWebhookSink(nil)
				defer source.SetRealtimeSink(nil)
				var output bytes.Buffer
				var callErr error
				statements := 0
				measureSQL := test.name == "legacy-without-due"
				func() {
					originalOutput, originalFlags, originalPrefix := log.Writer(), log.Flags(), log.Prefix()
					log.SetOutput(&output)
					log.SetFlags(0)
					log.SetPrefix("")
					defer log.SetOutput(originalOutput)
					defer log.SetFlags(originalFlags)
					defer log.SetPrefix(originalPrefix)
					ctx := t.Context()
					if measureSQL {
						ctx = store.WithSQLStatementObserver(ctx, func(string) { statements++ })
					}
					if test.cancel {
						canceled, cancel := context.WithCancel(ctx)
						cancel()
						ctx = canceled
					}
					key := workspace
					if test.missing {
						key = prefix + "missing-workspace"
					}
					callErr = service.normalizeLegacyRecurringIssues(ctx, key, tick)
				}()
				if test.cancel && !errors.Is(callErr, context.Canceled) || !test.cancel && callErr != nil {
					t.Fatal("recurrence ticker error changed", callErr)
				}
				after := recurrenceNormalizationRows(t, reader, workspace)
				updates := map[string]domain.Issue{}
				eventsByID := map[string]domain.DomainEvent{}
				for index, previous := range preimage {
					current := f.issue(previous.ID)
					expected := previous
					if index < len(test.schedules) {
						input := test.schedules[index]
						if input.changed && !test.missing && !test.cancel {
							expected.DueDate = nil
							if input.wantDue != "" {
								value := input.wantDue
								expected.DueDate = &value
							}
							expected.NextOccurrenceAt, expected.Version, expected.UpdatedAt = instant(input.wantNext), previous.Version+1, tick
							updates[previous.ID] = expected
							next := "none"
							if expected.NextOccurrenceAt != nil {
								next = expected.NextOccurrenceAt.Format(time.RFC3339)
							}
							line := fmt.Sprintf("Recurring issue workspace=%s issue=%s upgraded: due %s next %s\n", workspace, previous.ID, optionalID(expected.DueDate), next)
							if !strings.Contains(output.String(), line) {
								t.Fatal("recurrence upgrade log lost exact issue/due/next values", output.String(), line)
							}
						}
					}
					if !reflect.DeepEqual(current, expected) {
						t.Fatal("normalization changed fields beyond exact due/next/version/captured tick", policyFirstDifference(expected, current))
					}
					events, err := repo.Events(t.Context(), previous.ID)
					if err != nil {
						t.Fatal(err)
					}
					for _, event := range events {
						if !priorIDs[event.ID] {
							if event.Type != "issue.updated" || event.AggregateID != previous.ID ||
								!reflect.DeepEqual(notificationsJSON(t, event.Payload), notificationsJSON(t, map[string]string{"automation": "recurring"})) {
								t.Fatal("normalization changed original event type/aggregate/payload", event)
							}
							eventsByID[event.ID] = event
						}
					}
				}
				updatedCount := len(updates)
				if len(after.Issues) != len(before.Issues) || len(eventsByID) != updatedCount || len(hooks) != updatedCount || len(live) != updatedCount ||
					strings.Count(output.String(), "upgraded:") != updatedCount {
					t.Fatal("normalization changed issue/event/publication/log count", updatedCount, len(eventsByID), len(hooks), len(live), output.String())
				}
				for index, priorRaw := range before.Issues {
					prior, row := priorRaw.([]any), after.Issues[index].([]any)
					id := prior[0].(string)
					if row[0] != id || row[2] != prior[2] {
						t.Fatalf("normalization changed the order of issue %s", id)
					}
					if want, changed := updates[id]; changed {
						if row[1] != int64(want.Version) {
							t.Fatalf("persisted issue %s version=%v, want %d", id, row[1], want.Version)
						}
					} else if !reflect.DeepEqual(prior, row) {
						t.Fatalf("normalization changed unrelated issue %s", id)
					}
				}
				page := recurringOccurrenceJournal(t, source, baseline.Workspace.ID, journal.Head)
				if page.AuthzEpoch != journal.AuthzEpoch || (page.Head == journal.Head) != (updatedCount == 0) || len(page.Transactions) != updatedCount {
					t.Fatal("normalization changed authorization epoch or advanced the wrong number of transactions")
				}
				for index, hook := range hooks {
					event := eventsByID[hook.ID]
					if _, changed := updates[event.AggregateID]; !changed || hook.Type != event.Type || hook.AggregateID != event.AggregateID ||
						live[index].ID != event.ID || live[index].Type != event.Type || live[index].AggregateID != event.AggregateID {
						t.Fatalf("publication %d does not match a committed issue update", index)
					}
					seq, err := source.RecordJournalEventSeq(t.Context(), event.ID)
					if err != nil || seq != page.Transactions[index].Seq {
						t.Fatalf("publication %d is out of journal order: %s %v", index, seq, err)
					}
				}
				if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != decodes {
					t.Fatal("normalization retained bounded work or decoded complete metadata")
				}
				if measureSQL {
					if statements == 0 || statements > 80 {
						t.Fatalf("normalization used %d SQL statements, want 1 through 80", statements)
					}
					t.Logf("representative recurrence normalization SQL statements=%d", statements)
				}
			})
		}
	}
}
