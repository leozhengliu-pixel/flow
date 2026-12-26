package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// A peer edit either precedes the entire HTTP request or lands synchronously
// between the authorized issue-record alias and createComment. No writer
// transaction is open at either boundary, including on SQLite.
func TestIssueCommentCreationHTTPAuthority(t *testing.T) {
	for _, scenario := range []string{"allowed", "other-issue", "other-grant", "grant-churn", "keyed-grant", "downgrade", "identifier", "prior-issue", "prior-summary"} {
		t.Run(scenario, func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			repo := openScaleServerTestStore(t, config)
			f := resourceAccessScaleFixture(t, repo)
			ws, wid := f.data.Workspace.URLKey, f.data.Workspace.ID
			private := createReferenceTeam(t, f, "DISC", true)
			if !private.Private {
				t.Fatal("expected private team")
			}
			client, guest := resourceAccessScaleJoin(t, f, "Commenter", idgen.New("discussion-")+"@example.test", "guest", f.data.Teams[0].ID)
			create := func(title string) domain.Issue {
				t.Helper()
				return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
					map[string]any{"title": title, "teamId": private.ID, "priority": 3}, ws, http.StatusCreated)
			}
			target, other := create("Comment target"), create("Other issue")
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.comment_authority", "", nil, func(data *domain.Bootstrap) error {
				issue, err := issueByID(data, target.ID)
				if err != nil {
					return err
				}
				issue.SubscriberIDs = []string{guest.ID}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			grant := func(host, issue, role string) {
				t.Helper()
				items := authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, host+"/api/issues/"+issue+"/permissions",
					map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": guest.ID, "role": role}}}, ws, http.StatusOK)
				if len(items) != 1 || items[0].IssueID != issue || items[0].SubjectID != guest.ID || items[0].Role != role {
					t.Fatal("failed to set the direct issue grant")
				}
			}
			grant(f.host.URL, target.ID, "commenter")
			var project domain.Project
			if scenario == "prior-summary" {
				project = authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
					map[string]any{"name": "Unrelated project", "teamIds": []string{f.data.Teams[0].ID}}, ws, http.StatusCreated)
				if project.ID == "" {
					t.Fatal("missing unrelated project")
				}
			}
			peer := openScaleServerTestStore(t, config)
			if !repo.BoundedMetadataEnabled() || !peer.BoundedMetadataEnabled() || !repo.RecordJournalReady() || !peer.RecordJournalReady() {
				t.Fatal("expected two serving stores with journal coverage")
			}
			peerService := &server{store: peer, uploadPath: t.TempDir()}
			peerHost := httptest.NewServer(newTestHandler(t, peerService))
			t.Cleanup(peerHost.Close)
			if err := peerService.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}
			reader := &scaleDatabase{config: config}
			t.Cleanup(func() {
				if reader.reader != nil {
					_ = reader.reader.Close()
				}
			})
			checkInputs := func(want string) {
				t.Helper()
				role, status, err := repo.WorkspaceRole(t.Context(), wid, guest.ID)
				if err != nil || role != "guest" || status != "active" {
					t.Fatalf("unexpected membership %q/%q: %v", role, status, err)
				}
				rows := reader.query(t, "SELECT id,data FROM issue_records WHERE workspace_key=?", ws)
				defer rows.Close()
				found := false
				for rows.Next() {
					var id string
					var raw []byte
					if err := rows.Scan(&id, &raw); err != nil {
						t.Fatal(err)
					}
					if id != target.ID {
						continue
					}
					var issue domain.Issue
					if err := json.Unmarshal(raw, &issue); err != nil {
						t.Fatal(err)
					}
					if found || issue.ID != target.ID || issue.Team.ID != private.ID || issue.ParentID != nil || issue.Creator.ID == guest.ID ||
						!slices.Equal(issue.SubscriberIDs, []string{guest.ID}) || len(issue.Permissions) != 1 ||
						issue.Permissions[0].SubjectType != "user" || issue.Permissions[0].SubjectID != guest.ID || issue.Permissions[0].Role != want {
						t.Fatalf("target no longer has only the actor subscribed with grant %q", want)
					}
					found = true
				}
				if err := rows.Err(); err != nil || !found {
					t.Fatalf("target found=%t: %v", found, err)
				}
			}
			checkInputs("commenter")
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			ref := target.ID
			if scenario == "identifier" {
				ref = target.Identifier
				if !issueIdentifierPattern.MatchString(ref) || ref == target.ID {
					t.Fatal("expected a public reference distinct from the canonical ID")
				}
			}
			const body = "Plain top level comment"
			request := func() *http.Request {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/issue-records/"+ref+"/comments",
					strings.NewReader(`{"body":"`+body+`"}`))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Workspace-Key", ws)
				if scenario == "keyed-grant" {
					r.Header.Set("Idempotency-Key", "comment-authority")
				}
				for _, cookie := range client.Jar.Cookies(origin) {
					r.AddCookie(cookie)
				}
				return r
			}
			read := func() commentAuthorityState {
				return readCommentAuthorityState(t, reader, ws, wid, target.ID)
			}
			updateOther := func() {
				t.Helper()
				updated := authRequest[domain.Issue](t, f.admin, http.MethodPatch, peerHost.URL+"/api/issue-records/"+other.ID,
					map[string]int{"priority": 2}, ws, http.StatusOK)
				if updated.ID != other.ID || updated.Priority != 2 || updated.Version <= other.Version {
					t.Fatal("peer did not edit the unrelated issue")
				}
			}
			if scenario == "prior-issue" || scenario == "prior-summary" {
				// Leave the original instance untouched after the peer writes.
				// A business-only edit must not turn a valid grant into a denial.
				epoch, err := repo.AuthzEpoch(t.Context(), wid)
				if err != nil {
					t.Fatal(err)
				}
				prior, err := repo.WorkspacePeerState(t.Context(), ws)
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "prior-issue" {
					updateOther()
				} else {
					const summary = "Peer changed the summary"
					updated := authRequest[domain.Project](t, f.admin, http.MethodPatch, peerHost.URL+"/api/projects/"+project.ID,
						map[string]string{"summary": summary}, ws, http.StatusOK)
					if updated.ID != project.ID || updated.Summary != summary || updated.Summary == project.Summary {
						t.Fatal("peer did not edit the unrelated project")
					}
				}
				current, err := repo.AuthzEpoch(t.Context(), wid)
				if err != nil || epoch == "" || current != epoch {
					t.Fatalf("peer business edit changed authorization: %v", err)
				}
				state, err := repo.WorkspacePeerState(t.Context(), ws)
				if err != nil || state.WorkspaceID != wid {
					t.Fatalf("missing workspace state: %v", err)
				}
				t.Logf("prior peer edit metadata=%d -> %d installed=%d current=%t", prior.MetadataRevision, state.MetadataRevision, state.InstalledRevision, state.Current)
				if scenario == "prior-summary" && (state.MetadataRevision <= prior.MetadataRevision || state.Current) {
					t.Fatal("expected a peer metadata change not yet installed by the original instance")
				}
				checkInputs("commenter")
			}
			var before commentAuthorityState
			entered, wantEntries := 0, 1
			if scenario == "other-grant" || scenario == "grant-churn" {
				wantEntries = 2
			}
			var session string
			s := f.service
			if scenario == "other-grant" {
				limits := defaultAPIRateLimitConfig()
				limits.Budgets[apiRateSession] = apiRateBudget{Requests: 1}
				s.apiRateLimiter = newAPIRateLimiter(limits, nil)
			}
			var receiptKey string
			checkReceipt := func(want int) {
				t.Helper()
				rows := reader.query(t, "SELECT COUNT(*) FROM agent_run_keys WHERE run_id='public-create' AND idem_key=?", receiptKey)
				defer rows.Close()
				var got int
				if !rows.Next() {
					t.Fatal("missing receipt count", rows.Err())
				}
				if err := rows.Scan(&got); err != nil || got != want {
					t.Fatalf("receipt rows=%d, want %d: %v", got, want, err)
				}
			}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/issue-records/{id}/comments", s.issueRecordAlias(func(w http.ResponseWriter, r *http.Request) {
				credential, ok := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
				entered++
				if entered > wantEntries || !ok || credential.sessionToken == "" || credential.apiKey != nil || credential.userID != guest.ID ||
					authUser(r).ID != guest.ID || r.PathValue("id") != target.ID || store.CommentCreationKey(r.Context()) != "" {
					t.Fatalf("unexpected comment entry %d or incorrect session or issue", entered)
				}
				if scenario == "keyed-grant" {
					workspace, key, ok := s.httpCreateReceiptKey(w, r, r.Header.Get("Idempotency-Key"))
					if !ok || workspace != ws || key == "" {
						t.Fatal("unexpected receipt scope")
					}
					receiptKey = key
					checkReceipt(1)
				}
				if entered == 1 {
					session = credential.sessionToken
				} else {
					if credential.sessionToken != session {
						t.Fatal("comment retry changed the session")
					}
					// Check the failed attempt before the next peer write can
					// change the notification or delivery baseline.
					checkCommentAuthorityDelta(t, before, read(), guest.ID, domain.Comment{}, 0)
				}
				epoch, err := repo.AuthzEpoch(t.Context(), wid)
				if err != nil || epoch == "" {
					t.Fatal("missing authorization epoch", err)
				}
				changeOtherGrant := scenario == "grant-churn" || scenario == "keyed-grant" || scenario == "other-grant" && entered == 1
				switch scenario {
				case "other-issue":
					updateOther()
				case "downgrade":
					grant(peerHost.URL, target.ID, "viewer")
				}
				if changeOtherGrant {
					// A different role on each entry forces a real epoch change
					// without changing the target's direct commenter grant.
					role := "viewer"
					if entered == 2 {
						role = "commenter"
					}
					grant(peerHost.URL, other.ID, role)
				}
				current, err := repo.AuthzEpoch(t.Context(), wid)
				if err != nil || current == "" || (current != epoch) != (scenario == "downgrade" || changeOtherGrant) {
					t.Fatalf("unexpected authority transition: changed=%t err=%v", current != epoch, err)
				}
				if scenario == "downgrade" {
					checkInputs("viewer")
				} else {
					checkInputs("commenter")
				}
				before = read()
				holds := commentAuthorityDiscussionHolds()
				s.createComment(w, r)
				delta := commentAuthorityDiscussionHolds() - holds
				t.Logf("driver=%s completed discussion writeMu holds=%d", config.Driver, delta)
				if scenario != "identifier" && delta != 0 {
					t.Errorf("native comment took the discussion write lock %d times", delta)
				}
			}))
			api := s.limitAuthenticatedAPI(s.withHTTPCreateReceipts(mux, mux))
			handler := s.projectionGate.holdProjections(s.withColdMetadataRouteMux(mux, s.authenticate(api)))
			w := httptest.NewRecorder()
			serve := requestBodyBudget(markInteractiveWrites(handler))
			serve.ServeHTTP(w, request())
			if entered == 0 {
				t.Fatalf("initial commenter did not reach the write boundary, status=%d", w.Code)
			}
			if entered != wantEntries {
				t.Errorf("comment entries=%d, want %d, status=%d", entered, wantEntries, w.Code)
			}
			after := read()
			want, code := 1, http.StatusCreated
			if scenario == "downgrade" {
				want, code = 0, http.StatusForbidden
			} else if scenario == "grant-churn" || scenario == "keyed-grant" {
				want, code = 0, http.StatusServiceUnavailable
				if w.Header().Get("Retry-After") == "" {
					t.Error("missing Retry-After on a rolled back comment")
				}
			}
			if w.Code != code {
				t.Errorf("comment status=%d, want %d", w.Code, code)
			}
			var saved domain.Comment
			if want == 1 && (json.Unmarshal(w.Body.Bytes(), &saved) != nil || saved.ID == "" || saved.User.ID != guest.ID ||
				saved.Body != body || saved.ParentID != nil || saved.Version != 1) {
				t.Error("response does not contain the expected comment")
			}
			checkCommentAuthorityDelta(t, before, after, guest.ID, saved, want)
			if scenario == "keyed-grant" {
				// A definite refusal must release the original claim.
				checkReceipt(0)
			}
			if scenario == "other-grant" {
				header := w.Result().Header
				if header.Get("X-RateLimit-Requests-Limit") != "1" || header.Get("X-RateLimit-Requests-Remaining") != "0" ||
					header.Get("X-RateLimit-Requests-Reset") == "" || header.Get("X-Complexity") == "" {
					t.Error("retried comment lost the original rate limit headers")
				}
				again := httptest.NewRecorder()
				serve.ServeHTTP(again, request())
				if again.Code != http.StatusTooManyRequests || again.Header().Get("Retry-After") == "" || entered != wantEntries {
					t.Errorf("next request status=%d, entries=%d, expected rate limit before the handler", again.Code, entered)
				}
				checkCommentAuthorityDelta(t, after, read(), guest.ID, domain.Comment{}, 0)
			}
			if scenario == "downgrade" {
				again := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(again, request())
				if again.Code != http.StatusForbidden {
					t.Errorf("fresh viewer request returned %d", again.Code)
				}
				checkCommentAuthorityDelta(t, after, read(), guest.ID, domain.Comment{}, 0)
			}
		})
	}
}

