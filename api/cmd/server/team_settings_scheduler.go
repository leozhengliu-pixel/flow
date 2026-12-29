package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) maintainTeamSettings(ctx context.Context, key string, now time.Time) error {
	var metadata domain.Bootstrap
	var ok bool
	if s.store.BoundedMetadataEnabled() {
		read, found, err := s.store.BeginTeamMaintenanceRead(ctx, key)
		if err != nil {
			return err
		}
		ok = found
		if found {
			defer read.Close()
			metadata = read.Data
		}
	} else {
		metadata, ok = s.store.WorkspaceMetadataFields(key, "teams", "teamSettings", "projects")
	}
	if !ok {
		return nil
	}
	triageErr := s.queueTriageRecovery(ctx, key, metadata.TeamSettings, now)
	// Teams sharing a mode and age limit are checked together, five per
	// indexed query (the page limit keeps up to 100 candidates per team), so
	// an idle sweep costs a fifth of the per-team queries.
	type sweep struct {
		mode   string
		months int
	}
	groups := map[sweep][]string{}
	order := []sweep{}
	for _, team := range metadata.Teams {
		settings := metadata.TeamSettings[team.ID]
		for _, mode := range []string{"stale", "archive"} {
			months := settings.AutoArchiveMonths
			if mode == "stale" {
				if !settings.AutoCloseStale {
					continue
				}
				months = settings.StaleMonths
			}
			if months <= 0 {
				continue
			}
			key := sweep{mode, months}
			if _, known := groups[key]; !known {
				order = append(order, key)
			}
			groups[key] = append(groups[key], team.ID)
		}
	}
	deferred := 0
	defer func() {
		if deferred > 0 {
			log.Printf("Scheduled issue conflicts workspace=%s deferred=%d", key, deferred)
		}
	}()
	for _, group := range order {
		mode, teamIDs := group.mode, groups[group]
		status := store.IssueFilter{Field: "statusType", Values: []string{"completed", "canceled"}}
		if mode == "stale" {
			status.Operator = "isNot"
		}
		cutoff := now.AddDate(0, -group.months, 0)
		const teamsPerPage = 5
		for batch := range slices.Chunk(teamIDs, teamsPerPage) {
			var perTeam [teamsPerPage]struct {
				count int
				scope store.IssueMutationScope
			}
			type candidateKey struct {
				ID, team string
				Version  int64
				updated  time.Time
			}
			candidates, seen := []candidateKey{}, map[string]bool{}
			collect := func(teams []string) (bool, error) {
				query := store.IssueRecordQuery{Workspace: key, TeamIDs: teams, Limit: 100 * len(teams), Summary: true, Sort: "updatedAt", Direction: "asc", Filter: store.IssueFilter{And: []store.IssueFilter{status, {Field: "updatedAt", Operator: "before", Values: []string{cutoff.Format(time.RFC3339)}}}}}
				for {
					page, err := s.store.QueryIssueRecords(ctx, query)
					for _, row := range page.Items {
						i := slices.Index(batch, row.Team.ID)
						if i < 0 || perTeam[i].count >= 100 || seen[row.ID] {
							continue
						}
						seen[row.ID] = true
						perTeam[i].count++
						candidates = append(candidates, candidateKey{row.ID, row.Team.ID, row.Version, row.UpdatedAt})
					}
					// A summary page can reach its byte limit before its row limit.
					query.Limit -= len(page.Items)
					if err != nil || !page.HasMore || query.Limit == 0 {
						return page.HasMore, err
					}
					query.Cursor = page.NextCursor
				}
			}
			if more, err := collect(batch); err != nil {
				return err
			} else if more && len(batch) > 1 {
				shared := len(candidates)
				for i, id := range batch {
					if perTeam[i].count < 100 {
						if _, err := collect([]string{id}); err != nil {
							return err
						}
					}
				}
				slices.SortFunc(candidates[shared:], func(a, b candidateKey) int {
					return cmp.Or(a.updated.Compare(b.updated), cmp.Compare(a.ID, b.ID))
				})
			}
			for _, candidate := range candidates {
				team := domain.Team{ID: candidate.team}
				i := slices.Index(batch, team.ID)
				entry := &perTeam[i]
				if !entry.scope.ReuseLockedTarget {
					if mode == "archive" {
						entry.scope = store.ScheduledIssueArchiveScope(team.ID, now)
					} else {
						entry.scope = store.IssueMutationScope{ScheduledClose: true, IncludeFamily: true, Payload: map[string]string{"automation": mode}}
					}
					entry.scope.ReuseLockedTarget = true
				}
				_, err := s.store.UpdateIssueRecord(ctx, key, candidate.ID, &candidate.Version, entry.scope, func(data *domain.Bootstrap, issue *domain.Issue) error {
					if issue.Team.ID != team.ID || issue.ArchivedAt != nil {
						return store.ErrNoMutation
					}
					settings := data.TeamSettings[team.ID]
					months := settings.AutoArchiveMonths
					if mode == "stale" {
						if !settings.AutoCloseStale {
							return store.ErrNoMutation
						}
						months = settings.StaleMonths
					}
					if months <= 0 || !issue.UpdatedAt.Before(now.AddDate(0, -months, 0)) {
						return store.ErrNoMutation
					}
					if mode == "archive" {
						if issue.State.Type != "completed" && issue.State.Type != "canceled" {
							return store.ErrNoMutation
						}
						issue.ArchivedAt = &now
						issue.UpdatedAt = now
						appendActivity(data, issue.ID, "issue.archived", data.Viewer, map[string]string{"automation": "autoArchive"})
						return nil
					}
					if issue.State.Type == "completed" || issue.State.Type == "canceled" {
						return store.ErrNoMutation
					}
					stateID := settings.StaleStatusID
					if stateID == "" {
						for _, state := range statesForTeam(data, team.ID) {
							if state.Type == "canceled" {
								stateID = state.ID
								break
							}
						}
					}
					state := stateForTeam(data, team.ID, stateID)
					if state == nil || (state.Type != "completed" && state.Type != "canceled") {
						return store.ErrNoMutation
					}
					changes, err := applyUpdate(data, issue, domain.IssueUpdateInput{StateID: &stateID})
					if err != nil {
						return store.ErrNoMutation
					}
					issue.AutoClosed = true
					issue.AutoClosedAt = &now
					issue.UpdatedAt = now
					issue.StatusChangedAt = &now
					if state.Type == "completed" {
						issue.CompletedAt = &now
					} else {
						issue.CanceledAt = &now
					}
					changes["automation"] = "autoCloseStale"
					activity := appendActivity(data, issue.ID, "issue.updated", data.Viewer, changes)
					appendIssueNotifications(data, *issue, activity, nil)
					return nil
				})
				switch {
				case ctx.Err() != nil, store.MayHaveCommitted(err), errors.Is(err, store.ErrRecordJournalCoverage), errors.Is(err, store.ErrBoundedMetadataCoverage):
					return errors.Join(err, ctx.Err())
				case errors.Is(err, store.ErrConcurrentWrite), store.DatabaseWriteContended(err):
					deferred++
				case err != nil && !errors.Is(err, store.ErrNoMutation) && !errors.Is(err, store.ErrIssueVersion) && !errors.Is(err, sql.ErrNoRows):
					return err
				}
			}
		}
	}
	return errors.Join(triageErr, s.store.ArchiveStaleProjects(ctx, key, metadata, now))
}
