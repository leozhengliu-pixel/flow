package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Comment, reaction and thread subscription writes admitted from a SQL
// snapshot. Three restarts match the reads the ordinary authorization makes
// when the policy moves under it.
var discussionWriteRule = &routeWriteRule{target: discussionWriteTarget, grant: discussionWriteGrant, restarts: 3}

// discussionWriteTarget names the issue. Identifiers and chat replays keep the
// ordinary path: both look records up in ways the writer does not.
func discussionWriteTarget(_ *server, r *http.Request) string {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if r.URL.RawQuery != "" || r.URL.EscapedPath() != r.URL.Path || len(parts) < 4 || slices.Contains(parts, "") ||
		issueIdentifierPattern.MatchString(parts[2]) || store.CommentCreationKey(r.Context()) != "" {
		return ""
	}
	if parts[3] == "reactions" && !strings.HasPrefix(parts[2], "issue_") {
		return ""
	}
	// Buffer the body: a restart or a fallback decodes it again. A malformed
	// one is answered by the ordinary path.
	if r.Method != http.MethodDelete {
		var input map[string]any
		if !peekRequestJSON(r, &input) {
			prepareAuthorizationBody(r).afterAccess = true
			return ""
		}
	}
	return parts[2]
}

func discussionWriteGrant(s *server, r *http.Request, admitted *writeAdmission) (bool, error) {
	data, query, err := s.issueRecordsQuery(r)
	if err != nil {
		return false, err
	}
	parts, comment := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/"), ""
	if len(parts) > 4 {
		comment = parts[4]
	}
	issues, author, err := s.store.DiscussionAuthority(r.Context(), query, admitted.target, comment)
	if err != nil || len(issues) == 0 {
		return false, err
	}
	teams := make(map[string]domain.Team, len(data.Teams))
	for _, team := range data.Teams {
		teams[team.ID] = team
	}
	for i := range issues {
		if team, ok := teams[issues[i].Team.ID]; ok {
			issues[i].Team = team
		}
	}
	data = store.ProjectIssuePolicy(data)
	data.Issues = issues
	admitted.granted = data
	if len(parts) == 5 && r.Method == http.MethodDelete {
		// Refuse before selecting subscriptions. The write still checks
		// moderation using the locked membership and comment.
		if author == "" {
			admitted.commentDeleteErr = errNotFound
		} else if !canModerateComment(&data, domain.Comment{User: domain.User{ID: author}}) {
			admitted.commentDeleteErr = store.ErrAuthForbidden
		}
	}
	return s.discussionWriteAllowed(data, r.Method, parts[3:], author), nil
}

// discussionWriteAllowed applies the issue rules of resourceAllowedLegacy to
// data.Issues[0] for the route after /{id}/. data has no team its viewer cannot
// see. author is empty when the comment does not exist.
func (s *server) discussionWriteAllowed(data domain.Bootstrap, method string, route []string, author string) bool {
	issue := data.Issues[0]
	rank := issuePermissionRank(issueRole(s, data, issue))
	if !teamContentVisible(data, issue.Team.ID) && rank <= issuePermissionRank("none") {
		return false
	}
	if route[0] == "reactions" {
		return true
	}
	if len(route) == 1 || len(route) == 3 && route[2] == "reactions" {
		return canCommentIssue(data, issue, rank)
	}
	if author == "" {
		// Only a visible issue can answer a repeated deletion. The route
		// returns the missing result after live session and epoch validation.
		return method == http.MethodDelete && len(route) == 2
	}
	return method == http.MethodPut || rank >= issuePermissionRank("editor") || author == data.Viewer.ID
}

type discussionAttemptKey struct{}

type discussionAttempt struct {
	admitted     *writeAdmission
	previous     bool
	plain        bool
	buildSummary bool
	fallback     bool
}

// discussionRoute runs handler on the admission of a SQL snapshot. Every other
// request, and a write the snapshot writer cannot take, goes through ordinary.
func (s *server) discussionRoute(ordinary, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		admitted := writeAdmissionFrom(r.Context())
		if admitted == nil || admitted.rule != discussionWriteRule {
			ordinary(w, r)
			return
		}
		if admitted.commentDeleteErr != nil {
			respondMutation(w, admitted.commentDeleteErr, http.StatusOK, nil)
			return
		}
		attempt := &discussionAttempt{admitted: admitted, previous: !isIssueRecordsRequest(r)}
		handler(w, r.WithContext(context.WithValue(r.Context(), discussionAttemptKey{}, attempt)))
		if attempt.fallback {
			if s.authorizeInstalledWrite(w, r) {
				ordinary(w, r)
			} else if restart := writeRestartFrom(r); restart != nil {
				// The first attempt declined the shape and the second never started.
				restart.rolledBack = true
			}
		}
	}
}

// discussionContext declares the write to the store. text and body are what an
// edit stores.
func discussionContext(r *http.Request, commentID, text string, body map[string]any) context.Context {
	attempt, _ := r.Context().Value(discussionAttemptKey{}).(*discussionAttempt)
	if attempt == nil {
		return r.Context()
	}
	return store.WithDiscussionWrite(r.Context(), store.DiscussionWrite{
		IssueID: attempt.admitted.target, CommentID: commentID, Text: text, BodyData: body, PlainEdit: attempt.plain,
		MentionsOnly: r.Method == http.MethodPatch, BuildSummary: attempt.buildSummary,
		Session: attempt.admitted.session, PreviousValues: attempt.previous && commentID == "",
	})
}

// settleDiscussion reports true when the request continues elsewhere and the
// handler must return without a response: nothing was stored. A policy that
// keeps moving and a lost race for a notification or subscription row are the
// server's to retry later. Only a changed comment (errConflict) is a conflict.
func (s *server) settleDiscussion(r *http.Request, err error) (error, bool) {
	attempt, _ := r.Context().Value(discussionAttemptKey{}).(*discussionAttempt)
	switch {
	case attempt == nil || store.MayHaveCommitted(err):
		return err, false
	case errors.Is(err, store.ErrDiscussionWriteUnsupported):
		attempt.fallback = true
		return nil, true
	case errors.Is(err, store.ErrResourceAccessChanged):
		if s.restartWrite(r, err) {
			return nil, true
		}
		return store.ErrDatabaseWriteBusy, false
	case errors.Is(err, store.ErrConcurrentWrite):
		if restart := writeRestartFrom(r); restart != nil {
			restart.rolledBack = true
		}
		return store.ErrDatabaseWriteBusy, false
	}
	return err, false
}
