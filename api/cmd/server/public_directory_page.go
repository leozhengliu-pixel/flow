package main

import (
	"context"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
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
	occurrences            *pageOccurrences
	items                  []directoryPageItem[T]
	total, start, eligible int
}

func (p *directoryPage[T]) add(key pageKey, value T) {
	p.total++
	if p.occurrences != nil {
		key = p.occurrences.atBoundary(key)
	}
	if p.args.After != nil && comparePageKeys(key, p.args.After.afterKey()) <= 0 {
		p.start++
		return
	}
	if p.args.Before != nil && comparePageKeys(key, p.args.Before.key()) >= 0 {
		return
	}
	p.eligible++
	i, _ := slices.BinarySearchFunc(p.items, key, func(item directoryPageItem[T], target pageKey) int {
		if n := comparePageKeyValues(item.key, target); n != 0 {
			return n
		}
		return -1 // Ties are visited in source order.
	})
	if p.occurrences != nil {
		var previous pageKey
		if i > 0 {
			previous = p.items[i-1].key
		}
		key = key.afterOccurrence(previous)
	}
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

func (p *directoryPage[T]) connection() connection[T] {
	result := connection[T]{Nodes: make([]T, 0, len(p.items)), PageInfo: p.info()}
	for _, item := range p.items {
		result.Nodes = append(result.Nodes, item.value)
	}
	return result
}

type workflowDirectoryFamilies struct {
	sequence []string
	headers  map[string][]store.DirectoryStateHeader
}

// visitOccurrences finds a state's runs of equal IDs in family order without
// materializing the repeated families. The visitor receives a one-based
// source position and the number of occurrences in the run.
func (f workflowDirectoryFamilies) visitOccurrences(id string, examined *int, visit func(int, int) bool) {
	offset := 1
	for _, team := range f.sequence {
		family := f.headers[team]
		first, found := slices.BinarySearchFunc(family, id, func(header store.DirectoryStateHeader, target string) int {
			(*examined)++
			return strings.Compare(target, header.State.ID)
		})
		if found {
			count := 1
			if first+1 < len(family) {
				(*examined)++
				if family[first+1].State.ID == id {
					count = 2 + sort.Search(len(family)-first-2, func(i int) bool {
						(*examined)++
						return family[first+2+i].State.ID != id
					})
				}
			}
			if visit(offset+first, count) {
				return
			}
		}
		offset += len(family)
	}
}

func (f workflowDirectoryFamilies) sourceCursor(cursor *pageCursor, examined *int) *pageCursor {
	if cursor == nil || cursor.Occurrence == 0 {
		return cursor
	}
	bound, remaining := *cursor, cursor.Occurrence
	bound.Occurrence = math.MaxInt
	f.visitOccurrences(cursor.ID, examined, func(first, count int) bool {
		if remaining <= count {
			bound.Occurrence = first + remaining - 1
			return true
		}
		remaining -= count
		return false
	})
	return &bound
}

func (f workflowDirectoryFamilies) numberOccurrence(key *pageKey, examined *int) {
	position, occurrence := key.Occurrence, 0
	f.visitOccurrences(key.ID, examined, func(first, count int) bool {
		if within := position - first + 1; within <= count {
			occurrence += within
			return true
		}
		occurrence += count
		return false
	})
	key.Occurrence = occurrence
}

// The fast path uses source positions for in-memory selection and converts
// only the cursor and page endpoints to and from ranks among equal IDs.
func (f workflowDirectoryFamilies) addPage(ctx context.Context, page *directoryPage[store.DirectoryStateHeader], examined *int) error {
	page.args.After = f.sourceCursor(page.args.After, examined)
	page.args.Before = f.sourceCursor(page.args.Before, examined)
	offset := 1
	for _, id := range f.sequence {
		if err := ctx.Err(); err != nil {
			return err
		}
		family := f.headers[id]
		*examined += addWorkflowFamily(page, family, offset)
		offset += len(family)
	}
	if len(page.items) > 0 {
		f.numberOccurrence(&page.items[0].key, examined)
		if len(page.items) > 1 {
			f.numberOccurrence(&page.items[len(page.items)-1].key, examined)
		}
	}
	return ctx.Err()
}

// addWorkflowFamily seeks the cursor within a family and offers its best
// page of keys. The remaining keys affect page flags only.
func addWorkflowFamily(page *directoryPage[store.DirectoryStateHeader], family []store.DirectoryStateHeader, offset int) int {
	key := func(i int) pageKey { return pageKey{ID: family[i].State.ID, Occurrence: offset + i} }
	start, end, examined := 0, len(family), 0
	if page.args.After != nil {
		cursor := page.args.After.afterKey()
		start = sort.Search(end, func(i int) bool {
			examined++
			return comparePageKeys(key(i), cursor) > 0
		})
	}
	if page.args.Before != nil {
		cursor := page.args.Before.key()
		end = sort.Search(end, func(i int) bool {
			examined++
			return comparePageKeys(key(i), cursor) >= 0
		})
	}
	from, to := start, min(end, start+page.args.Size)
	if page.args.Backward {
		from, to = max(start, end-page.args.Size), end
	}
	selected := to - from
	page.total += len(family) - selected
	page.start += start
	page.eligible += end - start - selected
	for i := from; i < to; i++ {
		page.add(key(i), family[i])
	}
	return examined + selected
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

func writeDirectoryConnection[T any](w http.ResponseWriter, r *http.Request, items []T, fields filterFields, key func(T, string) pageKey, orderings ...string) {
	args, err := parsePageArgs(r, orderings...)
	if err != nil {
		writePageArgsError(w, err)
		return
	}
	filter, ok := directoryFilter(w, r, fields)
	if !ok {
		return
	}
	page := directoryPage[T]{args: args, occurrences: newPageOccurrences(args)}
	for _, item := range items {
		if matchesFilter(item, filter, fields) {
			page.add(key(item, args.OrderBy), item)
		}
	}
	writeJSON(w, http.StatusOK, page.connection())
}

func (s *server) validateDirectoryRead(w http.ResponseWriter, r *http.Request, read *store.PublicDirectoryRead) bool {
	if err := s.validateReadCredential(r); err != nil {
		publicDirectoryError(w, r, err)
		return false
	}
	if err := read.Validate(r.Context()); err != nil {
		publicDirectoryError(w, r, err)
		return false
	}
	return true
}

func (s *server) writeBoundedTeamsConnection(w http.ResponseWriter, r *http.Request, read *store.PublicDirectoryRead) {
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
	page := directoryPage[store.DirectoryTeamHeader]{args: args, occurrences: newPageOccurrences(args)}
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
	if !s.validateDirectoryRead(w, r, read) {
		return
	}
	defer telemetry.Begin(ctx, telemetry.DirectoryEncode).End()
	writeJSON(w, http.StatusOK, result)
}

func (s *server) writeBoundedUsersConnection(w http.ResponseWriter, r *http.Request, read *store.PublicDirectoryRead) {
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
	if !s.validateDirectoryRead(w, r, read) {
		return
	}
	defer telemetry.Begin(ctx, telemetry.DirectoryEncode).End()
	writeJSON(w, http.StatusOK, result)
}

func (s *server) writeBoundedWorkflowStatesConnection(w http.ResponseWriter, r *http.Request, read *store.PublicDirectoryRead) {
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
		if filter == nil {
			err = (workflowDirectoryFamilies{sequence: sequence, headers: headers}).addPage(ctx, &page, &examined)
		} else {
			page.occurrences = newPageOccurrences(args)
			for _, id := range sequence {
				if err = ctx.Err(); err != nil {
					break
				}
				for _, header := range headers[id] {
					examined++
					if matchesFilter(header.State, filter, fields) {
						page.add(pageKey{ID: header.State.ID}, header)
					}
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
	if !s.validateDirectoryRead(w, r, read) {
		return
	}
	defer telemetry.Begin(ctx, telemetry.DirectoryEncode).End()
	writeJSON(w, http.StatusOK, result)
}
