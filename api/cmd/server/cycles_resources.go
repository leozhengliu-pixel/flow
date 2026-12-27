package main

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

var cycleCapacityWeekdays = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

func validCycleCapacityDay(cycle domain.Cycle, day string) bool {
	day = strings.ToLower(strings.TrimSpace(day))
	if slices.Contains(cycleCapacityWeekdays, day) {
		return true
	}
	parsed, err := time.Parse("2006-01-02", day)
	if err != nil {
		return false
	}
	start, end := cycle.StartsAt.UTC().Truncate(24*time.Hour), cycle.EndsAt.UTC().Truncate(24*time.Hour)
	return !parsed.Before(start) && !parsed.After(end)
}

func (s *server) getCycleCapacity(w http.ResponseWriter, r *http.Request) {
	data, err := s.workspaceDataWithError(r)
	if workspaceProjectionFailed(w, data.Workspace.ID, err) {
		return
	}
	if target, err := cycleByID(&data, r.PathValue("id")); err == nil {
		team := target.TeamID
		data.Cycles = slices.DeleteFunc(data.Cycles, func(c domain.Cycle) bool { return c.TeamID != team })
	}
	if err := s.decorateCycleCapacity(r.Context(), &data); err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	cycle, err := cycleByID(&data, r.PathValue("id"))
	if err != nil {
		respondMutation(w, err, http.StatusNotFound, nil)
		return
	}
	members := make([]map[string]any, 0)
	dates := make([]string, 0)
	for cursor := cycle.StartsAt.UTC().Truncate(24 * time.Hour); !cursor.After(cycle.EndsAt.UTC().Truncate(24 * time.Hour)); cursor = cursor.AddDate(0, 0, 1) {
		dates = append(dates, cursor.Format("2006-01-02"))
	}
	memberships := data.TeamMembers
	if len(memberships) == 0 {
		for _, user := range data.Users {
			memberships = append(memberships, domain.TeamMember{TeamID: cycle.TeamID, UserID: user.ID})
		}
	}
	for _, member := range memberships {
		if member.TeamID != cycle.TeamID {
			continue
		}
		for _, user := range data.Users {
			if user.ID != member.UserID {
				continue
			}
			values := map[string]int{}
			for _, day := range cycleCapacityWeekdays {
				values[day] = cycle.CapacityByMember[member.UserID][day]
			}
			for _, day := range dates {
				if value, ok := cycle.CapacityByMember[member.UserID][day]; ok {
					values[day] = value
				}
			}
			members = append(members, map[string]any{"user": user, "capacity": values})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"cycleId": cycle.ID, "capacity": cycle.Capacity, "capacityOverride": cycle.CapacityOverride, "capacityAutomatic": cycle.CapacityAutomatic, "capacitySource": cycle.CapacitySource, "weekdays": cycleCapacityWeekdays, "dates": dates, "members": members})
}

