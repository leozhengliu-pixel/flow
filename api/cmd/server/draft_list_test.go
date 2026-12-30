package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func draftIDs(drafts []domain.Draft) []string {
	ids := make([]string, 0, len(drafts))
	for _, draft := range drafts {
		ids = append(ids, draft.ID)
	}
	slices.Sort(ids)
	return ids
}

func TestDraftFormAnswersOnTitleEdit(t *testing.T) {
	answers := map[string]any{"steps": "Open"}
	draft := domain.Draft{Type: "issue", Metadata: map[string]any{"templateId": "form", "formValues": answers}}
	input := draftInput{Metadata: map[string]any{"templateId": "form", "title": "Edited"}}
	edited := draft
	applyDraftInput(&edited, input)
	if edited.Metadata["title"] != "Edited" || !reflect.DeepEqual(edited.Metadata["formValues"], answers) {
		t.Fatal("a title edit should keep omitted answers")
	}
	if _, ok := input.Metadata["formValues"]; ok {
		t.Fatal("the input must remain reusable")
	}
	for _, metadata := range []map[string]any{{"templateId": "other"}, {"templateId": "form", "formValues": nil}} {
		edited = draft
		applyDraftInput(&edited, draftInput{Metadata: metadata})
		if edited.Metadata["formValues"] != nil {
			t.Fatal("expected a template switch or explicit clear to remove answers")
		}
	}
}

func TestDraftFormAnswersPrivate(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace, drafts := f.data.Workspace.URLKey, f.host.URL+"/api/drafts"
			member, _ := resourceAccessScaleJoin(t, f, "Draft author", fmt.Sprintf("form-%d@example.test", time.Now().UnixNano()), "member")
			answers := map[string]any{"steps": "FormAnswerNeedle", "devices": []any{"Phone", "Tablet"}}
			input := map[string]any{"type": "issue", "title": "Support", "metadata": map[string]any{"templateId": "form", "formValues": answers}}
			saved := authRequest[domain.Draft](t, member, http.MethodPost, drafts, input, workspace, http.StatusCreated)
			if !reflect.DeepEqual(saved.Metadata["formValues"], answers) || saved.Body != "" {
				t.Fatal("expected answers in draft metadata only")
			}
			answers["steps"] = "FormAnswerNeedle edited"
			authRequest[domain.Draft](t, member, http.MethodPatch, drafts+"/"+saved.ID, input, workspace, http.StatusOK)
			listed := authRequest[[]domain.Draft](t, member, http.MethodGet, drafts, nil, workspace, http.StatusOK)
			if len(listed) != 1 || listed[0].ID != saved.ID || !reflect.DeepEqual(listed[0].Metadata["formValues"], answers) {
				t.Fatal("expected the author's edited answers")
			}
			for _, path := range []string{"/api/drafts", "/api/bootstrap"} {
				raw := authRequest[json.RawMessage](t, f.admin, http.MethodGet, f.host.URL+path, nil, workspace, http.StatusOK)
				if bytes.Contains(raw, []byte("FormAnswerNeedle")) || bytes.Contains(raw, []byte(saved.ID)) {
					t.Fatalf("unexpected member draft in %s", path)
				}
			}
			for _, client := range []*http.Client{member, f.admin} {
				search := authRequest[domain.SearchResponse](t, client, http.MethodGet, f.host.URL+"/api/search?q=FormAnswerNeedle", nil, workspace, http.StatusOK)
				notifications := authRequest[json.RawMessage](t, client, http.MethodGet, f.host.URL+"/api/notifications", nil, workspace, http.StatusOK)
				if len(search.Results) != 0 || bytes.Contains(notifications, []byte("FormAnswerNeedle")) {
					t.Fatal("expected search and notifications to omit form answers")
				}
			}
		})
	}
}

