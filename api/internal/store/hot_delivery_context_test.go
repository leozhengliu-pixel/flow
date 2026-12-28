package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestCurrentNotificationMailClaimsByID(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, now := f.data.Workspace.URLKey, time.Now().UTC().Truncate(time.Second)
	first := domain.NotificationDelivery{ID: "first", NotificationID: "notice", RecipientID: f.data.Viewer.ID, Channel: "email", Status: "delivering", CreatedAt: now, UpdatedAt: now}
	second := first
	second.ID, second.UpdatedAt = "second", now.Add(time.Second)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.mail_claims", "", nil, func(data *domain.Bootstrap) error {
		data.Notifications = append(data.Notifications, domain.Notification{ID: "notice", RecipientID: first.RecipientID, Type: "mention", CreatedAt: now, UpdatedAt: now})
		data.NotificationDeliveries = append(data.NotificationDeliveries, first, second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	second.UpdatedAt = first.UpdatedAt
	for _, claims := range [][]domain.NotificationDelivery{{first}, {second, first}} {
		var query string
		ctx := WithSQLStatementObserver(WithDeliveryWorkspace(t.Context(), f.data.Workspace.ID), func(q string) { query = q })
		live, err := f.CurrentNotificationMailClaims(ctx, workspace, claims)
		if err != nil || !reflect.DeepEqual(live, []string{first.ID}) {
			t.Fatalf("expected only the current first claim, got %v, %v", live, err)
		}
		if !strings.Contains(query, "d.id IN ("+placeholders(len(claims))+")") {
			t.Errorf("expected a delivery ID filter for %d claims", len(claims))
		}
	}
}

func TestScaleHotDeliveryContextSourceAndCountBound(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	now := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Minute), now.Add(time.Hour)
	issueID := idgen.New("issue_")
	held := 0
	for _, count := range []int{100, 1000} {
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.hot_delivery_seed", "", nil, func(data *domain.Bootstrap) error {
			data.Users = []domain.User{f.data.Viewer}
			data.Users[0].Email = "installed-recipient@example.test"
			data.WorkspaceSettings.HIPAACompliance = true
			data.Reviews = []domain.CodeReview{{ID: "delivery-review", SlugID: "delivery-review-slug", Title: "Installed review\x00title", Description: strings.Repeat("review body ", 100000)}}
			data.Projects = nil
			for index := range count {
				id := fmt.Sprintf("delivery-unrelated-%04d", index)
				data.Users = append(data.Users, domain.User{ID: id, Email: id + "@example.test", AvatarURL: strings.Repeat("unused", 100)})
				data.Reviews = append(data.Reviews, domain.CodeReview{ID: id, Title: "Unused", Description: strings.Repeat("unused", 100)})
				data.Projects = append(data.Projects, domain.Project{ID: id, Description: strings.Repeat("unused", 500)})
			}
			data.Issues = []domain.Issue{{ID: issueID, Identifier: "DEL-1", Team: data.Teams[0], State: data.States[0], Creator: data.Viewer, Title: "Native issue title", Description: strings.Repeat("issue body ", 100000), CreatedAt: now, UpdatedAt: now}}
			actor := domain.User{DisplayName: "Flow actor", AvatarURL: "https://example.test/avatar.png", BuiltinAgent: true}
			data.Notifications = []domain.Notification{
				{ID: "delivery-notification-title", RecipientID: data.Viewer.ID, Type: "pulse", Title: "Self title", Text: "Self text", Actor: actor, CreatedAt: now, UpdatedAt: now},
				{ID: "delivery-notification-review", RecipientID: data.Viewer.ID, ReviewID: "delivery-review-slug", Actor: actor, CreatedAt: now, UpdatedAt: now},
				{ID: "delivery-notification-issue", RecipientID: data.Viewer.ID, Type: "mention", IssueID: issueID, Actor: actor, CreatedAt: now, UpdatedAt: now},
			}
			data.NotificationDeliveries = nil
			for index, notification := range data.Notifications {
				data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: fmt.Sprintf("delivery-context-%d", index), NotificationID: notification.ID, RecipientID: data.Viewer.ID, Channel: "email", Status: "pending", CreatedAt: now, UpdatedAt: now})
			}
			data.NotificationDeliveries = append(data.NotificationDeliveries,
				domain.NotificationDelivery{ID: "delivery-context-missing", NotificationID: "missing", RecipientID: data.Viewer.ID, Channel: "email", Status: "pending", CreatedAt: now, UpdatedAt: now},
				domain.NotificationDelivery{ID: "delivery-context-recipient", NotificationID: data.Notifications[0].ID, RecipientID: "missing", Channel: "email", Status: "pending", CreatedAt: now, UpdatedAt: now},
			)
			payload, _ := json.Marshal(strings.Repeat("unused payload ", 50000))
			data.IntegrationDeliveries = []domain.IntegrationDelivery{
				{ID: "z-pending", Status: "pending", Payload: payload},
				{ID: "a-due", Status: "failed", NextAttemptAt: &past},
				{ID: "future", Status: "failed", NextAttemptAt: &future},
				{ID: "limited", Status: "pending", Attempts: 8},
				{ID: "no-backoff", Status: "failed"},
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		var want domain.Bootstrap
		if err := f.withColdMetadataRead(t.Context(), func(ctx context.Context, facade *SQLiteStore) error {
			var err error
			want, err = facade.NotificationDeliverySnapshot(ctx, workspace, pendingDeliverySelection, now)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		read, err := view.BeginNotificationDeliveryContextRead(t.Context(), workspace, pendingDeliverySelection, now)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(scaleDeliveryConsumed(read.Data), scaleDeliveryConsumed(want)) {
			t.Fatalf("rendering inputs differ: got=%#v want=%#v", scaleDeliveryConsumed(read.Data), scaleDeliveryConsumed(want))
		}
		if count == 100 {
			held = view.metadataResidency.work.used
		} else if view.metadataResidency.work.used != held {
			t.Fatalf("100->1000 unrelated records grew work: %d->%d", held, view.metadataResidency.work.used)
		}
		t.Logf("unrelated=%d retained_delivery_context_bytes=%d", count, view.metadataResidency.work.used)
		read.Close()
		metadata, _ := f.WorkspaceMetadataFields(workspace, "integrationDeliveries")
		var expected []string
		for _, item := range metadata.IntegrationDeliveries {
			if item.Attempts < 8 && (item.Status == "pending" || item.Status == "failed" && item.NextAttemptAt != nil && !item.NextAttemptAt.After(now)) {
				expected = append(expected, item.ID)
			}
		}
		var selected []string
		if err := view.DueIntegrationDeliveryIDs(t.Context(), workspace, now, func(id string) error {
			selected = append(selected, id)
			return nil
		}); err != nil || !reflect.DeepEqual(selected, expected) || !reflect.DeepEqual(selected, []string{"z-pending", "a-due"}) {
			t.Fatalf("installed integration order=%v error=%v", selected, err)
		}
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		if read, err := view.BeginNotificationDeliveryContextRead(cancelled, workspace, pendingDeliverySelection, now); read != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled context=%v error=%v", read, err)
		}
		if view.WorkspaceMetadataDecodes() != 0 || view.metadataResidency.work.used != 0 {
			t.Fatal("delivery context decoded full metadata or leaked work")
		}
		if count == 1000 {
			if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(t.Context(), "peer delivery fixture"), "users", "reviews", "workspaceSettings"), workspace, "scale_p21.hot_delivery_peer", "", nil, func(data *domain.Bootstrap) error {
				data.Users[0].Email = "canonical-recipient@example.test"
				data.Reviews[0].Title = "Canonical review"
				data.WorkspaceSettings.HIPAACompliance = false
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			read, err := view.BeginNotificationDeliveryContextRead(t.Context(), workspace, pendingDeliverySelection, now)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(scaleDeliveryConsumed(read.Data), scaleDeliveryConsumed(want)) {
				t.Fatal("rendering silently switched the installed M to canonical rows")
			}
			read.Close()
		}
		view.releaseMetadataLogicalSources()
	}
}

