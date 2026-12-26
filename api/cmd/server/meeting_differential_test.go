package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Reference handlers use the full viewer projection and unscoped writer.
func (s *server) fullCreateMeeting(w http.ResponseWriter, r *http.Request) {
	var input meetingInput
	if !decodeJSON(w, r, &input) || input.Title == nil {
		return
	}
	data, _, _ := s.store.BootstrapForUser(r.Context(), workspaceKey(r), authUser(r).ID)
	filterBootstrapForAPIKey(&data, r)
	if !allowContentMutation(w, data) {
		return
	}
	now := time.Now().UTC()
	item := domain.Meeting{ID: opaqueID("meeting_"), OrganizerID: viewerID(s, data, r), AttendeeIDs: []string{}, TeamIDs: []string{}, ProjectIDs: []string{}, IssueIDs: []string{}, SubscriberIDs: []string{}, DurationMins: 30, CreatedAt: now, UpdatedAt: now}
	applyMeetingInput(&item, input)
	if err := validateMeeting(data, &item); err != nil {
		respondMutation(w, err, http.StatusCreated, nil)
		return
	}
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "meeting.created", item.ID, input, func(next *domain.Bootstrap) error {
		if err := refuseNewFormerMemberMentions(next, nil, []any{input.DescriptionData, input.NotesData}); err != nil {
			return err
		}
		values := settingCollection[domain.Meeting](*next, meetingsSettingsKey)
		values = append(values, item)
		saveSettingCollection(next, meetingsSettingsKey, values)
		appendContentFeed(next, domain.FeedItem{ID: opaqueID("feed_"), Type: "meeting.created", ActorID: item.OrganizerID, ResourceType: "meeting", ResourceID: item.ID, TeamIDs: item.TeamIDs, Title: item.Title, Body: item.Description, CreatedAt: now})
		return nil
	})
	respondMutation(w, err, http.StatusCreated, item)
}

