package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"

	"flow/api/internal/store"
)

func TestCycleResourcesAndCalendarFeed(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	cycle := bootstrap.Cycles[0]
	link := requestJSON[domain.CycleResource](t, handler, http.MethodPost, "/api/cycles/"+cycle.ID+"/resources", map[string]string{"type": "link", "title": "Runbook", "url": "https://example.com/runbook"}, http.StatusCreated)
	if link.Title != "Runbook" || link.URL == "" {
		t.Fatalf("cycle link=%#v", link)
	}
	if len(bootstrap.Documents) > 0 {
		document := requestJSON[domain.CycleResource](t, handler, http.MethodPost, "/api/cycles/"+cycle.ID+"/resources", map[string]string{"type": "document", "documentId": bootstrap.Documents[0].ID}, http.StatusCreated)
		if document.DocumentID != bootstrap.Documents[0].ID || !strings.Contains(document.URL, "/document/") {
			t.Fatalf("cycle document=%#v", document)
		}
	}
	feed := requestJSON[map[string]string](t, handler, http.MethodPost, "/api/cycles/"+cycle.ID+"/calendar-token", nil, http.StatusOK)
	if !strings.Contains(feed["url"], ".ics?token=") {
		t.Fatalf("calendar feed=%#v", feed)
	}
	request := httptest.NewRequest(http.MethodGet, feed["url"], nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "BEGIN:VCALENDAR") || response.Header().Get("Content-Type") != "text/calendar; charset=utf-8" {
		t.Fatalf("calendar status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	public := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	if public.Cycles[0].CalendarToken != "" {
		t.Fatal("bootstrap leaked cycle calendar token")
	}
	requestJSON[any](t, handler, http.MethodDelete, "/api/cycles/"+cycle.ID+"/resources/"+link.ID, nil, http.StatusNoContent)
}

func TestCycleCapacityMatrixLifecycle(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	cycle := bootstrap.Cycles[0]
	var memberID string
	for _, member := range bootstrap.TeamMembers {
		if member.TeamID == cycle.TeamID {
			memberID = member.UserID
			break
		}
	}
	if memberID == "" {
		memberID = bootstrap.Viewer.ID
		if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), bootstrap.Workspace.URLKey, "test.cycle_member", cycle.TeamID, nil, func(data *domain.Bootstrap) error {
			data.TeamMembers = append(data.TeamMembers, domain.TeamMember{TeamID: cycle.TeamID, UserID: memberID, Role: "member", JoinedAt: time.Now().UTC()})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	updated := requestJSON[domain.Cycle](t, handler, http.MethodPut, "/api/cycles/"+cycle.ID+"/capacity", map[string]any{
		"capacity":         24,
		"capacityByMember": map[string]any{memberID: map[string]int{"mon": 6, "tue": 5}},
	}, http.StatusOK)
	if updated.Capacity != 24 || updated.CapacityByMember[memberID]["mon"] != 6 || updated.CapacityByMember[memberID]["tue"] != 5 {
		t.Fatalf("updated capacity=%#v", updated)
	}
	result := requestJSON[map[string]any](t, handler, http.MethodGet, "/api/cycles/"+cycle.ID+"/capacity", nil, http.StatusOK)
	if result["cycleId"] != cycle.ID {
		t.Fatalf("capacity response=%#v", result)
	}
}

func TestCycleCalendarFollowsTeamAccess(t *testing.T) {
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
		now := time.Now().UTC()
		setTeam := func(private bool, access string, retired *time.Time) {
			t.Helper()
			err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.calendar_team", team, nil, func(data *domain.Bootstrap) error {
				if len(data.Cycles) == 0 {
					data.Cycles = []domain.Cycle{{ID: "calendar-cycle", TeamID: team, Name: "Planning", StartsAt: now, EndsAt: now.AddDate(0, 0, 7)}}
				}
				data.Teams[0].Private, data.Teams[0].RetiredAt = private, retired
				settings := data.TeamSettings[team]
				settings.Access = access
				data.TeamSettings[team] = settings
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		setTeam(false, "public", nil)
		data := authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, workspace, http.StatusOK)
		cycle := data.Cycles[0]
		feed := authRequest[map[string]string](t, f.admin, http.MethodPost, f.host.URL+"/api/cycles/"+cycle.ID+"/calendar-token", nil, workspace, http.StatusOK)
		read := func(want int) string {
			t.Helper()
			w := resourceAccessScaleRead(t, f, nil, "", http.MethodGet, feed["url"], "")
			if w.Code != want {
				t.Errorf("calendar status %d, want %d", w.Code, want)
			}
			return w.Body.String()
		}
		initial := read(http.StatusOK)
		if !strings.Contains(initial, "UID:"+cycle.ID+"@flow") {
			t.Fatal("missing calendar event")
		}
		setTeam(true, "private", nil)
		read(http.StatusNotFound)
		setTeam(false, "restricted", nil)
		read(http.StatusNotFound)
		setTeam(false, "public", &now)
		read(http.StatusNotFound)
		setTeam(false, "public", nil)
		if read(http.StatusOK) != initial {
			t.Error("reopened feed changed")
		}
	})
}
