package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestChatSyncCommentsDifferential(t *testing.T) {
	f := newChatWorkflowFixture(t)
	repo, workspace := f.s.store, f.record.WorkspaceKey
	data, found := repo.BootstrapFor(workspace)
	if !found || len(data.Issues) == 0 {
		t.Fatal("comment sync fixture has no issue")
	}
	issue := data.Issues[0]
	issue.State = domain.WorkflowState{ID: "sw65-state", Name: "Inherited state"}
	probe, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	type platformCall struct {
		Method, Path string
		Body         map[string]any
	}
	type outcome struct {
		Calls   []platformCall
		Thread  domain.ChatThread
		Items   []domain.ChatThreadItem
		Actions []domain.ChatAction
		Error   string
	}
	var selected *store.SQLiteStore
	var calls []platformCall
	var variant string
	transport := http.DefaultTransport
	http.DefaultTransport = chatWorkflowTransport(func(request *http.Request) (*http.Response, error) {
		if strings.Contains(request.URL.Path, "/im/v1/messages") && (request.Method == http.MethodPost || request.Method == http.MethodPatch) {
			if selected.BoundedMetadataEnabled() && selected.MetadataWorkUsedForTesting() == 0 {
				t.Fatal("comment sync released display/workflow before actual platform send")
			}
			raw, err := io.ReadAll(request.Body)
			if err != nil {
				t.Fatal(err)
			}
			request.Body = io.NopCloser(bytes.NewReader(raw))
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			calls = append(calls, platformCall{request.Method, request.URL.Path, body})
			if request.Method == http.MethodPatch {
				switch variant {
				case "patch-refused":
					return chatTestResponse(http.StatusBadRequest, `{"code":230001}`), nil
				case "patch-limited":
					return chatTestResponse(http.StatusTooManyRequests, `{"code":99991400}`), nil
				case "patch-connection":
					return nil, errors.New("connection closed")
				}
			}
			if variant == "post-failure" || variant == "patch-failure" && request.Method == http.MethodPatch {
				return chatTestResponse(http.StatusServiceUnavailable, `{"code":999,"msg":"Exact comment sync failure"}`), nil
			}
			if variant == "recalled-root" && strings.HasSuffix(request.URL.Path, "/sw65-root/reply") {
				return chatTestResponse(http.StatusBadRequest, `{"code":230110,"msg":"Root was recalled"}`), nil
			}
		}
		return transport.RoundTrip(request)
	})
	t.Cleanup(func() { http.DefaultTransport = transport })
	at := time.Date(2026, 11, 13, 1, 2, 3, 0, time.UTC)
	f.binding.CreatedAt = at.Add(-time.Hour)
	if err := repo.PutChatBinding(t.Context(), workspace, f.binding); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name                  string
		posts, patches, items int
		wantError, fallback   bool
	}{
		{name: "new-and-reply", posts: 2, items: 2},
		{name: "mixed-edit-delete", posts: 3, patches: 2, items: 7},
		{name: "patch-refused", posts: 1, patches: 1, items: 1},
		{name: "patch-failure", patches: 1, items: 1, wantError: true},
		{name: "patch-limited", patches: 1, items: 1, wantError: true},
		{name: "patch-connection", patches: 1, items: 1, wantError: true},
		{name: "post-failure", posts: 1, wantError: true},
		{name: "missing-thread", posts: 2, items: 1, fallback: true},
		{name: "recalled-root", posts: 3, items: 1, fallback: true},
		{name: "skip-without-thread"},
		{name: "sync-limit", posts: chatThreadSyncLimit, items: chatThreadSyncLimit},
		{name: "chinese", posts: 1, items: 1},
		{name: "noecho-empty-old", items: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			binding := f.binding
			binding.Language = "en"
			if test.name == "chinese" {
				binding.Language = "zh-CN"
			}
			comment := func(id, body string, offset int) domain.Comment {
				return domain.Comment{ID: id, Version: 2, Body: body, CreatedAt: at.Add(time.Duration(offset) * time.Minute), User: domain.User{ID: f.identity.UserID, Name: "Stale author"}}
			}
			comments := []domain.Comment{comment("sw65-new", "Exact new <comment>\x00\u51c6", 1)}
			seedItems := []domain.ChatThreadItem{}
			seedItem := func(id, message, origin string, version int64) {
				seedItems = append(seedItems, domain.ChatThreadItem{ItemType: chatThreadItemComment, ItemID: id, MessageID: message, Origin: origin, Version: version, CreatedAt: at})
			}
			switch test.name {
			case "new-and-reply":
				reply := comment("sw65-reply", strings.Repeat("Long reply ", 250), 2)
				parent := "sw65-new"
				reply.ParentID, reply.BotActor = &parent, &domain.ActorBot{Name: "Named bot"}
				comments = append(comments, reply)
			case "mixed-edit-delete":
				comments = append(comments, comment("sw65-flow-edit", "Edited Flow body", 2), comment("sw65-chat-edit", "Edited member body", 3),
					comment("sw65-known", "Do not echo", 4), comment("sw65-empty", " \n\t ", 5), comment("sw65-old", "Too old", -10))
				seedItem("sw65-flow-edit", "sw65-edit", domain.ChatThreadOriginFlow, 1)
				seedItem("sw65-chat-edit", "sw65-member", domain.ChatThreadOriginChat, 1)
				seedItem("sw65-known", "sw65-known-message", domain.ChatThreadOriginChat, 2)
				seedItem("sw65-deleted-flow", "sw65-deleted-message", domain.ChatThreadOriginFlow, 1)
				seedItem("sw65-deleted-chat", "sw65-deleted-member", domain.ChatThreadOriginChat, 1)
				seedItems = append(seedItems, domain.ChatThreadItem{ItemType: chatThreadItemLinkCard, ItemID: "sw65-link", MessageID: "sw65-link-message", Origin: domain.ChatThreadOriginFlow, CreatedAt: at})
			case "patch-failure", "patch-limited", "patch-connection", "patch-refused":
				comments = []domain.Comment{comment("sw65-flow-edit", "Edited Flow body", 2)}
				seedItem("sw65-flow-edit", "sw65-edit", domain.ChatThreadOriginFlow, 1)
			case "sync-limit":
				comments = nil
				for index := range 25 {
					comments = append(comments, comment(fmt.Sprintf("sw65-limit-%02d", index), fmt.Sprintf("Limit comment %02d", index), index+1))
				}
			case "noecho-empty-old":
				comments = []domain.Comment{comment("sw65-known", "Do not echo", 1), comment("sw65-empty", " \n ", 2), comment("sw65-old", "Too old", -10)}
				seedItem("sw65-known", "sw65-known-message", domain.ChatThreadOriginChat, 2)
			}
			var outputs []outcome
			for _, source := range []*store.SQLiteStore{repo, probe} {
				if existing, err := repo.ChatThread(t.Context(), workspace, f.record.ConnectionID, binding.ChatID, domain.ChatThreadResourceIssue, issue.ID); err == nil {
					if err := repo.DeleteChatThread(t.Context(), workspace, f.record.ConnectionID, existing.ID); err != nil {
						t.Fatal(err)
					}
				} else if !errors.Is(err, sql.ErrNoRows) {
					t.Fatal(err)
				}
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw65_seed", "", nil, func(next *domain.Bootstrap) error {
					next.Comments[issue.ID] = comments
					first := data.Viewer
					first.DisplayName = "Directory first <name>\x00\u51c6"
					later := first
					later.DisplayName = "Wrong later directory name"
					next.Users = []domain.User{first, later}
					next.Teams = append(slices.Clone(data.Teams), domain.Team{ID: "sw65-parent", Key: "PAR", Name: "Parent"})
					next.TeamSettings[issue.Team.ID] = domain.TeamSettings{TeamID: issue.Team.ID, ParentTeamID: "sw65-parent", InheritWorkflowStatuses: true}
					next.TeamSettings["sw65-parent"] = domain.TeamSettings{TeamID: "sw65-parent", DefaultStateID: "sw65-state"}
					next.States = []domain.WorkflowState{{ID: "sw65-state", TeamID: "sw65-parent", Name: "Inherited exact workflow", Default: true}}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if test.name != "missing-thread" && test.name != "skip-without-thread" {
					thread, err := repo.PutChatThread(t.Context(), workspace, domain.ChatThread{
						ConnectionID: f.record.ConnectionID, ChatID: binding.ChatID, ResourceType: domain.ChatThreadResourceIssue, ResourceID: issue.ID,
						RootMessageID: "sw65-root", BindingID: binding.ID, CreatedAt: at, SyncFrom: at.Add(-time.Minute)})
					if err != nil {
						t.Fatal(err)
					}
					for _, item := range seedItems {
						item.ThreadID = thread.ID
						if inserted, err := repo.InsertChatThreadItem(t.Context(), workspace, f.record.ConnectionID, item); err != nil || !inserted {
							t.Fatal(inserted, err)
						}
					}
				}
				if err := probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
					t.Fatal(err)
				}
				selected, variant, calls = source, test.name, nil
				before, started := source.WorkspaceMetadataDecodes(), time.Now().UTC()
				ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
					if source == probe && (strings.HasPrefix(query, "INSERT INTO chat_thread_items") || strings.HasPrefix(query, "UPDATE chat_thread_items")) && source.MetadataWorkUsedForTesting() == 0 {
						t.Fatal("comment sync released display before durable item persistence")
					}
				})
				payload := chatNotificationJob{Event: "comment.created", EventAt: at}
				if test.name == "skip-without-thread" {
					payload.Event = "comment.updated"
				}
				err := (&server{store: source, allowedOrigin: "https://flow.example.test"}).chatSyncIssueComments(ctx, f.record, binding, issue, domain.ChatJob{DedupKey: "sw65-" + test.name}, payload)
				got := outcome{Calls: slices.Clone(calls)}
				if err != nil {
					got.Error = err.Error()
				}
				if (err != nil) != test.wantError {
					t.Fatal("unexpected comment sync error", err)
				}
				if test.wantError && !chatTransient(err) {
					t.Fatal("expected retryable platform error", err)
				}
				posts, patches := 0, 0
				actionIDs := map[string]bool{}
				var collectActions func(any)
				collectActions = func(value any) {
					switch value := value.(type) {
					case map[string]any:
						if id, ok := value["actionId"].(string); ok {
							actionIDs[id] = true
						}
						for _, child := range value {
							collectActions(child)
						}
					case []any:
						for _, child := range value {
							collectActions(child)
						}
					}
				}
				for _, call := range got.Calls {
					if call.Method == http.MethodPost {
						posts++
					} else {
						patches++
					}
					var card any
					_ = json.Unmarshal([]byte(call.Body["content"].(string)), &card)
					collectActions(card)
				}
				if posts != test.posts || patches != test.patches {
					t.Fatal("comment sync platform operations changed", posts, patches)
				}
				raw, _ := json.Marshal(got.Calls)
				if strings.Contains(string(raw), "Wrong later directory name") || strings.Contains(string(raw), "Do not echo") || strings.Contains(string(raw), "Too old") {
					t.Fatal("comment sync changed directory order or skip/noecho rules")
				}
				if test.fallback && (!strings.Contains(string(raw), "Inherited exact workflow") || len(actionIDs) != 4) {
					t.Fatal("issue-card fallback lost actual inherited selector/actions", len(actionIDs))
				}
				if test.name == "new-and-reply" && (!strings.Contains(string(raw), "Directory first") || !strings.Contains(string(raw), "Named bot")) {
					t.Fatal("comment/reply author display changed")
				}
				thread, threadErr := source.ChatThread(t.Context(), workspace, f.record.ConnectionID, binding.ChatID, domain.ChatThreadResourceIssue, issue.ID)
				if threadErr != nil && !errors.Is(threadErr, sql.ErrNoRows) {
					t.Fatal(threadErr)
				}
				if threadErr == nil {
					got.Items, err = source.ChatThreadItems(t.Context(), workspace, f.record.ConnectionID, thread.ID)
					if err != nil {
						t.Fatal(err)
					}
					if test.name == "recalled-root" {
						if thread.SyncFrom.Before(started) || thread.SyncFrom.After(time.Now().UTC()) {
							t.Fatal("recalled root restart cutoff changed")
						}
						thread.SyncFrom = time.Time{}
					}
					thread.CreatedAt, thread.UpdatedAt = time.Time{}, time.Time{}
					got.Thread = thread
				}
				if len(got.Items) != test.items {
					t.Fatal("durable mirrored item count changed", len(got.Items), test.items)
				}
				for index := range got.Items {
					got.Items[index].UpdatedAt = time.Time{}
				}
				ids := make([]string, 0, len(actionIDs))
				for id := range actionIDs {
					ids = append(ids, id)
				}
				slices.Sort(ids)
				for _, id := range ids {
					action, err := source.GetChatAction(t.Context(), workspace, f.record.ConnectionID, id)
					if err != nil || action.ExpiresAt.Before(started.Add(14*24*time.Hour)) {
						t.Fatal("fallback action was not durably live", err)
					}
					action.ExpiresAt = time.Time{}
					got.Actions = append(got.Actions, action)
				}
				if source.MetadataWorkUsedForTesting() != 0 || source == probe && source.WorkspaceMetadataDecodes() != before {
					t.Fatal("comment sync leaked work or decoded full metadata")
				}
				outputs = append(outputs, got)
			}
			if !reflect.DeepEqual(outputs[0], outputs[1]) {
				t.Fatal("actual comment sync legacy/bounded differential", policyFirstDifference(outputs[0], outputs[1]))
			}
		})
	}
}

