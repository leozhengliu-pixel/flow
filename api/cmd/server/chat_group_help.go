package main

import (
	"context"
	"errors"
	"net/http"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

var errChatHelpDMUnavailable = errors.New("group help DM unavailable")

func (s *server) chatSendGroupHelp(ctx context.Context, record domain.ChatIntegrationRecord, job domain.ChatJob, command chatInboundCommand) error {
	binding, err := s.chatBindingForChat(ctx, record, command.ChatID)
	if err != nil {
		var permanent chatPermanentError
		var refusal chatGroupRefusal
		if !errors.As(err, &permanent) && !errors.As(err, &refusal) && !errors.Is(err, store.ErrAuthForbidden) {
			return err
		}
		binding = domain.ChatBinding{}
	}
	language := chatGroupLanguage(record, binding)
	// Mentioning the bot asks the Flow Agent (chat_group_agent.go), bound or
	// not.
	elements := []map[string]any{chatCardText(chatT(language, "help_agent"))}
	actions := len(elements)
	if binding.AllowCreate {
		elements = append(elements, chatCardText(chatT(language, "help_create")))
	}
	if binding.RequestsEnabled() {
		elements = append(elements, chatCardText(chatT(language, "help_request")))
		if binding.Requests.Emoji != "" {
			elements = append(elements, chatCardText(chatT(language, "help_reaction", binding.Requests.Emoji)))
		}
	}
	if binding.AllowUpdate {
		elements = append(elements, chatCardText(chatT(language, "help_update")))
	}
	if len(elements) == actions {
		elements = append(elements, chatCardText(chatT(language, "help_off")))
	}
	message := chatInteractive(chatCard(chatT(language, "help_title"), elements...))
	message["receive_id"], message["uuid"] = command.OpenID, chatKey(job.DedupKey, "help")[:32]
	err = s.chatWorkflowRequest(ctx, record, http.MethodPost, "/open-apis/im/v1/messages?receive_id_type=open_id", message, nil)
	var platform *chatPlatformError
	if !chatUnavailableToUser(err) || !errors.As(err, &platform) || platform.Retryable || command.ChatID == "" {
		return err
	}
	// The help card contains only the commands available in this group.
	message["receive_id"], message["uuid"] = command.ChatID, chatKey(job.DedupKey, "group-help")[:32]
	if err := s.chatWorkflowRequest(ctx, record, http.MethodPost, "/open-apis/im/v1/messages?receive_id_type=chat_id", message, nil); err != nil {
		return errors.Join(errChatHelpDMUnavailable, err)
	}
	return nil
}
