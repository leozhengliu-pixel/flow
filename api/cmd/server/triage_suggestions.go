package main

import (
	"container/heap"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// listIssueSuggestionsBounded is listIssueSuggestions over owned installed
// reads. The literal handler reads the full paged projection only for its
// error, its team rows and its project and label filters. The issue's
// suggestions, workspace and targets come from the same installed generation.
func (s *server) listIssueSuggestionsBounded(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor := mcpActor{WorkspaceKey: workspaceKey(r), User: authUser(r)}
	if actor.User.ID == "" {
		// Legacy WorkspaceMetadata ignores cancellation.
		read, ok, err := s.store.BeginInstalledViewerRead(context.WithoutCancel(ctx), actor.WorkspaceKey)
		if err != nil {
			issueRecordsError(w, errors.Join(errors.New("installed viewer"), err))
			return
		}
		if ok {
			defer read.Close()
			actor.User = read.Viewer()
		}
	}
	if key, ok := ctx.Value(apiKeyContextKey{}).(domain.APIKey); ok {
		actor.APIKey = key
	}
	var installed *store.InstalledMetadataRead
	var scope store.ViewerProjectionScope
	var query store.IssueRecordQuery
	var issue domain.Issue
	var core *store.OwnedMetadataSelection
	var running bool
	for attempt := 0; ; attempt++ {
		beforeSeq := s.triageRunSequence()
		var found bool
		var err error
		installed, found, err = s.store.BeginInstalledMetadataRead(context.WithoutCancel(ctx), actor.WorkspaceKey)
		if err != nil {
			issueRecordsError(w, errors.Join(errors.New("installed metadata"), err))
			return
		}
		if !found {
			issueRecordsError(w, store.ErrAuthForbidden)
			return
		}
		scope, err = installed.ViewerProjectionScope(ctx, actor.User.ID)
		if err != nil {
			installed.Close()
			issueRecordsError(w, err)
			return
		}
		query, err = s.mcpIssueQuery(ctx, actor)
		if err != nil {
			installed.Close()
			issueRecordsError(w, err)
			return
		}
		issue, err = s.store.AuthorizedIssueRecord(ctx, query, r.PathValue("id"))
		if err != nil {
			installed.Close()
			writeError(w, http.StatusNotFound, "issue not found")
			return
		}
		core, err = installed.Select(context.WithoutCancel(ctx), store.MetadataRecordScope{})
		if err != nil {
			installed.Close()
			issueRecordsError(w, errors.Join(errors.New("installed workspace"), err))
			return
		}
		runActor := actor
		runActor.WorkspaceKey = firstNonEmpty(core.Data.Workspace.URLKey, actor.WorkspaceKey)
		var keySeq uint64
		running, _, _, keySeq = s.triageRunStatus(runActor.WorkspaceKey, issue.ID)
		if running || keySeq <= beforeSeq {
			break
		}
		core.Close()
		installed.Close()
		if attempt >= maxTriagePointRereads {
			issueRecordsError(w, store.ErrResourceAccessChanged)
			return
		}
	}
	defer installed.Close()
	defer core.Close()
	selected, err := installed.ReadIssueSuggestions(context.WithoutCancel(ctx), issue.ID)
	if err != nil {
		issueRecordsError(w, errors.Join(errors.New("installed suggestions"), err))
		return
	}
	defer selected.Close()
	// mcpWorkspaceData then applies a selected-team credential to the projected
	// targets, with workspace labels visible to any selected-team credential.
	var credential, labelCredential func(string) bool
	if apiKeyTeamRestrictionSelected(actor.APIKey) {
		credential = func(id string) bool { return slices.Contains(actor.APIKey.TeamIDs, id) }
		labelCredential = func(scope string) bool { return labelScopeIsWorkspace(scope) || credential(scope) }
	}
	// Only active suggestions reach the response; the literal filter's
	// target checks are reads without side effects.
	suggestions := make([]domain.IssueSuggestion, 0)
	for _, item := range selected.Suggestions {
		if item.IssueID != issue.ID || item.State != "active" || item.IsSelfTarget() {
			continue
		}
		if item.SuggestedIssueID != "" {
			if _, targetErr := s.store.AuthorizedIssueRecord(ctx, query, item.SuggestedIssueID); targetErr != nil {
				continue
			}
		}
		if item.SuggestedProjectID != "" {
			visible, visibleErr := installed.ProjectVisibleInProjection(context.WithoutCancel(ctx), scope, item.SuggestedProjectID, credential)
			if visibleErr != nil {
				issueRecordsError(w, errors.Join(errors.New("installed project"), visibleErr))
				return
			}
			if !visible {
				continue
			}
		}
		if item.SuggestedLabelID != "" {
			visible, visibleErr := installed.LabelVisibleInProjection(context.WithoutCancel(ctx), scope, item.SuggestedLabelID, labelCredential)
			if visibleErr != nil {
				issueRecordsError(w, errors.Join(errors.New("installed label"), visibleErr))
				return
			}
			if !visible {
				continue
			}
		}
		if item.SuggestedTeamID != "" && (!scope.Teams[item.SuggestedTeamID] || credential != nil && !credential(item.SuggestedTeamID)) {
			continue
		}
		suggestions = append(suggestions, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issueId":                issue.ID,
		"suggestionsGeneratedAt": issue.SuggestionsGeneratedAt,
		"suggestions":            suggestions,
		"pending":                issue.SuggestionsGeneratedAt == nil || running,
		"source":                 issue.SuggestionsSource,
		"thinking":               issue.SuggestionsThinking,
	})
}

// staleIssueSuggestionIssues is the literal prune scan over one installed
// generation, decoding one suggestion at a time.
func (s *server) staleIssueSuggestionIssues(ctx context.Context, workspace string, stale func(domain.IssueSuggestion) bool) ([]string, error) {
	installed, found, err := s.store.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		return nil, err
	}
	defer installed.Close()
	ids := []string{}
	if err := installed.VisitIssueSuggestions(ctx, func(item domain.IssueSuggestion) error {
		if stale(item) && !slices.Contains(ids, item.IssueID) {
			ids = append(ids, item.IssueID)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return ids, nil
}

// updateIssueSuggestionStateBounded is updateIssueSuggestionState over owned
// installed reads and the bounded issue suggestion writer. The literal state
// callback is shared. Accepting a team suggestion moves the issue with
// renumbering through the writer's bounded team-move closure, after the
// literal move permission check.
func (s *server) updateIssueSuggestionStateBounded(w http.ResponseWriter, r *http.Request, accept bool) {
	issueID := r.PathValue("id")
	suggestionID := r.PathValue("suggestionId")
	eventType := "issue.suggestion_dismissed"
	if accept {
		eventType = "issue.suggestion_accepted"
	}
	var updated domain.IssueSuggestion
	ctx := r.Context()
	// Legacy WorkspaceMetadata ignores cancellation.
	installed, found, err := s.store.BeginInstalledMetadataRead(context.WithoutCancel(ctx), workspaceKey(r))
	if err != nil {
		respondMutation(w, err, http.StatusOK, updated)
		return
	}
	if !found {
		respondMutation(w, store.ErrAuthForbidden, http.StatusOK, updated)
		return
	}
	defer installed.Close()
	selected, err := installed.ReadIssueSuggestion(context.WithoutCancel(ctx), suggestionID)
	if err != nil {
		respondMutation(w, err, http.StatusOK, updated)
		return
	}
	defer selected.Close()
	var item *domain.IssueSuggestion
	var targetID string
	if len(selected.Suggestions) > 0 {
		item = &selected.Suggestions[0]
		if item.IsSelfTarget() {
			respondMutation(w, errNotFound, http.StatusOK, updated)
			return
		}
		targetID = item.SuggestedIssueID
	}
	actor := mcpActor{WorkspaceKey: workspaceKey(r), User: authUser(r)}
	if actor.User.ID == "" {
		viewer, ok, err := s.store.BeginInstalledViewerRead(context.WithoutCancel(ctx), actor.WorkspaceKey)
		if err != nil {
			respondMutation(w, err, http.StatusOK, updated)
			return
		}
		if ok {
			defer viewer.Close()
			actor.User = viewer.Viewer()
		}
	}
	if key, ok := ctx.Value(apiKeyContextKey{}).(domain.APIKey); ok {
		actor.APIKey = key
	}
	query, queryErr := s.mcpIssueQuery(ctx, actor)
	if queryErr != nil {
		respondMutation(w, queryErr, http.StatusOK, updated)
		return
	}
	if targetID != "" {
		if _, queryErr = s.store.AuthorizedIssueRecord(ctx, query, targetID); queryErr != nil {
			respondMutation(w, store.ErrAuthForbidden, http.StatusOK, updated)
			return
		}
	}
	scope, err := installed.ViewerProjectionScope(ctx, actor.User.ID)
	if err != nil {
		respondMutation(w, workspaceProjectionError{cause: err}, http.StatusOK, updated)
		return
	}
	var moveTeams, projects []string
	if item != nil {
		var teamCredential func(string) bool
		labelCredential := func(string) bool { return true }
		if apiKeyTeamRestrictionSelected(actor.APIKey) {
			allowed := func(id string) bool { return slices.Contains(actor.APIKey.TeamIDs, id) }
			teamCredential = allowed
			labelCredential = func(scope string) bool {
				return (workspaceScope(scope) || allowed(scope)) && (labelScopeIsWorkspace(scope) || allowed(scope))
			}
		}
		forbidden := false
		if item.SuggestedProjectID != "" {
			visible, err := installed.ProjectVisibleInProjection(context.WithoutCancel(ctx), scope, item.SuggestedProjectID, teamCredential)
			if err != nil {
				respondMutation(w, err, http.StatusOK, updated)
				return
			}
			forbidden = !visible
		}
		if !forbidden && item.SuggestedTeamID != "" {
			forbidden = !scope.Teams[item.SuggestedTeamID] || teamCredential != nil && !teamCredential(item.SuggestedTeamID)
		}
		if !forbidden && item.SuggestedLabelID != "" {
			visible, err := installed.LabelVisibleInProjection(context.WithoutCancel(ctx), scope, item.SuggestedLabelID, labelCredential)
			if err != nil {
				respondMutation(w, err, http.StatusOK, updated)
				return
			}
			forbidden = !visible
		}
		if forbidden {
			respondMutation(w, store.ErrAuthForbidden, http.StatusOK, updated)
			return
		}
		if accept && item.Type == "team" && item.SuggestedTeamID != "" {
			// Accepting a team suggestion moves the issue like the team
			// picker: the literal check over the viewer's projected
			// workspace (teams, members and role need no collection).
			visible, release, visibleErr := s.mcpWorkspaceDataProjected(ctx, actor, func(ctx context.Context, userID string) (*store.ProjectedWorkspaceRead, error) {
				return installed.ProjectedWorkspace(ctx, userID)
			})
			defer release()
			if visibleErr != nil {
				respondMutation(w, visibleErr, http.StatusOK, updated)
				return
			}
			if message := issueTeamMoveForbidden(s, visible, item.SuggestedTeamID); message != "" {
				writeError(w, http.StatusForbidden, message)
				return
			}
			moveTeams = []string{item.SuggestedTeamID}
		} else if accept && item.Type == "project" && item.SuggestedProjectID != "" {
			projects = []string{item.SuggestedProjectID}
		}
	}
	scopeIDs := []string{issueID}
	if targetID != "" {
		scopeIDs = append(scopeIDs, targetID)
	}
	owned, closeOwned := beginIndependentMetadataOutputReads(ctx)
	defer closeOwned()
	if moveTeams != nil {
		owned = store.WithIssueRenumbering(owned)
	}
	write := store.ContextWithIssueSuggestionWrite(store.WithIssueRecordMutations(owned, scopeIDs...), store.IssueSuggestionWrite{Teams: moveTeams, Projects: projects})
	err = s.store.MutateWorkspace(write, workspaceKey(r), eventType, suggestionID, nil, issueSuggestionStateMutation(issueID, suggestionID, accept, &updated))
	s.respondIssueSuggestionMutation(w, r, updated, err)
}

// generateTriageIntelligenceForIssuesBounded is generateTriageIntelligenceForIssues
// over owned installed reads (Viewer fallback, workspace and team settings
// points, contextless like WorkspaceMetadata) and the bounded issue suggestion
// writer with complete scoring inputs. The literal callback is shared. A
// workspace whose team suggestions may auto-move issues writes with
// renumbering, declaring the candidates' teams as possible targets.
func (s *server) generateTriageIntelligenceForIssuesBounded(ctx context.Context, workspace string, issueIDs []string) ([]domain.Issue, error) {
	var updated domain.Issue
	results := make([]domain.Issue, 0, len(issueIDs))
	generated := false
	actor := mcpActor{WorkspaceKey: workspace}
	if user, ok := ctx.Value(authUserContextKey{}).(domain.User); ok {
		actor.User = user
	}
	reads := ctx
	installed, found, err := s.store.BeginInstalledMetadataRead(reads, workspace)
	if err != nil {
		return nil, err
	}
	if found {
		defer installed.Close()
	}
	closeViewer := func() {}
	if actor.User.ID == "" && found && triageOnlyTeam(ctx) == "" {
		viewer, ok, err := s.store.BeginInstalledViewerRead(reads, workspace)
		if err != nil {
			return nil, err
		}
		if ok {
			defer viewer.Close()
			closeViewer = viewer.Close
			actor.User = viewer.Viewer()
		}
	}
	if key, ok := ctx.Value(apiKeyContextKey{}).(domain.APIKey); ok {
		actor.APIKey = key
	}
	query, err := s.triageIssueQuery(ctx, actor)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, store.ErrNoMutation
	}
	core, err := installed.Select(reads, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "workspaceSettings", ID: "featureFlags"}, {Kind: "workspaceSettings", ID: "featureSettings"}}})
	if err != nil {
		return nil, err
	}
	defer core.Close()
	if !triageIntelligenceEnabled(core.Data.WorkspaceSettings) {
		return nil, store.ErrNoMutation
	}
	// isTriageIssue reads only the issue team's TriageEnabled setting.
	triage := map[string]bool{}
	isTriage := func(issue *domain.Issue) (bool, error) {
		if issue.TriagedAt != nil || issue.State.Type != "backlog" {
			return false, nil
		}
		if enabled, seen := triage[issue.Team.ID]; seen {
			return enabled, nil
		}
		var selection store.MetadataRecordScope
		if issue.Team.ID != "" {
			selection.Read = []store.RecordKey{{Kind: "teamSettings", ID: issue.Team.ID}}
		}
		settings, err := installed.Select(reads, selection)
		if err != nil {
			return false, err
		}
		defer settings.Close()
		triage[issue.Team.ID] = isTriageIssue(&settings.Data, issue)
		return triage[issue.Team.ID], nil
	}
	if s.agent.Enabled && !store.CompletesPostCommitWork(ctx) {
		// See generateTriageIntelligenceForIssues: model runs start in the background.
		actor.WorkspaceKey = firstNonEmpty(core.Data.Workspace.URLKey, actor.WorkspaceKey)
		single := len(issueIDs) == 1
		for _, issueID := range issueIDs {
			issue, readErr := s.store.AuthorizedIssueRecord(ctx, query, issueID)
			if readErr != nil {
				continue
			}
			if ok, err := isTriage(&issue); err != nil {
				return nil, err
			} else if !ok {
				continue
			}
			s.refreshTriageIntelligence(ctx, actor, &issue, triageRefreshScope{upgrade: single, edits: single})
		}
		return nil, store.ErrNoMutation
	}
	candidates, err := s.store.BeginIssueSuggestionCandidates(ctx)
	if err != nil {
		return nil, err
	}
	defer candidates.Close()
	var visible []string
	triageCount := 0
	for _, issueID := range issueIDs {
		// The authorization/detail row is needed only while scoring this
		// issue's candidate query. Candidate summaries have their own values.
		if err := func() error {
			readCtx, closeRead := beginIndependentMetadataOutputReads(ctx)
			defer closeRead()
			readCtx = candidates.Context(readCtx)
			issue, readErr := s.store.AuthorizedIssueRecord(readCtx, query, issueID)
			if readErr != nil {
				if postCommitTriageObsolete(readErr) {
					return nil
				}
				return readErr
			}
			visible = append(visible, issueID)
			if ok, err := isTriage(&issue); err != nil {
				return err
			} else if !ok {
				return nil
			}
			triageCount++
			if err := candidates.Start(readCtx, issueID); err != nil {
				return err
			}
			if err := s.triageCandidateIssuesVisit(readCtx, &issue, query, func(candidate domain.Issue) error {
				return candidates.Append(readCtx, candidate)
			}); err != nil {
				return err
			}
			return candidates.Finish()
		}(); err != nil {
			return nil, err
		}
	}
	if triageCount == 0 {
		return nil, store.ErrNoMutation
	}
	issueIDs = visible
	autoMove := triageTeamAutoMove(core.Data.WorkspaceSettings.FeatureSettings.TriageIntelligence)
	// The policy reads end before the write, which needs the work budget
	// they hold for a scope of up to 1000 issues.
	core.Close()
	installed.Close()
	closeViewer()
	owned, closeOwned := beginMetadataOutputReads(ctx)
	defer closeOwned()
	// The callback reads and edits history only through RecordIssueActivity
	// (a team move's activity), so the writer serves history heads.
	input := store.IssueSuggestionWrite{Complete: true, HistoryHeads: true}
	if autoMove {
		// inferTeam proposes the teams of scoring candidates besides the
		// store-derived ones (scoped issues and their projects).
		owned = store.WithIssueRenumbering(owned)
		input.Teams = candidates.Teams(issueIDs)
	}
	// Candidate scoring in the callback uses the writer's admission while it holds the lock.
	owned, report := store.StartMutationTrace(owned, time.Now())
	write := store.ContextWithIssueSuggestionWrite(store.WithIssueRecordMutations(owned, issueIDs...), input)
	err = s.store.MutateWorkspace(write, workspace, "issue.suggestions_generated", "issue_suggestions_batch", nil, generateBoundedTriageMutation(write, issueIDs, candidates, &updated, &results, &generated))
	report(workspace, "issue.suggestions_generated", err)
	if err == nil && !generated {
		return nil, store.ErrNoMutation
	}
	return results, err
}

