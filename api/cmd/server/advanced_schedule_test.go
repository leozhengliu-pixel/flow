package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func advancedScheduleNative(t *testing.T, source *store.SQLiteStore, workspace string) domain.Bootstrap {
	t.Helper()
	if !source.BoundedMetadataEnabled() {
		data, found := source.WorkspaceMetadataFields(workspace, "projects", "projectUpdates", "trash", "issueSlas", "slaEvents")
		if !found {
			t.Fatal("missing literal ticker output")
		}
		return data
	}
	read, found, err := source.BeginInstalledMetadataRead(t.Context(), workspace)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	defer read.Close()
	headers, found, err := source.BeginAdvancedScheduleRead(t.Context(), workspace)
	if err != nil || !found {
		t.Fatal("missing installed ticker headers", found, err)
	}
	defer headers.Close()
	data := headers.Data
	// Inspect the stored postimage through a spool. The duplicate fixture
	// can contain two 5 MiB bodies that the ticker never decodes.
	decodeField := func(name string, dst any) {
		t.Helper()
		spool, err := store.NewRecordSpool()
		if err != nil {
			t.Fatal(err)
		}
		defer spool.Close()
		if err := read.StreamFieldJSON(t.Context(), name, spool); err != nil {
			t.Fatal(err)
		}
		if _, err := spool.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if err := json.NewDecoder(spool).Decode(dst); err != nil {
			t.Fatal(err)
		}
	}
	var updates map[string][]struct {
		CreatedAt time.Time
		DueAt     *time.Time
		Missing   bool
	}
	decodeField("projectUpdates", &updates)
	data.ProjectUpdates = nil
	if updates != nil {
		data.ProjectUpdates = make(map[string][]domain.ProjectUpdate, len(updates))
	}
	for project, rows := range updates {
		if rows == nil {
			data.ProjectUpdates[project] = nil
			continue
		}
		projectUpdates := make([]domain.ProjectUpdate, len(rows))
		for i, row := range rows {
			projectUpdates[i] = domain.ProjectUpdate{CreatedAt: row.CreatedAt, DueAt: row.DueAt, Missing: row.Missing}
		}
		data.ProjectUpdates[project] = projectUpdates
	}
	decodeField("trash", &data.Trash)
	decodeField("issueSlas", &data.IssueSLAs)
	decodeField("slaEvents", &data.SLAEvents)
	return data
}

func advancedScheduleProjectSpools(t *testing.T, source *store.SQLiteStore, workspace string) map[string]*store.RecordSpool {
	t.Helper()
	result := map[string]*store.RecordSpool{}
	var literal domain.Bootstrap
	var read *store.InstalledMetadataRead
	if source.BoundedMetadataEnabled() {
		var found bool
		var err error
		read, found, err = source.BeginInstalledMetadataRead(t.Context(), workspace)
		if err != nil || !found {
			t.Fatal("missing installed project field source", found, err)
		}
		defer read.Close()
	} else {
		var found bool
		literal, found = source.WorkspaceMetadataFields(workspace, "projects", "projectUpdates")
		if !found {
			t.Fatal("missing literal project field source")
		}
	}
	for _, field := range []string{"projects", "projectUpdates"} {
		spool, err := store.NewRecordSpool()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := spool.Close(); err != nil {
				t.Error(err)
			}
		})
		if read != nil {
			err = read.StreamFieldJSON(t.Context(), field, spool)
			if err == nil {
				_, err = io.WriteString(spool, "\n")
			}
		} else if field == "projects" {
			err = json.NewEncoder(spool).Encode(literal.Projects)
		} else {
			err = json.NewEncoder(spool).Encode(literal.ProjectUpdates)
		}
		if err != nil {
			t.Fatal("stream complete native project field", field, err)
		}
		result[field] = spool
	}
	return result
}

