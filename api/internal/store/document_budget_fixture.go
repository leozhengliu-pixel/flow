package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// SeedDocumentBudgetProjectsForTesting fills a test workspace's empty project
// collection and installs it at the committed revision. The fixtures share
// one immutable history so the logical builder can encode it once and copy a
// full typed frame into both history fields of every project.
func (s *SQLiteStore) SeedDocumentBudgetProjectsForTesting(ctx context.Context, workspace string, projects []domain.Project) error {
	if !testing.Testing() || !s.BoundedMetadataEnabled() {
		return ErrBoundedMetadataCoverage
	}
	if len(projects) == 0 || len(projects[0].ProgressHistory) == 0 {
		return fmt.Errorf("document budget fixture requires projects with history")
	}
	history := projects[0].ProgressHistory
	for _, project := range projects {
		if len(project.Comments) != 0 || !slices.Equal(project.ProgressHistory, history) || !slices.Equal(project.ScopeHistory, history) {
			return fmt.Errorf("document budget project %q must have the shared history and no comments", project.ID)
		}
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='projects'`, workspace).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("document budget fixture requires an empty project collection")
	}
	// Each batch fits the normal transaction budget, including the sidecars.
	for start := 0; start < len(projects); start += 100 {
		if err := s.seedDocumentBudgetProjectBatch(ctx, workspace, start, projects[start:min(start+100, len(projects))]); err != nil {
			return err
		}
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.metadataResidency.requireCoverage {
		if err := s.validateResidentBackfill(ctx, tx, workspace); err != nil {
			return err
		}
	}
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return err
	}
	head, err := residentJournalHead(ctx, tx, stamp.workspaceID)
	if err != nil {
		return err
	}
	source, err := s.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		return err
	}
	defer source.Release()
	candidate, err := documentBudgetProjectSource(ctx, source, stamp, projects, history)
	if err != nil {
		return err
	}
	defer func() {
		if candidate != nil {
			candidate.Release()
		}
	}()
	policy, cost, err := s.metadataLogicalPolicy(ctx, candidate)
	if err != nil {
		return err
	}
	state := s.coldPublishReloadState(ctx, tx, workspace, candidate)
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := s.swapResidentPolicy(workspace, policy, stamp, head, cost, false, true, nil, candidate); err != nil {
		return err
	}
	rememberInstalledPublication(coldLabelCacheKey{s.metadataResidency, workspace}, candidate, state)
	candidate = nil // The resident policy owns the generation now.
	return nil
}

func documentBudgetProjectSource(ctx context.Context, source *metadataLogicalSource, stamp copyStamp, projects []domain.Project, history []domain.ProjectProgressHistoryPoint) (*metadataLogicalSource, error) {
	b, err := newMetadataLogicalBuilderIn(ctx, source.spoolGroup())
	if err != nil {
		return nil, err
	}
	defer b.Close()
	index, _, _ := metadataLogicalField("projects")
	for i, field := range source.fields {
		if i != index {
			if err := b.shareField(i, field); err != nil {
				return nil, err
			}
		}
	}
	frame, err := b.writeValue(reflect.ValueOf(history), 0, false)
	if err != nil {
		return nil, err
	}
	field, err := b.writeAggregateNode(documentBudgetProjectCollection{
		metadataAggregateNativeNode{reflect.ValueOf(projects)}, source.fields[index], metadataAggregateStoredNode{frame},
	}, 0)
	if err != nil {
		return nil, err
	}
	b.source.fields[index] = field
	return b.Finish(stamp)
}

type documentBudgetProjectCollection struct {
	metadataAggregateNativeNode
	base    metadataLogicalNode
	history metadataAggregateStoredNode
}

func (n documentBudgetProjectCollection) logicalBase() metadataLogicalNode { return n.base }

func (n documentBudgetProjectCollection) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	return n.metadataAggregateNativeNode.nodeChildren(ctx, func(key reflect.Value, child metadataAggregateNode) error {
		return visit(key, documentBudgetProjectNode{child, n.history})
	})
}

type documentBudgetProjectNode struct {
	metadataAggregateNode
	history metadataAggregateStoredNode
}

func (n documentBudgetProjectNode) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	return n.metadataAggregateNode.nodeChildren(ctx, func(field reflect.Value, child metadataAggregateNode) error {
		if field.String() == "ProgressHistory" || field.String() == "ScopeHistory" {
			child = n.history
		}
		return visit(field, child)
	})
}

func (s *SQLiteStore) seedDocumentBudgetProjectBatch(ctx context.Context, workspace string, start int, projects []domain.Project) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.dialect == "sqlite" {
		if err := seedDocumentBudgetSQLiteProjects(ctx, tx, workspace, start, projects); err != nil {
			return err
		}
	} else {
		for index, project := range projects {
			raw, err := json.Marshal(project)
			if err != nil {
				return err
			}
			if err := writeMetadataRecordRow(ctx, tx, workspace, metadataRecordKey{"projects", project.ID}, metadataRecord{raw, start + index}, nil); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func seedDocumentBudgetSQLiteProjects(ctx context.Context, tx *sqlTx, workspace string, start int, projects []domain.Project) error {
	// Populate the same search index from the fields it uses. Restore the
	// trigger within the import transaction so every request sees it. Record
	// version, journal and catalog maintenance still see the full rows.
	var searchTrigger string
	if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE name='metadata_records_search_insert' AND type='trigger'`).Scan(&searchTrigger); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TRIGGER metadata_records_search_insert`); err != nil {
		return err
	}
	rows, search := make([]any, 0, 4*len(projects)), make([]any, 0, 3*len(projects))
	for index, project := range projects {
		raw, err := json.Marshal(project)
		if err != nil {
			return err
		}
		rows = append(rows, workspace, project.ID, start+index, StripJSONNUL(raw))
		project.ProgressHistory, project.ScopeHistory = nil, nil
		searchRaw, err := json.Marshal(project)
		if err != nil {
			return err
		}
		search = append(search, workspace, project.ID, capSearchText(metadataSearchText(StripJSONNUL(searchRaw)), tx.database.searchMaxChars))
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES (?,'projects',?,?,?)`+
		strings.Repeat(",(?,'projects',?,?,?)", len(projects)-1), rows...); err != nil {
		return err
	}
	tx.metadataWritten = true
	if _, err := tx.ExecContext(ctx, `INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES (?,'projects',?,?)`+
		strings.Repeat(",(?,'projects',?,?)", len(projects)-1), search...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, searchTrigger)
	return err
}
