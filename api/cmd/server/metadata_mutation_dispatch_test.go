package main

import (
	"go/ast"
	"testing"
)

// Dynamic events and branches here are intentionally reviewed at the
// call site: the event name alone does not select a writer.
var reviewedMutationDispatches = map[string]string{
	`store/SQLiteStore.MutateWorkspace eventType`:                                            "Forwards the caller's context and event with the aggregate ID set.",
	`server/server.applyDocumentUpdate eventType with scope`:                                 "WithDocumentUpdateWrite selects the bounded writer for document.updated and favorite-only add/remove. A checkpoint fold keeps document.updated and adds the receipt and checkpoint write options.",
	`server/server.runAdvancedSchedulePass "schedules.maintained"`:                           "ContextWithAdvancedScheduleMaintenance selects the schedules writer.",
	`server/server.notifyAgentReply "agent_task.replied"`:                                    "ContextWithAgentReplyNotification selects the issue or other resource writer.",
	`server/server.createAttachmentFromURL "attachment.created"`:                             "Issue attachment context and record scope select the attachment writer.",
	`server/server.saveLinkAttachment eventType`:                                             "Issue attachment upsert context selects the attachment writer for create and update.",
	`server/server.updateLinkAttachment "attachment.updated"`:                                "Issue attachment context and record scope select the attachment writer.",
	`server/server.deleteIssue "issue.deleted"`:                                              "The bounded issue routes set the record alias and take DeleteIssueScoped instead.",
	`server/server.resolveCommentAction "issue.updated"`:                                     "ContextWithCommentActionResolution selects the comment-action resolution writer.",
	`server/server.createIssue "issue.created"`:                                              "The record route marks UsesIssueRecordMutations. It also receives the bounded legacy URL.",
	`server/server.updateIssue "issue.updated"`:                                              "The bounded legacy URL uses updateIssueRecord and the point issue writer.",
	`server/server.batchUpdate "issue.batch_updated"`:                                        "Record alias and ContextWithIssueBatchUpdate select the batch writer.",
	`store/SQLiteStore.MutateIssueCommentCreation "comment.created"`:                         "The handler supplies the issue, reply parent and mention inputs to the issue discussion writer.",
	`server/server.updateComment eventType`:                                                  "Issue discussion covers comment.updated, comment.resolved and comment.unresolved.",
	`server/server.deleteComment "comment.deleted"`:                                          "The bounded record and legacy discussion writers cover deletion.",
	`server/server.toggleCommentReaction "comment.reaction_toggled"`:                         "The bounded record and legacy discussion writers cover the reaction.",
	`server/server.toggleIssueReaction "issue.reaction_toggled"`:                             "The record alias selects the issue reaction writer; the legacy branch has a point writer.",
	`server/server.createRelation "issue.relation_added"`:                                    "ContextWithIssueRelationMutation selects the issue relation writer.",
	`server/server.createAttachment "attachment.created"`:                                    "Issue attachment context and record scope select the attachment writer.",
	`server/server.createIssueLink "issue.link_created"`:                                     "Issue attachment context and record scope select the attachment writer.",
	`server/server.acknowledgeDesktopNotifications "notification.desktop_acknowledged"`:      "ContextWithDesktopNotificationAcknowledgement selects the installed fallback for desktop acknowledgements.",
	`server/server.maintainCycleSchedule "cycles.automatically_maintained"`:                  "ContextWithCycleScheduleMaintenance selects the cycle writer.",
	`server/server.createRecurringOccurrence "issue.created"`:                                "ContextWithRecurringOccurrenceWrite selects the occurrence writer.",
	`server/server.setIssueReleases "issue.releases_updated"`:                                "ContextWithIssueReleasesMutation selects the release-link writer.",
	`server/server.generateCommentActionsBounded "comment.actions_started"`:                  "ContextWithCommentActionProposal and the discussion scope select the proposal writer.",
	`server/server.generateCommentActionsBounded "comment.actions_updated"`:                  "ContextWithCommentActionProposal and the discussion scope select the proposal writer.",
	`server/server.normalizeRecurringIssueTiming "issue.updated"`:                            "ContextWithIssueRecurrenceTimingMutation selects the recurrence timing writer.",
	`server/server.updateIssueSuggestionStateBounded eventType`:                              "ContextWithIssueSuggestionWrite selects the suggestion writer for accept and dismiss.",
	`server/server.generateTriageIntelligenceForIssuesBounded "issue.suggestions_generated"`: "ContextWithIssueSuggestionWrite selects the suggestion writer.",
	`server/server.purgeTeam "team.deleted"`:                                                 "purgeTeam explicitly selects the COLD legacy writer.",
	`server/server.pruneIssueSuggestionTargets "issue.suggestions_pruned"`:                   "ContextWithIssueSuggestionWrite selects the suggestion writer.",
	`server/server.setThreadSubscription "comment.thread_subscription"`:                      "The bounded record and legacy discussion writers cover thread subscriptions.",
	`server/server.clearThreadSubscription "comment.thread_subscription"`:                    "The bounded record and legacy discussion writers cover thread subscriptions.",
	`server/server.runTriageIntelligenceWith options.eventType`:                              "The bounded triage callback supplies ContextWithIssueSuggestionWrite.",
	`store/SQLiteStore.MarkAgentSessionRead "agent.session_read"`:                            "The previous writer covers rollback and historical inline sessions.",
	`store/SQLiteStore.AppendDocumentAttachment "document.attachment_created"`:               "The previous writer covers rollback and historical inline documents.",
	`store/SQLiteStore.AddProjectResource "project.resource_created"`:                        "Project record scope selects the resident writer for rollback and historical inline projects.",
	`store/SQLiteStore.RemoveProjectResource "project.resource_deleted"`:                     "The previous writer covers rollback and historical inline projects.",
	`store/SQLiteStore.cleanupTeamMemberIssues "team_member.cleaned_up" with scope`:          "ChangeTeamMembership and SyncSCIMGroupTeamChanges admit COLD cleanup before removal. After commit, mutateIssueScope holds writeMu for up to 500 issues per batch (FOR UPDATE outside SQLite). The callback can retry because it only clears matching assignments and subscriptions.",
}

