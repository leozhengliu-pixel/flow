package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const chatDMReplyJobKind = "dm_reply"

type chatDMReplyJob struct {
	Command   chatInboundCommand `json:"command"`
	UserID    string             `json:"userId"`
	Workspace string             `json:"workspace"`
	SessionID string             `json:"sessionId,omitempty"`
	ThreadKey string             `json:"threadKey"`
	MessageID string             `json:"messageId,omitempty"`
	CardID    string             `json:"cardId,omitempty"`
	Chinese   bool               `json:"chinese,omitempty"`
	Started   bool               `json:"started,omitempty"`
	Final     *chatDMReplyView   `json:"final,omitempty"`
	// The destination can differ from the workspace that owns the queue.
	WorkspaceID string `json:"workspaceId,omitempty"`
	// Group is set for a mention in a group (chat_group_agent.go).
	Group *chatGroupReply `json:"group,omitempty"`
}

// The mutex orders checkpoints, heartbeats and platform writes. Every write
// renews the claim first and has a timeout shorter than its one-minute lease.
type chatDMReplyLease struct {
	mu      sync.Mutex
	s       *server
	ctx     context.Context
	cancel  context.CancelFunc
	job     domain.ChatJob
	payload chatDMReplyJob
}

func (l *chatDMReplyLease) checkpoint(ctx context.Context, thread string) (bool, error) {
	raw, err := json.Marshal(l.payload)
	if err != nil {
		return false, err
	}
	return l.s.store.CheckpointChatReplyJob(ctx, &l.job, raw, thread, time.Now())
}

func (l *chatDMReplyLease) update(change func(*chatDMReplyJob), thread string, deliver func(context.Context) error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	ctx, cancel := context.WithTimeout(l.ctx, 10*time.Second)
	defer cancel()
	if change != nil {
		change(&l.payload)
	}
	ok, err := l.checkpoint(ctx, thread)
	if err != nil {
		l.cancel()
		return err
	}
	if !ok {
		return errChatDMThreadBusy
	}
	if deliver != nil {
		return deliver(ctx)
	}
	return nil
}

var errChatDMThreadBusy = errors.New("chat thread is answering another message")

func chatDMReplyThreadKey(dm chatDMRequest, sessionID string) string {
	if sessionID != "" {
		return chatKey(dm.target.Workspace, "session", sessionID)
	}
	if dm.group != nil {
		// Each member of a group thread has their own chat of it.
		return chatKey(dm.record.ConnectionID, dm.group.Root, dm.command.OpenID, "group")
	}
	root := firstNonEmpty(chatString(dm.command.Values, "rootId"), chatString(dm.command.Values, "parentId"), dm.command.MessageID)
	return chatKey(dm.record.ConnectionID, root, "message")
}

func (l *chatDMReplyLease) sessionStarted(sessionID, messageID string) error {
	return l.update(func(p *chatDMReplyJob) {
		p.SessionID, p.MessageID = sessionID, messageID
	}, chatKey(l.payload.Workspace, "session", sessionID), nil)
}