func TestChatSyncCommentsContinuesAfterEditFailure(t *testing.T) {
	f, db, issue := chatFixture(t)
	ctx := t.Context()
	at := time.Now().UTC().Add(-time.Hour)
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "test.comments", "", nil, func(data *domain.Bootstrap) error {
		data.Comments[issue.ID] = []domain.Comment{
			{ID: "edited", Version: 2, Body: "Edited", CreatedAt: at, User: data.Viewer},
			{ID: "newer", Version: 1, Body: "Newer", CreatedAt: at.Add(time.Minute), User: data.Viewer},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	thread, err := db.repo.PutChatThread(ctx, db.key, domain.ChatThread{ConnectionID: f.record.ConnectionID, ChatID: f.binding.ChatID, ResourceType: domain.ChatThreadResourceIssue, ResourceID: issue.ID, RootMessageID: "root", BindingID: f.binding.ID, SyncFrom: at})
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"edited", "deleted", "removed"} {
		ok, err := db.repo.InsertChatThreadItem(ctx, db.key, f.record.ConnectionID, domain.ChatThreadItem{ThreadID: thread.ID, ItemType: chatThreadItemComment, ItemID: id, MessageID: id, Origin: domain.ChatThreadOriginFlow, Version: 1, CreatedAt: at.Add(time.Duration(i) * time.Minute)})
		if !ok || err != nil {
			t.Fatal(id, err)
		}
	}
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPatch {
			switch {
			case strings.HasSuffix(r.URL.Path, "/edited"):
				return chatTestResponse(500, `{"code":500}`), nil
			case strings.HasSuffix(r.URL.Path, "/deleted"):
				return chatTestResponse(503, `{"code":503}`), nil
			}
		}
		return transport.RoundTrip(r)
	})
	for attempt := 1; attempt <= 2; attempt++ {
		err := f.s.chatSyncIssueComments(ctx, f.record, f.binding, issue, domain.ChatJob{DedupKey: "comment-sync"}, chatNotificationJob{})
		var failure *chatPlatformError
		if !errors.As(err, &failure) || failure.Status != 500 || !failure.Retryable {
			t.Fatalf("first edit error: %v", err)
		}
		if len(f.sent) != 1 || !strings.Contains(fmt.Sprint(f.sent[0]["content"]), "Newer") || len(f.patched) != 1 {
			t.Fatalf("attempt %d: newer posts=%d successful edits=%d, want one each", attempt, len(f.sent), len(f.patched))
		}
		items, err := db.repo.ChatThreadItems(ctx, db.key, f.record.ConnectionID, thread.ID)
		if err != nil || len(items) != 4 {
			t.Fatal(len(items), err)
		}
		for _, item := range items {
			if item.Version != 1 || item.Deleted != (item.ItemID == "removed") {
				t.Fatalf("unexpected mirror %s version=%d deleted=%v", item.ItemID, item.Version, item.Deleted)
			}
		}
	}
}

