package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"

	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

// Set to 5000 for the larger run. Each unrelated issue owns one comment.
// Before scoping, expect N distinct issues and N comments per request, all
// locked on MySQL and PostgreSQL. SQLite has no FOR UPDATE. After scoping
// both counts must be zero on every request, irrespective of elapsed time.
const singleRecordIssueCount = 300

type singleRecordSample struct {
	wall                                           time.Duration
	issueSQL, contentSQL, otherSQL                 int
	issues, comments, lockedIssues, lockedComments int
}

// The observer sees SQL and bindings, not result sets. Count the verified
// fixture rows covered by collection reads and replacement locks once even
// when the writer then compares the same rows in batches.
func (sample *singleRecordSample) observe(query string, args []any) {
	lock := strings.Contains(query, "FOR UPDATE")
	switch {
	case strings.Contains(query, " issue_records "):
		sample.issueSQL++
		if strings.Contains(query, "LEFT JOIN issue_records i ON i.workspace_key=?") ||
			strings.Contains(query, "FROM issue_records ") && strings.Contains(query, "WHERE workspace_key=? ORDER BY") {
			sample.issues = singleRecordIssueCount
			if lock {
				sample.lockedIssues = sample.issues
			}
		}
	case strings.Contains(query, " workspace_content_records "):
		sample.contentSQL++
		if !strings.Contains(query, "FROM workspace_content_records ") || !slices.Contains(args, any("comment")) {
			return
		}
		if strings.Contains(query, "WHERE workspace_key=? AND kind=? ORDER BY") ||
			strings.Contains(query, "WHERE workspace_key=? AND kind IN (") && !strings.Contains(query, " AND resource_id") {
			sample.comments = singleRecordIssueCount
			if lock {
				sample.lockedComments = sample.comments
			}
		}
	default:
		sample.otherSQL++
	}
}

