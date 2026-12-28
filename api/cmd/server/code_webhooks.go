package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func (s *server) codeWebhook(w http.ResponseWriter, r *http.Request) {
	provider := r.PathValue("provider")
	if provider == "slack" {
		s.slackWebhook(w, r)
		return
	}
	if provider != "github" && provider != "gitlab" {
		writeError(w, http.StatusNotFound, "unsupported provider")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 5<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read webhook")
		return
	}
	credentials, release, err := s.webhookConnection(r, provider)
	defer release()
	if err != nil {
		if !writeReceiverConflict(w, err) {
			writeError(w, http.StatusServiceUnavailable, "webhook configuration unavailable")
		}
		return
	}
	connection := integrationWebhookConnection(credentials)
	if connection == nil || !verifyCodeWebhook(provider, connection, r, body) {
		writeError(w, http.StatusUnauthorized, "invalid webhook signature")
		return
	}
	eventID := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	if provider == "gitlab" {
		eventID = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if eventID == "" {
			eventID = strings.TrimSpace(r.Header.Get("X-Gitlab-Event-UUID"))
		}
	}
	if eventID == "" {
		eventID = fmt.Sprintf("%x", sha256.Sum256(body))
	}
	s.dispatchGitLabCodingWebhook(r, provider, connection, body) // coding sessions (track J): MR/Note/Pipeline hooks → follow-ups
	if deployment, ok := parseDeploymentWebhook(provider, r.Header, body); ok {
		s.applyDeploymentWebhook(w, r, provider, eventID, deployment)
		return
	}
	if isGitLabReleaseHook(provider, r.Header, body) {
		s.handleGitLabReleaseHook(w, r, body)
		return
	}
	var event externalCodeReviewEvent
	if err := json.Unmarshal(body, &event); err != nil {
		writeError(w, http.StatusBadRequest, "invalid webhook payload")
		return
	}
	githubEvent := strings.TrimSpace(r.Header.Get("X-GitHub-Event"))
	// Comment edits, deletions and thread resolution only update the synced comments.
	activityOnly := provider == "github" && githubReviewActivityOnly(githubEvent, event.Action)
	if activityOnly || !normalizeCodeReviewEvent(provider, r.Header, &event) {
		reviewID, err := s.afterCodeReviewWebhook(r.Context(), workspaceKey(r), provider, githubEvent, body)
		if err != nil {
			writeReceiverFailure(w, err, "could not persist webhook")
			return
		}
		if reviewID != "" {
			writeJSON(w, http.StatusAccepted, map[string]any{"reviewId": reviewID, "eventId": eventID})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"ignored": true, "reason": "event is not a pull/merge request"})
		return
	}
	updated, err := s.applyCodeReviewEvent(r.Context(), workspaceKey(r), provider, eventID, event)
	if err != nil {
		writeReceiverFailure(w, err, "could not persist webhook")
		return
	}
	if _, err := s.afterCodeReviewWebhook(r.Context(), workspaceKey(r), provider, githubEvent, body, updated); err != nil {
		writeReceiverFailure(w, err, "could not persist webhook")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"reviewId": updated.ID, "eventId": eventID})
}

// normalizeCodeReviewEvent fills the action, number and title of a PR/MR
// event from the provider's alternatives and reports whether the delivery is
// a pull/merge request event at all.
func normalizeCodeReviewEvent(provider string, header http.Header, event *externalCodeReviewEvent) bool {
	if event.Action == "" {
		event.Action = strings.TrimSpace(header.Get("X-GitHub-Event"))
		if provider == "gitlab" {
			event.Action = strings.ToLower(strings.TrimSpace(header.Get("X-Gitlab-Event")))
		}
	}
	if event.Number == 0 {
		event.Number = event.PullRequest.Number
	}
	if event.Number == 0 {
		event.Number = event.ObjectAttributes.IID
	}
	if event.Title == "" {
		event.Title = event.PullRequest.Title
	}
	if event.Title == "" {
		event.Title = event.ObjectAttributes.Title
	}
	return event.Title != "" && event.Number != 0
}

