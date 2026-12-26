package main

import (
	"net/http"
	"slices"
	"strings"
)

// Check each supplied project before normalization drops blank entries.
func documentWriteGrant(s *server, r *http.Request, admitted *writeAdmission) (bool, error) {
	input := requestDocumentBody(r).input
	if input.ProjectIDs != nil && slices.ContainsFunc(*input.ProjectIDs, func(id string) bool { return strings.TrimSpace(id) == "" }) {
		return false, nil
	}
	if r.Method == http.MethodPatch && !documentTextSave(input) {
		read := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
		read.RequireCurrentDocumentReference()
	}
	return documentSaveGrant(s, r, admitted)
}