// HOT routes and the post-commit worker must select a reviewed writer or
// carry a COLD context when using the generic callback API. Follow their
// helpers too, even when those helpers have no bootstrap accessor.
func checkReviewedMutationDispatches(t *testing.T, graph *writeChainBoundaryGraph, inventory map[string]writeChainBoundaryReview) {
	t.Helper()
	reachable := map[string]bool{}
	var queue []string
	add := func(key string) {
		if !reachable[key] {
			reachable[key] = true
			queue = append(queue, key)
		}
	}
	add("server/server.runPostCommitJob")
	for key := range graph.funcs {
		if inventory[graph.inventoryKey(key)].Temperature == "hot" {
			add(key)
		}
	}
	out := map[string][]string{}
	for _, ref := range graph.refs {
		if ref.offOnly {
			continue
		}
		if ref.kind == "route" {
			if scaleRouteTemperature[ref.pattern] == "hot" {
				add(ref.to)
			}
			continue
		}
		if _, cut := storeWrapperBoundaryBoundaries[ref.from+"->"+ref.to]; !ref.byName && !cut {
			out[ref.from] = append(out[ref.from], ref.to)
		}
	}
	for len(queue) != 0 {
		from := queue[0]
		queue = queue[1:]
		for _, to := range out[from] {
			add(to)
		}
	}
	seen := map[string]bool{}
	for _, ref := range graph.refs {
		if ref.offOnly || !reachable[ref.from] {
			continue
		}
		var eventArg int
		switch ref.to {
		case "store/SQLiteStore.MutateWorkspace", "store/SQLiteStore.MutateWorkspaceWithAggregate":
			eventArg = 2
		case "store/SQLiteStore.Mutate", "store/SQLiteStore.MutateWithAggregate":
			eventArg = 1
		default:
			continue
		}
		if ref.kind != "call" {
			t.Errorf("generic mutation method reference requires review: %s at %s:%d", ref.from, ref.file, ref.line)
			continue
		}
		for _, path := range graph.refAncestors(ref) {
			call, ok := path[len(path)-2].(*ast.CallExpr)
			if !ok || call.Fun != path[len(path)-1] || len(call.Args) <= eventArg || graph.offOnly(path) {
				continue
			}
			event := writeChainBoundarySource(graph.fset, call.Args[eventArg])
			site := ref.from + " " + event
			// Context distinguishes branches that dispatch the same event.
			if reviewedMutationDispatches[site] == "" {
				site += " with " + writeChainBoundarySource(graph.fset, call.Args[0])
			}
			if reviewedMutationDispatches[site] == "" || seen[site] {
				t.Errorf("generic mutation requires review: %s at %s:%d", site, ref.file, ref.line)
			}
			seen[site] = true
		}
	}
	for site := range reviewedMutationDispatches {
		if !seen[site] {
			t.Errorf("stale generic mutation review: %s", site)
		}
	}
}
