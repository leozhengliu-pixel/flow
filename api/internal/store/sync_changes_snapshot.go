package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// SyncChangesNeedRescue checks for a stranded commit only after workspace
// authorization. The caller must end the snapshot before assigning cursors.
func (s *SQLiteStore) SyncChangesNeedRescue(ctx context.Context, workspace string) (bool, error) {
	binding, _ := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if !binding.matches(s, held) || held.workspace != workspace {
		return false, ErrPeerSnapshotRequired
	}
	if s.dialect == "sqlite" {
		return false, nil
	}
	var oldest sql.NullInt64
	err := held.reader.QueryRowContext(ctx, "SELECT MIN(created_ms) FROM domain_event_sequencing WHERE workspace_id=?", binding.stamp.workspaceID).Scan(&oldest)
	return oldest.Valid && time.Since(time.UnixMilli(oldest.Int64)) >= staleSequencingAge, err
}

// PrepareSyncChangesRead must precede the read transaction. A writer that
// died after commit can leave a journal entry waiting for its cursor.
func (s *SQLiteStore) PrepareSyncChangesRead(ctx context.Context, workspace string) error {
	if err := requireUnpinnedWorkspace(ctx); err != nil {
		return err
	}
	if held, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && held.database == s.db {
		return ErrPeerSnapshotRequired
	}
	if s.dialect == "sqlite" {
		return nil
	}
	var id string
	if err := s.db.QueryRowContext(ctx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=?", workspace).Scan(&id); err != nil {
		return err
	}
	return s.rescueStaleSequencing(ctx, id)
}

type syncChangesPolicyKey struct{}

// ResolveSyncChangesAccess uses the teams and settings already selected by
// request authorization. No live event cache may replace this generation.
func (s *SQLiteStore) ResolveSyncChangesAccess(ctx context.Context, workspace, principal string, key *domain.APIKey) (context.Context, EventAccess, error) {
	binding, _ := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if !binding.matches(s, held) || held.workspace != workspace {
		return ctx, EventAccess{}, ErrPeerSnapshotRequired
	}
	if principal == "" {
		return ctx, EventAccess{}, ErrAuthForbidden
	}
	if strings.HasPrefix(principal, "app_") || key != nil && key.Actor == "app" {
		// Application decoration still depends on the installed directory.
		return ctx, EventAccess{}, ErrPeerSnapshotRequired
	}
	version, err := s.eventSourceVersionAt(ctx, workspace)
	if err != nil {
		return ctx, EventAccess{}, err
	}
	if version.WorkspaceID != binding.stamp.workspaceID || version.Metadata != binding.stamp.revision {
		return ctx, EventAccess{}, ErrPeerSnapshotRequired
	}
	source, err := newEventPolicySource(s, workspace, version, resourcePolicyMetadata(held.metadata))
	if err != nil {
		return ctx, EventAccess{}, err
	}
	access, err := s.resolveEventAccessAt(ctx, source, principal, key, "")
	if err != nil {
		return ctx, EventAccess{}, err
	}
	return context.WithValue(ctx, syncChangesPolicyKey{}, source), access, nil
}

// SyncChangesPolicy binds a page's principal and its projection sources to
// the same request. A cached EventAccess alone is insufficient.
func (s *SQLiteStore) SyncChangesPolicy(ctx context.Context, access EventAccess) (*EventPolicySource, error) {
	source, _ := ctx.Value(syncChangesPolicyKey{}).(*EventPolicySource)
	binding, _ := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if source == nil || access.source != source || source.store != s || source.workspace != held.workspace ||
		!binding.matches(s, held) || source.version.WorkspaceID != binding.stamp.workspaceID || source.version.Metadata != binding.stamp.revision {
		return nil, ErrPeerSnapshotRequired
	}
	return source, access.CheckCredential()
}

// SyncMetadataSource owns the canonical record and its visibility inputs
// through projection of one change. Missing and oversized records invalidate
// the transaction, as for the event source path.
type SyncMetadataSource struct {
	Pulse    *PulseFeedSnapshot
	Document *domain.Document
	owner    *ResourceRead
}

func (r *SyncMetadataSource) Close() { r.owner.Close() }

