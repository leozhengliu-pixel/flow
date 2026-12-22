package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"flow/api/internal/store"
)

const journalBarrierHeader = "X-Flow-Journal-Head"

// The tag distinguishes comparable positions. It is public, untrusted and
// never used to grant access or to select a source.
func journalBarrierTag(workspaceID, userID, epoch string) string {
	raw, _ := json.Marshal([3]string{workspaceID, userID, epoch})
	tag := sha256.Sum256(raw)
	return base64.RawURLEncoding.EncodeToString(tag[:])
}

func requestedProjectBarrier(r *http.Request) string {
	values := r.Header.Values(journalBarrierHeader)
	if len(values) != 1 || values[0] != "request" || r.Header.Get("X-Workspace-Key") != workspaceKey(r) {
		return ""
	}
	userID := localStoreBrowserViewer(r)
	credential, _ := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || credential.sessionToken == "" || cookie.Value != credential.sessionToken ||
		credential.apiKey != nil || credential.userID != userID || authUser(r).App || authUser(r).Via != nil {
		return ""
	}
	if _, chat := chatIdentityFromRequest(r); chat {
		return ""
	}
	return userID
}

func (s *server) writeProjectBarrier(w http.ResponseWriter, r *http.Request, plan *store.PostCommitPlan) {
	proof, err := s.store.ProjectJournalBarrier(r.Context(), workspaceKey(r), plan)
	if err != nil || proof.UserID != authUser(r).ID || s.validateReadCredential(r) != nil {
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set(journalBarrierHeader, journalBarrierTag(proof.WorkspaceID, proof.UserID, proof.AuthzEpoch)+"."+proof.Head)
}

// Keep unrecognised tags on the ordinary session SQL path. In particular
// they must not split batches or cause waits for a caller-selected head.
func requestedBootstrapBarrier(r *http.Request) int64 {
	session := sessionBootstrapFor(r)
	if session == nil {
		return 0
	}
	values := r.Header.Values(journalBarrierHeader)
	if len(values) != 1 || len(values[0]) > 63 {
		return 0
	}
	tag, seq, ok := strings.Cut(values[0], ".")
	if !ok || tag != journalBarrierTag(session.workspaceID, session.principal, session.epoch) {
		return 0
	}
	n, err := strconv.ParseInt(seq, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != seq {
		return 0
	}
	return n
}

// The acknowledgement certifies only this response. It is not an
// incremental replay cursor. No acknowledgement leaves the floor unresolved.
func confirmBootstrapBarrier(w http.ResponseWriter, r *http.Request, read *store.IssueBootstrapRead, floor int64) {
	session := sessionBootstrapFor(r)
	epoch, head := read.JournalSnapshot()
	current, err := strconv.ParseInt(head, 10, 64)
	if session == nil || err != nil || floor <= 0 || current < floor || session.epoch != epoch ||
		read.Data.Viewer.ID != session.principal || read.Data.Workspace.ID != session.workspaceID {
		return
	}
	w.Header().Set(journalBarrierHeader, journalBarrierTag(session.workspaceID, session.principal, epoch)+"."+head)
}
