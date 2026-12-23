package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func chatFixture(t *testing.T) (*chatWorkflowFixture, *scaleDatabase, domain.Issue) {
	t.Helper()
	f := newChatWorkflowFixture(t)
	database := newScaleDatabase(t)
	f.s.store = database.repo
	if err := database.repo.EnsureChatIntegrationsSchema(t.Context()); err != nil {
		t.Fatal(err)
	}
	data, found := database.repo.BootstrapFor(database.key)
	if !found || len(data.Issues) == 0 {
		t.Fatal("owned chat fixture lacks an issue")
	}
	f.record.WorkspaceKey, f.record.ConnectionID = database.key, idgen.New("sw44-connection-")
	f.record.AppID, f.record.TenantKey = idgen.New("cli_sw44_"), idgen.New("sw44-tenant-")
	f.identity.UserID = data.Viewer.ID
	f.identity.TenantKey = f.record.TenantKey
	f.binding.ID, f.binding.ConnectionID, f.binding.TeamID = idgen.New("sw44-binding-"), f.record.ConnectionID, data.Issues[0].Team.ID
	if err := database.repo.PutChatIntegration(t.Context(), f.record); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := database.repo.DeleteConnectorSecret(ctx, chatCredentialID(f.record)); err != nil {
			t.Error("clean up owned chat credentials", err)
		}
		if err := database.repo.DeleteChatIntegration(ctx, database.key, f.record.ConnectionID); err != nil {
			t.Error("clean up owned chat integration", err)
		}
	})
	if err := database.repo.PutChatIdentity(t.Context(), database.key, f.record.ConnectionID, f.identity); err != nil {
		t.Fatal(err)
	}
	if err := database.repo.PutChatBinding(t.Context(), database.key, f.binding); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(f.credentials)
	if err := database.repo.PutConnectorSecret(t.Context(), chatCredentialID(f.record), raw, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := f.s.syncChatConnection(t.Context(), f.record, f.identity.UserID, "connected", "", "Chat delivery: previous failure"); err != nil {
		t.Fatal(err)
	}
	return f, database, data.Issues[0]
}

func chatJobScopeClaim(t *testing.T, f *chatWorkflowFixture, issue domain.Issue, attempts int) domain.ChatJob {
	t.Helper()
	return claimChatNotification(t, f, attempts, chatNotificationJob{
		BindingID: f.binding.ID, BindingScope: chatBindingFingerprint(f.binding),
		IssueID: issue.ID, Kind: "result", PersonalOpenID: f.identity.OpenID, Operation: "create",
	})
}