func generateBoundedTriageMutation(ctx context.Context, issueIDs []string, source *store.IssueSuggestionCandidates, updated *domain.Issue, results *[]domain.Issue, generated *bool) func(*domain.Bootstrap) error {
	team := triageOnlyTeam(ctx)
	return func(data *domain.Bootstrap) error {
		// A write that lost a race to another server runs the callback
		// again: the results are those of the attempt that commits.
		clear(*results)
		*updated, *results, *generated = domain.Issue{}, (*results)[:0], false
		source.ResetAttempt()
		mutatedIDs := map[string]bool{}
		scoped := len(data.Issues)
		var encountered []string
		maxNumber := 0
		// The scan stream (scoped issues, then every encountered issue's
		// candidates) is indexed once per attempt: each scored issue reads
		// only the positions sharing one of its tokens, and a lookup walks
		// only the group holding the first occurrence. The literal scan runs
		// instead when the index is off or its memory is not admitted.
		indexWork, err := source.BeginScores(ctx)
		if err != nil {
			return err
		}
		defer indexWork.Close()
		reserve := func(bytes uint64) error { return indexWork.Reserve(ctx, bytes) }
		index, cache := newTriageCandidateIndex(reserve), newTriageGenerationCache(reserve)
		useIndex := !triageCandidateIndexOff
		var groupStarts []int32
		if useIndex {
			for _, issue := range data.Issues[:scoped] {
				if err := index.add(issue, domain.Issue{}, false); err != nil {
					if !errors.Is(err, store.ErrMetadataWorkBudget) {
						return err
					}
					useIndex = false
					break
				}
			}
		}
		// lookup returns the first occurrence of id in the encountered
		// groups, in encountered order, after keep admits it.
		lookup := func(id string, keep func(domain.Issue) error) (*domain.Issue, error) {
			var found *domain.Issue
			walk := func(group string) error {
				return source.Walk(ctx, group, func(candidate domain.Issue) (bool, error) {
					if candidate.ID != id {
						return true, nil
					}
					if err := keep(candidate); err != nil {
						return false, err
					}
					found = &candidate
					return false, nil
				})
			}
			if useIndex {
				position, ok := index.first(id)
				if !ok {
					return nil, nil
				}
				if int(position) >= scoped {
					group, _ := slices.BinarySearch(groupStarts, position+1)
					return found, walk(encountered[group-1])
				}
			}
			for _, group := range encountered {
				if err := walk(group); err != nil || found != nil {
					return found, err
				}
			}
			return found, nil
		}
		for _, issueID := range issueIDs {
			issue, err := issueByID(data, issueID)
			var fallback *domain.Issue
			if err != nil {
				if mutation, found := source.Mutation(issueID); found {
					fallback = &mutation
				} else if fallback, err = lookup(issueID, func(candidate domain.Issue) error {
					return source.KeepResult(ctx, candidate)
				}); err != nil {
					return err
				}
				issue = fallback
			}
			if issue == nil || !triageIntelligenceEnabled(data.WorkspaceSettings) || !isTriageIssue(data, issue) || team != "" && issue.Team.ID != team {
				continue
			}
			encountered = append(encountered, issueID)
			maxNumber = max(maxNumber, source.Number(issueID))
			if useIndex {
				groupStarts = append(groupStarts, int32(index.length()))
				if err := source.Walk(ctx, issueID, func(candidate domain.Issue) (bool, error) {
					return true, index.add(candidate, triageCandidateView(candidate), true)
				}); err != nil {
					if !errors.Is(err, store.ErrMetadataWorkBudget) {
						return err
					}
					useIndex = false
				}
			}
			if err := func() error {
				scores, err := source.BeginScores(ctx)
				if err != nil {
					return err
				}
				defer scores.Close()
				score := triageIssueScorer(issue)
				ranked := make([]triageSuggestionCandidate, 0, min(scoped, maxTriageSuggestionCandidates))
				mutated := map[string]bool{}
				visit := func(candidate domain.Issue) (bool, error) {
					if len(ranked) >= maxTriageSuggestionCandidates {
						return false, nil
					}
					if mutation, found := source.Mutation(candidate.ID); found && !mutated[candidate.ID] {
						candidate = mutation
						mutated[candidate.ID] = true
					}
					if candidate, ok := score(candidate); ok {
						candidate.issue, err = scores.Project(ctx, candidate.issue)
						if err != nil {
							return false, err
						}
						ranked = append(ranked, candidate)
					}
					return len(ranked) < maxTriageSuggestionCandidates, nil
				}
				indexed := false
				if useIndex {
					if indexed, err = scoreIndexed(ctx, index, data.Issues[:scoped], issue, source, mutatedIDs, scores, &ranked); err != nil {
						return err
					}
				}
				if !indexed {
					for _, candidate := range data.Issues[:scoped] {
						if more, err := visit(candidate); err != nil {
							return err
						} else if !more {
							break
						}
					}
					for _, id := range encountered {
						if len(ranked) >= maxTriageSuggestionCandidates {
							break
						}
						if err := source.Walk(ctx, id, visit); err != nil {
							return err
						}
					}
				}
				sortTriageSuggestionCandidates(ranked)
				now := time.Now().UTC()
				items := generateTeamIssueSuggestions(team, data, issue, now, ranked, cache)
				if fallback != nil {
					data.Issues = append(data.Issues, *fallback)
				}
				// These IDs can outlive the current scoring snapshots.
				for index := range items {
					item := &items[index]
					item.SuggestedIssueID = strings.Clone(item.SuggestedIssueID)
					item.SuggestedProjectID = strings.Clone(item.SuggestedProjectID)
					item.SuggestedUserID = strings.Clone(item.SuggestedUserID)
					item.SuggestedLabelID = strings.Clone(item.SuggestedLabelID)
					item.SuggestedTeamID = strings.Clone(item.SuggestedTeamID)
					if item.SuggestedIssueID != "" && issueByIDValue(data, item.SuggestedIssueID) == nil {
						var target *domain.Issue
						if mutation, found := source.Mutation(item.SuggestedIssueID); found {
							target = &mutation
						} else if target, err = lookup(item.SuggestedIssueID, func(candidate domain.Issue) error {
							return scores.Keep(ctx, candidate)
						}); err != nil {
							return err
						}
						if target != nil {
							data.Issues = append(data.Issues, *target)
						}
					}
				}
				// Team moves read the maximum number of every encountered
				// summary, even summaries outside the scoring cutoff.
				data.Issues = append(data.Issues, domain.Issue{Number: maxNumber})
				issue, err = issueByID(data, issueID)
				if err != nil {
					return err
				}
				storeTriageSuggestions(data, issue, items, now, triageSourceHeuristic, "")
				*updated = *issue
				if fallback != nil {
					if err := source.KeepResult(ctx, *updated); err != nil {
						return err
					}
				}
				*results = append(*results, *updated)
				*generated = true
				for _, candidate := range data.Issues[scoped : len(data.Issues)-1] {
					if err := source.SetMutation(ctx, candidate); err != nil {
						return err
					}
					mutatedIDs[candidate.ID] = true
					maxNumber = max(maxNumber, candidate.Number)
				}
				data.Issues = data.Issues[:scoped]
				return nil
			}(); err != nil {
				return err
			}
		}
		allowed := map[string]bool{}
		for _, id := range issueIDs {
			allowed[id] = true
		}
		data.Issues = slices.DeleteFunc(data.Issues[:scoped], func(item domain.Issue) bool { return !allowed[item.ID] })
		if !*generated {
			return store.ErrNoMutation
		}
		return nil
	}
}