func TestChatReplacementWaitingComments(t *testing.T) {
	for _, mode := range []string{"two-waiting", "retry", "edit", "deletion"} {
		t.Run(mode, func(t *testing.T) {
			f, db, issue := chatFixture(t)
			ctx := t.Context()
			at := time.Now().UTC().Add(-time.Hour)
			if err := db.repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "test.comments", "", nil, func(data *domain.Bootstrap) error {
				comments := []domain.Comment{{ID: "historical", Version: 1, Body: "Before sync", CreatedAt: at.Add(-time.Minute), User: data.Viewer}}
				add := func(id, body string, version int64) {
					comments = append(comments, domain.Comment{ID: id, Version: version, Body: body, CreatedAt: at.Add(time.Duration(len(comments)) * time.Minute), User: data.Viewer})
				}
				if mode == "edit" {
					add("known", "Current revision", 2)
				} else if mode != "deletion" {
					add("first", "First waiting", 1)
					add("known", "Already posted", 1)
					if mode == "two-waiting" {
						add("second", "Second waiting", 1)
					}
				}
				data.Comments[issue.ID] = comments
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			old, err := db.repo.PutChatThread(ctx, db.key, domain.ChatThread{ConnectionID: f.record.ConnectionID, ChatID: f.binding.ChatID, ResourceType: domain.ChatThreadResourceIssue, ResourceID: issue.ID, RootMessageID: "root", BindingID: f.binding.ID, SyncFrom: at})
			if err != nil {
				t.Fatal(err)
			}
			ok, err := db.repo.InsertChatThreadItem(ctx, db.key, f.record.ConnectionID, domain.ChatThreadItem{ThreadID: old.ID, ItemType: chatThreadItemComment, ItemID: "known", MessageID: "mirror", Origin: domain.ChatThreadOriginFlow, Version: 1, CreatedAt: at.Add(2 * time.Minute)})
			if err != nil || !ok {
				t.Fatal("existing reply", err)
			}
			platform := f.threadPlatform(t)
			platform.gone["root"], platform.gone["mirror"] = true, true
			syncComments := func() error {
				return f.s.chatSyncIssueComments(ctx, f.record, f.binding, issue, domain.ChatJob{DedupKey: "waiting"}, chatNotificationJob{Event: "comment.created", EventAt: at})
			}
			if mode == "retry" {
				transport := http.DefaultTransport
				http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
					if strings.HasSuffix(r.URL.Path, "/reply") && r.URL.Path != chatReplyPath(old.RootMessageID) {
						return chatTestResponse(500, `{"code":500}`), nil
					}
					return transport.RoundTrip(r)
				})
				err := syncComments()
				http.DefaultTransport = transport
				if !chatTransient(err) || len(platform.calls) != 1 || f.thread(t, issue.ID).ID == old.ID {
					t.Fatalf("expected a saved replacement before a temporary reply error: %v", err)
				}
			}
			err = syncComments()
			next := f.thread(t, issue.ID)
			items, readErr := db.repo.ChatThreadItems(ctx, db.key, f.record.ConnectionID, next.ID)
			if readErr != nil || next.ID == old.ID {
				t.Fatal("replacement missing", readErr)
			}
			if err != nil {
				t.Fatalf("after replacement, replies=%d saved items=%d error=%v", len(platform.calls)-1, len(items), err)
			}
			if err := syncComments(); err != nil {
				t.Fatal("repeat sync", err)
			}
			var replies []string
			for _, call := range platform.calls {
				if chatThreadReplyTo(call) == next.RootMessageID {
					replies = append(replies, fmt.Sprint(call.body["content"]))
				}
			}
			want := 1
			if mode == "two-waiting" {
				want = 2
			}
			if len(replies) != want || len(items) != want {
				t.Fatalf("cutoff advanced=%t replies=%d saved items=%d want=%d", next.SyncFrom.After(at.Add(3*time.Minute)), len(replies), len(items), want)
			}
			if mode == "retry" || mode == "two-waiting" {
				if !strings.Contains(replies[0], "First waiting") || want == 2 && !strings.Contains(replies[1], "Second waiting") {
					t.Fatal("waiting replies out of order")
				}
			} else if items[0].ItemID != "known" || mode == "deletion" && !items[0].Deleted || mode == "edit" && items[0].Version != 2 {
				t.Fatal("replacement reply state missing")
			}
		})
	}
}

