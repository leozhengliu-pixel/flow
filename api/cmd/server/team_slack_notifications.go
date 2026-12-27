package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Team Slack notification keys, as stored in TeamSettings.SlackNotifications.
const (
	slackTeamProjectUpdate  = "projectUpdates"
	slackTeamIssueCreated   = "issueCreated"
	slackTeamIssueClosed    = "issueCompleted"
	slackTeamIssueStatus    = "issueStatusChanged"
	slackTeamCommentCreated = "commentCreated"
	slackTeamIssueTriage    = "issueTriage"
)

type teamSlackMessage struct {
	teamID string
	key    string
	text   string

	id, label, state string
}

// teamSlackEvent reports whether teamSlackMessages can write a message for the
// event.
func teamSlackEvent(event domain.DomainEvent) bool {
	switch event.Type {
	case "issue.created", "comment.created", "project.update_created", "initiative.update_created":
		return true
	case "issue.updated":
		return slackStateChanged(event.PreviousValues)
	}
	return false
}

// dispatchTeamSlackEvent posts to each affected team's Slack channel when the
// team opted into that notification and the workspace has Slack connected.
func (s *server) dispatchTeamSlackEvent(ctx context.Context, e *routedEvent) error {
	workspace, event, language := e.workspace, e.event, e.bulkLocale
	if len(e.bulk) == 0 && !teamSlackEvent(event) {
		return nil
	}
	if s.store.BoundedMetadataEnabled() {
		read, found, err := s.store.BeginSlackNotificationRead(ctx, workspace)
		if err != nil {
			return fmt.Errorf("preflight: %w", err)
		}
		if !found {
			return nil
		}
		_, connected := slackConnection(read.Data)
		read.Close()
		if !connected {
			return nil
		}
	} else {
		if connections, ok := s.store.WorkspaceMetadataFields(workspace, "integrationConnections"); !ok {
			return nil
		} else if _, connected := slackConnection(connections); !connected {
			return nil
		}
	}
	// Only the collections the messages read; never the whole workspace.
	var data domain.Bootstrap
	var read *store.SlackNotificationRead
	var ok bool
	if s.store.BoundedMetadataEnabled() {
		var err error
		read, ok, err = s.store.BeginSlackNotificationRead(ctx, workspace)
		if err != nil {
			return fmt.Errorf("source: %w", err)
		}
		if ok {
			defer func() {
				if read != nil {
					read.Close()
				}
			}()
			kind := ""
			if event.Type == "project.update_created" {
				kind = "project"
			} else if event.Type == "initiative.update_created" {
				kind = "initiative"
			}
			if kind != "" {
				if err := read.LoadTarget(ctx, kind, event.AggregateID); err != nil {
					return fmt.Errorf("target: %w", err)
				}
			}
			data = read.Data
		}
	} else {
		data, ok = s.store.WorkspaceMetadataFields(workspace, "integrationConnections", "teamSettings", "projects", "initiatives")
	}
	connection, connected := slackConnection(data)
	if !ok || !connected {
		return nil
	}
	type delivery struct {
		channel  string
		messages []teamSlackMessage
	}
	group := map[string]int{}
	deliveries := []delivery{}
	var issue domain.Issue
	if len(e.bulk) == 0 && (event.Type == "comment.created" || event.Type == "issue.created" || event.Type == "issue.updated") {
		var err error
		if issue, err = s.store.IssueRecord(ctx, workspace, event.AggregateID); err != nil {
			return teamAlertReadError(err)
		}
	}
	messages := teamSlackMessages(workspace, data, event, issue)
	var ids []string
	for _, change := range e.bulk {
		var current domain.Issue
		if err := json.Unmarshal(change.Snapshot, &current); err != nil {
			return err
		}
		ids, change.Type = append(ids, current.ID), "issue.updated"
		messages = append(messages, teamSlackMessages(workspace, data, change, current)...)
	}
	live, teamErr := s.store.IssueTeamsByID(ctx, workspace, nil, ids, 1000)
	if read != nil {
		teams := make([]store.SlackNotificationTeam, 0, len(messages))
		for _, message := range messages {
			teams = append(teams, store.SlackNotificationTeam{TeamID: message.teamID, Key: message.key})
		}
		if err := read.LoadTeams(ctx, teams); err != nil {
			return fmt.Errorf("settings: %w", err)
		}
		data = read.Data
	}
	for _, message := range messages {
		settings, exists := data.TeamSettings[message.teamID]
		// chat.postMessage accepts a channel ID or a channel name.
		channel := settings.SlackChannelID
		if channel == "" {
			channel = strings.TrimSpace(settings.SlackChannelName)
		}
		initial, _ := e.bulkChoices.LoadOrStore([2]string{message.id, message.key}, map[bool]string{true: channel}[settings.SlackNotifications[message.key] && (teamErr != nil || live[message.id] == message.teamID)])
		if !exists || channel == "" || !settings.SlackNotifications[message.key] || len(e.bulk) > 0 && (live[message.id] != message.teamID || initial != channel) {
			continue
		}
		if i, ok := group[channel]; ok && len(e.bulk) > 0 {
			deliveries[i].messages = append(deliveries[i].messages, message)
			continue
		}
		group[channel] = len(deliveries)
		deliveries = append(deliveries, delivery{channel, []teamSlackMessage{message}})
	}
	if len(deliveries) == 0 {
		return teamAlertReadError(teamErr)
	}
	// The token is read from encrypted storage only when there is something
	// to post.
	tokens, _, err := s.store.IntegrationOAuthTokens(ctx, integrationWorkspace(data, workspace), connection.ID)
	if err != nil {
		return teamAlertReadError(err)
	}
	token := tokens.AccessToken
	if token == "" {
		return nil
	}
	if read != nil {
		var inputBytes uint64
		for _, item := range deliveries {
			e.bulkChoices.LoadOrStore(item.channel, len(item.messages) > 10)
			inputBytes += uint64(len(item.channel)) + uint64(len(token))
			for _, message := range item.messages {
				inputBytes += uint64(len(message.text))
			}
		}
		if err := read.ReservePosts(ctx, len(deliveries), inputBytes); err != nil {
			return fmt.Errorf("output: %w", err)
		}
	}
	output := read
	read = nil
	post := func(lifetime context.Context) {
		if output != nil {
			defer output.Close()
		}
		var posts sync.WaitGroup
		for _, item := range deliveries {
			posts.Go(func() {
				messages := item.messages
				if summary, _ := e.bulkChoices.Load(item.channel); summary == true {
					messages = []teamSlackMessage{{text: bulkChannelSummary(workspace, language, messages)}}
				}
				for i, message := range messages {
					if i > 0 {
						select {
						case <-lifetime.Done():
							return
						case <-time.After(time.Second):
						}
					}
					ctx, cancel := context.WithTimeout(lifetime, 10*time.Second)
					err := postSlackMessage(ctx, token, item.channel, message.text)
					cancel()
					if err != nil && lifetime.Err() == nil {
						log.Printf("Flow team Slack notification workspace=%s channel=%s event=%s: %v", workspace, item.channel, event.Type, err)
					}
				}
			})
		}
		posts.Wait()
	}
	if !s.goBackground(post) {
		// The server is shutting down, and waits for this event.
		post(ctx)
		return ctx.Err()
	}
	return nil
}

