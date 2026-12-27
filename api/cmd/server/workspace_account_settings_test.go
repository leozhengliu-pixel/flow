package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// PATCH /api/account/settings migrated from the COLD facade to the
// bounded personal settings writer (MutateUserSettings), served through the
// real cookie authentication (or development mode), the route mux and its
// temperature dispatch on the legacy store, a warm bounded view and a
// bounded view loaded from SQL. The reference is the legacy warm writer: a
// patch without username is the point writer (the stored row as its base,
// the written entry installed as written, which a load would normalize), one
// with username the metadata-only full writer. Responses, every owned row,
// events, webhooks, realtime publications and the installed userSettings,
// users and members entries (added, changed and removed) must agree; bounded,
// no request decodes the whole workspace.

var workspaceAccountSettingsFields = []string{"userSettings", "users", "members"}

func workspaceAccountSettingsHandler(s *server) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/account/settings", s.getUserSettings)
	mux.HandleFunc("PATCH /api/account/settings", s.updateUserSettings)
	return s.withColdMetadataRouteMux(mux, s.authenticate(mux))
}

func workspaceAccountSettingsDo(s *server, method, body, workspace string, user domain.User) *httptest.ResponseRecorder {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, "/api/account/settings", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, "/api/account/settings", nil)
	}
	r.Header.Set("X-Workspace-Key", workspace)
	if s.authDisabled {
		// Development mode: the handler under the actor and viewer the
		// development middleware attaches (the workspace's viewer).
		r.SetPathValue("workspaceKey", workspace)
		ctx := store.ContextWithActor(context.WithValue(r.Context(), authUserContextKey{}, user), user)
		r, closeOutput := beginRequestResourceReads(r.WithContext(ctx))
		defer closeOutput()
		w := httptest.NewRecorder()
		if method == http.MethodPatch {
			s.updateUserSettings(w, r)
		} else {
			s.getUserSettings(w, r)
		}
		return w
	}
	if user.ID != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: oAuthClientLookupSession(user)})
	}
	w := httptest.NewRecorder()
	workspaceAccountSettingsHandler(s).ServeHTTP(w, r)
	return w
}

