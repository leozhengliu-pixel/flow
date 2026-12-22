package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Every name and text that the policy change takes away holds this word.
const withdrawnMarker = "Nightjar"

// policyPeers is a workspace on two servers with one database. An
// administrator changes its policy on server 0; server 1 uses it.
type policyPeers struct {
	scalePlatformFixture
	peers     peerServers
	workspace string
	// home stays public. closing is public until closeTeam.
	home, closing, issue, project, initiative, ledInitiative string
	client                                                   *http.Client
	member                                                   domain.User
	record                                                   domain.ChatIntegrationRecord
	upload, scimSecret, loop, app                            string
	provider                                                 *fakeLoopProvider

	mu   sync.Mutex
	sent []string
	// posted counts the group posts: each uses an issue or update of its own,
	// because a second post about the same one only redraws the first.
	posted int
}

const policyPosts = 200

func newPolicyPeers(t *testing.T) *policyPeers {
	t.Helper()
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	p := &policyPeers{peers: newScalePeerServers(t), provider: &fakeLoopProvider{}}
	model := httptest.NewServer(http.HandlerFunc(p.provider.serve))
	t.Cleanup(model.Close)
	for _, service := range p.peers.servers {
		if err := service.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
		service.agent = appconfig.AgentConfig{Enabled: true, Protocol: "openai-responses", BaseURL: model.URL, Model: "flow-test", MaxOutputTokens: 256, ToolsEnabled: true, WriteTools: true}
		service.agentClient = model.Client()
	}
	p.scalePlatformFixture = scaleCreateFixture(t, p.peers.stores[0], p.peers.servers[0], p.peers.first)
	p.workspace = p.data.Workspace.URLKey
	p.client, p.member = resourceAccessScaleJoin(t, p.scalePlatformFixture, "Policy reader", idgen.New("policy-reader")+"@example.com", "member")
	p.seed(t)
	p.fakeChat(t)
	return p
}