func pendingThreadFixture(t *testing.T, count int) (*chatWorkflowFixture, *scaleDatabase, domain.Issue, *chatThreadPlatform) {
	t.Helper()
	f, db, issue := chatFixture(t)
	at := time.Now().UTC().Add(-time.Hour)
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.comments", "", nil, func(data *domain.Bootstrap) error {
		data.Comments[issue.ID] = nil
		for i := range count {
			id := fmt.Sprintf("waiting-%02d", i)
			data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{ID: id, Body: id, User: data.Viewer, Version: 1, CreatedAt: at.Add(time.Duration(i) * time.Second)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.repo.PutChatThread(t.Context(), db.key, domain.ChatThread{ConnectionID: f.record.ConnectionID, ChatID: f.binding.ChatID, ResourceType: domain.ChatThreadResourceIssue, ResourceID: issue.ID, RootMessageID: "root", BindingID: f.binding.ID, SyncFrom: at}); err != nil {
		t.Fatal(err)
	}
	platform := f.threadPlatform(t)
	platform.gone["root"] = true
	return f, db, issue, platform
}

func TestChatReplacementBound(t *testing.T) {
	f, _, issue, platform := pendingThreadFixture(t, chatThreadSyncLimit+1)
	f.binding.Language = "en"
	for range 2 {
		if err := f.s.chatSyncIssueComments(t.Context(), f.record, f.binding, issue, domain.ChatJob{DedupKey: "bound"}, chatNotificationJob{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(platform.calls) != chatThreadSyncLimit+1 || !strings.Contains(fmt.Sprint(platform.calls[0].body["content"]), "incomplete") {
		t.Fatalf("expected an incomplete thread and %d replies, calls=%d", chatThreadSyncLimit, len(platform.calls))
	}
}

func TestChatReplacementRestart(t *testing.T) {
	for _, mode := range []string{"restart", "two-workers"} {
		t.Run(mode, func(t *testing.T) {
			f, db, issue, platform := pendingThreadFixture(t, 1)
			peer := &server{store: openScaleServerTestStore(t, db.config)}
			if _, ok := peer.store.BootstrapFor(db.key); !ok {
				t.Fatal("workspace missing")
			}
			run := func(ctx context.Context, s *server, key string) error {
				return s.chatSyncIssueComments(ctx, f.record, f.binding, issue, domain.ChatJob{DedupKey: key}, chatNotificationJob{})
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			transport := http.DefaultTransport
			defer func() { http.DefaultTransport = transport }()
			overlap := false
			http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
				res, err := transport.RoundTrip(r)
				if !overlap && err == nil && res.StatusCode == 200 && strings.HasSuffix(r.URL.Path, "/reply") {
					overlap = true
					if mode == "restart" {
						cancel()
					} else if err := run(t.Context(), peer, "peer"); err != nil {
						t.Fatal(err)
					}
				}
				return res, err
			})
			if err := run(ctx, f.s, "original"); !overlap || (mode == "restart") != (err != nil) {
				t.Fatalf("overlap=%v err=%v", overlap, err)
			}
			if err := run(t.Context(), peer, "resumed"); err != nil {
				t.Fatal(err)
			}
			items, err := db.repo.ChatThreadItems(t.Context(), db.key, f.record.ConnectionID, f.thread(t, issue.ID).ID)
			if err != nil || len(items) != 1 || items[0].ItemID != "waiting-00" || len(platform.calls) != 3 || platform.calls[1].body["uuid"] != platform.calls[2].body["uuid"] || len(f.responseIDs) != 2 {
				t.Fatalf("calls=%d messages=%d saved=%d err=%v", len(platform.calls), len(f.responseIDs), len(items), err)
			}
		})
	}
}

func TestChatReplacementAccess(t *testing.T) {
	f, db, issue, platform := pendingThreadFixture(t, 2)
	run := func() error {
		return f.s.chatSyncIssueComments(t.Context(), f.record, f.binding, issue, domain.ChatJob{DedupKey: "access"}, chatNotificationJob{})
	}
	transport := http.DefaultTransport
	http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/reply") && r.URL.Path != chatReplyPath("root") {
			return chatTestResponse(500, `{"code":500}`), nil
		}
		return transport.RoundTrip(r)
	})
	err := run()
	http.DefaultTransport = transport
	if !chatTransient(err) {
		t.Fatal("expected a waiting reply", err)
	}
	// Rewriting the root with just the old fields must preserve waiting work.
	next := f.thread(t, issue.ID)
	if _, err := db.repo.PutChatThread(t.Context(), db.key, next); err != nil {
		t.Fatal(err)
	}
	blocked := f.binding
	blocked.Enabled = false
	if err := db.repo.PutChatBinding(t.Context(), db.key, blocked); err != nil {
		t.Fatal(err)
	}
	_ = run()
	if len(platform.calls) != 1 {
		t.Fatal("reply while binding disabled")
	}
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.comments", "", nil, func(data *domain.Bootstrap) error {
		data.Comments[issue.ID] = slices.DeleteFunc(data.Comments[issue.ID], func(c domain.Comment) bool { return c.ID == "waiting-00" })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.PutChatBinding(t.Context(), db.key, f.binding); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if len(platform.calls) != 2 || !strings.Contains(fmt.Sprint(platform.calls[1].body["content"]), "waiting-01") {
		t.Fatalf("expected only the remaining comment, calls=%d", len(platform.calls))
	}
}

func seedWaitingComment(t *testing.T, f *chatWorkflowFixture, issue domain.Issue, id string, at time.Time) {
	t.Helper()
	thread := f.thread(t, issue.ID)
	ok, err := f.s.store.InsertChatThreadItem(t.Context(), f.record.WorkspaceKey, f.record.ConnectionID, domain.ChatThreadItem{
		ThreadID: thread.ID, ItemType: "waiting_comment", ItemID: id, MessageID: chatKey(chatKey(f.binding.ID, issue.ID), "comment", id), Origin: domain.ChatThreadOriginFlow, CreatedAt: at,
	})
	if err != nil || !ok {
		t.Fatal("waiting comment", ok, err)
	}
}

func TestChatCommentChecksBeforeSend(t *testing.T) {
	for _, mode := range []string{"waiting edit", "waiting delete", "waiting binding", "new reply", "patch"} {
		t.Run(mode, func(t *testing.T) {
			f, db, issue, platform := pendingThreadFixture(t, 1)
			delete(platform.gone, "root")
			const id = "waiting-00"
			thread := f.thread(t, issue.ID)
			if strings.HasPrefix(mode, "waiting") {
				seedWaitingComment(t, f, issue, id, time.Now().UTC())
			} else if mode == "patch" {
				f.editComment(t, issue.ID, id, "First edit")
				if ok, err := db.repo.InsertChatThreadItem(t.Context(), db.key, f.record.ConnectionID, domain.ChatThreadItem{
					ThreadID: thread.ID, ItemType: chatThreadItemComment, ItemID: id, MessageID: "mirror", Version: 1, Origin: domain.ChatThreadOriginFlow,
				}); err != nil || !ok {
					t.Fatal(ok, err)
				}
			}
			run := func(ctx context.Context) error {
				return f.s.chatSyncIssueComments(ctx, f.record, f.binding, issue, domain.ChatJob{DedupKey: "comment"}, chatNotificationJob{})
			}
			reserved, changed := false, false
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if strings.Contains(query, "INSERT INTO chat_request_limits") {
					reserved = true
				}
				if !reserved || changed || !strings.Contains(query, "FROM chat_bindings") {
					return
				}
				changed = true
				switch mode {
				case "waiting delete":
					f.deleteComment(t, issue.ID, id)
				case "waiting binding":
					thread.BindingID += "_other"
					if _, err := db.repo.PutChatThread(t.Context(), db.key, thread); err != nil {
						t.Fatal(err)
					}
				default:
					f.editComment(t, issue.ID, id, "Latest edit")
				}
			})
			if err := run(ctx); !changed || len(platform.calls) != 0 || !chatTransient(err) {
				t.Fatalf("changed=%t calls=%d err=%v", changed, len(platform.calls), err)
			}
			if mode == "waiting binding" {
				return
			}
			if err := run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if mode == "waiting delete" {
				if len(platform.calls) != 0 {
					t.Fatal("expected no reply")
				}
			} else if len(platform.calls) != 1 || !strings.Contains(fmt.Sprint(platform.calls[0].body["content"]), "Latest edit") {
				t.Fatalf("expected the latest edit in one card, got %d calls", len(platform.calls))
			}
		})
	}
}

