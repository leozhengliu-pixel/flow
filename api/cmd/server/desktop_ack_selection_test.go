package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func desktopAckRequest(t *testing.T, ctx context.Context, f scalePlatformFixture, handler http.Handler, client *http.Client, ids []string) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(map[string][]string{"notificationIds": ids})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, f.host.URL+"/api/desktop-notifications/ack", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	for _, cookie := range client.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

func TestDesktopAcknowledgementReadsOnlySelectedRows(t *testing.T) {
	const includeLarge = false
	for _, size := range []int{300, 5000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			if size == 5000 && !includeLarge {
				t.Skip("large workspace measurement")
			}
			f := notificationsSetup(t)
			if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}
			ws, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
			now := time.Now().UTC()
			err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "desktop.seed", "", nil, func(data *domain.Bootstrap) error {
				if data.Comments == nil {
					data.Comments = map[string][]domain.Comment{}
				}
				if data.Activities == nil {
					data.Activities = map[string][]domain.ActivityEvent{}
				}
				for i := range size {
					id := fmt.Sprintf("ack-%d", i)
					data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("ACK-%d", i+1), Number: 10000 + i, Team: data.Teams[0], Title: id, CreatedAt: now, UpdatedAt: now})
					data.Comments[id] = []domain.Comment{{ID: "comment-" + id, Body: id, CreatedAt: now}}
					data.Activities[id] = []domain.ActivityEvent{{ID: "activity-" + id, Type: "created", CreatedAt: now}}
					data.Notifications = append(data.Notifications, domain.Notification{ID: "notice-" + id, IssueID: id, RecipientID: viewer, CreatedAt: now, UpdatedAt: now})
					data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery-" + id, NotificationID: "notice-" + id, RecipientID: viewer, Channel: "desktop", Status: "pending", CreatedAt: now, UpdatedAt: now})
				}
				data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "ack-selected", NotificationID: "selected", RecipientID: viewer, Channel: "desktop", Status: "pending", CreatedAt: now, UpdatedAt: now})
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			type predicate struct {
				query string
				args  []any
			}
			var elapsed, waits []time.Duration
			var counts, rowCounts []int
			for range 5 {
				var mu sync.Mutex
				var reads []predicate
				issueRead := false
				statements := 0
				ctx, admission := store.WithInteractiveWrite(t.Context(), time.Time{}, f.repository)
				ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
					mu.Lock()
					defer mu.Unlock()
					statements++
					q = strings.Join(strings.Fields(q), " ")
					if !strings.HasPrefix(q, "SELECT ") {
						return
					}
					if strings.Contains(q, " FROM issue_records ") {
						issueRead = true
						// One unrestricted projection covers every later issue batch.
						if strings.HasSuffix(q, " FROM issue_records WHERE workspace_key=?") {
							reads = append(reads, predicate{"SELECT 'issue','',id FROM issue_records WHERE workspace_key=?", []any{ws}})
						}
					}
					start := strings.Index(q, " FROM workspace_content_records ")
					if start < 0 {
						return
					}
					// Replay the same predicates as key projections after the timed request.
					// The fixture has no concurrent writer and acknowledgements preserve keys.
					tail, _, _ := strings.Cut(q[start:], " FOR UPDATE")
					if strings.Contains(tail, " UNION ") || strings.Contains(tail, " JOIN ") || strings.Contains(q[:start], "SELECT (SELECT") {
						t.Error("unexpected compound content read")
						return
					}
					reads = append(reads, predicate{"SELECT kind,resource_id,id" + tail, slices.Clone(args[strings.Count(q[:start], "?"):])})
				})
				start := time.Now()
				w := desktopAckRequest(t, ctx, f.scalePlatformFixture, f.host.Config.Handler, f.admin, []string{"selected"})
				elapsed = append(elapsed, time.Since(start))
				waited, _ := admission.LockWait()
				waits = append(waits, waited)
				if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
					t.Fatalf("ack status %d", w.Code)
				}
				mu.Lock()
				counts = append(counts, statements)
				observed := slices.Clone(reads)
				issues := issueRead
				mu.Unlock()
				keys := map[[3]string]bool{}
				for _, p := range observed {
					rows, err := f.reader.sqlDB(t).QueryContext(t.Context(), pinnedRequestRebind(f.reader.config.Driver, p.query), p.args...)
					if err != nil {
						t.Fatal(err)
					}
					for rows.Next() {
						var key [3]string
						if err := rows.Scan(&key[0], &key[1], &key[2]); err != nil {
							rows.Close()
							t.Fatal(err)
						}
						keys[key] = true
					}
					rows.Close()
					if err := rows.Err(); err != nil {
						t.Fatal(err)
					}
				}
				rowCounts = append(rowCounts, len(keys))
				if issues || !keys[[3]string{"delivery", "", "ack-selected"}] || len(keys) != 1 {
					t.Errorf("ack read or locked %d distinct issue/content rows, want only the selected delivery", len(keys))
				}
			}
			slices.Sort(elapsed)
			slices.Sort(waits)
			slices.Sort(counts)
			slices.Sort(rowCounts)
			t.Logf("%s issues=%d median of 5: statements=%d distinct issue/content rows=%d writeMu wait=%s wall=%s", f.reader.config.Driver, size, counts[2], rowCounts[2], waits[2], elapsed[2])
		})
	}
}