func exactSpools(t *testing.T, field string, left, right *store.RecordSpool) {
	t.Helper()
	a, err := left.Stat()
	if err != nil {
		t.Fatal(err)
	}
	b, err := right.Stat()
	if err != nil || a.Size() != b.Size() {
		t.Fatal("complete native field byte lengths differ", field, a.Size(), b, err)
	}
	x, y := make([]byte, 32<<10), make([]byte, 32<<10)
	for offset := int64(0); offset < a.Size(); {
		count := int(min(int64(len(x)), a.Size()-offset))
		if _, err := left.ReadAt(x[:count], offset); err != nil {
			t.Fatal(err)
		}
		if _, err := right.ReadAt(y[:count], offset); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(x[:count], y[:count]) {
			t.Fatal("complete native field bytes differ", field, offset)
		}
		offset += int64(count)
	}
}

func metadataRows(t *testing.T, f notificationsFixture, workspace string) []any {
	t.Helper()
	rows := f.reader.query(t, `SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? ORDER BY field,record_key`, workspace)
	defer rows.Close()
	var result []any
	for rows.Next() {
		var field, key string
		var order int
		var raw json.RawMessage
		if err := rows.Scan(&field, &key, &order, &raw); err != nil {
			t.Fatal(err)
		}
		result = append(result, []any{field, key, order, raw})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func metadataRoot(t *testing.T, f notificationsFixture, workspace string) json.RawMessage {
	t.Helper()
	rows := f.reader.query(t, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace)
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("missing canonical workspace metadata root")
	}
	var raw json.RawMessage
	if err := rows.Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return raw
}

func advancedScheduleReloadSource(t *testing.T, f notificationsFixture, source *store.SQLiteStore) {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	f.reader.query(t, `SELECT 1 FROM workspace_states WHERE workspace_key=?`, workspace).Close()
	query := `UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind='metadata'`
	if f.reader.config.Driver == "postgres" || f.reader.config.Driver == "postgresql" {
		query = strings.Replace(query, "?", "$1", 1)
	}
	if _, err := f.reader.reader.ExecContext(t.Context(), query, workspace); err != nil {
		t.Fatal(err)
	}
	decodes := source.WorkspaceMetadataDecodes()
	if err := source.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal("advanced scheduler SQL source reload", err)
	}
	if !source.BoundedMetadataEnabled() && source.WorkspaceMetadataDecodes() <= decodes {
		t.Fatal("literal scheduler reload did not load its SQL source")
	}
	if source.BoundedMetadataEnabled() && source.WorkspaceMetadataDecodes() != decodes {
		t.Fatal("bounded scheduler reload fully hydrated workspace metadata")
	}
}

// Keep the scenario groups separate for shard scheduling. Large inline
// project updates exercise the installed and SQL-reloaded inputs separately.
func TestAdvancedScheduleTickerGolden(t *testing.T) {
	advancedScheduleTicker(t, []bool{false, true}, "missing", "cancelled", "missing-workspace")
}

func TestAdvancedScheduleTickerDueGolden(t *testing.T) {
	advancedScheduleTicker(t, []bool{false, true}, "due-soon", "current-archive", "inbox-off-noop", "expired-document", "member-reminder-fanout")
}

func TestAdvancedScheduleTickerSLAGolden(t *testing.T) {
	advancedScheduleTicker(t, []bool{false, true}, "sla-breach", "sla-paused", "sla-removed", "sla-subscriber-fanout",
		"sla-many-unique-rules", "sla-duplicate-winning-rules", "duplicate-updates")
}

func TestAdvancedScheduleTickerLargeMapGolden(t *testing.T) {
	advancedScheduleTicker(t, []bool{false, true}, "duplicate-large-map")
}

func TestAdvancedScheduleTickerLargeInlineWarmGolden(t *testing.T) {
	advancedScheduleTicker(t, []bool{false}, "duplicate-large-inline")
}

func TestAdvancedScheduleTickerLargeInlineReloadedGolden(t *testing.T) {
	advancedScheduleTicker(t, []bool{true}, "duplicate-large-inline")
}