func TestChatReplacementWhileWaiting(t *testing.T) {
	for _, mode := range []string{"carry", "gone-again"} {
		t.Run(mode, func(t *testing.T) {
			f, db, issue, platform := pendingThreadFixture(t, chatThreadSyncLimit+1)
			f.binding.Language = "en"
			at := time.Now().UTC().Add(-50 * time.Minute)
			seedWaitingComment(t, f, issue, "waiting-00", at)
			seedWaitingComment(t, f, issue, "waiting-01", at.Add(time.Second))
			run := func() error {
				return f.s.chatSyncIssueComments(t.Context(), f.record, f.binding, issue, domain.ChatJob{DedupKey: "carry"}, chatNotificationJob{})
			}
			transport := http.DefaultTransport
			defer func() { http.DefaultTransport = transport }()
			http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/reply") && r.URL.Path != chatReplyPath("root") {
					if mode == "gone-again" {
						return chatTestResponse(400, `{"code":230110}`), nil
					}
					return chatTestResponse(500, `{"code":500}`), nil
				}
				return transport.RoundTrip(r)
			})
			err := run()
			http.DefaultTransport = transport
			if len(platform.calls) != 1 || !strings.Contains(fmt.Sprint(platform.calls[0].body["content"]), "incomplete") {
				t.Fatalf("expected one incomplete replacement, calls=%d err=%v", len(platform.calls), err)
			}
			thread := f.thread(t, issue.ID)
			entries, readErr := db.repo.ChatThreadItems(t.Context(), db.key, f.record.ConnectionID, thread.ID)
			if readErr != nil || len(entries) != chatThreadSyncLimit || !entries[0].CreatedAt.Equal(at) || !entries[1].CreatedAt.Equal(at.Add(time.Second)) || entries[2].ItemID != "waiting-02" {
				t.Fatalf("waiting entries=%d err=%v", len(entries), readErr)
			}
			if mode == "gone-again" {
				if !chatMessageGone(err) || chatJobFinal(err, domain.ChatJob{Attempts: 1}) || !chatJobFinal(err, domain.ChatJob{Attempts: 8}) {
					t.Fatal("expected second root refusal", err)
				}
				return
			}
			if !chatTransient(err) {
				t.Fatal("expected temporary failure", err)
			}
			if err := run(); err != nil {
				t.Fatal(err)
			}
			if len(platform.calls) != 1+chatThreadSyncLimit {
				t.Fatal("reply count", len(platform.calls)-1)
			}
			for i, call := range platform.calls[1:] {
				if chatThreadReplyTo(call) != thread.RootMessageID || !strings.Contains(fmt.Sprint(call.body["content"]), fmt.Sprintf("waiting-%02d", i)) {
					t.Fatal("unexpected reply", i)
				}
			}
		})
	}
}

