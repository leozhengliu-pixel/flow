package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type discussionWriteContent struct {
	Kind, Resource, ID, CreatedAt, Owner, Parent, Status, NextAttemptAt string
	Data                                                                json.RawMessage
}

type discussionWriteRows struct {
	Issues        []any
	Content       []discussionWriteContent
	Subscriptions []any
}

type discussionWriteOutcome struct {
	Code     int
	Header   http.Header
	Response json.RawMessage
	Rows     discussionWriteRows
	Events   []domain.DomainEvent
	Webhooks []any
	Realtime []any
}

type responseWriter struct {
	*httptest.ResponseRecorder
	t           *testing.T
	source      *store.SQLiteStore
	requireHeld bool
	sampleWork  func()
}

func (w *responseWriter) checkOwner() {
	w.t.Helper()
	if w.sampleWork != nil {
		w.sampleWork()
	}
	if w.requireHeld && w.source.BoundedMetadataEnabled() && w.source.MetadataWorkUsedForTesting() == 0 {
		w.t.Error("native discussion response lost output ownership before writing")
	}
}

func (w *responseWriter) WriteHeader(code int) {
	w.checkOwner()
	w.ResponseRecorder.WriteHeader(code)
}

func (w *responseWriter) Write(body []byte) (int, error) {
	w.checkOwner()
	return w.ResponseRecorder.Write(body)
}

