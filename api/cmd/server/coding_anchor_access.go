package main

import (
	"errors"
	"net/http"

	"flow/api/internal/coding"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Coding sessions are read through their AgentTask anchor
// (authorizedAgentTask), so the session, its thread, artifacts, diff, logs
// and actions all follow one rule. Issue, document, project and
// codingEnvironment anchors use their resource's rule; the anchors below
// belong to sessions that have no such resource.
const (
	codingAnchorAgentChat   = domain.CodingSourceAgentChat // a standalone session started from Flow Agent chat
	codingAnchorPullRequest = "pullRequest"                // a review or webhook session on a PR/MR without an issue
	codingAnchorLoop        = "loop"                       // a loop run's session without an issue
)

// codingAnchorResource reports whether a task is the anchor of a coding
// session that has no issue, document, project or environment behind it.
func codingAnchorResource(task domain.AgentTask) bool {
	switch task.ResourceType {
	case "", "issue", "document", "project", codingEnvironmentAnchorResource:
		return false
	case codingAnchorAgentChat:
		return true
	}
	// pullRequest, loop and the other trigger sources (external, comment,
	// environmentSetup without an environment) only anchor coding sessions.
	return task.CodingSessionID != ""
}

// codingAnchorAccess is who may read and act on a coding session
// anchored outside an issue:
//
//   - agentChat: Flow Agent chats are private to their owner (agent chats
//     have no sharing), so the session is the creator's. Workspace admins and
//     owners may read and act on it too, as they may on every other anchor
//     (they own issues and documents and are the only ones on environment
//     sessions). Other members and guests are refused.
//   - pullRequest and workspace loops: members read them, guests only
//     their own sessions.
//   - team loops also require visibility of the loop (visibleCodingLoopAnchors).
//   - anything else: the creator and admins.
//
// The anchor's own application (the Flow agent) may always read it;
// authorizedAgentTask limits an application to its own anchors.
func codingAnchorAccess(viewer domain.User, role string, task domain.AgentTask) error {
	switch {
	case viewer.App:
		return nil
	case viewer.ID != "" && viewer.ID == task.CreatorID:
		return nil
	case workspaceAdminRole(role):
		return nil
	}
	switch task.ResourceType {
	case codingAnchorPullRequest, codingAnchorLoop:
		if role == "member" {
			return nil
		}
	}
	return store.ErrAuthForbidden
}

type codingLoopAccess struct {
	visible map[string]string
	missing map[string]bool
}

func codingHistoryReader(viewer domain.User, role string, task domain.AgentTask) bool {
	return workspaceAdminRole(role) || viewer.ID != "" && viewer.ID == task.CreatorID
}

func (a codingLoopAccess) allowsTask(task domain.AgentTask, viewer domain.User, role string, editing bool) bool {
	if a.missing[task.CodingSessionID] {
		return !editing && task.IssueID == "" && codingHistoryReader(viewer, role, task)
	}
	return a.visible[task.CodingSessionID] == task.ID
}

// visibleCodingLoopAnchors returns the task ID for each readable session.
// Resolve the whole page together, including when several runs share a loop.
func (s *server) visibleCodingLoopAnchors(r *http.Request, workspace string, ids []string) (codingLoopAccess, error) {
	if len(ids) == 0 {
		return codingLoopAccess{}, nil
	}
	if read, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); pinned {
		read.anchorRetry = store.ErrResourceAccessChanged
		return codingLoopAccess{}, nil
	}
	data, _, err := s.requestIssueQueryAccess(r)
	if err != nil {
		return codingLoopAccess{}, err
	}
	anchors, err := s.store.CodingLoopAnchors(r.Context(), workspace, ids)
	if err != nil {
		return codingLoopAccess{}, err
	}
	byLoop := map[string][]domain.AgentTask{}
	var keys []store.RecordKey
	for id, anchor := range anchors {
		if anchor.LoopID == "" || anchor.Task.CodingSessionID != id {
			continue
		}
		task := anchor.Task
		if task.ResourceType != codingAnchorLoop || codingAnchorAccess(data.Viewer, data.ViewerRole, task) != nil || !agentTaskVisibleToViewer(task, data.Viewer, data.ViewerRole) {
			continue
		}
		if byLoop[anchor.LoopID] == nil {
			keys = append(keys, store.RecordKey{Kind: "loops", ID: anchor.LoopID})
		}
		byLoop[anchor.LoopID] = append(byLoop[anchor.LoopID], task)
	}
	policy := loopAccessForKey(r, data)
	readable := s.loopReadableFilter(&policy)
	access := codingLoopAccess{visible: map[string]string{}}
	err = store.VisitMetadataBatches(keys, 1, func(batch []store.RecordKey) error {
		loops, ok, err := s.store.WorkspaceMetadataFieldsScoped(r.Context(), workspace, store.MetadataRecordScope{Read: batch}, "loops")
		if err != nil {
			return err
		}
		if !ok {
			return store.ErrBoundedMetadataCoverage
		}
		for _, loop := range loops.Loops {
			tasks := byLoop[loop.ID]
			delete(byLoop, loop.ID)
			if len(tasks) > 0 && readable(loop) {
				for _, task := range tasks {
					access.visible[task.CodingSessionID] = task.ID
				}
			}
		}
		return nil
	})
	if err != nil {
		return codingLoopAccess{}, err
	}
	// Only deleted loops remain after every batch was read successfully.
	// Their team is unknown. Preserve history for the creator and workspace
	// administrators on unrestricted reads only.
	if _, restricted := requestKeyTeams(r); !restricted && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		// Workspace rename cleanup can retain a task after merging duplicate sessions.
		for _, id := range ids {
			if _, found := anchors[id]; !found {
				if access.missing == nil {
					access.missing = map[string]bool{}
				}
				access.missing[id] = true
			}
		}
		for _, tasks := range byLoop {
			for _, task := range tasks {
				if codingHistoryReader(data.Viewer, data.ViewerRole, task) {
					access.visible[task.CodingSessionID] = task.ID
				}
			}
		}
	}
	return access, nil
}

