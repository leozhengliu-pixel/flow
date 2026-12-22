package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	"flow/api/internal/domain"
)

var labelDirectoryNativeFields = append([]string{"workspace", "viewer"}, documentReadPolicyFields...)
var labelDirectoryCoreFields = slices.Concat(labelDirectoryNativeFields, []string{"labels", "labelGroups"})
var labelDirectorySnapshotFields = slices.Concat(labelDirectoryCoreFields, []string{"projects", "initiatives"})

func (r *ResourceDirectoryRead) beginLabelDirectorySnapshot(ctx context.Context) (*sqlTx, func(), error) {
	s := r.owner.store
	for attempt := 1; ; attempt++ {
		tx, finish, err := s.beginDirectorySnapshot(ctx)
		if err != nil {
			return nil, nil, err
		}
		r.stamp, r.epoch, err = s.accessStampAndEpochFrom(ctx, tx, r.workspace)
		if err != nil {
			finish()
			return nil, nil, err
		}
		if r.epoch == "" || r.owner.source.Stamp().workspaceID != r.stamp.workspaceID ||
			r.owner.source.Stamp() == r.stamp && !r.owner.source.behind.Load() ||
			r.owner.adoptDirectorySnapshotSource(ctx, r.workspace, r.stamp) || attempt == 4 {
			return tx, finish, nil
		}
		finish()
		if err := concurrentWriteBackoff(ctx, attempt); err != nil {
			return nil, nil, err
		}
	}
}