func scaleDeliveryConsumed(data domain.Bootstrap) []any {
	result := []any{data.WorkspaceSettings.HIPAACompliance, data.NotificationDeliveries}
	for _, delivery := range data.NotificationDeliveries {
		row := []any{delivery.ID, "", ""}
		for _, user := range data.Users {
			if user.ID == delivery.RecipientID {
				row[1] = user.Email
				break
			}
		}
		for _, notification := range data.Notifications {
			if notification.ID != delivery.NotificationID {
				continue
			}
			actor := notification.Actor
			row[2] = []any{notification.ID, notification.Type, notification.IssueID, notification.ReviewID, notification.Title, notification.Text, actor.ID, actor.Name, actor.DisplayName, actor.Email, actor.AvatarURL, actor.App, actor.BuiltinAgent}
			for _, issue := range data.Issues {
				if notification.IssueID != "" && issue.ID == notification.IssueID {
					row = append(row, []any{issue.ID, issue.Identifier, issue.Title})
					break
				}
			}
			for _, review := range data.Reviews {
				if notification.ReviewID != "" && (review.ID == notification.ReviewID || review.SlugID == notification.ReviewID) {
					row = append(row, []any{review.ID, review.SlugID, review.Title})
					break
				}
			}
			break
		}
		result = append(result, row)
	}
	return result
}