func (s *server) codingTaskAccess(r *http.Request, data domain.Bootstrap, task domain.AgentTask, editing bool) error {
	if !s.authDisabled && task.ResourceType == codingAnchorLoop {
		loops, err := s.visibleCodingLoopAnchors(r, data.Workspace.URLKey, []string{task.CodingSessionID})
		if err != nil {
			return err
		}
		if !loops.allowsTask(task, data.Viewer, data.ViewerRole, editing) {
			return store.ErrAuthForbidden
		}
		return nil
	}
	return codingAnchorAccess(data.Viewer, data.ViewerRole, task)
}

func codingLoopSession(session domain.CodingSession) bool {
	return session.IssueID == "" && session.Source == domain.CodingSourceLoop
}

// codingSessionAnchorAccess applies the anchor's rule to a coding session
// for a web caller: ErrNotFound when they may not read it (the session is not
// revealed), ErrForbidden when they may read but not act. A session's creator
// may always act on a session they can still read.
func (s *server) codingSessionAnchorAccess(r *http.Request, session domain.CodingSession, editing bool) error {
	err := s.lookupCodingSessionAnchor(r, session, editing)
	if errors.Is(err, store.ErrMetadataWorkBudget) {
		return store.ErrMetadataWorkBudget
	}
	if failure, ok := err.(unreadAccess); ok {
		return failure.refusal
	}
	return err
}

func (s *server) lookupCodingSessionAnchor(r *http.Request, session domain.CodingSession, editing bool) error {
	if s.authDisabled {
		return nil
	}
	if codingLoopSession(session) {
		loops, err := s.visibleCodingLoopAnchors(r, session.WorkspaceKey, []string{session.ID})
		if err != nil {
			return err
		}
		if session.AgentSessionID == "" || loops.visible[session.ID] != session.AgentSessionID {
			return coding.ErrNotFound
		}
		return nil
	}
	viewer := authUser(r)
	creator := viewer.ID != "" && viewer.ID == session.CreatorID
	if !creator {
		// Guests see only their own sessions; a session without an anchor
		// (sessions are created with one) only its creator and the admins.
		metadata, _, err := s.pagedRealtimeMetadata(r)
		if err != nil {
			return refusedAccess(coding.ErrNotFound, err)
		}
		if metadata.ViewerRole == "guest" || session.AgentSessionID == "" && !workspaceAdminRole(metadata.ViewerRole) {
			return coding.ErrNotFound
		}
	}
	if session.AgentSessionID == "" {
		return nil
	}
	if _, _, err := s.lookupAuthorizedAgentTask(r, session.AgentSessionID, false); err != nil {
		return refusedAccess(coding.ErrNotFound, err)
	}
	if !editing || creator {
		return nil
	}
	if _, _, err := s.authorizedAgentTask(r, session.AgentSessionID, true); err != nil {
		if errors.Is(err, store.ErrMetadataWorkBudget) {
			return err
		}
		return coding.ErrForbidden
	}
	return nil
}