func (s *server) startChatDMReplyJobs(ctx context.Context, workspace string) error {
	for range 4 {
		if chatTickEnding(ctx) {
			return nil
		}
		jobs, closedReply, err := s.store.ClaimChatJobBatch(ctx, workspace, chatDMReplyJobKind, 1, time.Now())
		if err != nil {
			return err
		}
		if len(jobs) == 0 {
			if closedReply {
				continue
			}
			return nil
		}
		job := jobs[0]
		chatDMReplies.Add(1)
		if !s.goBackground(func(context.Context) {
			defer chatDMReplies.Done()
			progress := &chatDeliveryProgress{jobID: job.ID}
			lifetime, stop := s.detachedContext(ctx)
			defer stop()
			parent := context.WithValue(lifetime, chatDeliveryProgressKey{}, progress)
			if s.store.BoundedMetadataEnabled() {
				var close func()
				parent, close = beginIndependentMetadataOutputReads(parent)
				defer close()
			}
			runCtx, cancel := context.WithTimeout(parent, chatDMRunLimit)
			defer cancel()
			if s.coordinationContext != nil {
				stop := context.AfterFunc(s.coordinationContext, cancel)
				defer stop()
			}
			lease := &chatDMReplyLease{s: s, ctx: runCtx, cancel: cancel, job: job}
			if err := json.Unmarshal(job.Payload, &lease.payload); err != nil {
				_ = s.store.FinishChatJob(runCtx, job, "failed", time.Time{}, "Invalid DM reply job")
				return
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				ticker := time.NewTicker(10 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-runCtx.Done():
						return
					case <-ticker.C:
						if lease.update(nil, "", nil) != nil {
							return
						}
					}
				}
			}()
			err := s.processChatDMReplyJob(lease)
			// Cancellation leaves the processing job for a successor. Never
			// acknowledge a run whose ownership or server lifetime ended.
			lease.mu.Lock()
			if runCtx.Err() == nil {
				status, runAt, message := "completed", time.Time{}, ""
				var platform *chatPlatformError
				if err != nil {
					errors.As(err, &platform)
					status, message = "pending", "DM reply delivery failed"
					var withinWindow bool
					runAt, withinWindow = progress.nextAttempt(time.Now(), 15*time.Second, platform)
					// Once the reply has a card ID, retries update it in place.
					if lease.payload.CardID == "" && !withinWindow {
						platform = &chatPlatformError{WindowExpired: true}
					}
					if chatJobFinal(err, lease.job) || platform != nil && platform.WindowExpired {
						status = "failed"
					}
					if platform != nil && (platform.WindowExpired || platform.SendTimedOut) {
						message = platform.Error()
					}
				}
				if finishErr := s.store.FinishChatJob(runCtx, lease.job, status, runAt, message); finishErr != nil {
					log.Printf("Chat DM reply completion: %v", finishErr)
				} else {
					// Only a pending retry can resume an unfinished run.
					if status != "pending" || lease.payload.Final != nil || !lease.payload.Started {
						_ = s.store.ReleaseChatReplyLeases(runCtx, lease.job)
					}
					if platform != nil && !platform.Retryable || err == nil && progress.sent {
						healthCtx, healthCancel := context.WithTimeout(runCtx, 5*time.Second)
						_ = s.chatDeliveryHealth(healthCtx, lease.job, platform, err == nil)
						healthCancel()
					}
				}
			}
			lease.mu.Unlock()
			cancel()
			<-done
		}) {
			chatDMReplies.Done()
			return context.Canceled
		}
	}
	return nil
}

