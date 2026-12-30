package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type agentSessionLifecycleState struct {
	Native map[string]json.RawMessage
}

func stateFor(t *testing.T, f scaleIssueUpdateFixture, repo *store.SQLiteStore) agentSessionLifecycleState {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	got := agentSessionLifecycleState{Native: map[string]json.RawMessage{}}
	fields := []string{"agentSessions", "agentActivities", "viewer", "users", "members"}
	if !repo.BoundedMetadataEnabled() {
		data, found := repo.WorkspaceMetadataFields(workspace, fields...)
		if !found {
			t.Fatal("legacy session fixture missing")
		}
		values := []any{data.AgentSessions, data.AgentActivities, data.Viewer, data.Users, data.Members}
		for i, field := range fields {
			raw, err := json.Marshal(values[i])
			if err != nil {
				t.Fatal(err)
			}
			got.Native[field] = raw
		}
		return got
	}
	read, found, err := repo.BeginInstalledMetadataRead(t.Context(), workspace)
	if err != nil || !found {
		t.Fatal("owned installed session fixture", found, err)
	}
	defer read.Close()
	for _, field := range fields {
		var raw strings.Builder
		if err := read.StreamFieldJSON(t.Context(), field, &raw); err != nil {
			t.Fatal(err)
		}
		got.Native[field] = json.RawMessage(raw.String())
	}
	return got
}

func agentSessionLifecycleReloadSource(t *testing.T, f scaleIssueUpdateFixture, repo *store.SQLiteStore) {
	t.Helper()
	// Both loaders keep an exact installed copy. Advance only the owned
	// fixture's metadata revision so this test reaches the actual SQL path.
	f.exec(t, `UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind='metadata'`, f.data.Workspace.URLKey)
	decodes := repo.WorkspaceMetadataDecodes()
	if err := repo.ReloadWorkspace(t.Context(), f.data.Workspace.URLKey); err != nil {
		t.Fatal("session source reload", err)
	}
	if !repo.BoundedMetadataEnabled() && repo.WorkspaceMetadataDecodes() <= decodes {
		t.Fatal("literal SQL-loaded source did not decode")
	}
	if repo.BoundedMetadataEnabled() && repo.WorkspaceMetadataDecodes() != decodes {
		t.Fatal("bounded source reload used full hydration")
	}
}