func TestChatReplacementHandledOnce(t *testing.T) {
	for _, mode := range []string{"current", "expired", "new-binding", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			f, db, issue, platform := pendingThreadFixture(t, 1)
			platform.gone["root"] = false
			at := time.Now().UTC().Add(-time.Minute)
			if mode == "expired" {
				at = at.Add(-time.Hour)
			}
			seedWaitingComment(t, f, issue, "waiting-00", at)
			if mode == "disabled" {
				blocked := f.binding
				blocked.Enabled = false
				if err := db.repo.PutChatBinding(t.Context(), db.key, blocked); err != nil {
					t.Fatal(err)
				}
			} else if mode == "new-binding" {
				if err := db.repo.DeleteChatBinding(t.Context(), db.key, f.record.ConnectionID, f.binding.ID); err != nil {
					t.Fatal(err)
				}
				f.binding.ID += "-new"
				if err := db.repo.PutChatBinding(t.Context(), db.key, f.binding); err != nil {
					t.Fatal(err)
				}
			}
			err := f.s.chatSyncIssueComments(t.Context(), f.record, f.binding, issue, domain.ChatJob{DedupKey: mode}, chatNotificationJob{})
			if mode == "expired" {
				var failure *chatPlatformError
				if !errors.As(err, &failure) || !failure.WindowExpired || len(platform.calls) != 0 {
					t.Fatalf("expired replies=%d err=%v", len(platform.calls), err)
				}
			} else if mode == "new-binding" || mode == "disabled" {
				items, readErr := db.repo.ChatThreadItems(t.Context(), db.key, f.record.ConnectionID, f.thread(t, issue.ID).ID)
				if (err != nil) != (mode == "disabled") || readErr != nil || len(platform.calls) != 0 || len(items) != 0 {
					t.Fatalf("inactive binding replies=%d items=%v err=%v read=%v", len(platform.calls), items, err, readErr)
				}
			} else if err != nil || len(platform.calls) != 1 || chatThreadReplyTo(platform.calls[0]) != "root" {
				t.Fatalf("replies=%d err=%v", len(platform.calls), err)
			}
		})
	}
}

func TestChatThreadLastSendCheck(t *testing.T) {
	for _, mode := range []string{"revoked", "retargeted", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			f, db, issue, platform := pendingThreadFixture(t, 1)
			platform.gone["root"] = mode == "replacement"
			seedWaitingComment(t, f, issue, "waiting-00", time.Now().UTC())
			slots := 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if !strings.HasPrefix(q, "INSERT INTO chat_request_limits") {
					return
				}
				slots++
				if mode == "replacement" {
					if slots != 2 {
						return
					}
					if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.move", issue.ID, nil, func(data *domain.Bootstrap) error {
						moved := domain.Team{ID: "other-team", Name: "Other", Key: "OTHER", Private: true}
						data.Teams = append(data.Teams, moved)
						for i := range data.Issues {
							if data.Issues[i].ID == issue.ID {
								data.Issues[i].Team = moved
								data.Issues[i].Version++
								return nil
							}
						}
						return sql.ErrNoRows
					}); err != nil {
						t.Fatal(err)
					}
					return
				}
				b := f.binding
				if mode == "retargeted" {
					b.ChatID += "-other"
				} else {
					now := time.Now().UTC()
					b.RevokedAt = &now
				}
				if err := db.repo.PutChatBinding(t.Context(), db.key, b); err != nil {
					t.Fatal(err)
				}
			})
			err := f.s.chatSyncIssueComments(ctx, f.record, f.binding, issue, domain.ChatJob{DedupKey: mode}, chatNotificationJob{})
			if slots == 0 || mode == "replacement" && slots != 2 || len(platform.calls) != 0 || err == nil {
				t.Fatalf("slots=%d posts=%d err=%v", slots, len(platform.calls), err)
			}
			if mode != "replacement" {
				items, readErr := db.repo.ChatThreadItems(t.Context(), db.key, f.record.ConnectionID, f.thread(t, issue.ID).ID)
				if readErr != nil || len(items) != 0 {
					t.Fatalf("refused items=%v err=%v", items, readErr)
				}
			}
		})
	}
}

func TestChatThreadExpiredBeforeMove(t *testing.T) {
	f, _, issue, platform := pendingThreadFixture(t, 2)
	f.binding.Language = "en"
	seedWaitingComment(t, f, issue, "waiting-00", time.Now().UTC().Add(-time.Hour))
	seedWaitingComment(t, f, issue, "waiting-01", time.Now().UTC())
	err := f.s.chatSyncIssueComments(t.Context(), f.record, f.binding, issue, domain.ChatJob{DedupKey: "move"}, chatNotificationJob{})
	if err == nil || !strings.Contains(err.Error(), "incomplete") || len(platform.calls) != 2 || !strings.Contains(fmt.Sprint(platform.calls[0].body["content"]), "incomplete") || !strings.Contains(fmt.Sprint(platform.calls[1].body["content"]), "waiting-01") {
		t.Fatalf("posts=%d err=%v", len(platform.calls), err)
	}
}