// applyCodeReviewEvent applies a verified pull/merge request event to the
// workspace's CodeReview list. The connection webhook above and the GitHub
// App webhook (github_app.go, coding sessions track D) share it.
func (s *server) applyCodeReviewEvent(ctx context.Context, workspace, provider, eventID string, event externalCodeReviewEvent) (domain.CodeReview, error) {
	ctx = store.WithColdWork(ctx, "code review webhook")
	var updated domain.CodeReview
	var mergedWorkspace string
	// GitHub activity of an application's GitHub username belongs to its
	// app user (the reference app's OAuth application "GitHub username").
	var appUsers map[string]domain.User
	if provider == "github" {
		appUsers = s.githubAppUsers(ctx, workspace)
	}
	authorLogin, senderLogin := event.PullRequest.User.Login, event.Sender.Login
	if provider == "gitlab" {
		authorLogin, senderLogin = firstNonEmpty(event.PullRequest.User.Login, event.User.Username, event.User.Login), firstNonEmpty(event.User.Username, event.User.Login)
	}
	// Members who linked their GitHub / GitLab account are attributed
	// exactly (author, sender, reviewers), before any name heuristics.
	linked, err := s.codeReviewLinkedMembers(ctx, workspace, provider, event, authorLogin, senderLogin)
	if err != nil {
		return updated, err
	}
	ctx, plan := store.WithPostCommitPlan(ctx, "code_review.webhook")
	err = s.store.MutateWorkspace(codeReviewScope(ctx, provider, eventID, event), workspace, "code_review.webhook", eventID, map[string]any{"provider": provider, "action": event.Action}, func(data *domain.Bootstrap) error {
		plan.Reset()
		mergedWorkspace = data.Workspace.URLKey
		author := linkedActor(linked, appUsers, authorLogin, data.Viewer)
		sender := linkedActor(linked, appUsers, senderLogin, data.Viewer)
		if existing := slices.IndexFunc(data.Reviews, func(item domain.CodeReview) bool {
			return slices.ContainsFunc(item.Events, func(reviewEvent domain.ReviewEvent) bool { return reviewEvent.ID == eventID })
		}); existing >= 0 {
			updated = data.Reviews[existing]
			delivery, _ := reviewEventByID(updated, eventID)
			plan.StageReviewMerge(data, updated, delivery, true)
			return nil
		}
		index := slices.IndexFunc(data.Reviews, func(item domain.CodeReview) bool {
			return item.Provider == provider && item.ExternalID == event.ExternalID()
		})
		wasMerged := index >= 0 && data.Reviews[index].Status == "merged"
		now := time.Now().UTC()
		if index < 0 {
			review := event.toReview(provider, author, now)
			review.ReviewerIDs = linkedReviewerIDs(data, event, linked)
			data.Reviews = append([]domain.CodeReview{review}, data.Reviews...)
			index = 0
		} else {
			review := data.Reviews[index]
			event.applyToReview(&review, now)
			review.ReviewerIDs = linkedReviewerIDs(data, event, linked)
			data.Reviews[index] = review
		}
		if index >= 0 {
			review := data.Reviews[index]
			previous := slices.Clone(review.IssueIDs)
			review.IssueIDs = normalizedStrings(append(review.IssueIDs, inferredReviewIssueIDs(data, review)...))
			for _, issueID := range review.IssueIDs {
				if !slices.Contains(previous, issueID) {
					appendActivity(data, issueID, "issue.review_linked", sender, map[string]string{"reviewId": review.ID, "reviewTitle": review.Title, "reviewNumber": fmt.Sprint(review.Number), "repository": review.RepositoryOwner + "/" + review.RepositoryName, "url": review.URL, "source": "webhook"})
				}
			}
			data.Reviews[index] = review
		}
		// Keep a durable event trail so review details and notification retries can
		// distinguish successive deliveries for the same PR/MR.
		if index >= 0 {
			review := data.Reviews[index]
			review.Events = append(review.Events, domain.ReviewEvent{ID: eventID, Type: reviewEventType(provider, event), Body: provider, Actor: sender, CreatedAt: now})
			if !wasMerged && review.Status == "merged" {
				plan.StageReviewMerge(data, review, review.Events[len(review.Events)-1], false)
			}
			// Bound the delivery trail; synced comments and reviews are kept.
			review.Events = trimReviewDeliveryEvents(review.Events, 100)
			data.Reviews[index] = review
			updated = review
		}
		updated = data.Reviews[index]
		if err := applyGitSettingAutomations(data, updated, reviewAutomationEvent(updated, event.Action), now); err != nil {
			return err
		}
		for connectionIndex := range data.IntegrationConnections {
			if data.IntegrationConnections[connectionIndex].Provider == provider {
				data.IntegrationConnections[connectionIndex].LastWebhookAt = &now
				data.IntegrationConnections[connectionIndex].LastError = ""
			}
		}
		appendReviewLinkbacks(data, provider, updated, sender, now)
		if !slices.ContainsFunc(data.Notifications, func(item domain.Notification) bool { return item.SourceID == eventID }) {
			// Without sign-in the server's viewer receives a copy too.
			actor, recipients := author, updated.ReviewerIDs
			if formerMember(data, actor.ID) {
				actor = data.Viewer
			}
			if s.authDisabled {
				recipients = append([]string{data.Viewer.ID}, recipients...)
			} else if !slices.ContainsFunc(recipients, func(id string) bool {
				return id != "" && !formerMember(data, id)
			}) {
				// Keep the review history intact even when none of the
				// requested reviewers can receive the notice.
				if user, ok := linked[strings.ToLower(strings.TrimSpace(authorLogin))]; ok {
					recipients = []string{user.ID}
				}
			}
			data.Notifications = appendCodeReviewNotifications(data, updated, event, eventID, actor, recipients, now)
		}
		return nil
	})
	if err != nil {
		return updated, err
	}
	return updated, s.store.ApplyReviewMerge(ctx, mergedWorkspace, plan)
}