func agentSessionLifecycleSeed(t *testing.T, f scaleIssueUpdateFixture, owner domain.User, operation, shape string) (domain.AgentMessage, string) {
	t.Helper()
	at := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	message := workerReplyMessage("sw198-reply", at)
	if operation != "sweep" {
		message.ID = workerChatMessagePrefix + message.ID
		// The real fixture HTTP server has its own recovery ticker. These
		// CAS/marker cases deliberately have no durable worker run; keep
		// that unrelated ticker from expiring their synthetic reply.
		future := at.AddDate(10, 0, 0)
		message.UpdatedAt = &future
	} else {
		// Only the separate service under test should interrupt this
		// abandoned reply. The fixture's unrelated live ticker stays out.
		f.service.agentLiveReplies.Store(message.ID, &agentLiveReply{})
		t.Cleanup(func() { f.service.agentLiveReplies.Delete(message.ID) })
	}
	session := domain.AgentSession{
		ID: "sw198-session", SlugID: "sw198-old-slug", UserID: owner.ID,
		Title: "Native session", Messages: []domain.AgentMessage{message},
		IssueIDs: []string{f.triage.ID}, ProjectIDs: []string{}, SkillIDs: nil,
		CreatedAt: at, UpdatedAt: at, LastReadAt: agentReadStamp(at.Add(-time.Hour)),
		Feedback: []domain.AgentFeedback{{Rating: "positive", Comment: "keep", UpdatedAt: at}},
	}
	sessions := []domain.AgentSession{session}
	selected := session.ID
	switch shape {
	case "slug-shadow":
		shadow := session
		shadow.ID, shadow.Title = "sw198-slug-shadow", "first owned slug"
		sessions = []domain.AgentSession{shadow, session}
		selected = session.SlugID
	case "old-slug":
		selected = session.SlugID
	case "first-missing-message":
		empty := session
		empty.Messages = nil
		sessions = []domain.AgentSession{empty, session}
	case "first-finished-message":
		first := session
		first.Messages = slices.Clone(session.Messages)
		first.Messages[0].Status = ""
		sessions = []domain.AgentSession{first, session}
	case "duplicate-message":
		sessions[0].Messages = append(slices.Clone(session.Messages), message)
	case "deleted-first":
		deleted := session
		deleted.DeletedAt = &at
		sessions = []domain.AgentSession{deleted, session}
	case "foreign-owner-first":
		other := session
		other.UserID += "-foreign"
		sessions = []domain.AgentSession{other, session}
	case "empty-id":
		sessions[0].ID, selected = "", ""
	case "nul-id":
		sessions[0].ID, selected = session.ID+"\x00", session.ID+"\x00"
	case "empty-messages":
		sessions[0].Messages = []domain.AgentMessage{}
	case "nil-messages":
		sessions[0].Messages = nil
	case "already-read":
		sessions[0].LastReadAt = agentReadStamp(at)
	case "future-updated":
		future := time.Date(2036, 1, 1, 0, 0, 0, 123, time.UTC)
		sessions[0].UpdatedAt = future
	case "large-user-message", "large-user-message-duplicate-id":
		// User text stays inline under the real offload policy. This is a
		// supported transcript, not a custom type or an offload bypass.
		sessions[0].Messages = append([]domain.AgentMessage{{
			ID: "sw198-user", Role: "user", Content: strings.Repeat("user input ", 230000), CreatedAt: at,
		}}, sessions[0].Messages...)
		if shape == "large-user-message-duplicate-id" {
			sessions = append(sessions, sessions[0])
		}
	case "local-active":
		// The operation installs the same message in the local-reply map.
	}
	workspace := f.data.Workspace.URLKey
	// The previous case may have used a root-inline collection with a
	// malformed or repeated ID. Replace both representations in the seed.
	rows := f.rows(t, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace)
	var root map[string]json.RawMessage
	if len(rows) != 1 || json.Unmarshal([]byte(rows[0][0].(string)), &root) != nil {
		t.Fatal("missing workspace root for session seed")
	}
	root["agentSessions"] = json.RawMessage(`[]`)
	raw, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='agentSessions'`, workspace)
	f.exec(t, `UPDATE workspace_states SET data=? WHERE workspace_key=?`, raw, workspace)
	agentSessionLifecycleReloadSource(t, f, f.repository)
	err = f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw198_seed", "", nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = sessions
		data.AgentActivities = []domain.AgentActivity{{ID: "sw198-old-activity", SessionID: session.ID, Type: "response", Body: "keep old", CreatedAt: at, UpdatedAt: at}}
		// The read marker's unscoped display refresh must remain observable;
		// scoped worker writes must keep this stale member snapshot.
		for index := range data.Members {
			if data.Members[index].User.ID == owner.ID {
				data.Members[index].User.Name = "stale member snapshot"
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return message, selected
}

func agentSessionLifecycleCase(t *testing.T, f scaleIssueUpdateFixture, owner domain.User, key *domain.APIKey, operation, shape string) {
	t.Helper()
	t.Run("warm-source", func(t *testing.T) {
		caseSource(t, f, owner, key, operation, shape, false)
	})
	t.Run("reloaded-source", func(t *testing.T) {
		caseSource(t, f, owner, key, operation, shape, true)
	})
}

func caseSource(t *testing.T, f scaleIssueUpdateFixture, owner domain.User, key *domain.APIKey, operation, shape string, reload bool) {
	t.Helper()
	var saved domain.AgentMessage
	var sessionID string
	f.scaleTriageWriterFixture.prepare = func(t *testing.T) {
		saved, sessionID = agentSessionLifecycleSeed(t, f, owner, operation, shape)
	}
	defer func() { f.scaleTriageWriterFixture.prepare = nil }()
	var event, aggregate string
	wantCommits := 1
	var before agentSessionLifecycleState
	var beforeInline, beforeRows [][]any
	workspace := f.data.Workspace.URLKey
	checkVersion := reload && shape == "native" && owner.ID == f.data.Viewer.ID && key == nil
	var versionKey store.RecordKey
	var committedVersion string
	liveVersion := func(repo *store.SQLiteStore) string {
		version, deleted, err := repo.RecordVersion(t.Context(), workspace, versionKey)
		if err != nil || version == "" || deleted {
			t.Fatalf("session %q has no live record version: %v", versionKey.ID, err)
		}
		return version
	}
	const inlineSQL = `SELECT data FROM workspace_states WHERE workspace_key=?`
	const sessionsSQL = `SELECT record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field='agentSessions' ORDER BY record_key`
	call := func(service *server) *httptest.ResponseRecorder {
		if reload {
			agentSessionLifecycleReloadSource(t, f, service.store)
		}
		before = stateFor(t, f, service.store)
		if shape == "nul-id" {
			beforeInline = f.rows(t, inlineSQL, workspace)
			beforeRows = f.rows(t, sessionsSQL, workspace)
		}
		var priorSessions []domain.AgentSession
		if err := json.Unmarshal(before.Native["agentSessions"], &priorSessions); err != nil {
			t.Fatal(err)
		}
		var priorVersion string
		if checkVersion {
			versionKey = store.RecordKey{Kind: "agentSessions", ID: sessionID}
			priorVersion = liveVersion(service.store)
		}
		ctx := f.literalRequest(owner, key, nil).Context()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		if shape == "cancel-before" {
			cancel()
		}
		cancelled := false
		if shape == "cancel-persist" {
			ctx = store.WithSQLStatementObserver(ctx, func(query string) {
				if strings.Contains(strings.ToLower(query), "insert into domain_events") {
					cancelled = true
					cancel()
				}
			})
		}
		var saveErr error
		swept := 0
		workspace := f.data.Workspace.URLKey
		if shape == "foreign-workspace" {
			workspace += "-missing"
		}
		if shape == "missing-session" {
			sessionID += "-missing"
		}
		aggregate = sessionID
		if operation == "sweep" && len(priorSessions) == 1 {
			aggregate = priorSessions[0].ID
		}
		switch operation {
		case "marker":
			event = "agent.session_read"
			if slices.Contains([]string{"already-read", "old-slug", "missing-session", "foreign-workspace", "cancel-before", "cancel-persist", "nul-id"}, shape) {
				wantCommits = 0
			}
			service.chatDMMarkSessionRead(ctx, workspace, owner.ID, sessionID, "")
		case "worker", "terminal":
			event = "agent.message_updated"
			if operation == "terminal" {
				event = "agent.message_completed"
			}
			reply := &workerChatReply{
				s: service, owner: owner,
				run:  store.AgentRun{WorkspaceKey: workspace, SessionID: sessionID, ID: "sw198-run"},
				info: workerChatRunInfo{MessageID: saved.ID},
			}
			draft, err := cloneAgentMessage(saved)
			if err != nil {
				t.Fatal(err)
			}
			draft.Content, draft.Parts[0].Text = "saved replacement", "new text"
			if shape == "stale-cursor" {
				saved.WorkerCursor = &domain.AgentWorkerCursor{Run: "stale", Attempt: 2, Seq: 1}
			}
			if shape == "stale-time" {
				stale := saved.UpdatedAt.Add(-time.Nanosecond)
				saved.UpdatedAt = &stale
			}
			next := &workerChatDraft{c: reply, message: draft}
			if operation == "terminal" {
				next.finished = true
				next.message.UpdatedAt, next.message.Status = nil, ""
				next.message.Outcome = &domain.AgentReplyOutcome{Status: agentOutcomeCompleted}
				activity := agentReplyActivity(sessionID, next.message, nil)
				// Keep an existing generated activity stable across source modes.
				activity.ID = "sw198-terminal-activity"
				next.activity = &activity
			}
			saveErr = reply.save(ctx, saved, next)
			if slices.Contains([]string{"first-missing-message", "first-finished-message", "nil-messages", "empty-messages", "missing-session", "nul-id"}, shape) {
				if !errors.Is(saveErr, errAgentLiveSkip) {
					t.Fatalf("expected the first owned message to be skipped: %v", saveErr)
				}
				wantCommits = 0
			} else if slices.Contains([]string{"stale-time", "stale-cursor"}, shape) {
				if !errors.Is(saveErr, errWorkerChatStale) {
					t.Fatalf("expected a stale-reply conflict: %v", saveErr)
				}
				wantCommits = 0
			} else if shape == "foreign-workspace" {
				wantCommits = 0
				if saveErr == nil {
					t.Fatal("unexpected successful save")
				}
			} else if saveErr != nil {
				t.Fatal(saveErr)
			}
		case "sweep":
			event = "agent.message_completed"
			if slices.Contains([]string{"nil-messages", "empty-messages", "foreign-workspace", "local-active", "cancel-before", "cancel-persist"}, shape) {
				wantCommits = 0
			} else if shape == "large-user-message-duplicate-id" || shape == "deleted-first" || shape == "foreign-owner-first" {
				wantCommits = 2
			}
			if shape == "local-active" {
				service.agentLiveReplies.Store(saved.ID, &agentLiveReply{})
				defer service.agentLiveReplies.Delete(saved.ID)
			}
			if shape == "cancel-before" {
				// The production global wrapper checks cancellation before
				// entering each workspace, including the extracted old loop.
				swept = service.sweepAgentLiveReplies(ctx, time.Now().Add(time.Hour))
			} else {
				swept = service.sweepAgentLiveWorkspace(ctx, workspace, time.Now().Add(time.Hour))
			}
		}
		if operation == "sweep" && shape != "cancel-persist" && swept != wantCommits {
			t.Fatalf("swept %d replies, want %d", swept, wantCommits)
		}
		if shape == "cancel-persist" && !cancelled {
			t.Fatal("cancellation did not reach the event insert")
		}
		if strings.HasPrefix(shape, "large-user-message") && service.store.BoundedMetadataEnabled() &&
			(errors.Is(saveErr, store.ErrMetadataWorkBudget) || errors.Is(saveErr, store.ErrBoundedMetadataCoverage)) {
			t.Fatal("legal large session refused", saveErr)
		}
		if checkVersion {
			committedVersion = liveVersion(service.store)
			if committedVersion == priorVersion {
				t.Fatal("committed lifecycle action did not advance the record version")
			}
		}
		result := stateFor(t, f, service.store)
		if shape == "future-updated" {
			var sessions []domain.AgentSession
			if err := json.Unmarshal(result.Native["agentSessions"], &sessions); err != nil {
				t.Fatal(err)
			}
			if len(sessions) != 1 || sessions[0].LastReadAt == nil || !sessions[0].LastReadAt.Equal(sessions[0].UpdatedAt) {
				t.Fatal("future read marker did not use the exact session UpdatedAt")
			}
		}
		w := httptest.NewRecorder()
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Fatal(err)
		}
		return w
	}
	got, _ := f.run(t, "installed", call)
	if len(got.State.Events) != wantCommits {
		t.Fatalf("committed %d events, want %d", len(got.State.Events), wantCommits)
	}
	var result agentSessionLifecycleState
	if err := json.Unmarshal(got.Body, &result); err != nil {
		t.Fatal(err)
	}
	if wantCommits == 0 {
		sameSessions := string(before.Native["agentSessions"]) == string(result.Native["agentSessions"])
		if shape == "nul-id" {
			// Inline rows can be normalized when the installed image is refreshed.
			sameSessions = reflect.DeepEqual(beforeInline, f.rows(t, inlineSQL, workspace)) && reflect.DeepEqual(beforeRows, f.rows(t, sessionsSQL, workspace))
		}
		if !sameSessions || string(before.Native["agentActivities"]) != string(result.Native["agentActivities"]) || len(got.Webhooks)+len(got.Realtime) != 0 {
			t.Fatal("refused lifecycle action changed stored rows or published effects")
		}
		return
	}
	for _, row := range got.State.Events {
		if row[0] != event {
			t.Fatalf("event type %v, want %s", row[0], event)
		}
	}
	for _, raw := range append(got.Webhooks, got.Realtime...) {
		var published domain.RealtimeEvent
		if err := json.Unmarshal(raw, &published); err != nil || published.Type != event || published.AggregateID != aggregate {
			t.Fatalf("wrong lifecycle publication: type=%s aggregate=%s, %v", published.Type, published.AggregateID, err)
		}
		if shape == "native" && published.ActorID != owner.ID {
			t.Fatalf("lifecycle event actor=%q, want %q", published.ActorID, owner.ID)
		}
	}
	if len(got.Webhooks) != wantCommits || len(got.Realtime) != wantCommits {
		t.Fatalf("lifecycle published %d webhooks and %d realtime events for %d commits", len(got.Webhooks), len(got.Realtime), wantCommits)
	}
	if checkVersion {
		reopened, err := store.OpenDatabase(f.reader.config)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		if got := liveVersion(reopened); got != committedVersion {
			t.Fatalf("reopened session version=%q, want %q", got, committedVersion)
		}
	}
	var sessions []domain.AgentSession
	var activities []domain.AgentActivity
	if json.Unmarshal(result.Native["agentSessions"], &sessions) != nil || json.Unmarshal(result.Native["agentActivities"], &activities) != nil {
		t.Fatal("invalid persisted lifecycle rows")
	}
	if operation == "marker" {
		if !slices.ContainsFunc(sessions, func(s domain.AgentSession) bool {
			return s.UserID == owner.ID && s.ID == strings.TrimSuffix(sessionID, "\x00") && s.DeletedAt == nil && agentSessionRead(s)
		}) {
			t.Fatal("owned session lost its read stamp")
		}
		return
	}
	if operation == "terminal" && !slices.ContainsFunc(activities, func(a domain.AgentActivity) bool {
		return a.ID == "sw198-terminal-activity" && a.SessionID == sessionID
	}) {
		t.Fatal("terminal reply lost its linked response activity")
	}
	if operation == "sweep" && shape == "nul-id" {
		if !slices.ContainsFunc(activities, func(a domain.AgentActivity) bool {
			return a.SessionID == aggregate && a.Status == agentOutcomeInterrupted && a.Metadata["messageId"] == saved.ID
		}) {
			t.Fatal("stored inline session lost its interruption activity")
		}
		return
	}
	if shape == "duplicate-message" && operation != "sweep" {
		var prior []domain.AgentSession
		if err := json.Unmarshal(before.Native["agentSessions"], &prior); err != nil {
			t.Fatal(err)
		}
		if len(prior) != 1 || len(prior[0].Messages) != 2 || len(sessions) != 1 || sessions[0].ID != sessionID || len(sessions[0].Messages) != 2 {
			t.Fatal("lifecycle save changed duplicate message cardinality")
		}
		first, second := sessions[0].Messages[0], sessions[0].Messages[1]
		if first.ID != saved.ID || len(first.Parts) == 0 || first.Parts[0].Text != "new text" || !reflect.DeepEqual(second, prior[0].Messages[1]) {
			t.Fatal("lifecycle save did not update only the first duplicate")
		}
		if operation == "worker" && first.Status != agentMessageStreaming ||
			operation == "terminal" && (first.Status != "" || first.Outcome == nil || first.Outcome.Status != agentOutcomeCompleted) {
			t.Fatal("first duplicate has the wrong reply status")
		}
		return
	}
	if !slices.ContainsFunc(sessions, func(s domain.AgentSession) bool {
		return (strings.TrimSuffix(s.ID, "\x00") == strings.TrimSuffix(sessionID, "\x00") || s.SlugID == sessionID) && slices.ContainsFunc(s.Messages, func(m domain.AgentMessage) bool {
			if m.ID != saved.ID {
				return false
			}
			if operation == "sweep" {
				return m.Outcome != nil && m.Outcome.Status == agentOutcomeInterrupted
			}
			return len(m.Parts) > 0 && m.Parts[0].Text == "new text" && (m.Status == agentMessageStreaming) == (operation == "worker")
		})
	}) {
		t.Fatal("stored session is missing the expected reply change")
	}
}

// Keep each operation independently selectable by the CI shards.
func agentSessionLifecycleGolden(t *testing.T, operation string) {
	f := scaleIssueUpdateSetup(t)
	// The matrix starts with the native owner session, including both source modes.
	for _, shape := range []string{
		"first-missing-message", "first-finished-message", "duplicate-message", "deleted-first",
		"foreign-owner-first", "empty-id", "nul-id", "empty-messages", "nil-messages",
		"foreign-workspace", "cancel-before", "cancel-persist",
	} {
		if shape == "cancel-persist" && operation == "worker" {
			// worker.save deliberately detaches its input context.
			continue
		}
		t.Run(operation+"/"+shape, func(t *testing.T) {
			agentSessionLifecycleCase(t, f, f.data.Viewer, nil, operation, shape)
		})
	}
	for _, test := range []struct{ operation, shape string }{
		{"marker", "already-read"}, {"marker", "future-updated"}, {"worker", "slug-shadow"},
		{"worker", "stale-time"}, {"worker", "stale-cursor"}, {"sweep", "local-active"},
		{"marker", "missing-session"}, {"worker", "missing-session"},
		{"marker", "old-slug"}, {"worker", "old-slug"},
	} {
		if test.operation != operation {
			continue
		}
		t.Run(test.operation+"/"+test.shape, func(t *testing.T) {
			agentSessionLifecycleCase(t, f, f.data.Viewer, nil, test.operation, test.shape)
		})
	}
}

func TestAgentSessionLifecycleGoldenMarker(t *testing.T) {
	agentSessionLifecycleGolden(t, "marker")
}

func TestAgentSessionLifecycleGoldenWorker(t *testing.T) {
	agentSessionLifecycleGolden(t, "worker")
}

func TestAgentSessionLifecycleGoldenTerminal(t *testing.T) {
	agentSessionLifecycleGolden(t, "terminal")
}

func TestAgentSessionLifecycleGoldenSweep(t *testing.T) {
	agentSessionLifecycleGolden(t, "sweep")
}

func agentSessionLifecycleMatrix(t *testing.T, operation string) {
	f := scaleIssueUpdateSetup(t)
	f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
		t.Run(operation, func(t *testing.T) {
			agentSessionLifecycleCase(t, f, user, key, operation, "native")
		})
	})
}

func TestAgentSessionLifecycleMatrixMarker(t *testing.T) {
	agentSessionLifecycleMatrix(t, "marker")
}

func TestAgentSessionLifecycleMatrixWorker(t *testing.T) {
	agentSessionLifecycleMatrix(t, "worker")
}

func TestAgentSessionLifecycleMatrixTerminal(t *testing.T) {
	agentSessionLifecycleMatrix(t, "terminal")
}

func TestAgentSessionLifecycleMatrixSweep(t *testing.T) {
	agentSessionLifecycleMatrix(t, "sweep")
}

// This is an activation gate, not an expected-budget-refusal test. Keep its
// consumers pending until the complete native/row ownership plan passes.
func TestLargeSessionLifecycleGolden(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	for _, operation := range []string{"marker", "worker", "terminal", "sweep"} {
		for _, shape := range []string{"large-user-message", "large-user-message-duplicate-id"} {
			t.Run(operation+"/"+shape, func(t *testing.T) {
				agentSessionLifecycleCase(t, f, f.data.Viewer, nil, operation, shape)
			})
		}
	}
}

func TestSessionLifecycleConcurrentCAS(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	t.Run("warm-source", func(t *testing.T) {
		concurrentCAS(t, f, false, false)
	})
	t.Run("reloaded-source", func(t *testing.T) {
		concurrentCAS(t, f, true, false)
	})
	t.Run("stale-reloaded-source", func(t *testing.T) {
		concurrentCAS(t, f, true, true)
	})
}

func concurrentCAS(t *testing.T, f scaleIssueUpdateFixture, reload, advanceRevision bool) {
	t.Helper()
	owner := f.data.Viewer
	workspace := f.data.Workspace.URLKey
	var saved domain.AgentMessage
	var sessionID string
	f.scaleTriageWriterFixture.prepare = func(t *testing.T) {
		saved, sessionID = agentSessionLifecycleSeed(t, f, owner, "worker", "native")
		if reload {
			agentSessionLifecycleReloadSource(t, f, f.repository)
			return
		}
		// This fixture keeps native offload markers that the SQL image
		// removes. Capture it as a warm preimage with an unknown revision.
		if err := f.repository.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { f.scaleTriageWriterFixture.prepare = nil }()
	var expected string
	for index, source := range []string{"legacy", "warm"} {
		got, started := f.run(t, source, func(service *server) *httptest.ResponseRecorder {
			if reload && service.store.BoundedMetadataEnabled() {
				agentSessionLifecycleReloadSource(t, f, service.store)
			}
			if advanceRevision {
				f.exec(t, `UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind='metadata'`, workspace)
			}
			reply := &workerChatReply{
				s: service, owner: owner,
				run:  store.AgentRun{WorkspaceKey: workspace, SessionID: sessionID, ID: "sw198-run"},
				info: workerChatRunInfo{MessageID: saved.ID},
			}
			results := make(chan error, 2)
			start := make(chan struct{})
			for range 2 {
				draft, err := cloneAgentMessage(saved)
				if err != nil {
					t.Fatal(err)
				}
				draft.Content, draft.Parts[0].Text = "one winning update", "one winning update"
				go func(message domain.AgentMessage) {
					<-start
					results <- reply.save(t.Context(), saved, &workerChatDraft{c: reply, message: message})
				}(draft)
			}
			close(start)
			accepted, stale := 0, 0
			for range 2 {
				switch err := <-results; {
				case err == nil:
					accepted++
				case errors.Is(err, errWorkerChatStale):
					stale++
				default:
					t.Fatalf("concurrent session save changed error: %T", err)
				}
			}
			if accepted != 1 || stale != 1 {
				t.Fatal("session CAS accepted multiple saves", accepted, stale)
			}
			if advanceRevision && !service.store.BoundedMetadataEnabled() {
				// A bounded commit over a stale revision installs the SQL
				// image. Load that image in the literal arm as its oracle.
				agentSessionLifecycleReloadSource(t, f, service.store)
			}
			state := stateFor(t, f, service.store)
			// The saves write the part text and the call result inline over
			// bodies that were not loaded. Whether a losing save's conflict
			// refresh replaces the winner's installed record with its SQL
			// decoding depends on the interleaving; both images must drop
			// those references, or a reader would load the old bodies.
			var sessions []domain.AgentSession
			if err := json.Unmarshal(state.Native["agentSessions"], &sessions); err != nil {
				t.Fatal(err)
			}
			for _, session := range sessions {
				for _, message := range session.Messages {
					for _, part := range message.Parts {
						if _, stale := part.Offloaded["text"]; stale && part.Text != "" {
							t.Fatalf("%s: installed part %s keeps the reference of its replaced text", source, part.ID)
						}
						if part.ToolCall != nil && len(part.ToolCall.Result) > 0 {
							if _, stale := part.ToolCall.Offloaded["result"]; stale {
								t.Fatalf("%s: installed call %s keeps the reference of its replaced result", source, part.ToolCall.ID)
							}
						}
					}
				}
			}
			w := httptest.NewRecorder()
			if err := json.NewEncoder(w).Encode(state); err != nil {
				t.Fatal(err)
			}
			return w
		})
		if len(got.State.Events) != 1 {
			t.Fatal("concurrent CAS published multiple mutations", len(got.State.Events))
		}
		normalized := scaleIssueUpdateNormalize(t, got, started)
		if index == 0 {
			expected = normalized
		} else if normalized != expected {
			t.Fatalf("concurrent session CAS differs between legacy and bounded writers: %s", policyFirstDifference(expected, normalized))
		}
	}
}

func TestSessionLifecycleRevokedMembership(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	member := f.principals[2].user
	f.exec(t, `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, member.ID)
	defer f.exec(t, `UPDATE workspace_memberships SET status='active' WHERE workspace_id=? AND user_id=?`, f.data.Workspace.ID, member.ID)
	for _, operation := range []string{"marker", "worker", "terminal", "sweep"} {
		t.Run(operation, func(t *testing.T) {
			// These trusted maintenance callbacks never refused suspended
			// membership. Keep queued work's exact existing persistence;
			// route/run authorization remains in its reviewed outer boundary.
			agentSessionLifecycleCase(t, f, member, nil, operation, "native")
		})
	}
}