// mcpWorkspaceDataProjected applies the common MCP credential and application
// filters over an installed projection. The caller keeps the projection alive
// until it has finished with the data.
func (s *server) mcpWorkspaceDataProjected(ctx context.Context, actor mcpActor, project func(context.Context, string) (*store.ProjectedWorkspaceRead, error)) (domain.Bootstrap, func(), error) {
	var reads []*store.ProjectedWorkspaceRead
	release := func() {
		for _, read := range reads {
			read.Close()
		}
	}
	data, err := s.mcpWorkspaceDataFrom(ctx, actor, func(ctx context.Context, _ string, userID string) (domain.Bootstrap, error) {
		read, err := project(ctx, userID)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		reads = append(reads, read)
		return read.Data, nil
	})
	return data, release, err
}

// previewIssueSuggestionsBounded is previewIssueSuggestions over the
// installed Viewer fallback and an owned exact projection of the collections
// the preview scores; the scoring code is shared.
func (s *server) previewIssueSuggestionsBounded(w http.ResponseWriter, r *http.Request, text, teamID string) {
	ctx := r.Context()
	actor := mcpActor{WorkspaceKey: workspaceKey(r), User: authUser(r)}
	if actor.User.ID == "" {
		// Legacy WorkspaceMetadata ignores cancellation.
		viewer, ok, err := s.store.BeginInstalledViewerRead(context.WithoutCancel(ctx), actor.WorkspaceKey)
		if err != nil {
			issueRecordsError(w, errors.Join(errors.New("installed viewer"), err))
			return
		}
		if ok {
			defer viewer.Close()
			actor.User = viewer.Viewer()
		}
	}
	if key, ok := ctx.Value(apiKeyContextKey{}).(domain.APIKey); ok {
		actor.APIKey = key
	}
	data, release, err := s.triageAIWorkspaceBounded(ctx, actor)
	if release != nil {
		defer release()
	}
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	s.writeIssueSuggestionPreview(w, r, actor, data, text, teamID)
}