func TestChatThreadReplacementOrder(t *testing.T) {
	f, db, issue, platform := pendingThreadFixture(t, 2)
	seedWaitingComment(t, f, issue, "waiting-00", time.Now().UTC().Add(time.Minute))
	err := f.s.chatSyncIssueComments(t.Context(), f.record, f.binding, issue, domain.ChatJob{DedupKey: "order"}, chatNotificationJob{})
	if err != nil || len(platform.calls) != 3 || !strings.Contains(fmt.Sprint(platform.calls[1].body["content"]), "waiting-00") {
		t.Fatalf("posts=%d err=%v", len(platform.calls), err)
	}
	items, err := db.repo.ChatThreadItems(t.Context(), db.key, f.record.ConnectionID, f.thread(t, issue.ID).ID)
	if err != nil || len(items) != 2 {
		t.Fatal("mirrored items", len(items), err)
	}
}

func TestChatThreadConcurrentReplacement(t *testing.T) {
	f, _, issue, platform := pendingThreadFixture(t, 1)
	run := func(key string) error {
		return f.s.chatSyncIssueComments(t.Context(), f.record, f.binding, issue, domain.ChatJob{DedupKey: key}, chatNotificationJob{})
	}
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	overlap := false
	http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
		res, err := transport.RoundTrip(r)
		if !overlap && r.URL.Query().Get("receive_id_type") == "chat_id" {
			overlap = true
			if err := run("peer"); err != nil {
				t.Fatal(err)
			}
		}
		return res, err
	})
	if err := run("first"); err != nil || !overlap || len(f.responseIDs) != 2 || len(platform.calls) != 3 || platform.calls[0].body["uuid"] != platform.calls[1].body["uuid"] {
		t.Fatalf("overlap=%v messages=%d err=%v", overlap, len(f.responseIDs), err)
	}
}