func claimChatNotification(t *testing.T, f *chatWorkflowFixture, attempts int, item chatNotificationJob) domain.ChatJob {
	t.Helper()
	payload, _ := json.Marshal(item)
	job := domain.ChatJob{ID: idgen.New("sw44-job-"), WorkspaceKey: f.record.WorkspaceKey,
		ConnectionID: f.record.ConnectionID, Kind: "notification", DedupKey: idgen.New("sw44-dedup-"), Payload: payload}
	if added, err := f.s.store.EnqueueChatJob(t.Context(), job); err != nil || !added {
		t.Fatal("enqueue owned job", added, err)
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		jobs, err := f.s.store.ClaimChatJobs(t.Context(), f.record.WorkspaceKey, job.Kind, 1, time.Now().Add(time.Second))
		if err != nil || len(jobs) != 1 {
			t.Fatal("claim owned job", attempt, jobs, err)
		}
		job = jobs[0]
		if attempt < attempts {
			if err := f.s.store.FinishChatJob(t.Context(), job, "pending", time.Now().Add(-time.Second), ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	return job
}

type chatResult struct {
	Status, LastError, HealthError string
	Attempts, Messages             int
	LeaseReleased, HealthDelivered bool
	Canceled                       bool
}

func chatJobScopeRun(t *testing.T, mode string, bounded bool, jobs int) []chatResult {
	t.Helper()
	f, database, issue := chatFixture(t)
	if bounded {
		view, err := database.repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), database.key)
		if err != nil {
			t.Fatal(err)
		}
		f.s.store = view
	}
	outer, closeOuter := beginMetadataOutputReads(t.Context())
	defer closeOuter()
	outerScope := outer.Value(requestResourceReadsKey{}).(*requestResourceReads)
	outerClosed := 0
	if !registerRequestReadClose(outer, func() { outerClosed++ }) {
		t.Fatal("missing outer control scope")
	}
	var results []chatResult
	var priorScope *requestResourceReads
	for index := range jobs {
		attempts := 1
		if mode == "exhausted" || mode == "processing-final" {
			attempts = 8
		}
		job := chatJobScopeClaim(t, f, issue, attempts)
		ctx, cancel := context.WithCancel(outer)
		var scope *requestResourceReads
		closed, finishStatements, healthStatements, posts := 0, 0, 0, 0
		sentBefore := len(f.sent)
		transport := http.DefaultTransport
		http.DefaultTransport = chatWorkflowTransport(func(request *http.Request) (*http.Response, error) {
			if request.Method != http.MethodPost || !strings.Contains(request.URL.Path, "/im/v1/messages") {
				return transport.RoundTrip(request)
			}
			posts++
			if bounded {
				current, ok := request.Context().Value(requestResourceReadsKey{}).(*requestResourceReads)
				if !ok || current == nil || current == outerScope || current == priorScope {
					t.Fatal("claimed job borrowed an outer or previous job's output scope")
				}
				if scope == nil {
					scope = current
					if !registerRequestReadClose(request.Context(), func() { closed++ }) {
						t.Fatal("job scope refused output before its platform operation")
					}
				} else if scope != current {
					t.Fatal("one claimed job replaced its scope between platform calls")
				}
				if f.s.store.MetadataWorkUsedForTesting() == 0 {
					t.Fatal("actual point response was released before sending its result")
				}
			}
			switch mode {
			case "retry", "exhausted":
				response := chatTestResponse(http.StatusTooManyRequests, `{"code":99991400}`)
				response.Header.Set("Retry-After", "90")
				return response, nil
			case "platform-final":
				return chatTestResponse(http.StatusBadRequest, `{"code":230013}`), nil
			case "processing-final":
				return chatTestResponse(http.StatusOK, `{"code":0,"data":{"message_id":7}}`), nil
			case "cancel":
				cancel()
				return nil, context.Canceled
			default:
				return transport.RoundTrip(request)
			}
		})
		observed := store.WithSQLStatementObserver(ctx, func(query string) {
			if posts == 0 {
				return
			}
			finish := strings.HasPrefix(query, "UPDATE chat_jobs SET status=?")
			health := strings.Contains(query, "FROM chat_integrations")
			if !finish && !health {
				return
			}
			if finish {
				finishStatements++
			} else {
				healthStatements++
			}
			if bounded {
				if scope == nil || scope.closed || closed != 0 || f.s.store.MetadataWorkUsedForTesting() == 0 {
					t.Error("job output closed before health/FinishChatJob SQL", query, closed)
				}
			}
		})
		before := time.Now()
		err := f.s.processChatClaimedJob(observed, job)
		after := time.Now()
		http.DefaultTransport = transport
		cancel()
		if mode == "cancel" {
			if !errors.Is(err, context.Canceled) {
				t.Fatal("parent cancellation was not returned", err)
			}
		} else if err != nil {
			t.Fatal("claimed job lifecycle failed", mode, bounded, err)
		}
		if bounded && (scope == nil || !scope.closed || closed != 1 || f.s.store.MetadataWorkUsedForTesting() != 0) {
			t.Fatal("job scope did not end with this claimed job", index, closed, f.s.store.MetadataWorkUsedForTesting())
		}
		if outerScope.closed || outerClosed != 0 {
			t.Fatal("one job completed the containing worker/request scope")
		}
		priorScope = scope
		result := chatResult{Messages: len(f.sent) - sentBefore, Canceled: errors.Is(err, context.Canceled)}
		var runAt, lease int64
		rows := database.query(t, `SELECT status,attempts,run_at,lease_until,last_error FROM chat_jobs WHERE id=?`, job.ID)
		if !rows.Next() {
			rows.Close()
			t.Fatal("finished job disappeared")
		}
		if err := rows.Scan(&result.Status, &result.Attempts, &runAt, &lease, &result.LastError); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		result.LeaseReleased = lease == 0
		if err := database.repo.ReloadWorkspace(t.Context(), database.key); err != nil {
			t.Fatal("reload canonical job health", err)
		}
		data, found := database.repo.WorkspaceMetadataFields(database.key, "integrationConnections")
		if !found {
			t.Fatal("job health workspace disappeared")
		}
		for _, connection := range data.IntegrationConnections {
			if connection.ID == f.record.ConnectionID {
				result.HealthError = connection.LastError
				result.HealthDelivered = connection.LastDeliveryAt != nil
			}
		}
		wantStatus := "failed"
		switch mode {
		case "success":
			wantStatus = "completed"
			if !result.HealthDelivered || result.HealthError != "" || healthStatements == 0 {
				t.Fatal("successful send did not record and clear health", result, healthStatements)
			}
		case "retry":
			wantStatus = "pending"
			if runAt < before.Add(90*time.Second).UnixMilli() || runAt > after.Add(90*time.Second).UnixMilli() ||
				result.HealthDelivered || result.HealthError != "Chat delivery: previous failure" {
				t.Fatal("Retry-After or nonfinal health behavior changed", result, time.UnixMilli(runAt))
			}
		case "cancel":
			wantStatus = "processing"
		}
		if result.Status != wantStatus || result.Attempts != attempts || result.LeaseReleased != (mode != "cancel") ||
			finishStatements != 1 {
			t.Fatal("job finalization/attempt/lease changed", mode, result, finishStatements)
		}
		if mode == "platform-final" || mode == "exhausted" {
			if !strings.HasPrefix(result.HealthError, "Chat delivery: Chat platform request failed") || healthStatements == 0 {
				t.Fatal("final platform failure did not update health", result, healthStatements)
			}
		}
		if mode == "processing-final" && (!strings.HasPrefix(result.HealthError, chatProcessingErrorPrefix) ||
			result.LastError != result.HealthError || healthStatements == 0) {
			t.Fatal("error-derived processing health/message changed", result, healthStatements)
		}
		results = append(results, result)
	}
	closeOuter()
	if outerClosed != 1 {
		t.Fatal("outer control lifetime did not close exactly once", outerClosed)
	}
	return results
}

func TestChatClaimedJobScopeLifecycle(t *testing.T) {
	for _, mode := range []string{"success", "retry", "platform-final", "processing-final", "exhausted", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			jobs := 1
			if mode == "success" {
				jobs = 2
			}
			literal := chatJobScopeRun(t, mode, false, jobs)
			bounded := chatJobScopeRun(t, mode, true, jobs)
			if !reflect.DeepEqual(literal, bounded) {
				t.Fatal("extracted owned job differs from literal lifecycle", fmt.Sprint(literal), fmt.Sprint(bounded))
			}
		})
	}
}