func TestDraftEventFields(t *testing.T) {
	repo := scaleServerStore(t)
	f := resourceAccessScaleFixture(t, repo)
	workspace, drafts := f.data.Workspace.URLKey, f.host.URL+"/api/drafts"
	// Exercise previous values as well as the request fields.
	repo.SetWebhookSink(func(string, domain.DomainEvent) {})
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.events", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: "hook_draft", URL: "https://example.test", Enabled: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	live := make(chan domain.RealtimeEvent, 3)
	repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "draft.created" || event.Type == "draft.updated" {
			live <- event
		}
	})
	var draft domain.Draft
	for _, edit := range []struct {
		method, kind string
		status       int
	}{{http.MethodPost, "draft.created", http.StatusCreated}, {http.MethodPatch, "draft.updated", http.StatusOK}} {
		url := drafts
		if draft.ID != "" {
			url += "/" + draft.ID
		}
		input := map[string]any{"type": "issue", "title": "Title " + edit.kind, "body": "Body " + edit.kind,
			"contentData": map[string]any{"text": "Content " + edit.kind},
			"metadata":    map[string]any{"formValues": map[string]any{"steps": "Answer " + edit.kind}}}
		draft = authRequest[domain.Draft](t, f.admin, edit.method, url, input, workspace, edit.status)
		select {
		case event := <-live:
			var payload map[string]any
			if event.Type != edit.kind || event.AggregateID != draft.ID || json.Unmarshal(event.Payload, &payload) != nil {
				t.Fatal("expected live event", edit.kind)
			}
			entity, _ := payload["entity"].(map[string]any)
			for field, want := range input {
				if !reflect.DeepEqual(payload[field], want) || !reflect.DeepEqual(entity[field], want) {
					t.Fatalf("%s missing live %s", edit.kind, field)
				}
			}
		default:
			t.Fatal("missing live event", edit.kind)
		}
	}
	authRequest[json.RawMessage](t, f.admin, http.MethodDelete, drafts+"/"+draft.ID, nil, workspace, http.StatusNoContent)
	events, err := repo.Events(t.Context(), draft.ID)
	if err != nil || len(events) != 3 {
		t.Fatalf("draft events = %d, %v", len(events), err)
	}
	for _, event := range events {
		var fields map[string]any
		if len(event.PreviousValues) != 0 || json.Unmarshal(event.Payload, &fields) != nil {
			t.Fatalf("unexpected draft event fields for %s", event.Type)
		}
		if event.Type == "draft.deleted" && len(fields) == 0 {
			continue
		}
		if !reflect.DeepEqual(fields, map[string]any{"type": "issue"}) {
			t.Fatalf("expected only draft type for %s", event.Type)
		}
	}
}

func TestDraftDiscardRevision(t *testing.T) {
	f := resourceAccessScaleFixture(t, scaleServerStore(t))
	workspace, drafts := f.data.Workspace.URLKey, f.host.URL+"/api/drafts"
	first := authRequest[domain.Draft](t, f.admin, http.MethodPost, drafts, map[string]string{"body": "First"}, workspace, http.StatusCreated)
	target := drafts + "/" + first.ID
	current := authRequest[domain.Draft](t, f.admin, http.MethodPatch, target, map[string]string{"body": "Edited"}, workspace, http.StatusOK)
	discard := func(d domain.Draft, status int) {
		t.Helper()
		authRequest[json.RawMessage](t, f.admin, http.MethodDelete, target+"?updatedAt="+url.QueryEscape(d.UpdatedAt.Format(time.RFC3339Nano)), nil, workspace, status)
	}
	discard(first, http.StatusConflict)
	listed := authRequest[[]domain.Draft](t, f.admin, http.MethodGet, drafts, nil, workspace, http.StatusOK)
	if len(listed) != 1 || listed[0].Body != current.Body {
		t.Fatalf("drafts after conflict = %#v", listed)
	}
	discard(current, http.StatusNoContent)
	discard(current, http.StatusNotFound)
	authRequest[json.RawMessage](t, f.admin, http.MethodDelete, target, nil, workspace, http.StatusNotFound)
}