// The revision selects the source and the epoch protects delivery. Recover
// the label fields from the grants' SQL snapshot if the installed generation
// cannot be certified at its revision.
func (r *ResourceDirectoryRead) bindLabelDirectorySource(ctx context.Context, tx *sqlTx) error {
	source := r.owner.source
	if source != nil && source.Stamp().workspaceID != r.stamp.workspaceID {
		return ErrAuthForbidden
	}
	current := source != nil && source.Stamp() == r.stamp && !source.behind.Load() || r.owner.adoptDirectorySnapshotSource(ctx, r.workspace, r.stamp)
	if current && r.labelPage {
		return nil
	}
	// Projects and initiatives are used only for their team visibility and
	// label counts. A complete catalog in this snapshot has these headers.
	// The canonical recovery path still enforces workspace coverage.
	shared := map[string]metadataLogicalNode{}
	if r.owner.store.metadataResidency.requireCoverage {
		err := checkRecordJournalCoverage(ctx, tx, r.workspace)
		if err != nil && !errors.Is(err, ErrRecordJournalCoverage) {
			return err
		}
		if err == nil {
			collections := []string{"projects", "initiatives"}
			var complete []string
			for _, kind := range collections {
				covered, err := labelCatalogCollectionComplete(ctx, r.owner.store, tx, r.workspace, kind)
				if err != nil {
					return err
				}
				if covered {
					complete = append(complete, kind)
				}
			}
			if len(complete) == len(collections) {
				// Projects are also needed for the visibility of labeled
				// initiatives. Omit both collections only if neither links labels.
				var linked bool
				err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata_catalog_relations
					WHERE workspace_key=? AND field IN ('projects','initiatives') AND relation='labelIds')`, r.workspace).Scan(&linked)
				if err != nil {
					return err
				}
				if !linked {
					r.noPortfolioLabelLinks = true
					if current {
						return nil
					}
					return r.owner.readDirectorySource(ctx, tx, r.workspace, labelDirectoryCoreFields, true, nil)
				}
			}
			if current {
				return nil
			}
			builder, err := newMetadataLogicalBuilder(r.owner.store.metadataLogicalScratchContext(ctx, r.workspace))
			if err != nil {
				return err
			}
			defer builder.Close()
			for _, kind := range complete {
				if err := r.writeLabelCountHeaders(ctx, tx, kind, builder); err != nil {
					return err
				}
				index, _, _ := metadataLogicalField(kind)
				shared[kind] = builder.source.fields[index]
			}
			if err := builder.storage.settle(); err != nil {
				return err
			}
		}
	}
	if current {
		return nil
	}
	return r.owner.readDirectorySource(ctx, tx, r.workspace, labelDirectorySnapshotFields, true, shared)
}

// Stream one catalog header through the admitted parser into the logical
// source. Concurrent readers hold no decoded copy of the whole catalog.
func (r *ResourceDirectoryRead) writeLabelCountHeaders(ctx context.Context, tx *sqlTx, kind string, builder *metadataLogicalBuilder) error {
	if err := builder.BeginCollection(kind, true); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT summary FROM metadata_catalog WHERE workspace_key=? AND field=? ORDER BY collection_order,record_key`, r.workspace, kind)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw sql.RawBytes
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		if len(raw) > metadataSummaryMaxBytes {
			return ErrBoundedMetadataCoverage
		}
		// Decode only the fields used by resourceDirectoryLabelPolicy.
		if kind == "projects" {
			var item struct {
				ID         string
				TeamIDs    []string
				LabelIDs   []string
				ArchivedAt *time.Time
			}
			if err := json.Unmarshal(raw, &item); err != nil {
				return err
			}
			value := domain.Project{ID: item.ID, TeamIDs: item.TeamIDs, LabelIDs: item.LabelIDs, ArchivedAt: item.ArchivedAt}
			if err := builder.Append(reflect.Value{}, reflect.ValueOf(value)); err != nil {
				return err
			}
		} else {
			var item struct {
				ID                  string
				LeadTeamID          string
				ContributingTeamIDs []string
				ProjectIDs          []string
				LabelIDs            []string
			}
			if err := json.Unmarshal(raw, &item); err != nil {
				return err
			}
			value := domain.Initiative{ID: item.ID, LeadTeamID: item.LeadTeamID, ContributingTeamIDs: item.ContributingTeamIDs, ProjectIDs: item.ProjectIDs, LabelIDs: item.LabelIDs}
			if err := builder.Append(reflect.Value{}, reflect.ValueOf(value)); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return builder.EndCollection()
}

func labelCatalogCollectionComplete(ctx context.Context, s *SQLiteStore, tx *sqlTx, workspace, kind string) (bool, error) {
	var shape string
	var phase, omissions int
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(`+s.jsonText("w.data", metadataCollectionsKey+"."+kind)+`,''),c.phase,c.omissions
		FROM workspace_states w JOIN metadata_catalog_collections c ON c.workspace_key=w.workspace_key
		WHERE w.workspace_key=? AND c.field=?`, workspace, kind).Scan(&shape, &phase, &omissions)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return shape == "array" && phase == 2 && omissions == 0, err
}

// LabelIssueAccess provides count policy from an owned label list snapshot.
// Other sources retain the caller's count policy.
func (r *ResourceDirectoryRead) LabelIssueAccess() *IssueRecordAccess {
	return r.labelIssueAccess
}

// The label directory projects team rows, groups and the records that
// contribute to counts. Only the viewer's team memberships affect it.
func (r *ResourceDirectoryRead) projectLabelDirectory(ctx context.Context, userID string, countIssues bool) error {
	data := &r.Data
	user, role, memberships, err := r.owner.authorizationPrincipal(ctx, r.stamp.workspaceID, userID)
	if err != nil {
		return err
	}
	data.Viewer, data.ViewerRole, data.TeamMembers = user, role, memberships
	if countIssues {
		access := issueAccessFromPolicy(*data, userID, role)
		r.labelIssueAccess = &access
	}
	allowed := visibleTeamSet(data, userID, role)
	filterBootstrapTeams(data, viewerTeamScope(*data, allowed, userID, role), role == "guest")
	refreshResourceCounts(data)
	return metadataOutputError(ctx)
}

func labelCountContributor(ctx context.Context, node metadataLogicalNode, linkedProjects map[string]bool) (bool, error) {
	var needed bool
	err := node.Children(ctx, func(key reflect.Value, field metadataLogicalNode) error {
		switch key.String() {
		case "LabelIDs":
			return field.Children(ctx, func(_ reflect.Value, _ metadataLogicalNode) error {
				needed = true
				return ErrMetadataIterationDone
			})
		case "ID":
			for id := range linkedProjects {
				match, err := field.StringEqual(ctx, id)
				if err != nil {
					return err
				}
				if match {
					needed = true
					return ErrMetadataIterationDone
				}
			}
		}
		return nil
	})
	if err == ErrMetadataIterationDone {
		err = nil
	}
	return needed, err
}
