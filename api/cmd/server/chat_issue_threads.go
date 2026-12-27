package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Issue threads: everything a group hears about one issue goes into one
// message thread. The first message about the issue (its card, or the
// member's create command it answered) is the thread's root; later
// notifications reply to it. Flow comments on the issue are mirrored into the
// thread, edits and deletions are reflected on the mirrored message, and a
// linked member's reply in the thread becomes a Flow comment written as them,
// with their own permissions, when the group's binding allows updates.
//
// The mapping is generic (resource type and ID ↔ root message; item ↔
// message, store/chat_threads.go): every item records the side it started
// on, so a reply imported from the thread is never posted back to it, and the
// bot never imports its own messages (they are not sent by a user).

const (
	chatThreadReplyKind    = "thread_reply"
	chatThreadItemComment  = "comment"
	chatThreadItemLinkCard = "link_prompt"
	// chatThreadSyncLimit bounds the messages one sync posts; the next event
	// continues.
	chatThreadSyncLimit = 20
	// chatThreadCommentLimit bounds a comment imported from a reply.
	chatThreadCommentLimit = 10000
)

type chatThreadMessageResult struct {
	Data struct {
		MessageID string `json:"message_id"`
		RootID    string `json:"root_id"`
		ThreadID  string `json:"thread_id"`
		ChatID    string `json:"chat_id"`
	} `json:"data"`
}

// chatMessageGone: the platform refused a reply or an update because the
// message was recalled or deleted (or cannot carry a thread).
func chatMessageGone(err error) bool {
	var platform *chatPlatformError
	if !errors.As(err, &platform) {
		return false
	}
	switch platform.Code {
	case 230011, 230110, 230054:
		return true
	}
	return platform.Status == http.StatusNotFound
}

func (s *server) chatPostMessage(ctx context.Context, record domain.ChatIntegrationRecord, path string, body map[string]any) (chatThreadMessageResult, error) {
	var result chatThreadMessageResult
	if err := s.chatWorkflowRequest(ctx, record, http.MethodPost, path, body, &result); err != nil {
		return result, err
	}
	if result.Data.MessageID == "" {
		return result, errorsChatResponse()
	}
	return result, nil
}

func chatReplyPath(messageID string) string {
	return "/open-apis/im/v1/messages/" + url.PathEscape(messageID) + "/reply"
}

type chatThreadStart struct {
	syncFrom     time.Time
	replacedRoot string
	waiting      []domain.ChatThreadItem
	incomplete   bool
}

type chatCommentSendKey struct{}

// Recheck the stored destination and issue after token and request-slot waits.
// The caller has already checked the group's platform membership.
func (s *server) chatIssueSendCheck(ctx context.Context, record domain.ChatIntegrationRecord, binding domain.ChatBinding, issueID string, comment bool) (context.Context, func()) {
	progress, _ := ctx.Value(chatDeliveryProgressKey{}).(*chatDeliveryProgress)
	if progress == nil {
		progress = &chatDeliveryProgress{}
		ctx = context.WithValue(ctx, chatDeliveryProgressKey{}, progress)
	}
	previous := progress.beforeSend
	progress.beforeSend = func(ctx context.Context) error {
		bindings, err := s.store.ChatBindings(ctx, record.WorkspaceKey, record.ConnectionID)
		if err != nil {
			return err
		}
		for _, current := range bindings {
			if current.ID != binding.ID || !current.Enabled || current.RevokedAt != nil || chatBindingFingerprint(current) != chatBindingFingerprint(binding) || comment && !slices.Contains(current.Events, "comment.created") {
				continue
			}
			issue, err := s.store.IssueRecord(ctx, record.WorkspaceKey, issueID)
			if err != nil {
				return err
			}
			if chatIssueMatchesBinding(issue, current) {
				if item, ok := ctx.Value(chatCommentSendKey{}).(domain.ChatThreadItem); ok && !s.store.ChatCommentCurrent(ctx, record.WorkspaceKey, current, issueID, item) {
					return &chatPlatformError{Retryable: true}
				}
				return nil
			}
		}
		return store.ErrAuthForbidden
	}
	return ctx, func() { progress.beforeSend = previous }
}