func advancedScheduleTicker(t *testing.T, reloads []bool, scenarios ...string) {
	f := notificationsSetup(t)
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	workspace := f.data.Workspace.URLKey
	// Load directory defaults before capturing the seed for each case.
	advancedScheduleReloadSource(t, f, f.repository)
	baseline, found := f.repository.BootstrapFor(workspace)
	if !found || len(baseline.Issues) == 0 {
		t.Fatal("ticker fixture requires a stored issue")
	}
	anchor := time.Now().UTC().Truncate(time.Minute)
	if baseline.NotificationPreferences == nil {
		baseline.NotificationPreferences = map[string]domain.NotificationPreferences{}
	}
	// Give warm and reloaded inputs the same preference defaults and clock.
	for _, user := range baseline.Users {
		if _, found := baseline.NotificationPreferences[user.ID]; !found {
			preferences := defaultPreferences(user.ID)
			preferences.UpdatedAt = anchor
			baseline.NotificationPreferences[user.ID] = preferences
		}
	}
	saved, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	prefix := idgen.New("sw209-")
	type scenario struct {
		name string
	}
	for _, name := range scenarios {
		test := scenario{name}
		for _, reload := range reloads {
			type actorCase struct {
				name string
				user domain.User
				key  *domain.APIKey
			}
			var actors []actorCase
			for _, principal := range f.principals {
				actors = append(actors, actorCase{name: principal.name + "/session", user: principal.user})
				if test.name == "missing" || test.name == "sla-breach" {
					for _, credential := range []struct {
						name string
						key  domain.APIKey
					}{
						{"unrestricted", domain.APIKey{ID: "sw209-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "all"}},
						{"selected-empty", domain.APIKey{ID: "sw209-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{}}},
						{"selected-set", domain.APIKey{ID: "sw209-key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}},
					} {
						key := credential.key
						actors = append(actors, actorCase{name: principal.name + "/" + credential.name, user: principal.user, key: &key})
					}
				}
			}
			for principalIndex, principal := range actors {
				combinedGate := test.name == "duplicate-large-map" || test.name == "duplicate-large-inline"
				if combinedGate && principalIndex != 0 {
					continue
				}
				// Body peak proof is independent of actor permissions; the
				// ordinary table still runs every inherited/key actor case.
				sizes := []int{32}
				if principalIndex == 0 && (test.name == "missing" || test.name == "due-soon" || combinedGate) {
					sizes = append(sizes, 5<<20)
				}
				smallPeak := 0
				for _, bodyBytes := range sizes {
					t.Run(fmt.Sprintf("%s/reload=%t/%s/body=%d", test.name, reload, principal.name, bodyBytes), func(t *testing.T) {
						source := f.repository
						for _, target := range []*store.SQLiteStore{f.repository, f.probe} {
							target.SetWebhookSink(nil)
							target.SetRealtimeSink(nil)
						}
						err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw209_seed", "", nil, func(data *domain.Bootstrap) error {
							// Replace the state: unmarshalling into it would merge maps
							// and keep an earlier case's rows (its 5 MiB project updates
							// stayed in every later case's metadata root).
							var restored domain.Bootstrap
							if err := json.Unmarshal(saved, &restored); err != nil {
								return err
							}
							*data = restored
							for index := range data.Projects {
								data.Projects[index].UpdateCadence, data.Projects[index].UpdateSchedule = "none", nil
							}
							project := domain.Project{ID: prefix + "project", Name: "Advanced schedule", Description: strings.Repeat("p", bodyBytes),
								CreatedAt: anchor.Add(-72 * time.Hour), UpdateCadence: "default", Health: "onTrack",
								Lead: &data.Viewer, MemberIDs: []string{data.Viewer.ID}, Status: domain.ProjectStatus{Type: "started"}}
							if test.name == "duplicate-large-inline" {
								project.ID = prefix + strings.Repeat("p", 192-len(prefix))
							}
							if test.name == "member-reminder-fanout" {
								project.MemberIDs = nil
								for _, recipient := range f.principals {
									project.MemberIDs = append(project.MemberIDs, recipient.user.ID, recipient.user.ID)
								}
							}
							if test.name == "due-soon" {
								project.CreatedAt = anchor.Add(-12 * time.Hour)
							}
							if test.name == "current-archive" {
								project.CreatedAt = anchor
							}
							if test.name == "inbox-off-noop" {
								project.Health = "noUpdate"
								preferences := defaultPreferences(data.Viewer.ID)
								preferences.UpdatedAt = anchor
								preferences.Inbox.Enabled = false
								data.NotificationPreferences[data.Viewer.ID] = preferences
							}
							data.Projects = append(data.Projects, project)
							data.Settings["projectUpdates"] = map[string]any{"cadenceDays": 1, "reminders": true, "missingNotifications": true}
							data.Settings["sla"] = map[string]any{"enabled": strings.HasPrefix(test.name, "sla-")}
							update := domain.ProjectUpdate{ID: prefix + "update", ProjectID: project.ID, Body: strings.Repeat("u", bodyBytes),
								CreatedAt: project.CreatedAt, User: data.Viewer}
							data.ProjectUpdates[project.ID] = []domain.ProjectUpdate{update}
							if test.name == "duplicate-updates" || combinedGate {
								data.ProjectUpdates[project.ID] = append(data.ProjectUpdates[project.ID], update)
							}
							if test.name == "current-archive" {
								data.Notifications = append(data.Notifications, domain.Notification{ID: prefix + "reminder", RecipientID: data.Viewer.ID,
									ProjectID: project.ID, Type: "projectUpdateReminder", Actor: data.Viewer, CreatedAt: anchor.Add(-time.Hour), UpdatedAt: anchor.Add(-time.Hour)})
							}
							if test.name == "inbox-off-noop" {
								due := project.CreatedAt.AddDate(0, 0, 1)
								data.ProjectUpdates[project.ID][0].DueAt, data.ProjectUpdates[project.ID][0].Missing = &due, true
							}
							if test.name == "expired-document" {
								payload, _ := json.Marshal(domain.Document{ID: prefix + "document", CollaborationID: prefix + "generation"})
								data.Trash = append(data.Trash, domain.TrashEntry{ID: prefix + "trash", ResourceType: "document",
									ResourceID: prefix + "document", Payload: payload, DeletedAt: anchor.Add(-90 * 24 * time.Hour), ExpiresAt: anchor.Add(-time.Hour)})
								data.Comments[prefix+"document"] = []domain.Comment{{ID: prefix + "comment", Body: "Expired thread", User: data.Viewer}}
							}
							if strings.HasPrefix(test.name, "sla-") {
								if test.name == "sla-subscriber-fanout" {
									data.Issues[0].SubscriberIDs = nil
									for _, recipient := range f.principals {
										data.Issues[0].SubscriberIDs = append(data.Issues[0].SubscriberIDs, recipient.user.ID, recipient.user.ID)
									}
								}
								issue := data.Issues[0]
								rule := domain.SLARule{ID: prefix + "rule", Enabled: true, TeamIDs: []string{issue.Team.ID}, TargetMinutes: 60}
								if test.name == "sla-paused" {
									rule.PauseStatuses = []string{issue.State.ID}
								}
								if test.name == "sla-removed" {
									rule.Enabled = false
								}
								data.SLARules = []domain.SLARule{rule}
								if test.name == "sla-many-unique-rules" {
									for index := range 64 {
										other := rule
										other.ID = fmt.Sprintf("%sother-rule-%d", prefix, index)
										data.SLARules = append(data.SLARules, other)
									}
								}
								if test.name == "sla-duplicate-winning-rules" {
									paused := rule
									paused.PauseStatuses = []string{issue.State.ID}
									data.SLARules = append(data.SLARules, paused, rule)
								}
								data.IssueSLAs = []domain.IssueSLA{{ID: prefix + "sla", IssueID: issue.ID, RuleID: rule.ID,
									Status: "active", DueAt: anchor.Add(-2 * time.Hour), StartedAt: anchor.Add(-3 * time.Hour)}}
							}
							return nil
						})
						if err != nil {
							t.Fatal(err)
						}
						if combinedGate {
							rows := f.reader.query(t, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace)
							if !rows.Next() {
								rows.Close()
								t.Fatal("combined duplicate gate lost seeded root")
							}
							var raw []byte
							if err := rows.Scan(&raw); err != nil {
								rows.Close()
								t.Fatal(err)
							}
							if err := rows.Err(); err != nil {
								rows.Close()
								t.Fatal(err)
							}
							rows.Close()
							var root map[string]json.RawMessage
							if err := json.Unmarshal(raw, &root); err != nil {
								t.Fatal(err)
							}
							var manifest map[string]string
							if err := json.Unmarshal(root["_flowCollections"], &manifest); err != nil {
								t.Fatal(err)
							}
							want := "map"
							if test.name == "duplicate-large-inline" {
								want = ""
							}
							if manifest["projectUpdates"] != want {
								t.Fatal("combined duplicate fixture has wrong canonical shape", manifest["projectUpdates"], want)
							}
						}
						if reload {
							advancedScheduleReloadSource(t, f, source)
						}
						before := discussionWriteSql(t, f)
						metadataBefore := metadataRows(t, f, workspace)
						rootBefore := metadataRoot(t, f, workspace)
						head, err := source.WorkspaceChangeHead(t.Context(), workspace)
						if err != nil {
							t.Fatal(err)
						}
						got := discussionWriteOutcome{}
						source.SetWebhookSink(func(_ string, event domain.DomainEvent) { got.Events = append(got.Events, event) })
						captureRealtime := func(_ string, event domain.RealtimeEvent) {
							raw, err := json.Marshal(event)
							if err != nil {
								t.Error(err)
							}
							got.Realtime = append(got.Realtime, json.RawMessage(raw))
						}
						source.SetRealtimeSink(captureRealtime)
						if source != f.repository {
							f.repository.SetRealtimeSink(captureRealtime)
						}
						peak, statements, writes := 0, 0, 0
						ctx := f.literalRequest(principal.user, principal.key, nil).Context()
						ctx = store.WithSQLStatementObserver(ctx, func(query string) {
							statements++
							peak = max(peak, source.MetadataWorkUsedForTesting())
							lower := strings.ToLower(strings.TrimSpace(query))
							if (strings.HasPrefix(lower, "insert") || strings.HasPrefix(lower, "update") || strings.HasPrefix(lower, "delete")) &&
								(strings.Contains(lower, "issue_records") || strings.Contains(lower, "workspace_metadata_records") || strings.Contains(lower, "workspace_content_records")) {
								writes++
							}
						})
						if test.name == "cancelled" {
							var cancel context.CancelFunc
							ctx, cancel = context.WithCancel(ctx)
							cancel()
						}
						key := workspace
						if test.name == "missing-workspace" {
							key = prefix + "missing"
						}
						svc := &server{store: source, uploadPath: t.TempDir()}
						err = svc.maintainAdvancedSchedulesAt(ctx, key, anchor)
						if test.name == "cancelled" {
							if !errors.Is(err, context.Canceled) {
								t.Fatalf("canceled ticker returned %v", err)
							}
						} else if err != nil {
							t.Fatal("advance schedules", err)
						}
						if test.name == "expired-document" {
							if count, err := svc.purgeExpiredTrash(ctx, key, anchor); count != 1 || err != nil {
								t.Fatalf("storage sweep purged %d trash entries: %v", count, err)
							}
						}
						source.SetWebhookSink(nil)
						source.SetRealtimeSink(nil)
						f.repository.SetRealtimeSink(nil)
						if source.MetadataWorkUsedForTesting() != 0 {
							t.Fatal("ticker leaked operation ownership", source.MetadataWorkUsedForTesting())
						}
						got.Rows = discussionWriteSql(t, f)
						native := advancedScheduleNative(t, source, workspace)
						if combinedGate {
							projectID := prefix + "project"
							if test.name == "duplicate-large-inline" {
								projectID = prefix + strings.Repeat("p", 192-len(prefix))
							}
							var selected *domain.Project
							for index := range native.Projects {
								if native.Projects[index].ID == projectID {
									selected = &native.Projects[index]
									break
								}
							}
							updates := native.ProjectUpdates[projectID]
							if selected == nil || selected.Health != "noUpdate" || len(updates) != 2 ||
								updates[0].DueAt == nil || !updates[0].Missing || updates[1].DueAt != nil || updates[1].Missing {
								t.Fatal("combined duplicate gate lost occurrence order or Health/DueAt/Missing mutation")
							}
							if !source.BoundedMetadataEnabled() && (len(selected.Description) != bodyBytes ||
								len(updates[0].Body) != bodyBytes || len(updates[1].Body) != bodyBytes) {
								t.Fatal("combined duplicate gate has wrong literal body lengths")
							}
						}
						noMutation := test.name == "inbox-off-noop" || test.name == "cancelled" || test.name == "missing-workspace"
						changes, err := source.WorkspaceChanges(t.Context(), f.data.Workspace.ID, head, 100)
						if err != nil || changes.HasMore || changes.ResyncRequired {
							t.Fatal("ticker change replay failed", err)
						}
						if noMutation {
							if len(got.Events)+len(got.Realtime)+len(changes.Records) != 0 || !reflect.DeepEqual(before, got.Rows) ||
								!reflect.DeepEqual(metadataBefore, metadataRows(t, f, workspace)) || !bytes.Equal(rootBefore, metadataRoot(t, f, workspace)) {
								t.Fatal("no-op ticker changed SQL rows or published")
							}
						} else {
							checkAdvancedScheduleCommit(t, f, got, changes, native, test.name, prefix, anchor)
						}
						if combinedGate {
							installed := advancedScheduleProjectSpools(t, source, workspace)
							advancedScheduleReloadSource(t, f, source)
							reopened := advancedScheduleProjectSpools(t, source, workspace)
							for _, field := range []string{"projects", "projectUpdates"} {
								exactSpools(t, field, installed[field], reopened[field])
							}
						}
						if source.BoundedMetadataEnabled() {
							if smallPeak == 0 {
								smallPeak = peak
							}
							if peak > smallPeak+(2<<20) {
								t.Fatal("immutable project/update bodies changed ticker peak", smallPeak, peak)
							}
						}
						t.Logf("bounded=%t SQL=%d record_writes=%d peak_work=%d body_bytes=%d",
							source.BoundedMetadataEnabled(), statements, writes, peak, bodyBytes)
					})
				}
			}
		}
	}
}

func checkAdvancedScheduleCommit(t *testing.T, f notificationsFixture, got discussionWriteOutcome, changes store.ChangePage, native domain.Bootstrap, scenario, prefix string, at time.Time) {
	t.Helper()
	wantCommits := 1
	if scenario == "expired-document" {
		wantCommits++ // The storage sweep commits separately from the delivery sweep.
	}
	if len(got.Events) != wantCommits || len(changes.Records) != wantCommits {
		t.Fatalf("ticker published %d and replayed %d commits, want %d", len(got.Events), len(changes.Records), wantCommits)
	}
	for i, hook := range got.Events {
		change := changes.Records[i]
		if hook.Type != "schedules.maintained" || hook.AggregateID != "advanced_schedules" ||
			change.Seq != changes.Head-int64(wantCommits-i-1) || change.Event.ID != hook.ID ||
			change.Event.Type != hook.Type || change.Event.AggregateID != hook.AggregateID ||
			!reflect.DeepEqual(notificationsJSON(t, change.Event.Payload), notificationsJSON(t, hook.Payload)) {
			t.Fatal("ticker replay differs from its webhook event", i)
		}
	}
	var realtime []domain.RealtimeEvent
	for _, raw := range got.Realtime {
		var event domain.RealtimeEvent
		if err := json.Unmarshal(raw.(json.RawMessage), &event); err != nil {
			t.Fatal(err)
		}
		realtime = append(realtime, event)
	}
	if len(realtime) < wantCommits {
		t.Fatal("ticker realtime is missing committed schedule events")
	}
	noticeCount := len(realtime) - wantCommits
	for i, event := range realtime[noticeCount:] {
		if event.ID != got.Events[i].ID || event.Type != got.Events[i].Type {
			t.Fatal("ticker realtime did not end with its committed schedule events", i)
		}
	}
	for _, event := range realtime[:noticeCount] {
		if event.Type != "notification.created" || !slices.ContainsFunc(got.Rows.Content, func(row discussionWriteContent) bool {
			return row.Kind == "notification" && row.ID == event.AggregateID
		}) {
			t.Fatal("ticker published a notice without its notification row", event.Type, event.AggregateID)
		}
	}
	projectID := prefix + "project"
	if scenario == "duplicate-large-inline" {
		projectID = prefix + strings.Repeat("p", 192-len(prefix))
	}
	index := slices.IndexFunc(native.Projects, func(project domain.Project) bool { return project.ID == projectID })
	updates := native.ProjectUpdates[projectID]
	if index < 0 || len(updates) == 0 || updates[0].DueAt == nil || !updates[0].DueAt.Equal(updates[0].CreatedAt.Add(24*time.Hour)) {
		t.Fatal("first project update lost its due date")
	}
	missing := scenario != "due-soon" && scenario != "current-archive"
	if updates[0].Missing != missing || (native.Projects[index].Health == "noUpdate") != missing {
		t.Fatal("project and first update disagree with the schedule")
	}
	if strings.HasPrefix(scenario, "sla-") {
		want := "breached"
		wantEvents := []string{"breached"}
		switch scenario {
		case "sla-paused":
			want, wantEvents = "paused", []string{"paused"}
		case "sla-removed":
			want, wantEvents = "removed", nil
		case "sla-duplicate-winning-rules":
			// The final rule resumes the SLA. It stays breached, with
			// the original breach timestamp and no duplicate event.
			wantEvents = []string{"breached", "paused", "resumed"}
		}
		index := slices.IndexFunc(native.IssueSLAs, func(sla domain.IssueSLA) bool { return sla.ID == prefix+"sla" })
		if index < 0 || native.IssueSLAs[index].Status != want {
			status := "missing"
			if index >= 0 {
				status = native.IssueSLAs[index].Status
			}
			t.Fatalf("stored SLA status = %s, want %s", status, want)
		}
		sla := native.IssueSLAs[index]
		var events []string
		for _, event := range native.SLAEvents {
			if event.SLAID == sla.ID {
				if event.IssueID != sla.IssueID || !event.CreatedAt.Equal(at) {
					t.Fatal("SLA event lost its issue or tick timestamp", event.Type)
				}
				events = append(events, event.Type)
			}
		}
		if !slices.Equal(events, wantEvents) {
			t.Fatalf("SLA events = %v, want %v", events, wantEvents)
		}
		if scenario == "sla-duplicate-winning-rules" && (sla.PausedAt != nil || sla.BreachedAt == nil || !sla.BreachedAt.Equal(at)) {
			t.Fatal("resumed SLA lost its breach timestamp or stayed paused")
		}
		if scenario == "sla-subscriber-fanout" {
			checkSLASubscriberFanout(t, f, got.Rows.Content, sla, got.Events[0].ActorID)
		}
	}
	recipients := map[string]bool{}
	for _, row := range got.Rows.Content {
		if scenario == "expired-document" && row.Kind == "comment" && row.Resource == prefix+"document" {
			t.Fatal("expired document retained its discussion row")
		}
		if row.Kind != "notification" || row.Resource != projectID {
			continue
		}
		var item domain.Notification
		if err := json.Unmarshal(row.Data, &item); err != nil {
			t.Fatal(err)
		}
		if scenario == "current-archive" {
			if item.ID != prefix+"reminder" || item.ArchivedAt == nil || !item.ArchivedAt.Equal(at) || item.ReadAt == nil || !item.ReadAt.Equal(at) {
				t.Fatal("current update did not archive the reminder")
			}
		} else if item.OccurrenceCount != 1 || item.ArchivedAt != nil {
			t.Fatal("reminder was duplicated or archived")
		}
		if recipients[item.RecipientID] {
			t.Fatal("project reminder fan-out includes the same recipient twice")
		}
		recipients[item.RecipientID] = true
	}
	if scenario == "member-reminder-fanout" {
		for _, principal := range f.principals {
			if !recipients[principal.user.ID] {
				t.Fatal("missing project reminder for", principal.name)
			}
		}
	}
	if scenario == "expired-document" && slices.ContainsFunc(native.Trash, func(item domain.TrashEntry) bool { return item.ID == prefix+"trash" }) {
		t.Fatal("expired document retained its trash entry")
	}
	rows := f.reader.query(t, `SELECT id,kind,data FROM post_commit_jobs WHERE workspace_key=? ORDER BY id`, f.data.Workspace.URLKey)
	defer rows.Close()
	count := 0
	for rows.Next() {
		var id, kind string
		var raw []byte
		if err := rows.Scan(&id, &kind, &raw); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(got.Events, func(event domain.DomainEvent) bool { return strings.HasPrefix(id, event.ID+"_") }) {
			continue
		}
		var job store.PostCommitJob
		if err := json.Unmarshal(raw, &job); err != nil || id != got.Events[wantCommits-1].ID+"_0000" || kind != store.PostCommitDiscard || !slices.Equal(job.IDs, []string{prefix + "document", prefix + "generation"}) {
			t.Fatal("incorrect scheduled outbox job", id, kind, job.IDs, err)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if count != 0 && scenario != "expired-document" || count != 1 && scenario == "expired-document" {
		t.Fatal("incorrect number of scheduled outbox jobs", count)
	}
}

func checkSLASubscriberFanout(t *testing.T, f notificationsFixture, rows []discussionWriteContent, sla domain.IssueSLA, actor string) {
	t.Helper()
	var activityID string
	var activities []string
	for _, row := range rows {
		if row.Kind != "activity" {
			continue
		}
		var activity domain.ActivityEvent
		if err := json.Unmarshal(row.Data, &activity); err != nil {
			t.Fatal(err)
		}
		activities = append(activities, row.Resource+"/"+activity.Type)
		if row.Resource != sla.IssueID {
			continue
		}
		if activity.Type == "issue.sla_breached" && activity.Metadata["slaId"] == sla.ID {
			if activityID != "" || activity.Actor.ID != actor {
				t.Fatal("duplicate or misattributed SLA breach activity")
			}
			activityID = activity.ID
		}
	}
	if activityID == "" {
		t.Fatalf("SLA breach activity for issue %q missing from %v", sla.IssueID, activities)
	}
	want := map[string]bool{}
	denied := 0
	for _, principal := range f.principals {
		id := principal.user.ID
		if id == actor {
			continue
		}
		status := authRequestStatus(t, f.principalClients[id], http.MethodGet, f.host.URL+"/api/issue-records/"+sla.IssueID, nil, f.data.Workspace.URLKey)
		switch status {
		case http.StatusOK:
			want[id] = true
		case http.StatusNotFound:
			denied++
		default:
			t.Fatalf("GET issue as %s returned %d", principal.name, status)
		}
	}
	if len(want) == 0 || denied == 0 {
		t.Fatal("SLA fanout needs subscribers with and without issue access besides the actor")
	}
	for _, row := range rows {
		if row.Kind != "notification" {
			continue
		}
		var notice domain.Notification
		if err := json.Unmarshal(row.Data, &notice); err != nil {
			t.Fatal(err)
		}
		if notice.ActivityID == activityID {
			if row.Resource != sla.IssueID || row.Owner != notice.RecipientID || !want[notice.RecipientID] ||
				notice.Category != "subscriptions" || notice.OccurrenceCount != 1 {
				t.Fatal("unexpected or duplicate SLA breach notification", notice.RecipientID)
			}
			delete(want, notice.RecipientID)
		}
	}
	if len(want) != 0 {
		t.Fatal("missing SLA breach notifications", want)
	}
}