func (s *server) fullUpdateMeeting(w http.ResponseWriter, r *http.Request) {
	var input meetingInput
	if !decodeJSON(w, r, &input) {
		return
	}
	data, _, _ := s.store.BootstrapForUser(r.Context(), workspaceKey(r), authUser(r).ID)
	filterBootstrapForAPIKey(&data, r)
	if !allowContentMutation(w, data) {
		return
	}
	viewer := viewerID(s, data, r)
	var updated domain.Meeting
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "meeting.updated", r.PathValue("id"), input, func(next *domain.Bootstrap) error {
		items := settingCollection[domain.Meeting](*next, meetingsSettingsKey)
		i := slices.IndexFunc(items, func(v domain.Meeting) bool { return v.ID == r.PathValue("id") })
		if i < 0 {
			return errNotFound
		}
		if items[i].OrganizerID != viewer && !workspaceAdminRole(next.ViewerRole) {
			return errNotFound
		}
		before := jsonSnapshot(items[i])
		if err := refuseNewFormerMemberMentions(next, items[i].DescriptionData, input.DescriptionData); err != nil {
			return err
		}
		if err := refuseNewFormerMemberMentions(next, items[i].NotesData, input.NotesData); err != nil {
			return err
		}
		applyMeetingInput(&items[i], input)
		if err := validateMeeting(*next, &items[i]); err != nil {
			return err
		}
		if unchangedJSON(before, items[i]) {
			updated = items[i]
			return store.ErrNoMutation
		}
		items[i].UpdatedAt = time.Now().UTC()
		updated = items[i]
		saveSettingCollection(next, meetingsSettingsKey, items)
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) fullDeleteMeeting(w http.ResponseWriter, r *http.Request) {
	data, _, _ := s.store.BootstrapForUser(r.Context(), workspaceKey(r), authUser(r).ID)
	filterBootstrapForAPIKey(&data, r)
	if !allowContentMutation(w, data) {
		return
	}
	viewer := viewerID(s, data, r)
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "meeting.deleted", r.PathValue("id"), nil, func(next *domain.Bootstrap) error {
		items := settingCollection[domain.Meeting](*next, meetingsSettingsKey)
		i := slices.IndexFunc(items, func(v domain.Meeting) bool { return v.ID == r.PathValue("id") })
		if i < 0 {
			return errNotFound
		}
		if items[i].OrganizerID != viewer && !workspaceAdminRole(next.ViewerRole) {
			return errNotFound
		}
		items = append(items[:i], items[i+1:]...)
		saveSettingCollection(next, meetingsSettingsKey, items)
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func TestMeetingWritesDifferential(t *testing.T) {
	f := scaleTeamCreateSetup(t)
	ws := f.data.Workspace.URLKey
	admin, organizer := f.principals[1].user, f.principals[2].user
	guest, other := f.principals[3].user, f.principals[4].user
	// Suspend a separate member so both non-admin actors can still write.
	_, former := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Former attendee", "former-"+ws+"@example.test", "member", f.public)
	if err := f.repository.SuspendMember(t.Context(), f.data.Workspace.ID, former.ID); err != nil {
		t.Fatal(err)
	}
	mention := mentioningDocument("Planning ", former.ID)
	f.editBaseline = func(data *domain.Bootstrap) {
		at := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
		saveSettingCollection(data, meetingsSettingsKey, []domain.Meeting{{
			ID: "existing", Title: "Existing", OrganizerID: organizer.ID, StartsAt: at, DurationMins: 30,
			DescriptionData: mention, IssueIDs: []string{f.visible.ID}, CreatedAt: at, UpdatedAt: at,
		}})
	}
	run := func(source string, full bool) string {
		t.Helper()
		var createdID string
		got, started := f.coldWritersRun(t, source, []string{"settings"}, func(s *server) string {
			create, edit, remove := s.createMeeting, s.updateMeeting, s.deleteMeeting
			if full {
				create, edit, remove = s.fullCreateMeeting, s.fullUpdateMeeting, s.fullDeleteMeeting
			}
			var answers []any
			call := func(user domain.User, key *domain.APIKey, method, id string, body map[string]any, want int) *httptest.ResponseRecorder {
				t.Helper()
				r := f.literalRequest(user, key, body)
				r.Method, r.URL.Path = method, "/api/meetings"
				handler := create
				if id != "" {
					r.URL.Path += "/" + id
					r.SetPathValue("id", id)
					handler = edit
					if method == http.MethodDelete {
						handler = remove
					}
				}
				r, closeOutput := beginRequestResourceReads(r.WithContext(store.WithColdWork(r.Context(), "request")))
				defer closeOutput()
				w := httptest.NewRecorder()
				handler(w, r)
				if w.Code != want {
					t.Fatalf("%s full=%t step %d: %s HTTP %d, want %d", source, full, len(answers), method, w.Code, want)
				}
				answers = append(answers, []any{w.Code, w.Body.String()})
				return w
			}
			input := map[string]any{"title": " Planning ", "startsAt": "2026-03-02T09:00:00Z", "issueIds": []string{f.hidden.ID}}
			call(guest, nil, "POST", "", input, 403)
			call(organizer, nil, "POST", "", input, 400)
			call(admin, &domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{f.public}, Scopes: []string{"write"}}, "POST", "", input, 400)
			input["issueIds"] = []string{f.visible.ID}
			input["notesData"] = mention
			call(organizer, nil, "POST", "", input, 400)
			delete(input, "notesData")
			input["teamIds"] = []string{f.public}
			input["projectIds"] = []string{"triage-p-public"}
			created := call(organizer, nil, "POST", "", input, 201)
			var item domain.Meeting
			if json.Unmarshal(created.Body.Bytes(), &item) != nil || item.OrganizerID != organizer.ID || item.ID == "" {
				t.Fatal("missing meeting or incorrect organizer")
			}
			createdID = item.ID
			attendees := map[string]any{"attendeeIds": []string{admin.ID, organizer.ID, admin.ID}}
			call(guest, nil, "PATCH", item.ID, attendees, 403)
			call(other, nil, "PATCH", item.ID, attendees, 404)
			call(organizer, nil, "PATCH", "missing", attendees, 404)
			call(organizer, nil, "PATCH", item.ID, map[string]any{"issueIds": []string{f.gone.ID}}, 400)
			call(organizer, nil, "PATCH", item.ID, map[string]any{"durationMinutes": 4}, 400)
			call(organizer, nil, "PATCH", item.ID, map[string]any{"notesData": mention}, 400)
			call(organizer, nil, "PATCH", "existing", map[string]any{"descriptionData": mention, "title": "Retained", "issueIds": []string{}}, 200)
			changed := call(organizer, nil, "PATCH", item.ID, attendees, 200)
			unchanged := call(organizer, nil, "PATCH", item.ID, attendees, 200)
			if changed.Body.String() != unchanged.Body.String() {
				t.Fatal("unchanged attendee edit changed the response")
			}
			call(admin, nil, "PATCH", item.ID, map[string]any{"issueIds": []string{" " + f.triage.ID + " ", f.triage.ID}}, 200)
			call(guest, nil, "DELETE", "existing", nil, 403)
			call(other, nil, "DELETE", "existing", nil, 404)
			call(admin, nil, "DELETE", "existing", nil, 204)
			call(organizer, nil, "DELETE", "existing", nil, 404)
			return string(discussionRoutesEnvelope(t, answers))
		})
		if len(got.State.Events) != 5 || len(got.Webhooks) != 5 || len(got.Realtime) != 5 {
			t.Fatalf("events=%d webhooks=%d realtime=%d, want five committed writes", len(got.State.Events), len(got.Webhooks), len(got.Realtime))
		}
		var settings map[string]any
		if err := json.Unmarshal(got.Installed["settings"], &settings); err != nil {
			t.Fatal(err)
		}
		feed := store.ContentFeed(settings)
		if len(feed) == 0 || feed[0].ResourceID != createdID || feed[0].ID == "" {
			t.Fatal("missing meeting feed entry")
		}
		issues := f.rows(t, "SELECT id,version,collection_order,data FROM issue_records WHERE workspace_key=? ORDER BY id", ws)
		content := f.rows(t, "SELECT kind,resource_id,id,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id", ws)
		search := f.rows(t, "SELECT field,record_key,content FROM metadata_search_documents WHERE workspace_key=? ORDER BY field,record_key", ws)
		issueSearch := f.rows(t, "SELECT issue_id,content FROM issue_search_documents WHERE workspace_key=? ORDER BY issue_id", ws)
		all := scaleTriageNormalize(t, []any{got, issues, content, search, issueSearch}, started)
		return strings.NewReplacer(createdID, "<meeting>", feed[0].ID, "<feed>").Replace(all)
	}
	want := run("legacy", true)
	for _, source := range []string{"legacy", "warm"} {
		if got := run(source, false); got != want {
			t.Errorf("%s: %s", source, policyFirstDifference(want, got))
		}
	}
}