// workspaceAccountSettingsDelta lists, per field, the installed entries a call added, changed
// or removed (by ID or map key), sorted.
func workspaceAccountSettingsDelta(t *testing.T, before, after map[string]json.RawMessage) json.RawMessage {
	t.Helper()
	entries := func(raw json.RawMessage) map[string]string {
		var value any
		if len(raw) != 0 {
			if err := json.Unmarshal(raw, &value); err != nil {
				t.Fatal(err)
			}
		}
		result := map[string]string{}
		add := func(key string, item any) {
			encoded, _ := json.Marshal(item)
			result[key] = string(encoded)
		}
		switch value := value.(type) {
		case []any:
			for index, item := range value {
				key := fmt.Sprint("#", index)
				if object, ok := item.(map[string]any); ok {
					if id, ok := object["id"].(string); ok {
						key = id
					} else if user, ok := object["user"].(map[string]any); ok {
						key, _ = user["id"].(string)
					}
				}
				add(key, item)
			}
		case map[string]any:
			for key, item := range value {
				add(key, item)
			}
		}
		return result
	}
	result := map[string][]string{}
	for _, name := range workspaceAccountSettingsFields {
		old, current := entries(before[name]), entries(after[name])
		for key, value := range current {
			if previous, ok := old[key]; !ok || previous != value {
				result[name] = append(result[name], "set "+key+"\t"+value)
			}
		}
		for key := range old {
			if _, ok := current[key]; !ok {
				result[name] = append(result[name], "removed "+key)
			}
		}
		slices.Sort(result[name])
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f scaleTeamCreateFixture) workspaceAccountSettingsRun(t *testing.T, source string, development bool, call func(*server) string) (oauthClientLookupOutcome, time.Time) {
	t.Helper()
	started := time.Now().UTC()
	service := f.service(t, source)
	service.authDisabled = development
	workspace := f.data.Workspace.URLKey
	got := oauthClientLookupOutcome{}
	var mu sync.Mutex
	service.store.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		mu.Lock()
		defer mu.Unlock()
		got.Webhooks = append(got.Webhooks, discussionRoutesEnvelope(t, map[string]any{
			"type": event.Type, "aggregateId": event.AggregateID, "actorId": event.ActorID,
			"payload": event.Payload, "previousValues": event.PreviousValues, "snapshot": event.Snapshot,
		}))
	})
	service.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		mu.Lock()
		defer mu.Unlock()
		got.Realtime = append(got.Realtime, discussionRoutesEnvelope(t, map[string]any{
			"type": event.Type, "aggregateId": event.AggregateID, "actorId": event.ActorID,
			"clientId": event.ClientID, "payload": event.Payload,
		}))
	})
	prior := map[any]bool{}
	for _, event := range f.state(t).Events {
		prior[event[0]] = true
	}
	before := oauthMetadataImage(t, service.store, workspace, workspaceAccountSettingsFields...)
	decodes := service.store.WorkspaceMetadataDecodes()
	got.Result = call(service)
	mu.Lock()
	service.store.SetWebhookSink(nil)
	service.store.SetRealtimeSink(nil)
	mu.Unlock()
	if service.store.BoundedMetadataEnabled() && service.store.WorkspaceMetadataDecodes() != decodes {
		t.Errorf("%s: account settings decoded the whole workspace %d times", source, service.store.WorkspaceMetadataDecodes()-decodes)
	}
	got.State = f.state(t)
	var events [][]any
	for _, event := range got.State.Events {
		if !prior[event[0]] {
			events = append(events, event[1:])
		}
	}
	slices.SortFunc(events, func(a, b []any) int { return strings.Compare(fmt.Sprint(a...), fmt.Sprint(b...)) })
	slices.SortFunc(got.Webhooks, func(a, b json.RawMessage) int { return strings.Compare(string(a), string(b)) })
	slices.SortFunc(got.Realtime, func(a, b json.RawMessage) int { return strings.Compare(string(a), string(b)) })
	got.State.Events = events
	if service.store.BoundedMetadataEnabled() && service.store.MetadataWorkUsedForTesting() != 0 {
		t.Fatalf("%s: retained metadata work %d", source, service.store.MetadataWorkUsedForTesting())
	}
	got.Installed = workspaceAccountSettingsDelta(t, before, oauthMetadataImage(t, service.store, workspace, workspaceAccountSettingsFields...))
	reloaded, err := store.OpenDatabase(f.reader.config)
	if err != nil {
		t.Fatal(err)
	}
	got.Reloaded, _ = json.Marshal(oauthMetadataImage(t, reloaded, workspace, workspaceAccountSettingsFields...))
	if err := reloaded.Close(); err != nil {
		t.Fatal(err)
	}
	return got, started
}

func (f scaleTeamCreateFixture) workspaceAccountSettingsDifferential(t *testing.T, name string, development bool, setup func(*testing.T), call func(*server) string) {
	t.Helper()
	prepare := f.oauthMetadataPrepare(setup)
	users := []domain.User{}
	for _, principal := range f.principals {
		users = append(users, principal.user)
	}
	f.scaleTriageWriterFixture.prepare = func(t *testing.T) {
		stamp := time.Now().UTC()
		for _, user := range users {
			f.exec(t, `DELETE FROM auth_sessions WHERE user_id=?`, user.ID)
			f.exec(t, `INSERT INTO auth_sessions(token_hash,user_id,expires_at,created_at,last_seen_at) VALUES(?,?,?,?,?)`, secretHash(oAuthClientLookupSession(user)), user.ID,
				stamp.Add(24*time.Hour).Format(time.RFC3339Nano), stamp.Format(time.RFC3339Nano), stamp.Format(time.RFC3339Nano))
		}
		prepare(t)
	}
	defer func() { f.scaleTriageWriterFixture.prepare = nil }()
	var normalized []string
	for _, source := range []string{"legacy", "warm", "reloaded"} {
		got, started := f.workspaceAccountSettingsRun(t, source, development, call)
		text := oauthClientLookupNormalize(t, got, started)
		normalized = append(normalized, text)
		if dir := os.Getenv("FLOW_SW602_DUMP"); dir != "" {
			_ = os.WriteFile(filepath.Join(dir, name+"-"+source+".json"), []byte(text), 0o600)
		}
		if len(normalized) > 1 && normalized[len(normalized)-1] != normalized[0] {
			t.Errorf("%s: %s changed: %s", name, source, policyFirstDifference(normalized[0], normalized[len(normalized)-1]))
		}
		if source == "legacy" {
			t.Logf("legacy result %s", got.Result)
		}
	}
}

