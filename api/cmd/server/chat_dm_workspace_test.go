package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func linkChatDMWorkspace(t *testing.T, f *chatWorkflowFixture, db *scaleDatabase, key, name string) domain.Workspace {
	t.Helper()
	ctx := t.Context()
	data, err := db.repo.CreateWorkspace(store.ContextWithActor(ctx, db.bootstrap(t).Viewer), name, key, "us")
	personalCheck(t, err)
	db.workspaces = append(db.workspaces, key)
	record := f.record
	record.WorkspaceKey = key
	record.ConnectionID += name
	record.AppID += name
	personalCheck(t, db.repo.PutChatIntegration(ctx, record))
	personalCheck(t, db.repo.PutChatIdentity(ctx, key, record.ConnectionID, f.identity))
	return data.Workspace
}

func replaceChatDMWorkspace(t *testing.T, ctx context.Context, f *chatWorkflowFixture, db *scaleDatabase, original domain.Workspace) {
	t.Helper()
	renamed := original
	renamed.URLKey += "-moved"
	write, scope := store.WithColdScope(ctx, "PATCH /api/workspaces/{workspaceKey}")
	defer scope.Close()
	_, err := db.repo.UpdateWorkspace(write, original.URLKey, renamed)
	personalCheck(t, err)
	db.workspaces[len(db.workspaces)-1] = renamed.URLKey
	if linkChatDMWorkspace(t, f, db, original.URLKey, "second").ID == original.ID {
		t.Fatal("expected a new destination")
	}
}

func TestChatDMReplyChecksWorkspaceAtSessionCreation(t *testing.T) {
	f, db, _ := chatFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx, closeReads := beginMetadataOutputReads(ctx)
	defer closeReads()
	key := db.key + "-target"
	original := linkChatDMWorkspace(t, f, db, key, "first")
	command := chatInboundCommand{Kind: "dm_message", OpenID: f.identity.OpenID, ChatID: chatDMTestChat, MessageID: "request",
		Values: map[string]json.RawMessage{"messageType": json.RawMessage(`"text"`), "content": json.RawMessage(`"{\"text\":\"What changed?\"}"`)}}
	dm := chatDMRequest{record: f.record, identity: f.identity, command: command, job: domain.ChatJob{DedupKey: f.record.ConnectionID}, target: chatDMTarget{Workspace: key, ID: original.ID}}
	personalCheck(t, f.s.chatDMStartReply(ctx, dm, ""))
	jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 1, time.Now())
	if err != nil || len(jobs) != 1 {
		t.Fatal("claim", len(jobs), err)
	}
	l := &chatDMReplyLease{s: f.s, cancel: cancel, job: jobs[0]}
	personalCheck(t, json.Unmarshal(l.job.Payload, &l.payload))
	f.s.agent.Enabled, f.s.agent.BaseURL, f.s.agent.Model, f.s.agent.MaxOutputTokens = true, "https://agent.test", "flow-test", 256
	f.s.agentClient = &http.Client{Transport: chatTestTransport(func(*http.Request) (*http.Response, error) {
		return chatTestResponse(http.StatusOK, `{"choices":[{"message":{"content":"Done"},"finish_reason":"stop"}]}`), nil
	})}
	var replaced, locked atomic.Bool
	l.ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		// The agent loads the linked user after the job checkpoints its start.
		if strings.Contains(q, " FROM auth_users WHERE id=?") && l.payload.Started && !replaced.Swap(true) {
			replaceChatDMWorkspace(t, ctx, f, db, original)
		}
		if replaced.Load() && strings.HasPrefix(q, "SELECT workspace_id,") && strings.Contains(q, "viewer") && strings.Contains(q, " FROM workspace_states WHERE workspace_key=?") {
			locked.Store(true)
		}
	})
	if err := f.s.processChatDMReplyJob(l); err != nil && !errors.Is(err, store.ErrAuthForbidden) {
		t.Fatal(err)
	}
	personalCheck(t, db.repo.ReloadWorkspace(ctx, key))
	data, ok := db.repo.WorkspaceMetadataFields(key, "agentSessions")
	if !locked.Load() || !ok || len(data.AgentSessions) != 0 {
		t.Fatalf("session workspace checked=%t, found=%t, sessions=%d", locked.Load(), ok, len(data.AgentSessions))
	}
}