// appendReviewLinkbacks attaches the pull/merge request to its linked
// issues when a connection of its code host has linkbacks enabled.
func appendReviewLinkbacks(data *domain.Bootstrap, provider string, review domain.CodeReview, actor domain.User, now time.Time) {
	if review.URL == "" || !slices.ContainsFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool {
		return item.Provider == provider && item.LinkbackEnabled
	}) {
		return
	}
	for issueIndex := range data.Issues {
		if !slices.Contains(review.IssueIDs, data.Issues[issueIndex].ID) || slices.ContainsFunc(data.Issues[issueIndex].Attachments, func(item domain.Attachment) bool {
			return item.Provider == provider && item.ProviderID == review.ExternalID
		}) {
			continue
		}
		data.Issues[issueIndex].Attachments = append(data.Issues[issueIndex].Attachments, domain.Attachment{ID: fmt.Sprintf("attachment_%s_%s", provider, idgen.Stamp()), IssueID: data.Issues[issueIndex].ID, Title: review.Title, URL: review.URL, ContentType: "text/uri-list", CreatedAt: now, Creator: actor, Provider: provider, ProviderID: review.ExternalID, ProviderURL: review.URL, LinkbackURL: review.URL, SyncStatus: "synced"})
	}
}

func (s *server) slackWebhook(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 5<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read webhook")
		return
	}
	credentials, release, err := s.webhookConnection(r, "slack")
	defer release()
	if err != nil {
		if !writeReceiverConflict(w, err) {
			writeError(w, http.StatusServiceUnavailable, "webhook configuration unavailable")
		}
		return
	}
	connection := integrationWebhookConnection(credentials)
	if connection == nil || !verifySlackWebhook(connection, r, body) {
		writeError(w, http.StatusUnauthorized, "invalid webhook signature")
		return
	}
	var event struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		EventID   string `json:"event_id"`
		TeamID    string `json:"team_id"`
		Event     struct {
			Type string `json:"type"`
			User string `json:"user"`
			Text string `json:"text"`
		} `json:"event"`
	}
	if err := json.Unmarshal(body, &event); err != nil {
		writeError(w, http.StatusBadRequest, "invalid webhook payload")
		return
	}
	if event.Type == "url_verification" {
		if strings.TrimSpace(event.Challenge) == "" {
			writeError(w, http.StatusBadRequest, "challenge is required")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"challenge": event.Challenge})
		return
	}
	eventID := strings.TrimSpace(event.EventID)
	if eventID == "" {
		eventID = strings.TrimSpace(r.Header.Get("X-Slack-Request-Timestamp")) + ":" + fmt.Sprintf("%x", sha256.Sum256(body))
	}
	now := time.Now().UTC()
	// Slack deliveries only read and add notifications keyed by the event id.
	scope := store.WithMutationScope(r.Context(), store.MutationScope{Resources: []string{eventID}, ExcludeGuestRecipients: true})
	err = s.store.MutateWorkspace(scope, workspaceKey(r), "slack.webhook", eventID, map[string]string{"eventType": event.Event.Type}, func(data *domain.Bootstrap) error {
		recipient := data.Viewer.ID
		for i := range data.IntegrationConnections {
			item := &data.IntegrationConnections[i]
			if item.ID == connection.ID && item.ConnectedBy != "" && !formerMember(data, item.ConnectedBy) {
				recipient = item.ConnectedBy
			}
			if data.IntegrationConnections[i].Provider == "slack" {
				data.IntegrationConnections[i].LastWebhookAt = &now
				data.IntegrationConnections[i].LastError = ""
			}
		}
		if slices.ContainsFunc(data.Notifications, func(item domain.Notification) bool { return item.SourceID == eventID }) {
			return nil
		}
		if recipient == "" || formerMember(data, recipient) {
			return nil
		}
		actor := data.Viewer
		data.Notifications = append(data.Notifications, domain.Notification{ID: idgen.New("notification_slack_"), RecipientID: recipient, Type: "integration", SourceType: "integration", SourceID: eventID, Actor: actor, Category: "integrations", GroupKey: "slack:" + event.TeamID, OccurrenceCount: 1, LatestActorIDs: []string{actor.ID}, CreatedAt: now, UpdatedAt: now})
		return nil
	})
	if err != nil {
		writeReceiverFailure(w, err, "could not persist webhook")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"eventId": eventID})
}