func TestDraftDiscardAllRevisions(t *testing.T) {
	f := resourceAccessScaleFixture(t, scaleServerStore(t))
	workspace, drafts := f.data.Workspace.URLKey, f.host.URL+"/api/drafts"
	create := func(body string) domain.Draft {
		t.Helper()
		return authRequest[domain.Draft](t, f.admin, http.MethodPost, drafts, map[string]string{"body": body}, workspace, http.StatusCreated)
	}
	first, second := create("First"), create("Second")
	shown := map[string]map[string]time.Time{"revisions": {first.ID: first.UpdatedAt, second.ID: second.UpdatedAt}}
	later := create("Later")
	current := authRequest[domain.Draft](t, f.admin, http.MethodPatch, drafts+"/"+first.ID, map[string]string{"body": "Edited"}, workspace, http.StatusOK)
	authRequest[json.RawMessage](t, f.admin, http.MethodDelete, drafts, shown, workspace, http.StatusConflict)
	listed := authRequest[[]domain.Draft](t, f.admin, http.MethodGet, drafts, nil, workspace, http.StatusOK)
	if !slices.Equal(draftIDs(listed), draftIDs([]domain.Draft{current, second, later})) || !slices.ContainsFunc(listed, func(d domain.Draft) bool { return d.ID == first.ID && d.Body == current.Body }) {
		t.Fatalf("drafts after conflict = %#v", listed)
	}
	shown["revisions"][first.ID] = current.UpdatedAt
	shown["revisions"]["already-gone"] = current.UpdatedAt
	authRequest[json.RawMessage](t, f.admin, http.MethodDelete, drafts, shown, workspace, http.StatusNoContent)
	events, _, err := f.repository.EventsPage(t.Context(), f.data.Workspace.ID, "all", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(events, func(event domain.DomainEvent) bool { return event.Type == "drafts.deleted" })
	var deleted struct {
		DraftIDs []string `json:"draftIds"`
	}
	if index < 0 || json.Unmarshal(events[index].Payload, &deleted) != nil {
		t.Fatal("expected a draft deletion event")
	}
	slices.Sort(deleted.DraftIDs)
	if !slices.Equal(deleted.DraftIDs, draftIDs([]domain.Draft{first, second})) {
		t.Fatalf("discarded draft IDs = %v", deleted.DraftIDs)
	}
	authRequest[json.RawMessage](t, f.admin, http.MethodDelete, drafts, map[string]any{"revisions": map[string]string{}}, workspace, http.StatusNoContent)
	listed = authRequest[[]domain.Draft](t, f.admin, http.MethodGet, drafts, nil, workspace, http.StatusOK)
	if !slices.Equal(draftIDs(listed), []string{later.ID}) {
		t.Fatalf("remaining drafts = %v", draftIDs(listed))
	}
	delete(shown["revisions"], second.ID)
	shown["revisions"][later.ID] = later.UpdatedAt
	authRequest[json.RawMessage](t, f.admin, http.MethodDelete, drafts, shown, workspace, http.StatusNoContent)
	if got := authRequest[[]domain.Draft](t, f.admin, http.MethodGet, drafts, nil, workspace, http.StatusOK); len(got) != 0 {
		t.Fatalf("remaining drafts with one already gone = %v", draftIDs(got))
	}
	create("Unversioned")
	authRequest[json.RawMessage](t, f.admin, http.MethodDelete, drafts, nil, workspace, http.StatusNoContent)
	if got := authRequest[[]domain.Draft](t, f.admin, http.MethodGet, drafts, nil, workspace, http.StatusOK); len(got) != 0 {
		t.Fatalf("remaining drafts after unversioned discard = %v", draftIDs(got))
	}
}

// GET /api/drafts serves the sidebar's Drafts row on routes whose sync
// surface carries no drafts. It returns the caller's full draft records, the
// same ones the bootstrap carries, and never another member's.
func TestListDraftsReturnsOnlyTheCallersDrafts(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace, drafts := f.data.Workspace.URLKey, f.host.URL+"/api/drafts"
			suffix := fmt.Sprint(time.Now().UnixNano())
			member, memberUser := resourceAccessScaleJoin(t, f, "Draft member", "draft-member-"+suffix+"@example.test", "member")

			mine := authRequest[domain.Draft](t, f.admin, http.MethodPost, drafts, map[string]any{"type": "issue", "title": "Owner draft", "body": "owner body", "metadata": map[string]any{"priority": 2}}, workspace, http.StatusCreated)
			theirs := authRequest[domain.Draft](t, member, http.MethodPost, drafts, map[string]any{"type": "issue", "title": "Member draft", "body": "member body"}, workspace, http.StatusCreated)

			listed := authRequest[[]domain.Draft](t, f.admin, http.MethodGet, drafts, nil, workspace, http.StatusOK)
			if len(listed) != 1 || listed[0].ID != mine.ID || listed[0].UserID != f.data.Viewer.ID || listed[0].Title != "Owner draft" || listed[0].Body != "owner body" || listed[0].Metadata["priority"] != float64(2) {
				t.Fatalf("owner drafts = %#v", listed)
			}
			bootstrap := authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, workspace, http.StatusOK)
			if got, want := draftIDs(listed), draftIDs(bootstrap.Drafts); !slices.Equal(got, want) {
				t.Fatalf("listed drafts %v, bootstrap drafts %v", got, want)
			}
			listed = authRequest[[]domain.Draft](t, member, http.MethodGet, drafts, nil, workspace, http.StatusOK)
			if len(listed) != 1 || listed[0].ID != theirs.ID || listed[0].UserID != memberUser.ID || listed[0].Body != "member body" {
				t.Fatalf("member drafts = %#v", listed)
			}

			// Deleting a draft removes it from the next read.
			authRequest[json.RawMessage](t, member, http.MethodDelete, drafts+"/"+theirs.ID, nil, workspace, http.StatusNoContent)
			if listed := authRequest[[]domain.Draft](t, member, http.MethodGet, drafts, nil, workspace, http.StatusOK); len(listed) != 0 {
				t.Fatalf("member drafts after delete = %#v", listed)
			}

			// No session, or a session outside the workspace, reads nothing.
			authRequest[json.RawMessage](t, authClient(t), http.MethodGet, drafts, nil, workspace, http.StatusUnauthorized)
			outsider, _ := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Draft outsider", "draft-outsider-"+suffix+"@example.test")
			authRequest[json.RawMessage](t, outsider, http.MethodGet, drafts, nil, workspace, http.StatusForbidden)
		})
	}
}

