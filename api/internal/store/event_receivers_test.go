package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func receiverWebhook(id string, enabled bool) domain.Webhook {
	return domain.Webhook{ID: id, URL: "https://example.test/" + id, Enabled: enabled, ResourceTypes: []string{"Comment"}}
}

func receiverSlack(status string) []domain.IntegrationConnection {
	return []domain.IntegrationConnection{{ID: "connection", Provider: "slack", Status: status, OAuthAuthorized: true}}
}

func receiverLoop(id string, enabled bool) domain.Loop {
	return domain.Loop{ID: id, Enabled: enabled, Status: "published", TriggerType: "issue"}
}

// A replica that is behind, and stays behind, routes an event to the receivers
// SQL has: one just added is reached, and a disabled or removed one is not.
func TestEventReceiversOnReplicaBehind(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	hook, slack, loop := receiverWebhook, receiverSlack, receiverLoop
	write := func(change func(*domain.Bootstrap)) {
		t.Helper()
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "event receivers"), ws, "test.event_receivers", "", nil, func(data *domain.Bootstrap) error {
			change(data)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	app := func(id string, enabled bool) domain.Webhook {
		item := hook(id, enabled)
		item.ManagedBy, item.ApplicationClientID, item.AuditLog = "application", "client-"+id, true
		item.ResourceTypes = []string{"app_user_notifications"}
		return item
	}
	channel := func(data *domain.Bootstrap, id string) {
		settings := data.TeamSettings[team]
		settings.TeamID, settings.SlackChannelID, settings.SlackNotifications = team, id, map[string]bool{"commentCreated": true}
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[team] = settings
	}
	write(func(data *domain.Bootstrap) {
		data.Webhooks = []domain.Webhook{hook("disabled-later", true), hook("removed-later", true), hook("kept", true), app("app-disabled-later", true)}
		data.Loops = []domain.Loop{loop("loop-disabled-later", true), loop("loop-removed-later", true)}
		channel(data, "old-channel")
	})
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	installed := view.metadataResidency.logical[ws]

	type receivers struct {
		Webhooks, Loops []string
		Assignments     []string
		Slack           bool
		Actor           string
		Channel         string
	}
	statements := 0
	read := func() (result receivers) {
		t.Helper()
		statements = 0
		ctx := WithSQLStatementObserver(t.Context(), func(string) { statements++ })
		// Another writer holds the process lock: nothing here may need it.
		view.writeMu.Lock()
		defer view.writeMu.Unlock()
		webhooks, _, err := view.BeginWebhookDeliveryRead(ctx, ws, true)
		if err != nil {
			t.Fatal(err)
		}
		defer webhooks.Close()
		for _, item := range webhooks.Data.Webhooks {
			result.Webhooks = append(result.Webhooks, item.ID)
		}
		actor, _, err := view.BeginWebhookDeliveryRead(ctx, ws, false)
		if err != nil {
			t.Fatal(err)
		}
		defer actor.Close()
		if err := actor.LoadUsers(ctx, "actor", "", false); err != nil {
			t.Fatal(err)
		}
		for _, user := range actor.Data.Users {
			result.Actor += user.Name + "/" + user.JobTitle
		}
		// The minute sweep keeps the installed copy. An event does not.
		routed, done := view.WithEventReceivers(ctx, EventReach{Webhooks: true}, false)
		defer done()
		apps, _, err := view.BeginApplicationWebhookSweepRead(routed, ws, "app_user_notifications")
		if err != nil {
			t.Fatal(err)
		}
		defer apps.Close()
		for _, item := range apps.Data.Webhooks {
			result.Assignments = append(result.Assignments, item.ID)
		}
		loops, _, err := view.BeginLoopScheduleRead(ctx, ws, "event")
		if err != nil {
			t.Fatal(err)
		}
		defer loops.Close()
		for _, item := range loops.Data.Loops {
			result.Loops = append(result.Loops, item.ID)
		}
		probe, _, err := view.BeginLoopScheduleRead(ctx, ws, "event-probe")
		if err != nil {
			t.Fatal(err)
		}
		defer probe.Close()
		if probe.HasLoops != (len(result.Loops) != 0) {
			t.Fatalf("probe=%v loops=%v", probe.HasLoops, result.Loops)
		}
		chat, _, err := view.BeginSlackNotificationRead(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer chat.Close()
		result.Slack = len(chat.Data.IntegrationConnections) == 1
		if err := chat.LoadTeams(ctx, []SlackNotificationTeam{{TeamID: team, Key: "commentCreated"}}); err != nil {
			t.Fatal(err)
		}
		result.Channel = chat.Data.TeamSettings[team].SlackChannelID
		return result
	}
	expect := func(label string, want receivers) {
		t.Helper()
		if got := read(); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: %+v, want %+v", label, got, want)
		}
		if view.metadataResidency.logical[ws] != installed {
			t.Fatalf("%s: routing replaced the installed image", label)
		}
		t.Logf("%s: %d statements", label, statements)
	}
	expect("current", receivers{Webhooks: []string{"disabled-later", "removed-later", "kept"}, Loops: []string{"loop-disabled-later", "loop-removed-later"}, Assignments: []string{"app-disabled-later"}, Channel: "old-channel"})
	write(func(data *domain.Bootstrap) {
		data.Webhooks = []domain.Webhook{hook("disabled-later", false), hook("kept", true), hook("added", true), app("app-disabled-later", false), app("app-added", true)}
		data.Loops = []domain.Loop{loop("loop-disabled-later", false), loop("loop-added", true)}
		data.IntegrationConnections = slack("connected")
		data.Users = append(data.Users, domain.User{ID: "actor", Name: "Joined elsewhere", JobTitle: "Not sent", Active: true})
		channel(data, "new-channel")
	})
	expect("added, disabled and removed", receivers{Webhooks: []string{"kept", "added"}, Loops: []string{"loop-added"}, Assignments: []string{"app-added"}, Slack: true, Actor: "Joined elsewhere/", Channel: "new-channel"})
	write(func(data *domain.Bootstrap) {
		data.Webhooks, data.Loops, data.IntegrationConnections = nil, nil, slack("disconnected")
	})
	expect("all gone", receivers{Actor: "Joined elsewhere/", Channel: "new-channel"})
}

// eventReceiverFixture is a server whose installed copy stays behind.
type eventReceiverFixture struct {
	scaleFixture
	view     *SQLiteStore
	ws, team string
}

func newEventReceiverFixture(t *testing.T) *eventReceiverFixture {
	t.Helper()
	f := journalScaleDatabase(t)
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	ws := f.data.Workspace.URLKey
	return &eventReceiverFixture{f, coldIncrementalReloadedView(t, f, ws), ws, f.data.Teams[0].ID}
}

func (f *eventReceiverFixture) write(t *testing.T, change func(*domain.Bootstrap)) {
	t.Helper()
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "event receivers"), f.ws, "test.event_receivers", "", nil, func(data *domain.Bootstrap) error {
		change(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type routedReceivers struct {
	webhooks, loops, teams, states, statements int
	channel, actor                             string
}

func (f *eventReceiverFixture) route(t *testing.T) routedReceivers {
	t.Helper()
	result, err := f.attempt(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// attempt makes the reads one comment event causes, in dispatch order.
func (f *eventReceiverFixture) attempt(ctx context.Context, last bool, event ...domain.DomainEvent) (result routedReceivers, err error) {
	ctx = WithSQLStatementObserver(ctx, func(string) { result.statements++ })
	ctx, done := f.view.WithEventReceivers(ctx, EventReach{Webhooks: true, Slack: true, Loops: true}, last, event...)
	defer done()
	webhooks, _, err := f.view.BeginWebhookDeliveryRead(ctx, f.ws, true)
	if err != nil {
		return result, err
	}
	defer webhooks.Close()
	if result.webhooks = len(webhooks.Data.Webhooks); result.webhooks != 0 {
		if err := webhooks.LoadUsers(ctx, "actor", "", false); err != nil {
			return result, err
		}
		for _, user := range webhooks.Data.Users {
			result.actor += user.Name
		}
	}
	for range 2 {
		chat, _, err := f.view.BeginSlackNotificationRead(ctx, f.ws)
		if err != nil {
			return result, err
		}
		defer chat.Close()
		if len(chat.Data.IntegrationConnections) == 0 {
			break
		}
		if err := chat.LoadTeams(ctx, []SlackNotificationTeam{{TeamID: f.team, Key: "commentCreated"}}); err != nil {
			return result, err
		}
		result.channel = chat.Data.TeamSettings[f.team].SlackChannelID
	}
	for _, mode := range []string{"event-probe", "event"} {
		loops, _, err := f.view.BeginLoopScheduleRead(ctx, f.ws, mode)
		if err != nil {
			return result, err
		}
		defer loops.Close()
		if !loops.HasLoops {
			break
		}
		if mode == "event" {
			result.loops = len(loops.Data.Loops)
			for name, count := range map[string]*int{"teams": &result.teams, "states": &result.states} {
				if err := loops.field(name).Children(ctx, func(reflect.Value, metadataLogicalNode) error {
					*count++
					return nil
				}); err != nil {
					return result, err
				}
			}
		}
	}
	return result, nil
}

// Routing an event on a copy that is behind takes the same number of
// statements however many receivers, teams and states there are, and none for
// settings that no receiver uses.
func TestEventReceiversStatementsStayConstant(t *testing.T) {
	f := newEventReceiverFixture(t)
	if got := f.route(t); got.statements != 1 {
		t.Fatalf("current copy: %+v", got)
	}
	teams, states := len(f.data.Teams), len(f.data.States)
	f.write(t, func(data *domain.Bootstrap) { data.Workspace.Name += " renamed" })
	if got := f.route(t); got != (routedReceivers{statements: 3}) {
		t.Fatalf("no receivers: %+v", got)
	}
	added := 0
	for _, count := range []int{1, 200} {
		f.write(t, func(data *domain.Bootstrap) {
			if data.TeamSettings == nil {
				data.TeamSettings = map[string]domain.TeamSettings{}
			}
			settings := data.TeamSettings[f.team]
			settings.TeamID, settings.SlackChannelID, settings.SlackNotifications = f.team, "channel", map[string]bool{"commentCreated": true}
			data.TeamSettings[f.team] = settings
			data.IntegrationConnections = receiverSlack("connected")
			if added == 0 {
				data.Users = append(data.Users, domain.User{ID: "actor", Name: "Joined elsewhere", Active: true})
			}
			for ; added < count; added++ {
				id := fmt.Sprintf("receiver-%03d", added)
				data.Webhooks = append(data.Webhooks, receiverWebhook(id, true))
				data.Loops = append(data.Loops, receiverLoop(id, true))
				data.Teams = append(data.Teams, domain.Team{ID: id, Name: id, Key: fmt.Sprintf("R%03d", added)})
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id}
				data.States = append(data.States, domain.WorkflowState{ID: id, TeamID: id, Name: id, Type: "unstarted"})
			}
		})
		want := routedReceivers{webhooks: count, loops: count, teams: teams + count, states: states + count, statements: 5, channel: "channel", actor: "Joined elsewhere"}
		if got := f.route(t); got != want {
			t.Fatalf("%d receivers: %+v, want %+v", count, got, want)
		}
	}
}

// Other work holding the budget refuses the routing of an event at once,
// instead of hiding a receiver the installed copy does not have. The next
// attempt, after the work ends, finds it.
func TestEventReceiversRefusedWithoutWorkRoom(t *testing.T) {
	f := newEventReceiverFixture(t)
	f.write(t, func(data *domain.Bootstrap) {
		data.Webhooks = []domain.Webhook{receiverWebhook("added", true)}
		data.Loops = []domain.Loop{receiverLoop("added", true)}
		data.IntegrationConnections = receiverSlack("connected")
		data.Users = append(data.Users, domain.User{ID: "actor", Name: "Joined elsewhere", Active: true})
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		settings := data.TeamSettings[f.team]
		settings.TeamID, settings.SlackChannelID, settings.SlackNotifications = f.team, "added", map[string]bool{"commentCreated": true}
		data.TeamSettings[f.team] = settings
	})
	// With no room the installed read is refused; with 1 MiB only the
	// receiver read is.
	for _, room := range []int{0, 1 << 20} {
		release, err := f.view.HoldMetadataReadWorkForTesting(f.view.MetadataWorkReadRoomForTesting() - room)
		if err != nil {
			t.Fatal(err)
		}
		held := f.view.metadataResidency.work.used
		ctx, demand := f.view.WithMetadataReadDemand(t.Context())
		if got, err := f.attempt(ctx, false); !MetadataWorkContended(err) {
			t.Fatalf("room %d: %+v err=%v", room, got, err)
		}
		if used := f.view.metadataResidency.work.used; used != held {
			t.Fatalf("room %d: the refused attempt holds %d bytes", room, used-held)
		}
		if room != 0 {
			// The final attempt reports the refusal too.
			if got, err := f.attempt(ctx, true); !MetadataWorkContended(err) || got.webhooks != 0 {
				t.Fatalf("last attempt: %+v err=%v", got, err)
			}
		}
		time.AfterFunc(20*time.Millisecond, release)
		if !f.view.AwaitMetadataRead(t.Context(), demand, time.Now().Add(20*time.Second)) {
			t.Fatalf("room %d: no room after the work ended", room)
		}
		got := f.route(t)
		if got.webhooks != 1 || got.loops != 1 || got.channel != "added" || got.actor != "Joined elsewhere" {
			t.Fatalf("room %d: %+v", room, got)
		}
		if used := f.view.metadataResidency.work.used; used != 0 {
			t.Fatalf("room %d: %d bytes of work left", room, used)
		}
	}
}

// Count a certified read by the actual retained source, independently of
// which webhooks pass delivery filtering.
func TestEventReceiversEmptyWebhooks(t *testing.T) {
	f := newEventReceiverFixture(t)
	installed := f.view.metadataResidency.logical[f.ws]
	certified, recovered := 0, 0
	check := func(view *SQLiteStore, wantCertified bool, ids ...string) {
		t.Helper()
		ctx, done := view.WithEventReceivers(t.Context(), EventReach{Webhooks: true}, false)
		defer func() {
			if err := done(); err != nil {
				t.Error(err)
			}
		}()
		read, found, err := view.BeginWebhookDeliveryRead(ctx, f.ws, true)
		if err != nil || !found {
			t.Fatal(found, err)
		}
		defer read.Close()
		r := view.sharedEventReceivers(ctx)
		if r.current || r.source == nil || f.view.metadataResidency.logical[f.ws] != installed {
			t.Fatal("expected a shared read on the original, behind copy")
		}
		short := r.source == view.metadataResidency.logical[f.ws]
		if short {
			certified++
			if err := read.LoadUsers(ctx, "peer-user", "", false); err != nil || len(read.Data.Users) != 1 || read.Data.Users[0].Name != "Peer" {
				t.Error("expected current actor information", err)
			}
			if r.names["users"] || r.names["workspace"] {
				t.Fatal("certified more than webhooks")
			}
		} else {
			recovered++
		}
		var got []string
		for _, h := range read.Data.Webhooks {
			got = append(got, h.ID)
		}
		if short != wantCertified || !reflect.DeepEqual(got, ids) {
			t.Errorf("certified=%t hooks=%v, want %t %v", short, got, wantCertified, ids)
		}
	}
	f.write(t, func(data *domain.Bootstrap) {
		data.Users = append(data.Users, domain.User{ID: "peer-user", Name: "Peer", Active: true})
	})
	check(f.view, true)
	f.write(t, func(data *domain.Bootstrap) { data.Webhooks = []domain.Webhook{receiverWebhook("peer", true)} })
	check(f.view, false, "peer")
	withHook := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	f.write(t, func(data *domain.Bootstrap) { data.Webhooks[0].Enabled = false })
	check(f.view, false)
	f.write(t, func(data *domain.Bootstrap) { data.Webhooks = nil })
	check(f.view, true)
	check(withHook, false)
	if certified != 2 || recovered != 3 {
		t.Errorf("certified=%d recovered=%d", certified, recovered)
	}
	if err := f.DeleteWorkspace(t.Context(), f.ws); err != nil {
		t.Fatal(err)
	}
	next, err := f.CreateWorkspace(ContextWithActor(t.Context(), f.data.Viewer), "Replacement", f.ws, "us")
	if err != nil || next.Workspace.ID == f.data.Workspace.ID || next.Workspace.URLKey != f.ws {
		t.Fatal("workspace replacement", err)
	}
	// The copy belongs to the workspace that had this address before.
	ctx, done := f.view.WithEventReceivers(t.Context(), EventReach{Webhooks: true}, false)
	read, _, err := f.view.BeginWebhookDeliveryRead(ctx, f.ws, true)
	read.Close()
	if closed := done(); !errors.Is(err, ErrResourceAccessChanged) || closed != nil {
		t.Fatalf("receivers of a replaced workspace: %v, %v", err, closed)
	}
}

func TestEventReceiversInlineWebhooks(t *testing.T) {
	f := newEventReceiverFixture(t)
	f.write(t, func(data *domain.Bootstrap) { data.Workspace.Name += " updated" })
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_states WHERE workspace_key=?", f.ws).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	delete(root, "webhooks")
	base, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	const hook = `"webhooks":[{"id":"inline","enabled":true,"url":"https://example.test"}]`
	for _, tc := range []struct {
		extra string
		empty bool
		count int
	}{
		{"", true, 0}, {`,"webhooks":null`, true, 0}, {`,"webhooks":[]`, true, 0}, {`,"WEBHOOKS":[]`, true, 0},
		{"," + hook, false, 1}, {"," + hook + `,"webhooks":[]`, false, 0},
		{`,"webhooks":null,` + hook, false, 1},
	} {
		putInlineRootFixture(t, f.scaleFixture, string(base[:len(base)-1])+tc.extra+"}")
		ctx, done := f.view.WithEventReceivers(t.Context(), EventReach{Webhooks: true}, false)
		read, ok, err := f.view.BeginWebhookDeliveryRead(ctx, f.ws, true)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		r := f.view.sharedEventReceivers(ctx)
		certified := r.source == f.view.metadataResidency.logical[f.ws]
		if r.current || r.source == nil || certified != tc.empty || len(read.Data.Webhooks) != tc.count {
			t.Errorf("%s: certified=%t hooks=%d", tc.extra, certified, len(read.Data.Webhooks))
		}
		read.Close()
		if err := done(); err != nil {
			t.Fatal(err)
		}
	}

	// Noncanonical names are checked by the scanner too. Normal recovery
	// reports a coverage error for them, even alongside a canonical field.
	const mixed = `"WebHooks":[{"id":"inline","enabled":true,"url":"https://example.test"}]`
	for _, extra := range []string{mixed, mixed + `,"webhooks":[]`, `"webhooks":null,` + mixed} {
		putInlineRootFixture(t, f.scaleFixture, string(base[:len(base)-1])+","+extra+"}")
		ctx, done := f.view.WithEventReceivers(t.Context(), EventReach{Webhooks: true}, false)
		read, ok, err := f.view.BeginWebhookDeliveryRead(ctx, f.ws, true)
		if !errors.Is(err, ErrBoundedMetadataCoverage) || errors.Is(err, ErrEventReceiversUnavailable) || read != nil || !ok {
			t.Fatalf("%s: expected a failed receiver read, got %v %v", extra, ok, err)
		}
		if err := done(); err != nil {
			t.Errorf("%s: unexpected installed copy: %v", extra, err)
		}
	}
}

func TestEventReceiversFullSubject(t *testing.T) {
	f := newEventReceiverFixture(t)
	f.write(t, func(data *domain.Bootstrap) {
		data.Users = append(data.Users,
			domain.User{ID: "actor", Name: "Editor", JobTitle: "Writer", Active: true},
			domain.User{ID: "subject", Name: "Recipient", JobTitle: "Designer", Active: true})
	})
	ctx, done := f.view.WithEventReceivers(t.Context(), EventReach{Webhooks: true}, false)
	defer done()
	read, found, err := f.view.BeginWebhookDeliveryRead(ctx, f.ws, true)
	if err != nil || !found {
		t.Fatalf("delivery read: found=%t err=%v", found, err)
	}
	defer read.Close()
	if err := read.LoadUsers(ctx, "actor", "subject", true); err != nil {
		t.Fatal(err)
	}
	users := map[string]domain.User{}
	for _, user := range read.Data.Users {
		users[user.ID] = user
	}
	if len(read.Data.Users) != 2 || users["actor"].Name != "Editor" || users["actor"].JobTitle != "" || users["subject"].JobTitle != "Designer" {
		t.Fatal("expected a projected actor and full subject from the peer")
	}
}

func TestStandaloneEventReceiverStatements(t *testing.T) {
	f := newEventReceiverFixture(t)
	f.view = f.SQLiteStore
	if err := f.ReloadWorkspace(t.Context(), f.ws); err != nil {
		t.Fatal(err)
	}
	if got := f.route(t); got.statements != 0 || got.webhooks != 0 {
		t.Errorf("initial route: %+v", got)
	}
	// Route a later event after SQL commit, before the receiver is published.
	checked := false
	old := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
		if checked || tx.metadataCommitStamps[f.ws] == nil && (tx.context().Value(metadataWriteKey{}) == nil || tx.writtenBytes == 0) {
			return
		}
		checked = true
		writeChange(t, f.SQLiteStore, f.data.Workspace.ID, idgen.New("evt_"), time.Now().UTC())
		if got := f.route(t); got.webhooks != 1 || got.statements == 0 {
			t.Errorf("route before installation: %+v", got)
		}
	}})
	defer f.db.commitHooks.Store(old)
	f.write(t, func(data *domain.Bootstrap) {
		data.Webhooks = []domain.Webhook{receiverWebhook("new", true)}
	})
	if !checked {
		t.Fatal("receiver commit was not observed")
	}
	if err := f.ReloadWorkspace(t.Context(), f.ws); err != nil {
		t.Fatal(err)
	}
	if got := f.route(t); got.webhooks != 1 || got.statements != 0 {
		t.Errorf("installed route: %+v", got)
	}
	// A transaction can commit without a publication callback.
	raw, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Rollback()
	raw.queueCacheRevision(f.ws, cacheKindMetadata)
	if err := raw.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := f.route(t); got.webhooks != 1 || got.statements == 0 {
		t.Errorf("uninstalled revision: %+v", got)
	}
	if err := f.ReloadWorkspace(t.Context(), f.ws); err != nil {
		t.Fatal(err)
	}
	f.markUnpublished(f.ws)
	if got := f.route(t); got.webhooks != 1 || got.statements == 0 {
		t.Errorf("marked route: %+v", got)
	}
}

func TestCommentRangeStaysOutOfJSON(t *testing.T) {
	encode := func(value any) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	public := domain.DomainEvent{
		ID: "event", Type: "comment.created", AggregateID: "issue",
		Payload: json.RawMessage(`{"commentId":"reply"}`), CreatedAt: time.Unix(100, 0).UTC(),
	}
	routed := public
	routed.CommentRange = &domain.CommentReceiverRange{EventID: public.ID, WorkspaceID: "workspace", From: 41, Through: 43}
	for _, tc := range []struct {
		name  string
		value func(domain.DomainEvent) any
	}{
		{"event", func(e domain.DomainEvent) any { return e }},
		{"pointer", func(e domain.DomainEvent) any { return &e }},
		{"list", func(e domain.DomainEvent) any { return []domain.DomainEvent{public, e} }},
		{"change", func(e domain.DomainEvent) any { return ChangeRecord{Seq: 1, Event: e} }},
		{"realtime", func(e domain.DomainEvent) any { return domain.RealtimeEvent{Type: e.Type, Payload: encode(e)} }},
	} {
		if got, want := encode(tc.value(routed)), encode(tc.value(public)); string(got) != string(want) {
			t.Errorf("%s JSON changed with the internal comment range: %s", tc.name, got)
		}
	}
}

func commentReceiverFixture(t *testing.T) (standaloneFixture, *discussionWriteFixture, domain.Issue, *eventReceiverFixture) {
	t.Helper()
	f, d, target := commentRestartFixture(t, false)
	route := &eventReceiverFixture{f.scaleFixture, d.view, f.ws, f.data.Teams[0].ID}
	route.write(t, func(data *domain.Bootstrap) {
		data.Webhooks, data.Loops, data.LoopVersions, data.OAuthApplications = nil, nil, nil, nil
	})
	d.view = coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	route.view = d.view
	return f, d, target, route
}

func (f *eventReceiverFixture) busyCommentStep(t *testing.T, ctx context.Context, event domain.DomainEvent, room int) {
	t.Helper()
	release, err := f.view.HoldMetadataReadWorkForTesting(f.view.MetadataWorkReadRoomForTesting() - room)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	busy, _ := f.view.WithMetadataReadDemand(ctx)
	if got, err := f.attempt(busy, false, event); !MetadataWorkContended(err) || got.webhooks != 0 {
		t.Fatalf("busy: %+v err=%v", got, err)
	}
}

func TestStandaloneCommentReceivers(t *testing.T) {
	for _, scenario := range []string{"empty", "webhook", "chat", "loop", "application", "access"} {
		t.Run(scenario, func(t *testing.T) {
			f, d, target, route := commentReceiverFixture(t)
			// Keep a second reader at the original revision even if the writer
			// must refresh the issue's authorization before it can commit.
			if scenario != "empty" && scenario != "access" {
				route.view = coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
			}
			peer := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
			installed := route.view.metadataResidency.logical[f.ws]
			var events []domain.DomainEvent
			d.view.SetWebhookSink(func(_ string, event domain.DomainEvent) {
				events = append(events, event)
			})
			changed := false
			write := func(phase string) {
				if phase != "commit" || changed {
					return
				}
				changed = true
				ctx := WithProjectResourceSession(summaryEditContext(f.actor(t), d.actor), f.token, allowProjectFixtureMethod)
				if err := editSummary(ctx, peer, f.ws, "peer edit", nil); err != nil {
					t.Fatal(err)
				}
				switch scenario {
				case "empty":
					return
				case "access":
					if err := f.Logout(t.Context(), f.token); err != nil {
						t.Fatal(err)
					}
					return
				}
				route.write(t, func(data *domain.Bootstrap) {
					switch scenario {
					case "webhook":
						data.Webhooks = []domain.Webhook{receiverWebhook("peer", true)}
					case "loop":
						data.Loops = []domain.Loop{receiverLoop("peer", true)}
					case "chat":
						data.IntegrationConnections = receiverSlack("connected")
						if data.TeamSettings == nil {
							data.TeamSettings = map[string]domain.TeamSettings{}
						}
						setting := data.TeamSettings[route.team]
						setting.TeamID, setting.SlackChannelID, setting.SlackNotifications = route.team, "peer", map[string]bool{"commentCreated": true}
						data.TeamSettings[route.team] = setting
					case "application":
						app := receiverWebhook("peer", true)
						app.ManagedBy, app.ApplicationClientID = "application", "client-peer"
						app.ResourceTypes = []string{"app_user_notifications"}
						data.Webhooks = []domain.Webhook{app}
					}
				})
			}
			calls, err := runRestartComment(t, f.actor(t), d, target, write)
			if !changed {
				t.Fatalf("no concurrent write: %v", err)
			}
			if scenario == "access" {
				var stored int
				if e := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=?", f.ws, target.ID).Scan(&stored); e != nil {
					t.Fatal(e)
				}
				if !errors.Is(err, ErrAuthForbidden) || len(events) != 0 || stored != 0 {
					t.Fatalf("published=%d stored=%d err=%v", len(events), stored, err)
				}
				return
			}
			var retry *NativeCommentRetry
			if errors.As(err, &retry) {
				if len(events) != 0 {
					t.Fatal("published before renewed authorization")
				}
				_, err = runRestartComment(t, retry.Context(f.actor(t)), d, target, write)
			}
			if err != nil || len(events) != 1 || events[0].Type != "comment.created" {
				t.Fatalf("events=%d err=%v", len(events), err)
			}
			checkRestartComment(t, f, target.ID)
			event := events[0]
			ctx := WithDeliveryWorkspace(t.Context(), f.data.Workspace.ID)
			got, err := route.attempt(ctx, false, event)
			if err != nil {
				t.Fatal(err)
			}
			if scenario != "empty" || f.dialect == "sqlite" {
				stamp, err := readMetadataStamp(t.Context(), f.db, f.ws)
				if err != nil || installed != route.view.metadataResidency.logical[f.ws] || installed.Stamp().revision >= stamp.revision {
					t.Fatal("expected routing on the original, behind copy", err)
				}
			}
			if scenario != "empty" && got.statements == 0 {
				t.Fatal("missing peer receiver check")
			}
			switch scenario {
			case "empty":
				ordinary := route.route(t)
				if f.dialect == "sqlite" {
					if calls != 1 || got != (routedReceivers{}) {
						t.Fatalf("behind route=%+v callbacks=%d", got, calls)
					}
					if ordinary.statements == 0 {
						t.Fatal("missing ordinary receiver check")
					}
					other := event
					other.ID += "other"
					if different, err := route.attempt(ctx, false, other); err != nil || different != ordinary {
						t.Fatalf("other event: %+v err=%v", different, err)
					}
				} else if got.statements == 0 || got != ordinary || event.CommentRange != nil {
					t.Fatal("expected ordinary receiver read")
				}
			case "webhook":
				if got.webhooks != 1 {
					t.Fatalf("webhook: %+v", got)
				}
				// Leave just enough room to read the installed copy.
				route.busyCommentStep(t, ctx, event, 1<<20)
				for _, last := range []bool{false, true} {
					retry, err := route.attempt(ctx, last, event)
					if err != nil || retry.webhooks != 1 || retry.statements == 0 || route.view.metadataResidency.logical[f.ws] != installed {
						t.Fatalf("last=%v: %+v err=%v", last, retry, err)
					}
				}
			case "chat":
				if got.channel != "peer" {
					t.Fatalf("channel: %+v", got)
				}
			case "loop":
				if got.loops != 1 {
					t.Fatalf("loop: %+v", got)
				}
			case "application":
				ctx, done := route.view.WithEventReceivers(ctx, EventReach{Webhooks: true, Slack: true, Loops: true}, false, event)
				defer done()
				apps, found, err := route.view.BeginApplicationWebhookSweepRead(ctx, f.ws, "app_user_notifications")
				if err != nil || !found {
					t.Fatalf("application found=%t err=%v", found, err)
				}
				defer apps.Close()
				if len(apps.Data.Webhooks) != 1 || apps.Data.Webhooks[0].ID != "peer" {
					t.Fatal("missing application")
				}
			}
		})
	}
}