func TestChatDMReplyKeepsDestinationWorkspace(t *testing.T) {
	for _, stage := range []string{"queued", "before run", "before update", "retry", "legacy"} {
		t.Run(stage, func(t *testing.T) {
			f, db, _ := chatFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx, closeReads := beginMetadataOutputReads(ctx)
			defer closeReads()
			key := db.key + "-target"
			original := linkChatDMWorkspace(t, f, db, key, "first")
			replace := func() {
				t.Helper()
				replaceChatDMWorkspace(t, ctx, f, db, original)
			}

			command := chatInboundCommand{Kind: "dm_message", OpenID: f.identity.OpenID, ChatID: chatDMTestChat, MessageID: "request",
				Values: map[string]json.RawMessage{"messageType": json.RawMessage(`"text"`), "content": json.RawMessage(`"{\"text\":\"What changed?\"}"`)}}
			dm := chatDMRequest{record: f.record, identity: f.identity, command: command, job: domain.ChatJob{DedupKey: f.record.ConnectionID}}
			targets, err := f.s.chatDMTargets(ctx, f.record, f.identity)
			personalCheck(t, err)
			var found bool
			if dm.target, found = chatDMFindTarget(targets, key); !found {
				t.Fatal("missing destination")
			}
			if handled, err := f.s.chatDMAuthorize(ctx, &dm); handled || err != nil {
				t.Fatal("destination not authorized", err)
			}
			personalCheck(t, f.s.chatDMStartReply(ctx, dm, ""))
			jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 1, time.Now())
			if err != nil || len(jobs) != 1 {
				t.Fatal("claim", len(jobs), err)
			}
			l := &chatDMReplyLease{s: f.s, ctx: ctx, cancel: cancel, job: jobs[0]}
			personalCheck(t, json.Unmarshal(l.job.Payload, &l.payload))
			if l.payload.Workspace != key {
				t.Fatal("unexpected reply destination", l.payload.Workspace)
			}
			if stage == "retry" {
				l.payload.Final = &chatDMReplyView{Status: "interrupted", Retry: "retry"}
				personalCheck(t, l.update(nil, "", nil))
				replace()
				click := chatInboundCommand{OpenID: command.OpenID, ChatID: command.ChatID, MessageID: "card", ActionID: "retry"}
				action := chatDMAction{Kind: "dm_retry", OpenID: click.OpenID, PersonalChatID: click.ChatID, PersonalMessage: click.MessageID, WorkspaceKey: key, ReplyJobID: l.job.ID}
				personalCheck(t, f.s.chatDMCardAction(ctx, f.record, dm.job, click, domain.ChatAction{UserID: f.identity.UserID}, action))
				jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 1, time.Now())
				if err != nil || len(jobs) != 0 {
					t.Fatal("unexpected retry", len(jobs), err)
				}
				return
			}
			if stage == "legacy" {
				// A checkpoint written before replies carried the destination ID.
				l.payload = chatDMReplyJob{Command: command, UserID: f.identity.UserID, Workspace: key, Started: true,
					CardID: "card", Final: &chatDMReplyView{Status: "done", Text: "Saved answer"}}
				personalCheck(t, l.update(nil, "", nil))
				replace()
				personalCheck(t, f.s.processChatDMReplyJob(l))
				if len(f.patched) != 1 || !strings.Contains(f.patched[0]["content"].(string), "Saved answer") || strings.Contains(string(l.job.Payload), `"workspaceId"`) {
					t.Fatal("legacy delivery or checkpoint changed")
				}
				return
			}

			if stage == "queued" {
				replace()
			} else {
				transport := http.DefaultTransport
				mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
					response, err := transport.RoundTrip(r)
					if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reply") {
						replace()
					}
					return response, err
				})
			}
			if stage == "before update" {
				l.payload.Final = &chatDMReplyView{Status: "done", Text: "Answer"}
			}
			err = f.s.processChatDMReplyJob(l)
			if err != nil && !errors.Is(err, store.ErrAuthForbidden) {
				t.Fatal(err)
			}
			wantPosts := 1
			if stage == "queued" {
				wantPosts = 0
			}
			if l.payload.Started || len(f.sent) != wantPosts || len(f.patched) != 0 {
				t.Fatalf("started=%v posts=%d updates=%d", l.payload.Started, len(f.sent), len(f.patched))
			}
			var saved struct{ WorkspaceID string }
			personalCheck(t, json.Unmarshal(l.job.Payload, &saved))
			if saved.WorkspaceID != original.ID {
				t.Fatal("missing original destination ID")
			}
		})
	}
}