func (p *policyPeers) seed(t *testing.T) {
	t.Helper()
	repo, ctx := p.peers.stores[0], store.ContextWithActor(t.Context(), p.data.Viewer)
	for _, id := range []*string{&p.home, &p.closing, &p.issue, &p.project, &p.initiative, &p.ledInitiative, &p.loop} {
		*id = idgen.New("policy_")
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), p.workspace, "test.policy_seed", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		home, closing := domain.Team{ID: p.home, Key: "HOM", Name: "Home"}, domain.Team{ID: p.closing, Key: "CLO", Name: withdrawnMarker + " team"}
		data.Teams = append(data.Teams, home, closing)
		for _, team := range []string{p.home, p.closing} {
			data.TeamSettings[team] = domain.TeamSettings{TeamID: team, Access: "public"}
		}
		state := domain.WorkflowState{ID: idgen.New("state_"), Name: "Todo", Type: "unstarted"}
		data.States = append(data.States, state)
		data.Issues = append(data.Issues, domain.Issue{ID: p.issue, Identifier: "CLO-1", Number: 1, Title: withdrawnMarker + " issue", Team: closing, State: state, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now})
		for i := range policyPosts {
			data.Issues = append(data.Issues, domain.Issue{ID: fmt.Sprintf("%s-%d", p.issue, i), Identifier: fmt.Sprintf("CLO-%d", i+2), Number: i + 2, Title: withdrawnMarker + " issue", Team: closing, State: state, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now})
		}
		data.Projects = append(data.Projects, domain.Project{ID: p.project, Name: withdrawnMarker + " project", SlugID: p.project, TeamIDs: []string{p.home, p.closing}})
		if data.ProjectUpdates == nil {
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
		}
		for i := range policyPosts {
			data.ProjectUpdates[p.project] = append(data.ProjectUpdates[p.project], domain.ProjectUpdate{ID: fmt.Sprintf("%s-%d", p.project, i), ProjectID: p.project, Body: withdrawnMarker + " update", User: data.Viewer, CreatedAt: now})
		}
		data.Initiatives = append(data.Initiatives,
			domain.Initiative{ID: p.initiative, Name: withdrawnMarker + " initiative", SlugID: p.initiative, Owner: &data.Viewer, LeadTeamID: p.home, ContributingTeamIDs: []string{p.closing}},
			domain.Initiative{ID: p.ledInitiative, Name: withdrawnMarker + " led initiative", SlugID: p.ledInitiative, Owner: &data.Viewer, LeadTeamID: p.closing})
		if data.InitiativeUpdates == nil {
			data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
		}
		for _, id := range []string{p.initiative, p.ledInitiative} {
			data.InitiativeUpdates[id] = []domain.InitiativeUpdate{{ID: id + "-update", InitiativeID: id, Body: withdrawnMarker + " update", Health: "onTrack", User: data.Viewer, CreatedAt: now}}
		}
		data.Notifications = append(data.Notifications, domain.Notification{ID: p.issue + "-notice", RecipientID: p.member.ID, Category: "subscriptions", Type: notificationType("subscriptions"), IssueID: p.issue, Actor: data.Viewer, CreatedAt: now, UpdatedAt: now})
		data.Loops = append(data.Loops, domain.Loop{ID: p.loop, Name: "Digest", Status: "published", TriggerType: "schedule", Instructions: "Summarize the open issues.", TeamAccess: "allPublic", CodeAccess: "disabled", Enabled: true, OwnerID: p.member.ID, Creator: p.member, CreatedAt: now, UpdatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, team := range []string{p.home, p.closing} {
		if err := repo.SetTeamMembership(t.Context(), p.data.Workspace.ID, team, p.data.Viewer.ID, "owner", true); err != nil {
			t.Fatal(err)
		}
		if err := repo.SetTeamMembership(t.Context(), p.data.Workspace.ID, team, p.member.ID, "", false); err != nil {
			t.Fatal(err)
		}
	}
}

// fakeChat connects a chat application whose platform is this test, with one
// group for each team and one for the initiative led by the closing team.
func (p *policyPeers) fakeChat(t *testing.T) {
	t.Helper()
	repo := p.peers.stores[0]
	if err := repo.EnsureChatIntegrationsSchema(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.record = domain.ChatIntegrationRecord{WorkspaceKey: p.workspace, Provider: "lark", ConnectionID: idgen.New("policy-chat-"), AppID: idgen.New("cli_"), TenantKey: idgen.New("tenant-"), BotOpenID: "ou_bot", Connected: true}
	if err := repo.PutChatIntegration(t.Context(), p.record); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(chatCredentials{AppSecret: "secret", EncryptKey: "encrypt", VerificationToken: "verify"})
	if err := repo.PutConnectorSecret(t.Context(), chatCredentialID(p.record), raw, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := repo.PutChatIdentity(t.Context(), p.workspace, p.record.ConnectionID, domain.ChatIdentity{UserID: p.member.ID, OpenID: "ou_member", TenantKey: p.record.TenantKey, AuthenticatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	for _, team := range []string{p.home, p.closing} {
		if err := repo.PutChatBinding(t.Context(), p.workspace, domain.ChatBinding{ID: team + "-binding", ConnectionID: p.record.ConnectionID, ChatID: "oc_" + team, TeamID: team, Enabled: true, Events: chatBindingEvents}); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.PutChatInitiativeBinding(t.Context(), p.workspace, domain.ChatInitiativeBinding{ID: p.ledInitiative + "-binding", ConnectionID: p.record.ConnectionID, ChatID: "oc_initiative", InitiativeID: p.ledInitiative, Enabled: true,
		Authorization: &domain.ChatInitiativeBindingAuthorization{UserID: p.data.Viewer.ID, Role: "workspace_admin"}}); err != nil {
		t.Fatal(err)
	}
	local := http.DefaultTransport
	mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Hostname() == "127.0.0.1":
			return local.RoundTrip(r)
		case strings.Contains(r.URL.Path, "tenant_access_token"):
			return chatTestResponse(200, `{"code":0,"tenant_access_token":"token","expire":7200}`), nil
		case strings.Contains(r.URL.Path, "/im/v1/chats/"):
			return chatTestResponse(200, fmt.Sprintf(`{"code":0,"data":{"external":false,"tenant_key":%q,"chat_mode":"group"}}`, p.record.TenantKey)), nil
		case strings.Contains(r.URL.Path, "/im/v1/messages") && r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			p.mu.Lock()
			p.sent = append(p.sent, string(body))
			p.mu.Unlock()
			return chatTestResponse(200, `{"code":0,"data":{"message_id":"`+idgen.New("om_")+`","chat_id":"oc_any"}}`), nil
		}
		return nil, fmt.Errorf("the test makes no outside request: %s", r.URL.Host)
	})
}

func (p *policyPeers) url(index int) string {
	return []string{p.peers.first.URL, p.peers.second.URL}[index]
}

func (p *policyPeers) get(t *testing.T, client *http.Client, address, bearer, workspace string) (int, string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	if workspace != "" {
		r.Header.Set("X-Workspace-Key", workspace)
	}
	return policyAnswer(t, client, r)
}

func policyAnswer(t *testing.T, client *http.Client, r *http.Request) (int, string) {
	t.Helper()
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(body)
}

// chatJob is one queued message that server index delivers. The queue is in
// the database, so any server may deliver what another one queued.
func (p *policyPeers) chatJob(t *testing.T, index int, kind string, payload any) (bool, string) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	id, repo := idgen.New("chat_job_"), p.peers.stores[index]
	if _, err := repo.EnqueueChatJob(t.Context(), domain.ChatJob{ID: id, WorkspaceKey: p.workspace, ConnectionID: p.record.ConnectionID, Kind: kind, DedupKey: id, Payload: raw, RunAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	jobs, err := repo.ClaimChatJobs(t.Context(), p.workspace, kind, 1, time.Now().UTC().Add(time.Second))
	if err != nil || len(jobs) != 1 || jobs[0].ID != id {
		t.Fatalf("claimed %d jobs: %v", len(jobs), err)
	}
	p.mu.Lock()
	p.sent = nil
	p.mu.Unlock()
	ctx, done := beginIndependentMetadataOutputReads(t.Context())
	defer done()
	err = p.peers.servers[index].processChatJob(ctx, jobs[0])
	if finishErr := repo.FinishChatJob(t.Context(), jobs[0], "completed", time.Time{}, ""); finishErr != nil {
		t.Fatal(finishErr)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Contains(strings.Join(p.sent, ""), withdrawnMarker), fmt.Sprintf("%d messages, error %v", len(p.sent), err)
}

func (p *policyPeers) nextPost(t *testing.T, prefix string) string {
	t.Helper()
	if p.posted == policyPosts {
		t.Fatal("no unposted record is left")
	}
	p.posted++
	return fmt.Sprintf("%s-%d", prefix, p.posted-1)
}

func (p *policyPeers) groupJob(t *testing.T, index int, team string, payload chatNotificationJob) (bool, string) {
	t.Helper()
	bindings, err := p.peers.stores[index].ChatBindings(t.Context(), p.workspace, p.record.ConnectionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, binding := range bindings {
		if binding.TeamID == team {
			payload.BindingID, payload.BindingScope = binding.ID, chatBindingFingerprint(binding)
		}
	}
	return p.chatJob(t, index, "notification", payload)
}

// tool is a tool call of an agent run of the member that is already under way
// on server index.
func (p *policyPeers) tool(t *testing.T, index int, name string, args map[string]any) (bool, string) {
	t.Helper()
	return p.toolAs(t, index, p.member, domain.APIKey{Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{p.home, p.closing}}, name, args)
}

func (p *policyPeers) toolAs(t *testing.T, index int, user domain.User, key domain.APIKey, name string, args map[string]any) (bool, string) {
	t.Helper()
	actor := mcpActor{WorkspaceKey: p.workspace, User: user, APIKey: key}
	ctx := context.WithValue(t.Context(), authUserContextKey{}, actor.User)
	ctx = context.WithValue(ctx, apiKeyContextKey{}, actor.APIKey)
	ctx = store.ContextWithActor(context.WithValue(ctx, workspaceKeyContextKey{}, p.workspace), actor.User)
	ctx, done := beginIndependentMetadataOutputReads(ctx)
	defer done()
	result, err := p.peers.servers[index].callFlowTool(ctx, actor, name, args)
	raw, _ := json.Marshal(result)
	return err == nil && strings.Contains(string(raw), withdrawnMarker), fmt.Sprintf("error %v", err)
}

// loopRun runs the member's loop on server index, as its schedule does, and
// returns what the model was sent.
func (p *policyPeers) loopRun(t *testing.T, index int) (requests []string, status string) {
	t.Helper()
	p.provider.mu.Lock()
	p.provider.inputs, p.provider.tools = nil, nil
	p.provider.replies = []string{`tool:get_issue {"id":"CLO-1"}`, `tool:finish_run {"status":"done","summary":"Read the issue."}`}
	p.provider.mu.Unlock()
	service := p.peers.servers[index]
	run, err := service.startLoopRun(t.Context(), p.workspace, p.loop, loopTrigger{Kind: "schedule", ScheduledAt: time.Now()}, "")
	if err != nil {
		return nil, "not started: " + err.Error()
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		saved, err := p.peers.stores[index].LoopRun(t.Context(), p.workspace, run.ID)
		loopGuards.mu.Lock()
		busy := loopGuards.inFlight[p.loop+"|"]
		loopGuards.mu.Unlock()
		if err == nil && saved.Status != "running" && !busy {
			p.provider.mu.Lock()
			defer p.provider.mu.Unlock()
			return append([]string{}, p.provider.inputs...), saved.Status + " " + saved.Error
		}
		if time.Now().After(deadline) {
			t.Fatalf("loop run did not finish: %v %v", saved.Status, err)
		}
	}
}

func (p *policyPeers) change(t *testing.T, path string, patch map[string]any) {
	t.Helper()
	if status := authRequestStatus(t, p.admin, http.MethodPatch, p.url(0)+path, patch, p.workspace); status != http.StatusOK {
		t.Fatalf("PATCH %s: %d", path, status)
	}
}

func (p *policyPeers) closeTeam(t *testing.T) {
	p.change(t, "/api/workspaces/"+p.workspace+"/teams/"+p.closing, map[string]any{"private": true})
}

func (p *policyPeers) disableSCIM(t *testing.T) {
	p.change(t, "/api/workspace/preferences", map[string]any{"scimEnabled": false})
}

type peerPolicyCase struct {
	name    string
	prepare func(*testing.T, *policyPeers)
	change  func(*policyPeers, *testing.T)
	// use reports whether server index still serves what the change withdrew.
	use func(*testing.T, *policyPeers, int) (bool, string)
}

func peerPolicyCases() []peerPolicyCase {
	scim := func(t *testing.T, p *policyPeers) {
		p.scimSecret = authRequest[store.SCIMToken](t, p.admin, http.MethodPost, p.url(0)+"/api/scim/tokens", map[string]any{"name": "directory"}, p.workspace, http.StatusCreated).Secret
	}
	closing := (*policyPeers).closeTeam
	return []peerPolicyCase{
		{name: "directory read after provisioning is off", prepare: scim, change: (*policyPeers).disableSCIM,
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				status, _ := p.get(t, &http.Client{}, p.url(index)+"/scim/v2/"+p.workspace+"/Users", p.scimSecret, "")
				return status == http.StatusOK, fmt.Sprint(status)
			}},
		{name: "account created after provisioning is off", prepare: scim, change: (*policyPeers).disableSCIM,
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				email := idgen.New("provisioned") + "@example.com"
				body, _ := json.Marshal(map[string]any{"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:User"}, "userName": email, "active": true, "emails": []map[string]any{{"value": email, "primary": true}}})
				r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, p.url(index)+"/scim/v2/"+p.workspace+"/Users", bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				r.Header.Set("Authorization", "Bearer "+p.scimSecret)
				r.Header.Set("Content-Type", "application/scim+json")
				status, answer := policyAnswer(t, &http.Client{}, r)
				return status == http.StatusCreated, fmt.Sprintf("%d %.200s", status, answer)
			}},
		{name: "file of an issue", change: closing,
			prepare: func(t *testing.T, p *policyPeers) {
				var body bytes.Buffer
				form := multipart.NewWriter(&body)
				part, err := form.CreateFormFile("file", "note.txt")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = part.Write([]byte(withdrawnMarker + " file"))
				_ = form.Close()
				r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, p.url(0)+"/api/issues/"+p.issue+"/attachments", &body)
				if err != nil {
					t.Fatal(err)
				}
				r.Header.Set("Content-Type", form.FormDataContentType())
				r.Header.Set("X-Workspace-Key", p.workspace)
				status, answer := policyAnswer(t, p.admin, r)
				var file domain.Attachment
				if err := json.Unmarshal([]byte(answer), &file); status != http.StatusCreated || err != nil || !strings.HasPrefix(file.URL, "/uploads/") {
					t.Fatalf("attachment: %d %.300s", status, answer)
				}
				p.upload = file.URL
			},
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				status, body := p.get(t, p.client, p.url(index)+p.upload, "", "")
				return strings.Contains(body, withdrawnMarker), fmt.Sprint(status)
			}},
		{name: "personal chat message about an issue", change: closing,
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				return p.chatJob(t, index, chatPersonalJobKind, chatPersonalJob{DeliveryID: idgen.New("delivery_"), NotificationID: p.issue + "-notice", UserID: p.member.ID, OpenID: "ou_member"})
			}},
		{name: "issue card in the team's group", change: closing,
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				return p.groupJob(t, index, p.closing, chatNotificationJob{Kind: "issue.created", IssueID: p.nextPost(t, p.issue)})
			}},
		{name: "project update in another team's group", change: closing,
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				return p.groupJob(t, index, p.home, chatNotificationJob{Kind: "project.update_created", ProjectID: p.project, UpdateID: p.nextPost(t, p.project)})
			}},
		{name: "initiative update in the lead team's group", change: closing,
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				return p.groupJob(t, index, p.home, chatNotificationJob{Kind: "initiative.update_created", InitiativeID: p.initiative, UpdateID: p.initiative + "-update"})
			}},
		{name: "initiative update in the initiative's own group", change: closing,
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				return p.chatJob(t, index, "notification", chatNotificationJob{Kind: "initiative.update_created", InitiativeBindingID: p.ledInitiative + "-binding", InitiativeID: p.ledInitiative, UpdateID: p.ledInitiative + "-update"})
			}},
		{name: "loop started after AI is off",
			change: func(p *policyPeers, t *testing.T) {
				p.change(t, "/api/workspace/preferences", map[string]any{"featureFlags": map[string]bool{"ai-agent": false}})
			},
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				requests, status := p.loopRun(t, index)
				return len(requests) > 0, status
			}},
		{name: "issue read by a loop started after the change", change: closing,
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				requests, status := p.loopRun(t, index)
				return strings.Contains(strings.Join(requests, ""), withdrawnMarker), status
			}},
		{name: "issue read by a run under way", change: closing,
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				return p.tool(t, index, "get_issue", map[string]any{"id": "CLO-1"})
			}},
		{name: "team list read by a run under way", change: closing,
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				return p.tool(t, index, "list_teams", map[string]any{})
			}},
		{name: "issue read by an app of all public teams", change: closing,
			prepare: func(t *testing.T, p *policyPeers) {
				app, err := p.peers.stores[0].InstallApplication(t.Context(), p.workspace, domain.ApplicationInstallation{ClientID: idgen.New("policy-app-"), Name: "Reader", Active: true, InstalledBy: p.data.Viewer.ID, AllPublicTeams: true, Scopes: []string{"read"}}, "")
				if err != nil {
					t.Fatal(err)
				}
				p.app = app.UserID
			},
			// The app's task worker resolves the app's access before each tool call.
			use: func(t *testing.T, p *policyPeers, index int) (bool, string) {
				app, closeApp, err := p.peers.servers[index].applicationAccessRead(t.Context(), p.app, "user")
				defer closeApp()
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Contains(app.AccessTeamIDs(), p.closing) {
					return false, "outside the app's teams"
				}
				return p.toolAs(t, index, app.User(), domain.APIKey{CreatorID: app.UserID, SubjectUserID: app.UserID, Actor: "app", Scopes: app.Scopes, TeamRestriction: "selected", TeamIDs: app.AccessTeamIDs(), OAuthClientID: app.ClientID}, "get_issue", map[string]any{"id": "CLO-1"})
			}},
	}
}