// triageAIWorkspaceBounded replaces mcpWorkspaceData for the triage scorers.
// A missing installed workspace fails as the paged accessor does.
func (s *server) triageAIWorkspaceBounded(ctx context.Context, actor mcpActor) (domain.Bootstrap, func(), error) {
	installed, found, err := s.store.BeginInstalledMetadataRead(context.WithoutCancel(ctx), actor.WorkspaceKey)
	if err != nil {
		return domain.Bootstrap{}, nil, workspaceProjectionError{cause: err}
	}
	if !found {
		return domain.Bootstrap{}, nil, store.ErrAuthForbidden
	}
	data, release, err := s.mcpWorkspaceDataProjected(ctx, actor, installed.TriageProjectedWorkspace)
	return data, func() {
		release()
		installed.Close()
	}, err
}

// runTriageIntelligenceBounded is runTriageIntelligence after the issue read,
// over owned policy inputs and the bounded suggestion writer. Heuristic
// scoring reads its inputs only if the model result isn't used.
func (s *server) runTriageIntelligenceBounded(ctx context.Context, actor mcpActor, query store.IssueRecordQuery, issue domain.Issue, issueID string, options triageRunOptions) (domain.Issue, []domain.IssueSuggestion, error) {
	reads := context.WithoutCancel(ctx)
	installed, found, err := s.store.BeginInstalledMetadataRead(reads, actor.WorkspaceKey)
	if err != nil {
		return domain.Issue{}, nil, err
	}
	var metadata domain.Bootstrap
	if found {
		defer installed.Close()
		policy, err := installed.Select(reads, store.MetadataRecordScope{
			Read: []store.RecordKey{
				{Kind: "workspaceSettings", ID: "featureFlags"}, {Kind: "workspaceSettings", ID: "featureSettings"},
				{Kind: "workspaceSettings", ID: "hipaaCompliance"}, {Kind: "teamSettings", ID: issue.Team.ID},
			},
		})
		if err != nil {
			return domain.Issue{}, nil, err
		}
		defer policy.Close()
		metadata = policy.Data
	}
	return s.runTriageIntelligenceWith(ctx, actor, query, issue, issueID, options, metadata, found,
		func(candidates []domain.Issue, now time.Time) ([]domain.IssueSuggestion, error) {
			scoring, err := installed.TriageScoringInputs(reads)
			if err != nil {
				return nil, err
			}
			defer scoring.Close()
			scoring.Data.Issues = candidates
			return generateTeamIssueSuggestions(triageOnlyTeam(ctx), &scoring.Data, &issue, now, similarTriageIssues(&scoring.Data, &issue), nil), nil
		},
		func(ctx context.Context, scope []string, generated []domain.IssueSuggestion, teamMove bool) (context.Context, func(), error) {
			var input store.IssueSuggestionWrite
			for _, item := range generated {
				input.Users = append(input.Users, item.SuggestedUserID)
				input.Projects = append(input.Projects, item.SuggestedProjectID)
				input.Labels = append(input.Labels, item.SuggestedLabelID)
				input.Teams = append(input.Teams, item.SuggestedTeamID)
			}
			owned, release := beginMetadataOutputReads(ctx)
			if teamMove {
				owned = store.WithIssueRenumbering(owned)
			}
			return store.ContextWithIssueSuggestionWrite(store.WithIssueRecordMutations(owned, scope...), input), release, nil
		})
}