// The read selects the caller's rows in SQL: other members' drafts add no
// statements and no snapshot decoding.
func TestListDraftsWorkIsIndependentOfOtherMembersDrafts(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			authRequest[domain.Draft](t, f.admin, http.MethodPost, f.host.URL+"/api/drafts", map[string]any{"type": "issue", "title": "Owner draft", "body": "owner body"}, workspace, http.StatusCreated)
			counts := store.CountMetadataReadsForTesting()
			measure := func() (int, int64) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, "/api/drafts", nil)
				r.Header.Set("X-Workspace-Key", workspace)
				origin, _ := url.Parse(f.host.URL)
				for _, cookie := range f.admin.Jar.Cookies(origin) {
					r.AddCookie(cookie)
				}
				statements := 0
				r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { statements++ }))
				before := counts().DecodedBytes
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				var listed []domain.Draft
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &listed) != nil || len(listed) != 1 || listed[0].UserID != f.data.Viewer.ID {
					t.Fatalf("GET /api/drafts = %d %s", w.Code, w.Body.String())
				}
				return statements, counts().DecodedBytes - before
			}
			measure() // Warm the session and workspace caches.
			smallStatements, smallDecoded := measure()

			now := time.Now().UTC()
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "draft.list_budget_seed", "", nil, func(data *domain.Bootstrap) error {
				for index := range 300 {
					data.Drafts = append(data.Drafts, domain.Draft{ID: fmt.Sprintf("foreign-draft-%d", index), UserID: fmt.Sprintf("foreign-user-%d", index%7), Type: "issue", Title: "Foreign", Body: "foreign body", CreatedAt: now, UpdatedAt: now})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			measure()
			largeStatements, largeDecoded := measure()
			if largeStatements != smallStatements || largeDecoded > smallDecoded {
				t.Fatalf("GET /api/drafts with 300 foreign drafts: %d statements, %d decoded bytes; with none: %d statements, %d decoded bytes", largeStatements, largeDecoded, smallStatements, smallDecoded)
			}
		})
	}
}