func TestChatDMReplyOnColdServer(t *testing.T) {
	f, db, _ := chatFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx, closeReads := beginMetadataOutputReads(ctx)
	defer closeReads()
	cold := &server{store: openScaleServerTestStore(t, db.config)}
	key := db.key + "-target"
	target := linkChatDMWorkspace(t, f, db, key, "first")
	if _, found := cold.store.WorkspaceSettingsMetadata(key); found {
		t.Fatal("destination already loaded")
	}
	command := chatInboundCommand{OpenID: f.identity.OpenID, ChatID: chatDMTestChat, MessageID: "request",
		Values: map[string]json.RawMessage{"messageType": json.RawMessage(`"text"`), "content": json.RawMessage(`"{\"text\":\"What changed?\"}"`)}}
	dm := chatDMRequest{record: f.record, identity: f.identity, command: command, job: domain.ChatJob{DedupKey: f.record.ConnectionID}}
	targets, err := cold.chatDMTargets(ctx, f.record, f.identity)
	personalCheck(t, err)
	var found bool
	if dm.target, found = chatDMFindTarget(targets, key); !found || dm.target.ID != "" {
		t.Fatal("expected a linked destination without a local ID")
	}
	lookups := 0
	queue := store.WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "SELECT workspace_id FROM workspace_states WHERE ") {
			lookups++
		}
	})
	personalCheck(t, cold.chatDMStartReply(queue, dm, ""))
	if lookups != 1 {
		t.Fatalf("destination lookups: %d", lookups)
	}
	claim := func() *chatDMReplyLease {
		t.Helper()
		jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 1, time.Now())
		if err != nil || len(jobs) != 1 {
			t.Fatal("claim", len(jobs), err)
		}
		l := &chatDMReplyLease{s: f.s, ctx: ctx, cancel: cancel, job: jobs[0]}
		personalCheck(t, json.Unmarshal(l.job.Payload, &l.payload))
		if l.payload.WorkspaceID != target.ID || l.payload.Workspace != key {
			t.Fatal("wrong reply destination")
		}
		return l
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if err := cold.chatDMStartReply(canceled, dm, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled lookup: %v", err)
	}
	first := claim()
	f.s.agent.Enabled, f.s.agent.BaseURL, f.s.agent.Model, f.s.agent.MaxOutputTokens = true, "https://agent.test", "flow-test", 256
	f.s.agentClient = &http.Client{Transport: chatTestTransport(func(*http.Request) (*http.Response, error) {
		return chatTestResponse(http.StatusOK, `{"choices":[{"message":{"content":"Answer delivered"},"finish_reason":"stop"}]}`), nil
	})}
	personalCheck(t, f.s.processChatDMReplyJob(first))
	if len(f.sent) != 1 || len(f.patched) == 0 || !strings.Contains(f.patched[len(f.patched)-1]["content"].(string), "Answer delivered") {
		t.Fatal("missing reply")
	}

	// The destination loads after the retry selects its target, before authorization.
	dm.job.DedupKey += "-interrupted"
	personalCheck(t, cold.chatDMStartReply(ctx, dm, ""))
	interrupted := claim()
	interrupted.payload.Final = &chatDMReplyView{Status: "interrupted", Retry: "retry"}
	personalCheck(t, interrupted.update(nil, "", nil))
	if cold.store.HasWorkspace(key) {
		t.Fatal("destination loaded before retry")
	}
	retry := store.WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "SELECT payload FROM chat_jobs WHERE ") {
			personalCheck(t, cold.store.ReloadWorkspace(ctx, key))
		}
	})
	click := chatInboundCommand{OpenID: command.OpenID, ChatID: command.ChatID, MessageID: "card", ActionID: "retry"}
	action := chatDMAction{Kind: "dm_retry", OpenID: click.OpenID, PersonalChatID: click.ChatID, PersonalMessage: click.MessageID, WorkspaceKey: key, ReplyJobID: interrupted.job.ID}
	personalCheck(t, cold.chatDMCardAction(retry, f.record, dm.job, click, domain.ChatAction{UserID: f.identity.UserID}, action))
	claim()
}

