package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type documentCostStep struct{ name, method, path, body, kind string }

// Exercise fresh documents so each edit starts a revision. Check all 200
// notifications after every timed write, before moving to the next sample.
// One notice at a time, 200 can outlast the save's own deadline on a busy
// machine, so this stays out of ordinary runs.
func TestDocumentRecipientsCostMeasured(t *testing.T) {
	if os.Getenv("FLOW_DOCUMENT_RECIPIENTS_MEASURE") != "1" {
		t.Skip("set FLOW_DOCUMENT_RECIPIENTS_MEASURE=1 to measure edits with 200 subscribers")
	}
	t.Run("one team", func(t *testing.T) { measureDocumentRecipients(t, false) })
	t.Run("many teams", func(t *testing.T) { measureDocumentRecipients(t, true) })
}

func measureDocumentRecipients(t *testing.T, manyTeams bool) {
	f := newInitiativeLinkFixture(t)
	teams := []string{f.public}
	if manyTeams {
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.teams", "", nil, func(data *domain.Bootstrap) error {
			for len(data.Teams) < 300 {
				id := fmt.Sprintf("%s-team-%d", f.key, len(data.Teams))
				data.Teams = append(data.Teams, domain.Team{ID: id, Name: id, Key: fmt.Sprintf("T%d", len(data.Teams))})
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id, Access: "public"}
				if len(teams) < 50 {
					teams = append(teams, id)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(teams) != 50 {
			t.Fatalf("fixture has %d subscriber teams", len(teams))
		}
	}
	const people = 200
	reader := scaleDatabase{config: platformDatabaseFixtureScaleDatabaseConfig(t), repo: f.repository}
	db := reader.sqlDB(t)
	t.Cleanup(func() { _ = db.Close() })
	// Both servers are already running, so membership writes must go through the journal.
	ids := make([]string, 0, people)
	for i := 1; i <= people; i++ {
		user := reader.register(t, fmt.Sprintf("Recipient %03d", i))
		f.resources.users = append(f.resources.users, user)
		invite, err := f.repository.Invite(t.Context(), f.data.Workspace.ID, f.data.Viewer.ID, user.Email, "member", teams)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.repository.AcceptInvitation(t.Context(), invite.Token, user.ID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, user.ID)
	}
	logs := captureServerLogs(t)
	handler := f.host.Config.Handler
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	var eventDocument string
	for sample := 0; sample <= 5; sample++ {
		var doc domain.Document
		if !t.Run(fmt.Sprintf("create-%d", sample), func(t *testing.T) {
			logs := captureServerLogs(t)
			t.Cleanup(func() {
				if !t.Failed() {
					return
				}
				for line := range strings.SplitSeq(logs.String(), "\n") {
					if strings.Contains(line, "level=ERROR") && strings.Contains(line, "path=/api/documents ") {
						t.Logf("document creation: %.420s", line)
					}
				}
			})
			doc = authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Plan", "content": "Initial", "teamIds": []string{f.public}}, f.key, http.StatusCreated)
		}) {
			t.FailNow()
		}
		eventDocument = doc.ID
		path := "/api/documents/" + doc.ID
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.subscribers", doc.ID, nil, func(data *domain.Bootstrap) error {
			d, err := documentByID(data, doc.ID)
			if err != nil {
				return err
			}
			d.SubscriberIDs = ids
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, step := range []documentCostStep{
			{"comment", http.MethodPost, path + "/comments", `{"body":"New comment"}`, notificationDocumentNewComment},
			{"edit", http.MethodPatch, path, `{"content":"Edited"}`, notificationDocumentChanges},
		} {
			if manyTeams {
				if step.name == "comment" {
					continue
				}
				step.name = "edit50"
			}
			// The editor save skips the normal workspace freshness check.
			// Finish installing the fixture or preceding comment outside the timer.
			prepareDocumentSample(t, f)
			r := httptest.NewRequest(step.method, step.path, strings.NewReader(step.body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", f.key)
			for _, cookie := range f.admin.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			elapsed, statements := measureDocumentStep(t, sample, step, r, func(r *http.Request) { handler.ServeHTTP(w, r) })
			if w.Code < 200 || w.Code >= 300 {
				var response struct {
					RequestID string `json:"requestId"`
				}
				_ = json.Unmarshal(w.Body.Bytes(), &response)
				for line := range strings.SplitSeq(logs.String(), "\n") {
					if response.RequestID != "" && strings.Contains(line, "request_id="+response.RequestID) {
						if _, tail, ok := strings.Cut(line, "point_fallback_reason="); ok {
							reason, _, _ := strings.Cut(tail, " ")
							t.Logf("document save fallback %s", reason)
						}
					}
				}
				t.Fatalf("%s sample %d after %s, %d SQL, timing %v: %d %.160s", step.name, sample, elapsed, statements, w.Header().Values("Server-Timing"), w.Code, w.Body)
			}
			recipients := map[string]bool{}
			rows := reader.query(t, `SELECT data FROM workspace_content_records WHERE kind='notification' AND resource_id=?`, doc.ID)
			for rows.Next() {
				var raw []byte
				var notice domain.Notification
				if err := rows.Scan(&raw); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &notice); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				if notice.Type == step.kind && notice.SourceID == doc.ID {
					recipients[notice.RecipientID] = true
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if len(recipients) != people {
				t.Fatalf("%s recipients = %d, want %d", step.name, len(recipients), people)
			}
			if sample > 0 {
				t.Logf("SAMPLE %s %d %d", step.name, elapsed.Microseconds(), statements)
			}
		}
	}
	if manyTeams {
		measureDocumentEvents(t, f, eventDocument, ids)
	}
}

// Resolve the 200 distinct viewers outside the timed projection, as on open
// streams. Each sample has a new event ID so it cannot reuse earlier frames.
func measureDocumentEvents(t *testing.T, f initiativeLinkFixture, id string, ids []string) {
	type viewer struct {
		access store.EventAccess
		data   domain.Bootstrap
		query  store.IssueRecordQuery
	}
	version, err := f.repository.RealtimeSourceVersion(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := f.repository.ReadEventPolicySource(t.Context(), f.key, version)
	if err != nil {
		t.Fatal(err)
	}
	viewers := make([]viewer, 0, len(ids))
	for _, user := range ids {
		access, err := f.repository.ResolveEventAccessFromSource(t.Context(), policy, user, nil)
		if err != nil {
			t.Fatal(err)
		}
		data, query, err := access.RealtimePolicy()
		if err != nil {
			t.Fatal(err)
		}
		if len(data.Teams) != 300 || len(data.TeamMembers) != 50 || data.Viewer.ID != user {
			t.Fatalf("unexpected viewer policy: %d teams, %d memberships", len(data.Teams), len(data.TeamMembers))
		}
		viewers = append(viewers, viewer{access, data, query})
	}
	r := httptest.NewRequest(http.MethodGet, "/api/realtime/events", nil)
	r.Header.Set("X-Workspace-Key", f.key)
	for sample := 0; sample <= 5; sample++ {
		now := time.Now().UTC()
		roster := []domain.Presence{{User: f.data.Viewer, DocumentID: id, ClientID: "writer", LastSeenAt: now}}
		measureDocumentStep(t, sample, documentCostStep{name: "presence200"}, r, func(r *http.Request) {
			for i := range viewers {
				v := &viewers[i]
				shown, err := f.service.pagedPresenceFor(r, v.data, v.query, roster)
				if err != nil || len(shown) != 1 || shown[0].DocumentID != id {
					t.Fatalf("presence viewer %d: %v, rows %d", i, err, len(shown))
				}
			}
		})
		event := domain.RealtimeEvent{ID: fmt.Sprintf("%s-event-%d", id, sample), Type: "document.updated", ActorID: f.data.Viewer.ID, AggregateID: id, CreatedAt: now, Payload: json.RawMessage("{}")}
		measureDocumentStep(t, sample, documentCostStep{name: "document200"}, r, func(r *http.Request) {
			source, err := f.service.BuildEventSource(r.Context(), f.key, event)
			if err != nil {
				t.Fatal(err)
			}
			if source.document == nil || source.document.ID != id {
				t.Fatal("missing event document")
			}
			for i := range viewers {
				frame, err := ProjectEvent(r.Context(), source, viewers[i].access)
				visible := frame.Visible()
				frame.Close()
				if err != nil || !visible {
					t.Fatalf("document viewer %d: visible=%t err=%v", i, visible, err)
				}
			}
		})
	}
}

func prepareDocumentSample(t *testing.T, f initiativeLinkFixture) {
	t.Helper()
	ctx := t.Context()
	state, err := f.repository.WorkspacePeerState(ctx, f.key)
	if err != nil {
		t.Fatal(err)
	}
	versions := &f.service.workspaceVersions
	versions.mu.Lock()
	loading := versions.loading[f.key] != nil
	versions.mu.Unlock()
	if state.Current && !loading {
		return
	}
	t.Logf("before sample: installed %d, stored %d, reload in flight %t", state.InstalledRevision, state.MetadataRevision, loading)
	// Join the existing reload or install the directly written revision.
	if err := f.service.reloadWorkspaceTo(ctx, f.key, 0); err != nil {
		t.Fatal(err)
	}
	state, err = f.repository.WorkspacePeerState(ctx, f.key)
	if err != nil || !state.Current {
		t.Fatalf("fixture not current: installed %d, stored %d, err %v", state.InstalledRevision, state.MetadataRevision, err)
	}
}

func measureDocumentStep(t *testing.T, sample int, step documentCostStep, r *http.Request, run func(*http.Request)) (time.Duration, int64) {
	t.Helper()
	var count atomic.Int64
	r = r.WithContext(store.WithSQLStatementObserver(t.Context(), func(string) { count.Add(1) }))
	start := time.Now()
	run(r)
	elapsed := time.Since(start)
	// Event callbacks validate delivery inline. HTTP samples are reported
	// by the caller after checking the response and the saved notifications.
	if sample > 0 && step.method == "" {
		t.Logf("SAMPLE %s %d %d", step.name, elapsed.Microseconds(), count.Load())
	}
	return elapsed, count.Load()
}
