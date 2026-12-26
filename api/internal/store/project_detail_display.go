package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

// installedProjectDisplayReady checks only immutable frame memos. Never
// let a cold point lookup build an ID index or scan the whole directory.
// An installed project may already have the exact same display references
// as these users. SQL candidates cannot rely on that project proof.
func (r *ResourceRead) installedProjectDisplayReady() (current, indexed bool) {
	field, _, _ := metadataLogicalField("users")
	users := r.source.fields[field]
	if users.source == nil {
		return false, false
	}
	index, ok := users.source.userIndex(users)
	indexed = ok && index.complete
	projectField, _, _ := metadataLogicalField("projects")
	if projects := r.source.fields[projectField].documentProjectIndex(); projects != nil {
		if display := projects.display.Load(); display != nil && display.current {
			if key, ok := coldFrameKeyOf(users); ok && key == display.users {
				return true, indexed
			}
		}
	}
	return false, indexed
}

// Only the selected detail carries people. Other candidates, including a
// rejected slug match, are ID/team headers. Use the same retained generation
// as the detail, before projectDetailProjection clones and redacts it.
func (r *ResourceRead) overlayInstalledProjectDetail(ctx context.Context, projects []domain.Project) error {
	for i := range projects {
		p := &projects[i]
		var users []domain.User
		for _, id := range projectDetailUserIDs(p) {
			user, found, err := largeRowDirectoryUser(ctx, r.source, r, id)
			if err != nil {
				return err
			}
			if found {
				users = append(users, user)
			}
		}
		overlayProjectDetailUsers(p, users)
	}
	return nil
}

func projectDetailUserIDs(p *domain.Project) []string {
	var ids []string
	for _, ref := range []*domain.User{p.Lead, p.Creator} {
		if ref != nil && ref.ID != "" && !slices.Contains(ids, ref.ID) {
			ids = append(ids, ref.ID)
		}
	}
	return ids
}

func overlayProjectDetailUsers(p *domain.Project, users []domain.User) {
	for _, user := range users {
		if p.Lead != nil && p.Lead.ID == user.ID {
			lead := user
			p.Lead = &lead
		}
		if p.Creator != nil && p.Creator.ID == user.ID {
			creator := user
			p.Creator = &creator
		}
	}
}

// A cold user index must not force a scan of the project directory. Only
// the selected detail can carry people. Decline any ambiguous selection.
func (p *PointAuthorization) overlayPointProjectUsers(ctx context.Context, projects []domain.Project) (bool, error) {
	var target *domain.Project
	var ids []string
	for i := range projects {
		refs := projectDetailUserIDs(&projects[i])
		if len(refs) == 0 {
			continue
		}
		if target != nil {
			return false, ctx.Err()
		}
		target, ids = &projects[i], refs
	}
	if target == nil || p.owner.source.behind.Load() {
		return false, ctx.Err()
	}
	users, matched, err := p.readPointProjectUsers(ctx, target, ids)
	if err != nil || !matched {
		return false, err
	}
	if ctx.Err() != nil || p.owner.source.behind.Load() {
		return false, ctx.Err()
	}
	overlayProjectDetailUsers(target, users)
	return true, nil
}

// beginPointAuthorization already excluded a borrowed reader. Bind all
// queries, including preflight, to this one snapshot. The caller keeps
// the installed selection only if the complete proof matches.
func (p *PointAuthorization) readPointProjectUsers(ctx context.Context, target *domain.Project, ids []string) (users []domain.User, matched bool, err error) {
	r, policy := p.owner, &p.policy
	s, ws := r.store, policy.workspace
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, false, err
	}
	defer func() {
		endErr := tx.Rollback()
		if ctx.Err() != nil {
			users, matched, err = nil, false, ctx.Err()
		} else if err == nil && endErr != nil {
			users, matched, err = nil, false, endErr
		}
	}()
	stamp, epoch, err := s.accessStampAndEpochFrom(ctx, tx, ws)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrRecordJournalUnavailable) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if epoch == "" || epoch != policy.epoch || stamp != policy.stamp || stamp != r.source.Stamp() || stamp.revision < 0 || stamp.workspaceID == "" {
		return nil, false, nil
	}
	if s.metadataResidency != nil && s.metadataResidency.requireCoverage {
		if err := s.checkAuthorizationJournal(ctx, tx, ws); err != nil {
			return nil, false, err
		}
	}
	inline, err := metadataFieldStoredInline(ctx, tx, s.dialect, ws, "users")
	if err != nil || inline {
		return nil, false, err
	}
	err = r.projectPageUsers(ctx, tx, ws, ids, func(user domain.User) error {
		var copies uint64
		for _, ref := range []*domain.User{target.Lead, target.Creator} {
			if ref != nil && ref.ID == user.ID && user.ID != "" {
				copies++
			}
		}
		if copies == 0 {
			return ErrMetadataRecordQuery
		}
		value := reflect.ValueOf(user)
		cost, err := metadataAggregatePayloadEncodingWork(ctx, value, 0)
		if err != nil {
			return err
		}
		per := uint64(cost) + uint64(decodedValueBytes(value)) + 1024
		if per > uint64(metadataWorkBytes())/copies {
			return ErrMetadataWorkBudget
		}
		if err := r.reserve(ctx, per*copies); err != nil {
			return err
		}
		users = append(users, user)
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return users, true, nil
}

// readProjectSnapshot routes inline collections through its normalized
// directory source. Row-backed details use its transaction for the batch,
// including preflight via the inherited workspace reader.
func (r *ResourceRead) overlaySQLProjectDetail(ctx context.Context, tx *sqlTx, workspace string, p *domain.Project) error {
	ids := projectDetailUserIDs(p)
	if len(ids) == 0 {
		return nil
	}
	clause, args := bindBootstrapRecordKeys("record_key", ids, r.store.dialect == "sqlite")
	where := "workspace_key=? AND field='users' AND " + clause
	args = append([]any{workspace}, args...)
	if err := r.preflight(ctx, []string{"data"}, where, args...); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT record_key,data FROM workspace_metadata_records WHERE "+where+" ORDER BY collection_order,record_key", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var users []domain.User
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		work, err := metadataAggregatePayloadJSONWork(ctx, raw)
		if err != nil {
			return err
		}
		if err := r.reserve(ctx, work); err != nil {
			return err
		}
		var user domain.User
		if err := json.Unmarshal(raw, &user); err != nil {
			return err
		}
		if user.ID != id || !slices.Contains(ids, id) {
			return ErrMetadataRecordQuery
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	overlayProjectDetailUsers(p, users)
	return ctx.Err()
}
