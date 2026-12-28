package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestScaleIssueCommentSubscriptionLookup(t *testing.T) {
	checkIssueCommentSubscriptionPlan(t, journalScaleDatabase(t))
}

func checkIssueCommentSubscriptionPlan(t *testing.T, f scaleFixture) {
	t.Helper()
	ctx := t.Context()
	workspace := f.data.Workspace.URLKey
	const target = "target-\u8bc4\u8bba-comment"
	const batchSize = 64
	const row = "(?,'threadSubscriptions',?,?,?)"
	insert := `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES ` +
		strings.Repeat(row+",", batchSize-1) + row
	for first := 0; first < 2048; first += batchSize {
		args := make([]any, 0, 4*batchSize)
		for i := first; i < first+batchSize; i++ {
			id := fmt.Sprintf("subscription-%d", i)
			comment := fmt.Sprintf("comment-%d", i)
			if i == 0 {
				comment = target
			}
			body := fmt.Sprintf(`{"id":%q,"issueId":"issue","commentId":%q,"userId":"subscriber"}`, id, comment)
			args = append(args, workspace, id, i, []byte(body))
		}
		if _, err := f.db.ExecContext(ctx, insert, args...); err != nil {
			t.Fatal(err)
		}
	}
	analyze := `ANALYZE workspace_metadata_records`
	if f.dialect == "mysql" {
		analyze = `ANALYZE TABLE workspace_metadata_records`
	}
	if _, err := f.db.ExecContext(ctx, analyze); err != nil {
		t.Fatal(err)
	}
	query := f.commentSubscriptionQuery()
	var subscription []byte
	if err := f.db.QueryRowContext(ctx, query, workspace, target).Scan(&subscription); err != nil {
		t.Fatal(err)
	}
	var item domain.ThreadSubscription
	if err := json.Unmarshal(subscription, &item); err != nil || item.CommentID != target {
		t.Fatalf("lookup returned comment %q: %v", item.CommentID, err)
	}
	const index = "issue_comment_subscription_idx"
	switch f.dialect {
	case "mysql":
		var raw []byte
		if err := f.db.QueryRowContext(ctx, `EXPLAIN FORMAT=JSON `+query, workspace, target).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plan struct {
			QueryBlock struct {
				Table struct {
					Key          string   `json:"key"`
					UsedKeyParts []string `json:"used_key_parts"`
				} `json:"table"`
			} `json:"query_block"`
		}
		if err := json.Unmarshal(raw, &plan); err != nil {
			t.Fatal(err)
		}
		table := plan.QueryBlock.Table
		if table.Key != index || len(table.UsedKeyParts) != 3 {
			t.Fatalf("thread lookup does not seek by workspace, field and comment: %s", raw)
		}
	case "postgres":
		if _, err := f.db.ExecContext(ctx, `REINDEX INDEX `+index); err != nil {
			t.Fatal(err)
		}
		var plan string
		if err := f.db.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+query, workspace, target).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(plan, `"Index Name": "`+index+`"`) {
			for line := range strings.SplitSeq(plan, "\n") {
				if strings.Contains(line, `"Index Cond":`) && strings.Contains(line, target) {
					return
				}
			}
		}
		t.Fatalf("thread lookup does not seek by workspace and comment: %s", plan)
	default:
		var id, parent, unused int
		var plan string
		if err := f.db.QueryRowContext(ctx, `EXPLAIN QUERY PLAN `+query, workspace, target).Scan(&id, &parent, &unused, &plan); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, index+" (workspace_key=? AND <expr>=?)") {
			t.Fatalf("thread lookup does not seek by workspace and comment: %s", plan)
		}
	}
}

