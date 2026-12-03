package main

import (
	"net/http"
	"slices"
	"sort"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

type directoryPageItem[T any] struct {
	key   pageKey
	value T
}

// directoryPage preserves paginateConnection's stable ties and cursor flags
// while keeping at most one page of candidate keys.
type directoryPage[T any] struct {
	args                   pageArgs
	items                  []directoryPageItem[T]
	total, start, eligible int
}

func (p *directoryPage[T]) add(key pageKey, value T) {
	p.total++
	if p.args.After != nil && comparePageKeys(key, p.args.After.key()) <= 0 {
		p.start++
		return
	}
	if p.args.Before != nil && comparePageKeys(key, p.args.Before.key()) >= 0 {
		return
	}
	p.eligible++
	i, _ := slices.BinarySearchFunc(p.items, key, func(item directoryPageItem[T], target pageKey) int {
		if n := comparePageKeys(item.key, target); n != 0 {
			return n
		}
		return -1 // Insert after candidates with the same key.
	})
	if len(p.items) == p.args.Size {
		if p.args.Backward {
			if i == 0 {
				return
			}
			p.items = slices.Delete(p.items, 0, 1)
			i--
		} else {
			if i == len(p.items) {
				return
			}
			p.items = p.items[:len(p.items)-1]
		}
	}
	p.items = slices.Insert(p.items, i, directoryPageItem[T]{key, value})
}

func (p *directoryPage[T]) info() pageInfo {
	from := p.start
	if p.args.Backward {
		from += p.eligible - len(p.items)
	}
	info := pageInfo{HasPreviousPage: from > 0, HasNextPage: from+len(p.items) < p.total}
	if len(p.items) > 0 {
		first, last := p.items[0].key.cursor(p.args.OrderBy), p.items[len(p.items)-1].key.cursor(p.args.OrderBy)
		info.StartCursor, info.EndCursor = &first, &last
	}
	return info
}

// addWorkflowFamily seeks the cursor within a family and offers its best
// page of keys. The remaining keys affect page flags only.
func addWorkflowFamily(page *directoryPage[store.DirectoryStateHeader], family []store.DirectoryStateHeader) int {
	start, end, examined := 0, len(family), 0
	if page.args.After != nil {
		cursor := page.args.After.key()
		start = sort.Search(end, func(i int) bool {
			examined++
			return comparePageKeys(pageKey{ID: family[i].State.ID}, cursor) > 0
		})
	}
	if page.args.Before != nil {
		cursor := page.args.Before.key()
		end = sort.Search(end, func(i int) bool {
			examined++
			return comparePageKeys(pageKey{ID: family[i].State.ID}, cursor) >= 0
		})
	}
	selected := family[start:end]
	if page.args.Backward {
		selected = selected[max(0, len(selected)-page.args.Size):]
	} else {
		selected = selected[:min(len(selected), page.args.Size)]
	}
	page.total += len(family) - len(selected)
	page.start += start
	page.eligible += end - start - len(selected)
	for _, header := range selected {
		page.add(pageKey{ID: header.State.ID}, header)
	}
	return examined + len(selected)
}

func directoryFilter(w http.ResponseWriter, r *http.Request, fields filterFields) (filterNode, bool) {
	filter, err := parseResourceFilter(r.URL.Query().Get("filter"))
	if err == nil && filter != nil {
		err = validateFilter(filter, fields, 0)
	}
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, err.Error())
		return nil, false
	}
	return filter, true
}

func writeBoundedTeamsConnection(w http.ResponseWriter, r *http.Request, read *store.PublicDirectoryRead) {
	args, err := parsePageArgs(r)
	if err != nil {
		writePageArgsError(w, err)
		return
	}
	fields := typedFields(teamDirectoryFields(read.Data.TeamParents))
	filter, ok := directoryFilter(w, r, fields)
	if !ok {
		return
	}
	ctx := r.Context()
	selection := telemetry.Begin(ctx, telemetry.DirectorySelect)
	page := directoryPage[store.DirectoryTeamHeader]{args: args}
	archived := includeArchived(r)
	err = read.VisitTeams(ctx, func(header store.DirectoryTeamHeader) {
		team := header.Team
		if (archived || team.ArchivedAt == nil && team.RetiredAt == nil) && matchesFilter(team, filter, fields) {
			page.add(teamDirectoryKey(team, args.OrderBy), header)
		}
	})
	selection.End()
	if err != nil {
		publicDirectoryError(w, r, err)
		return
	}
	result := connection[domain.Team]{Nodes: make([]domain.Team, 0, len(page.items)), PageInfo: page.info()}
	for _, item := range page.items {
		team, err := read.Team(ctx, item.value)
		if err != nil {
			publicDirectoryError(w, r, err)
			return
		}
		result.Nodes = append(result.Nodes, team)
	}
	if err := read.Validate(ctx); err != nil {
		publicDirectoryError(w, r, err)
		return
	}
	defer telemetry.Begin(ctx, telemetry.DirectoryEncode).End()
	writeJSON(w, http.StatusOK, result)
}