func TestStandaloneCommentReceiverAfterCommit(t *testing.T) {
	f, d, target, route := commentReceiverFixture(t)
	// Keep one reader on the original revision for both comments.
	route.view = coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	original := route.view.metadataResidency.logical[f.ws]
	peer := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	var events []domain.DomainEvent
	d.view.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		events = append(events, event)
	})
	_, err := runRestartComment(t, f.actor(t), d, target, func(phase string) {
		if phase == "commit" && f.dialect == "sqlite" {
			ctx := WithProjectResourceSession(summaryEditContext(f.actor(t), d.actor), f.token, allowProjectFixtureMethod)
			if err := editSummary(ctx, peer, f.ws, "peer edit", nil); err != nil {
				t.Fatal(err)
			}
		}
	})
	if err != nil || len(events) != 1 || events[0].Type != "comment.created" {
		t.Fatalf("first comment: events=%d err=%v", len(events), err)
	}
	first := events[0]
	ctx := WithDeliveryWorkspace(t.Context(), f.data.Workspace.ID)
	route.busyCommentStep(t, ctx, first, 0)
	// Retain the copy as the webhook step does, then install the project
	// edit and add a webhook before the step selects its receivers.
	owner, found, err := d.view.BeginInstalledMetadataRead(ctx, f.ws)
	if err != nil || !found {
		t.Fatalf("installed copy: found=%t err=%v", found, err)
	}
	defer owner.Close()
	if err := d.view.ReloadWorkspaceFromSQLForTesting(ctx, f.ws); err != nil {
		t.Fatal(err)
	}
	route.write(t, func(data *domain.Bootstrap) {
		data.Webhooks = []domain.Webhook{receiverWebhook("late", true)}
	})
	attempt, done := d.view.WithEventReceivers(ctx, EventReach{Webhooks: true, Slack: true, Loops: true}, false, first)
	receivers, err := d.view.eventReceivers(attempt, owner, "webhooks")
	if receivers != nil {
		receivers.Release()
	}
	if closed := done(); err != nil || closed != nil {
		t.Fatalf("first comment: read=%v closed=%v", err, closed)
	}
	if f.dialect == "sqlite" {
		if first.CommentRange == nil || d.view.metadataResidency.logical[f.ws] == owner.source || receivers != owner.source {
			t.Fatal("expected the empty list from the displaced copy")
		}
		other := first
		other.Type = "issue.updated"
		if got, err := route.attempt(ctx, false, other); err != nil || got.webhooks != 1 {
			t.Fatalf("other event type: %+v err=%v", got, err)
		}
		if got, err := route.attempt(t.Context(), false, first); err != nil || got.webhooks != 1 {
			t.Fatalf("no delivery workspace: %+v err=%v", got, err)
		}
		if _, err := route.attempt(WithDeliveryWorkspace(ctx, "other"), false, first); !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatalf("other workspace: %v", err)
		}
	} else if first.CommentRange != nil || receivers == owner.source {
		t.Fatal("expected an ordinary receiver read")
	}
	if got, err := route.attempt(ctx, false, first); err != nil || got.webhooks > 1 || f.dialect == "sqlite" && got != (routedReceivers{}) {
		t.Fatalf("retry on the original copy: %+v err=%v", got, err)
	}
	if err := d.view.ReloadWorkspaceFromSQLForTesting(ctx, f.ws); err != nil {
		t.Fatal(err)
	}
	_, err = runRestartComment(t, f.actor(t), d, target, func(string) {})
	if err != nil || len(events) != 2 || events[1].ID == first.ID || events[1].Type != "comment.created" || events[1].CommentRange != nil {
		t.Fatalf("next comment: events=%d err=%v", len(events), err)
	}
	if got, err := route.attempt(ctx, false, events[1]); err != nil || got.webhooks != 1 || route.view.metadataResidency.logical[f.ws] != original {
		t.Fatalf("next comment on the original copy: %+v err=%v", got, err)
	}
}