func TestChatDeliveryDeadline(t *testing.T) {
	for _, mode := range []string{"uuid", "patch", "retry-after", "later-message", "expired", "sending"} {
		t.Run(mode, func(t *testing.T) {
			f, db, issue := chatFixture(t)
			item := chatNotificationJob{
				BindingID: f.binding.ID, BindingScope: chatBindingFingerprint(f.binding),
				IssueID: issue.ID, Kind: "result", PersonalOpenID: f.identity.OpenID, Operation: "create",
			}
			if mode == "patch" {
				item.Kind = "refresh"
				if err := f.s.store.PutChatMessage(t.Context(), domain.ChatMessage{
					ID: idgen.New("card_"), WorkspaceKey: db.key, ConnectionID: f.record.ConnectionID, ChatID: f.binding.ChatID,
					MessageID: "card", IssueID: issue.ID, Version: "-1",
				}); err != nil {
					t.Fatal(err)
				}
			}
			job := claimChatNotification(t, f, 1, item)
			ctx, cancel := context.WithTimeout(t.Context(), chatWorkspaceTimeout/2)
			defer cancel()
			outer, _ := ctx.Deadline()
			transport := http.DefaultTransport
			defer func() { http.DefaultTransport = transport }()
			calls := 0
			http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
				if (r.Method != http.MethodPost && r.Method != http.MethodPatch) || !strings.Contains(r.URL.Path, "/im/v1/messages") {
					return transport.RoundTrip(r)
				}
				calls++
				deadline, ok := r.Context().Deadline()
				if !ok || outer.Sub(deadline) < 3*time.Second {
					t.Error("no time left to record a result after the send deadline")
				}
				if mode == "sending" && calls == 2 {
					return chatTestResponse(http.StatusBadRequest, `{"code":230049}`), nil
				}
				if mode == "retry-after" && calls == 2 {
					response := chatTestResponse(http.StatusTooManyRequests, `{"code":99991400}`)
					response.Header.Set("Retry-After", "3600")
					return response, nil
				}
				// The receiver accepts the message, but its response is lost.
				resp, err := transport.RoundTrip(r)
				if mode != "later-message" && calls == 1 || mode == "later-message" && calls == 2 {
					resp.Body.Close()
					return nil, context.DeadlineExceeded
				}
				return resp, err
			})
			run := func(want string) {
				t.Helper()
				if err := f.s.processChatClaimedJob(ctx, job); err != nil {
					t.Fatal(err)
				}
				rows := db.query(t, "SELECT status,lease_until,last_error FROM chat_jobs WHERE id=?", job.ID)
				defer rows.Close()
				var status, message string
				var lease int64
				if !rows.Next() {
					t.Fatal("missing job")
				}
				if err := rows.Scan(&status, &lease, &message); err != nil {
					t.Fatal(err)
				}
				if status != want || lease != 0 || want == "pending" && !(mode == "sending" && calls == 2) && !strings.Contains(message, "timed out") || want == "failed" && !strings.Contains(message, "unconfirmed") {
					t.Fatalf("calls=%d status=%s lease=%d error=%q, want %s", calls, status, lease, message, want)
				}
			}
			if mode == "expired" {
				// A later tick still uses the original deadline, even after retention.
				first := time.Now().Add(-26 * time.Hour)
				until, err := f.s.store.ChatMessageRetryDeadline(ctx, job.ID, chatKey(chatKey(job.DedupKey, "success"), "personal_text")[:32], first)
				if err != nil || until.UnixMilli() != first.Add(55*time.Minute).UnixMilli() {
					t.Fatal("first send deadline", until, err)
				}
				if err := f.s.store.PurgeChatHistory(ctx, time.Now()); err != nil {
					t.Fatal(err)
				}
				run("failed")
				if calls != 0 {
					t.Fatal("sent outside the original window")
				}
				return
			}
			run("pending")
			jobs, err := f.s.store.ClaimChatJobs(ctx, db.key, job.Kind, 1, time.Now().Add(time.Minute))
			if err != nil || len(jobs) != 1 || jobs[0].Attempts != 2 {
				t.Fatal("retry", len(jobs), err)
			}
			job = jobs[0]
			if mode == "retry-after" {
				run("failed")
				return
			}
			if mode == "sending" {
				run("pending")
				jobs, err = f.s.store.ClaimChatJobs(ctx, db.key, job.Kind, 1, time.Now().Add(time.Minute))
				if err != nil || len(jobs) != 1 || jobs[0].Attempts != 3 {
					t.Fatal("retry after in-progress response", len(jobs), err)
				}
				job = jobs[0]
			}
			run("completed")
			if mode == "patch" {
				if calls != 2 || len(f.patched) != 2 || !reflect.DeepEqual(f.patched[0], f.patched[1]) {
					t.Fatal("expected two identical card updates")
				}
				return
			}
			repeated := 1
			if mode == "later-message" {
				repeated = 2
			}
			if len(f.responseIDs) != 2 || len(f.sent) != repeated+2 {
				t.Fatalf("sent %d messages for %d IDs", len(f.sent), len(f.responseIDs))
			}
			for i := range repeated {
				if uuid, ok := f.sent[i]["uuid"].(string); !ok || uuid == "" || f.sent[i+repeated]["uuid"] != uuid {
					t.Fatalf("message %d changed its uuid on retry", i)
				}
			}
		})
	}
}