func TestAccountSettingsWriteWithSaturatedReads(t *testing.T) {
	peers, f, _, _ := scaleActivationHTTPPeers(t)
	peer := peers[0]
	repo, workspace := peer.service.store, f.data.Workspace.URLKey
	release, err := repo.HoldMetadataReadWorkForTesting(repo.MetadataWorkReadRoomForTesting())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	const timezone = "Europe/Paris"
	settings := authRequest[domain.UserSettings](t, f.admin, http.MethodPatch, peer.URL+"/api/account/settings", map[string]string{
		"timezone": timezone,
	}, workspace, http.StatusOK)
	if settings.Timezone != timezone {
		t.Fatalf("saved timezone %q, want %q", settings.Timezone, timezone)
	}
}

func TestAccountSettingsThemeSync(t *testing.T) {
	f := scaleTriageWriterSetup(t)
	workspace, user := f.data.Workspace.URLKey, f.data.Viewer
	f.reader.key = workspace
	for _, source := range []string{"legacy", "warm"} {
		t.Run(source, func(t *testing.T) {
			s := f.reset(t, source)
			s.authDisabled = true
			call := func(method, body string, status int) domain.UserSettings {
				t.Helper()
				w := workspaceAccountSettingsDo(s, method, body, workspace, user)
				if w.Code != status {
					t.Fatalf("%s %s returned %d, want %d", method, body, w.Code, status)
				}
				if strings.Contains(w.Body.String(), "expectedInterfaceTheme") {
					t.Fatal("theme condition appeared in settings")
				}
				return decodeSettingsRead[domain.UserSettings](t, w)
			}
			metadataReloadSourceExec(t, f.reader, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?`, workspace, user.ID)
			metadataReloadSourceReloadSource(t, f.reader, s.store)
			first := call("GET", "", 200)
			if first.UserID != user.ID || first.InterfaceTheme != "System preference" {
				t.Fatalf("first GET theme = %q, want System preference for the member", first.InterfaceTheme)
			}
			// Check the original point writer's input as well as the settings route.
			var base domain.UserSettings
			err := s.store.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "user_settings.updated", user.ID, map[string]string{"interfaceTheme": "Light"}, func(data *domain.Bootstrap) error {
				base = data.UserSettings[user.ID]
				return store.ErrNoMutation
			})
			if err != nil || base.UserID != user.ID || base.InterfaceTheme != first.InterfaceTheme {
				t.Fatalf("first mutation theme = %q, GET = %q, error = %v", base.InterfaceTheme, first.InterfaceTheme, err)
			}
			saved := call("PATCH", `{"expectedInterfaceTheme":"System preference","interfaceTheme":"Light"}`, 200)
			if saved.InterfaceTheme != "Light" || saved.Language != first.Language || call("GET", "", 200).InterfaceTheme != "Light" {
				t.Errorf("first sync returned %q, want stored Light with the member's defaults", saved.InterfaceTheme)
			}

			for _, tc := range []struct{ name, field, expected, want, variant string }{
				{"missing", "", "System preference", "Light", "Paper"},
				{"empty", `,"interfaceTheme":""`, "", "Light", "Paper"},
				{"system", `,"interfaceTheme":"SyStEm"`, "SYSTEM PREFERENCE", "Light", "Paper"},
				{"explicit system", `,"interfaceTheme":"Follow system"`, "Follow system", "Light", "Paper"},
				{"default after explicit system", `,"interfaceTheme":"Follow system"`, "System preference", "Follow system", ""},
				{"dark", `,"interfaceTheme":"Dark"`, "dArK", "Light", "Paper"},
				{"light", `,"interfaceTheme":"Light"`, "lIgHt", "Light", "Paper"},
				{"empty expectation after Dark", `,"interfaceTheme":"Dark"`, "", "Dark", ""},
			} {
				t.Run(tc.name, func(t *testing.T) {
					raw := fmt.Sprintf(`{"userId":%q,"language":"zh-CN"%s}`, user.ID, tc.field)
					metadataReloadSourceExec(t, f.reader, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='userSettings' AND record_key=?`, raw, workspace, user.ID)
					metadataReloadSourceReloadSource(t, f.reader, s.store)
					body := fmt.Sprintf(`{"expectedInterfaceTheme":%q,"interfaceTheme":"Light","lightTheme":"Paper"}`, tc.expected)
					w := workspaceAccountSettingsDo(s, "PATCH", body, workspace, user)
					if w.Code != 200 {
						t.Fatalf("sync returned %d, want 200", w.Code)
					}
					read := workspaceAccountSettingsDo(s, "GET", "", workspace, user)
					for _, response := range []*httptest.ResponseRecorder{w, read} {
						got := decodeSettingsRead[domain.UserSettings](t, response)
						if got.InterfaceTheme != tc.want || got.Language != "zh-CN" || got.LightTheme != tc.variant {
							t.Errorf("sync returned or stored %q (%q), want %q (%q)", got.InterfaceTheme, got.LightTheme, tc.want, tc.variant)
						}
					}
				})
			}

			call("PATCH", `{"interfaceTheme":"System preference"}`, 200)
			read := call("GET", "", 200)
			if read.InterfaceTheme != "System preference" {
				t.Fatal(read.InterfaceTheme)
			}
			dark := call("PATCH", `{"interfaceTheme":"Dark","language":"zh-CN"}`, 200)
			var events []domain.RealtimeEvent
			s.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { events = append(events, event) })
			defer s.store.SetRealtimeSink(nil)
			before := len(f.events(t))
			light := fmt.Sprintf(`{"expectedInterfaceTheme":%q,"interfaceTheme":"Light","darkTheme":"Midnight"}`, read.InterfaceTheme)
			answer := call("PATCH", light, 200)
			stored := call("GET", "", 200)
			for _, got := range []domain.UserSettings{answer, stored} {
				if got.InterfaceTheme != "Dark" || got.DarkTheme != dark.DarkTheme || got.Language != "zh-CN" || !got.UpdatedAt.Equal(dark.UpdatedAt) {
					t.Errorf("late sync returned or stored %q, want unchanged Dark settings", got.InterfaceTheme)
				}
			}
			for _, invalid := range []string{`"unknown"`, `null`, `false`} {
				call("PATCH", `{"expectedInterfaceTheme":`+invalid+`,"interfaceTheme":"Light"}`, 400)
			}
			if len(events) != 0 || len(f.events(t)) != before {
				t.Fatal("unexpected theme event")
			}
			call("PATCH", `{"interfaceTheme":"System preference"}`, 200)
			if saved := call("PATCH", light, 200); saved.InterfaceTheme != "Light" || saved.Language != "zh-CN" {
				t.Fatal("matching sync did not save Light and preserve language")
			}
			if got := call("GET", "", 200); got.InterfaceTheme != "Light" {
				t.Fatal("Light was not stored")
			}
			rows := f.events(t)
			if len(events) != 2 || len(rows) != before+2 || strings.Contains(string(events[1].Payload), "expectedInterfaceTheme") || strings.Contains(fmt.Sprint(rows), "expectedInterfaceTheme") {
				t.Fatal("expected two settings events without the condition")
			}
			call("PATCH", `{"interfaceTheme":"system"}`, 200)
			if saved := call("PATCH", `{"expectedInterfaceTheme":"system","interfaceTheme":"Dark"}`, 200); saved.InterfaceTheme != "Dark" {
				t.Fatal("matching sync did not save Dark")
			}
		})
	}
}

