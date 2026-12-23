package main

import (
	"encoding/json"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// An issue event reaches a stream with a payload built here and never with the
// stored input: the input names issues, projects and people that the viewer
// may not see.

// issueEventGrantLimit bounds the grants that one event records.
const issueEventGrantLimit = 500

// issueEventAccess is written beside the input of an event that can take
// issues away from their readers: for each such issue the team and the grants
// that decided before the change who could read it. An empty list says that
// nobody lost an issue; an event without the list was written by an older
// server.
type issueEventAccess struct {
	IssueAccess []deletedIssueAccess `json:"issueAccess"`
}

// issueBatchPayload is the event payload of a batch update.
type issueBatchPayload struct {
	domain.BatchIssueUpdateInput
	issueEventAccess
}

func (a *issueEventAccess) reset() { a.IssueAccess = []deletedIssueAccess{} }

func (a *issueEventAccess) add(id, teamID string, grants []deletedIssueSubject) {
	recorded := 0
	for _, entry := range a.IssueAccess {
		recorded += len(entry.Grants)
	}
	if recorded+len(grants) > issueEventGrantLimit {
		// Everyone who cannot read the issue now is told to drop it.
		grants = []deletedIssueSubject{{Type: "workspace"}}
	}
	a.IssueAccess = append(a.IssueAccess, deletedIssueAccess{ID: id, TeamID: teamID, Grants: grants})
}

func sameOptionalID(a, b *string) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func issueGrantSubjects(permissions []domain.IssuePermission) []deletedIssueSubject {
	subjects := make([]deletedIssueSubject, 0, len(permissions))
	for _, permission := range permissions {
		subjects = append(subjects, deletedIssueSubject{Type: permission.SubjectType, ID: permission.SubjectID})
	}
	return subjects
}

// recordedIssueAccess returns the access an event recorded, and whether it
// recorded any.
func recordedIssueAccess(payload json.RawMessage) ([]deletedIssueAccess, bool) {
	var recorded struct {
		IssueAccess *[]deletedIssueAccess `json:"issueAccess"`
	}
	if json.Unmarshal(payload, &recorded) != nil || recorded.IssueAccess == nil {
		return nil, false
	}
	return *recorded.IssueAccess, true
}

// withdrawnIssueIDs keeps those of the ids that the viewer cannot read any
// more and could read before the event. Events of older servers do not say who
// could; every viewer gets their ids, so that nobody keeps a withdrawn issue.
func withdrawnIssueIDs(access []deletedIssueAccess, recorded bool, query store.IssueRecordQuery, unreadable []string) []string {
	if !recorded {
		return unreadable
	}
	before := issueIDsReadableUnder(access, query)
	return slices.DeleteFunc(slices.Clone(unreadable), func(id string) bool { return !slices.Contains(before, id) })
}

// projectedIssuePayload is the payload of an event about one issue that the
// viewer can read.
func projectedIssuePayload(event domain.RealtimeEvent, issue any) map[string]any {
	payload := map[string]any{"entity": issue}
	if pagedIssuePermissionEvent(event.Type) {
		payload["issueIds"] = []string{event.AggregateID}
		return payload
	}
	var input map[string]json.RawMessage
	_ = json.Unmarshal(event.Payload, &input)
	if _, ok := input["issue"]; ok {
		payload["issue"] = issue
	}
	if changed, ok := input["commentActionsChanged"]; ok {
		payload["commentActionsChanged"] = changed
	}
	return payload
}