func TestChatPostWithoutUUIDTimeout(t *testing.T) {
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded })
	err := chatRequest(t.Context(), chatBaseURL("feishu")+"/open-apis/im/v1/messages", http.MethodPost, "", map[string]any{"content": "test"}, nil)
	if !chatJobFinal(err, domain.ChatJob{Attempts: 1}) || !strings.Contains(err.Error(), "unconfirmed") {
		t.Fatalf("want final unconfirmed send, got %v", err)
	}
	http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
		if trace := httptrace.ContextClientTrace(r.Context()); trace != nil && trace.GetConn != nil {
			trace.GetConn(r.URL.Host)
		}
		return nil, context.DeadlineExceeded
	})
	for _, path := range []string{"/open-apis/im/v1/messages", "/open-apis/auth/v3/tenant_access_token/internal"} {
		err := chatRequest(t.Context(), chatBaseURL("feishu")+path, http.MethodPost, "", map[string]any{}, nil)
		if err == nil || chatJobFinal(err, domain.ChatJob{Attempts: 1}) {
			t.Errorf("before send %s: %v", path, err)
		}
	}
}

func TestChatIssueCardRetryKeepsUUID(t *testing.T) {
	f, _, issue := chatFixture(t)
	platform := f.threadPlatform(t)
	// The first attempt saved the thread before a later step failed.
	for range 2 {
		f.notify(t, "issue.status_changed", issue.ID, "same-job")
	}
	if len(f.sent) != 2 || f.sent[0]["uuid"] != f.sent[1]["uuid"] || len(f.responseIDs) != 1 {
		t.Fatalf("two attempts produced %d messages", len(f.responseIDs))
	}
	root := f.thread(t, issue.ID)
	platform.gone[root.RootMessageID] = true
	for range 2 {
		f.notify(t, "issue.status_changed", issue.ID, "same-job")
	}
	if len(f.sent) != 4 || f.sent[2]["uuid"] == f.sent[0]["uuid"] || f.sent[3]["uuid"] != f.sent[2]["uuid"] || len(f.responseIDs) != 2 {
		t.Fatalf("replacement and replay produced %d messages, want two", len(f.responseIDs))
	}
}