// chatSendInIssueThread posts a message about an issue to the binding's group,
// in the issue's thread: as a reply to the thread's root when there is one; to
// the member's source message when the issue answers it; or as a new message
// that starts the thread. A root that is gone starts a new thread. message is
// the platform body without its addressing (msg_type, content).
func (s *server) chatSendInIssueThread(ctx context.Context, record domain.ChatIntegrationRecord, binding domain.ChatBinding, issueID, key, sourceMessage string, message map[string]any, start chatThreadStart) (string, error) {
	if progress, _ := ctx.Value(chatDeliveryProgressKey{}).(*chatDeliveryProgress); progress == nil || progress.beforeSend == nil {
		var restore func()
		ctx, restore = s.chatIssueSendCheck(ctx, record, binding, issueID, false)
		defer restore()
	}
	// A replacement is a new message. Save its predecessor with the
	// thread so replaying this job after saving the root uses the same ID.
	uuid := func(replaced string) string {
		if replaced != "" {
			return chatKey(key, "restart", replaced, "send")[:32]
		}
		return chatKey(key, "send")[:32]
	}
	thread, err := s.store.ChatThread(ctx, record.WorkspaceKey, record.ConnectionID, binding.ChatID, domain.ChatThreadResourceIssue, issueID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err == nil && thread.RootMessageID != start.replacedRoot {
		if len(start.waiting) > 0 {
			return "", store.ErrNoMutation
		}
		body := chatMergeBody(message, map[string]any{"reply_in_thread": true, "uuid": uuid(thread.ReplacedRootID)})
		result, sendErr := s.chatPostMessage(ctx, record, chatReplyPath(thread.RootMessageID), body)
		if sendErr == nil {
			return result.Data.MessageID, nil
		}
		if !chatMessageGone(sendErr) {
			return "", sendErr
		}
		// PutChatThread replaces the old thread and its items together.
		start.replacedRoot, sourceMessage = thread.RootMessageID, ""
	}
	var result chatThreadMessageResult
	root := ""
	if sourceMessage != "" {
		body := chatMergeBody(message, map[string]any{"reply_in_thread": true, "uuid": uuid("")})
		result, err = s.chatPostMessage(ctx, record, chatReplyPath(sourceMessage), body)
		if err != nil && !chatMessageGone(err) {
			return "", err
		}
		if err == nil {
			root = firstNonEmpty(result.Data.RootID, sourceMessage)
		} else {
			start.replacedRoot = sourceMessage
		}
	}
	if root == "" {
		body := chatMergeBody(message, map[string]any{"receive_id": binding.ChatID, "uuid": uuid(start.replacedRoot)})
		result, err = s.chatPostMessage(ctx, record, "/open-apis/im/v1/messages?receive_id_type=chat_id", body)
		if err != nil {
			return "", err
		}
		root = result.Data.MessageID
	}
	if start.syncFrom.IsZero() {
		start.syncFrom = time.Now().UTC()
	}
	_, err = s.store.PutChatThread(ctx, record.WorkspaceKey, domain.ChatThread{ConnectionID: record.ConnectionID, ChatID: binding.ChatID, ResourceType: domain.ChatThreadResourceIssue, ResourceID: issueID, RootMessageID: root, ReplacedRootID: start.replacedRoot, PlatformThreadID: result.Data.ThreadID, BindingID: binding.ID, SyncFrom: start.syncFrom}, start.waiting...)
	return result.Data.MessageID, err
}

func chatMergeBody(base, extra map[string]any) map[string]any {
	result := make(map[string]any)
	for key, value := range base {
		result[key] = value
	}
	for key, value := range extra {
		result[key] = value
	}
	return result
}

// chatCommentCard is a Flow comment as a thread message: its author and text.
// Only the comment itself is shown; the card is updated in place on edits
// and deletions. Texts are in the group's language; the author is named by
// chatPersonLabel, read from directory when it has them.
func chatCommentCard(language string, comment domain.Comment, note string, directory []domain.User) map[string]any {
	author := firstNonEmpty(chatPersonLabel(&comment.User, directory), chatT(language, "comment_heading_unknown"))
	if comment.BotActor != nil && comment.BotActor.Name != "" {
		author = comment.BotActor.Name
	}
	heading := chatT(language, "commented", author)
	if comment.ParentID != nil {
		heading = chatT(language, "replied", author)
	}
	elements := []map[string]any{chatCardText(heading), chatCardText(chatTruncateText(strings.TrimSpace(comment.Body), 2000))}
	if note != "" {
		elements = append(elements, chatCardText(note))
	}
	return map[string]any{"config": map[string]bool{"wide_screen_mode": true, "update_multi": true}, "elements": elements}
}

func chatNoticeCard(text string) map[string]any {
	return map[string]any{"config": map[string]bool{"wide_screen_mode": true, "update_multi": true}, "elements": []map[string]any{chatCardText(text)}}
}

func chatInteractive(card map[string]any) map[string]any {
	content, _ := json.Marshal(card)
	return map[string]any{"msg_type": "interactive", "content": string(content)}
}

// chatSyncIssueComments mirrors the issue's Flow comments into its thread in
// the binding's group: new comments are posted, edits update the posted
// message, deletions are noted. A comment that came from this thread is not
// posted back. A new comment on an issue without a thread starts one with the
// issue's card.
func (s *server) chatSyncIssueComments(ctx context.Context, record domain.ChatIntegrationRecord, binding domain.ChatBinding, issue domain.Issue, job domain.ChatJob, payload chatNotificationJob) error {
	if s.store.BoundedMetadataEnabled() {
		var close func()
		ctx, close = beginMetadataOutputReads(ctx)
		defer close()
	}
	ctx, restore := s.chatIssueSendCheck(ctx, record, binding, issue.ID, !payload.Request)
	defer restore()
	thread, err := s.store.ChatThread(ctx, record.WorkspaceKey, record.ConnectionID, binding.ChatID, domain.ChatThreadResourceIssue, issue.ID)
	if errors.Is(err, sql.ErrNoRows) {
		if payload.Event != "" && payload.Event != "comment.created" {
			return nil
		}
		syncFrom := payload.EventAt.Add(-5 * time.Second)
		if payload.EventAt.IsZero() {
			syncFrom = time.Now().UTC().Add(-time.Minute)
		}
		if err := s.chatSendIssueCardFrom(ctx, record, binding, issue, job.DedupKey, "", "comment.created", chatThreadStart{syncFrom: syncFrom}); err != nil {
			return err
		}
		thread, err = s.store.ChatThread(ctx, record.WorkspaceKey, record.ConnectionID, binding.ChatID, domain.ChatThreadResourceIssue, issue.ID)
	}
	if err != nil {
		return err
	}
	snapshot := time.Now().UTC()
	comments, more, err := s.store.ResourceCommentsPage(ctx, record.WorkspaceKey, issue.ID, "", 100)
	if err != nil {
		return err
	}
	items, err := s.store.ChatThreadItems(ctx, record.WorkspaceKey, record.ConnectionID, thread.ID)
	if err != nil {
		return err
	}
	mirrored := map[string]domain.ChatThreadItem{}
	for _, item := range items {
		if item.ItemType == chatThreadItemComment {
			mirrored[item.ItemID] = item
		}
	}
	// A new binding does not post older comments, but still follows edits of
	// those the group already has.
	comments = slices.DeleteFunc(comments, func(c domain.Comment) bool {
		_, known := mirrored[c.ID]
		return !known && c.CreatedAt.Before(binding.CreatedAt)
	})
	slices.SortStableFunc(comments, func(a, b domain.Comment) int { return a.CreatedAt.Compare(b.CreatedAt) })
	language := chatGroupLanguage(record, binding)
	users, handled, err := s.chatCardMetadata(ctx, record.WorkspaceKey, store.ChatDisplayRequest{Directory: true}, false)
	if err != nil {
		return err
	}
	if !handled {
		users, _ = s.store.WorkspaceMetadataFields(record.WorkspaceKey, "users")
	}
	// A temporary edit failure leaves its version unchanged for the retry.
	var editErr error
	sent, present := 0, map[string]bool{}
	expired := false
	expire := func() {
		expired = true
		editErr = &chatPlatformError{WindowExpired: true, Incomplete: true}
	}
	// Keep reply IDs stable when the same thread survives a group rebind.
	scope := chatKey(thread.BindingID, issue.ID)
	// A saved mirror wins if we stopped between recording it and removing the waiting entry.
	resume := func(entries []domain.ChatThreadItem, readErr error) error {
		if readErr != nil {
			return readErr
		}
		for _, entry := range entries {
			if entry.ItemType != "waiting_comment" {
				continue
			}
			if time.Since(entry.CreatedAt) >= 55*time.Minute {
				expire()
			} else if thread.BindingID == binding.ID && mirrored[entry.ItemID].ThreadID != thread.ID {
				if err := s.chatWaitingComment(ctx, record, binding, thread, entry, users.Users); err != nil {
					var missing chatPermanentError
					var refused chatGroupRefusal
					if accessRefused(err) || errors.As(err, &missing) || errors.As(err, &refused) {
						if deleteErr := s.store.DeleteChatThreadItem(ctx, record.WorkspaceKey, record.ConnectionID, entry.ID); deleteErr != nil {
							return deleteErr
						}
					}
					return err
				}
				sent++
			}
			present[entry.ItemID] = true
			if err := s.store.DeleteChatThreadItem(ctx, record.WorkspaceKey, record.ConnectionID, entry.ID); err != nil {
				return err
			}
		}
		return nil
	}
	resumeReplacement := func() error {
		err := resume(s.store.ChatThreadItems(ctx, record.WorkspaceKey, record.ConnectionID, thread.ID))
		var platform *chatPlatformError
		if chatMessageGone(err) && errors.As(err, &platform) {
			// A later job attempt can replace this root.
			platform.Retryable = true
		}
		if err == nil && expired {
			return editErr
		}
		return err
	}
	prepare := func(id string, deleted bool) chatThreadStart {
		start := chatThreadStart{syncFrom: snapshot, replacedRoot: thread.RootMessageID, incomplete: expired || len(items) == 1000 || more != "" && len(comments) > 0 && !comments[0].CreatedAt.Before(thread.SyncFrom)}
		add := func(entry domain.ChatThreadItem) {
			if len(start.waiting) >= chatThreadSyncLimit-sent {
				start.incomplete = true
				return
			}
			present[entry.ItemID] = true
			start.waiting = append(start.waiting, entry)
		}
		newEntry := func(id string, deleted bool) domain.ChatThreadItem {
			return domain.ChatThreadItem{ItemType: "waiting_comment", ItemID: id, MessageID: chatKey(scope, "comment", id), Origin: domain.ChatThreadOriginFlow, Deleted: deleted}
		}
		if id != "" {
			add(newEntry(id, deleted))
		} else {
			for _, entry := range items {
				if entry.ItemType == "waiting_comment" && !present[entry.ItemID] && mirrored[entry.ItemID].ThreadID == "" {
					if time.Since(entry.CreatedAt) >= 55*time.Minute {
						expire()
						start.incomplete = true
						present[entry.ItemID] = true
						continue
					}
					add(entry)
				}
			}
		}
		for _, c := range comments {
			if _, known := mirrored[c.ID]; known || present[c.ID] || c.CreatedAt.Before(thread.SyncFrom) || strings.TrimSpace(c.Body) == "" {
				continue
			}
			add(newEntry(c.ID, false))
		}
		return start
	}
	if err := resume(items, nil); err != nil {
		if !chatMessageGone(err) {
			return err
		}
		if err := s.chatReplaceIssueThread(ctx, record, &thread, binding, issue, job.DedupKey, prepare("", false)); err != nil {
			return err
		}
		// Only the initial pass can replace a missing root.
		return resumeReplacement()
	}
	reply := func(ctx context.Context, id string, deleted bool, card map[string]any, key string) (string, error) {
		previous := thread.ID
		message, err := s.chatReplyToThread(ctx, record, &thread, binding, issue, job.DedupKey, chatInteractive(card), key, func() chatThreadStart { return prepare(id, deleted) })
		if err != nil || previous == thread.ID {
			return message, err
		}
		return "", resumeReplacement()
	}
	for _, comment := range comments {
		if err := ctx.Err(); err != nil {
			return err
		}
		if present[comment.ID] {
			continue
		}
		present[comment.ID] = true
		item, known := mirrored[comment.ID]
		if !known && comment.CreatedAt.Before(thread.SyncFrom) || strings.TrimSpace(comment.Body) == "" {
			continue
		}
		if sent >= chatThreadSyncLimit {
			break
		}
		// New comments and edits follow the current binding. Only waiting replies belong to the original binding.
		ctx := context.WithValue(ctx, chatCommentSendKey{}, domain.ChatThreadItem{ThreadID: thread.ID, ItemType: chatThreadItemComment, ItemID: comment.ID, Version: comment.Version})
		switch {
		case !known:
			messageID, err := reply(ctx, comment.ID, false, chatCommentCard(language, comment, "", users.Users), chatKey(scope, "comment", comment.ID))
			if err != nil || messageID == "" {
				return err
			}
			sent++
			if _, err := s.store.InsertChatThreadItem(ctx, record.WorkspaceKey, record.ConnectionID, domain.ChatThreadItem{ThreadID: thread.ID, ItemType: chatThreadItemComment, ItemID: comment.ID, MessageID: messageID, Origin: domain.ChatThreadOriginFlow, Version: comment.Version, CreatedAt: comment.CreatedAt}); err != nil {
				return err
			}
		case !item.Deleted && item.Version != comment.Version:
			card := chatCommentCard(language, comment, chatT(language, "edited_in_flow"), users.Users)
			updated, err := s.chatUpdateMirroredCard(ctx, record, item, card)
			if err != nil {
				if editErr == nil {
					editErr = err
				}
				continue
			}
			if updated {
				item.Version = comment.Version
			} else {
				// A member's own message (or one past its update window)
				// cannot be edited by the bot: the edit is posted as a
				// new message, which later edits update.
				messageID, err := reply(ctx, comment.ID, false, card, chatKey(scope, "comment", comment.ID, fmt.Sprint(comment.Version)))
				if err != nil || messageID == "" {
					return err
				}
				sent++
				item.MessageID, item.Origin, item.Version = messageID, domain.ChatThreadOriginFlow, comment.Version
			}
			if err := s.store.UpdateChatThreadItem(ctx, record.WorkspaceKey, record.ConnectionID, item); err != nil {
				return err
			}
		}
	}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.ItemType != chatThreadItemComment || item.Deleted || present[item.ItemID] || sent >= chatThreadSyncLimit {
			continue
		}
		// Not on the latest page: an older comment, or a deleted one.
		if _, err := s.store.ResourceComment(ctx, record.WorkspaceKey, issue.ID, item.ItemID); !errors.Is(err, sql.ErrNoRows) {
			if err != nil {
				return err
			}
			continue
		}
		note := chatT(language, "comment_deleted")
		updated, err := s.chatUpdateMirroredCard(ctx, record, item, chatNoticeCard(note))
		if err != nil {
			if editErr == nil {
				editErr = err
			}
			continue
		}
		if !updated {
			if msg, err := reply(ctx, item.ItemID, true, chatNoticeCard(chatT(language, "thread_comment_deleted")), chatKey(scope, "deleted", item.ItemID)); err != nil || msg == "" {
				return err
			}
			sent++
		}
		item.Deleted = true
		if err := s.store.UpdateChatThreadItem(ctx, record.WorkspaceKey, record.ConnectionID, item); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return editErr
}

// Each root has one reply UUID per waiting comment, even across jobs.
func (s *server) chatWaitingComment(ctx context.Context, record domain.ChatIntegrationRecord, binding domain.ChatBinding, thread domain.ChatThread, item domain.ChatThreadItem, users []domain.User) error {
	current, err := s.chatBindingByID(ctx, record, binding.ID)
	if err != nil {
		return err
	}
	if chatBindingFingerprint(current) != chatBindingFingerprint(binding) {
		return store.ErrAuthForbidden
	}
	language := chatGroupLanguage(record, current)
	ctx, cancel := context.WithDeadline(ctx, item.CreatedAt.Add(55*time.Minute))
	defer cancel()
	body := map[string]any{"reply_in_thread": true, "uuid": chatKey(item.MessageID, thread.RootMessageID)[:32]}
	if item.Deleted {
		maps.Copy(body, chatInteractive(chatNoticeCard(chatT(language, "thread_comment_deleted"))))
	}
	progress := ctx.Value(chatDeliveryProgressKey{}).(*chatDeliveryProgress)
	previous := progress.beforeSend
	defer func() { progress.beforeSend = previous }()
	progress.beforeSend = func(ctx context.Context) error {
		root, err := s.store.ChatThread(ctx, record.WorkspaceKey, record.ConnectionID, binding.ChatID, domain.ChatThreadResourceIssue, thread.ResourceID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (root.ID != thread.ID || root.BindingID != binding.ID) {
			return store.ErrNoMutation
		}
		if err != nil {
			return err
		}
		if !item.Deleted {
			comment, err := s.store.ResourceComment(ctx, record.WorkspaceKey, thread.ResourceID, item.ItemID)
			if errors.Is(err, sql.ErrNoRows) || err == nil && (comment.ID != item.ItemID || comment.CreatedAt.Before(current.CreatedAt) || strings.TrimSpace(comment.Body) == "") {
				return store.ErrNoMutation
			}
			if err != nil {
				return err
			}
			item.CreatedAt, item.Version = comment.CreatedAt, comment.Version
			maps.Copy(body, chatInteractive(chatCommentCard(language, comment, "", users)))
			ctx = context.WithValue(ctx, chatCommentSendKey{}, item)
		}
		if err := previous(ctx); !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return store.ErrNoMutation
	}
	result, err := s.chatPostMessage(ctx, record, chatReplyPath(thread.RootMessageID), body)
	if errors.Is(err, store.ErrNoMutation) {
		return nil
	}
	if err != nil {
		return err
	}
	item.ItemType, item.MessageID = chatThreadItemComment, result.Data.MessageID
	_, err = s.store.InsertChatThreadItem(ctx, record.WorkspaceKey, record.ConnectionID, item)
	return err
}

// Retry transient errors in place. Keep the existing fallback for a
// permanent refusal or a member's own message.
func (s *server) chatUpdateMirroredCard(ctx context.Context, record domain.ChatIntegrationRecord, item domain.ChatThreadItem, card map[string]any) (bool, error) {
	if item.Origin != domain.ChatThreadOriginFlow {
		return false, nil
	}
	err := s.chatUpdateCard(ctx, record, item.MessageID, card)
	if chatTransient(err) {
		return false, err
	}
	return err == nil, nil
}

// chatReplyToThread replies in the thread; when its root is gone, a new
// thread starts with the issue's card and the reply goes there.
func (s *server) chatReplyToThread(ctx context.Context, record domain.ChatIntegrationRecord, thread *domain.ChatThread, binding domain.ChatBinding, issue domain.Issue, rootKey string, message map[string]any, key string, prepare ...func() chatThreadStart) (string, error) {
	body := chatMergeBody(message, map[string]any{"reply_in_thread": true, "uuid": chatKey(key, thread.RootMessageID)[:32]})
	result, err := s.chatPostMessage(ctx, record, chatReplyPath(thread.RootMessageID), body)
	if err == nil {
		return result.Data.MessageID, nil
	}
	if !chatMessageGone(err) {
		return "", err
	}
	start := chatThreadStart{syncFrom: time.Now().UTC(), replacedRoot: thread.RootMessageID}
	if len(prepare) > 0 {
		start = prepare[0]()
	}
	if err := s.chatReplaceIssueThread(ctx, record, thread, binding, issue, rootKey, start); err != nil || len(start.waiting) > 0 {
		return "", err
	}
	body["uuid"] = chatKey(key, thread.RootMessageID)[:32]
	result, err = s.chatPostMessage(ctx, record, chatReplyPath(thread.RootMessageID), body)
	return result.Data.MessageID, err
}

func (s *server) chatReplaceIssueThread(ctx context.Context, record domain.ChatIntegrationRecord, thread *domain.ChatThread, binding domain.ChatBinding, issue domain.Issue, rootKey string, start chatThreadStart) error {
	if len(start.waiting) > 0 {
		rootKey = chatKey(binding.ChatID, issue.ID, "replacement", thread.RootMessageID)
	}
	sendErr := s.chatSendIssueCardFrom(ctx, record, binding, issue, rootKey, "", "comment.created", start)
	if sendErr != nil && !errors.Is(sendErr, store.ErrNoMutation) {
		return sendErr
	}
	next, err := s.store.ChatThread(ctx, record.WorkspaceKey, record.ConnectionID, binding.ChatID, domain.ChatThreadResourceIssue, issue.ID)
	if err != nil {
		return err
	}
	if sendErr != nil && next.ID == thread.ID {
		return sendErr
	}
	*thread = next
	return nil
}

func (s *server) chatUpdateCard(ctx context.Context, record domain.ChatIntegrationRecord, messageID string, card map[string]any) error {
	content, _ := json.Marshal(card)
	return s.chatWorkflowRequest(ctx, record, http.MethodPatch, "/open-apis/im/v1/messages/"+url.PathEscape(messageID), map[string]string{"content": string(content)}, nil)
}

// Reasons chatThreadReplyCommandReason gives for a group message that is not
// a reply to keep as a comment.
const (
	chatThreadNotThread     = "not_in_thread"       // no root_id: not a reply
	chatThreadEmpty         = "thread_reply_empty"  // nothing but mentions, or not text
	chatThreadCommand       = "thread_command"      // a create or request command to the bot
	chatThreadNotIssue      = "thread_not_issue"    // the root is no issue card of this group
	chatThreadLookupFailure = "thread_lookup_error" // the thread could not be read
)

// chatThreadReplyCommandReason recognizes a member's reply in an issue
// thread, or says why the message is not one. A reply is a message with a
// root_id (normal groups, reply in thread; topic groups, every reply in a
// topic) whose root is an issue card Flow posted in this group; it needs no
// mention, but the platform delivers group messages that do not mention the
// bot only with the im:message.group_msg permission. A create or request
// command addressed to the bot keeps its own meaning. The caller checked the
// sender and chat type.
func (s *server) chatThreadReplyCommandReason(ctx context.Context, record domain.ChatIntegrationRecord, envelope chatWebhookEnvelope) (chatInboundCommand, string, string) {
	event := envelope.Event
	message := event.Message
	if message.RootID == "" || message.RootID == message.MessageID {
		return chatInboundCommand{}, "", chatThreadNotThread
	}
	text, mentionedBot, ok := chatThreadReplyText(record, envelope)
	if !ok || strings.TrimSpace(text) == "" {
		return chatInboundCommand{}, "", chatThreadEmpty
	}
	if _, create := chatCreateTitle(text); create && mentionedBot {
		return chatInboundCommand{}, "", chatThreadCommand
	}
	// So does a request ("@Flow 提需求 …", chat_requests.go).
	if _, request := chatRequestText(text); request && mentionedBot {
		return chatInboundCommand{}, "", chatThreadCommand
	}
	thread, err := s.store.ChatThreadForRoot(ctx, record.WorkspaceKey, record.ConnectionID, message.RootID)
	if errors.Is(err, store.ErrStoredValueInvalid) {
		return chatInboundCommand{}, "", "thread_decode_error"
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return chatInboundCommand{}, "", chatThreadLookupFailure
	}
	if err != nil || thread.ChatID != message.ChatID || thread.ResourceType != domain.ChatThreadResourceIssue {
		return chatInboundCommand{}, "", chatThreadNotIssue
	}
	return chatInboundCommand{Kind: chatThreadReplyKind, OpenID: event.Sender.SenderID.OpenID, ChatID: message.ChatID, MessageID: message.MessageID, RootMessageID: message.RootID, Text: text}, chatKey(record.ConnectionID, "message", message.MessageID), ""
}

// chatThreadReplyText reads a text or rich text reply, with mentions written
// as names and the bot's own mention removed.
func chatThreadReplyText(record domain.ChatIntegrationRecord, envelope chatWebhookEnvelope) (string, bool, bool) {
	message := envelope.Event.Message
	var text string
	switch message.MessageType {
	case "text":
		var content struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(message.Content), &content) != nil {
			return "", false, false
		}
		text = content.Text
	case "post":
		type post struct {
			Title   string `json:"title"`
			Content [][]struct {
				Tag      string `json:"tag"`
				Text     string `json:"text"`
				Href     string `json:"href"`
				UserID   string `json:"user_id"`
				UserName string `json:"user_name"`
			} `json:"content"`
		}
		var content post
		plainErr := json.Unmarshal([]byte(message.Content), &content)
		if plainErr != nil || content.Content == nil {
			// Some events wrap the post in its locale (as chatDMContent).
			var localized map[string]post
			if json.Unmarshal([]byte(message.Content), &localized) == nil {
				for _, item := range localized {
					content = item
					break
				}
			} else if plainErr != nil {
				return "", false, false
			}
		}
		lines := []string{}
		if content.Title != "" {
			lines = append(lines, content.Title)
		}
		for _, paragraph := range content.Content {
			var line strings.Builder
			for _, element := range paragraph {
				switch element.Tag {
				case "text", "a":
					line.WriteString(element.Text)
				case "at":
					// A received post names a mention by its placeholder
					// (user_id "@_user_1"), resolved with the mentions
					// below like plain text, so the bot's own is removed.
					switch {
					case strings.HasPrefix(element.UserID, "@_"):
						line.WriteString(element.UserID)
					case record.BotOpenID != "" && element.UserID == record.BotOpenID:
					default:
						line.WriteString(firstNonEmpty(element.UserName, element.UserID))
					}
				}
			}
			lines = append(lines, line.String())
		}
		text = strings.Join(lines, "\n")
	default:
		return "", false, false
	}
	mentionedBot := false
	for _, mention := range message.Mentions {
		if mention.Key == "" {
			continue
		}
		if record.BotOpenID != "" && mention.ID.OpenID == record.BotOpenID {
			mentionedBot = true
			text = strings.ReplaceAll(text, mention.Key, "")
			continue
		}
		name := mention.Name
		if name == "" {
			name = "someone"
		}
		text = strings.ReplaceAll(text, mention.Key, "@"+name)
	}
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) > chatThreadCommentLimit {
		text = string([]rune(text)[:chatThreadCommentLimit])
	}
	return text, mentionedBot, true
}

