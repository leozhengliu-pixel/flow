package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDiscussionPlainEditDifferential(t *testing.T) {
	sizes := []discussionSize{{recipients: 5, replies: 2, suffix: "_a"}, {recipients: 5, replies: 2, suffix: "_b"}}
	f, db := discussionFixture(t, sizes, false)
	ctx, repo, ws := t.Context(), f.repository, f.data.Workspace
	fixture := notificationsFixture{policyDifferentialFixture: policyDifferentialFixture{scalePlatformFixture: f},
		reader: &scaleDatabase{reader: db.DB, config: store.DatabaseConfig{Driver: db.driver}}}
	before := discussionWriteSql(t, fixture)
	inbox := func(rows discussionWriteRows) []discussionWriteContent {
		var items []discussionWriteContent
		for _, row := range rows.Content {
			if row.Kind == "notification" || row.Kind == "delivery" {
				items = append(items, row)
			}
		}
		return items
	}
	prior := inbox(before)
	if len(prior) != 30 {
		t.Fatalf("seeded inbox rows=%d", len(prior))
	}
	var results [2]string
	for i, op := range []string{"structured", "edit"} {
		id := sizes[i].issue()
		head, err := repo.WorkspaceChangeHead(ctx, ws.URLKey)
		if err != nil {
			t.Fatal(err)
		}
		cursor, err := repo.RecordJournalHead(ctx, ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		sample := discussionRequest(t, f, nil, db.driver, sizes[i], op, 0)
		end := time.Now()
		rows := discussionWriteSql(t, fixture)
		if !reflect.DeepEqual(prior, inbox(rows)) {
			t.Fatalf("%s changed earlier notices or deliveries", op)
		}
		changes, err := repo.WorkspaceChanges(ctx, ws.ID, head, 2)
		if err != nil || changes.HasMore || changes.ResyncRequired || len(changes.Records) != 1 {
			t.Fatalf("%s events=%d: %v", op, len(changes.Records), err)
		}
		record := changes.Records[0]
		event := record.Event
		if record.Seq != head+1 || record.ActorID != f.data.Viewer.ID || event.Type != "comment.updated" || event.AggregateID != id {
			t.Fatalf("%s wrong edit event", op)
		}
		journal, err := repo.ReadCommittedChanges(ctx, ws.ID, cursor, 2, 0)
		if err != nil || journal.HasMore || journal.ResyncRequired || len(journal.Transactions) != 1 {
			t.Fatalf("%s journal transactions=%d: %v", op, len(journal.Transactions), err)
		}
		change := journal.Transactions[0]
		if seq, err := repo.RecordJournalEventSeq(ctx, event.ID); err != nil || seq != change.Seq || len(change.Records) != 2 {
			t.Fatalf("%s journal link=%s records=%d: %v", op, seq, len(change.Records), err)
		}
		got := discussionWriteOutcome{Code: http.StatusOK, Response: sample.response, Events: []domain.DomainEvent{event}}
		var activity domain.ActivityEvent
		kinds := map[string]int{}
		for _, row := range rows.Content {
			if row.Resource != id || row.Kind == "notification" {
				continue
			}
			got.Rows.Content = append(got.Rows.Content, row)
			kinds[row.Kind]++
			if row.Kind == "issue_field_history" || row.Kind == "comment" && row.ID != id+"_root" {
				if !slices.ContainsFunc(before.Content, func(seed discussionWriteContent) bool { return reflect.DeepEqual(seed, row) }) {
					t.Fatalf("%s changed stored %s %s", op, row.Kind, row.ID)
				}
			}
			if row.Kind == "activity" {
				if json.Unmarshal(row.Data, &activity) != nil || activity.ID != row.ID || activity.Type != "comment.updated" || activity.Metadata["commentId"] != id+"_root" || activity.Actor.ID != record.ActorID {
					t.Fatalf("%s wrong activity", op)
				}
			}
		}
		want := map[string]int{"comment": 1 + sizes[i].replies, "activity": 1, "issue_field_history": 1}
		if activity.ID == "" || !reflect.DeepEqual(kinds, want) {
			t.Fatalf("%s stored rows=%v want %v, activity=%q", op, kinds, want, activity.ID)
		}
		checkDiscussionComment(t, got, op, id, id+"_root", "", "", record.ActorID, false)
		// Compare record versions and keys. Transaction IDs and stream
		// positions belong to distinct commits, checked above.
		change.TxID, change.Seq = "", ""
		raw, err := json.Marshal([]any{discussionWriteNormalized(t, got, before, start, end), change})
		if err != nil {
			t.Fatal(err)
		}
		results[i] = strings.NewReplacer(id, "issue", activity.ID, "activity").Replace(string(raw))
	}
	if results[0] != results[1] {
		t.Fatal("plain edit differed from structured edit in response, rows, event or journal")
	}
}

func TestDiscussionPlainEditBoundaries(t *testing.T) {
	size := discussionSize{recipients: 1, replies: 1, deletedReply: true}
	f, db := discussionFixture(t, []discussionSize{size}, false)
	ws, id := f.data.Workspace, size.issue()
	team := f.data.Teams[0].ID
	scope := store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "teamSettings", ID: team}}}
	if err := f.repository.MutateWorkspaceScoped(t.Context(), ws.URLKey, "application_policy.updated", "", nil, scope, func(data *domain.Bootstrap) error {
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		settings := data.TeamSettings[team]
		settings.TeamID, settings.ResolvedSummaries = team, true
		data.TeamSettings[team] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	path := "/api/issues/" + id + "/comments/" + id + "_root"
	patch := func(body string, status int, full bool) domain.Comment {
		t.Helper()
		var history, writer bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			writer = writer || strings.Contains(q, "_flowCollections") && strings.HasSuffix(q, " FROM workspace_states WHERE workspace_key=?")
			history = history || strings.Contains(q, "kind='notification' AND resource_id=? AND status='unread'")
		})
		r := httptest.NewRequestWithContext(ctx, http.MethodPatch, path, strings.NewReader(body))
		r.Header = scaleSmallReadRequest(f, path).Header
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		if w.Code != status || !writer || history != full {
			t.Fatalf("%s: status=%d writer=%t history=%t want %t", body, w.Code, writer, history, full)
		}
		var comment domain.Comment
		if status == http.StatusForbidden {
			return comment
		}
		if status == http.StatusConflict {
			var conflict struct{ Current domain.Comment }
			if err := json.Unmarshal(w.Body.Bytes(), &conflict); err != nil {
				t.Fatal(err)
			}
			return conflict.Current
		}
		if err := json.Unmarshal(w.Body.Bytes(), &comment); err != nil {
			t.Fatal(err)
		}
		return comment
	}
	head := func() string {
		t.Helper()
		h, err := f.repository.RecordJournalHead(t.Context(), ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	before := head()
	unchanged := patch(`{"body":" Original ","expectedVersion":1}`, 200, false)
	conflict := patch(`{"body":"Stale","expectedVersion":2}`, 409, false)
	if unchanged.Version != 1 || unchanged.EditedAt != nil || unchanged.Body != "Original" || !reflect.DeepEqual(unchanged, conflict) || head() != before {
		t.Fatal("no-op or conflict changed the comment or journal")
	}
	member := ws.URLKey + "-member0"
	checkMentions := func(want int) {
		t.Helper()
		rows, err := db.Query("SELECT data FROM workspace_content_records WHERE workspace_key=? AND resource_id=? AND kind='notification' AND owner_id=?", ws.URLKey, id, member)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var raw []byte
			var item domain.Notification
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &item); err != nil {
				t.Fatal(err)
			}
			if item.Category == "mentions" {
				n += item.OccurrenceCount
			}
		}
		if rows.Err() != nil || n != want {
			t.Fatalf("mentions=%d want %d: %v", n, want, rows.Err())
		}
	}
	patch(`{"body":"Hi @member0"}`, 200, true)
	checkMentions(1)
	patch(fmt.Sprintf(`{"body":"Hi","bodyData":{"type":"userMention","attrs":{"userId":%q}}}`, member), 200, true)
	checkMentions(2)
	patch(`{"threadSummary":{"content":"Summary"}}`, 200, true)
	checkMentions(3)
	if c := patch(`{"body":"Replacement"}`, 200, false); c.BodyData != nil || c.ThreadSummary == nil || c.ThreadSummary.Content != "Summary" {
		t.Fatal("plain replacement lost summary or retained rich body")
	}
	checkMentions(3)
	patch(`{"body":"Reopen","resolved":false}`, 200, false)
	c := patch(`{"body":"Mixed","resolved":true}`, 200, false)
	if !c.Resolved || c.ThreadSummary == nil || c.ThreadSummary.Content != "Mixed · Reply" {
		t.Fatal("resolution lost reply text")
	}
	c = patch(`{"body":"Final","resolved":true,"threadSummary":{"content":"Explicit"}}`, 200, false)
	if !c.Resolved || c.ThreadSummary == nil || c.ThreadSummary.Content != "Explicit" {
		t.Fatal("mixed edit lost explicit summary")
	}
	path = "/api/issues/" + id + "/comments/" + id + "_0000"
	before = head()
	patch(`{"body":"Replacement"}`, http.StatusForbidden, false)
	if head() != before {
		t.Fatal("edit of a deleted author's reply changed the journal")
	}
}