func TestAccountSettings(t *testing.T) {
	f := scaleTeamCreateSetup(t)
	oldSlots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{})
	t.Cleanup(func() { webhookDeliverySlots = oldSlots })
	workspace := f.data.Workspace.URLKey
	// Start each comparison with stored timestamps. The rowless cases
	// remove their own settings after the fixture is restored.
	seedDifferentialPreferences(t, f.repository, workspace, f.resources.users)
	if len(f.principals) < 5 {
		t.Fatalf("principals %d", len(f.principals))
	}
	owner, admin, member, guest, inside := f.principals[0].user, f.principals[1].user, f.principals[2].user, f.principals[3].user, f.principals[4].user
	type step func(*server, *[]string)
	run := func(steps ...step) func(*server) string {
		return func(s *server) string {
			var lines []string
			for _, step := range steps {
				step(s, &lines)
			}
			return strings.Join(lines, "\n")
		}
	}
	patch := func(name string, body any, user domain.User) step {
		raw, _ := json.Marshal(body)
		return func(s *server, lines *[]string) {
			started := time.Now().UTC()
			response := workspaceAccountSettingsDo(s, http.MethodPatch, string(raw), workspace, user)
			if name == "theme" || name == "coding tools" {
				var returned, stored domain.UserSettings
				if err := json.Unmarshal(response.Body.Bytes(), &returned); err != nil || returned.UpdatedAt.Before(started) || returned.UpdatedAt.After(time.Now()) {
					t.Errorf("%s: expected edit time in response, got %v (%v)", name, returned.UpdatedAt, err)
				}
				reader := scaleDB{f.reader.sqlDB(t), f.reader.config.Driver}
				var data []byte
				if err := reader.QueryRow("SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?", workspace, user.ID).Scan(&data); err != nil {
					t.Error(err)
				} else if err := json.Unmarshal(data, &stored); err != nil || !stored.UpdatedAt.Equal(returned.UpdatedAt) {
					t.Errorf("%s: stored time %v, want %v (%v)", name, stored.UpdatedAt, returned.UpdatedAt, err)
				}
			}
			*lines = append(*lines, oauthClientLookupResponse(name, response))
		}
	}
	get := func(user domain.User) step {
		return func(s *server, lines *[]string) {
			*lines = append(*lines, oauthClientLookupResponse("get "+user.Name, workspaceAccountSettingsDo(s, http.MethodGet, "", workspace, user)))
		}
	}
	settings := func(change func(map[string]domain.UserSettings)) func(*testing.T) {
		return func(t *testing.T) {
			f.mutate(t, "scale_p21_sw602.settings", func(data *domain.Bootstrap) {
				if data.UserSettings == nil {
					data.UserSettings = map[string]domain.UserSettings{}
				}
				change(data.UserSettings)
			})
		}
	}
	at := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	// A stored row a load normalizes: an old version without the git and
	// code review defaults, an unset pulse schedule.
	unnormalized := settings(func(all map[string]domain.UserSettings) {
		all[member.ID] = domain.UserSettings{UserID: member.ID, Language: "en-US", InterfaceTheme: "Light", UpdatedAt: at}
	})
	rowless := settings(func(all map[string]domain.UserSettings) { delete(all, admin.ID) })
	// A member outside the users directory without settings: no installed
	// entry at all.
	unlisted := func(t *testing.T) {
		f.mutate(t, "scale_p21_sw602.unlisted", func(data *domain.Bootstrap) {
			data.Users = slices.DeleteFunc(data.Users, func(user domain.User) bool { return user.ID == inside.ID })
			delete(data.UserSettings, inside.ID)
			delete(data.NotificationPreferences, inside.ID)
		})
	}
	handles := settings(func(all map[string]domain.UserSettings) {
		value := all[guest.ID]
		// Seed the same edit time whether the guest starts with a loaded
		// default or a stored row from the preceding run.
		value.Username, value.UpdatedAt = "sw602-taken", at
		all[guest.ID] = value
	})
	cases := []struct {
		name        string
		development bool
		setup       func(*testing.T)
		call        func(*server) string
	}{
		{"fields", false, nil, run(
			patch("theme", map[string]any{"interfaceTheme": "Dark", "fontSize": "Large", "timezone": " Europe/Paris ", "pulseSchedule": "weekly"}, owner),
			patch("coding tools", map[string]any{"enabledCodingTools": []string{"cursor", "cursor"}, "customDeepLinkUrlTemplate": " https://example.test/{issue} "}, member),
			patch("empty schedule", map[string]any{"pulseSchedule": ""}, guest),
			patch("ignored keys", map[string]any{"userId": "someone", "personalSettingsVersion": 9, "commitSigningKey": "x", "homeView": "Inbox"}, admin),
			get(owner), get(member), get(guest), get(admin))},
		{"unchanged-and-invalid", false, nil, run(
			patch("unchanged", map[string]any{"language": "en-US"}, owner),
			patch("bad schedule", map[string]any{"pulseSchedule": "hourly"}, owner),
			patch("bad timezone", map[string]any{"timezone": "Mars/Olympus"}, member),
			patch("bad tool", map[string]any{"enabledCodingTools": []string{"teleport"}}, member),
			patch("bad link", map[string]any{"customDeepLinkUrlTemplate": "ftp://x"}, member),
			patch("bad json", []int{1}, member),
			get(owner), get(member))},
		{"unnormalized-row", false, unnormalized, run(
			patch("unnormalized", map[string]any{"darkTheme": "Midnight"}, member),
			patch("again", map[string]any{"mergeStrategy": "Rebase"}, member),
			get(member))},
		{"rowless-entry", false, rowless, run(
			patch("rowless", map[string]any{"fontSize": "Small"}, admin),
			get(admin),
			patch("rowless again", map[string]any{"fontSize": "Large"}, admin),
			get(admin))},
		{"unlisted-member", false, unlisted, run(
			patch("unlisted", map[string]any{"emoticons": false}, inside),
			patch("unlisted again", map[string]any{"emoticons": true}, inside),
			get(inside))},
		{"username", false, handles, run(
			patch("set", map[string]any{"username": " SW602.Member "}, member),
			patch("same", map[string]any{"username": "sw602.member"}, member),
			patch("taken", map[string]any{"username": "sw602-taken"}, member),
			patch("derived taken", map[string]any{"username": member.Name}, admin),
			patch("invalid", map[string]any{"username": "no spaces allowed"}, member),
			patch("with fields", map[string]any{"username": "sw602-admin", "interfaceTheme": "Dark"}, admin),
			patch("clear", map[string]any{"username": ""}, member),
			get(member), get(admin))},
		{"username-unnormalized", false, unnormalized, run(
			patch("unnormalized handle", map[string]any{"username": "sw602-fresh"}, member),
			get(member))},
		{"development", true, nil, run(
			patch("dev theme", map[string]any{"interfaceTheme": "Dark"}, f.data.Viewer),
			patch("dev username", map[string]any{"username": "sw602-dev"}, f.data.Viewer),
			get(f.data.Viewer))},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f.workspaceAccountSettingsDifferential(t, test.name, test.development, test.setup, test.call)
		})
	}
}