func verifySlackWebhook(connection *domain.IntegrationConnection, r *http.Request, body []byte) bool {
	secret := strings.TrimSpace(connection.Config["signingSecret"])
	if envName := strings.TrimSpace(connection.Config["signingSecretEnv"]); strings.HasPrefix(envName, "FLOW_INTEGRATION_") {
		secret = strings.TrimSpace(os.Getenv(envName))
	}
	if secret == "" {
		secret = strings.TrimSpace(os.Getenv("FLOW_INTEGRATION_SLACK_SIGNING_SECRET"))
	}
	timestamp := strings.TrimSpace(r.Header.Get("X-Slack-Request-Timestamp"))
	if secret == "" || timestamp == "" {
		return false
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || absInt64(time.Now().Unix()-seconds) > 300 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("v0:" + timestamp + ":" + string(body)))
	want := "v0=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(strings.TrimSpace(r.Header.Get("X-Slack-Signature"))))
}

func absInt64(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}

// inferredReviewIssueIDs lists the issues a pull/merge request names in its
// title, description or branch (magic words included): by their identifier,
// or by one they had before they moved to another team.
func inferredReviewIssueIDs(data *domain.Bootstrap, review domain.CodeReview) []string {
	return issueIDsNamedIn(data.Issues, strings.Join([]string{review.Title, review.Description, review.HeadBranch}, " "))
}

// issueIDsNamedIn lists the issues whose identifier appears in text (ENG-1
// does not match ENG-12). An identifier an issue had before it moved to
// another team still names it, unless another issue has it now.
func issueIDsNamedIn(issues []domain.Issue, text string) []string {
	haystack := strings.ToUpper(text)
	ids := make([]string, 0)
	current := make(map[string]bool, len(issues))
	for _, issue := range issues {
		current[strings.ToUpper(issue.Identifier)] = true
	}
	for _, issue := range issues {
		named := issue.Identifier != "" && identifierNamedIn(haystack, strings.ToUpper(issue.Identifier))
		for _, previous := range issue.PreviousIdentifiers {
			if named {
				break
			}
			previous = strings.ToUpper(previous)
			named = previous != "" && !current[previous] && identifierNamedIn(haystack, previous)
		}
		if named {
			ids = append(ids, issue.ID)
		}
	}
	return ids
}

// identifierNamedIn reports whether identifier occurs in haystack (both upper
// case) not followed by another digit.
func identifierNamedIn(haystack, identifier string) bool {
	for offset := 0; ; {
		index := strings.Index(haystack[offset:], identifier)
		if index < 0 {
			return false
		}
		end := offset + index + len(identifier)
		if end == len(haystack) || haystack[end] < '0' || haystack[end] > '9' {
			return true
		}
		offset += index + 1
	}
}