func TestListDraftsCursorPages(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
			member, other := resourceAccessScaleJoin(t, f, "Another writer", fmt.Sprintf("drafts-%d@example.test", time.Now().UnixNano()), "member")
			get := func(client *http.Client, cursor string) *httptest.ResponseRecorder {
				path := "/api/drafts"
				if cursor != "" {
					path += "?cursor=" + url.QueryEscape(cursor)
				}
				return resourceAccessScaleRead(t, f, client, "", http.MethodGet, path, workspace)
			}
			for _, size := range []struct {
				name         string
				first, bytes int
			}{{"rows", 1000, 0}, {"bytes", 16, store.MetadataRecordPageMaxBytes}} {
				t.Run(size.name, func(t *testing.T) {
					var want []string
					rows := []domain.Draft{{ID: "foreign", UserID: other.ID, Type: "issue"}}
					for i := 0; i <= size.first; i++ {
						id := fmt.Sprintf("draft_%s_%04d", size.name, i)
						row := domain.Draft{ID: id, UserID: viewer, Type: "issue"}
						if size.bytes > 0 && i < size.first {
							raw, err := json.Marshal(row)
							if err != nil {
								t.Fatal(err)
							}
							row.Body = string(bytes.Repeat([]byte("x"), size.bytes-len(raw)))
						}
						rows = append(rows, row)
						want = append(want, id)
					}
					if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.drafts", "", nil, func(data *domain.Bootstrap) error {
						data.Drafts = rows
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					var got []string
					cursor := ""
					for page := 0; len(got) < len(want); page++ {
						count := min(100, size.first, len(want)-len(got))
						w := get(f.admin, cursor)
						var drafts []domain.Draft
						if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &drafts) != nil || len(drafts) != count {
							t.Fatalf("page %d status=%d drafts=%d want=%d", page, w.Code, len(drafts), count)
						}
						for _, draft := range drafts {
							if draft.UserID != viewer {
								t.Fatal("unexpected draft owner")
							}
							got = append(got, draft.ID)
						}
						cursor = w.Header().Get("X-Next-Cursor")
						if (cursor != "") != (len(got) < len(want)) {
							t.Fatalf("page %d continuation=%t", page, cursor != "")
						}
						if page == 0 && get(member, cursor).Code != http.StatusBadRequest {
							t.Fatal("cursor accepted for another viewer")
						}
					}
					if !slices.Equal(got, want) {
						t.Fatal("draft order or final record changed")
					}
					if w := get(member, ""); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"id":"foreign"`)) || w.Header().Get("X-Next-Cursor") != "" {
						t.Fatal("unexpected second viewer page")
					}
				})
			}
			if w := get(f.admin, "invalid!"); w.Code != http.StatusBadRequest {
				t.Errorf("invalid cursor returned %d", w.Code)
			}
			t.Run("single large draft", func(t *testing.T) {
				text := string(bytes.Repeat([]byte("x"), 1<<20))
				rows := []domain.Draft{
					{ID: "before", UserID: viewer, Type: "issue"},
					{ID: "large", UserID: viewer, Type: "issue", Body: text, ContentData: map[string]any{"text": text}},
					{ID: "after", UserID: viewer, Type: "issue"},
				}
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.drafts", "", nil, func(data *domain.Bootstrap) error {
					data.Drafts = rows
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				cursor := ""
				for i, want := range rows {
					w := get(f.admin, cursor)
					var page []domain.Draft
					if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page) != 1 || page[0].ID != want.ID || page[0].Body != want.Body || page[0].ContentData["text"] != want.ContentData["text"] {
						t.Fatalf("page %d status=%d drafts=%d", i, w.Code, len(page))
					}
					next := w.Header().Get("X-Next-Cursor")
					if next == cursor || (next == "") != (i == len(rows)-1) {
						t.Fatalf("page %d has incorrect continuation", i)
					}
					cursor = next
				}
			})
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.drafts", "", nil, func(data *domain.Bootstrap) error {
				data.Drafts = []domain.Draft{{ID: "too-large", UserID: viewer, Type: "issue", Body: string(bytes.Repeat([]byte("x"), 4<<20))}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if w := get(f.admin, ""); w.Code != http.StatusBadRequest || w.Header().Get("X-Next-Cursor") != "" {
				t.Errorf("oversize row returned %d with cursor %q", w.Code, w.Header().Get("X-Next-Cursor"))
			}
		})
	}
}