func (s *SQLiteStore) ReadSyncMetadataSource(ctx context.Context, access EventAccess, key RecordKey) (_ *SyncMetadataSource, err error) {
	policy, err := s.SyncChangesPolicy(ctx, access)
	if err != nil {
		return nil, err
	}
	if !validMetadataKey(key) || key.Kind != "documents" && key.Kind != "projects" && key.Kind != "initiatives" {
		return nil, ErrMetadataRecordQuery
	}
	owner := &ResourceRead{store: s}
	defer func() {
		if err != nil {
			owner.Close()
		}
	}()
	read := &SyncMetadataSource{owner: owner}
	workspace := policy.workspace
	if key.Kind == "documents" {
		// Use the same document transfer budget and packed-record handling
		// as ReadCanonicalRecords without opening a nested transaction.
		if err := owner.reserve(ctx, 2<<20); err != nil {
			return nil, err
		}
		tx, ok := heldWorkspaceReader(ctx, s, workspace)
		if !ok {
			return nil, ErrPeerSnapshotRequired
		}
		batch, err := s.readCanonicalRecords(ctx, tx, workspace, []RecordKey{key}, "detail")
		if err != nil {
			return nil, err
		}
		if len(batch.Items) != 1 || batch.Items[0].Missing || batch.Items[0].Omitted {
			return nil, ErrEventSourceBudget
		}
		doc, err := DecodeRealtimeDocument(batch.Items[0].Data)
		if err != nil {
			return nil, err
		}
		if doc.ID != key.ID {
			return nil, ErrEventSourceBudget
		}
		if len(doc.Permissions) == 0 {
			normalizeDocumentPermissions(&doc)
		}
		doc.InheritedTeamIDs, doc.IssueTeamID, err = s.RealtimeDocumentInheritedScope(ctx, workspace, doc, policy)
		if err != nil {
			return nil, err
		}
		read.Document = &doc
		return read, nil
	}
	raw, err := owner.jsonRecord(ctx, workspace, key.Kind, key.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrEventSourceBudget
	}
	if err != nil {
		return nil, err
	}
	var data domain.Bootstrap
	if key.Kind == "projects" {
		var item struct {
			domain.Project
			Marker string `json:"_flowProjectSplit"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		if item.ID != key.ID || len(item.DependencyIDs) > eventSourceMaxReferences {
			return nil, ErrEventSourceBudget
		}
		// Only visible compact parents need directory identities. Read the
		// original header since the history projection normalizes JSON.
		if strings.HasPrefix(item.Marker, "v2:") && access.policy.projectAllowed(item.Project) && (len(item.TeamIDs) != 0 || access.ViewerRole() != "guest") {
			tx, ok := heldWorkspaceReader(ctx, s, workspace)
			if !ok {
				return nil, ErrPeerSnapshotRequired
			}
			phase, err := projectCatalogPhase(ctx, tx, workspace)
			if err != nil {
				return nil, err
			}
			err = owner.withProjectSplitHeader(ctx, tx, workspace, key.ID, phase, func(_ legacySessionJSONPart, index *projectSplitCompactIndex) error {
				return index.display.restore(ctx, owner, tx, workspace, &item.Project)
			})
			if errors.Is(err, ErrMetadataWorkBudget) {
				return nil, ErrEventSourceBudget
			}
			if err != nil {
				return nil, err
			}
		}
		data.Projects = []domain.Project{item.Project}
	} else {
		var item domain.Initiative
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		if item.ID != key.ID || len(item.ProjectIDs)+len(item.ParentInitiativeIDs) > eventSourceMaxReferences {
			return nil, ErrEventSourceBudget
		}
		data.Initiatives = []domain.Initiative{item}
	}
	// The pulse projection applies the viewer and credential after loading
	// the complete dependency graph, including links from hidden projects.
	if err := owner.references(ctx, &resourceAccessPolicy{workspace: workspace}, &data); err != nil {
		return nil, err
	}
	if len(data.Initiatives) > 0 {
		if err := owner.syncReverseProjectLinks(ctx, workspace, &data); err != nil {
			return nil, err
		}
	}
	read.Pulse = &PulseFeedSnapshot{Projects: data.Projects, Initiatives: data.Initiatives, InitiativeRelations: data.InitiativeRelations}
	return read, nil
}

// A project can be the sole link to an initiative. Omitting that side of
// the graph would expose an otherwise private initiative as unscoped.
func (r *ResourceRead) syncReverseProjectLinks(ctx context.Context, workspace string, data *domain.Bootstrap) error {
	s := r.store
	seen := map[string]int{}
	for i, p := range data.Projects {
		seen[p.ID] = i
	}
	if len(data.Initiatives) > eventSourceMaxReferences {
		return ErrEventSourceBudget
	}
	query := "SELECT p.record_key FROM workspace_metadata_records p WHERE p.workspace_key=? AND p.field='projects' AND " + s.searchJSONArrayMember("p.data", "initiatives") + " LIMIT 4097"
	for _, item := range data.Initiatives {
		rows, err := s.db.QueryContext(ctx, query, workspace, item.ID)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			if len(ids) >= eventSourceMaxReferences {
				rows.Close()
				return ErrEventSourceBudget
			}
			if err := r.reserve(ctx, uint64(len(id)+len(item.ID))*2+512); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			continue
		}
		teams, cost, err := s.ReadRealtimeProjectTeams(ctx, workspace, ids)
		if err != nil {
			return err
		}
		if err := r.reserve(ctx, uint64(cost)); err != nil {
			return err
		}
		for _, id := range ids {
			i, found := seen[id]
			if !found {
				scope, ok := teams[id]
				if !ok {
					return ErrEventSourceBudget
				}
				i = len(data.Projects)
				seen[id] = i
				data.Projects = append(data.Projects, domain.Project{ID: id, TeamIDs: scope})
			}
			project := &data.Projects[i]
			project.Initiatives = append(project.Initiatives, item.ID)
		}
	}
	return nil
}
