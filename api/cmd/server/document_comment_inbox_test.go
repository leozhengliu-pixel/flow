package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func TestDocumentCommentInboxStatements(t *testing.T) {
	documentCommentInboxRequests(t, false)
}

// Run the same requests on both revisions. Every sample starts fresh groups.
func TestDocumentCommentInboxCost(t *testing.T) {
	if run := flag.Lookup("test.run").Value.String(); run != "^"+t.Name()+"$" && run != t.Name() {
		t.Skip("select by exact test name")
	}
	documentCommentInboxRequests(t, true)
}

func documentCommentInboxRequests(t *testing.T, measure bool) {
	t.Helper()
	useProductionAggregateLookups(t)
	issues, projects, samples := 3, 1, 1
	if measure {
		issues, projects, samples = 20000, 2500, 7
	}
	type inboxTarget struct {
		n          int
		restricted bool
	}
	targets := []inboxTarget{{n: 5}, {n: 50}, {n: 799}}
	if !measure {
		targets = append(targets, inboxTarget{n: 5, restricted: true})
	}
	docID := func(target inboxTarget, i int) string {
		if target.restricted {
			return "comment-doc-restricted"
		}
		return fmt.Sprintf("comment-doc-%d-%d", target.n, i)
	}
	var audience []string
	f := seedReferenceRows(t, issues, projects, 800, referenceSeedOptions{seedWorkspace: func(d *domain.Bootstrap, viewer domain.User, ids []string) {
		at := time.Now().UTC().Add(-time.Minute)
		audience = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == viewer.ID })
		channel := domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{"comments": true}}
		d.NotificationPreferences = map[string]domain.NotificationPreferences{}
		for _, id := range audience {
			d.NotificationPreferences[id] = domain.NotificationPreferences{UserID: id, Inbox: channel, Desktop: channel, Email: channel, EmailFormat: "immediate", Chat: &domain.NotificationChannelPreferences{}, UpdatedAt: at}
		}
		for i := range samples {
			for _, target := range targets {
				n, id := target.n, docID(target, i)
				doc := domain.Document{ID: id, SlugID: id, Title: id, Creator: viewer, Version: 1, CreatedAt: at, UpdatedAt: at, SubscriberIDs: slices.Clone(audience[:n])}
				if target.restricted {
					// Include the actor and a subscriber without a grant.
					doc.Restricted = true
					for _, user := range audience[:n] {
						doc.Permissions = append(doc.Permissions, domain.DocumentPermission{SubjectType: "user", SubjectID: user, Role: "viewer"})
					}
					denied := n
					if audience[denied] == d.Viewer.ID {
						denied++
					}
					doc.SubscriberIDs = append(doc.SubscriberIDs, viewer.ID, audience[denied])
				} else {
					// Match document creation. Subscribing alone gives no access.
					doc.Permissions = defaultDocumentGrants(doc, at)
				}
				d.Documents = append(d.Documents, doc)
			}
		}
	}})
	rec := resourceRecorder(t)
	arm := ""
	for i := range samples {
		for _, target := range targets {
			n, doc := target.n, docID(target, i)
			r := f.request(t, http.MethodPost, "/api/documents/"+doc+"/comments", map[string]string{"body": "Review requested"})
			ctx := rec.BeginRequest(r.Context(), r.URL.Path, r.Method)
			stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
			elapsed := func(stage telemetry.Stage) time.Duration {
				return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
			}
			var mu sync.Mutex
			group, previous := "other", time.Duration(0)
			times, calls := map[string]time.Duration{}, map[string]int{}
			split := func() {
				total := elapsed(telemetry.SQL)
				times[group] += total - previous
				previous = total
			}
			var locks, writes []int
			var locked, written, recipients []string
			upserts := 0
			ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				mu.Lock()
				defer mu.Unlock()
				split()
				switch {
				case strings.HasPrefix(q, "SELECT id,data,record_version FROM workspace_content_records ") && strings.Contains(q, "AND kind=? AND resource_id=? AND id IN ("):
					group = "inboxLocks"
					if f.db.driver != "sqlite" && !strings.HasSuffix(q, " FOR UPDATE") {
						t.Error("missing exclusive lock")
					}
					locks = append(locks, len(args)-3)
					for _, key := range args[3:] {
						locked = append(locked, fmt.Sprint(args[1], "/", args[2], "/", key))
					}
				case strings.HasPrefix(q, "INSERT INTO workspace_content_records(") && (args[1] == "delivery" || args[1] == "notification"):
					group = "inboxWrites"
					writes = append(writes, len(args)/10)
					if strings.Contains(q, " ON CONFLICT") {
						upserts++
					}
					for row := range slices.Chunk(args, 10) {
						written = append(written, fmt.Sprint(row[1], "/", row[2], "/", row[3]))
						if row[1] == "notification" {
							recipients = append(recipients, row[6].(string))
						}
					}
				case strings.Contains(q, "workspace_content_records"):
					group = "content"
				case strings.Contains(q, "record_journal"), strings.Contains(q, "record_versions"):
					group = "journal"
				case strings.Contains(q, "workspace_metadata_records"):
					group = "metadata"
				case strings.Contains(q, "auth_"), strings.Contains(q, "memberships"):
					group = "auth"
				default:
					group = "other"
				}
				calls[group]++
			})
			w, start := httptest.NewRecorder(), time.Now()
			f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
			wall := time.Since(start)
			mu.Lock()
			split()
			mu.Unlock()
			rec.EndRequest(ctx, w.Code, false, 0)
			var comment domain.Comment
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &comment) != nil || comment.ID == "" || comment.Body != "Review requested" {
				t.Fatalf("n=%d comment HTTP %d: %.160s", n, w.Code, w.Body)
			}
			slices.Sort(recipients)
			want := slices.Clone(audience[:n])
			slices.Sort(want)
			if !slices.Equal(recipients, want) || !slices.IsSorted(locked) || !slices.Equal(written, locked) || len(written) != 3*n {
				t.Fatalf("n=%d restricted=%t recipients=%d locked=%d written=%d", n, target.restricted, len(recipients), len(locked), len(written))
			}
			path := "paged"
			limit := 200
			if f.db.driver == "sqlite" {
				limit = 90
			}
			if measure && upserts == 3*n {
				path, limit = "scalar", 1
			} else if upserts != 0 {
				t.Fatalf("n=%d got %d single-row upserts", n, upserts)
			}
			var wantLocks, wantWrites []int
			for _, count := range []int{2 * n, n} {
				for left := count; left > 0; left -= 200 {
					wantLocks = append(wantLocks, min(left, 200))
					for rows := min(left, 200); rows > 0; rows -= limit {
						wantWrites = append(wantWrites, min(limit, rows))
					}
				}
			}
			if arm != "" && arm != path || !slices.Equal(locks, wantLocks) || !slices.Equal(writes, wantWrites) {
				t.Fatalf("n=%d %s lock pages=%v writes=%d want %d", n, path, locks, len(writes), len(wantWrites))
			}
			arm = path
			wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
			begin, commit := elapsed(telemetry.SQLBegin), elapsed(telemetry.CommitSQL)
			t.Logf("%s %s n=%d sample=%d calls=%v sql=%v begin=%s commit=%s wait=%s server=%s total=%s restricted=%t",
				f.db.driver, path, n, i, calls, times, begin, commit, wait, wall-previous-begin-commit-wait, wall, target.restricted)
		}
	}
}