func TestDiscussionRows(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, issue := f.data.Workspace.URLKey, idgen.New("sw60-issue-")
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	f.db.SetMaxOpenConns(1)
	now := time.Now().UTC()
	at, large := now.Add(-time.Hour), strings.Repeat("Complete selected discussion body. ", 1<<15)
	begin := func(t *testing.T) *sqlTx {
		t.Helper()
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		return tx
	}
	usable := func(t *testing.T, tx *sqlTx) {
		t.Helper()
		var one int
		if err := tx.QueryRowContext(t.Context(), `SELECT 1`).Scan(&one); err != nil || one != 1 {
			t.Fatal("discussion loader consumed the borrowed transaction", err)
		}
	}
	put := func(t *testing.T, tx *sqlTx, ws, kind, resource, physical, parent, status string, created time.Time, value any) {
		t.Helper()
		raw, rawValue := value.([]byte)
		if !rawValue {
			var err error
			raw, err = json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,parent_id,status,created_at,data) VALUES(?,?,?,?,?,?,?,?)`,
			ws, kind, resource, physical, parent, status, created.UTC().Format(issueRecordTimestamp), raw); err != nil {
			t.Fatal(err)
		}
	}
	comment := func(id string, parent *string) domain.Comment {
		return domain.Comment{ID: id, ParentID: parent, Version: 3, Body: "Full <comment> " + id, User: f.data.Viewer,
			BodyData:  map[string]any{"nested": map[string]any{"keep": []any{"complete", float64(7)}}},
			Reactions: map[string][]string{"like": {"first", "second"}}, CreatedAt: at, EditedAt: &at}
	}
	t.Run("empty and single header", func(t *testing.T) {
		resource, id := idgen.New("resource-"), idgen.New("comment-")
		tx := begin(t)
		put(t, tx, workspace, "comment", resource, id, "", "", at, comment(id, nil))
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		read, err := f.db.BeginTx(t.Context(), metadataReadOptions(view.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer read.Rollback()
		rows := view.newIssueMutationRows(read, workspace)
		defer rows.Close()
		rows.mu.Lock()
		defer rows.mu.Unlock()
		if err := rows.beginDiscussion(t.Context(), workspace, resource); err != nil {
			t.Fatal(err)
		}
		for n, key := range []string{resource + "-empty", resource} {
			counts, scans := 0, 0
			ctx := WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "discussion_selection") {
					counts++
				} else if strings.Contains(q, "THEN resource_id ELSE NULL END") {
					scans++
				}
			})
			var visited []domain.Comment
			err := discussionSelectedRows(ctx, rows, "comment", "workspace_key=? AND kind=? AND resource_id=?", []any{workspace, "comment", key}, "", 1, func(c domain.Comment) error {
				visited = append(visited, c)
				return nil
			})
			if err != nil || len(visited) != n || n == 1 && visited[0].ID != id {
				t.Fatalf("visitor: count=%d err=%v", len(visited), err)
			}
			for _, scope := range []bool{false, true} {
				got, err := issueChildSelectedContentScope[domain.Comment](ctx, rows, "comment", []string{key}, scope)
				if err != nil || len(got) != n || !reflect.DeepEqual(got[key], visited) {
					t.Fatalf("scope=%t count=%d err=%v", scope, len(got), err)
				}
			}
			if counts != 3 || scans != 3*n {
				t.Fatalf("rows=%d counts=%d scans=%d", n, counts, scans)
			}
		}
		usable(t, read)
	})
	seedComments := func(t *testing.T, tx *sqlTx, variant string) string {
		t.Helper()
		if variant == "ancestor-cap" {
			for index := range 20 {
				id := fmt.Sprintf("chain-%02d", index)
				var parent *string
				if index < 19 {
					parent = new(fmt.Sprintf("chain-%02d", index+1))
				}
				parentID := ""
				if parent != nil {
					parentID = *parent
				}
				put(t, tx, workspace, "comment", issue, id, parentID, "", at, comment(id, parent))
			}
			return "chain-00"
		}
		if variant == "frontier-cap" || variant == "frontier-order" || variant == "frontier-error" {
			put(t, tx, workspace, "comment", issue, "root", "", "", at, comment("root", nil))
			for i, id := range []string{"z", "a", "b"} {
				put(t, tx, workspace, "comment", issue, id, "root", "", at.Add(time.Duration(i)*time.Second), comment(id, new("root")))
			}
			n := 2
			if variant == "frontier-cap" {
				n = 995
			}
			for i := range n {
				id := fmt.Sprintf("leaf-%04d", i)
				put(t, tx, workspace, "comment", issue, id, "z", "", at, comment(id, new("z")))
			}
			for _, id := range []string{"second", "first"} {
				put(t, tx, workspace, "comment", issue, id, "a", "", at, comment(id, new("a")))
			}
			var last any = comment("last", new("b"))
			if variant != "frontier-order" {
				last = []byte(`{"id":[]}`)
			}
			put(t, tx, workspace, "comment", issue, "last", "b", "", at, last)
			return "root"
		}
		if variant == "bfs-cap" {
			put(t, tx, workspace, "comment", issue, "root", "", "", at, comment("root", nil))
			for index := range 1002 {
				id := fmt.Sprintf("child-%04d", index)
				put(t, tx, workspace, "comment", issue, id, "root", "", at, comment(id, new("root")))
			}
			return "root"
		}
		if variant == "null" {
			put(t, tx, workspace, "comment", issue, "leaf", "unused", "", at, []byte("null"))
			return "leaf"
		}
		rootPhysical, rootID, midPhysical, midID, leafPhysical, leafID := "root", "root", "mid", "mid", "leaf", "leaf"
		if variant == "physical-json-ids" {
			rootPhysical, rootID, midPhysical, midID, leafPhysical, leafID = "root-physical", "root-json", "mid-physical", "mid-json", "leaf-physical", "leaf-json"
		}
		root, mid, leaf := comment(rootID, nil), comment(midID, &rootPhysical), comment(leafID, &midPhysical)
		if variant == "missing-parent" {
			leaf.ParentID = new("missing-parent")
		}
		if variant == "huge" {
			leaf.Body = large
		}
		var rootValue, midValue, leafValue any = root, mid, leaf
		if variant == "malformed-target" {
			leafValue = []byte(`{"id":`)
		}
		if variant == "malformed-parent" {
			midValue = []byte(`{"id":"mid","version":"bad"}`)
		}
		put(t, tx, workspace, "comment", issue, rootPhysical, "", "", at, rootValue)
		put(t, tx, workspace, "comment", issue, midPhysical, rootID, "", at, midValue)
		put(t, tx, workspace, "comment", issue, leafPhysical, midID, "", at, leafValue)
		siblingPhysical, sibling := "sibling", any(comment("sibling", &rootID))
		if variant == "duplicate-json-ids" {
			siblingPhysical = "sibling-a"
		}
		if variant == "malformed-reply" {
			sibling = []byte(`[]`)
		}
		put(t, tx, workspace, "comment", issue, siblingPhysical, rootID, "", at, sibling)
		if variant == "duplicate-json-ids" {
			second := comment("sibling", &rootID)
			second.Body = "Later duplicate must not replace the first occurrence"
			put(t, tx, workspace, "comment", issue, "sibling-b", rootID, "", at, second)
		}
		put(t, tx, workspace, "comment", issue, "grand", "sibling", "", at, comment("grand", new("sibling")))
		put(t, tx, workspace+"-foreign", "comment", issue, "foreign-only", "", "", at, comment("foreign", nil))
		put(t, tx, workspace, "comment", issue+"-foreign", "foreign-only", "", "", at, comment("foreign", nil))
		switch variant {
		case "empty-id":
			return ""
		case "missing":
			return "missing-only"
		case "foreign-id":
			return "foreign-only"
		case "root":
			return rootPhysical
		}
		return leafPhysical
	}
	seedNotifications := func(t *testing.T, tx *sqlTx, variant string) {
		t.Helper()
		notification := domain.Notification{ID: "notify-json", RecipientID: "recipient", Type: "issueComment", IssueID: "payload-issue",
			Actor: f.data.Viewer, GroupKey: "aggregation", OccurrenceCount: 7, LatestActorIDs: []string{"first", "first", "second"},
			Title: "Full title", Text: "Full notification body", CreatedAt: at, UpdatedAt: now.Add(-time.Hour)}
		if variant == "empty" || variant == "foreign-id" {
			put(t, tx, workspace+"-foreign", "notification", issue, "physical-a", "", "unread", at, notification)
			put(t, tx, workspace, "notification", issue+"-foreign", "physical-a", "", "unread", at, notification)
			return
		}
		if variant == "null" {
			put(t, tx, workspace, "notification", issue, "physical-a", "", "unread", at, []byte("null"))
			return
		}
		if variant == "huge" {
			notification.Text = large
		}
		put(t, tx, workspace, "notification", issue, "physical-a", "", "unread", at, notification)
		notification.Text, notification.UpdatedAt = "Second same-JSON-ID aggregate", now.Add(-5*time.Hour-59*time.Minute)
		put(t, tx, workspace, "notification", issue, "physical-b", "", "unread", at, notification)
		notification.ID, notification.ReadAt, notification.UpdatedAt = "notify-other", &now, now
		put(t, tx, workspace, "notification", issue, "physical-c", "", "unread", at.Add(time.Second), notification)
		notification.ID, notification.ReadAt, notification.UpdatedAt = "notify-future", nil, now.Add(time.Hour)
		put(t, tx, workspace, "notification", issue, "physical-d", "", "unread", at.Add(2*time.Second), notification)
		notification.ID, notification.UpdatedAt = "too-old", now.Add(-6*time.Hour-time.Minute)
		put(t, tx, workspace, "notification", issue, "old", "", "unread", at, notification)
		notification.ID, notification.UpdatedAt = "indexed-read", now
		put(t, tx, workspace, "notification", issue, "read", "", "read", at, notification)
		if variant == "typed-partial" || variant == "malformed" {
			raw := []byte(fmt.Sprintf(`{"id":"bad","updatedAt":%q,"occurrenceCount":"bad"}`, now.Format(time.RFC3339Nano)))
			if variant == "malformed" {
				raw = []byte(`{"updatedAt":`)
			}
			put(t, tx, workspace, "notification", issue, "last-bad", "", "unread", at.Add(time.Hour), raw)
		}
	}
	seedDeliveries := func(t *testing.T, tx *sqlTx, variant string) []domain.Notification {
		t.Helper()
		for index, row := range []struct{ resource, physical, parent string }{
			{"", "physical-b", "notify-json"}, {"nonempty-resource", "physical-a", "notify-json"},
			{"", "physical-c", "notify-other"}, {"", "orphan", ""},
		} {
			delivery := domain.NotificationDelivery{ID: fmt.Sprintf("delivery-json-%d", index), NotificationID: "payload-diverges",
				RecipientID: "recipient", Channel: "chat", Status: "pending", Attempts: 3, Error: "Complete delivery detail", CreatedAt: at, UpdatedAt: now, NextAttemptAt: &now}
			var value any = delivery
			if index == 0 {
				switch variant {
				case "huge":
					delivery.Error = large
					value = delivery
				case "null":
					value = []byte("null")
				case "malformed":
					value = []byte(`{"id":`)
				}
			}
			put(t, tx, workspace, "delivery", row.resource, row.physical, row.parent, "", at, value)
		}
		put(t, tx, workspace+"-foreign", "delivery", "", "foreign", "foreign-notification", "", at, domain.NotificationDelivery{ID: "foreign"})
		switch variant {
		case "empty":
			return nil
		case "empty-id":
			return []domain.Notification{{ID: ""}}
		case "foreign-id":
			return []domain.Notification{{ID: "foreign-notification"}}
		case "duplicate-ids":
			return []domain.Notification{{ID: "notify-json"}, {ID: "notify-json"}}
		case "over500":
			result := []domain.Notification{{ID: "notify-json"}}
			for index := range 499 {
				result = append(result, domain.Notification{ID: fmt.Sprintf("missing-%03d", index)})
			}
			return append(result, domain.Notification{ID: "notify-json"})
		}
		return []domain.Notification{{ID: "notify-json"}, {ID: "notify-other"}}
	}
	invoke := func(ctx context.Context, tx *sqlTx, read *issueMutationRows, kind, target string, notifications []domain.Notification) (any, error) {
		switch kind {
		case "comments":
			if read == nil {
				return loadDiscussionComment(ctx, tx, workspace, issue, target)
			}
			return read.loadDiscussionComment(ctx, issue, target)
		case "notifications":
			if read == nil {
				return f.activeDiscussionNotifications(ctx, tx, workspace, issue, nil)
			}
			return read.activeDiscussionNotifications(ctx, issue, nil)
		default:
			if read == nil {
				return issueNotificationDeliveries(ctx, tx, workspace, notifications)
			}
			return read.issueNotificationDeliveries(ctx, notifications)
		}
	}
	for _, test := range []struct {
		kind, variant string
		count         int
	}{
		{"comments", "frontier-cap", 1001}, {"comments", "frontier-order", 9}, {"comments", "frontier-error", -1},
		{"comments", "thread", 5}, {"comments", "root", 5}, {"comments", "missing-parent", 1},
		{"comments", "empty-id", 0}, {"comments", "missing", 0}, {"comments", "foreign-id", 0},
		{"comments", "physical-json-ids", 5}, {"comments", "duplicate-json-ids", 5},
		{"comments", "ancestor-cap", 17}, {"comments", "bfs-cap", 1001}, {"comments", "huge", 5},
		{"comments", "null", 1}, {"comments", "malformed-target", -1}, {"comments", "malformed-parent", -1}, {"comments", "malformed-reply", -1},
		{"notifications", "aggregates", 4}, {"notifications", "empty", 0}, {"notifications", "foreign-id", 0},
		{"notifications", "huge", 4}, {"notifications", "null", 0}, {"notifications", "typed-partial", -1}, {"notifications", "malformed", -1},
		{"deliveries", "notification-keys", 3}, {"deliveries", "empty", 0}, {"deliveries", "empty-id", 1}, {"deliveries", "foreign-id", 0},
		{"deliveries", "duplicate-ids", 2}, {"deliveries", "over500", 4}, {"deliveries", "huge", 3}, {"deliveries", "null", 3}, {"deliveries", "malformed", -1},
	} {
		t.Run(test.kind+"/"+test.variant, func(t *testing.T) {
			tx := begin(t)
			target, selected := "", []domain.Notification(nil)
			switch test.kind {
			case "comments":
				target = seedComments(t, tx, test.variant)
			case "notifications":
				seedNotifications(t, tx, test.variant)
			case "deliveries":
				selected = seedDeliveries(t, tx, test.variant)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			writes := 0
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				for _, verb := range []string{"INSERT", "UPDATE", "DELETE", "REPLACE"} {
					if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), verb+" ") {
						writes++
					}
				}
			})
			// A failed PostgreSQL statement aborts the transaction; the bounded
			// reader must meet the same rows, not the literal reader's abort.
			if f.dialect == "postgres" {
				if _, err := tx.ExecContext(t.Context(), `SAVEPOINT sw60_literal`); err != nil {
					t.Fatal(err)
				}
			}
			want, wantErr := invoke(ctx, tx, nil, test.kind, target, selected)
			if f.dialect == "postgres" && wantErr != nil {
				if _, err := tx.ExecContext(t.Context(), `ROLLBACK TO SAVEPOINT sw60_literal`); err != nil {
					t.Fatal(err)
				}
			}
			read := view.newIssueMutationRows(tx, workspace)
			defer read.Close()
			got, gotErr := invoke(ctx, tx, read, test.kind, target, selected)
			if f.dialect == "postgres" && gotErr != nil {
				// Restore the borrowed transaction for the usability check below.
				if _, err := tx.ExecContext(t.Context(), `ROLLBACK TO SAVEPOINT sw60_literal`); err != nil {
					t.Fatal(err)
				}
			}
			if reflect.TypeOf(wantErr) != reflect.TypeOf(gotErr) || wantErr != nil && wantErr.Error() != gotErr.Error() {
				t.Fatalf("literal/bounded discussion error differs: %T %v / %T %v", wantErr, wantErr, gotErr, gotErr)
			}
			// Both writer callers return on error before consuming partial values.
			if wantErr == nil && !reflect.DeepEqual(want, got) {
				t.Fatal("literal/bounded complete data or occurrence order differs")
			}
			if writes != 0 {
				t.Fatal("discussion preimage loading wrote to the borrowed transaction")
			}
			if (wantErr != nil) != (test.count < 0) {
				t.Fatal("fixture did not exercise its expected error", wantErr)
			}
			if test.count >= 0 {
				count := reflect.ValueOf(got).Len()
				if test.kind == "comments" {
					count = len(got.(map[string][]domain.Comment)[issue])
				} else if test.kind == "notifications" {
					count = len(got.(map[string][]domain.Notification)[issue])
				}
				if count != test.count || count > 0 && view.MetadataWorkUsedForTesting() == 0 {
					t.Fatal("selected discussion count or retained ownership differs", count, test.count)
				}
			}
			read.Close()
			read.Close()
			if view.MetadataWorkUsedForTesting() != 0 || view.WorkspaceMetadataDecodes() != 0 {
				t.Fatal("discussion rows leaked admission or decoded workspace metadata")
			}
			cleared := reflect.ValueOf(got)
			if cleared.Kind() == reflect.Map && cleared.Len() != 0 {
				t.Fatal("close retained a returned discussion map")
			}
			if cleared.Kind() == reflect.Slice {
				for index := 0; index < cleared.Len(); index++ {
					if !cleared.Index(index).IsZero() {
						t.Fatal("close retained a delivery backing value")
					}
				}
			}
			usable(t, tx)
		})
	}
	t.Run("composed-owner-lifetime", func(t *testing.T) {
		tx := begin(t)
		target := seedComments(t, tx, "thread")
		seedNotifications(t, tx, "aggregates")
		seedDeliveries(t, tx, "notification-keys")
		read := view.newIssueMutationRows(tx, workspace)
		defer read.Close()
		comments, err := read.loadDiscussionComment(t.Context(), issue, target)
		if err != nil {
			t.Fatal(err)
		}
		notifications, err := read.activeDiscussionNotifications(t.Context(), issue, nil)
		if err != nil {
			t.Fatal(err)
		}
		deliveries, err := read.issueNotificationDeliveries(t.Context(), notifications[issue])
		if err != nil || len(deliveries) != 3 {
			t.Fatal("delivery selection lost returned JSON notification keys", err)
		}
		aliases := []any{comments[issue], notifications[issue], deliveries}
		before, _ := json.Marshal([]any{comments, notifications, deliveries})
		held := view.MetadataWorkUsedForTesting()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		for _, kind := range []string{"comments", "notifications", "deliveries"} {
			if _, err := invoke(ctx, tx, read, kind, target, notifications[issue]); !errors.Is(err, context.Canceled) {
				t.Fatal("canceled discussion load succeeded", kind, err)
			}
		}
		after, _ := json.Marshal([]any{comments, notifications, deliveries})
		if !bytes.Equal(before, after) || view.MetadataWorkUsedForTesting() < held {
			t.Fatal("cancellation released still-used discussion preimages")
		}
		budget, limit := view.metadataResidency.work, view.metadataResidency.work.limit
		budget.limit = view.MetadataWorkUsedForTesting() + 1
		_, err = read.loadDiscussionComment(t.Context(), issue, target)
		budget.limit = limit
		if !errors.Is(err, ErrMetadataWorkBudget) {
			t.Fatal("later load escaped exhausted admission", err)
		}
		after, _ = json.Marshal([]any{comments, notifications, deliveries})
		if !bytes.Equal(before, after) {
			t.Fatal("failed admission cleared prior discussion results")
		}
		delete(comments, issue)
		notifications[issue] = nil
		read.Close()
		if len(comments) != 0 || len(notifications) != 0 || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("explicit close retained discussion maps or work")
		}
		for _, alias := range aliases {
			values := reflect.ValueOf(alias)
			for index := 0; index < values.Len(); index++ {
				if !values.Index(index).IsZero() {
					t.Fatal("explicit close retained a returned slice backing value")
				}
			}
		}
		for _, kind := range []string{"comments", "notifications", "deliveries"} {
			if _, err := invoke(t.Context(), tx, read, kind, target, nil); !errors.Is(err, errMetadataLogicalClosed) {
				t.Fatal("closed owner accepted discussion load", kind, err)
			}
		}
		usable(t, tx)
	})
	for _, kind := range []string{"comments", "notifications", "deliveries"} {
		t.Run("admission/"+kind, func(t *testing.T) {
			tx := begin(t)
			target, selected := "", []domain.Notification(nil)
			switch kind {
			case "comments":
				target = seedComments(t, tx, "huge")
			case "notifications":
				seedNotifications(t, tx, "huge")
			case "deliveries":
				selected = seedDeliveries(t, tx, "huge")
			}
			budget, limit := view.metadataResidency.work, view.metadataResidency.work.limit
			defer func() { budget.limit = limit }()
			for _, ceiling := range []int{1, 256 << 10} {
				budget.limit = ceiling
				read := view.newIssueMutationRows(tx, workspace)
				_, err := invoke(t.Context(), tx, read, kind, target, selected)
				read.Close()
				if !errors.Is(err, ErrMetadataWorkBudget) || view.MetadataWorkUsedForTesting() != 0 {
					t.Fatal("discussion admission boundary escaped or leaked", ceiling, err)
				}
				usable(t, tx)
			}
		})
	}
	if f.dialect != "sqlite" {
		t.Run("subscription-lookup", func(t *testing.T) {
			checkIssueCommentSubscriptionPlan(t, f)
		})
	}
}

func TestCommentSubscriptionLocksInKeyOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "postgres" {
		t.Skip("PostgreSQL expression index")
	}
	ws := f.data.Workspace.URLKey
	ctx := t.Context()
	for i, id := range []string{"z", "a"} {
		raw := []byte(fmt.Sprintf(`{"id":%q,"commentId":"root","issueId":"issue","userId":%q}`, id, id))
		if _, err := f.db.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'threadSubscriptions',?,?,?)`, ws, id, i, raw); err != nil {
			t.Fatal(err)
		}
	}
	row := func(id string) rowLock {
		return rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='threadSubscriptions' AND record_key=?", []any{ws, id}}
	}
	requireLockOrder(t, f, row("a"), row("z"), func() error {
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return lockRows(ctx, tx, f.commentSubscriptionQuery()+" FOR UPDATE", ws, "root")
	})
}

func TestDiscussionFrontierMySQLCollations(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("MySQL parent column collations")
	}
	// This name prefix is one CI may create databases for.
	config := preparationDatabase(t)
	database, err := url.Parse(config.URL)
	if err != nil {
		t.Fatal("invalid scratch database URL")
	}
	for _, interpolate := range []string{"true", "false"} {
		params := database.Query()
		params.Set("interpolateParams", interpolate)
		database.RawQuery = params.Encode()
		repo, err := OpenDatabase(DatabaseConfig{Driver: config.Driver, URL: database.String(), MaxOpenConns: 4})
		if err != nil {
			t.Fatal(err)
		}
		for _, collation := range []string{"utf8mb4_unicode_ci", "latin1_swedish_ci"} {
			t.Run(collation+"/interpolate="+interpolate, func(t *testing.T) {
				ctx := t.Context()
				charset, _, _ := strings.Cut(collation, "_")
				if _, err := repo.db.ExecContext(ctx, "ALTER TABLE workspace_content_records MODIFY parent_id VARCHAR(191) CHARACTER SET "+charset+" COLLATE "+collation+" NOT NULL DEFAULT ''"); err != nil {
					t.Fatal(err)
				}
				tx, err := repo.db.BeginTx(ctx, repo.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := tx.ExecContext(ctx, "SET NAMES utf8mb4 COLLATE utf8mb4_0900_ai_ci"); err != nil {
					t.Fatal(err)
				}
				const ws, issue = "discussion", "thread"
				// Parent comparisons fold case. The grandchild of b precedes
				// the grandchild of a even though its own timestamp is later.
				for i, pair := range [][2]string{{"root", ""}, {"b", "root"}, {"a", "root"}, {"ga", "A"}, {"gb", "B"}} {
					c := domain.Comment{ID: pair[0], Body: pair[0]}
					if pair[1] != "" {
						c.ParentID = &pair[1]
					}
					body, err := json.Marshal(c)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,parent_id,created_at,data) VALUES (?,'comment',?,?,?,?,?)", ws, issue, c.ID, pair[1], fmt.Sprint(i), body); err != nil {
						t.Fatal(err)
					}
				}
				var connection, column string
				if err := tx.QueryRowContext(ctx, "SELECT @@collation_connection,COLLATION(parent_id) FROM workspace_content_records WHERE workspace_key=? LIMIT 1", ws).Scan(&connection, &column); err != nil || connection != "utf8mb4_0900_ai_ci" || column != collation {
					t.Fatalf("connection=%s column=%s err=%v", connection, column, err)
				}
				want, err := loadDiscussionComment(ctx, tx, ws, issue, "root")
				if err != nil || len(want[issue]) != 5 || want[issue][3].ID != "gb" {
					t.Fatalf("point reads: rows=%d err=%v", len(want[issue]), err)
				}
				var statements []string
				var bindings [][]any
				probe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, a []any) {
					if strings.Contains(q, "AS queue_pos") {
						statements = append(statements, q)
						bindings = append(bindings, slices.Clone(a))
					}
				})
				read := repo.newIssueMutationRows(tx, ws)
				defer read.Close()
				got, err := read.loadDiscussionComment(probe, issue, "root")
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("grouped thread differs from point reads: rows=%d err=%v", len(got[issue]), err)
				}
				if len(statements) < 2 || !strings.Contains(statements[0], "discussion_selection") || !strings.Contains(statements[1], "THEN resource_id ELSE NULL END") {
					t.Fatalf("expected grouped count and header, got %d grouped statements", len(statements))
				}
				for i, q := range statements {
					var plan string
					if err := tx.QueryRowContext(ctx, "EXPLAIN FORMAT=JSON "+q, bindings[i]...).Scan(&plan); err != nil {
						t.Fatal(err)
					}
					compact := strings.Join(strings.Fields(plan), "")
					if strings.Count(q, "parent_id=?") != 2 || strings.Count(compact, `"key":"content_parent_idx"`) != 2 || strings.Count(compact, `"used_key_parts":["workspace_key","kind","parent_id"`) != 2 {
						t.Fatalf("expected two scalar parent seeks for statement %d: %s", i, plan)
					}
					t.Logf("EXPLAIN statement %d: two content_parent_idx seeks by workspace_key,kind,parent_id", i)
				}
			})
		}
		repo.Close()
	}
}