// A policy change that one server has answered counts on the other server,
// also for its work outside the freshness check of workspace requests, and
// also when the event about the change is lost.
func TestPeerPolicyChangeCountsOutsideRequests(t *testing.T) {
	var table []string
	for _, mode := range []struct {
		name, sync string
		lost       bool
	}{{"events arrive", "off", false}, {"events arrive, journal sync", "on", false}, {"event lost", "off", true}} {
		for _, tc := range peerPolicyCases() {
			name := mode.name + "/" + tc.name
			result := "NOT RUN"
			t.Run(name, func(t *testing.T) {
				t.Setenv("FLOW_RECORD_PEER_SYNC", mode.sync)
				p := newPolicyPeers(t)
				if tc.prepare != nil {
					tc.prepare(t, p)
				}
				refresh := func() {
					if err := p.peers.servers[1].ensureCurrentWorkspace(t.Context(), p.workspace); err != nil {
						t.Fatalf("refresh: %v", err)
					}
				}
				refresh()
				served, answer := tc.use(t, p, 1)
				if !served {
					// The fixture is written without an event, so a workspace request
					// need not load it.
					state, err := p.peers.stores[1].WorkspacePeerState(t.Context(), p.workspace)
					t.Logf("the fixture is not loaded (current=%v, error %v): %s", state.Current, err, answer)
					if err := p.peers.stores[1].ReloadWorkspace(t.Context(), p.workspace); err != nil {
						t.Fatal(err)
					}
					served, answer = tc.use(t, p, 1)
				}
				if !served {
					t.Fatalf("not served before the change: %s", answer)
				}
				if mode.lost {
					p.peers.stopListening(1)
				}
				// Nothing that ran before the change may refresh the copy after it.
				time.Sleep(300 * time.Millisecond)
				refresh()
				tc.change(p, t)
				answered := time.Now()
				state, err := p.peers.stores[1].WorkspacePeerState(t.Context(), p.workspace)
				if err != nil {
					t.Fatal(err)
				}
				if mode.lost && state.Current {
					t.Fatal("the other server is not behind")
				}
				uses, last, first, refused := 0, time.Duration(0), "", ""
				window, pause := 2*time.Second, time.Duration(0)
				if mode.lost {
					window, pause = 10*time.Second, 100*time.Millisecond
				}
				for time.Since(answered) < window {
					started := time.Since(answered)
					served, answer := tc.use(t, p, 1)
					if uses == 0 {
						first = answer
					}
					if !served {
						state, err := p.peers.stores[1].WorkspacePeerState(t.Context(), p.workspace)
						refused = fmt.Sprintf("current=%v error=%v %.80s", state.Current, err, answer)
						break
					}
					uses, last = uses+1, started
					time.Sleep(pause)
				}
				result = fmt.Sprintf("behind at first=%v served=%d last use started after %v, first answer %.160s", !state.Current, uses, last.Round(time.Millisecond), first)
				if !mode.lost && tc.name != "account created after provisioning is off" {
					time.Sleep(time.Second)
					again, _ := tc.use(t, p, 1)
					state, err := p.peers.stores[1].WorkspacePeerState(t.Context(), p.workspace)
					result += fmt.Sprintf(", then refused (%s), a second later served=%v current=%v error=%v", refused, again, state.Current, err)
				}
				if served, answer := tc.use(t, p, 0); served {
					t.Fatalf("the server that made the change still serves it: %s", answer)
				}
				if status, body := p.get(t, p.admin, p.url(1)+"/api/projects", "", p.workspace); status != http.StatusOK {
					t.Fatalf("projects: %d %.300s", status, body)
				}
				if tc.name != "account created after provisioning is off" {
					stays, _ := tc.use(t, p, 1)
					result += fmt.Sprintf(", old answer after a project list request=%v", stays)
				}
				refresh()
				if served, answer := tc.use(t, p, 1); served {
					t.Fatalf("served after a workspace request refreshed the copy: %s", answer)
				}
				if uses > 0 {
					result = "RED " + result
					t.Error(result)
				} else {
					result = "green " + result
				}
			})
			table = append(table, name+": "+result)
		}
	}
	if t.Failed() {
		t.Error("\n" + strings.Join(table, "\n"))
	} else {
		t.Log("\n" + strings.Join(table, "\n"))
	}
}

