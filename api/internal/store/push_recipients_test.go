package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Replay the statement against unchanged subscriptions to count the rows and
// bytes crossing the driver boundary, including rows discarded by the callback.
func TestDiscussionPushRecipients(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0]
	f.SeedAgentBudgetMembersForTesting(t, f.ws, f.data.Workspace.ID, 299)
	if report, err := f.RepairRecordJournalPass(t.Context()); err != nil || len(report.Incomplete) != 0 {
		t.Fatalf("member journal: %v", err)
	}
	f.watcher = f.ws + "-member0"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "discussion devices"), f.ws, "test.devices", "", nil, func(data *domain.Bootstrap) error {
		pref := defaultNotificationPreferences(f.watcher)
		pref.Desktop.Enabled = true
		data.NotificationPreferences[f.watcher] = pref
		data.PushSubscriptions = nil
		for i := range 300 {
			user := f.actor.ID
			if i < 299 {
				user = fmt.Sprintf("%s-member%d", f.ws, i)
				if !slices.ContainsFunc(data.Users, func(u domain.User) bool { return u.ID == user }) {
					data.Users = append(data.Users, domain.User{ID: user, Name: user, Active: true})
				}
			}
			for j := range 3 {
				id := fmt.Sprintf("device_%03d_%d", i, j)
				data.PushSubscriptions = append(data.PushSubscriptions, domain.PushSubscription{
					ID: id, UserID: user, Enabled: j != 0, Endpoint: "https://example.test/" + id, UserAgent: strings.Repeat("x", 128),
				})
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var total, wantBytes int
	keys, values := bindBootstrapRecordKeys("record_key", []string{"device_000_0", "device_000_1", "device_000_2"}, f.dialect == "sqlite")
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*), SUM(CASE WHEN "+keys+" THEN "+f.visibilityLength("data")+" ELSE 0 END) FROM workspace_metadata_records WHERE workspace_key=? AND field='pushSubscriptions'",
		append(values, f.ws)...).Scan(&total, &wantBytes); err != nil || total != 900 || wantBytes == 0 {
		t.Fatalf("fixture rows=%d recipient bytes=%d err=%v", total, wantBytes, err)
	}
	var query string
	var args []any
	ctx := WithSQLStatementArgsObserverForTesting(scaleResourceOutputContext(t), func(q string, values []any) {
		if strings.HasPrefix(q, "SELECT field,record_key,data FROM workspace_metadata_records") && strings.Contains(q, "field='pushSubscriptions'") {
			if query != "" {
				t.Error("repeated subscription read")
			}
			query, args = q, slices.Clone(values)
		}
	})
	// A peer replaces the subscriber after admission and before the issue lock.
	ctx = f.admit(t, ContextWithActor(ctx, f.actor), DiscussionWrite{IssueID: issue.ID})
	issue.SubscriberIDs = []string{f.actor.ID, f.watcher}
	issue.Version++
	if err := f.ImportIssues(t.Context(), f.ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	op := f.operations(issue)[0]
	err := f.view.MutateIssueCommentCreation(ctx, f.ws, issue.ID, *op.input, op.payload, func(data *domain.Bootstrap) error {
		if len(data.PushSubscriptions) != 3 || slices.ContainsFunc(data.PushSubscriptions, func(s domain.PushSubscription) bool { return s.UserID != f.watcher }) {
			return fmt.Errorf("expected the subscriber's three devices, got %d", len(data.PushSubscriptions))
		}
		return op.edit(data, data.Issues[0])
	})
	if err != nil {
		t.Fatal(err)
	}
	if query == "" {
		t.Fatal("missing subscription query")
	}
	rows, err := f.db.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var count, bytes int
	for rows.Next() {
		var field, key string
		var raw []byte
		if err := rows.Scan(&field, &key, &raw); err != nil {
			t.Fatal(err)
		}
		count++
		bytes += len(raw)
	}
	if err := rows.Err(); err != nil || count != 3 || bytes != wantBytes {
		t.Fatalf("read %d rows, %d bytes, want 3 rows, %d bytes: %v", count, bytes, wantBytes, err)
	}
	if f.dialect == "postgres" {
		if !strings.Contains(query, "CASE WHEN POSITION(") {
			t.Error("expected a byte check before decoding subscription JSON")
		}
		where, bindings, err := f.pushRecipientPredicate([]string{"reader"})
		if err != nil {
			t.Fatal(err)
		}
		// Only the escaped user ID matches, even though the other device contains the literal ID.
		const devices = `SELECT string_agg(id, ',') FROM (VALUES
			('pushSubscriptions','escaped',?::bytea), ('pushSubscriptions','other',?::bytea)) AS d(field,id,data) WHERE `
		args := []any{[]byte(`{"userId":"\u0072eader"}`), []byte(`{"userId":"other","userAgent":"reader"}`)}
		var matched string
		if err := f.db.QueryRowContext(t.Context(), devices+where, append(args, bindings...)...).Scan(&matched); err != nil || matched != "escaped" {
			t.Fatalf("matching devices = %q, want escaped: %v", matched, err)
		}
	}
}

func TestPulsePushRecipients(t *testing.T) {
	f, view, ws, actor, _ := settingsFenceFixture(t)
	silent := f.data.Viewer.ID
	candidates := []PulseSummaryCandidate{{UserID: silent}, {UserID: actor.ID, Notification: &domain.Notification{}}}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "summary devices"), ws, "test.devices", "", nil, func(data *domain.Bootstrap) error {
		data.PushSubscriptions = []domain.PushSubscription{
			{ID: "silent", UserID: silent, Enabled: true},
			{ID: "active", UserID: actor.ID, Enabled: true},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var query string
	var args []any
	ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, values []any) {
		if strings.Contains(q, "field='notificationPreferences' AND") && strings.Contains(q, "field='pushSubscriptions'") {
			query, args = q, slices.Clone(values)
		}
	})
	w := pulseSummaryWork{store: view, ctx: ctx}
	defer w.close()
	a := newSmallRecordAttempt(view, tx, nil, ws, copyStamp{workspaceID: f.data.Workspace.ID}, nil)
	inputs, err := w.lockPulseInputs(a, nil, candidates)
	if err != nil || !inputs.push[actor.ID] || len(inputs.push) != 1 || query == "" {
		t.Fatalf("push recipients=%d, observed read=%t: %v", len(inputs.push), query != "", err)
	}
	rows, err := tx.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var field string
		var stringKey string
		var body, first, second any
		if err := rows.Scan(&field, &stringKey, &body, &first, &second); err != nil {
			t.Fatal(err)
		}
		if field == "pushSubscriptions" && stringKey != "active" {
			t.Error("read a device for a cursor-only candidate")
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