func (s *server) updateCycleCapacity(w http.ResponseWriter, r *http.Request) {
	var input struct {
		// capacity: the override; null or 0 returns to the automatic capacity.
		Capacity         domain.OptionalInt        `json:"capacity,omitzero"`
		CapacityByMember map[string]map[string]int `json:"capacityByMember"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if !input.Capacity.Set && input.CapacityByMember == nil {
		writeError(w, http.StatusBadRequest, "capacity or capacityByMember is required")
		return
	}
	id := r.PathValue("id")
	var updated domain.Cycle
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "cycle.capacity_updated", id, input, func(data *domain.Bootstrap) error {
		cycle, err := cycleByID(data, id)
		if err != nil {
			return err
		}
		before := *cycle
		if input.Capacity.Set {
			if err := setCycleCapacityOverride(cycle, input.Capacity.Value); err != nil {
				return err
			}
		}
		if input.CapacityByMember != nil {
			for userID, days := range input.CapacityByMember {
				if len(data.TeamMembers) > 0 && !slices.ContainsFunc(data.TeamMembers, func(member domain.TeamMember) bool { return member.TeamID == cycle.TeamID && member.UserID == userID }) {
					return errInvalid
				}
				if len(data.TeamMembers) == 0 && !slices.ContainsFunc(data.Users, func(user domain.User) bool { return user.ID == userID }) {
					return errInvalid
				}
				for day, value := range days {
					if value < 0 || value > 24 || !validCycleCapacityDay(*cycle, day) {
						return errInvalid
					}
				}
			}
			cycle.CapacityByMember = map[string]map[string]int{}
			for userID, days := range input.CapacityByMember {
				cycle.CapacityByMember[userID] = map[string]int{}
				for day, value := range days {
					cycle.CapacityByMember[userID][strings.ToLower(day)] = value
				}
			}
		}
		if unchangedEdit(before, *cycle) {
			updated = s.cycleForViewer(r, data, before)
			return store.ErrNoMutation
		}
		cycle.UpdatedAt = time.Now().UTC()
		updated = s.cycleForViewer(r, data, *cycle)
		return nil
	})
	s.respondCycle(w, r, err, updated)
}

// Resolve the resource in the same snapshot as the cycle. Older resources
// can refer to a document by a current or previous slug.
func (s *server) cycleDocument(r *http.Request, data *domain.Bootstrap, id string) *domain.Document {
	if id == "" {
		return nil
	}
	doc, err := documentByID(data, id)
	if err != nil || s.requestDocumentRole(r.Context(), *data, *doc) == "none" || apiKeyDocumentOutsideScope(r, *data, *doc) {
		return nil
	}
	return doc
}

// Filter only the response copy. The stored cycle keeps its full resource list.
func (s *server) cycleForViewer(r *http.Request, data *domain.Bootstrap, cycle domain.Cycle) domain.Cycle {
	return filterCycleDocuments(cycle, func(id string) bool { return s.cycleDocument(r, data, id) != nil })
}

func filterCycleDocuments(cycle domain.Cycle, readable func(string) bool) domain.Cycle {
	if slices.ContainsFunc(cycle.Resources, func(item domain.CycleResource) bool { return item.Type == "document" }) {
		cycle.Resources = slices.DeleteFunc(slices.Clone(cycle.Resources), func(item domain.CycleResource) bool {
			return item.Type == "document" && !readable(item.DocumentID)
		})
	}
	return cycle
}

func (s *server) filterCycleResources(r *http.Request, data *domain.Bootstrap) {
	copied := false
	for i, cycle := range data.Cycles {
		visible := s.cycleForViewer(r, data, cycle)
		if len(visible.Resources) == len(cycle.Resources) {
			continue
		}
		if !copied {
			data.Cycles = slices.Clone(data.Cycles)
			copied = true
		}
		data.Cycles[i] = visible
	}
}

func (s *server) createCycleResource(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Type       string `json:"type"`
		Title      string `json:"title"`
		URL        string `json:"url"`
		DocumentID string `json:"documentId"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	input.Type, input.Title, input.URL, input.DocumentID = strings.TrimSpace(input.Type), strings.TrimSpace(input.Title), strings.TrimSpace(input.URL), strings.TrimSpace(input.DocumentID)
	if !slices.Contains([]string{"link", "document"}, input.Type) {
		writeError(w, http.StatusBadRequest, "resource type must be link or document")
		return
	}
	if input.Type == "link" {
		parsed, err := url.ParseRequestURI(input.URL)
		if err != nil || parsed.Host == "" || parsed.Scheme != "http" && parsed.Scheme != "https" {
			writeError(w, http.StatusBadRequest, "a valid link URL is required")
			return
		}
		if input.Title == "" {
			input.Title = parsed.Host
		}
	}
	id := r.PathValue("id")
	var resource domain.CycleResource
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "cycle.resource_created", id, input, func(data *domain.Bootstrap) error {
		cycle, err := cycleByID(data, id)
		if err != nil {
			return err
		}
		if input.Type == "document" {
			document := s.cycleDocument(r, data, input.DocumentID)
			if document == nil {
				return errInvalid
			}
			input.Title, input.URL = documentDisplayTitle(document.Title), documentPathForResource(data.Workspace.URLKey, document.SlugID)
		}
		now := time.Now().UTC()
		resource = domain.CycleResource{ID: idgen.New("cycle_resource_"), Type: input.Type, Title: input.Title, URL: input.URL, DocumentID: input.DocumentID, CreatedAt: now}
		cycle.Resources = append(cycle.Resources, resource)
		cycle.UpdatedAt = now
		return nil
	})
	respondMutation(w, err, http.StatusCreated, resource)
}

func (s *server) deleteCycleResource(w http.ResponseWriter, r *http.Request) {
	id, resourceID := r.PathValue("id"), r.PathValue("resourceId")
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "cycle.resource_deleted", id, map[string]string{"resourceId": resourceID}, func(data *domain.Bootstrap) error {
		cycle, err := cycleByID(data, id)
		if err != nil {
			return err
		}
		before := len(cycle.Resources)
		cycle.Resources = slices.DeleteFunc(cycle.Resources, func(item domain.CycleResource) bool { return item.ID == resourceID })
		if before == len(cycle.Resources) {
			return errNotFound
		}
		cycle.UpdatedAt = time.Now().UTC()
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) cycleCalendarToken(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var feedURL string
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "cycle.calendar_token_requested", id, nil, func(data *domain.Bootstrap) error {
		cycle, err := cycleByID(data, id)
		if err != nil {
			return err
		}
		if cycle.CalendarToken == "" {
			cycle.CalendarToken, err = randomSecret("flow_cycle_")
			if err != nil {
				return err
			}
		}
		feedURL = fmt.Sprintf("/api/calendar/cycles/%s.ics?token=%s", url.PathEscape(cycle.ID), url.QueryEscape(cycle.CalendarToken))
		return nil
	})
	respondMutation(w, err, http.StatusOK, map[string]string{"url": feedURL})
}

func (s *server) cycleCalendar(w http.ResponseWriter, r *http.Request) {
	id, token := strings.TrimSuffix(r.PathValue("id"), ".ics"), r.URL.Query().Get("token")
	cycle, found, err := s.store.CycleForCalendar(r.Context(), id, token)
	if err != nil {
		if !writeStoreReadUnavailable(w, err) {
			writeError(w, http.StatusServiceUnavailable, "Calendar is temporarily unavailable")
		}
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="cycle-%d.ics"`, cycle.Number))
	fmt.Fprintf(w, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Flow//Cycles//EN\r\nBEGIN:VEVENT\r\nUID:%s@flow\r\nDTSTART;VALUE=DATE:%s\r\nDTEND;VALUE=DATE:%s\r\nSUMMARY:%s\r\nDESCRIPTION:%s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", escapeICS(cycle.ID), cycle.StartsAt.UTC().Format("20060102"), cycle.EndsAt.AddDate(0, 0, 1).UTC().Format("20060102"), escapeICS(cycle.Name), escapeICS(cycle.Description))
}

func escapeICS(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, ";", "\\;")
	value = strings.ReplaceAll(value, ",", "\\,")
	return strings.ReplaceAll(strings.ReplaceAll(value, "\r", ""), "\n", "\\n")
}

func documentPathForResource(workspace, slug string) string {
	return "/" + url.PathEscape(workspace) + "/document/" + url.PathEscape(slug)
}
