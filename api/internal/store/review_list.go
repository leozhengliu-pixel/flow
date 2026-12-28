package store

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

type ReviewPage struct {
	Items      []domain.CodeReview
	NextCursor string
}

// ReviewListPage reads one window in collection order. A page can be empty
// after authorization, so its continuation follows the last candidate read.
func (s *SQLiteStore) ReviewListPage(ctx context.Context, workspace, principal string, key *domain.APIKey, authDisabled bool, limit int, cursor string) (ReviewPage, error) {
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 100)
	order, skip, err := reviewListPosition(cursor)
	if err != nil {
		return ReviewPage{}, err
	}
	if authDisabled || s.metadataResidency == nil {
		return s.readReviewListPage(ctx, workspace, principal, key, authDisabled, limit, cursor != "", order, skip)
	}
	ctx = context.WithValue(ctx, metadataPageWorkKey{}, true)
	deadline := time.Now().Add(time.Duration(metadataWorkRetryWait.Load()))
	for {
		attempt, demand := withMetadataWorkDemand(ctx)
		page, err := s.readReviewListPage(attempt, workspace, principal, key, false, limit, cursor != "", order, skip)
		if issueRecordSQLSnapshot(ctx) || !MetadataWorkContended(err) || !s.awaitMetadataWork(ctx, demand, deadline) {
			return page, err
		}
	}
}

func (s *SQLiteStore) readReviewListPage(ctx context.Context, workspace, principal string, key *domain.APIKey, authDisabled bool, limit int, continued bool, order int64, skip int) (ReviewPage, error) {
	if !authDisabled && s.metadataResidency != nil {
		// Reserve ResolveAccess's base allowance before taking a connection.
		work, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
		if err != nil {
			return ReviewPage{}, err
		}
		defer release()
		ctx = work
	}
	var err error
	snapshot := ctx
	tx, pinned := heldWorkspaceReader(ctx, s, workspace)
	pinned = pinned && issueRecordSQLSnapshot(ctx)
	if !pinned {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return ReviewPage{}, err
		}
		defer tx.Rollback()
		snapshot = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
	}

	var access AccessContext
	if !authDisabled {
		// ResolveAccess can borrow the installed team policy when it matches
		// this snapshot. Keep its reservation until projection is complete.
		owner := &ResourceRead{store: s}
		defer owner.Close()
		snapshot, _ = withResourcePolicyMemo(snapshot, owner)
		timing := telemetry.Begin(snapshot, telemetry.ReviewListPolicy)
		access, err = s.ResolveAccess(snapshot, workspace, principal, key)
		timing.End()
		if err != nil {
			return ReviewPage{}, err
		}
	}
	page, err := readReviewListRows(snapshot, tx, workspace, limit, continued, order, skip)
	if err != nil {
		return ReviewPage{}, err
	}
	if !authDisabled {
		if err := s.projectReviewListPage(snapshot, access.policy, &page); err != nil {
			return ReviewPage{}, err
		}
	}
	if pinned {
		// The browser ends its authorization snapshot and verifies delivery.
		return page, nil
	}
	if err := tx.Rollback(); err != nil {
		return ReviewPage{}, err
	}
	if !authDisabled {
		defer telemetry.Begin(ctx, telemetry.ReviewListPolicy).End()
		if err := s.ValidateAccess(ctx, access); err != nil {
			return ReviewPage{}, err
		}
	}
	return page, nil
}

func reviewListPosition(cursor string) (order int64, skip int, err error) {
	if cursor == "" {
		return 0, 0, nil
	}
	if len(cursor) > 42 {
		return 0, 0, ErrIssueQuery
	}
	first, second, tied := strings.Cut(cursor, ".")
	order, err = strconv.ParseInt(first, 10, 64)
	if err != nil {
		return 0, 0, ErrIssueQuery
	}
	if tied {
		skip, err = strconv.Atoi(second)
		if err != nil || skip <= 0 {
			return 0, 0, ErrIssueQuery
		}
	}
	return order, skip, nil
}