// triageCandidateView is what the bounded scan keeps of a candidate summary:
// the fields IssueSuggestionScores.Project retains (projecting the view gives
// the summary's projection) plus the archive and state checks of scoring.
func triageCandidateView(candidate domain.Issue) domain.Issue {
	title := candidate.Title
	if candidate.Identifier != "" {
		title = ""
	}
	view := domain.Issue{ID: candidate.ID, Identifier: candidate.Identifier, Title: title, UpdatedAt: candidate.UpdatedAt,
		Team: domain.Team{ID: candidate.Team.ID}, State: domain.WorkflowState{Type: candidate.State.Type}, ArchivedAt: candidate.ArchivedAt}
	if candidate.Project != nil {
		view.Project = &domain.ProjectSummary{ID: candidate.Project.ID}
	}
	if candidate.Assignee != nil {
		view.Assignee = &domain.User{ID: candidate.Assignee.ID}
	}
	if len(candidate.Labels) != 0 {
		view.Labels = make([]domain.IssueLabel, len(candidate.Labels))
		for index, label := range candidate.Labels {
			view.Labels[index].ID = label.ID
		}
	}
	return view
}

// scoreIndexed is the bounded scoring visit over the indexed stream: scoped
// issues (current values), then the encountered groups' candidate views.
// Only positions sharing a token with issue can be accepted. A group entry's
// positions share one view, so it is scored once and its accepted positions
// are merged in stream order up to the cut-off. The first occurrence of an
// ID with a source mutation is scored as that mutation, as the visit does.
// It reports false, with ranked emptied, when an ID has a mutation whose
// first occurrence was not forced, and the caller scans instead.
func scoreIndexed(ctx context.Context, index *triageCandidateIndex, scoped []domain.Issue, issue *domain.Issue, source *store.IssueSuggestionCandidates,
	mutatedIDs map[string]bool, scores *store.IssueSuggestionScores, ranked *[]triageSuggestionCandidate) (bool, error) {
	s := newTriageIssueScore(issue)
	score := triageIssueScorer(issue)
	forced := map[int32]bool{}
	for id := range mutatedIDs {
		if position, found := index.first(id); found {
			forced[position] = true
		}
	}
	index.count(s.title, s.description)
	defer index.done()
	mutated := map[string]bool{}
	// evaluate scores one position as the visit does.
	evaluate := func(position int32, candidate domain.Issue, titleScore, descriptionScore float64) (triageSuggestionCandidate, bool, bool) {
		if mutation, found := source.Mutation(candidate.ID); found && !mutated[candidate.ID] {
			if !forced[position] {
				return triageSuggestionCandidate{}, false, false
			}
			mutated[candidate.ID] = true
			scored, ok := score(mutation)
			return scored, ok, true
		}
		if !s.eligible(candidate) {
			return triageSuggestionCandidate{}, false, true
		}
		scored, ok := s.finish(candidate, titleScore, descriptionScore)
		return scored, ok, true
	}
	accept := func(scored triageSuggestionCandidate) error {
		var err error
		if scored.issue, err = scores.Project(ctx, scored.issue); err != nil {
			return err
		}
		*ranked = append(*ranked, scored)
		return nil
	}
	abandon := func() (bool, error) {
		*ranked = (*ranked)[:0]
		return false, nil
	}
	// Scoped issues: each position has its own current value.
	for position := range int32(len(scoped)) {
		if len(*ranked) >= maxTriageSuggestionCandidates {
			return true, nil
		}
		entry := index.entryOf[position]
		if !index.isTouched(entry) && !forced[position] {
			continue
		}
		titleScore, descriptionScore := index.similarity(position, s.title, s.description)
		scored, ok, valid := evaluate(position, scoped[position], titleScore, descriptionScore)
		if !valid {
			return abandon()
		}
		if ok {
			if err := accept(scored); err != nil {
				return false, err
			}
		}
	}
	// Group entries: one score per view; forced positions on their own.
	var runs triageAcceptedRuns
	applied := map[int32]bool{}
	for position := range forced {
		if int(position) < len(scoped) {
			continue
		}
		mutation, found := source.Mutation(index.value(position).ID)
		if !found || mutated[mutation.ID] {
			continue
		}
		mutated[mutation.ID] = true
		applied[position] = true
		if scored, ok := score(mutation); ok {
			runs = append(runs, &triageAcceptedRun{positions: []int32{position}, scored: scored})
		}
	}
	for _, entry := range index.touched {
		values := &index.entries[entry]
		if len(values.positions) == 0 || int(values.positions[0]) < len(scoped) {
			continue
		}
		view := values.value
		if _, found := source.Mutation(view.ID); found && !mutatedIDs[view.ID] {
			return abandon()
		}
		if !s.eligible(view) {
			continue
		}
		titleScore, descriptionScore := index.similarity(values.positions[0], s.title, s.description)
		if scored, ok := s.finish(view, titleScore, descriptionScore); ok {
			// A forced position of the view was scored as its mutation.
			positions := values.positions
			if len(applied) != 0 {
				positions = slices.DeleteFunc(slices.Clone(positions), func(position int32) bool { return applied[position] })
			}
			if len(positions) != 0 {
				runs = append(runs, &triageAcceptedRun{positions: positions, scored: scored})
			}
		}
	}
	// The accepted positions in stream order, up to the cut-off.
	heap.Init(&runs)
	for len(runs) != 0 && len(*ranked) < maxTriageSuggestionCandidates {
		next := runs[0]
		if err := accept(next.scored); err != nil {
			return false, err
		}
		if next.cursor++; next.cursor < len(next.positions) {
			heap.Fix(&runs, 0)
		} else {
			heap.Pop(&runs)
		}
	}
	return true, nil
}

// triageAcceptedRuns is a heap of accepted scan runs ordered by the stream
// position of their next occurrence.
type triageAcceptedRun struct {
	positions []int32
	cursor    int
	scored    triageSuggestionCandidate
}

type triageAcceptedRuns []*triageAcceptedRun

func (h triageAcceptedRuns) Len() int { return len(h) }
func (h triageAcceptedRuns) Less(i, j int) bool {
	return h[i].positions[h[i].cursor] < h[j].positions[h[j].cursor]
}
func (h triageAcceptedRuns) Swap(i, j int)  { h[i], h[j] = h[j], h[i] }
func (h *triageAcceptedRuns) Push(item any) { *h = append(*h, item.(*triageAcceptedRun)) }
func (h *triageAcceptedRuns) Pop() any {
	old := *h
	item := old[len(old)-1]
	*h = old[:len(old)-1]
	return item
}