func discussionWriteSql(t *testing.T, f notificationsFixture) discussionWriteRows {
	t.Helper()
	workspace := f.data.Workspace.URLKey
	result := discussionWriteRows{}
	rows := f.reader.query(t, `SELECT id,version,collection_order,data FROM issue_records WHERE workspace_key=? ORDER BY collection_order,id`, workspace)
	for rows.Next() {
		var id string
		var version, order int64
		var raw []byte
		if err := rows.Scan(&id, &version, &order, &raw); err != nil {
			t.Fatal(err)
		}
		result.Issues = append(result.Issues, []any{id, version, order, json.RawMessage(raw)})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	// Compare the SQL business records and their lookup columns. Storage CAS
	// revisions are not part of the response or publication contract.
	rows = f.reader.query(t, `SELECT kind,resource_id,id,created_at,owner_id,parent_id,status,next_attempt_at,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,created_at,id`, workspace)
	for rows.Next() {
		var item discussionWriteContent
		var raw []byte
		if err := rows.Scan(&item.Kind, &item.Resource, &item.ID, &item.CreatedAt, &item.Owner, &item.Parent, &item.Status, &item.NextAttemptAt, &raw); err != nil {
			t.Fatal(err)
		}
		item.Data = json.RawMessage(raw)
		result.Content = append(result.Content, item)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	rows = f.reader.query(t, `SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='threadSubscriptions' ORDER BY record_key`, workspace)
	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			t.Fatal(err)
		}
		result.Subscriptions = append(result.Subscriptions, []any{key, json.RawMessage(raw)})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	return result
}

func checkDiscussionReplay(t *testing.T, f notificationsFixture, head int64, got discussionWriteOutcome, kind, issue, actor string) {
	t.Helper()
	changes, err := f.repository.WorkspaceChanges(t.Context(), f.data.Workspace.ID, head, 100)
	if err != nil || changes.HasMore || changes.ResyncRequired || len(changes.Records) != len(got.Events) {
		t.Fatalf("discussion replay after %d: %d changes for %d events, error %v", head, len(changes.Records), len(got.Events), err)
	}
	if len(got.Events) == 0 {
		return
	}
	event := got.Events[0]
	if len(got.Events) != 1 || event.Type != kind || event.AggregateID != issue || changes.Records[0].Seq != head+1 ||
		changes.Records[0].Event.ID != event.ID || changes.Records[0].ActorID != actor {
		t.Fatalf("unexpected committed discussion event %s on %s", event.Type, event.AggregateID)
	}
	var hook struct {
		domain.DomainEvent
		ActorID string `json:"actorId"`
	}
	if err := json.Unmarshal(got.Webhooks[0].(json.RawMessage), &hook); err != nil || hook.ID != event.ID || hook.ActorID != actor ||
		hook.Type != kind || hook.AggregateID != issue || !reflect.DeepEqual(notificationsJSON(t, hook.Payload), notificationsJSON(t, event.Payload)) ||
		!reflect.DeepEqual(notificationsJSON(t, hook.PreviousValues), notificationsJSON(t, event.PreviousValues)) {
		t.Fatal("webhook differs from discussion commit", err)
	}
	if len(got.Realtime) == 0 {
		t.Fatal("discussion commit sent no realtime event")
	}
	for index, raw := range got.Realtime {
		var current domain.RealtimeEvent
		if err := json.Unmarshal(raw.(json.RawMessage), &current); err != nil {
			t.Fatal(err)
		}
		if index == len(got.Realtime)-1 {
			if current.ID != event.ID || current.Type != kind || current.AggregateID != issue || current.ActorID != actor {
				t.Fatal("last realtime event does not identify the discussion commit")
			}
		} else if current.Type != "notification.created" || !slices.ContainsFunc(got.Rows.Content, func(row discussionWriteContent) bool {
			return row.Kind == "notification" && row.ID == current.AggregateID
		}) {
			t.Fatal("realtime notice has no committed row", current.Type, current.AggregateID)
		}
	}
}

func checkDiscussionComment(t *testing.T, got discussionWriteOutcome, operation, issue, root, reply, created, actor string, noSummary bool) {
	t.Helper()
	if got.Code >= 400 {
		return
	}
	comments := map[string]domain.Comment{}
	for _, row := range got.Rows.Content {
		if row.Kind == "comment" && row.Resource == issue {
			var value domain.Comment
			if err := json.Unmarshal(row.Data, &value); err != nil || row.ID != value.ID {
				t.Fatal("invalid discussion row", err)
			}
			comments[row.ID] = value
		}
	}
	if operation == "delete" || operation == "delete-reply" {
		deleted := reply
		if operation == "delete" {
			deleted = root
		}
		if comments[deleted].ID != "" || comments[reply].ID != "" || operation == "delete-reply" && comments[root].ID == "" {
			t.Fatal("incorrect root/reply rows after deletion")
		}
		for _, row := range got.Rows.Subscriptions {
			var item domain.ThreadSubscription
			if err := json.Unmarshal(row.([]any)[1].(json.RawMessage), &item); err != nil || item.CommentID == deleted {
				t.Fatal("deleted comment retained a subscription", err)
			}
		}
		return
	}
	var response domain.Comment
	if err := json.Unmarshal(got.Response, &response); err != nil {
		t.Fatal(err)
	}
	row := comments[response.ID]
	if row.ID == "" || row.Version != response.Version || row.Body != response.Body || row.User.ID != response.User.ID ||
		!reflect.DeepEqual(row.ParentID, response.ParentID) || !reflect.DeepEqual(row.Reactions, response.Reactions) {
		t.Fatal("comment response and committed row differ")
	}
	switch operation {
	case "create", "reply":
		if row.ID != created || row.Version != 1 || row.User.ID != actor || (row.ParentID != nil) != (operation == "reply") ||
			row.ParentID != nil && *row.ParentID != root {
			t.Fatal("comment creation lost idempotency key, author, version or parent")
		}
	case "retry", "unchanged":
		if row.ID != root || row.Version != 3 || row.Body != "Original root" {
			t.Fatal("unchanged or replayed create did not return seeded root")
		}
	case "update", "former-update":
		wantVersion := int64(4)
		if operation == "former-update" {
			wantVersion = 5
		}
		if row.Version != wantVersion || !strings.HasPrefix(row.Body, "Edited ") {
			t.Fatal("comment edit did not persist body and version")
		}
	case "resolve", "reopen":
		if row.ID != root || row.Version != 4 || row.Resolved != (operation == "resolve") ||
			(row.ThreadSummary != nil) != (operation == "resolve" && !noSummary) {
			t.Fatal("thread resolution did not persist expected version, state and summary")
		}
	case "comment-reaction":
		var reaction domain.ReactionInput
		if err := json.Unmarshal(got.Events[0].Payload, &reaction); err != nil || reaction.CommentID != root || reaction.Added == nil ||
			slices.Contains(row.Reactions[reaction.Emoji], actor) != *reaction.Added || row.Version != 3 {
			t.Fatal("reaction row differs from published toggle", err)
		}
	}
}

func checkDiscussionNotices(t *testing.T, f notificationsFixture, got discussionWriteOutcome, issue, recipient, seed string, coalesced bool) {
	t.Helper()
	counts := map[string]int{}
	for _, row := range got.Rows.Content {
		if row.Kind != "notification" || row.Owner != recipient || row.Resource != issue {
			continue
		}
		var item domain.Notification
		if err := json.Unmarshal(row.Data, &item); err != nil {
			t.Fatal(err)
		}
		counts[item.Category]++
		if item.ID == seed {
			want := 2
			if coalesced {
				want = 3
			}
			if item.OccurrenceCount != want {
				t.Fatalf("seeded notification occurrence count = %d, want %d", item.OccurrenceCount, want)
			}
		}
		if !slices.ContainsFunc(got.Rows.Content, func(delivery discussionWriteContent) bool {
			return delivery.Kind == "delivery" && delivery.ID == "delivery_"+item.ID+"_chat" && delivery.Owner == recipient && delivery.Status == "pending"
		}) {
			t.Fatal("missing chat delivery for inbox notification", item.Category)
		}
	}
	want := map[string]int{"comments": 1}
	if !coalesced {
		want["mentions"] = 1
	}
	if !reflect.DeepEqual(counts, want) {
		t.Fatalf("notification categories = %v, want %v", counts, want)
	}
	page, err := f.repository.QueryNotifications(t.Context(), store.NotificationQuery{Workspace: f.data.Workspace.URLKey, UserID: recipient, Limit: 100})
	if err != nil || page.UnreadCount != len(want) {
		t.Fatalf("discussion badge = %d, want %d, error %v", page.UnreadCount, len(want), err)
	}
}

func generatedDigestTime(due, started, finished time.Time) bool {
	inRequest := func(clock time.Time) bool {
		return !clock.Before(started) && !clock.After(finished)
	}
	notice := due.Add(-time.Hour)
	if inRequest(notice) {
		return true
	}
	// During working hours on a weekend the digest keeps its clock time
	// when it moves to Monday.
	if due.Weekday() == time.Monday && (inRequest(notice.AddDate(0, 0, -1)) || inRequest(notice.AddDate(0, 0, -2))) {
		return true
	}
	// Outside working hours, a generated digest can land on the next
	// workday's fixed opening time, including across a weekend.
	return due.Minute() == 0 && due.Second() == 0 && due.Nanosecond() == 0 &&
		due.After(finished.Add(time.Hour)) && !due.After(finished.Add(time.Hour+4*24*time.Hour))
}

func discussionWriteNormalized(t *testing.T, result discussionWriteOutcome, before discussionWriteRows, started, finished time.Time) any {
	t.Helper()
	existing := map[string]bool{}
	for _, row := range before.Content {
		existing[row.Kind+"\n"+row.ID] = true
	}
	ids := map[string]string{}
	recipientIDs := map[string]bool{}
	activities := 0
	for _, row := range result.Rows.Content {
		if row.Kind == "activity" && !existing[row.Kind+"\n"+row.ID] {
			ids[row.ID] = fmt.Sprintf("<generated-activity:%d>", activities)
			activities++
		}
	}
	for index, event := range result.Events {
		ids[event.ID] = fmt.Sprintf("<generated-event:%d>", index)
	}
	for _, row := range result.Rows.Content {
		if row.Kind != "notification" || existing[row.Kind+"\n"+row.ID] {
			continue
		}
		var item domain.Notification
		if err := json.Unmarshal(row.Data, &item); err != nil {
			t.Fatal(err)
		}
		ids[row.ID] = "<generated-notification:" + item.RecipientID + ":" + item.GroupKey + ":" + item.Category + ">"
		recipientIDs[row.ID] = true
	}
	for _, row := range result.Rows.Content {
		if row.Kind != "delivery" || existing[row.Kind+"\n"+row.ID] {
			continue
		}
		var item domain.NotificationDelivery
		if err := json.Unmarshal(row.Data, &item); err != nil {
			t.Fatal(err)
		}
		notification := item.NotificationID
		if normalized, found := ids[notification]; found {
			notification = normalized
		}
		ids[row.ID] = "<generated-delivery:" + notification + ":" + item.Channel + ">"
		recipientIDs[row.ID] = true
	}
	for _, raw := range result.Realtime {
		var event domain.RealtimeEvent
		if err := json.Unmarshal(raw.(json.RawMessage), &event); err != nil {
			t.Fatal(err)
		}
		if event.Type == "notification.created" {
			notification := event.AggregateID
			if normalized, found := ids[notification]; found {
				notification = normalized
			}
			ids[event.ID] = "<generated-notification-event:" + notification + ">"
		}
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatal(err)
	}
	var normalize func(any, string) any
	normalize = func(value any, field string) any {
		switch item := value.(type) {
		case string:
			if normalized, found := ids[item]; found {
				return normalized
			}
			switch strings.ToLower(field) {
			case "createdat", "updatedat", "editedat", "nextattemptat":
				if clock, err := time.Parse(time.RFC3339Nano, item); err == nil {
					if !clock.Before(started) && !clock.After(finished) {
						return "<generated-clock>"
					}
					if strings.EqualFold(field, "nextattemptat") && generatedDigestTime(clock, started, finished) {
						return "<generated-clock+1h>"
					}
				}
			}
		case map[string]any:
			for key, child := range item {
				item[key] = normalize(child, key)
			}
		case []any:
			// Only newly generated recipient effects are unordered: the
			// legacy callback appends them while ranging over its audience map.
			// Existing entries and every other array keep their exact positions.
			var positions []int
			for index, child := range item {
				if field == "notifications" || field == "notificationDeliveries" {
					if object, ok := child.(map[string]any); ok {
						id, _ := object["id"].(string)
						if recipientIDs[id] {
							positions = append(positions, index)
						}
					}
				}
				item[index] = normalize(child, field)
			}
			unordered := make([]any, 0, len(positions))
			for _, index := range positions {
				unordered = append(unordered, item[index])
			}
			sort.SliceStable(unordered, func(i, j int) bool {
				a, _ := json.Marshal(unordered[i])
				b, _ := json.Marshal(unordered[j])
				return bytes.Compare(a, b) < 0
			})
			for index, position := range positions {
				item[position] = unordered[index]
			}
		}
		return value
	}
	normalized := normalize(value, "")
	// SQL rows are a set. Their query tie-breaker contains independently
	// generated IDs; compare by normalized business identity after mapping.
	// Responses and publication envelope arrays retain their own order.
	rows := normalized.(map[string]any)["Rows"].(map[string]any)
	if content, ok := rows["Content"].([]any); ok {
		sort.SliceStable(content, func(i, j int) bool {
			left, right := content[i].(map[string]any), content[j].(map[string]any)
			for _, field := range []string{"Kind", "Resource", "ID"} {
				a, b := left[field].(string), right[field].(string)
				if a != b {
					return a < b
				}
			}
			return false
		})
	}
	return normalized
}

func TestNativeDiscussionWriteGolden(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo, err := store.OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	f := notificationsSetupWithStore(t, config, repo)
	workspace := f.data.Workspace.URLKey
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	prefix := idgen.New("sw59-discussion-")
	metadata, found := repo.WorkspaceMetadata(workspace)
	if !found {
		t.Fatal("discussion fixture workspace missing")
	}
	privateTeam := ""
	for _, project := range metadata.Projects {
		if project.ID == "m2-unrelated" {
			privateTeam = project.TeamIDs[0]
		}
	}
	if privateTeam == "" {
		t.Fatal("discussion fixture private team missing")
	}
	privateAdmin := authClient(t)
	authRequest[domain.AuthSession](t, privateAdmin, http.MethodPost, f.host.URL+"/api/auth/login",
		map[string]string{"email": f.principals[1].user.Email, "password": "p03-fixture-password"}, "", http.StatusOK)
	public := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]any{"title": "SW59 public discussion", "teamId": f.public}, workspace, http.StatusCreated)
	parent := authRequest[domain.Issue](t, privateAdmin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]any{"title": "SW59 grant parent", "teamId": privateTeam}, workspace, http.StatusCreated)
	child := authRequest[domain.Issue](t, privateAdmin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]any{"title": "SW59 inherited discussion", "teamId": privateTeam, "parentId": parent.ID}, workspace, http.StatusCreated)
	_, former := resourceAccessScaleJoin(t, f.scalePlatformFixture, "SW59 former", prefix+"former@example.test", "member", f.public)
	if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, former.ID); err != nil {
		t.Fatal(err)
	}
	owner, member, guest, muted := f.principals[0].user, f.principals[2].user, f.principals[3].user, f.principals[4].user
	sessions := map[string]string{}
	for _, principal := range f.principals {
		_, token, err := repo.Login(t.Context(), principal.user.Email, "p03-fixture-password")
		if err != nil {
			t.Fatal("create real discussion session", err)
		}
		sessions[principal.user.ID] = token
	}
	stamp := time.Now().UTC().Add(-time.Minute)
	channel := domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{"comments": true, "mentions": true}}
	var preferenceKeys []store.RecordKey
	for _, user := range []domain.User{owner, member, guest, muted, former} {
		key := store.RecordKey{Kind: "notificationPreferences", ID: user.ID}
		preferenceKeys = append(preferenceKeys, key)
		scope := store.MetadataRecordScope{Write: []store.RecordKey{key}}
		if err := repo.MutateWorkspaceScoped(t.Context(), workspace, "notification_preferences.updated", user.ID, nil, scope, func(data *domain.Bootstrap) error {
			if data.NotificationPreferences == nil {
				data.NotificationPreferences = make(map[string]domain.NotificationPreferences)
			}
			data.NotificationPreferences[user.ID] = domain.NotificationPreferences{UserID: user.ID, Inbox: channel, Desktop: channel, Chat: &channel, EmailFormat: "immediate", UpdatedAt: stamp}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	mention := func(user domain.User) map[string]any {
		return map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{
			map[string]any{"type": "userMention", "attrs": map[string]any{"userId": user.ID, "label": user.Name}},
		}}}}
	}
	nativeBody := func() map[string]any {
		return map[string]any{"type": "doc", "nativeInteger": int64(9007199254740993), "content": []any{}}
	}
	type testCase struct {
		name, operation, credential string
		actor                       int
		private, alias, revoked     bool
		replay, noSummary           bool
		code, events                int
	}
	tests := []testCase{
		{name: "admin-create-mention", operation: "create", actor: 0, credential: "session", code: http.StatusCreated, events: 1},
		{name: "selected-empty-refused", operation: "create", actor: 0, credential: "selected-empty", code: http.StatusForbidden},
		{name: "member-reply-thread-mute", operation: "reply", actor: 2, credential: "unrestricted", code: http.StatusCreated, events: 1},
		{name: "guest-author-update", operation: "update", actor: 3, credential: "session", code: http.StatusOK, events: 1},
		{name: "guest-cannot-edit-other", operation: "update-other", actor: 3, credential: "session", code: http.StatusForbidden},
		{name: "admin-delete-thread", operation: "delete", actor: 0, credential: "session", code: http.StatusNoContent, events: 1},
		{name: "reply-author-delete-selected", operation: "delete-reply", actor: 4, credential: "selected-set", code: http.StatusNoContent, events: 1},
		{name: "author-resolve-summary", operation: "resolve", actor: 3, credential: "session", code: http.StatusOK, events: 1},
		{name: "author-resolve-without-summary", operation: "resolve", actor: 3, credential: "session", noSummary: true, code: http.StatusOK, events: 1},
		{name: "admin-reopen", operation: "reopen", actor: 0, credential: "unrestricted", code: http.StatusOK, events: 1},
		{name: "author-unchanged", operation: "unchanged", actor: 3, credential: "session", code: http.StatusOK},
		{name: "author-version-conflict", operation: "conflict", actor: 3, credential: "session", code: http.StatusConflict},
		{name: "member-comment-reaction-add", operation: "comment-reaction", actor: 2, credential: "selected-set", code: http.StatusOK, events: 1},
		{name: "guest-comment-reaction-remove-duplicates", operation: "comment-reaction", actor: 3, credential: "session", code: http.StatusOK, events: 1},
		{name: "private-team-member-reaction", operation: "comment-reaction", actor: 4, credential: "unrestricted", private: true, code: http.StatusOK, events: 1},
		{name: "private-outsider-reaction-refused", operation: "comment-reaction", actor: 2, credential: "session", private: true, code: http.StatusForbidden},
		{name: "inherited-commenter-create", operation: "create", actor: 3, credential: "session", private: true, code: http.StatusCreated, events: 1},
		{name: "queued-grant-revoked", operation: "create", actor: 3, credential: "session", private: true, revoked: true, code: http.StatusForbidden},
		{name: "replayed-grant-revoked", operation: "create", actor: 3, credential: "session", private: true, revoked: true, replay: true, code: http.StatusForbidden},
		{name: "new-former-mention-refused", operation: "former-create", actor: 0, credential: "session", code: http.StatusBadRequest},
		{name: "existing-former-mention-kept", operation: "former-update", actor: 3, credential: "session", code: http.StatusOK, events: 1},
		{name: "deterministic-create-retry", operation: "retry", actor: 0, credential: "session", code: http.StatusCreated},
		{name: "previous-identifier-create", operation: "create", actor: 0, credential: "session", alias: true, code: http.StatusCreated, events: 1},
	}
	reset := func(t *testing.T, test testCase) {
		t.Helper()
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		// Seed normalized defaults as canonical rows for each request.
		err := func() error {
			return repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw59_fixture", "", nil, func(data *domain.Bootstrap) error {
				for index := range data.Issues {
					switch data.Issues[index].ID {
					case public.ID:
						issue := public
						issue.Creator = owner
						issue.PreviousIdentifiers = []string{"SWOLD-59001", "SWOLD-59001"}
						issue.SubscriberIDs = []string{owner.ID, member.ID, muted.ID, former.ID, member.ID}
						issue.Permissions = []domain.IssuePermission{{ID: prefix + "public-grant", IssueID: public.ID, SubjectType: "user", SubjectID: guest.ID, Role: "commenter", CreatedAt: stamp, UpdatedAt: stamp}}
						issue.Reactions = map[string][]string{"like": {guest.ID, guest.ID}}
						issue.DocumentContent = &domain.DocumentContent{ID: prefix + "document", ContentData: nativeBody()}
						data.Issues[index] = issue
					case parent.ID:
						issue := parent
						issue.Permissions = []domain.IssuePermission{{ID: prefix + "parent-grant", IssueID: parent.ID, SubjectType: "user", SubjectID: guest.ID, Role: "commenter", CreatedAt: stamp, UpdatedAt: stamp}}
						data.Issues[index] = issue
					case child.ID:
						issue := child
						issue.SubscriberIDs = []string{owner.ID, member.ID, muted.ID, former.ID}
						issue.Reactions = map[string][]string{"like": {guest.ID, guest.ID}}
						data.Issues[index] = issue
					}
				}
				data.ThreadSubscriptions = nil
				for _, id := range []string{public.ID, child.ID} {
					rootID := id + "-root"
					reactions := map[string][]string{"like": {guest.ID, guest.ID}}
					root := domain.Comment{ID: rootID, Version: 3, Body: "Original root", BodyData: nativeBody(), Reactions: reactions, User: guest, CreatedAt: stamp}
					if test.operation == "reopen" {
						root.Resolved, root.ThreadSummary = true, &domain.CommentThreadSummary{Content: "Existing exact summary"}
					}
					data.Comments[id] = []domain.Comment{
						root,
						{ID: id + "-reply", Version: 2, Body: "Original reply", ParentID: &rootID, Reactions: reactions, User: muted, CreatedAt: stamp.Add(time.Second)},
						{ID: id + "-former", Version: 4, Body: "Retained former mention", BodyData: mention(former), Reactions: nil, User: guest, CreatedAt: stamp.Add(2 * time.Second)},
					}
					data.Activities[id] = []domain.ActivityEvent{}
					data.ThreadSubscriptions = append(data.ThreadSubscriptions,
						domain.ThreadSubscription{ID: id + "-mute", UserID: muted.ID, IssueID: id, CommentID: rootID, State: "muted", CreatedAt: stamp, UpdatedAt: stamp},
						domain.ThreadSubscription{ID: id + "-watch", UserID: member.ID, IssueID: id, CommentID: rootID, State: "subscribed", CreatedAt: stamp, UpdatedAt: stamp})
				}
				id := prefix + "existing-notification"
				data.Notifications = []domain.Notification{{ID: id, RecipientID: owner.ID, IssueID: public.ID, CommentID: public.ID + "-root",
					ActivityID: prefix + "old-activity", Actor: muted, Type: "comment", Category: "comments", GroupKey: owner.ID + ":" + public.ID + ":comments",
					SourceType: "comment", SourceID: public.ID + "-root", OccurrenceCount: 2, LatestActorIDs: []string{muted.ID, muted.ID}, CreatedAt: stamp, UpdatedAt: stamp}}
				data.NotificationDeliveries = []domain.NotificationDelivery{{ID: "delivery_" + id + "_chat", NotificationID: id, RecipientID: owner.ID, Channel: "chat", Status: "pending", CreatedAt: stamp, UpdatedAt: stamp}}
				return nil
			})
		}()
		if err != nil {
			t.Fatal(err)
		}
		teams := []store.RecordKey{{Kind: "teamSettings", ID: public.Team.ID}, {Kind: "teamSettings", ID: privateTeam}}
		if err := repo.MutateWorkspaceScoped(t.Context(), workspace, "application_policy.updated", "", nil, store.MetadataRecordScope{Write: teams}, func(data *domain.Bootstrap) error {
			if data.TeamSettings == nil {
				data.TeamSettings = make(map[string]domain.TeamSettings)
			}
			for _, key := range teams {
				settings := data.TeamSettings[key.ID]
				settings.TeamID, settings.ResolvedSummaries = key.ID, !test.noSummary
				data.TeamSettings[key.ID] = settings
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		storedTeams, err := repo.ReadCanonicalRecords(t.Context(), workspace, teams, "detail")
		if err != nil || len(storedTeams.Items) != len(teams) {
			t.Fatalf("read persisted team settings: %v", err)
		}
		for _, record := range storedTeams.Items {
			// An enabled default does not require a stored team settings row.
			if record.Missing && !test.noSummary {
				continue
			}
			var settings domain.TeamSettings
			if record.Missing || record.Omitted || json.Unmarshal(record.Data, &settings) != nil ||
				settings.TeamID != record.Key.ID || settings.ResolvedSummaries == test.noSummary {
				t.Fatalf("summary preference was not persisted: %+v", record.Key)
			}
		}
		preferences, found, err := repo.WorkspaceMetadataScoped(t.Context(), workspace, store.MetadataRecordScope{Read: preferenceKeys})
		if err != nil || !found {
			t.Fatalf("seeded discussion preferences missing: %v", err)
		}
		for _, key := range preferenceKeys {
			preference, found := preferences.NotificationPreferences[key.ID]
			if !found || preference.Chat == nil || !preference.Chat.Enabled || !preference.Desktop.Enabled || preference.Email.Enabled || preference.EmailFormat != "immediate" {
				t.Fatalf("fixture preference %s installed=%t chat=%t desktop=%t email=%t format=%q", key.ID, found, preference.Chat != nil && preference.Chat.Enabled, preference.Desktop.Enabled, preference.Email.Enabled, preference.EmailFormat)
			}
		}
		canonical, err := repo.ReadCanonicalRecords(t.Context(), workspace, preferenceKeys, "detail")
		if err != nil {
			t.Fatal(err)
		}
		if len(canonical.Items) != len(preferenceKeys) {
			t.Fatal("fixture preference precondition omitted requested canonical rows")
		}
		for _, record := range canonical.Items {
			var preference domain.NotificationPreferences
			if record.Missing || record.Omitted || json.Unmarshal(record.Data, &preference) != nil ||
				preference.Chat == nil || !preference.Chat.Enabled || !preference.Desktop.Enabled || preference.Email.Enabled || preference.EmailFormat != "immediate" {
				t.Fatal("fixture did not persist configured discussion preferences", record.Key)
			}
		}
	}
	for _, reload := range []bool{false, true} {
		source := repo
		if reload {
			source, err = store.OpenDatabaseContext(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = source.Close() })
		}
		for _, test := range tests {
			t.Run(fmt.Sprintf("reload=%t/%s", reload, test.name), func(t *testing.T) {
				reset(t, test)
				if reload {
					f.reader.key = workspace
					metadataReloadSourceReloadSource(t, f.reader, source)
				}
				target := public.ID
				if test.private {
					target = child.ID
				}
				var key *domain.APIKey
				for _, credential := range pointSettingsCredentialCases() {
					if credential.name == test.credential {
						key = credential.key
						if key != nil && test.credential == "selected-set" {
							key.TeamIDs = []string{f.public}
						}
					}
				}
				user := f.principals[test.actor].user
				method, tail, commentID := http.MethodPost, "/comments", ""
				var body any = map[string]any{"body": "Created exact comment", "bodyData": mention(owner)}
				handler := (*server).createComment
				switch test.operation {
				case "reply":
					body = map[string]any{"body": "Exact thread reply", "parentId": target + "-root"}
				case "update", "update-other", "unchanged", "conflict", "resolve", "reopen", "former-update":
					method, commentID, handler = http.MethodPatch, target+"-root", (*server).updateComment
					body = map[string]any{"body": "Edited exact root", "expectedVersion": 3}
					switch test.operation {
					case "update-other":
						commentID = target + "-reply"
					case "unchanged":
						body = map[string]any{"resolved": false, "expectedVersion": 3}
					case "conflict":
						body = map[string]any{"body": "Stale edit", "expectedVersion": 99}
					case "resolve", "reopen":
						body = map[string]any{"resolved": test.operation == "resolve", "expectedVersion": 3}
					case "former-update":
						commentID = target + "-former"
						body = map[string]any{"body": "Edited retained mention", "bodyData": mention(former), "expectedVersion": 4}
					}
				case "delete", "delete-reply":
					method, commentID, handler, body = http.MethodDelete, target+"-root", (*server).deleteComment, nil
					if test.operation == "delete-reply" {
						commentID = target + "-reply"
					}
				case "comment-reaction":
					commentID, handler, body = target+"-root", (*server).toggleCommentReaction, map[string]any{"emoji": "like"}
				case "former-create":
					body = map[string]any{"body": "Refused new former mention", "bodyData": mention(former)}
				}
				if commentID != "" {
					tail += "/" + commentID
					if test.operation == "comment-reaction" {
						tail += "/reactions"
					}
				}
				makeRequest := func() *http.Request {
					r := f.literalRequest(user, key, body)
					if key == nil {
						r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessions[user.ID]})
					}
					ref := target
					if test.alias {
						ref = "swold-59001"
					}
					r.Method, r.URL.Path = method, "/api/issue-records/"+ref+tail
					r.Header.Set("Content-Type", "application/json")
					creationKey := prefix + "created"
					if test.operation == "retry" {
						creationKey = target + "-root"
					}
					return r.WithContext(store.WithCommentCreationKey(r.Context(), creationKey))
				}
				r := makeRequest()
				if test.revoked {
					if err := repo.MutateWorkspace(store.WithMetadataFields(workspaceFixtureContext(t.Context()), "issues"), workspace, "scale_p21.sw59_revoke", parent.ID, nil, func(data *domain.Bootstrap) error {
						for index := range data.Issues {
							if data.Issues[index].ID == parent.ID {
								data.Issues[index].Permissions = nil
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if reload {
						metadataReloadSourceReloadSource(t, f.reader, source)
					}
					if test.replay {
						r = makeRequest()
					}
				}
				before := discussionWriteSql(t, f)
				head, err := source.WorkspaceChangeHead(t.Context(), workspace)
				if err != nil {
					t.Fatal(err)
				}
				prior, err := repo.Events(t.Context(), target)
				if err != nil {
					t.Fatal(err)
				}
				priorIDs := map[string]bool{}
				for _, event := range prior {
					priorIDs[event.ID] = true
				}
				got := discussionWriteOutcome{}
				statements, observedPeakWork := 0, 0
				sampleWork := func() { observedPeakWork = max(observedPeakWork, source.MetadataWorkUsedForTesting()) }
				source.SetWebhookSink(func(_ string, event domain.DomainEvent) {
					sampleWork()
					if source.BoundedMetadataEnabled() && source.MetadataWorkUsedForTesting() == 0 {
						t.Error("native discussion webhook lost ownership before publication")
					}
					raw, err := json.Marshal(map[string]any{
						"id": event.ID, "type": event.Type, "aggregateId": event.AggregateID, "actorId": event.ActorID,
						"payload": event.Payload, "previousValues": event.PreviousValues, "snapshot": event.Snapshot, "createdAt": event.CreatedAt,
					})
					if err != nil {
						t.Fatal(err)
					}
					got.Webhooks = append(got.Webhooks, json.RawMessage(raw))
				})
				captureRealtime := func(_ string, event domain.RealtimeEvent) {
					sampleWork()
					if source.BoundedMetadataEnabled() && source.MetadataWorkUsedForTesting() == 0 {
						t.Error("native discussion realtime output lost ownership before publication")
					}
					raw, err := json.Marshal(map[string]any{
						"id": event.ID, "type": event.Type, "aggregateId": event.AggregateID, "actorId": event.ActorID,
						"seq": event.Seq, "clientId": event.ClientID, "payload": event.Payload, "createdAt": event.CreatedAt,
					})
					if err != nil {
						t.Fatal(err)
					}
					got.Realtime = append(got.Realtime, json.RawMessage(raw))
				}
				source.SetRealtimeSink(captureRealtime)
				r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) {
					statements++
					sampleWork()
				}))
				func() {
					r, closeOutput := beginRequestResourceReads(r)
					defer closeOutput()
					service := &server{store: source}
					w := &responseWriter{
						ResponseRecorder: httptest.NewRecorder(), t: t, source: source,
						requireHeld: test.code < http.StatusBadRequest || test.code == http.StatusConflict,
						sampleWork:  sampleWork,
					}
					mux := http.NewServeMux()
					pattern := "/api/issue-records/{id}/comments"
					if commentID != "" {
						pattern += "/{commentId}"
						if test.operation == "comment-reaction" {
							pattern += "/reactions"
						}
					}
					mux.HandleFunc(method+" "+pattern, service.issueRecordAlias(func(w http.ResponseWriter, r *http.Request) { handler(service, w, r) }))
					if key == nil {
						service.authenticate(mux).ServeHTTP(w, r)
					} else if service.authorizeWorkspaceRequest(w, r, user) {
						mux.ServeHTTP(w, r)
					}
					got.Code = w.Code
					got.Header = w.Header().Clone()
					if w.Body.Len() != 0 {
						got.Response = slices.Clone(w.Body.Bytes())
					}
				}()
				source.SetWebhookSink(nil)
				source.SetRealtimeSink(nil)
				t.Logf("request_SQL=%d observed_peak_work=%d", statements, observedPeakWork)
				got.Rows = discussionWriteSql(t, f)
				events, err := repo.Events(t.Context(), target)
				if err != nil {
					t.Fatal(err)
				}
				for _, event := range events {
					if !priorIDs[event.ID] {
						got.Events = append(got.Events, event)
					}
				}
				primaryIDs := map[string]bool{}
				for _, event := range got.Events {
					primaryIDs[event.ID] = true
				}
				primaryRealtime := 0
				for _, raw := range got.Realtime {
					var event domain.RealtimeEvent
					if err := json.Unmarshal(raw.(json.RawMessage), &event); err != nil {
						t.Fatal(err)
					}
					if primaryIDs[event.ID] {
						primaryRealtime++
					}
				}
				if got.Code != test.code || len(got.Events) != test.events || len(got.Webhooks) != test.events || primaryRealtime != test.events || test.events == 0 && len(got.Realtime) != 0 {
					t.Fatalf("actual native discussion write status=%d want=%d primary events=%d/%d/%d want=%d total realtime=%d response=%s", got.Code, test.code, len(got.Events), len(got.Webhooks), primaryRealtime, test.events, len(got.Realtime), got.Response)
				}
				if test.events == 0 && !reflect.DeepEqual(before, got.Rows) {
					t.Fatal("refused, unchanged or retried discussion write changed SQL business rows")
				}
				for _, row := range got.Rows.Content {
					if row.Kind == "notification" && (row.Owner == former.ID || test.operation == "reply" && row.Owner == muted.ID) {
						t.Fatal("discussion notified a former member or muted thread participant")
					}
				}
				if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != 0 {
					t.Fatal("native discussion write leaked work or decoded complete workspace metadata")
				}
				operations := map[string]string{"create": "created", "reply": "created", "update": "updated", "former-update": "updated", "delete": "deleted", "delete-reply": "deleted", "resolve": "resolved", "reopen": "unresolved", "comment-reaction": "reaction_toggled"}
				checkDiscussionReplay(t, f, head, got, "comment."+operations[test.operation], target, user.ID)
				checkDiscussionComment(t, got, test.operation, target, target+"-root", target+"-reply", prefix+"created", user.ID, test.noSummary)
				if test.operation == "reply" {
					checkDiscussionNotices(t, f, got, target, owner.ID, prefix+"existing-notification", true)
				}
			})
		}
	}
}
