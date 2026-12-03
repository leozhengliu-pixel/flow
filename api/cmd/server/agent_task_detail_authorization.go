package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
)

// Task detail checks the selected anchor in its handler. Activity writes
// use their existing edit rules and still need their resource context.
func (s *server) legacyAgentTaskDetailAuthorization(r *http.Request, workspace string) (allowed, handled bool) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		_, ok := agentTaskDetailID(r.URL.Path)
		return ok, ok
	}
	if s.store.BoundedMetadataEnabled() {
		return false, false
	}
	id, ok := agentTaskActivityID(r.URL.Path)
	if r.Method != http.MethodPost || !ok {
		return false, false
	}
	task, err := s.store.AgentTask(r.Context(), workspace, id)
	if errors.Is(err, sql.ErrNoRows) {
		return true, true
	}
	if err != nil {
		return false, false
	}
	if task.ResourceType == "" || task.ResourceType == "issue" || codingAnchorResource(task) {
		return true, true
	}
	return false, false
}

// agentTaskDetailID is the id in /api/agent-tasks/{id}.
func agentTaskDetailID(path string) (string, bool) {
	id, ok := strings.CutPrefix(path, "/api/agent-tasks/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", false
	}
	return id, true
}

// agentTaskActivityID is the id in /api/agent-tasks/{id}/activities.
func agentTaskActivityID(path string) (string, bool) {
	rest, ok := strings.CutSuffix(path, "/activities")
	if !ok {
		return "", false
	}
	return agentTaskDetailID(rest)
}