// testIntegrationConnection performs a real provider handshake when a GitLab
// token is supplied. Existing connections keep only a token hash, so a later
// test asks for the token again (or uses an OAuth access token). No credential
// is persisted from this request.
func (s *server) testIntegrationConnection(w http.ResponseWriter, r *http.Request) {
	provider, id := strings.ToLower(r.PathValue("provider")), strings.TrimSpace(r.PathValue("id"))
	if provider != "github" && provider != "gitlab" {
		writeError(w, http.StatusNotFound, "unsupported provider")
		return
	}
	var input struct {
		Token string `json:"token"`
		Host  string `json:"host"`
	}
	if r.ContentLength != 0 {
		if !decodeJSON(w, r, &input) {
			return
		}
	}
	scope := store.MetadataRecordScope{}
	if id != "" {
		scope.Read = []store.RecordKey{{Kind: "integrationConnections", ID: id}}
	}
	data, ok := s.workspaceDataScoped(w, r, scope)
	if !ok {
		return
	}
	var connection *domain.IntegrationConnection
	if id != "" {
		index := slices.IndexFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool { return item.ID == id && item.Provider == provider })
		if index < 0 {
			respondMutation(w, errNotFound, http.StatusOK, nil)
			return
		}
		connection = &data.IntegrationConnections[index]
	}
	if provider == "gitlab" {
		token, host := strings.TrimSpace(input.Token), strings.TrimSpace(input.Host)
		if token == "" && connection != nil {
			token = strings.TrimSpace(s.integrationAccessToken(r.Context(), integrationWorkspace(data, workspaceKey(r)), *connection))
		}
		if host == "" && connection != nil {
			host = strings.TrimSpace(connection.Config["host"])
		}
		if token == "" && connection != nil {
			// Token connections keep the credential in encrypted storage.
			if credential, err := s.gitlabCredential(r.Context(), data.Workspace.URLKey, connection.ID); err == nil {
				token = credential.Token
				if strings.TrimSpace(input.Host) == "" {
					host = credential.URL
				}
			}
		}
		if token == "" {
			persistIntegrationTestError(s, r, provider, id, "GitLab API token is not available")
			writeError(w, http.StatusUnprocessableEntity, "GitLab API token is required to test the connection")
			return
		}
		base, err := normalizeGitLabURL(host, s.loopbackCodeHosts())
		if err != nil {
			persistIntegrationTestError(s, r, provider, id, err.Error())
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		probe, err := s.probeGitLabToken(r.Context(), base, token)
		if err != nil {
			persistIntegrationTestError(s, r, provider, id, err.Error())
			var apiErr *gitlabAPIError
			if errors.As(err, &apiErr) {
				payload := map[string]any{"error": apiErr.Message}
				if details := apiErr.details(); len(details) > 0 {
					payload["current"] = details
				}
				writeJSON(w, http.StatusBadGateway, payload)
				return
			}
			writeErrorFor(w, r, http.StatusBadGateway, err)
			return
		}
		now := time.Now().UTC()
		persistIntegrationTestSuccess(s, r, provider, id, now)
		writeJSON(w, http.StatusOK, map[string]any{"provider": provider, "connectionId": id, "status": "ready", "username": probe.Username, "testedAt": now})
		return
	}
	// GitHub connections are installed through OAuth/app setup. Until an OAuth
	// token is available, the webhook secret is the verifiable local contract.
	if connection == nil {
		writeError(w, http.StatusUnprocessableEntity, "GitHub connection id is required")
		return
	}
	secret := strings.TrimSpace(connection.Config["webhookSecret"])
	if envName := strings.TrimSpace(connection.Config["webhookSecretEnv"]); strings.HasPrefix(envName, "FLOW_INTEGRATION_") {
		secret = os.Getenv(envName)
	}
	if secret == "" {
		persistIntegrationTestError(s, r, provider, id, "webhook secret is not configured")
		writeError(w, http.StatusUnprocessableEntity, "webhook secret is not configured")
		return
	}
	now := time.Now().UTC()
	persistIntegrationTestSuccess(s, r, provider, id, now)
	writeJSON(w, http.StatusOK, map[string]any{"provider": provider, "connectionId": id, "status": "ready", "testedAt": now})
}