func TestSingleRecordActionsSkipUnrelatedIssues(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			key := f.data.Workspace.URLKey
			doc, project, initiative, delivery := idgen.New("doc_"), idgen.New("project_"), idgen.New("initiative_"), idgen.New("delivery_")
			now := time.Now().UTC()
			seed := func(data *domain.Bootstrap) error {
				team := data.Teams[0]
				data.Documents = append(data.Documents, domain.Document{ID: doc, Title: "Notes", Creator: data.Viewer, TeamIDs: []string{team.ID}})
				data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Plan", TeamIDs: []string{team.ID}})
				data.Initiatives = append(data.Initiatives, domain.Initiative{ID: initiative, Name: "Roadmap", ProjectIDs: []string{project}, Creator: data.Viewer})
				data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: delivery, RecipientID: data.Viewer.ID, NotificationID: idgen.New("notification_"), Status: "failed", Channel: "email", Error: "timeout", Attempts: 3, CreatedAt: now, UpdatedAt: now})
				if data.Comments == nil {
					data.Comments = map[string][]domain.Comment{}
				}
				for i := range singleRecordIssueCount {
					id := fmt.Sprintf("unrelated-%d", i)
					n := 10000 + i
					data.Issues = append(data.Issues, domain.Issue{ID: id, Number: n, Identifier: fmt.Sprintf("%s-%d", team.Key, n), Title: id, Creator: data.Viewer, Team: team, State: data.States[0], CreatedAt: now, UpdatedAt: now})
					data.Comments[id] = []domain.Comment{{ID: "comment-" + id, Body: id, User: data.Viewer, CreatedAt: now}}
				}
				return nil
			}
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.single_record", "", nil, seed); err != nil {
				t.Fatal(err)
			}
			checkFixture := func(t *testing.T) domain.Bootstrap {
				t.Helper()
				var control singleRecordSample
				data, ok := repo.BootstrapForContext(store.WithSQLStatementArgsObserverForTesting(t.Context(), control.observe), key)
				if control.issues != singleRecordIssueCount || control.comments != singleRecordIssueCount {
					t.Fatal("observer missed the unscoped bootstrap")
				}
				count := 0
				for _, issue := range data.Issues {
					if strings.HasPrefix(issue.ID, "unrelated-") && len(data.Comments[issue.ID]) == 1 {
						count++
					}
				}
				if !ok || count != singleRecordIssueCount {
					t.Fatalf("found %d unrelated issues with comments", count)
				}
				return data
			}
			checkFixture(t)
			upload := "/api/initiatives/" + initiative + "/comment-attachments"
			post := func(t *testing.T, path string, i int) *http.Request {
				r := scaleSmallReadRequest(f, path)
				r.Method = http.MethodPost
				switch {
				case path == upload:
					issueAttachmentRoutesMultipart(t, r, false)
				case strings.HasSuffix(path, "/reminders"):
					body := fmt.Sprintf(`{"remindAt":%q}`, now.Add(time.Hour+time.Duration(i)*time.Minute).Format(time.RFC3339))
					r.Body, r.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
					r.Header.Set("Content-Type", "application/json")
				}
				return r
			}
			for _, action := range []struct{ event, id, path string }{
				{"document.reminder_created", doc, "/api/documents/" + doc + "/reminders"},
				{"project.reminder_created", project, "/api/projects/" + project + "/reminders"},
				{"initiative.reminder_created", initiative, "/api/initiatives/" + initiative + "/reminders"},
				{"initiative.comment_attachment_created", initiative, upload},
				{"notification.delivery_retried", delivery, "/api/notification-deliveries/" + delivery + "/retry"},
			} {
				t.Run(action.event, func(t *testing.T) {
					route := strings.Replace(action.path, action.id, "{id}", 1)
					rec, report := singleRecordTimings(t, route)
					var samples [5]singleRecordSample
					for i := range samples {
						r := post(t, action.path, i)
						w := httptest.NewRecorder()
						var mu sync.Mutex
						var sample singleRecordSample
						ctx := store.WithSQLStatementArgsObserverForTesting(r.Context(), func(query string, args []any) {
							mu.Lock()
							defer mu.Unlock()
							sample.observe(query, args)
						})
						ctx = rec.BeginRequest(ctx, route, r.Method)
						start := time.Now()
						f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
						wall := time.Since(start)
						rec.EndRequest(ctx, w.Code, false, int64(w.Body.Len()))
						mu.Lock()
						samples[i] = sample
						mu.Unlock()
						samples[i].wall = wall
						want := http.StatusCreated
						if action.id == delivery {
							want = http.StatusOK
						}
						var result struct {
							ID, SourceID, RecipientID, Status, Error string
							Attempts                                 int
						}
						if w.Code != want || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ID == "" {
							t.Fatalf("sample %d returned HTTP %d without the expected record", i, w.Code)
						}
						if action.id == delivery {
							if result.ID != delivery || result.Status != "pending" || result.Error != "" || result.Attempts != 0 || result.RecipientID != f.data.Viewer.ID {
								t.Fatal("unexpected retry response")
							}
						} else if action.path != upload && (result.SourceID != action.id || result.RecipientID != f.data.Viewer.ID) {
							t.Fatal("unexpected reminder recipient or source")
						}
					}
					report(samples)
					events, err := repo.Events(t.Context(), action.id)
					if err != nil {
						t.Fatal(err)
					}
					matching := 0
					for _, event := range events {
						if event.Type == action.event && event.AggregateID == action.id {
							matching++
						}
					}
					if matching != len(samples) {
						t.Errorf("got %d matching events, want %d", matching, len(samples))
					}
				})
			}
			data := checkFixture(t)
			for _, id := range []string{doc, project, initiative} {
				reminders := 0
				for _, n := range data.Notifications {
					if n.SourceID == id && n.RecipientID == f.data.Viewer.ID && n.SnoozedUntil != nil {
						reminders++
					}
				}
				if reminders != 5 {
					t.Errorf("got %d stored reminders for %s", reminders, id)
				}
			}
			if !slices.ContainsFunc(data.NotificationDeliveries, func(d domain.NotificationDelivery) bool {
				return d.ID == delivery && d.Status == "pending" && d.Error == "" && d.Attempts == 0
			}) {
				t.Error("retry was not persisted")
			}
			for _, id := range []string{project, initiative} {
				history := data.Activities[id]
				if len(history) != 5 {
					t.Errorf("got %d reminder activities for %s", len(history), id)
				}
				for i, item := range history {
					if item.Metadata["remindAt"] != now.Add(time.Hour+time.Duration(i)*time.Minute).Format(time.RFC3339) {
						t.Errorf("activity %d out of order", i)
					}
				}
			}
			t.Run("retry checks recipient and status", func(t *testing.T) {
				other, sent := idgen.New("delivery_"), idgen.New("delivery_")
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.deliveries", "", nil, func(data *domain.Bootstrap) error {
					data.NotificationDeliveries = append(data.NotificationDeliveries,
						domain.NotificationDelivery{ID: other, RecipientID: "another-user", NotificationID: idgen.New("notification_"), Status: "failed", Channel: "email", CreatedAt: now, UpdatedAt: now},
						domain.NotificationDelivery{ID: sent, RecipientID: f.data.Viewer.ID, NotificationID: idgen.New("notification_"), Status: "delivered", Channel: "email", CreatedAt: now, UpdatedAt: now})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				for id, want := range map[string]int{other: http.StatusNotFound, sent: http.StatusConflict, idgen.New("missing_"): http.StatusNotFound} {
					w := httptest.NewRecorder()
					f.host.Config.Handler.ServeHTTP(w, post(t, "/api/notification-deliveries/"+id+"/retry", 0))
					if w.Code != want {
						t.Errorf("retry returned %d, want %d", w.Code, want)
					}
					if events, err := repo.Events(t.Context(), id); err != nil || len(events) != 0 {
						t.Errorf("refused retry events=%d err=%v", len(events), err)
					}
				}
			})
			t.Run("attachment beyond record batch", func(t *testing.T) {
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.subscriptions", "", nil, func(data *domain.Bootstrap) error {
					for i := range store.MetadataRecordBatchMaxKeys + 1 {
						id := fmt.Sprintf("subscription-%d", i)
						data.ThreadSubscriptions = append(data.ThreadSubscriptions, domain.ThreadSubscription{ID: id, CommentID: id, InitiativeID: initiative, UserID: data.Viewer.ID, State: "subscribed", CreatedAt: now, UpdatedAt: now})
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, post(t, upload, 0))
				var result domain.Attachment
				if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ID == "" {
					t.Fatalf("attachment fallback returned HTTP %d", w.Code)
				}
				if err := repo.ReloadWorkspaceFromSQLForTesting(t.Context(), key); err != nil {
					t.Fatal(err)
				}
				data := checkFixture(t)
				item, err := initiativeByID(&data, initiative)
				if err != nil || len(item.CommentAttachments) != 6 || item.CommentAttachments[5].ID != result.ID {
					t.Fatal("attachment history did not survive reload")
				}
			})
		})
	}
}