func teamSlackMessages(workspace string, data domain.Bootstrap, event domain.DomainEvent, issue domain.Issue) []teamSlackMessage {
	switch {
	case event.Type == "project.update_created":
		var project *domain.Project
		for index := range data.Projects {
			if data.Projects[index].ID == event.AggregateID {
				project = &data.Projects[index]
				break
			}
		}
		if project == nil {
			return nil
		}
		slugID := project.SlugID
		if slugID == "" {
			slugID = project.ID
		}
		text := fmt.Sprintf("New project update posted for %s", slackLink(fmt.Sprintf("%s/%s/project/%s/overview", slackAppURL(), workspace, slugID), project.Name))
		messages := make([]teamSlackMessage, 0, len(project.TeamIDs))
		for _, teamID := range project.TeamIDs {
			messages = append(messages, teamSlackMessage{teamID: teamID, key: slackTeamProjectUpdate, text: text})
		}
		return messages
	case event.Type == "initiative.update_created":
		// Initiative updates go to the lead and contributing teams that opted
		// into project updates in Slack.
		var initiative *domain.Initiative
		for index := range data.Initiatives {
			if data.Initiatives[index].ID == event.AggregateID {
				initiative = &data.Initiatives[index]
				break
			}
		}
		if initiative == nil {
			return nil
		}
		slugID := initiative.SlugID
		if slugID == "" {
			slugID = initiative.ID
		}
		text := fmt.Sprintf("New initiative update posted for %s", slackLink(fmt.Sprintf("%s/%s/initiative/%s", slackAppURL(), workspace, slugID), initiative.Name))
		messages := []teamSlackMessage{}
		for _, teamID := range append([]string{initiative.LeadTeamID}, initiative.ContributingTeamIDs...) {
			if teamID != "" && !slices.ContainsFunc(messages, func(message teamSlackMessage) bool { return message.teamID == teamID }) {
				messages = append(messages, teamSlackMessage{teamID: teamID, key: slackTeamProjectUpdate, text: text})
			}
		}
		return messages
	case event.Type == "comment.created":
		return []teamSlackMessage{{teamID: issue.Team.ID, key: slackTeamCommentCreated, text: fmt.Sprintf("New comment on %s", slackIssueLink(workspace, issue))}}
	case event.Type == "issue.created":
		messages := []teamSlackMessage{{teamID: issue.Team.ID, key: slackTeamIssueCreated, text: fmt.Sprintf("%s was added to %s", slackIssueLink(workspace, issue), issue.Team.Name)}}
		if issue.State.Type == "triage" {
			messages = append(messages, teamSlackMessage{teamID: issue.Team.ID, key: slackTeamIssueTriage, text: fmt.Sprintf("%s was added to the triage queue", slackIssueLink(workspace, issue))})
		}
		return messages
	case event.Type == "issue.updated":
		if !slackStateChanged(event.PreviousValues) {
			return nil
		}
		link := slackIssueLink(workspace, issue)
		messages := []teamSlackMessage{{teamID: issue.Team.ID, key: slackTeamIssueStatus, text: fmt.Sprintf("%s moved to %s", link, issue.State.Name)}}
		switch issue.State.Type {
		case "completed", "canceled":
			messages = append(messages, teamSlackMessage{teamID: issue.Team.ID, key: slackTeamIssueClosed, text: fmt.Sprintf("%s was marked %s", link, strings.ToLower(issue.State.Name))})
		case "triage":
			messages = append(messages, teamSlackMessage{teamID: issue.Team.ID, key: slackTeamIssueTriage, text: fmt.Sprintf("%s was added to the triage queue", link)})
		}
		for i := range messages {
			messages[i].id, messages[i].label, messages[i].state = issue.ID, issue.Identifier, issue.State.Name
		}
		return messages
	}
	return nil
}