func TestChatReplacedThreadMessages(t *testing.T) {
	for _, key := range []string{"same-job", "later-job"} {
		t.Run(key, func(t *testing.T) {
			f, _, issue := chatFixture(t)
			platform := f.threadPlatform(t)
			f.notify(t, "issue.status_changed", issue.ID, "same-job")
			thread := f.thread(t, issue.ID)
			reply := func() string {
				t.Helper()
				id, err := f.s.chatReplyToThread(t.Context(), f.record, &thread, f.binding, issue, key, chatInteractive(chatNoticeCard("Comment")), "same-comment")
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			first := reply()
			previous := thread.RootMessageID
			platform.gone[previous] = true
			second := reply()
			if previous == thread.RootMessageID || first == second || reply() != second || len(f.responseIDs) != 4 {
				t.Fatal("replacement needs a new root and a new comment, each stable on replay")
			}
		})
	}
}

func TestChatNotificationReadRetry(t *testing.T) {
	f, db, issue := chatFixture(t)
	job := chatJobScopeClaim(t, f, issue, 1)
	if err := f.s.store.PutChatMessage(t.Context(), domain.ChatMessage{
		ID: idgen.New("card_"), WorkspaceKey: db.key, ConnectionID: f.record.ConnectionID, ChatID: f.binding.ChatID,
		MessageID: "card", IssueID: issue.ID, Version: "-1",
	}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"notification", "recipient", "refresh", "request"} {
		t.Run(step, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			table := " FROM issue_records "
			if step == "recipient" || step == "request" {
				table = " FROM chat_identities "
			}
			ctx = store.WithSQLStatementObserver(ctx, func(query string) {
				if strings.Contains(query, table) {
					cancel()
				}
			})
			var err error
			switch step {
			case "refresh":
				err = f.s.chatRefreshIssueCards(ctx, f.record, f.binding, issue)
			case "request":
				err = f.s.chatSendRequestResult(ctx, f.record, f.binding, issue, job, chatNotificationJob{PersonalOpenID: f.identity.OpenID})
			default:
				err = f.s.processChatNotification(ctx, f.record, job)
			}
			if !errors.Is(err, context.Canceled) || chatJobFinal(err, job) {
				t.Fatalf("read canceled=%v, want retryable cancellation, got %v", ctx.Err() != nil, err)
			}
		})
	}
}