func TestChatDMApprovalRetriesDestinationLookup(t *testing.T) {
	f, db, session := savedWorkerCard(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ctx, closeReads := beginMetadataOutputReads(ctx)
	defer closeReads()
	jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 1, time.Now())
	if err != nil || len(jobs) != 1 {
		t.Fatal("claim", len(jobs), err)
	}
	progress := &chatDeliveryProgress{jobID: jobs[0].ID}
	ctx = context.WithValue(ctx, chatDeliveryProgressKey{}, progress)
	lease := &chatDMReplyLease{s: f.s, ctx: ctx, cancel: cancel, job: jobs[0]}
	personalCheck(t, json.Unmarshal(lease.job.Payload, &lease.payload))
	dm := chatDMRequest{record: f.record, identity: f.identity, job: lease.job, command: lease.payload.Command, target: chatDMTarget{Workspace: db.key}}
	r := &chatDMReply{s: f.s, dm: dm, lease: lease, sessionID: session.ID, cardID: lease.payload.CardID, wake: make(chan struct{}, 1),
		approvals: []chatDMApprovalRequest{{ID: "first", Label: "First"}, {ID: "second", Label: "Second"}}, approvalCards: map[string]chatDMApprovalCardState{}}

	// The first card is already delivered when the second lookup fails.
	failed := false
	progress.beforeSend = func(ctx context.Context) error {
		if len(f.sent) == 1 && !failed {
			failed = true
			return errors.New("destination lookup interrupted")
		}
		_, err := db.repo.WorkspaceIDForKey(ctx, db.key)
		return err
	}
	transport := http.DefaultTransport
	mockChatTransport(t, func(req *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(req)
		if req.Method == http.MethodPatch {
			r.text, r.finished = "Still working", len(f.patched) >= 2
			r.poke()
		}
		return resp, err
	})
	r.poke()
	r.follow(ctx, make(chan struct{}))
	personalCheck(t, ctx.Err())
	personalCheck(t, r.deliveryErr)
	if !failed || len(f.sent) != 2 || r.approvalCards["first"].MessageID == "" || r.approvalCards["second"].MessageID == "" || f.sent[0]["uuid"] == f.sent[1]["uuid"] {
		t.Fatalf("lookup failed=%v, approval posts=%d, delivered=%d", failed, len(f.sent), len(r.approvalCards))
	}
}

func TestChatDMSecondaryIntegrationRead(t *testing.T) {
	f, db, _ := chatFixture(t)
	linkChatDMWorkspace(t, f, db, db.key+"-other", "other")
	targets, err := f.s.chatDMTargets(t.Context(), f.record, f.identity)
	if err != nil || len(targets) != 2 {
		t.Fatalf("linked targets=%d err=%v", len(targets), err)
	}
	if _, err := f.s.chatDMTargets(refusedHookRead(t, "ChatIntegrationByID"), f.record, f.identity); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("temporary read error=%v", err)
	}
	_, err = replayLimitDB(t, db).Exec("UPDATE chat_integrations SET payload=? WHERE connection_id=?", []byte("{"), f.record.ConnectionID+"other")
	personalCheck(t, err)
	targets, err = f.s.chatDMTargets(t.Context(), f.record, f.identity)
	if err != nil || len(targets) != 1 || targets[0].Workspace != db.key {
		t.Fatalf("primary targets=%d err=%v", len(targets), err)
	}
}