func TestScaleHotDeliveryMutationAdmissionAndRollback(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, now := f.data.Workspace.URLKey, time.Now().UTC()
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "scale_p21.hot_delivery_writer", "", nil, func(data *domain.Bootstrap) error {
		data.NotificationDeliveries = []domain.NotificationDelivery{{ID: "delivery-native-write", RecipientID: data.Viewer.ID, Channel: "email", Status: "pending", CreatedAt: now, UpdatedAt: now}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	stored := func() string {
		t.Helper()
		var raw []byte
		if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND id='delivery-native-write'`, workspace).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	before, rejected := stored(), errors.New("reject delivery")
	if err := view.MutateNotificationDelivery(t.Context(), workspace, "delivery-native-write", func(item *domain.NotificationDelivery) error { item.Status = "delivered"; return rejected }); !errors.Is(err, rejected) || stored() != before {
		t.Fatal("delivery callback error did not roll back", err)
	}
	// Delivery errors are shortened before encoding. Use an untrimmed field
	// to check that an oversized callback still rolls back the whole row.
	large := "start:" + strings.Repeat("<", 12<<20)
	if err := view.MutateNotificationDelivery(t.Context(), workspace, "delivery-native-write", func(item *domain.NotificationDelivery) error {
		item.NotificationID = large
		return nil
	}); !errors.Is(err, ErrMetadataWorkBudget) || stored() != before {
		t.Fatal("growing callback escaped encoding admission", err)
	}
	var want, got domain.NotificationDelivery
	if err := json.Unmarshal([]byte(before), &want); err != nil {
		t.Fatal(err)
	}
	want.Error = large[:192]
	if err := view.MutateNotificationDelivery(t.Context(), workspace, "delivery-native-write", func(item *domain.NotificationDelivery) error {
		item.Error = large
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(stored()), &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("expected only the 192-byte delivery error prefix to change, got %d error bytes: %v", len(got.Error), err)
	}
	for _, key := range []string{workspace, workspace + "-foreign"} {
		id := "delivery-native-write"
		if key == workspace {
			id = "missing"
		}
		if err := view.MutateNotificationDelivery(t.Context(), key, id, func(*domain.NotificationDelivery) error { t.Fatal("missing/foreign callback ran"); return nil }); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("missing delivery changed semantics", err)
		}
	}
	if err := view.MutateNotificationDelivery(t.Context(), workspace, "delivery-native-write", func(item *domain.NotificationDelivery) error {
		item.Status, item.Attempts, item.DeliveredAt, item.UpdatedAt = "delivered", item.Attempts+1, &now, now
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var updated domain.NotificationDelivery
	if err := json.Unmarshal([]byte(stored()), &updated); err != nil || updated.Status != "delivered" || updated.Attempts != 1 || updated.DeliveredAt == nil {
		t.Fatal("delivery update did not preserve native writer", err, updated)
	}
	if view.metadataResidency.work.used != 0 || view.WorkspaceMetadataDecodes() != 0 {
		t.Fatal("native delivery mutation leaked work or decoded full metadata")
	}
}

func TestMailDisplayPageOverflow(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	const table, where = "workspace_content_records", "workspace_key=? AND kind='notification'"
	const width = 768
	fields := []string{"id", "text"}
	ids := make([]string, 100)
	for i := range ids {
		// Delivery order differs from key order. Each display costs 32 KiB.
		id := fmt.Sprintf("notice-%03d", len(ids)-i)
		ids[i] = id
		raw, err := json.Marshal(domain.Notification{ID: id, Text: strings.Repeat("x", width-len(id))})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(t.Context(), "INSERT INTO workspace_content_records(workspace_key,kind,resource_id,id,created_at,data) VALUES(?,'notification','',?,'',?)", ws, id, raw); err != nil {
			t.Fatal(err)
		}
	}
	ctx := WithDeliveryWorkspace(t.Context(), f.data.Workspace.ID)
	read := func(ctx context.Context, page map[string]mailDisplay) [][]string {
		t.Helper()
		owner := &ResourceRead{store: f.SQLiteStore}
		defer owner.Close()
		var result [][]string
		for _, id := range ids {
			row, err := f.deliveryDisplayColumns(ctx, owner, ws, table, where+" AND id=?", id, fields, page)
			if err != nil {
				t.Fatal(err)
			}
			result = append(result, row)
		}
		return result
	}
	want := read(ctx, nil)
	var points []string
	statements := 0
	observed := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.Contains(q, "FROM "+table) {
			statements++
			if strings.Contains(q, " AND id=?") && strings.Contains(q, "LENGTH(") {
				points = append(points, args[1].(string))
			}
		}
	})
	room := int64(mailDisplayScratch)
	page := f.mailDisplayPage(observed, ws, table, where, ids, fields, &room)
	got := read(observed, page)
	if !reflect.DeepEqual(got, want) || room != 0 || len(page) != 96 || statements != 10 || !reflect.DeepEqual(points, ids[96:]) {
		t.Fatalf("same values=%v room=%d admitted=%d statements=%d point reads=%v", reflect.DeepEqual(got, want), room, len(page), statements, points)
	}
}