// Notification mail that was queued before its recipient lost access to the
// issue is not sent.
func TestNotificationMailFollowsCurrentAccess(t *testing.T) {
	for _, mode := range []string{"single", "digest"} {
		for _, removed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/removed=%v", mode, removed), func(t *testing.T) {
				p := newPolicyPeers(t)
				p.closeTeam(t)
				reader, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Mail reader", idgen.New("mail-reader")+"@example.com", "member", p.closing)
				now := time.Now().UTC()
				due := now.Add(-time.Minute)
				issue := p.newIssue(t, p.admin, p.closing, withdrawnMarker+" mail", nil).ID
				notice := idgen.New("notice_")
				status := map[string]string{"single": "pending", "digest": "digest"}[mode]
				if err := p.peers.stores[0].MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer)), p.workspace, "test.mail_seed", "", nil, func(data *domain.Bootstrap) error {
					data.Notifications = append(data.Notifications, domain.Notification{ID: notice, RecipientID: user.ID, Category: "subscriptions", Type: notificationType("subscriptions"), IssueID: issue, Actor: data.Viewer, CreatedAt: now, UpdatedAt: now})
					data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery_" + notice + "_email", NotificationID: notice, RecipientID: user.ID, Channel: "email", Status: status, NextAttemptAt: &due, CreatedAt: now, UpdatedAt: now})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				read := func() (int, string) {
					return p.get(t, reader, p.url(0)+"/api/issues/"+issue, "", p.workspace)
				}
				if status, body := read(); status != http.StatusOK {
					t.Fatalf("the member cannot read the issue: %d %.300s", status, body)
				}
				if removed {
					authRequest[any](t, p.admin, http.MethodPut, p.url(0)+"/api/workspaces/"+p.workspace+"/teams/"+p.closing+"/members/"+user.ID, map[string]any{"member": false}, "", http.StatusNoContent)
					if status, _ := read(); status == http.StatusOK {
						t.Fatal("the removed member still reads the issue")
					}
				}
				service := p.peers.servers[0]
				mailer, sink := newSinkMailer(t)
				service.mailer = mailer
				if mode == "digest" {
					service.dispatchNotificationDigests(t.Context(), p.workspace, now)
				} else {
					service.dispatchNotificationEmails(t.Context(), p.workspace)
				}
				named := 0
				for _, mail := range sink.take() {
					if strings.Contains(fmt.Sprint(mail), withdrawnMarker) {
						named++
					}
				}
				if want := map[bool]int{false: 1, true: 0}[removed]; named != want {
					t.Fatalf("mails with the issue title = %d, want %d", named, want)
				}
			})
		}
	}
}