// The process-wide counter observes completed acquisitions, not their duration
// or whether a particular instruction ran under the lock. Keep this test serial.
func commentAuthorityDiscussionHolds() int64 {
	var count int64
	for name, values := range store.WriteLockHoldsSnapshot() {
		if strings.HasPrefix(name, "mutateBoundedIssueDiscussion") {
			count += values[0]
		}
	}
	return count
}

type commentAuthorityState struct {
	comments, activities, events, notices, deliveries map[string]string
}

func readCommentAuthorityState(t *testing.T, db *scaleDatabase, workspace, workspaceID, issue string) commentAuthorityState {
	t.Helper()
	state := commentAuthorityState{
		comments: map[string]string{}, activities: map[string]string{}, events: map[string]string{},
		notices: map[string]string{}, deliveries: map[string]string{},
	}
	// The workspace is created for this subtest. Include all deliveries
	// because their resource_id is empty, even for an issue notification.
	rows := db.query(t, `SELECT kind,resource_id,id,data FROM workspace_content_records
		WHERE workspace_key=? AND kind IN ('comment','activity','notification','delivery')`, workspace)
	defer rows.Close()
	for rows.Next() {
		var kind, resource, id string
		var raw []byte
		if err := rows.Scan(&kind, &resource, &id, &raw); err != nil {
			t.Fatal(err)
		}
		switch kind {
		case "comment":
			if resource == issue {
				state.comments[id] = string(raw)
			}
		case "activity":
			if resource == issue {
				state.activities[id] = string(raw)
			}
		case "notification":
			state.notices[resource+"\x00"+id] = string(raw)
		case "delivery":
			state.deliveries[resource+"\x00"+id] = string(raw)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// Count even unsequenced events so a failed attempt cannot hide a
	// committed row behind a delayed cursor.
	events := db.query(t, `SELECT id,aggregate_id,COALESCE(actor_id,''),payload FROM domain_events
		WHERE workspace_id=? AND event_type='comment.created'`, workspaceID)
	defer events.Close()
	for events.Next() {
		var id, target, actor string
		var raw []byte
		if err := events.Scan(&id, &target, &actor, &raw); err != nil {
			t.Fatal(err)
		}
		if target != issue {
			t.Fatal("comment event on another issue")
		}
		state.events[id] = actor + "\x00" + string(raw)
	}
	if err := events.Err(); err != nil {
		t.Fatal(err)
	}
	return state
}

func checkCommentAuthorityDelta(t *testing.T, before, after commentAuthorityState, actor string, saved domain.Comment, want int) {
	t.Helper()
	added := func(kind string, old, current map[string]string, expected int) string {
		t.Helper()
		for key, raw := range old {
			if current[key] != raw {
				t.Errorf("existing %s row changed or disappeared", kind)
			}
		}
		var n int
		var result string
		for key, raw := range current {
			if _, exists := old[key]; !exists {
				result = raw
				n++
			}
		}
		if n != expected {
			t.Errorf("new %s rows=%d, want %d", kind, n, expected)
		}
		return result
	}
	encoded := added("comment", before.comments, after.comments, want)
	timeline := added("activity", before.activities, after.activities, want)
	event := added("event", before.events, after.events, want)
	added("notification", before.notices, after.notices, 0)
	added("delivery", before.deliveries, after.deliveries, 0)
	if want == 0 {
		return
	}
	var comment domain.Comment
	if json.Unmarshal([]byte(encoded), &comment) != nil || comment.ID != saved.ID || after.comments[saved.ID] != encoded ||
		comment.User.ID != actor || comment.Body != saved.Body {
		t.Error("stored comment does not match the response")
	}
	var activity domain.ActivityEvent
	if json.Unmarshal([]byte(timeline), &activity) != nil || activity.Type != "comment.created" ||
		activity.Metadata["commentId"] != saved.ID || activity.Actor.ID != actor {
		t.Error("activity does not identify the created comment and actor")
	}
	author, payload, ok := strings.Cut(event, "\x00")
	var created commentEventPayload
	if !ok || author != actor || json.Unmarshal([]byte(payload), &created) != nil || created.CommentID != saved.ID || created.Body != saved.Body {
		t.Error("event does not identify the created comment and actor")
	}
}

// The target exists at authorization and is removed before the native
// snapshot starts. Keep the same session and policy throughout the request.
func TestIssueCommentCreationHTTPDeletedTarget(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws, wid := f.data.Workspace.URLKey, f.data.Workspace.ID
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		domain.IssueCreateInput{Title: "Comment target", TeamID: f.data.Teams[0].ID}, ws, http.StatusCreated)
	path := "/api/issue-records/" + issue.ID
	s := f.service
	mux := http.NewServeMux()
	entered := 0
	mux.HandleFunc("POST /api/issue-records/{id}/comments", s.issueRecordAlias(func(w http.ResponseWriter, r *http.Request) {
		entered++
		read, _ := r.Context().Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
		credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
		if read == nil || entered != 1 || r.PathValue("id") != issue.ID {
			t.Fatal("expected one authorized comment")
		}
		if _, ok := read.WithNativeCommentNotifications(r.Context(), credential.sessionToken, issue.ID, domain.CommentCreateInput{Body: "Once"}, func(*domain.Bootstrap) {}); !ok {
			t.Fatal("expected native comment preparation")
		}
		before, err := repo.AuthzEpoch(t.Context(), wid)
		if err != nil || before == "" {
			t.Fatalf("read policy: %v", err)
		}
		deleted := resourceAccessScaleRead(t, f, f.admin, "", http.MethodDelete, path, ws)
		if deleted.Code != http.StatusNoContent {
			t.Fatalf("delete status=%d", deleted.Code)
		}
		if after, err := repo.AuthzEpoch(t.Context(), wid); err != nil || before != after {
			t.Fatalf("expected unchanged policy after delete: %v", err)
		}
		s.createComment(w, r)
	}))
	api := s.limitAuthenticatedAPI(s.withHTTPCreateReceipts(mux, mux))
	handler := s.projectionGate.holdProjections(s.withColdMetadataRouteMux(mux, s.authenticate(api)))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, f.host.URL+path+"/comments", strings.NewReader(`{"body":"Once"}`))
	req.RequestURI = req.URL.Path
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Workspace-Key", ws)
	for _, cookie := range f.admin.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	requestBodyBudget(markInteractiveWrites(handler)).ServeHTTP(w, req)
	if entered != 1 || w.Code != http.StatusNotFound {
		t.Fatalf("entries=%d status=%d body=%s", entered, w.Code, w.Body)
	}
}