func TestChatThreadRelinkCutoff(t *testing.T) {
	f, db, issue, platform := pendingThreadFixture(t, 2)
	platform.gone["root"] = false
	seedWaitingComment(t, f, issue, "waiting-00", time.Now().UTC())
	// The group already shows an earlier version of the other comment.
	if ok, err := db.repo.InsertChatThreadItem(t.Context(), db.key, f.record.ConnectionID, domain.ChatThreadItem{
		ThreadID: f.thread(t, issue.ID).ID, ItemType: chatThreadItemComment, ItemID: "waiting-01", MessageID: "posted", Origin: domain.ChatThreadOriginFlow, CreatedAt: time.Now().UTC(),
	}); err != nil || !ok {
		t.Fatal("posted comment", ok, err)
	}
	if err := db.repo.DeleteChatBinding(t.Context(), db.key, f.record.ConnectionID, f.binding.ID); err != nil {
		t.Fatal(err)
	}
	f.binding.ID += "-new"
	f.binding.CreatedAt = time.Now().UTC()
	if err := db.repo.PutChatBinding(t.Context(), db.key, f.binding); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.s.chatSyncIssueComments(t.Context(), f.record, f.binding, issue, domain.ChatJob{DedupKey: "relink"}, chatNotificationJob{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(platform.calls) != 1 || platform.calls[0].method != http.MethodPatch || !strings.HasSuffix(platform.calls[0].path, "/posted") {
		t.Fatalf("expected only the edit of the posted comment, got %d calls: %+v", len(platform.calls), platform.calls)
	}
}

func TestChatThreadIssueUpdateKeepsWaitingComments(t *testing.T) {
	f, db, issue, platform := pendingThreadFixture(t, 3)
	ctx := t.Context()
	at := time.Now().UTC().Add(-time.Minute)
	for i := range 3 {
		seedWaitingComment(t, f, issue, fmt.Sprintf("waiting-%02d", i), at.Add(time.Duration(i)*time.Second))
	}
	old := f.thread(t, issue.ID)
	// The first reply was recorded just before its waiting entry could be removed.
	if ok, err := db.repo.InsertChatThreadItem(ctx, db.key, f.record.ConnectionID, domain.ChatThreadItem{
		ThreadID: old.ID, ItemType: chatThreadItemComment, ItemID: "waiting-00", MessageID: "posted", Origin: domain.ChatThreadOriginFlow, Version: 1,
	}); err != nil || !ok {
		t.Fatal("posted", ok, err)
	}
	if _, err := f.s.chatSendInIssueThread(ctx, f.record, f.binding, issue.ID, "update", "", chatInteractive(chatNoticeCard("Updated")), chatThreadStart{}); err != nil {
		t.Fatal(err)
	}
	next := f.thread(t, issue.ID)
	items, err := db.repo.ChatThreadItems(ctx, db.key, f.record.ConnectionID, next.ID)
	if err != nil || old.ID == next.ID || len(items) != 2 || !items[0].CreatedAt.Equal(at.Add(time.Second)) {
		t.Fatalf("replacement=%t waiting=%d err=%v", old.ID != next.ID, len(items), err)
	}
	for range 2 {
		if err := f.s.chatSyncIssueComments(ctx, f.record, f.binding, issue, domain.ChatJob{DedupKey: "resume"}, chatNotificationJob{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(platform.calls) != 3 {
		t.Fatalf("got %d calls, want one root and two replies", len(platform.calls))
	}
	for i, call := range platform.calls[1:] {
		if chatThreadReplyTo(call) != next.RootMessageID || !strings.Contains(fmt.Sprint(call.body["content"]), fmt.Sprintf("waiting-%02d", i+1)) {
			t.Fatal("unexpected reply", i)
		}
	}
}

func TestChatWaitingCommentAtSend(t *testing.T) {
	for _, mode := range []string{"deleted", "edited", "moved", "archived", "rebound", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			f, db, issue, platform := pendingThreadFixture(t, 1)
			platform.gone["root"] = false
			thread := f.thread(t, issue.ID)
			seedWaitingComment(t, f, issue, "waiting-00", time.Now().UTC())
			original, err := db.repo.ResourceComment(t.Context(), db.key, issue.ID, "waiting-00")
			if err != nil {
				t.Fatal(err)
			}
			write := func(raw []byte) {
				t.Helper()
				reader := replayLimitDB(t, db)
				if _, err := reader.Exec("UPDATE workspace_content_records SET data=? WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?", raw, db.key, issue.ID, original.ID); err != nil {
					t.Fatal(err)
				}
			}
			changed := false
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if changed || !strings.HasPrefix(q, "INSERT INTO chat_request_limits") {
					return
				}
				changed = true
				switch mode {
				case "rebound":
					next := thread
					next.BindingID += "-new"
					if _, err := db.repo.PutChatThread(t.Context(), db.key, next); err != nil {
						t.Fatal(err)
					}
				case "unreadable":
					write([]byte(`{"version":"invalid"}`))
				default:
					if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.comment", issue.ID, nil, func(data *domain.Bootstrap) error {
						switch mode {
						case "deleted", "moved":
							if mode == "moved" {
								data.Comments["other-issue"] = data.Comments[issue.ID]
							}
							data.Comments[issue.ID] = nil
						case "edited":
							data.Comments[issue.ID][0].Body = "Revised comment"
							data.Comments[issue.ID][0].Version++
						case "archived":
							now := time.Now().UTC()
							for i := range data.Issues {
								if data.Issues[i].ID == issue.ID {
									data.Issues[i].ArchivedAt = &now
									data.Issues[i].Version++
								}
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
			})
			run := func(ctx context.Context) error {
				return f.s.chatSyncIssueComments(ctx, f.record, f.binding, issue, domain.ChatJob{DedupKey: mode}, chatNotificationJob{})
			}
			err = run(ctx)
			items, readErr := db.repo.ChatThreadItems(t.Context(), db.key, f.record.ConnectionID, thread.ID)
			if !changed || readErr != nil {
				t.Fatal("request slot", changed, readErr)
			}
			switch mode {
			case "edited":
				if err != nil || len(items) != 1 || items[0].ItemType != chatThreadItemComment || items[0].Version != original.Version+1 {
					t.Fatal("edited mirror", items, err)
				}
				if err := run(t.Context()); err != nil || len(platform.calls) != 1 || !strings.Contains(fmt.Sprint(platform.calls[0].body["content"]), "Revised comment") {
					t.Fatalf("edited replies=%d err=%v", len(platform.calls), err)
				}
			case "unreadable":
				raw, marshalErr := json.Marshal(original)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				write(raw)
				var decode *json.UnmarshalTypeError
				if !errors.As(err, &decode) || chatJobFinal(err, domain.ChatJob{Attempts: 1}) || len(platform.calls) != 0 || len(items) != 1 || items[0].ItemType != "waiting_comment" {
					t.Fatalf("retry replies=%d items=%v err=%v", len(platform.calls), items, err)
				}
				if err := run(t.Context()); err != nil || len(platform.calls) != 1 {
					t.Fatalf("resumed replies=%d err=%v", len(platform.calls), err)
				}
			default:
				if len(platform.calls) != 0 || len(items) != 0 {
					t.Fatalf("replies=%d items=%v err=%v", len(platform.calls), items, err)
				}
			}
		})
	}
}

func TestChatCommentAfterGroupRebind(t *testing.T) {
	f, db, issue, platform := pendingThreadFixture(t, 1)
	delete(platform.gone, "root")
	ctx := t.Context()
	old := f.binding
	now := time.Now().UTC()
	old.Enabled, old.RevokedAt = false, &now
	if err := db.repo.PutChatBinding(ctx, db.key, old); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.DeleteChatBinding(ctx, db.key, old.ConnectionID, old.ID); err != nil {
		t.Fatal(err)
	}
	f.binding.ID += "-new"
	f.binding.CreatedAt = time.Now().UTC()
	if err := db.repo.PutChatBinding(ctx, db.key, f.binding); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "test.comments", "", nil, func(data *domain.Bootstrap) error {
		data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{
			ID: "after-rebind", Body: "New group reply", User: data.Viewer, Version: 1, CreatedAt: time.Now().UTC(),
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.s.chatSyncIssueComments(ctx, f.record, f.binding, issue, domain.ChatJob{DedupKey: "rebind"}, chatNotificationJob{Event: "comment.created"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(platform.calls) != 1 || chatThreadReplyTo(platform.calls[0]) != "root" || len(chatCallsMention(platform.calls, "New group reply")) != 1 {
		t.Fatalf("expected one new reply in the existing thread, got %d calls", len(platform.calls))
	}
}

func TestChatEditRetryAfterGroupRebind(t *testing.T) {
	f, db, issue, platform := pendingThreadFixture(t, 1)
	delete(platform.gone, "root")
	ctx := t.Context()
	thread := f.thread(t, issue.ID)
	const id = "waiting-00"
	if ok, err := db.repo.InsertChatThreadItem(ctx, db.key, f.record.ConnectionID, domain.ChatThreadItem{
		ThreadID: thread.ID, ItemType: chatThreadItemComment, ItemID: id, MessageID: "original", Version: 1, Origin: domain.ChatThreadOriginChat,
	}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.editComment(t, issue.ID, id, "Edited reply")
	run := func(ctx context.Context) error {
		return f.s.chatSyncIssueComments(ctx, f.record, f.binding, issue, domain.ChatJob{DedupKey: "edit"}, chatNotificationJob{Event: "comment.updated"})
	}
	first, cancel := context.WithCancel(ctx)
	defer cancel()
	first = store.WithSQLStatementObserver(first, func(query string) {
		if strings.HasPrefix(query, "UPDATE chat_thread_items SET message_id=") {
			cancel()
		}
	})
	if err := run(first); err == nil || first.Err() == nil || len(platform.calls) != 1 {
		t.Fatalf("first mirror update: calls=%d err=%v", len(platform.calls), err)
	}
	if err := db.repo.DeleteChatBinding(ctx, db.key, f.binding.ConnectionID, f.binding.ID); err != nil {
		t.Fatal(err)
	}
	f.binding.ID += "-new"
	f.binding.CreatedAt = time.Now().UTC()
	if err := db.repo.PutChatBinding(ctx, db.key, f.binding); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := run(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(platform.calls) != 2 || len(f.responseIDs) != 1 || chatThreadReplyTo(platform.calls[1]) != "root" || platform.calls[0].body["uuid"] != platform.calls[1].body["uuid"] {
		t.Fatalf("edit attempts=%d distinct messages=%d", len(platform.calls), len(f.responseIDs))
	}
}
