package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestRowAuthorizationDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	f := scaleIssueUpdateSetup(t)
	bulk := scaleIssueBatchBulk(t, f, 6)
	ids, removed := bulk[2:5], bulk[5]
	ws := f.data.Workspace
	labels := make([]domain.IssueLabel, 10)
	for i := range labels {
		id := fmt.Sprintf("row-auth-label-%02d", i)
		labels[i] = domain.IssueLabel{ID: id, Name: id, Scope: "workspace"}
	}
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Labels = append(data.Labels, labels...)
		data.Issues = slices.DeleteFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == removed })
		for i := range data.Issues {
			issue := &data.Issues[i]
			if slices.Contains(ids, issue.ID) {
				issue.SubscriberIDs = nil
				issue.Labels = slices.Clone(labels)
			}
		}
	}
	svc := &server{store: f.probe}
	handler := newTestHandler(t, svc)
	if err := svc.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	member, guest := f.principals[2].user, f.principals[3].user
	for _, tc := range []struct {
		name   string
		actor  domain.User
		extra  string
		status int
	}{
		{"member", member, "", 200},
		{"guest", guest, "", 200},
		{"hidden", member, f.hidden.ID, 403},
		{"deleted", member, removed, 403},
		{"changed during read", member, "", 200},
		{"above page", member, "", 200},
		{"revoked", member, "", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(points bool) string {
				t.Helper()
				f.reset(t, "warm")
				// JSON whitespace leaves the decoded references unchanged.
				// Over half a page per label forces the old point SELECTs.
				const writeLabel = "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='labels' AND record_key=?"
				for i, label := range labels {
					raw := mustJSON(t, label)
					if tc.name == "above page" && i == 0 {
						raw = append(raw, bytes.Repeat([]byte(" "), 256<<10)...)
					} else if points {
						raw = append(raw, bytes.Repeat([]byte(" "), 128<<10)...)
					}
					f.exec(t, writeLabel, raw, ws.URLKey, label.ID)
				}
				// Both writes start from version one and the same history boundary.
				for _, id := range ids {
					history := mustJSON(t, map[string]any{"id": id, "version": 1, "baseVersion": 1, "createdAt": "2026-01-02T03:04:05Z", "fields": map[string]int{"title": 1}})
					f.exec(t, "UPDATE workspace_content_records SET data=? WHERE workspace_key=? AND kind='issue_field_history' AND resource_id=?", history, ws.URLKey, id)
				}
				repairFixtureJournal(t, f.repository)
				selection := slices.Clone(ids)
				if tc.extra != "" {
					selection = append(selection, tc.extra)
				}
				fixture := f.scalePlatformFixture
				fixture.admin = f.principalClients[tc.actor.ID]
				r := (referenceFixture{scalePlatformFixture: fixture}).request(t, http.MethodPost, rowAuthorizationPath, map[string]any{"issueIds": selection, "update": map[string]int{"priority": 2}})
				type stored struct{ Issues, History, Counts [][]any }
				state := func() stored {
					return stored{
						f.rows(t, "SELECT id,version,data FROM issue_records WHERE workspace_key=? ORDER BY id", ws.URLKey),
						f.rows(t, "SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' ORDER BY resource_id", ws.URLKey),
						f.rows(t, "SELECT total FROM issue_collection_counts WHERE workspace_key=?", ws.URLKey),
					}
				}
				versions := func() [][]any {
					return f.rows(t, "SELECT record_key,version,deleted FROM record_versions WHERE workspace_key=? AND field='issues' ORDER BY record_key", ws.URLKey)
				}
				before, prior := state(), versions()
				head := issueGoldenHead(t, f.probe, ws.URLKey)
				var hooks []domain.DomainEvent
				var live []domain.RealtimeEvent
				f.probe.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e) })
				f.probe.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { live = append(live, e) })
				defer f.probe.SetWebhookSink(nil)
				defer f.probe.SetRealtimeSink(nil)
				bodies, chunks, grouped := 0, 0, 0
				changed := false
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					switch rowAuthorizationGroup(q) {
					case "chunks":
						chunks++
					case "bodies":
						if args[2] != "labels" {
							return
						}
						width := len(args) / 4
						bodies += width
						if width > 1 {
							grouped++
						}
						if changed {
							return
						}
						switch tc.name {
						case "revoked":
							f.triageMemberSnapshotsStatus(t, tc.actor.ID, "suspended")
							changed = true
						case "changed during read":
							key := args[3]
							if b, ok := key.([]byte); ok {
								key = string(b)
							}
							for _, label := range labels {
								if label.ID == key {
									f.exec(t, writeLabel, append(mustJSON(t, label), ' '), ws.URLKey, key)
									changed = true
								}
							}
						}
					}
				})
				if tc.name == "revoked" {
					defer f.triageMemberSnapshotsStatus(t, tc.actor.ID, "active")
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r.WithContext(ctx))
				stream := tc.name == "above page"
				wantBodies := len(labels)
				if stream {
					wantBodies--
				}
				if w.Code != tc.status || bodies != wantBodies || (grouped > 0) == points || (chunks > 0) != stream || changed != (tc.name == "revoked" || tc.name == "changed during read") {
					t.Fatalf("points=%t status=%d bodies=%d grouped=%d chunks=%d changed=%t", points, w.Code, bodies, grouped, chunks, changed)
				}
				body := notificationsResponse(t, w, false)
				if obj, ok := body.(map[string]any); ok {
					delete(obj, "requestId")
				}
				after, current := state(), versions()
				page, err := f.probe.WorkspaceChanges(t.Context(), ws.ID, head, 10)
				if err != nil || page.ResyncRequired || page.HasMore {
					t.Fatalf("read batch events: %v", err)
				}
				if tc.status != 200 {
					if len(hooks)+len(live)+len(page.Records) != 0 || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(prior, current) {
						t.Fatal("refused batch changed issue rows, history, counts, versions or events")
					}
					return string(mustJSON(t, []any{w.Code, body}))
				}
				var issues []domain.Issue
				if json.Unmarshal(w.Body.Bytes(), &issues) != nil || len(issues) != len(ids) {
					t.Fatal("missing batch response")
				}
				for i, issue := range issues {
					if issue.ID != ids[i] || issue.Version != 2 || issue.Priority != 2 {
						t.Fatalf("issue %d differs", i)
					}
				}
				if len(page.Records) != 1 || len(hooks) != 1 || len(live) != 1 || len(current) != len(prior) || !reflect.DeepEqual(before.Counts, after.Counts) {
					t.Fatal("unexpected events, versions or counts")
				}
				// Verify generated event identities across all three deliveries
				// within each write, then compare the event contents across writes.
				e := page.Records[0].Event
				if e.Type != "issue.batch_updated" || e.ID == "" || !strings.HasPrefix(e.AggregateID, "issue_batch_") || e.ID != live[0].ID || e.ID != hooks[0].ID || e.AggregateID != live[0].AggregateID || e.AggregateID != hooks[0].AggregateID || !bytes.Equal(e.Payload, hooks[0].Payload) {
					t.Fatal("journal, webhook and realtime events disagree")
				}
				advances := map[string]int64{}
				for i, row := range current {
					if row[0] != prior[i][0] || row[2] != prior[i][2] {
						t.Fatal("journal keys changed")
					}
					id := row[0].(string)
					delta := scaleTeamMoveInt(t, row[1]) - scaleTeamMoveInt(t, prior[i][1])
					if (delta > 0) != slices.Contains(ids, id) {
						t.Fatalf("unexpected version advance for %s", id)
					}
					advances[id] = delta
				}
				for _, id := range ids {
					if advances[id] != 1 {
						t.Fatalf("expected one journal advance for %s", id)
					}
				}
				if len(after.Counts) != 1 || len(after.History) != len(before.History) {
					t.Fatal("unexpected issue count or field history size")
				}
				checked := 0
				for _, row := range after.History {
					if !slices.Contains(ids, row[0].(string)) {
						continue
					}
					var history struct {
						Version, BaseVersion int64
						Fields               map[string]int64
					}
					if json.Unmarshal([]byte(row[1].(string)), &history) != nil || history.Version != 2 || history.BaseVersion != 1 || history.Fields["title"] != 1 || history.Fields["priority"] != 2 {
						t.Fatalf("unexpected history for %s", row[0])
					}
					checked++
				}
				if checked != len(ids) {
					t.Fatal("missing field history")
				}
				out := []any{w.Code, json.RawMessage(w.Body.Bytes()), after, advances,
					page.Records[0].ActorID, e.Type, e.Payload, e.PreviousValues,
					hooks[0].Type, hooks[0].ActorID, hooks[0].PreviousValues, hooks[0].Snapshot,
					live[0].Type, live[0].ActorID, live[0].ClientID, live[0].Payload}
				return scaleTriageClock.ReplaceAllString(string(mustJSON(t, out)), "clock")
			}
			if want, got := run(true), run(false); want != got {
				t.Fatal("point and grouped authorization differ", policyFirstDifference(want, got))
			}
		})
	}
}