func TestChatDMPendingWorkspaceCardRetry(t *testing.T) {
	f, db, _ := chatFixture(t)
	other := linkChatDMWorkspace(t, f, db, db.key+"-second", "second")
	ctx, release := beginMetadataOutputReads(t.Context())
	defer release()
	pending := chatInboundCommand{Kind: "dm_message", MessageID: "om_question", ChatID: chatDMTestChat, OpenID: f.identity.OpenID,
		Values: chatMutationsValues(map[string]string{"messageType": "text", "content": chatTextContent("What changed?")})}
	click := chatInboundCommand{Kind: "card_action", OpenID: pending.OpenID, MessageID: "om_card", ChatID: pending.ChatID}
	for _, key := range []string{db.key, other.URLKey} {
		action := chatDMAction{Kind: "dm_workspace", OpenID: click.OpenID, WorkspaceKey: key, PersonalMessage: click.MessageID, PersonalChatID: click.ChatID, Pending: &pending}
		personalCheck(t, f.s.chatDMPutState(ctx, f.record, f.identity.UserID, chatKey(f.record.ConnectionID, key), action))
	}
	choose := func(key string) domain.ChatJob {
		t.Helper()
		event := f.cardTriggerEvent(click.OpenID, click.ChatID, click.MessageID, chatKey(f.record.ConnectionID, key), "", "evt_"+key, nil)
		if w := f.callback(t, event, time.Now(), true); w.Code != http.StatusOK {
			t.Fatalf("card status=%d", w.Code)
		}
		jobs, err := db.repo.ClaimChatJobs(ctx, db.key, "inbound", 10, time.Now())
		if err != nil || len(jobs) != 1 {
			t.Fatalf("choice jobs=%d err=%v", len(jobs), err)
		}
		return jobs[0]
	}
	run := func(job domain.ChatJob) error {
		var command chatInboundCommand
		personalCheck(t, json.Unmarshal(job.Payload, &command))
		return f.s.processChatInbound(ctx, f.record, job, command)
	}
	transport := http.DefaultTransport
	fail := true
	mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
		if fail && r.Method == http.MethodPatch {
			fail = false
			return chatTestResponse(http.StatusServiceUnavailable, `{"code":1}`), nil
		}
		return transport.RoundTrip(r)
	})
	first := choose(db.key)
	if err := run(first); err == nil || fail {
		t.Fatal("expected first card update to fail")
	}
	retryAt := time.Now().Add(time.Minute)
	personalCheck(t, db.repo.FinishChatJob(ctx, first, "pending", retryAt, "card edit"))
	second := choose(other.URLKey)
	personalCheck(t, run(second))
	personalCheck(t, db.repo.FinishChatJob(ctx, second, "completed", time.Time{}, ""))
	jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 10, time.Now())
	if err != nil || len(jobs) != 1 || jobs[0].DedupKey != second.DedupKey {
		t.Fatalf("second choice replies=%d err=%v", len(jobs), err)
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	lease := &chatDMReplyLease{s: f.s, ctx: work, cancel: cancel, job: jobs[0]}
	personalCheck(t, json.Unmarshal(lease.job.Payload, &lease.payload))
	if lease.payload.WorkspaceID != other.ID || lease.payload.Command.MessageID != pending.MessageID {
		t.Fatal("wrong workspace or pending message")
	}
	f.s.agent.Enabled, f.s.agent.BaseURL, f.s.agent.Model, f.s.agent.MaxOutputTokens = true, "https://agent.test", "flow-test", 256
	var calls atomic.Int32
	f.s.agentClient = &http.Client{Transport: chatTestTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return chatTestResponse(http.StatusOK, `{"choices":[{"message":{"content":"Answer delivered"},"finish_reason":"stop"}]}`), nil
	})}
	personalCheck(t, f.s.processChatDMReplyJob(lease))
	personalCheck(t, db.repo.FinishChatJob(ctx, lease.job, "completed", time.Time{}, ""))
	personalCheck(t, db.repo.ReleaseChatReplyLeases(ctx, lease.job))
	retry, err := db.repo.ClaimChatJobs(ctx, db.key, "inbound", 10, retryAt)
	if err != nil || len(retry) != 1 || retry[0].ID != first.ID || retry[0].Attempts != 2 {
		t.Fatalf("retry jobs=%d err=%v", len(retry), err)
	}
	personalCheck(t, run(retry[0]))
	if got, err := f.s.chatDMPreference(ctx, f.record, f.identity); err != nil || got != other.URLKey {
		t.Fatalf("preference after retry=%q err=%v", got, err)
	}
	if jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 10, time.Now()); err != nil || len(jobs) != 0 || calls.Load() != 1 {
		t.Fatalf("calls=%d extra replies=%d err=%v", calls.Load(), len(jobs), err)
	}
}