func TestChatShortTickLeavesJobsPending(t *testing.T) {
	f, db, issue := chatFixture(t)
	job := chatJobScopeClaim(t, f, issue, 1)
	if err := f.s.store.FinishChatJob(t.Context(), job, "pending", time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if err := f.s.processChatJobs(ctx, db.key); err != nil {
		t.Fatal(err)
	}
	jobs, err := f.s.store.ClaimChatJobs(t.Context(), db.key, job.Kind, 1, time.Now())
	if err != nil || len(jobs) != 1 || jobs[0].Attempts != 2 {
		t.Fatal("short tick consumed a pending job", len(jobs), err)
	}
}

func TestChatMessageRetryWindows(t *testing.T) {
	f, _, issue := chatFixture(t)
	job := chatJobScopeClaim(t, f, issue, 1)
	first := time.Now().Add(-70 * time.Minute)
	until, err := f.s.store.ChatMessageRetryDeadline(t.Context(), job.ID, chatKey(job.DedupKey+":reply", "dm")[:32], first)
	if err != nil {
		t.Fatal(err)
	}
	progress := &chatDeliveryProgress{jobID: job.ID, retryUntil: until}
	ctx := context.WithValue(t.Context(), chatDeliveryProgressKey{}, progress)
	send := func(key string) error {
		_, _, err := f.s.chatDMSend(ctx, f.record, f.identity.OpenID, "", job.DedupKey+key, chatNoticeCard("Reply"))
		return err
	}
	if err := send(":reply"); err == nil {
		t.Fatal("expired reply was sent")
	}
	before := time.Now()
	if err := send(":approval:1"); err != nil {
		t.Fatal("first approval after an hour", err)
	}
	if progress.retryUntil.Before(before.Add(55*time.Minute-time.Millisecond)) || progress.retryUntil.After(time.Now().Add(55*time.Minute)) {
		t.Fatal("expected a new 55 minute window")
	}
	// A resumed worker must still respect the original reply's deadline.
	progress.retryUntil = time.Time{}
	if err := send(":reply"); err == nil || len(f.sent) != 1 {
		t.Fatal("expected just the approval")
	}
}

func TestChatUnconfirmedDeliveryCode(t *testing.T) {
	for _, err := range []*chatPlatformError{{SendTimedOut: true}, {WindowExpired: true}} {
		if got := chatErrorCode("Chat delivery: " + err.Error()); got != "chat_delivery_unconfirmed" {
			t.Errorf("unconfirmed delivery mapped to %s", got)
		}
	}
	if got := chatErrorCode("Chat delivery: request failed"); got != "chat_delivery_failed" {
		t.Error(got)
	}
}
