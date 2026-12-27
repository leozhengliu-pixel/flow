package main

import (
	"cmp"
	"net/http"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// These legacy reads can use the paged projection handed off by authorization.
func legacyPagedMetadataReadRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	return r.URL.Path == "/api/identity-providers" || r.URL.Path == "/api/integrations"
}

// filterPagedMeetingsForAPIKey is filterBootstrapForAPIKey over the paged
// projection. A limited key reads a meeting when it reads all its issues; only
// the meeting list and the feed name meetings, so only they look the issues up.
func (s *server) filterPagedMeetingsForAPIKey(data *domain.Bootstrap, r *http.Request) error {
	key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	var meetings store.LinkedMeetings
	if r.Method == http.MethodGet && ok && apiKeyTeamRestrictionSelected(key) && (r.URL.Path == "/api/meetings" || r.URL.Path == "/api/feed") {
		meetings = store.SetAsideLinkedMeetings(data.Settings, key.TeamIDs...)
	}
	filterBootstrapForAPIKey(data, r)
	if len(meetings.IssueIDs) == 0 {
		return nil
	}
	_, access, err := s.store.IssueQueryAccess(r.Context(), data.Workspace.URLKey, authUser(r).ID)
	if err != nil {
		return err
	}
	readable, err := s.store.VisibleIssueRecordIDs(r.Context(), store.IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &access, AllowedTeamIDs: append([]string{}, key.TeamIDs...)}, meetings.IssueIDs)
	if err == nil {
		meetings.Restore(data.Settings, readable)
	}
	return err
}

func metadataReadRequest(r *http.Request) bool {
	p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(p) < 2 {
		return false
	}
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && (r.URL.Path == "/api/issue-templates" || len(p) == 4 && (p[1] == "cycles" && p[3] == "capacity" || p[1] == "teams" && p[3] == "templates")) {
		return true
	}
	if r.Method == http.MethodGet {
		switch r.URL.Path {
		// The feed names posts, meetings and dashboards, so it reads the same
		// projection as their lists.
		case "/api/workflows", "/api/dashboards", "/api/posts", "/api/meetings", "/api/feed", "/api/ai/conversations", "/api/customer-taxonomy", "/api/integrations/file-preview", "/api/integrations/link-preview":
			return true
		}
		if p[1] == "imports" && len(p) <= 3 {
			return true
		}
		if p[1] == "teams" && len(p) == 4 && p[3] == "resources" {
			return true
		}
		// The cycle graph loads its issues through authorized record queries.
		if p[1] == "cycles" && len(p) == 4 && p[3] == "graph" {
			return true
		}
		// Releases hold issue ids; the paged projection filters them to the
		// viewer's visible issues and progress comes from an indexed query.
		if p[1] == "releases" && (len(p) <= 3 || len(p) == 4 && (p[3] == "history" || p[3] == "notes")) {
			return true
		}
		if p[1] == "release-pipelines" && len(p) <= 3 {
			return true
		}
		// Documents (one or the list), their permissions, subscribers, drafts
		// and revisions are metadata; comments are read from the document's
		// own content records.
		if p[1] == "documents" && (len(p) <= 3 || len(p) == 4 && (p[3] == "permissions" || p[3] == "subscribers" || p[3] == "comments" || p[3] == "drafts" || p[3] == "history")) {
			return true
		}
	}
	// Meeting writes check linked issues separately. Dashboard previews,
	// results and exports still read issues.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		switch {
		case p[1] == "dashboards" && (len(p) <= 3 || len(p) == 4 && (p[3] == "subscription" || p[3] == "share")):
			return true
		case (p[1] == "posts" || p[1] == "meetings") && len(p) <= 3:
			return true
		}
	}
	switch p[1] {
	case "account", "workspace", "application-policies", "api-keys", "oauth", "notification-preferences", "push-subscriptions", "agent-skills", "agent", "exports":
		return true
	case "teams":
		if len(p) >= 4 {
			switch p[3] {
			case "settings", "states", "triage-responsibilities", "triage-rules", "email-intake-addresses", "cycle-settings", "default-favorites":
				return true
			}
		}
	}
	return false
}

func workspaceProjectionFailed(w http.ResponseWriter, workspaceID string, err error) bool {
	if err == nil && workspaceID != "" {
		return false
	}
	issueRecordsError(w, cmp.Or(err, store.ErrBoundedMetadataCoverage))
	return true
}