// processChatThreadReply turns a member's reply in an issue thread into a
// Flow comment written as their linked Flow account. The group's binding must
// allow updates; an unlinked member gets one link prompt per thread.
func (s *server) processChatThreadReply(ctx context.Context, record domain.ChatIntegrationRecord, job domain.ChatJob, command chatInboundCommand) error {
	thread, err := s.store.ChatThreadForRoot(ctx, record.WorkspaceKey, record.ConnectionID, command.RootMessageID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if thread.ChatID != command.ChatID || thread.ResourceType != domain.ChatThreadResourceIssue {
		return nil
	}
	// A message that already carries an item (a mirrored comment) is never
	// imported again.
	if _, err := s.store.ChatThreadItemForMessage(ctx, record.WorkspaceKey, record.ConnectionID, command.MessageID); err == nil {
		return nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	binding, err := s.chatBindingByID(ctx, record, thread.BindingID)
	if err != nil {
		binding, err = s.chatBindingForChat(ctx, record, command.ChatID)
	}
	if err != nil {
		var permanent chatPermanentError
		if errors.As(err, &permanent) || errors.Is(err, store.ErrAuthForbidden) {
			return nil
		}
		return err
	}
	if !binding.AllowUpdate || binding.ChatID != command.ChatID {
		// Discussion in a thread of a group that does not update Flow
		// stays in the group.
		return nil
	}
	identity, err := s.store.ChatIdentityForOpenID(ctx, record.WorkspaceKey, record.ConnectionID, command.OpenID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) || identity.TenantKey != record.TenantKey {
		return s.chatSendThreadLinkPrompt(ctx, record, thread, command)
	}
	ctx = withChatIdentityAuthentication(ctx, identity)
	var metadata domain.Bootstrap
	if err := s.chatAuthorizedWorkflowHeaders(ctx, record.WorkspaceKey, identity.UserID, &metadata); err != nil {
		return s.chatMutationFailure(ctx, record, job, command.OpenID, err, "Your Flow workspace access has changed. Sign in to Flow and check your access.")
	}
	var issue domain.Issue
	if err := s.chatAuthorizedPointRead(ctx, record.WorkspaceKey, identity.UserID, "/api/issue-records/"+url.PathEscape(thread.ResourceID), &issue); err != nil {
		return s.chatMutationFailure(ctx, record, job, command.OpenID, err, "You no longer have access to this issue.")
	}
	if !chatIssueMatchesBinding(issue, binding) {
		return s.chatSendCommandError(ctx, record, job, command.OpenID, "This issue is no longer available in this group scope.")
	}
	if issuePermissionRank(issueRole(s, metadata, issue)) < issuePermissionRank("commenter") {
		return s.chatSendCommandError(ctx, record, job, command.OpenID, "Your Flow account does not have permission to comment on this issue.")
	}
	commentID := "comment_chat_" + chatKey(record.ConnectionID, "thread", command.MessageID)
	// Recorded before the comment exists, so the comment's own event never
	// posts it back to this thread.
	item := domain.ChatThreadItem{ThreadID: thread.ID, ItemType: chatThreadItemComment, ItemID: commentID, MessageID: command.MessageID, Origin: domain.ChatThreadOriginChat, Version: 1}
	if _, err := s.store.InsertChatThreadItem(ctx, record.WorkspaceKey, record.ConnectionID, item); err != nil {
		return err
	}
	var comment domain.Comment
	err = s.chatAuthorizedMutation(store.WithCommentCreationKey(ctx, commentID), record.WorkspaceKey, identity.UserID, http.MethodPost, "/api/issue-records/"+url.PathEscape(issue.ID)+"/comments", domain.CommentCreateInput{Body: command.Text}, &comment)
	if err != nil {
		var failure *chatMutationError
		if errors.As(err, &failure) && failure.Status >= 400 && failure.Status < 500 {
			_ = s.store.DeleteChatThreadItem(ctx, record.WorkspaceKey, record.ConnectionID, store.ChatThreadItemID(thread.ID, chatThreadItemComment, commentID))
		}
		return s.chatMutationFailure(ctx, record, job, command.OpenID, err, "Flow could not add your reply as a comment. Open Flow to check your permissions.")
	}
	return nil
}

// chatSendThreadLinkPrompt answers an unlinked member's reply in the thread
// with a card to connect their Flow account, once per member and thread.
func (s *server) chatSendThreadLinkPrompt(ctx context.Context, record domain.ChatIntegrationRecord, thread domain.ChatThread, command chatInboundCommand) error {
	items, err := s.store.ChatThreadItems(ctx, record.WorkspaceKey, record.ConnectionID, thread.ID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(items, func(item domain.ChatThreadItem) bool {
		return item.ItemType == chatThreadItemLinkCard && item.ItemID == command.OpenID
	}) {
		return nil
	}
	link := fmt.Sprintf("%s/%s/settings/account/connections", s.chatAppOrigin(), url.PathEscape(record.WorkspaceKey))
	card := chatCard("Connect your Flow account", chatCardText("Replies in this thread become Flow comments once you connect your Flow account."), map[string]any{"tag": "action", "actions": []map[string]any{{"tag": "button", "text": chatPlain("Connect account"), "url": link, "type": "primary"}}})
	body := chatMergeBody(chatInteractive(card), map[string]any{"reply_in_thread": true, "uuid": chatKey(thread.ID, "link", command.OpenID)[:32]})
	result, err := s.chatPostMessage(ctx, record, chatReplyPath(command.MessageID), body)
	if err != nil {
		if chatMessageGone(err) {
			return nil
		}
		return err
	}
	_, err = s.store.InsertChatThreadItem(ctx, record.WorkspaceKey, record.ConnectionID, domain.ChatThreadItem{ThreadID: thread.ID, ItemType: chatThreadItemLinkCard, ItemID: command.OpenID, MessageID: result.Data.MessageID, Origin: domain.ChatThreadOriginFlow})
	return err
}
