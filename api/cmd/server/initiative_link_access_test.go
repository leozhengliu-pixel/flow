package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type workspaceHeaderTransport string

func (w workspaceHeaderTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Workspace-Key", string(w))
	return http.DefaultTransport.RoundTrip(r)
}

// An initiative without teams or projects belongs to the whole workspace.
// Linking a private team's project takes it away from members outside that
// team, whichever of the two records the administrator edits.
func TestInitiativeLinkHidesItFromOutsiders(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") == "" {
		t.Setenv("FLOW_TEST_DATABASE_DRIVER", "sqlite")
		t.Setenv("FLOW_TEST_DATABASE_URL", filepath.Join(t.TempDir(), "links.db"))
	}
	enableConnectorSecrets(t)
	peers := newScalePeerServers(t)
	f := scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
	key, team, base := f.data.Workspace.URLKey, f.data.Teams[0].ID, peers.first.URL
	hosts := []struct{ name, url string }{{"same server", peers.first.URL}, {"second server", peers.second.URL}}
	outsider, user := resourceAccessScaleJoin(t, f, "Outsider", idgen.New("link-outsider-")+"@example.test", "member", team)
	private := authRequest[domain.Team](t, f.admin, http.MethodPost, base+"/api/workspaces/"+key+"/teams", map[string]any{"name": "Private", "key": "PRV", "private": true}, "", http.StatusCreated)
	extra := authRequest[domain.Team](t, f.admin, http.MethodPost, base+"/api/workspaces/"+key+"/teams", map[string]any{"name": "Extra", "key": "EXT"}, "", http.StatusCreated)
	project := func(name string) string {
		return authRequest[domain.Project](t, f.admin, http.MethodPost, base+"/api/projects", map[string]any{"name": name, "teamIds": []string{private.ID}}, key, http.StatusCreated).ID
	}
	fromProject, fromInitiative := project("Private one"), project("Private two")

	hooks := map[string]string{}
	hook := func(name string, input map[string]any) {
		input["name"], input["url"], input["resourceTypes"] = name, "https://example.invalid/"+url.PathEscape(name), []string{"initiatives", "projects", "initiative_updates"}
		hooks[name] = authRequest[domain.Webhook](t, f.admin, http.MethodPost, base+"/api/webhooks", input, key, http.StatusCreated).ID
	}
	hook("all public teams", map[string]any{})
	hook("one public team", map[string]any{"teamIds": []string{team}})
	limited := scaleKey(t, f, []string{"read", "write", "admin"}, []string{team})

	type item struct{ link, id string }
	items := []item{{link: "link by project edit"}, {link: "link by initiative edit"}, {link: "never linked"}}
	for i := range items {
		items[i].id = authRequest[domain.Initiative](t, f.admin, http.MethodPost, base+"/api/initiatives", map[string]any{"name": fmt.Sprintf("Needle %d", i)}, key, http.StatusCreated).ID
	}
	get := func(client *http.Client, token, address string) (int, string) {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("X-Workspace-Key", key)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(raw)
	}
	readers := []struct{ name, path, want string }{
		{"list", "/api/initiatives?first=100", ""},
		{"detail", "/api/initiatives/{id}", ""},
		{"updates", "/api/initiatives/{id}/updates", "Update of {id}"},
		{"search", "/api/search?q=Needle&types=initiative", ""},
		{"bootstrap", "/api/bootstrap", ""},
	}
	// reads reports, per reader, server and initiative, whether the outsider
	// gets it, and the status of the answer.
	reads := func() map[string]string {
		result := map[string]string{}
		for _, host := range hosts {
			for _, reader := range readers {
				for _, it := range items {
					status, body := get(outsider, "", host.url+strings.ReplaceAll(reader.path, "{id}", it.id))
					want := it.id
					if reader.want != "" {
						want = strings.ReplaceAll(reader.want, "{id}", it.id)
					}
					answer := fmt.Sprintf("hidden (%d)", status)
					if status == http.StatusOK && strings.Contains(body, want) {
						answer = "visible"
					} else if status >= 500 || status == http.StatusTooManyRequests || status == http.StatusConflict {
						answer = fmt.Sprintf("no answer (%d)", status)
					}
					result[reader.name+" | "+host.name+" | "+it.link] = answer
				}
			}
		}
		return result
	}
	until := func(what string, limit time.Duration, done func(map[string]string) bool) map[string]string {
		t.Helper()
		start := time.Now()
		for {
			result := reads()
			if done(result) {
				t.Logf("%s after %s", what, time.Since(start).Round(time.Millisecond))
				return result
			}
			if time.Since(start) > limit {
				t.Logf("%s: not reached in %s", what, limit)
				return result
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	epoch := func() string {
		value, err := peers.stores[0].AuthzEpoch(t.Context(), f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	head := func() string {
		value, err := peers.stores[0].RecordJournalHead(t.Context(), f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	patch := func(path string, input map[string]any) {
		t.Helper()
		before := epoch()
		authRequest[any](t, f.admin, http.MethodPatch, base+path, input, key, http.StatusOK)
		t.Logf("PATCH %s %v: policy epoch moved=%t", path, input, epoch() != before)
	}
	post := func() {
		for _, it := range items {
			authRequest[any](t, f.admin, http.MethodPost, base+"/api/initiatives/"+it.id+"/updates", map[string]any{"body": "Update of " + it.id, "health": "onTrack"}, key, http.StatusCreated)
		}
	}
	// pages reads the sync pages after cursor and names what they carry.
	pages := func(what, cursor string) {
		for _, host := range hosts {
			var status int
			var body string
			for range 50 {
				if status, body = get(outsider, "", host.url+"/api/sync/changes?limit=100&after="+url.QueryEscape(cursor)); status < 500 {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			t.Logf("sync page, %s, %s: %d %.1500s", what, host.name, status, body)
			if status != http.StatusOK {
				t.Errorf("sync page, %s, %s: status %d", what, host.name, status)
			}
			for i, it := range items {
				if carried := strings.Contains(body, it.id) || strings.Contains(body, fmt.Sprintf("Renamed %d", i)); carried && i < 2 {
					t.Errorf("LEAK sync page | %s | %s | %s", host.name, what, it.link)
				}
			}
		}
	}

	post()
	first := until("everything visible before the links", 20*time.Second, func(result map[string]string) bool {
		for _, answer := range result {
			if answer != "visible" {
				return false
			}
		}
		return true
	})
	for name, answer := range first {
		if answer != "visible" {
			t.Fatalf("before the links: %s: %s", name, answer)
		}
	}
	streams := map[string]*sseCollector{}
	for _, host := range hosts {
		streams[host.name] = collectSSE(t, &http.Client{Jar: outsider.Jar, Transport: workspaceHeaderTransport(key)}, host.url+"/api/realtime/events?workspace="+key)
	}

	cursor := head()
	patch("/api/projects/"+fromProject, map[string]any{"initiatives": []string{items[0].id}})
	pages("after the project edit", cursor)
	patch("/api/initiatives/"+items[1].id, map[string]any{"projectIds": []string{fromInitiative}})
	for _, it := range items[:2] {
		stored := authRequest[domain.Initiative](t, f.admin, http.MethodGet, base+"/api/initiatives/"+it.id, nil, key, http.StatusOK)
		t.Logf("%s: the administrator reads projectIds=%v", it.link, stored.ProjectIDs)
	}
	linked := map[string]int{}
	for name, stream := range streams {
		linked[name] = len(stream.snapshot())
	}
	cursor = head()
	for i, it := range items {
		patch("/api/initiatives/"+it.id, map[string]any{"name": fmt.Sprintf("Needle Renamed %d", i)})
	}
	pages("after the renames", cursor)

	hidden := func(result map[string]string) bool {
		for name, answer := range result {
			if !strings.HasSuffix(name, "never linked") && !strings.HasPrefix(answer, "hidden") {
				return false
			}
		}
		return true
	}
	report := func(when string, result map[string]string) {
		for _, host := range hosts {
			for _, reader := range readers {
				for i, it := range items {
					name := reader.name + " | " + host.name + " | " + it.link
					t.Logf("%s | %s | %s", when, name, result[name])
					if (result[name] == "visible") != (i == 2) {
						t.Errorf("WRONG %s | %s | %s", when, name, result[name])
					}
				}
			}
		}
	}
	report("10 s after the links", until("linked initiatives hidden", 10*time.Second, hidden))
	before := epoch()
	authRequest[any](t, f.admin, http.MethodPut, base+"/api/workspaces/"+key+"/teams/"+extra.ID+"/members/"+user.ID, map[string]any{"member": true, "role": "member"}, "", http.StatusNoContent)
	t.Logf("team grant for the outsider: policy epoch moved=%t", epoch() != before)
	report("after the epoch moved", until("linked initiatives hidden", 5*time.Second, hidden))

	for _, host := range hosts {
		events := streams[host.name].snapshot()
		for index, event := range events {
			raw := string(mustJSON(t, event))
			if index >= linked[host.name] || strings.Contains(raw, "scopeChanged") {
				t.Logf("open stream, %s: %.300s", host.name, raw)
			}
			for i, it := range items[:2] {
				if strings.Contains(raw, fmt.Sprintf("Renamed %d", i)) || index >= linked[host.name] && strings.Contains(raw, it.id) {
					t.Errorf("LEAK open stream | %s | %s: %.300s", host.name, it.link, raw)
				}
			}
		}
	}

	deliveries := func(id string) string {
		page, err := peers.stores[0].WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: key, WebhookID: id, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		for _, delivery := range page.Items {
			fmt.Fprintf(&text, "%s %s %s\n", delivery.EventType, delivery.Action, delivery.Payload)
		}
		return text.String()
	}
	// The unlinked initiative is the control: once its rename is queued, the
	// earlier renames were routed too.
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && !strings.Contains(deliveries(hooks["all public teams"]), "Renamed 2"); {
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(time.Second)
	for name, id := range hooks {
		queued := deliveries(id)
		status, body := get(http.DefaultClient, limited, base+"/api/webhooks/"+id+"/deliveries")
		for i, it := range items {
			rename := fmt.Sprintf("Renamed %d", i)
			t.Logf("webhook %q | %s | rename queued=%t | team key reads the log: %d, names it=%t", name, it.link, strings.Contains(queued, rename), status, status == http.StatusOK && strings.Contains(body, it.id))
			if i < 2 && (strings.Contains(queued, rename) || status == http.StatusOK && strings.Contains(body, it.id)) {
				t.Errorf("LEAK webhook %q | %s", name, it.link)
			}
		}
	}
	status, body := get(http.DefaultClient, limited, base+"/api/initiatives?first=100")
	t.Logf("team key lists initiatives: %d %.400s", status, body)
}