func (s *server) processChatDMReplyJob(l *chatDMReplyLease) error {
	l.mu.Lock()
	p, job := l.payload, l.job
	l.mu.Unlock()
	checkWorkspace := func(ctx context.Context) error {
		if p.WorkspaceID == "" {
			return nil
		}
		id, err := s.store.WorkspaceIDForKey(ctx, p.Workspace)
		if err == nil && id != p.WorkspaceID {
			return store.ErrAuthForbidden
		}
		return err
	}
	if err := checkWorkspace(l.ctx); err != nil {
		return err
	}
	if p.WorkspaceID != "" {
		progress, _ := l.ctx.Value(chatDeliveryProgressKey{}).(*chatDeliveryProgress)
		if progress == nil {
			progress = &chatDeliveryProgress{}
			l.ctx = context.WithValue(l.ctx, chatDeliveryProgressKey{}, progress)
		}
		progress.beforeSend = checkWorkspace
	}
	record, err := s.chatJobIntegration(l.ctx, job)
	if err != nil {
		return err
	}
	if !record.Connected {
		// The tenant authorization lapsed after the message was queued: the
		// app may not send, so nothing can answer.
		chatLogDirectMessage(l.ctx, record, job, "dm_reply_integration_disconnected")
		return nil
	}
	identity, linked, err := s.chatDMLinked(l.ctx, record, p.Command.OpenID)
	if err != nil {
		return err
	}
	dm := chatDMRequest{record: record, identity: identity, command: p.Command, job: job, zh: p.Chinese, group: p.Group}
	targets, err := s.chatDMTargets(l.ctx, record, identity)
	if err != nil {
		return err
	}
	target, found := chatDMFindTarget(targets, p.Workspace)
	dm.target = target
	if !linked || identity.UserID != p.UserID || !found {
		chatLogDirectMessage(l.ctx, record, job, "dm_reply_unlinked")
		view := chatDMReplyView{Status: "stopped", Failure: chatDMText(p.Chinese, "Stopped: this chat account is no longer linked to Flow.", "已停止：这个聊天账号已不再关联 Flow。")}
		return s.chatDMDeliverReplyFinal(l, dm, view)
	}
	if handled, err := s.chatDMAuthorize(l.ctx, &dm); handled {
		if err != nil || p.CardID == "" {
			return err
		}
		return s.chatDMDeliverReplyFinal(l, dm, chatDMReplyView{Status: "stopped", Failure: chatDMText(dm.zh, "This conversation is no longer available here. Open Flow to continue.", "此对话已无法在这里继续，请在 Flow 中打开。")})
	}
	if p.Final != nil {
		if workerChatMessage(p.MessageID) {
			read, err := s.store.ReadAgentConversation(l.ctx, p.Workspace, p.UserID, p.SessionID, false)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			current := false
			if read != nil {
				current = read.Session.ID == p.SessionID && slices.ContainsFunc(read.Session.Messages, func(message domain.AgentMessage) bool {
					return message.ID == p.MessageID && message.Role == "assistant" && message.Status != agentMessageStreaming
				})
				read.Close()
			}
			if !current {
				return s.chatDMDeliverReplyFinal(l, dm, chatDMReplyView{Status: "stopped"})
			}
		}
		return s.chatDMDeliverReplyFinal(l, dm, *p.Final)
	}
	if p.Started {
		if workerChatMessage(p.MessageID) {
			if err := l.update(nil, chatKey(p.Workspace, "session", p.SessionID), nil); err != nil {
				return err
			}
			return s.chatDMResumeWorkerReply(l, dm, p)
		}
		read, err := s.store.ReadAgentConversation(l.ctx, p.Workspace, p.UserID, p.SessionID, true)
		if err != nil && !isNoRows(err) {
			return err
		} else if read != nil {
			defer read.Close()
			if loaded := read.Session; loaded.ID == p.SessionID {
				for _, message := range loaded.Messages {
					if message.ID != p.MessageID || message.Status == agentMessageStreaming {
						continue
					}
					view := chatDMFinalView(domain.AgentSession{Messages: []domain.AgentMessage{message}}, dm.zh)
					if view.Status == "done" {
						view.Link = s.chatDMWorkspaceURL(p.Workspace, "/agent/"+url.PathEscape(loaded.SlugID))
						return s.chatDMDeliverReplyFinal(l, dm, view)
					}
				}
			}
		}
		// Do not replay a possibly side-effecting agent call after a crash.
		// The explicit Retry is itself a deduplicated job.
		if err := s.chatDMInterruptSavedReply(l, dm); err != nil {
			return err
		}
		view := chatDMReplyView{Status: "interrupted", Retry: "chat_action_" + chatKey(l.job.ID, "retry")}
		return s.chatDMDeliverReplyFinal(l, dm, view)
	}
	if err := l.update(nil, p.ThreadKey, nil); err != nil {
		if !errors.Is(err, errChatDMThreadBusy) {
			return err
		}
		chatLogDirectMessage(l.ctx, record, job, "dm_reply_conversation_busy")
		view := chatDMReplyView{Status: "stopped", Failure: chatDMText(dm.zh, "Flow is still answering your previous message in this conversation. Reply again when it has finished.", "Flow 还在回复这段对话中的上一条消息，请等它完成后再回复。")}
		return s.chatDMDeliverReplyFinal(l, dm, view)
	}
	text, resources, _ := chatDMContent(chatString(p.Command.Values, "messageType"), chatRawString(p.Command.Values, "content"))
	if dm.group != nil {
		// The mention's text, with the bot's mention removed and members'
		// mentions as names; the group's messages are the agent's context.
		text = p.Command.Text
	}
	attachments, problem, err := s.chatDMAttachments(l.ctx, record, p.Command.MessageID, resources, dm.zh)
	if err != nil {
		return err
	}
	if problem != "" {
		chatLogDirectMessage(l.ctx, record, job, "dm_reply_attachment_refused")
		return s.chatDMDeliverReplyFinal(l, dm, chatDMReplyView{Status: "failed", Failure: problem})
	}
	if strings.TrimSpace(text) == "" {
		text = chatDMText(dm.zh, "See the attached file.", "请看附件。")
	}
	if err := s.chatDMEnsureReplyCard(l, dm, chatDMReplyView{Status: "working"}); err != nil {
		return err
	}
	if dm.group != nil {
		groupContext := s.chatGroupContext(l.ctx, dm)
		dm.context = &groupContext
	}
	if err := checkWorkspace(l.ctx); err != nil {
		return err
	}
	if err := l.update(func(p *chatDMReplyJob) { p.Started = true }, "", nil); err != nil {
		return err
	}
	path := "/api/agent/sessions/stream"
	var body any = agentSessionInput{Message: text, Location: "page", Attachments: attachments}
	if p.SessionID != "" {
		path = "/api/agent/sessions/" + url.PathEscape(p.SessionID) + "/messages/stream"
		body = agentMessageInput{Message: text, Attachments: attachments}
	}
	r := &chatDMReply{s: s, dm: dm, lease: l, cardID: l.payload.CardID, sessionID: p.SessionID, wake: make(chan struct{}, 1), approvalCards: map[string]chatDMApprovalCardState{}, resolved: map[string]string{}}
	ctx := store.WithDeliveryWorkspace(l.ctx, p.WorkspaceID)
	r.run(ctx, http.MethodPost, path, body)
	return r.deliveryErr
}