func persistIntegrationTestError(s *server, r *http.Request, provider, id, message string) {
	if id == "" {
		return
	}
	_ = s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "integration.connection_tested", id, map[string]string{"provider": provider, "status": "error"}, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "integrationConnections", ID: id}}}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool { return item.ID == id && item.Provider == provider })
		if index < 0 {
			return errNotFound
		}
		data.IntegrationConnections[index].LastError = message
		data.IntegrationConnections[index].LastTestStatus = "error"
		testedAt := time.Now().UTC()
		data.IntegrationConnections[index].LastTestAt = &testedAt
		data.IntegrationConnections[index].UpdatedAt = time.Now().UTC()
		return nil
	})
}

func persistIntegrationTestSuccess(s *server, r *http.Request, provider, id string, testedAt time.Time) {
	if id == "" {
		return
	}
	_ = s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "integration.connection_tested", id, map[string]string{"provider": provider, "status": "ready"}, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "integrationConnections", ID: id}}}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.IntegrationConnections, func(item domain.IntegrationConnection) bool { return item.ID == id && item.Provider == provider })
		if index < 0 {
			return errNotFound
		}
		data.IntegrationConnections[index].LastError = ""
		data.IntegrationConnections[index].LastTestStatus = "ready"
		data.IntegrationConnections[index].LastTestAt = &testedAt
		data.IntegrationConnections[index].UpdatedAt = testedAt
		return nil
	})
}

func (s *server) webhookConnection(r *http.Request, provider string) (*store.IntegrationWebhookCredentials, func(), error) {
	if s.store.BoundedMetadataEnabled() {
		credentials, found, release, err := s.store.BeginIntegrationWebhookCredentials(r.Context(), workspaceKey(r), provider)
		if err != nil || !found {
			return nil, release, err
		}
		return &credentials, release, nil
	}
	data, ok := s.store.WorkspaceMetadata(workspaceKey(r))
	if !ok {
		return nil, func() {}, nil
	}
	for index := range data.IntegrationConnections {
		if data.IntegrationConnections[index].Provider == provider && slices.Contains([]string{"configured", "connected"}, data.IntegrationConnections[index].Status) {
			credentials := integrationWebhookCredentials(data.IntegrationConnections[index])
			return &credentials, func() {}, nil
		}
	}
	return nil, func() {}, nil
}

func verifyCodeWebhook(provider string, connection *domain.IntegrationConnection, r *http.Request, body []byte) bool {
	secret := connection.Config["webhookSecret"]
	if envName := strings.TrimSpace(connection.Config["webhookSecretEnv"]); strings.HasPrefix(envName, "FLOW_INTEGRATION_") {
		secret = os.Getenv(envName)
	}
	if secret == "" {
		return false
	}
	if provider == "github" {
		raw := strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))
		if !strings.HasPrefix(raw, "sha256=") {
			return false
		}
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(body)
		want, err := hex.DecodeString(strings.TrimPrefix(raw, "sha256="))
		return err == nil && hmac.Equal(mac.Sum(nil), want)
	}
	return hmac.Equal([]byte(secret), []byte(strings.TrimSpace(r.Header.Get("X-Gitlab-Token"))))
}