func writeBoundedUsersConnection(w http.ResponseWriter, r *http.Request, read *store.PublicDirectoryRead) {
	args, err := parsePageArgs(r)
	if err != nil {
		writePageArgsError(w, err)
		return
	}
	var header store.DirectoryUserHeader
	fields := typedFields(userDirectoryFields(read.Data.Viewer.ID, func(string) string { return header.Role }, func(string) time.Time { return header.JoinedAt }))
	filter, ok := directoryFilter(w, r, fields)
	if !ok {
		return
	}
	ctx := r.Context()
	selection := telemetry.Begin(ctx, telemetry.DirectorySelect)
	disabled := includeArchived(r) || r.URL.Query().Get("includeDisabled") == "true"
	ids := make([]string, 0, args.Size)
	var info pageInfo
	if filter == nil {
		key := func(cursor *pageCursor) *store.DirectoryUserKey {
			if cursor == nil {
				return nil
			}
			value := cursor.key()
			return &store.DirectoryUserKey{ID: value.ID, JoinedAt: value.At}
		}
		var page store.DirectoryUserPage
		page, err = read.PageUserKeys(key(args.After), key(args.Before), args.Size, args.Backward, disabled)
		info.HasPreviousPage, info.HasNextPage = page.HasPreviousPage, page.HasNextPage
		for _, item := range page.Keys {
			ids = append(ids, item.ID)
		}
		if len(page.Keys) > 0 {
			first, last := page.Keys[0], page.Keys[len(page.Keys)-1]
			start := (pageKey{ID: first.ID, At: first.JoinedAt}).cursor(args.OrderBy)
			end := (pageKey{ID: last.ID, At: last.JoinedAt}).cursor(args.OrderBy)
			info.StartCursor, info.EndCursor = &start, &end
		}
	} else {
		page := directoryPage[struct{}]{args: args}
		err = read.VisitUsers(func(candidate store.DirectoryUserHeader) {
			header = candidate
			if (disabled || header.User.Active) && matchesFilter(header.User, filter, fields) {
				page.add(pageKey{At: header.JoinedAt, ID: header.User.ID}, struct{}{})
			}
		})
		info = page.info()
		for _, item := range page.items {
			ids = append(ids, item.key.ID)
		}
	}
	selection.End()
	if err != nil {
		publicDirectoryError(w, r, err)
		return
	}
	users, err := read.Users(ids)
	read.FinishSQL()
	if err != nil {
		publicDirectoryError(w, r, err)
		return
	}
	result := connection[domain.User]{Nodes: make([]domain.User, 0, len(ids)), PageInfo: info}
	key, credential := ctx.Value(apiKeyContextKey{}).(domain.APIKey)
	for _, id := range ids {
		user, found := users[id]
		if !found {
			publicDirectoryError(w, r, store.ErrMetadataRecordQuery)
			return
		}
		user.AppScopes = nil
		if credential && apiKeyTeamRestrictionSelected(key) {
			store.RedactUserTeams(&user, func(id string) bool { return slices.Contains(key.TeamIDs, id) })
		}
		result.Nodes = append(result.Nodes, user)
	}
	if err := read.Validate(ctx); err != nil {
		publicDirectoryError(w, r, err)
		return
	}
	defer telemetry.Begin(ctx, telemetry.DirectoryEncode).End()
	writeJSON(w, http.StatusOK, result)
}

func writeBoundedWorkflowStatesConnection(w http.ResponseWriter, r *http.Request, read *store.PublicDirectoryRead) {
	args, err := parsePageArgs(r, "createdAt")
	if err != nil {
		writePageArgsError(w, err)
		return
	}
	teams := visibleTeamSet(read.Data)
	fields := typedFields(workflowDirectoryFields(teams))
	filter, ok := directoryFilter(w, r, fields)
	if !ok {
		return
	}
	ctx := r.Context()
	selection := telemetry.Begin(ctx, telemetry.DirectorySelect)
	requested := queryValues(r, "teamId")
	var sequence []string
	families := map[string]bool{}
	for _, team := range read.Data.Teams {
		if len(requested) != 0 && !slices.Contains(requested, team.ID) && !slices.Contains(requested, team.Key) {
			continue
		}
		id, seen := team.ID, map[string]bool{}
		for !seen[id] {
			seen[id] = true
			settings := read.Data.TeamSettings[id]
			if !settings.InheritWorkflowStatuses || settings.ParentTeamID == "" {
				if _, visible := teams[id]; visible {
					sequence = append(sequence, id)
					families[id] = true
				}
				break
			}
			id = settings.ParentTeamID
		}
	}
	headers, err := read.WorkflowHeaders(ctx, families)
	page := directoryPage[store.DirectoryStateHeader]{args: args}
	if err == nil {
		rows, examined := telemetry.Begin(ctx, telemetry.DirectoryRows), 0
		for _, id := range sequence {
			if err = ctx.Err(); err != nil {
				break
			}
			if filter == nil {
				examined += addWorkflowFamily(&page, headers[id])
				continue
			}
			for _, header := range headers[id] {
				examined++
				if matchesFilter(header.State, filter, fields) {
					page.add(pageKey{ID: header.State.ID}, header)
				}
			}
		}
		rows.EndDirectoryRows(examined)
	}
	selection.End()
	if err != nil {
		publicDirectoryError(w, r, err)
		return
	}
	result := connection[domain.WorkflowState]{Nodes: make([]domain.WorkflowState, 0, len(page.items)), PageInfo: page.info()}
	for _, item := range page.items {
		state, err := read.WorkflowState(ctx, item.value)
		if err != nil {
			publicDirectoryError(w, r, err)
			return
		}
		result.Nodes = append(result.Nodes, state)
	}
	if err := read.Validate(ctx); err != nil {
		publicDirectoryError(w, r, err)
		return
	}
	defer telemetry.Begin(ctx, telemetry.DirectoryEncode).End()
	writeJSON(w, http.StatusOK, result)
}