func readReviewListRows(ctx context.Context, tx *sqlTx, workspace string, limit int, continued bool, order int64, skip int) (ReviewPage, error) {
	defer telemetry.Begin(ctx, telemetry.ReviewListRows).End()
	page := ReviewPage{Items: []domain.CodeReview{}}
	query := `SELECT collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field='reviews'`
	args := []any{workspace}
	if continued {
		if skip == 0 {
			query += ` AND collection_order>=?`
			args = append(args, order)
		} else {
			// Tied ordinals occur in older records. Count within that ordinal
			// so a continuation never exposes an unseen review's record key.
			query += ` AND collection_order>=? AND (collection_order>? OR record_key>=(
				SELECT record_key FROM workspace_metadata_records
				WHERE workspace_key=? AND field='reviews' AND collection_order=?
				ORDER BY record_key LIMIT 1 OFFSET ?))`
			args = append(args, order, order, workspace, order, skip)
		}
	}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY collection_order,record_key LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return ReviewPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var nextOrder int64
		var raw []byte
		if err := rows.Scan(&nextOrder, &raw); err != nil {
			return ReviewPage{}, err
		}
		if len(page.Items) == limit {
			page.NextCursor = strconv.FormatInt(nextOrder, 10)
			if nextOrder == order {
				page.NextCursor += "." + strconv.Itoa(skip)
			}
			break
		}
		if nextOrder != order {
			order, skip = nextOrder, 0
		}
		skip++
		var review domain.CodeReview
		if err := unmarshalMetadataRecord(raw, &review); err != nil {
			return ReviewPage{}, err
		}
		page.Items = append(page.Items, review)
	}
	return page, rows.Err()
}

// ReviewEditMetadata applies the list's visibility and favorite rules to
// the installed review. Only reviewer requests need the member directory.
func (s *SQLiteStore) ReviewEditMetadata(ctx context.Context, workspace, ref, principal string, key *domain.APIKey, authDisabled, reviewers bool) (domain.Bootstrap, error) {
	if authDisabled {
		data, _, err := s.WorkspaceMetadataFieldsContext(ctx, workspace, "viewer", "users", "userSettings", "reviews")
		data.ViewerRole = "admin"
		exact := slices.ContainsFunc(data.Reviews, func(r domain.CodeReview) bool { return r.ID == ref })
		data.Reviews = slices.DeleteFunc(data.Reviews, func(r domain.CodeReview) bool { return r.ID != ref && (exact || r.SlugID != ref) })
		return data, err
	}
	access, err := s.ResolveAccess(ctx, workspace, principal, key)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	scope := MetadataRecordScope{Read: []RecordKey{{"reviews", ref}, {"userSettings", principal}}}
	data, ok, err := s.WorkspaceMetadataFieldsScoped(ctx, workspace, scope, "reviews", "userSettings")
	// Slugs and large or historical collections use the same installed
	// fields, without hydrating the issue and discussion collections.
	if errors.Is(err, ErrMetadataPageBudget) || errors.Is(err, ErrMetadataRecordQuery) || err == nil && ok && len(data.Reviews) == 0 {
		data, ok, err = s.WorkspaceMetadataFieldsContext(ctx, workspace, "reviews", "userSettings")
	}
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if !ok || access.WorkspaceID != data.Workspace.ID {
		return domain.Bootstrap{}, ErrAuthForbidden
	}
	data.Viewer, data.ViewerRole = access.policy.metadata.Viewer, access.ViewerRole()
	maps.DeleteFunc(data.UserSettings, func(id string, _ domain.UserSettings) bool { return id != principal })
	exact := slices.ContainsFunc(data.Reviews, func(review domain.CodeReview) bool { return review.ID == ref })
	page := ReviewPage{Items: slices.DeleteFunc(data.Reviews, func(review domain.CodeReview) bool {
		return review.ID != ref && (exact || review.SlugID != ref)
	})}
	if err := s.projectReviewListPage(ctx, access.policy, &page); err != nil {
		return domain.Bootstrap{}, err
	}
	data.Reviews = page.Items
	if reviewers && len(page.Items) > 0 && data.ViewerRole != "guest" {
		members, err := s.ListMembers(ctx, access.WorkspaceID)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		for _, member := range members {
			data.Users = append(data.Users, member.User)
		}
	}
	if err := s.ValidateAccess(ctx, access); err != nil {
		return domain.Bootstrap{}, err
	}
	return data, nil
}

// VisibleReviewIssueIDs filters owned review links in place using the review list policy.
func (s *SQLiteStore) VisibleReviewIssueIDs(ctx context.Context, workspace, principal string, key *domain.APIKey, ids []string) ([]string, error) {
	access, err := s.ResolveAccess(ctx, workspace, principal, key)
	if err != nil {
		return nil, err
	}
	visible, err := s.visibleIssueRecordIDs(ctx, access.policy.bootstrapIssueQuery(), ids, true)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ids, func(id string) bool { return !visible[id] }), s.ValidateAccess(ctx, access)
}

