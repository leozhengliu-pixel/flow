package store

import (
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

// A replica that is behind, and stays behind, routes an event to the receivers
// SQL has: one just added is reached, and a disabled or removed one is not.
func TestEventReceiversOnReplicaBehind(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	hook := func(id string, enabled bool) domain.Webhook {
		return domain.Webhook{ID: id, URL: "https://example.test/" + id, Enabled: enabled, ResourceTypes: []string{"Comment"}}
	}
	slack := func(status string) []domain.IntegrationConnection {
		return []domain.IntegrationConnection{{ID: "connection", Provider: "slack", Status: status, OAuthAuthorized: true}}
	}
	loop := func(id string, enabled bool) domain.Loop {
		return domain.Loop{ID: id, Enabled: enabled, Status: "published", TriggerType: "issue"}
	}
	write := func(change func(*domain.Bootstrap)) {
		t.Helper()
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "event receivers"), ws, "test.event_receivers", "", nil, func(data *domain.Bootstrap) error {
			change(data)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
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
		data.Webhooks = []domain.Webhook{hook("disabled-later", true), hook("removed-later", true), hook("kept", true)}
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
	expect("current", receivers{Webhooks: []string{"disabled-later", "removed-later", "kept"}, Loops: []string{"loop-disabled-later", "loop-removed-later"}, Channel: "old-channel"})
	write(func(data *domain.Bootstrap) {
		data.Webhooks = []domain.Webhook{hook("disabled-later", false), hook("kept", true), hook("added", true)}
		data.Loops = []domain.Loop{loop("loop-disabled-later", false), loop("loop-added", true)}
		data.IntegrationConnections = slack("connected")
		data.Users = append(data.Users, domain.User{ID: "actor", Name: "Joined elsewhere", JobTitle: "Not sent", Active: true})
		channel(data, "new-channel")
	})
	expect("added, disabled and removed", receivers{Webhooks: []string{"kept", "added"}, Loops: []string{"loop-added"}, Slack: true, Actor: "Joined elsewhere/", Channel: "new-channel"})
	write(func(data *domain.Bootstrap) {
		data.Webhooks, data.Loops, data.IntegrationConnections = nil, nil, slack("disconnected")
	})
	expect("all gone", receivers{Actor: "Joined elsewhere/", Channel: "new-channel"})
}