// Worker replies outlive the API request. Follow the saved reply rather than
// starting another run; polling also works when no peer events reach us.
func (s *server) chatDMResumeWorkerReply(l *chatDMReplyLease, dm chatDMRequest, p chatDMReplyJob) (err error) {
	r := &chatDMReply{s: s, dm: dm, lease: l, cardID: p.CardID, sessionID: p.SessionID, wake: make(chan struct{}, 1), approvalCards: map[string]chatDMApprovalCardState{}, resolved: map[string]string{}}
	done := make(chan struct{})
	go r.follow(l.ctx, done)
	defer func() {
		<-done
		if err == nil {
			err = r.deliveryErr
		}
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	seen := map[string]bool{}
	for {
		read, err := s.store.ReadAgentConversation(l.ctx, p.Workspace, p.UserID, p.SessionID, true)
		if errors.Is(err, sql.ErrNoRows) {
			goto stopped
		}
		if err != nil {
			l.cancel()
			return err
		}
		if loaded := read.Session; loaded.ID == p.SessionID {
			for _, message := range loaded.Messages {
				if message.ID != p.MessageID {
					continue
				}
				matched := domain.AgentSession{Messages: []domain.AgentMessage{message}}
				view := chatDMFinalView(matched, dm.zh)
				settled := message.Status != agentMessageStreaming
				if !settled {
					// Only display data survives a streaming poll.
					view.Text = strings.Clone(chatTruncateText(view.Text, 12000))
					for i, step := range view.Steps {
						view.Steps[i] = chatDMStep{Label: strings.Clone(chatTruncateText(step.Label, 2048)), Status: strings.Clone(step.Status)}
					}
				}
				r.mu.Lock()
				r.text, r.steps, r.slug = view.Text, view.Steps, strings.Clone(loaded.SlugID)
				for _, part := range message.Parts {
					if call := part.ToolCall; call != nil && call.ApprovalID != "" && !seen[call.ApprovalID] && part.Status == "pending" {
						id := strings.Clone(call.ApprovalID)
						seen[id] = true
						r.approvals = append(r.approvals, chatDMApprovalRequest{ID: id, Label: strings.Clone(chatTruncateText(chatDMToolLabel(call), 2048)), Preview: strings.Clone(chatDMApprovalPreview(call, dm.zh))})
					}
				}
				if settled {
					r.final, r.finished = &matched, true
				}
				r.mu.Unlock()
				r.poke()
				if settled {
					if !registerRequestReadClose(l.ctx, read.Close) {
						<-done
						read.Close()
					}
					return nil
				}
				read.Close()
				if run, info, ok := s.workerChatRunOf(l.ctx, p.Workspace, p.SessionID, p.MessageID); ok {
					s.expireWorkerChatRun(l.ctx, run, info, time.Now())
				}
				goto wait
			}
		}
		read.Close()
	stopped:
		r.mu.Lock()
		r.finished, r.text, r.steps, r.sessionID = true, "", nil, ""
		r.slug, r.approvals = "", nil
		r.mu.Unlock()
		r.poke()
		return nil
	wait:
		select {
		case <-l.ctx.Done():
			return l.ctx.Err()
		case <-done:
			return r.deliveryErr
		case <-ticker.C:
		}
	}
}

func (s *server) chatDMEnsureReplyCard(l *chatDMReplyLease, dm chatDMRequest, view chatDMReplyView) error {
	return l.update(nil, "", func(ctx context.Context) error {
		if l.payload.CardID != "" {
			return nil
		}
		id, _, err := s.chatDMPost(ctx, dm, dm.job.DedupKey+":reply", chatDMReplyCardFor(dm, view), false)
		if err != nil {
			return err
		}
		l.payload.CardID = id
		var owned bool
		owned, err = l.checkpoint(ctx, chatKey(dm.record.ConnectionID, id, "message"))
		if err == nil && !owned {
			err = errChatDMThreadBusy
		}
		return err
	})
}

func (s *server) chatDMDeliverReplyFinal(l *chatDMReplyLease, dm chatDMRequest, view chatDMReplyView) error {
	view.Text = chatTruncateText(view.Text, 12000)
	if err := s.chatDMEnsureReplyCard(l, dm, view); err != nil {
		return err
	}
	if err := l.update(func(p *chatDMReplyJob) { p.Final = &view }, "", func(ctx context.Context) error {
		if l.payload.SessionID != "" && view.Status != "stopped" && dm.identity.UserID == l.payload.UserID {
			reply := dm
			reply.target.Workspace = l.payload.Workspace
			s.chatDMRememberReply(ctx, reply, l.payload.SessionID, l.payload.CardID)
		}
		if view.Retry != "" {
			action := chatDMAction{Kind: "dm_retry", OpenID: dm.command.OpenID, PersonalChatID: dm.command.ChatID, PersonalMessage: l.payload.CardID, WorkspaceKey: l.payload.Workspace, SessionID: l.payload.SessionID, ReplyJobID: l.job.ID, Chinese: dm.zh}
			if dm.group != nil {
				action.Group, action.Approver = true, s.chatGroupMemberName(ctx, dm.identity.UserID)
			}
			raw, _ := json.Marshal(action)
			if err := s.store.PutChatAction(ctx, domain.ChatAction{ID: view.Retry, WorkspaceKey: dm.record.WorkspaceKey, ConnectionID: dm.record.ConnectionID, UserID: dm.identity.UserID, Payload: raw, ExpiresAt: time.Now().Add(chatDMStateLifetime)}); err != nil {
				return err
			}
		}
		return s.chatDMUpdate(ctx, dm.record, l.payload.CardID, chatDMReplyCardFor(dm, view))
	}); err != nil {
		return err
	}
	return s.chatGroupRecordAnswer(l.ctx, dm, l.payload.CardID, view)
}

func (s *server) chatDMInterruptSavedReply(l *chatDMReplyLease, dm chatDMRequest) error {
	err := l.update(nil, "", func(ctx context.Context) error {
		p := l.payload
		if p.SessionID == "" || p.MessageID == "" {
			return nil
		}
		s.stopAgentRun(p.Workspace, p.SessionID)
		mutationCtx := withAgentReplyFields(store.ContextWithActor(ctx, domain.User{ID: p.UserID}))
		mutate := func(data *domain.Bootstrap) error {
			for index := range data.AgentSessions {
				session := &data.AgentSessions[index]
				if session.ID != p.SessionID || session.UserID != p.UserID {
					continue
				}
				if interruptAgentLiveMessages(data, session, agentReasonConnectionLost, func(message domain.AgentMessage) bool {
					return message.ID == p.MessageID && !workerChatMessage(message.ID)
				}) {
					return nil
				}
			}
			return store.ErrNoMutation
		}
		scope := store.AgentSessionLifecycleScope{
			ID: p.SessionID, OwnerID: &p.UserID, MessageID: &p.MessageID,
			AppendActivities: true, StreamingMessages: true,
		}
		return s.store.MutateAgentSessionLifecycle(mutationCtx, p.Workspace, "agent.message_completed", p.SessionID, scope, mutate)
	})
	if errors.Is(err, store.ErrNoMutation) {
		return nil
	}
	return err
}