// Match bootstrap visibility, including unknown teams for admins and the
// distinction between an empty selection and an unrestricted credential.
func (policy *resourceAccessPolicy) bootstrapIssueQuery() IssueRecordQuery {
	data := policy.metadata
	admin := isWorkspaceAdminRole(data.ViewerRole)
	access := IssueRecordAccess{
		UserID:          policy.principal,
		WorkspaceID:     data.Workspace.ID,
		Admin:           admin && len(policy.teams.AdminClosed) == 0,
		WorkspaceAdmin:  admin,
		VisibleTeamIDs:  slices.Sorted(maps.Keys(policy.teams.Content)),
		ArchivedTeamIDs: ArchivedTeamIDs(data),
		closedTeamIDs:   slices.Sorted(maps.Keys(policy.teams.AdminClosed)),
	}
	query := IssueRecordQuery{Workspace: policy.workspace, Access: &access}
	if policy.selected() {
		query.AllowedTeamIDs = append([]string{}, policy.key.TeamIDs...)
	}
	return query
}

func (s *SQLiteStore) projectReviewListPage(ctx context.Context, policy *resourceAccessPolicy, page *ReviewPage) error {
	query := policy.bootstrapIssueQuery()
	linked := make(map[string]bool)
	for _, review := range page.Items {
		for _, id := range review.IssueIDs {
			linked[id] = true
		}
		for id := range review.IssueLinkTypes {
			linked[id] = true
		}
	}
	timing := telemetry.Begin(ctx, telemetry.ReviewListLinkedIssues)
	visible, err := s.visibleIssueRecordIDs(ctx, query, slices.Sorted(maps.Keys(linked)), true)
	timing.End()
	if err != nil {
		return err
	}
	page.Items = slices.DeleteFunc(page.Items, func(review domain.CodeReview) bool {
		return len(review.IssueIDs) > 0 && !slices.ContainsFunc(review.IssueIDs, func(id string) bool { return visible[id] })
	})
	for i := range page.Items {
		review := &page.Items[i]
		review.IssueIDs = slices.DeleteFunc(review.IssueIDs, func(id string) bool { return !visible[id] })
		maps.DeleteFunc(review.IssueLinkTypes, func(id, _ string) bool { return !visible[id] })
		review.TeamReviewers = slices.DeleteFunc(review.TeamReviewers, func(id string) bool {
			return !policy.teamAllowed(id)
		})
	}
	return s.decorateReviewListFavorites(ctx, policy, page.Items)
}

func (s *SQLiteStore) decorateReviewListFavorites(ctx context.Context, policy *resourceAccessPolicy, reviews []domain.CodeReview) error {
	if len(reviews) == 0 {
		return nil
	}
	defer telemetry.Begin(ctx, telemetry.ReviewListFavorites).End()
	refs := make(map[string]bool, len(reviews)*2)
	for _, review := range reviews {
		refs[review.ID], refs[review.SlugID] = true, true
	}
	ids := slices.Sorted(maps.Keys(refs))
	resourceID := s.jsonText("data", "resourceId")
	personal, personalArgs := bindList(resourceID, ids)
	defaults, defaultArgs := bindList("d.resource_id", ids)
	args := append([]any{policy.workspace, policy.principal}, personalArgs...)
	args = append(args, policy.metadata.Workspace.ID, policy.principal, policy.workspace)
	args = append(args, defaultArgs...)
	from := " FROM workspace_metadata_records WHERE workspace_key=? AND field='favorites' AND "
	if inline, err := metadataFieldStoredInline(ctx, s.db, s.dialect, policy.workspace, "favorites"); err != nil {
		return err
	} else if inline {
		from = s.inlineRecentParents("favorites") + " WHERE "
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+resourceID+from+s.jsonText("data", "userId")+`=? AND `+s.jsonText("data", "resourceType")+`='review' AND `+personal+`
		UNION
		SELECT d.resource_id FROM team_default_favorites d JOIN team_memberships tm ON tm.team_id=d.team_id AND tm.workspace_id=? AND tm.user_id=?
		WHERE d.workspace_key=? AND d.resource_type='review' AND `+defaults+` AND NOT EXISTS (
			SELECT 1 FROM team_default_favorite_overrides o
			WHERE o.workspace_key=d.workspace_key AND o.user_id=tm.user_id AND o.resource_type=d.resource_type AND o.resource_id=d.resource_id AND o.hidden=1)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	clear(refs)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		refs[id] = true
	}
	for i := range reviews {
		reviews[i].Favorite = refs[reviews[i].ID] || refs[reviews[i].SlugID]
	}
	return rows.Err()
}