func bulkChannelSummary(workspace, language string, messages []teamSlackMessage) string {
	messages = slices.CompactFunc(messages, func(a, b teamSlackMessage) bool { return a.id == b.id })
	var links []string
	for _, m := range messages[:min(3, len(messages))] {
		links = append(links, slackLink(fmt.Sprintf("%s/%s/issue/%s", slackAppURL(), workspace, m.label), m.label))
	}
	text := chatT(language, "bulk.mixed", len(messages))
	if state := messages[0].state; state != "" && !slices.ContainsFunc(messages, func(m teamSlackMessage) bool { return m.state != state }) {
		text = chatT(language, "bulk.status", len(messages), state)
	}
	return text + "\n" + strings.Join(links, chatT(language, "list_separator"))
}

// slackStateChanged reports whether an issue update changed its workflow state.
func slackStateChanged(previous json.RawMessage) bool {
	if len(previous) == 0 {
		return false
	}
	var values map[string]json.RawMessage
	if json.Unmarshal(previous, &values) != nil {
		return false
	}
	_, changed := values["state"]
	return changed
}

// slackConnection is the workspace's connected Slack integration that holds a
// bot token.
func slackConnection(data domain.Bootstrap) (domain.IntegrationConnection, bool) {
	for _, connection := range data.IntegrationConnections {
		if connection.Provider == "slack" && connection.Status == "connected" && connection.OAuthAuthorized {
			return connection, true
		}
	}
	return domain.IntegrationConnection{}, false
}

func teamAlertReadError(err error) error {
	if storeReadRetryAfter(err) > 0 {
		return fmt.Errorf("%w: %w", store.ErrEventReceiversUnavailable, err)
	}
	return err
}

func slackAppURL() string {
	if value := strings.TrimRight(os.Getenv("FLOW_APP_URL"), "/"); value != "" {
		return value
	}
	return "http://localhost:5173"
}

func slackIssueLink(workspace string, issue domain.Issue) string {
	return slackLink(fmt.Sprintf("%s/%s/issue/%s", slackAppURL(), workspace, issue.Identifier), fmt.Sprintf("%s %s", issue.Identifier, issue.Title))
}

// slackLink formats a Slack mrkdwn link, escaping the characters Slack reserves.
func slackLink(url, label string) string {
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return fmt.Sprintf("<%s|%s>", url, escape.Replace(label))
}

func postSlackMessage(ctx context.Context, token, channel, text string) error {
	endpoint := strings.TrimRight(os.Getenv("FLOW_SLACK_API_URL"), "/")
	if endpoint == "" {
		endpoint = "https://slack.com/api"
	}
	body, _ := json.Marshal(map[string]string{"channel": channel, "text": text})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/chat.postMessage", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	var result struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return fmt.Errorf("slack response: %w", err)
	}
	if !result.OK {
		return fmt.Errorf("slack: %s", result.Error)
	}
	return nil
}
