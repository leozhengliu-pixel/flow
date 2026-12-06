package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type recurringOccurrenceCase struct {
	name       string
	sequence   int
	noSequence bool
	// bulk archived sub-issues of the source.
	bulk int
	edit func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time)
	// tick runs the workspace pass instead of one occurrence of the source.
	tick bool
	// want is the number of created issues (instance plus sub-issues); -1
	// for a source-only rewrite and 0 for no write.
	want int
	err  error
}

type recurringOccurrenceOutcome struct {
	Created  any
	Error    string
	Rows     discussionWriteRows
	Metadata []metadataRow
	Sequence [][]any
	Events   []domain.DomainEvent
	Webhooks []json.RawMessage
	Realtime []json.RawMessage
}

func (f automationCycleScheduleFixture) recurringOccurrenceExec(t *testing.T, query string, args ...any) {
	t.Helper()
	f.reader.query(t, `SELECT 1 FROM workspace_states WHERE workspace_key=?`, f.data.Workspace.URLKey).Close()
	if f.reader.config.Driver == "postgres" || f.reader.config.Driver == "postgresql" {
		for index := 1; strings.Contains(query, "?"); index++ {
			query = strings.Replace(query, "?", fmt.Sprintf("$%d", index), 1)
		}
	}
	if _, err := f.reader.reader.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f automationCycleScheduleFixture) recurringOccurrenceRows(t *testing.T, query string, arg any) [][]any {
	t.Helper()
	rows := f.reader.query(t, query, arg)
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var result [][]any
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for index := range values {
			pointers[index] = &values[index]
		}
		if err := rows.Scan(pointers...); err != nil {
			t.Fatal(err)
		}
		for index, value := range values {
			if raw, ok := value.([]byte); ok {
				values[index] = string(raw)
			}
		}
		result = append(result, values)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

// recurringOccurrenceSeed restores the baseline, recurring source, sub-issue
// templates and issue sequence before applying the case's edit.
func recurringOccurrenceSeed(t *testing.T, f automationCycleScheduleFixture, test recurringOccurrenceCase, now time.Time, reload bool) {
	t.Helper()
	for _, source := range []*store.SQLiteStore{f.repository, f.probe} {
		source.SetWebhookSink(nil)
		source.SetRealtimeSink(nil)
	}
	if err := f.repository.ReloadWorkspace(t.Context(), f.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "scale_p21.sw206_fixture", "", nil, func(data *domain.Bootstrap) error {
		base := recurringOccurrenceClone(t, f.base)
		*data = base
		data.Issues, data.Activities, data.Comments = []domain.Issue{}, map[string][]domain.ActivityEvent{}, map[string][]domain.Comment{}
		data.Notifications, data.NotificationDeliveries = []domain.Notification{}, []domain.NotificationDelivery{}
		recurringOccurrenceFamily(f, data, now)
		if test.edit != nil {
			test.edit(f, data, now)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if test.bulk > 0 {
		recurringOccurrenceSeedArchivedChildren(t, f, test.bulk)
	}
	sequence := test.sequence
	if sequence == 0 {
		sequence = 1999
	}
	f.recurringOccurrenceExec(t, `UPDATE issue_number_sequences SET last_number=? WHERE workspace_key=?`, sequence, f.data.Workspace.URLKey)
	if test.noSequence {
		f.recurringOccurrenceExec(t, `DELETE FROM issue_number_sequences WHERE workspace_key=?`, f.data.Workspace.URLKey)
	}
	if reload {
		if err := f.repository.ReloadWorkspace(t.Context(), f.data.Workspace.URLKey); err != nil {
			t.Fatal(err)
		}
	}
}

func recurringOccurrenceSeedArchivedChildren(t *testing.T, f automationCycleScheduleFixture, count int) {
	t.Helper()
	workspace, sourceID := f.data.Workspace.URLKey, f.recurringOccurrenceId("source")
	f.reader.query(t, `SELECT 1 FROM workspace_states WHERE workspace_key=?`, workspace).Close()
	driver := f.reader.config.Driver
	if driver == "postgresql" {
		driver = "postgres"
	}
	// The archived children contribute to the scope count and full issue image.
	// The ordinary fixture writer supplies the live templates and their indexes.
	insert := scaleInserter{t: t, db: scaleDB{DB: f.reader.reader, driver: driver}, columns: 20,
		prefix: `INSERT INTO issue_records(workspace_key,id,identifier,team_id,state_id,state_type,project_id,assignee_id,creator_id,cycle_id,parent_id,priority,sort_order,title,created_at,updated_at,archived,version,collection_order,data)`}
	at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	stamp := at.Format("2006-01-02T15:04:05.000000000Z")
	issue := domain.Issue{
		Title: "Archived bulk child", Team: domain.Team{ID: f.team, Key: "REC", Name: "Recurring team"},
		State:   domain.WorkflowState{ID: f.recurringOccurrenceId("todo"), Name: "Todo", Type: "unstarted", TeamID: f.team, Position: 1, Default: true},
		Creator: f.base.Viewer, ParentID: &sourceID, ArchivedAt: &at, Version: 1, CreatedAt: at, UpdatedAt: at,
	}
	for index := range count {
		issue.ID, issue.Number = fmt.Sprintf("%sbulk-%05d", f.prefix, index), 4000+index
		issue.Identifier = fmt.Sprintf("REC-%d", issue.Number)
		raw, err := json.Marshal(issue)
		if err != nil {
			t.Fatal(err)
		}
		insert.add(workspace, issue.ID, issue.Identifier, issue.Team.ID, issue.State.ID, issue.State.Type, "", "", issue.Creator.ID, "", sourceID,
			issue.Priority, issue.SortOrder, issue.Title, stamp, stamp, 1, issue.Version, issue.Number, raw)
	}
	insert.flush()
	f.recurringOccurrenceExec(t, `UPDATE issue_collection_counts SET total=total+? WHERE workspace_key=?`, count, workspace)
}

func recurringOccurrenceClone(t *testing.T, data domain.Bootstrap) domain.Bootstrap {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	var result domain.Bootstrap
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func (f automationCycleScheduleFixture) recurringOccurrenceId(name string) string {
	return f.prefix + name
}

// recurringOccurrenceFamily seeds a weekly source due on 2026-09-07 in a triage
// team with labels, an assignee, a rich description and document content,
// and three sub-issue templates in explicit order (one archived, one in a
// private team, one in an archived team), an existing recent edit history
// and an unrelated high-numbered issue outside the scope.
func recurringOccurrenceFamily(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
	team := domain.Team{ID: f.team, Key: "REC", Name: "Recurring team"}
	private := domain.Team{ID: f.recurringOccurrenceId("private"), Key: "RPRV", Name: "Private recurring team", Private: true}
	archivedTeam := domain.Team{ID: f.recurringOccurrenceId("archived-team"), Key: "RARC", Name: "Archived team", ArchivedAt: &now}
	data.Teams = append(data.Teams, team, private, archivedTeam)
	if data.TeamSettings == nil {
		data.TeamSettings = map[string]domain.TeamSettings{}
	}
	data.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, Timezone: "America/Los_Angeles", TriageEnabled: true, Access: "public"}
	data.TeamSettings[private.ID] = domain.TeamSettings{TeamID: private.ID, Timezone: "UTC", Access: "private"}
	backlog := domain.WorkflowState{ID: f.recurringOccurrenceId("backlog"), Name: "Backlog", Type: "backlog", TeamID: team.ID, Position: 0}
	todo := domain.WorkflowState{ID: f.recurringOccurrenceId("todo"), Name: "Todo", Type: "unstarted", TeamID: team.ID, Position: 1, Default: true}
	privateTodo := domain.WorkflowState{ID: f.recurringOccurrenceId("private-todo"), Name: "Todo", Type: "unstarted", TeamID: private.ID, Position: 0}
	data.States = append(data.States, backlog, todo, privateTodo)
	settings := data.TeamSettings[team.ID]
	settings.DefaultStateID = backlog.ID
	data.TeamSettings[team.ID] = settings
	label := domain.IssueLabel{ID: f.recurringOccurrenceId("label"), Name: "Chore", Scope: team.ID}
	archivedLabel := domain.IssueLabel{ID: f.recurringOccurrenceId("archived-label"), Name: "Old", ArchivedAt: &now}
	data.Labels = append(data.Labels, label, archivedLabel)
	viewer := data.Viewer
	assignee := f.actor
	due := "2026-09-07"
	dueAt := recurrenceCreationInstant(day(due), teamLocation("America/Los_Angeles"))
	sourceID := f.recurringOccurrenceId("source")
	estimate := 3.0
	source := domain.Issue{
		ID: sourceID, Version: 4, Number: 1000, Identifier: "REC-1000", Title: "Weekly report", Description: "Exact recurring text",
		DescriptionState: "legacy-state", Team: team, Creator: viewer, State: todo, Priority: 2, PriorityLabel: "High", Estimate: &estimate,
		Labels: []domain.IssueLabel{label, archivedLabel}, Assignee: &assignee, SubscriberIDs: []string{viewer.ID, assignee.ID},
		Recurrence: "weekly", DueDate: &due, NextOccurrenceAt: &dueAt, Icon: "repeat",
		SubIssueIDs: []string{f.recurringOccurrenceId("child-b"), f.recurringOccurrenceId("child-a")},
		DocumentContent: &domain.DocumentContent{ID: f.recurringOccurrenceId("content"), Version: 2, Content: "Copied body", ContentState: "must-clear",
			ContentData: map[string]any{"type": "doc", "content": []any{map[string]any{"value": "kept"}}}},
		CreatedAt: now.Add(-30 * 24 * time.Hour), UpdatedAt: now.Add(-time.Hour), Reactions: map[string][]string{}, Relations: []domain.IssueRelation{},
	}
	child := func(id string, number int, title string, team domain.Team, state domain.WorkflowState) domain.Issue {
		issue := source
		issue.ID, issue.Number, issue.Identifier, issue.Title, issue.Team, issue.State = id, number, fmt.Sprintf("%s-%d", team.Key, number), title, team, state
		issue.ParentID, issue.Recurrence, issue.NextOccurrenceAt, issue.DueDate, issue.SubIssueIDs, issue.Icon = &sourceID, "", nil, nil, nil, ""
		issue.Assignee, issue.Labels, issue.DocumentContent, issue.Estimate = nil, []domain.IssueLabel{label}, nil, nil
		return issue
	}
	childA := child(f.recurringOccurrenceId("child-a"), 1001, "Native first child", team, todo)
	childA.Assignee = &viewer
	childB := child(f.recurringOccurrenceId("child-b"), 2500, "Explicit first child", private, privateTodo)
	childB.Description = "Private child body"
	childC := child(f.recurringOccurrenceId("child-c"), 1003, "Archived team child", archivedTeam, todo)
	archivedChild := child(f.recurringOccurrenceId("child-archived"), 1004, "Archived child", team, todo)
	archivedChild.ArchivedAt = &now
	unrelated := child(f.recurringOccurrenceId("unrelated"), 3000, "Unrelated high number", team, todo)
	unrelated.ParentID = nil
	data.Issues = append(data.Issues, childA, source, childB, childC, archivedChild, unrelated)
	data.Activities[sourceID] = []domain.ActivityEvent{{ID: f.recurringOccurrenceId("history"), Type: "issue.updated", Actor: viewer,
		CreatedAt: now.Add(-20 * time.Minute), Metadata: domain.ActivityMetadata{"priority": "2", "priorityBefore": "3"}}}
	data.Comments[sourceID] = []domain.Comment{{ID: f.recurringOccurrenceId("comment"), User: viewer, Body: "Kept comment", CreatedAt: now.Add(-40 * time.Minute)}}
}

func recurringOccurrenceRun(t *testing.T, f automationCycleScheduleFixture, source *store.SQLiteStore, call func(*server) (any, error)) recurringOccurrenceOutcome {
	t.Helper()
	priorIDs := map[string]bool{}
	for _, event := range automationCycleScheduleEvents(t, f) {
		priorIDs[event.ID] = true
	}
	service := &server{store: source, realtime: newRealtimeHub()}
	var got recurringOccurrenceOutcome
	var mu sync.Mutex
	source.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		mu.Lock()
		defer mu.Unlock()
		if event.Type == "issue.created" && source.MetadataWorkUsedForTesting() == 0 {
			t.Error("recurring webhook lost its output owner")
		}
		got.Webhooks = append(got.Webhooks, discussionRoutesEnvelope(t, map[string]any{
			"type": event.Type, "aggregateId": event.AggregateID, "actorId": event.ActorID,
			"payload": event.Payload, "previousValues": event.PreviousValues, "snapshot": event.Snapshot,
		}))
	})
	source.SetRealtimeSink(service.publishRealtime)
	decodes := source.WorkspaceMetadataDecodes()
	created, err := call(service)
	source.SetWebhookSink(nil)
	source.SetRealtimeSink(nil)
	service.realtime.mu.Lock()
	for _, event := range service.realtime.history[f.data.Workspace.URLKey] {
		got.Realtime = append(got.Realtime, discussionRoutesEnvelope(t, map[string]any{
			"type": event.Type, "aggregateId": event.AggregateID, "actorId": event.ActorID, "clientId": event.ClientID,
			"payload": event.Payload, "journaled": event.Seq > 0,
		}))
	}
	service.realtime.mu.Unlock()
	got.Created, got.Error = created, scaleChatPointError(err)
	got.Rows = discussionWriteSql(t, f.notificationsFixture)
	got.Metadata = automationCycleScheduleMetadata(t, f)
	got.Sequence = f.recurringOccurrenceRows(t, `SELECT last_number FROM issue_number_sequences WHERE workspace_key=?`, f.data.Workspace.URLKey)
	for _, event := range automationCycleScheduleEvents(t, f) {
		if !priorIDs[event.ID] {
			got.Events = append(got.Events, event)
		}
	}
	if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != decodes {
		t.Fatal("recurring occurrence retained work or decoded complete metadata", source.MetadataWorkUsedForTesting(), source.WorkspaceMetadataDecodes())
	}
	return got
}

func recurringOccurrenceCall(f automationCycleScheduleFixture, test recurringOccurrenceCase, now time.Time) func(*server) (any, error) {
	return func(service *server) (any, error) {
		if test.tick {
			ctx, closeOutputs := beginIndependentMetadataOutputReads(context.Background())
			defer closeOutputs()
			return service.generateWorkspaceRecurringIssues(ctx, f.data.Workspace.URLKey, now)
		}
		created, err := service.createRecurringOccurrence(context.Background(), f.data.Workspace.URLKey, f.recurringOccurrenceId("source"), now)
		return created, err
	}
}

func reopenRecurringFixture(t *testing.T, f automationCycleScheduleFixture) *store.SQLiteStore {
	t.Helper()
	repo, err := store.OpenDatabaseContext(t.Context(), f.reader.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

func recurringOccurrenceJournal(t *testing.T, repo *store.SQLiteStore, workspaceID, cursor string) store.CommittedPage {
	t.Helper()
	if cursor == "" {
		var err error
		cursor, err = repo.RecordJournalHead(t.Context(), workspaceID)
		if err != nil {
			t.Fatal(err)
		}
	}
	page, err := repo.ReadCommittedChanges(t.Context(), workspaceID, cursor, 10, store.MetadataRecordPageMaxBytes)
	if err != nil || page.ResyncRequired || page.HasMore || page.AuthzEpoch == "" {
		t.Fatalf("recurrence journal page unavailable: resync=%t more=%t err=%v", page.ResyncRequired, page.HasMore, err)
	}
	return page
}

func checkRecurringOccurrence(t *testing.T, f automationCycleScheduleFixture, repo *store.SQLiteStore, spec recurringOccurrenceCase, now time.Time, before discussionWriteRows, sequence [][]any, metadata []metadataRow, journal store.CommittedPage, got recurringOccurrenceOutcome) {
	t.Helper()
	if spec.err == nil && got.Error != "" || spec.err != nil && !strings.Contains(got.Error, spec.err.Error()) {
		t.Fatalf("recurrence error %q, want %v", got.Error, spec.err)
	}
	after := recurringOccurrenceJournal(t, repo, f.data.Workspace.ID, journal.Head)
	if spec.want == 0 {
		if !reflect.DeepEqual(journal, after) || !reflect.DeepEqual(before, got.Rows) || !reflect.DeepEqual(sequence, got.Sequence) ||
			!reflect.DeepEqual(metadata, got.Metadata) || len(got.Events)+len(got.Webhooks)+len(got.Realtime) != 0 {
			t.Fatal("no-op or refused recurrence changed durable state or published an event")
		}
		return
	}
	sources := []string{f.recurringOccurrenceId("source")}
	if spec.tick {
		// The due index orders ties by issue ID.
		sources = append([]string{f.recurringOccurrenceId("second-source")}, sources...)
	}
	if len(got.Events) != len(sources) || len(got.Webhooks) != len(sources) || after.Head == journal.Head || after.AuthzEpoch != journal.AuthzEpoch {
		t.Fatalf("recurrence commits=%d hooks=%d head=%s epoch=%s, prior head=%s epoch=%s", len(got.Events), len(got.Webhooks), after.Head, after.AuthzEpoch, journal.Head, journal.AuthzEpoch)
	}
	var created []domain.Issue
	switch result := got.Created.(type) {
	case *domain.Issue:
		if result != nil {
			created = append(created, *result)
		}
	case []domain.Issue:
		created = result
	}
	if spec.want > 0 && len(created) != len(sources) || spec.want < 0 && len(created) != 0 {
		t.Fatalf("created %d instances for %d source schedules", len(created), len(sources))
	}
	var expectedLive []string
	for i, event := range got.Events {
		aggregate := sources[i]
		if len(created) > 0 {
			aggregate = created[i].ID
		}
		var payload map[string]string
		if err := json.Unmarshal(event.Payload, &payload); err != nil || payload["automation"] != "recurring" || payload["sourceIssueId"] != sources[i] ||
			event.Type != "issue.created" || event.AggregateID != aggregate {
			t.Fatalf("recurrence event %d type=%s aggregate=%s payload=%s", i, event.Type, event.AggregateID, event.Payload)
		}
		seq, err := repo.RecordJournalEventSeq(t.Context(), event.ID)
		if err != nil || seq == journal.Head || !slices.ContainsFunc(after.Transactions, func(tx store.CommittedChange) bool { return tx.Seq == seq }) {
			t.Fatalf("recurrence event %d did not commit in the replay window: %s %v", i, seq, err)
		}
		var hook struct{ Type, AggregateID string }
		if err := json.Unmarshal(got.Webhooks[i], &hook); err != nil || hook.Type != event.Type || hook.AggregateID != aggregate {
			t.Fatalf("recurrence webhook %d has the wrong aggregate: %+v %v", i, hook, err)
		}
		createdEvent, sourceEvent := "issue.created:"+aggregate, "issue.updated:"+sources[i]
		if len(created) > 0 && len(created[i].Description) > domain.MaxRealtimeLivePayloadBytes {
			createdEvent, sourceEvent = "workspace.resync_required:", "workspace.resync_required:"
		}
		expectedLive = append(expectedLive, createdEvent)
		if len(created) > 0 {
			expectedLive = append(expectedLive, sourceEvent)
			for _, id := range created[i].SubIssueIDs {
				expectedLive = append(expectedLive, "issue.created:"+id)
			}
		}
	}
	var live []string
	for _, raw := range got.Realtime {
		var event struct{ Type, AggregateID string }
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(event.Type, "issue.") || event.Type == "workspace.resync_required" {
			live = append(live, event.Type+":"+event.AggregateID)
		}
	}
	if !slices.Equal(expectedLive, live) {
		t.Fatalf("ordered issue publications %v, want %v", live, expectedLive)
	}
	decode := func(row any) domain.Issue {
		var issue domain.Issue
		if err := json.Unmarshal(row.([]any)[3].(json.RawMessage), &issue); err != nil {
			t.Fatal(err)
		}
		if issue.ID != row.([]any)[0] || int64(issue.Version) != row.([]any)[1] {
			t.Fatalf("issue SQL columns differ from payload: %s version %d", issue.ID, issue.Version)
		}
		return issue
	}
	old := make(map[string][]any, len(before.Issues))
	var oldOrder, retainedOrder, newOrder []string
	for _, row := range before.Issues {
		fields := row.([]any)
		id := fields[0].(string)
		old[id] = fields
		oldOrder = append(oldOrder, id)
	}
	persisted := map[string]domain.Issue{}
	for _, row := range got.Rows.Issues {
		fields := row.([]any)
		id := fields[0].(string)
		if prior, ok := old[id]; ok {
			retainedOrder = append(retainedOrder, id)
			if !slices.Contains(sources, id) {
				if fields[1] != prior[1] || !bytes.Equal(fields[3].(json.RawMessage), prior[3].(json.RawMessage)) {
					t.Fatalf("unrelated issue %s changed", id)
				}
				continue
			}
			stored, previous := decode(row), decode(prior)
			if stored.Version != previous.Version+1 || !stored.UpdatedAt.Equal(now) || len(created) != 0 && (stored.Recurrence != "" || stored.NextOccurrenceAt != nil) {
				t.Fatalf("source %s did not store the expected schedule revision", id)
			}
			switch spec.name {
			case "existing-instance":
				want := time.Date(2026, 10, 6, 0, 1, 0, 0, time.UTC)
				if stored.Recurrence != "weekly" || stored.NextOccurrenceAt == nil || !stored.NextOccurrenceAt.Equal(want) || stored.RecurrenceSeriesID != id {
					t.Fatalf("existing instance persisted schedule=%q next=%v series=%q, want next=%v series=%q", stored.Recurrence, stored.NextOccurrenceAt, stored.RecurrenceSeriesID, want, id)
				}
			case "invalid-rule", "retired-team", "missing-team":
				if stored.Recurrence != "" || stored.NextOccurrenceAt != nil {
					t.Fatal("invalid schedule stayed due")
				}
			}
			continue
		}
		newOrder = append(newOrder, id)
		persisted[id] = decode(row)
	}
	if !slices.Equal(oldOrder, retainedOrder) || len(newOrder) != max(0, spec.want) {
		t.Fatalf("stored issue order changed: retained=%v created=%v", retainedOrder, newOrder)
	}
	if spec.want < 0 {
		if !reflect.DeepEqual(sequence, got.Sequence) {
			t.Fatal("source-only recurrence advanced the issue number sequence")
		}
		return
	}
	startNumber := max(2000, spec.sequence+1)
	if spec.noSequence && len(sequence) != 0 {
		if len(sequence) != 1 || fmt.Sprint(sequence[0][0]) != "3000" {
			t.Fatalf("startup did not recover the workspace's issue high-water mark: %v", sequence)
		}
		startNumber = 3001
	}
	var familyOrder []string
	lastNumber := 0
	for _, result := range created {
		if len(result.SubIssueIDs) != 0 {
			startNumber = max(startNumber, 2501)
		}
		stored := persisted[result.ID]
		if stored.Version != 1 || stored.Number != result.Number || stored.Number != startNumber || stored.Title != result.Title || stored.ParentID != nil || !stored.CreatedAt.Equal(now) ||
			stored.RecurrenceSeriesID != result.RecurrenceSeriesID || stored.RecurrenceOccurrence == "" || stored.NextOccurrenceAt == nil ||
			!slices.Equal(stored.SubIssueIDs, result.SubIssueIDs) {
			t.Fatalf("stored instance differs from the returned occurrence %s", result.ID)
		}
		if result.Title == "Weekly report" && (stored.DocumentContent == nil || stored.DocumentContent.ID == f.recurringOccurrenceId("content") ||
			stored.DocumentContent.Version != 1 || stored.DocumentContent.Content != "Copied body" || stored.DocumentContent.ContentState != "") {
			t.Fatal("recurrence did not persist a new document generation")
		}
		family := []string{stored.ID}
		lastNumber = max(lastNumber, stored.Number)
		for i, id := range stored.SubIssueIDs {
			child := persisted[id]
			if child.Version != 1 || child.ParentID == nil || *child.ParentID != stored.ID || child.Number != stored.Number+i+1 || child.Recurrence != "" {
				t.Fatalf("sub-issue %s failed its parent, ordering, or sequence contract", id)
			}
			family = append(family, id)
			lastNumber = max(lastNumber, child.Number)
		}
		startNumber = lastNumber + 1
		familyOrder = append(family, familyOrder...)
	}
	if !slices.Equal(newOrder, familyOrder) || len(got.Sequence) != 1 || fmt.Sprint(got.Sequence[0][0]) != fmt.Sprint(lastNumber) {
		t.Fatalf("stored issue order %v, want %v, issue sequence %v, want %d", newOrder, familyOrder, got.Sequence, lastNumber)
	}
}

func TestRecurringOccurrenceOutcomes(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 29, 15, 0, 0, 0, time.UTC)
	// A recent edit the source's history update merges into: real time, one
	// value for every mode of the case.
	recent := time.Now().UTC().Add(-2 * time.Minute)
	source := func(data *domain.Bootstrap) *domain.Issue {
		for index := range data.Issues {
			if data.Issues[index].ID == f.recurringOccurrenceId("source") {
				return &data.Issues[index]
			}
		}
		panic("recurring source missing")
	}
	cases := []recurringOccurrenceCase{
		{name: "weekly-catch-up-with-sub-issues", want: 4},
		{name: "daily", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			source(data).Recurrence = "daily"
		}},
		{name: "monthly-day-31", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			due := "2026-08-31"
			at := recurrenceCreationInstant(day(due), teamLocation("America/Los_Angeles"))
			issue := source(data)
			issue.Recurrence, issue.DueDate, issue.NextOccurrenceAt = "FREQ=MONTHLY;BYMONTHDAY=31", &due, &at
		}},
		{name: "rrule-weekly-interval", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			source(data).Recurrence = "FREQ=WEEKLY;INTERVAL=2"
		}},
		{name: "series-occurrence-kept", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			issue := source(data)
			issue.RecurrenceSeriesID, issue.RecurrenceOccurrence = f.recurringOccurrenceId("series"), "2026-09-07"
		}},
		{name: "no-sub-issues", want: 1, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			data.Issues = slices.DeleteFunc(data.Issues, func(issue domain.Issue) bool { return issue.ParentID != nil })
		}},
		{name: "private-source-team", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			for index := range data.Teams {
				if data.Teams[index].ID == f.team {
					data.Teams[index].Private = true
				}
			}
			settings := data.TeamSettings[f.team]
			settings.Access = "private"
			data.TeamSettings[f.team] = settings
		}},
		{name: "sequence-ahead-of-issues", sequence: 4999, want: 4},
		{name: "missing-sequence-row", noSequence: true, want: 4},
		{name: "default-team-settings", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			delete(data.TeamSettings, f.team)
		}},
		{name: "assignee-removed", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			gone := domain.User{ID: f.recurringOccurrenceId("gone-user"), Name: "Gone"}
			source(data).Assignee = &gone
		}},
		{name: "project-cycle-sla", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			project := domain.Project{ID: f.project, Name: "Recurring project", Icon: "box", Color: "#123456", TeamIDs: []string{f.team}, CreatedAt: now, UpdatedAt: now}
			data.Projects = append(data.Projects, project)
			source(data).Project = &domain.ProjectSummary{ID: project.ID, Name: project.Name}
			data.CycleSettings = map[string]domain.CycleSettings{f.team: {Enabled: true, AutoAddDueDate: true}}
			data.Cycles = append(data.Cycles, domain.Cycle{ID: f.recurringOccurrenceId("cycle"), TeamID: f.team, Status: "current", Number: 7,
				StartsAt: time.Date(2026, 9, 28, 0, 0, 0, 0, time.UTC), EndsAt: time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)})
			if data.Settings == nil {
				data.Settings = map[string]any{}
			}
			data.Settings["sla"] = map[string]any{"enabled": true, "workWeek": "monFri"}
			data.SLARules = append(data.SLARules,
				domain.SLARule{ID: f.recurringOccurrenceId("other-team-sla"), Name: "Other", TeamIDs: []string{f.other}, Enabled: true, TargetMinutes: 30},
				domain.SLARule{ID: f.recurringOccurrenceId("sla"), Name: "Recurring", TeamIDs: []string{f.team}, Enabled: true, TargetMinutes: 60, BusinessHours: true},
				domain.SLARule{ID: f.recurringOccurrenceId("later-sla"), Name: "Later", Enabled: true, TargetMinutes: 90})
			data.SLAEvents = append(data.SLAEvents, domain.SLAEvent{ID: f.recurringOccurrenceId("old-sla-event"), IssueID: f.recurringOccurrenceId("unrelated"), Type: "started", CreatedAt: now})
			data.IssueSLAs = append(data.IssueSLAs,
				domain.IssueSLA{ID: f.recurringOccurrenceId("unrelated-sla"), IssueID: f.recurringOccurrenceId("unrelated"), RuleID: f.recurringOccurrenceId("sla"), Status: "active", StartedAt: now, DueAt: now},
				domain.IssueSLA{ID: f.recurringOccurrenceId("colliding-sla"), IssueID: "issue_2501", RuleID: f.recurringOccurrenceId("sla"), Status: "removed", StartedAt: now, DueAt: now},
				domain.IssueSLA{ID: f.recurringOccurrenceId("colliding-later"), IssueID: "issue_2501", RuleID: f.recurringOccurrenceId("later-sla"), Status: "active", StartedAt: now, DueAt: now.Add(time.Hour)})
		}},
		{name: "sla-collision-breached", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			if data.Settings == nil {
				data.Settings = map[string]any{}
			}
			data.Settings["sla"] = map[string]any{"enabled": true}
			data.SLARules = append(data.SLARules, domain.SLARule{ID: f.recurringOccurrenceId("sla"), Name: "Recurring", Enabled: true, TargetMinutes: 60})
			data.IssueSLAs = append(data.IssueSLAs, domain.IssueSLA{ID: f.recurringOccurrenceId("stale-sla"), IssueID: "issue_2501", RuleID: f.recurringOccurrenceId("sla"),
				Status: "active", StartedAt: now.Add(-48 * time.Hour), DueAt: now.Add(-24 * time.Hour)})
		}},
		{name: "archived-label-group", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			group := domain.LabelGroup{ID: f.recurringOccurrenceId("group"), Name: "Old group", ArchivedAt: &now}
			data.LabelGroups = append(data.LabelGroups, group)
			grouped := domain.IssueLabel{ID: f.recurringOccurrenceId("grouped"), Name: "Grouped", GroupID: group.ID}
			duplicate := domain.IssueLabel{ID: f.recurringOccurrenceId("label"), Name: "Chore duplicate"}
			data.Labels = append(data.Labels, grouped, duplicate)
			issue := source(data)
			issue.Labels = append(issue.Labels, grouped)
		}},
		{name: "merged-source-history", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			data.Activities[f.recurringOccurrenceId("source")] = []domain.ActivityEvent{{ID: f.recurringOccurrenceId("recent-edit"), Type: "issue.updated", Actor: data.Viewer,
				CreatedAt: recent, Metadata: domain.ActivityMetadata{"title": "Weekly report", "titleBefore": "Report"}}}
			data.Comments[f.recurringOccurrenceId("source")] = nil
		}},
		{name: "large-description", want: 4, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			source(data).Description = strings.Repeat("legal recurring body ", 50000)
		}},
		{name: "existing-instance", want: -1, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			instance := *source(data)
			instance.ID, instance.Number, instance.Identifier = f.recurringOccurrenceId("existing"), 1500, "REC-1500"
			instance.Recurrence, instance.NextOccurrenceAt, instance.SubIssueIDs, instance.DocumentContent = "", nil, nil, nil
			instance.RecurrenceSeriesID, instance.RecurrenceOccurrence = f.recurringOccurrenceId("source"), "2026-10-05"
			data.Issues = append(data.Issues, instance)
		}},
		{name: "invalid-rule", want: -1, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			source(data).Recurrence = "FREQ=SECONDLY"
		}},
		{name: "retired-team", want: -1, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			for index := range data.Teams {
				if data.Teams[index].ID == f.team {
					data.Teams[index].RetiredAt = &now
				}
			}
		}},
		{name: "missing-team", want: -1, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return team.ID == f.team })
		}},
		{name: "missing-due-date", want: -1, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			source(data).DueDate = nil
		}},
		{name: "due-moved-later", want: -1, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			due := "2026-10-05"
			source(data).DueDate = &due
		}},
		{name: "not-due", want: 0, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			later := now.Add(time.Hour)
			source(data).NextOccurrenceAt = &later
		}},
		{name: "archived-source", want: 0, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			source(data).ArchivedAt = &now
		}},
		{name: "deleted-source", want: 0, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			data.Issues = slices.DeleteFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == f.recurringOccurrenceId("source") })
		}},
		{name: "no-workflow-state-rolls-back", want: 0, err: errInvalid, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			data.States = slices.DeleteFunc(data.States, func(state domain.WorkflowState) bool { return state.TeamID == f.team || state.TeamID == "" })
			settings := data.TeamSettings[f.team]
			settings.DefaultStateID = ""
			data.TeamSettings[f.team] = settings
		}},
		{name: "tick-several-due-series", tick: true, want: 5, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, now time.Time) {
			second := *source(data)
			second.ID, second.Number, second.Identifier, second.Title = f.recurringOccurrenceId("second-source"), 1600, "REC-1600", "Daily standup"
			second.Recurrence, second.SubIssueIDs, second.DocumentContent = "daily", nil, nil
			data.Issues = append(data.Issues, second)
		}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			for _, mode := range []string{"warm", "reopened"} {
				t.Run(mode, func(t *testing.T) {
					recurringOccurrenceSeed(t, f, test, now, false)
					repo := f.repository
					if mode == "reopened" {
						repo = reopenRecurringFixture(t, f)
					}
					before := discussionWriteSql(t, f.notificationsFixture)
					sequence := f.recurringOccurrenceRows(t, `SELECT last_number FROM issue_number_sequences WHERE workspace_key=?`, f.data.Workspace.URLKey)
					metadata := automationCycleScheduleMetadata(t, f)
					journal := recurringOccurrenceJournal(t, repo, f.data.Workspace.ID, "")
					got := recurringOccurrenceRun(t, f, repo, recurringOccurrenceCall(f, test, now))
					checkRecurringOccurrence(t, f, repo, test, now, before, sequence, metadata, journal, got)
				})
			}
		})
	}
	t.Run("concurrent-ticks-create-once", func(t *testing.T) {
		test := recurringOccurrenceCase{name: "concurrent", want: 4}
		for attempt := range 3 {
			recurringOccurrenceSeed(t, f, test, now, attempt == 2)
			repo := f.repository
			if attempt == 2 {
				repo = reopenRecurringFixture(t, f)
			}
			before := discussionWriteSql(t, f.notificationsFixture)
			sequence := f.recurringOccurrenceRows(t, `SELECT last_number FROM issue_number_sequences WHERE workspace_key=?`, f.data.Workspace.URLKey)
			metadata := automationCycleScheduleMetadata(t, f)
			journal := recurringOccurrenceJournal(t, repo, f.data.Workspace.ID, "")
			got := recurringOccurrenceRun(t, f, repo, func(service *server) (any, error) {
				var wait sync.WaitGroup
				results := make([]*domain.Issue, 3)
				errs := make([]error, 3)
				for index := range results {
					wait.Add(1)
					go func() {
						defer wait.Done()
						results[index], errs[index] = service.createRecurringOccurrence(context.Background(), f.data.Workspace.URLKey, f.recurringOccurrenceId("source"), now)
					}()
				}
				wait.Wait()
				var created *domain.Issue
				for index, issue := range results {
					if errs[index] != nil {
						t.Errorf("concurrent occurrence failed: %v", errs[index])
					}
					if issue != nil {
						if created != nil {
							t.Fatal("concurrent ticks created a second occurrence")
						}
						created = issue
					}
				}
				return created, nil
			})
			checkRecurringOccurrence(t, f, repo, test, now, before, sequence, metadata, journal, got)
		}
	})
	t.Run("stale-image-conflict-retries", func(t *testing.T) {
		// The peer edits a colliding SLA after the serving generation was installed.
		test := recurringOccurrenceCase{name: "conflict", sequence: 2500, want: 4, edit: cases[11].edit}
		workspace := f.data.Workspace.URLKey
		peerDue := now.Add(42 * time.Minute)
		peer := func(t *testing.T) {
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw206_peer", "", nil, func(data *domain.Bootstrap) error {
				for index := range data.IssueSLAs {
					if data.IssueSLAs[index].ID == f.recurringOccurrenceId("colliding-later") {
						data.IssueSLAs[index].RemainingMinutes = 42
						data.IssueSLAs[index].DueAt = peerDue
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		for _, reload := range []bool{false, true} {
			recurringOccurrenceSeed(t, f, test, now, reload)
			repo := reopenRecurringFixture(t, f)
			if reload {
				if err := repo.ReloadWorkspace(t.Context(), f.data.Workspace.URLKey); err != nil {
					t.Fatal(err)
				}
			}
			peer(t)
			f.recurringOccurrenceExec(t, `UPDATE issue_number_sequences SET last_number=2500 WHERE workspace_key=?`, workspace)
			before := discussionWriteSql(t, f.notificationsFixture)
			sequence := f.recurringOccurrenceRows(t, `SELECT last_number FROM issue_number_sequences WHERE workspace_key=?`, workspace)
			metadata := automationCycleScheduleMetadata(t, f)
			journal := recurringOccurrenceJournal(t, repo, f.data.Workspace.ID, "")
			got := recurringOccurrenceRun(t, f, repo, recurringOccurrenceCall(f, test, now))
			checkRecurringOccurrence(t, f, repo, test, now, before, sequence, metadata, journal, got)
			row := slices.IndexFunc(got.Metadata, func(row metadataRow) bool {
				return row.Field == "issueSlas" && row.Key == f.recurringOccurrenceId("colliding-later")
			})
			var sla domain.IssueSLA
			if row < 0 || json.Unmarshal(got.Metadata[row].Data, &sla) != nil || !sla.DueAt.Equal(peerDue) || sla.RemainingMinutes != 42 {
				t.Fatalf("reload=%t: occurrence did not preserve the peer's SLA edit", reload)
			}
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		test := recurringOccurrenceCase{name: "cancelled"}
		for _, reload := range []bool{false, true} {
			recurringOccurrenceSeed(t, f, test, now, false)
			source := f.repository
			if reload {
				source = reopenRecurringFixture(t, f)
			}
			before := discussionWriteSql(t, f.notificationsFixture)
			journal := recurringOccurrenceJournal(t, source, f.data.Workspace.ID, "")
			got := recurringOccurrenceRun(t, f, source, func(service *server) (any, error) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return service.createRecurringOccurrence(ctx, f.data.Workspace.URLKey, f.recurringOccurrenceId("source"), now)
			})
			if !strings.Contains(got.Error, context.Canceled.Error()) || len(got.Events)+len(got.Realtime)+len(got.Webhooks) != 0 {
				t.Fatalf("reload=%t cancelled occurrence: %q events=%d", reload, got.Error, len(got.Events))
			}
			if !reflect.DeepEqual(before, got.Rows) || !reflect.DeepEqual(journal, recurringOccurrenceJournal(t, source, f.data.Workspace.ID, journal.Head)) {
				t.Fatalf("reload=%t cancelled occurrence changed rows or journal", reload)
			}
		}
	})
}

// Families above the 20,000-record scope enter the full image path. This
// seed exceeds its work budget, so the source must still be due after the
// attempted occurrence and a subsequent scheduler pass.
func TestRecurringOccurrenceOverLimitLeavesScheduleDue(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.reader.config.URL == "" {
		// Setup created a private database in t.TempDir. Let file cleanup discard it.
		f.resources.workspaces, f.resources.users = nil, nil
	}
	now := time.Date(2026, 9, 29, 15, 0, 0, 0, time.UTC)
	test := recurringOccurrenceCase{name: "over-20000-family", sequence: 21999, bulk: 20001, edit: func(f automationCycleScheduleFixture, data *domain.Bootstrap, _ time.Time) {
		for i := range data.Issues {
			if data.Issues[i].ID == f.recurringOccurrenceId("unrelated") {
				data.Issues[i].Number, data.Issues[i].Identifier = 25000, "REC-25000"
			}
		}
	}}
	recurringOccurrenceSeed(t, f, test, now, false)
	repairFixtureJournal(t, f.repository)
	before := discussionWriteSql(t, f.notificationsFixture)
	metadata := automationCycleScheduleMetadata(t, f)
	workspace := f.data.Workspace.URLKey
	sequence := f.recurringOccurrenceRows(t, `SELECT last_number FROM issue_number_sequences WHERE workspace_key=?`, workspace)
	workspaceID, sourceID := f.data.Workspace.ID, f.recurringOccurrenceId("source")
	head, err := f.repository.RecordJournalHead(t.Context(), workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := f.repository.ReadCommittedChanges(t.Context(), workspaceID, head, 1, store.MetadataRecordPageMaxBytes)
	if err != nil || journal.ResyncRequired || journal.AuthzEpoch == "" {
		t.Fatalf("journal not ready for recurrence: %+v %v", journal, err)
	}
	check := func(t *testing.T, call func(*server) (any, error)) {
		t.Helper()
		got := recurringOccurrenceRun(t, f, f.repository, call)
		if len(got.Events) != 0 || len(got.Webhooks) != 0 || len(got.Realtime) != 0 ||
			!reflect.DeepEqual(before, got.Rows) || !reflect.DeepEqual(metadata, got.Metadata) || !reflect.DeepEqual(sequence, got.Sequence) {
			t.Fatalf("over-limit family changed persisted state or publications: %s events=%d", got.Error, len(got.Events))
		}
		due, err := f.repository.RecurringIssueIDs(t.Context(), workspace, now, 100)
		if err != nil || !slices.Equal(due, []string{sourceID}) {
			t.Fatalf("refusal changed due schedules: %v %v", due, err)
		}
		after, err := f.repository.ReadCommittedChanges(t.Context(), workspaceID, head, 1, store.MetadataRecordPageMaxBytes)
		if err != nil || !reflect.DeepEqual(after, journal) {
			t.Fatalf("refusal changed journal cursor or epoch: %+v %v", after, err)
		}
	}
	t.Run("warm", func(t *testing.T) {
		check(t, func(service *server) (any, error) {
			created, err := service.createRecurringOccurrence(t.Context(), workspace, sourceID, now)
			if created != nil || !errors.Is(err, store.ErrMetadataWorkBudget) {
				t.Fatalf("over-limit occurrence: created=%t err=%v", created != nil, err)
			}
			return created, err
		})
	})
	t.Run("reloaded-scheduler", func(t *testing.T) {
		if err := f.repository.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		check(t, func(service *server) (any, error) {
			if err := service.generateRecurringWorkspaceTick(t.Context(), workspace, now); err != nil {
				t.Fatal(err)
			}
			return nil, nil
		})
	})
}