// Collect request stages and driver time by SQL verb outside the timed region.
// The SQL timers end when the driver returns, before iteration and decoding.
func singleRecordTimings(t *testing.T, route string) (*telemetry.Recorder, func([5]singleRecordSample)) {
	t.Helper()
	var slow, sql bytes.Buffer
	var mu sync.Mutex
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		dst := &slow
		if r.URL.Path == "/v1/metrics" {
			dst = &sql
		}
		if _, err := io.Copy(dst, r.Body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(collector.Close)
	rec, err := telemetry.New(telemetry.Options{Enabled: true, Interval: time.Hour, SlowRequest: time.Nanosecond, Routes: []string{route},
		Targets: [3]telemetry.Target{{URL: collector.URL + "/v1/metrics"}, {}, {URL: collector.URL + "/v1/logs"}}})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	return rec, func(samples [5]singleRecordSample) {
		rec.Close(t.Context())
		mu.Lock()
		defer mu.Unlock()
		var totals metrics.ExportMetricsServiceRequest
		if err := proto.Unmarshal(sql.Bytes(), &totals); err != nil {
			t.Fatal(err)
		}
		for _, resource := range totals.ResourceMetrics {
			for _, scope := range resource.ScopeMetrics {
				for _, metric := range scope.Metrics {
					if metric.Name != "flow.db.statement.duration" {
						continue
					}
					for _, point := range metric.GetHistogram().GetDataPoints() {
						for _, attr := range point.Attributes {
							if attr.Key == "flow.kind" && point.Count > 0 {
								t.Logf("five requests: SQL %s count=%d time=%v", attr.Value.GetStringValue(), point.Count, time.Duration(point.GetSum()*float64(time.Second)))
							}
						}
					}
				}
			}
		}
		var batch logs.ExportLogsServiceRequest
		if err := proto.Unmarshal(slow.Bytes(), &batch); err != nil {
			t.Fatal(err)
		}
		var stages []map[string]time.Duration
		for _, resource := range batch.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				for _, record := range scope.LogRecords {
					if record.EventName == "flow.request.slow" {
						times := map[string]time.Duration{}
						for _, attr := range record.Attributes {
							times[attr.Key] = time.Duration(attr.Value.GetIntValue()) * time.Microsecond
						}
						stages = append(stages, times)
					}
				}
			}
		}
		if len(stages) != len(samples) {
			t.Fatalf("got timings for %d of %d requests", len(stages), len(samples))
		}
		var walls []time.Duration
		for i, s := range samples {
			walls = append(walls, s.wall)
			times := stages[i]
			t.Logf("sample=%d server=%v SQL=%v statements(issue/content/other)=%d/%d/%d wait(mutation/write/work/cold)=%v/%v/%v/%v unrelated(issue/comment) read=%d/%d locked=%d/%d",
				i, s.wall, times["flow.stage.db.statement_us"], s.issueSQL, s.contentSQL, s.otherSQL,
				times["flow.stage.mutation.lock_wait_us"], times["flow.stage.write.lock_wait_us"], times["flow.stage.write.work_wait_us"], times["flow.stage.cold.slot_wait_us"],
				s.issues, s.comments, s.lockedIssues, s.lockedComments)
			if s.issueSQL+s.contentSQL+s.otherSQL == 0 {
				t.Fatal("no SQL observed")
			}
			if s.issues+s.comments+s.lockedIssues+s.lockedComments != 0 {
				t.Errorf("sample %d touched unrelated records", i)
			}
		}
		slices.Sort(walls)
		t.Logf("median of five = %v", walls[2])
	}
}