type externalCodeReviewEvent struct {
	Sender struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"sender"`
	RequestedTeam *struct {
		Slug string `json:"slug"`
	} `json:"requested_team"`
	Comment struct {
		Body string `json:"body"`
	} `json:"comment"`
	Review struct {
		Body string `json:"body"`
	} `json:"review"`
	Action      string `json:"action"`
	Number      int    `json:"number"`
	Title       string `json:"title"`
	Description string `json:"description"`
	ExternalURL string `json:"url"`
	Repository  struct {
		FullName string `json:"full_name"`
		Path     string `json:"path_with_namespace"`
	} `json:"repository"`
	Project struct {
		PathWithNamespace string `json:"path_with_namespace"`
		WebURL            string `json:"web_url"`
	} `json:"project"`
	PullRequest struct {
		Number  int    `json:"number"`
		ID      int64  `json:"id"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
		Merged  bool   `json:"merged"`
		User    struct {
			Login string `json:"login"`
		} `json:"user"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
		Head struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Additions int `json:"additions"`
		Deletions int `json:"deletions"`
		Commits   int `json:"commits"`
	} `json:"pull_request"`
	ObjectAttributes struct {
		ID           int64  `json:"id"`
		IID          int    `json:"iid"`
		Title        string `json:"title"`
		Description  string `json:"description"`
		URL          string `json:"url"`
		State        string `json:"state"`
		Action       string `json:"action"`
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
		LastCommit   struct {
			ID string `json:"id"`
		} `json:"last_commit"`
	} `json:"object_attributes"`
	User struct {
		Login    string `json:"login"`
		Username string `json:"username"`
	} `json:"user"`
	Reviewers []struct {
		Login    string `json:"login"`
		Username string `json:"username"`
	} `json:"requested_reviewers"`
	ReviewersGitlab []struct {
		Username string `json:"username"`
	} `json:"reviewers"`
}

func (e externalCodeReviewEvent) ExternalID() string {
	if e.PullRequest.ID != 0 {
		return strconv.FormatInt(e.PullRequest.ID, 10)
	}
	if e.ObjectAttributes.ID != 0 {
		return strconv.FormatInt(e.ObjectAttributes.ID, 10)
	}
	return strconv.Itoa(e.Number)
}

func (e externalCodeReviewEvent) toReview(provider string, actor domain.User, now time.Time) domain.CodeReview {
	r := domain.CodeReview{ID: idgen.New("review_"), SlugID: fmt.Sprintf("%s-%d", provider, e.Number), Provider: provider, ExternalID: e.ExternalID(), Number: e.Number, Status: "open", RepositoryOwner: "", RepositoryName: "", URL: e.ExternalURL, Author: actor, ReviewerIDs: []string{}, TeamReviewers: []string{}, IssueIDs: []string{}, BranchState: "upToDate", Checks: []domain.ReviewCheck{}, Files: []domain.ReviewFile{}, Events: []domain.ReviewEvent{}, CreatedAt: now, UpdatedAt: now}
	e.applyToReview(&r, now)
	return r
}

func (e externalCodeReviewEvent) applyToReview(r *domain.CodeReview, now time.Time) {
	if e.PullRequest.ID != 0 {
		r.Title, r.Description, r.URL = e.PullRequest.Title, e.PullRequest.Body, e.PullRequest.HTMLURL
		r.BaseBranch, r.HeadBranch = e.PullRequest.Base.Ref, e.PullRequest.Head.Ref
		r.Additions, r.Deletions, r.CommitCount = e.PullRequest.Additions, e.PullRequest.Deletions, e.PullRequest.Commits
		if e.PullRequest.Merged {
			r.Status = "merged"
		} else if e.PullRequest.State == "closed" {
			r.Status = "closed"
		}
	}
	if e.ObjectAttributes.ID != 0 {
		r.Title, r.Description, r.URL = e.ObjectAttributes.Title, e.ObjectAttributes.Description, e.ObjectAttributes.URL
		r.BaseBranch, r.HeadBranch = e.ObjectAttributes.TargetBranch, e.ObjectAttributes.SourceBranch
		state := strings.ToLower(strings.TrimSpace(e.ObjectAttributes.State))
		action := strings.ToLower(strings.TrimSpace(e.ObjectAttributes.Action))
		if state == "merged" || action == "merge" {
			r.Status = "merged"
		} else if state == "closed" || action == "close" {
			r.Status = "closed"
		} else if state == "opened" || state == "open" || action == "reopen" {
			r.Status = "open"
		}
	}
	if r.Title == "" {
		r.Title = e.Title
	}
	if e.Repository.FullName != "" {
		parts := strings.SplitN(e.Repository.FullName, "/", 2)
		if len(parts) == 2 {
			r.RepositoryOwner, r.RepositoryName = parts[0], parts[1]
		}
	} else if e.Repository.Path != "" {
		parts := strings.SplitN(e.Repository.Path, "/", 2)
		if len(parts) == 2 {
			r.RepositoryOwner, r.RepositoryName = parts[0], parts[1]
		}
	} else if e.Project.PathWithNamespace != "" {
		parts := strings.SplitN(e.Project.PathWithNamespace, "/", 2)
		if len(parts) == 2 {
			r.RepositoryOwner, r.RepositoryName = parts[0], parts[1]
		}
	}
	if r.URL == "" {
		r.URL = e.ExternalURL
	}
	r.UpdatedAt = now
}

func reviewEventType(provider string, event externalCodeReviewEvent) string {
	if provider != "gitlab" {
		return event.Action
	}
	switch strings.ToLower(strings.TrimSpace(event.ObjectAttributes.Action)) {
	case "open", "opened", "reopen", "reopened":
		return "opened"
	case "merge", "merged":
		return "merged"
	case "close", "closed":
		return "closed"
	case "update", "updated":
		return "updated"
	default:
		return event.Action
	}
}

func appendCodeReviewNotifications(data *domain.Bootstrap, review domain.CodeReview, event externalCodeReviewEvent, eventID string, actor domain.User, recipients []string, now time.Time) []domain.Notification {
	result := append([]domain.Notification{}, data.Notifications...)
	for _, recipient := range uniqueStrings(recipients) {
		if formerMember(data, recipient) {
			continue
		}
		if settings, ok := data.UserSettings[recipient]; ok && !reviewNotificationEnabled(settings, event) {
			continue
		}
		preferences, ok := data.NotificationPreferences[recipient]
		if !ok {
			preferences = defaultPreferences(recipient)
		}
		if !preferences.Inbox.Enabled || !categoryEnabled(preferences.Inbox, "reviews") {
			continue
		}
		result = append(result, domain.Notification{ID: fmt.Sprintf("notification_review_%s_%s", idgen.Stamp(), recipient), RecipientID: recipient, Type: "codeReview", SourceType: "codeReview", SourceID: eventID, ReviewID: review.ID, Actor: actor, Category: "reviews", GroupKey: "review:" + review.ID, OccurrenceCount: 1, LatestActorIDs: []string{actor.ID}, CreatedAt: now, UpdatedAt: now})
		enqueueNotificationDeliveries(data, result[len(result)-1], preferences)
	}
	return result
}

func reviewerLogins(event externalCodeReviewEvent) []string {
	result := []string{}
	for _, reviewer := range event.Reviewers {
		if reviewer.Login != "" {
			result = append(result, reviewer.Login)
		}
	}
	for _, reviewer := range event.ReviewersGitlab {
		if reviewer.Username != "" {
			result = append(result, reviewer.Username)
		}
	}
	return result
}
func uniqueStrings(values []string) []string {
	result := []string{}
	seen := map[string]bool{}
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

// codeReviewLinkedMembers maps the event's logins (author, sender,
// reviewers) of members who linked an account on the event's host.
func (s *server) codeReviewLinkedMembers(ctx context.Context, workspace, provider string, event externalCodeReviewEvent, logins ...string) (map[string]domain.User, error) {
	data, ok, err := s.store.WorkspaceMetadataFieldsContext(ctx, workspace, "users", "members")
	if err != nil || !ok {
		return nil, err
	}
	hostName := ""
	for _, candidate := range []string{event.PullRequest.HTMLURL, event.ObjectAttributes.URL, event.Project.WebURL, event.ExternalURL} {
		if parsed, err := url.Parse(strings.TrimSpace(candidate)); err == nil && parsed.Host != "" {
			hostName = strings.ToLower(parsed.Host)
			break
		}
	}
	return s.readCodeHostMemberLogins(ctx, &data, provider, hostName, append(logins, reviewerLogins(event)...)...)
}

// linkedActor attributes a host login: a member's linked account first, then
// an application's GitHub username, else fallback.
func linkedActor(linked, appUsers map[string]domain.User, login string, fallback domain.User) domain.User {
	if user, ok := linked[strings.ToLower(strings.TrimSpace(login))]; ok && login != "" {
		return user
	}
	return githubActor(appUsers, login, fallback)
}

// A linked login identifies one reviewer. Match names only for unlinked logins.
func linkedReviewerIDs(data *domain.Bootstrap, event externalCodeReviewEvent, linked map[string]domain.User) []string {
	result := []string{}
	for _, login := range reviewerLogins(event) {
		if user, ok := linked[strings.ToLower(strings.TrimSpace(login))]; ok {
			result = append(result, user.ID)
			continue
		}
		for _, user := range data.Users {
			local := strings.SplitN(user.Email, "@", 2)[0]
			if strings.EqualFold(login, user.Name) || strings.EqualFold(login, user.DisplayName) || strings.EqualFold(login, local) {
				result = append(result, user.ID)
			}
		}
	}
	return uniqueStrings(result)
}
