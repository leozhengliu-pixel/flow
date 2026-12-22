package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"

	"flow/api/internal/domain"
)

// initiativeLinkRepairBatch bounds the links one repair transaction adds.
const initiativeLinkRepairBatch = 500

type initiativeLink struct{ project, initiative string }

// UniteInitiativeLinks makes both records of every selected link between a
// project and an initiative name each other when only one of them does, and
// returns how many links it completed (limit 0: all of them). A link to a
// record that does not exist is left as it is.
func UniteInitiativeLinks(data *domain.Bootstrap, limit int, selected func(projectID, initiativeID string) bool) int {
	projects, initiatives := make(map[string]int, len(data.Projects)), make(map[string]int, len(data.Initiatives))
	onProject, onInitiative := map[initiativeLink]bool{}, map[initiativeLink]bool{}
	for i, project := range data.Projects {
		projects[project.ID] = i
		for _, id := range project.Initiatives {
			onProject[initiativeLink{project.ID, id}] = true
		}
	}
	for i, initiative := range data.Initiatives {
		initiatives[initiative.ID] = i
		for _, id := range initiative.ProjectIDs {
			onInitiative[initiativeLink{id, initiative.ID}] = true
		}
	}
	united := 0
	take := func(link initiativeLink) bool {
		if limit > 0 && united == limit || selected != nil && !selected(link.project, link.initiative) {
			return false
		}
		united++
		return true
	}
	// Walk the records, not the maps: the result keeps a stable order. The
	// lists can be shared with the installed workspace, so they are copied.
	for i := range data.Projects {
		for _, id := range data.Projects[i].Initiatives {
			link := initiativeLink{data.Projects[i].ID, id}
			index, exists := initiatives[id]
			if !exists || onInitiative[link] || !take(link) {
				continue
			}
			onInitiative[link] = true
			initiative := &data.Initiatives[index]
			initiative.ProjectIDs = append(slices.Clone(initiative.ProjectIDs), link.project)
		}
	}
	for i := range data.Initiatives {
		for _, id := range data.Initiatives[i].ProjectIDs {
			link := initiativeLink{id, data.Initiatives[i].ID}
			index, exists := projects[id]
			if !exists || onProject[link] || !take(link) {
				continue
			}
			onProject[link] = true
			project := &data.Projects[index]
			project.Initiatives = append(slices.Clone(project.Initiatives), link.initiative)
		}
	}
	return united
}

// RepairInitiativeLinks completes the initiative links that only one of the
// two records holds. Project edits stored the link on the project alone, and a
// server of an earlier version still does during a rolling upgrade, while the
// access to an initiative follows from its own list. The links are compared in
// SQL rows first: a workspace without such a link is not written and not
// loaded, so the pass is safe to repeat.
func (s *SQLiteStore) RepairInitiativeLinks(ctx context.Context) error {
	total := 0
	for _, key := range s.WorkspaceKeys() {
		pending, err := s.oneSidedInitiativeLinks(ctx, key)
		if err != nil {
			return fmt.Errorf("workspace %q: %w", key, err)
		}
		// The pending count bounds the passes, whatever a write leaves.
		for ; pending > 0; pending -= initiativeLinkRepairBatch {
			united, err := s.repairWorkspaceInitiativeLinks(ctx, key)
			if err != nil {
				return fmt.Errorf("workspace %q: %w", key, err)
			}
			total += united
			if united < initiativeLinkRepairBatch {
				break
			}
		}
	}
	if total > 0 {
		slog.Info("completed initiative links stored on one record only", "links", total)
	}
	return nil
}

func (s *SQLiteStore) repairWorkspaceInitiativeLinks(ctx context.Context, key string) (united int, err error) {
	write := WithColdWork(WithMetadataFields(WithoutIssueRecordMutations(ctx), "projects", "initiatives"), "initiative link repair")
	err = s.rerunBackgroundWrite(write, "initiative link repair", key, func() error {
		united = 0
		return s.MutateWorkspace(write, key, "workspace.initiative_links_repaired", "", nil, func(data *domain.Bootstrap) error {
			united = UniteInitiativeLinks(data, initiativeLinkRepairBatch, nil)
			if united == 0 {
				return ErrNoMutation
			}
			return nil
		})
	})
	return united, err
}

// oneSidedInitiativeLinks counts the workspace's links that only one record
// holds. A workspace that still keeps one of the collections in its root
// document counts as one pending link, which the write then decides.
func (s *SQLiteStore) oneSidedInitiativeLinks(ctx context.Context, key string) (int, error) {
	for _, field := range []string{"projects", "initiatives"} {
		inline, err := metadataFieldStoredInline(ctx, s.db, s.dialect, key, field)
		if err != nil {
			return 0, err
		}
		if inline {
			return 1, nil
		}
	}
	initiatives, err := s.storedInitiativeLinkLists(ctx, key, "initiatives", "projectIds")
	if err != nil || len(initiatives) == 0 {
		return 0, err
	}
	projects, err := s.storedInitiativeLinkLists(ctx, key, "projects", "initiatives")
	if err != nil {
		return 0, err
	}
	onProject, onInitiative := map[initiativeLink]bool{}, map[initiativeLink]bool{}
	for project, ids := range projects {
		for _, initiative := range ids {
			if _, exists := initiatives[initiative]; exists {
				onProject[initiativeLink{project, initiative}] = true
			}
		}
	}
	pending := 0
	for initiative, ids := range initiatives {
		for _, project := range ids {
			link := initiativeLink{project, initiative}
			if _, exists := projects[project]; !exists || onInitiative[link] {
				continue
			}
			onInitiative[link] = true
			if !onProject[link] {
				pending++
			}
		}
	}
	for link := range onProject {
		if !onInitiative[link] {
			pending++
		}
	}
	return pending, nil
}

// storedInitiativeLinkLists reads one list of every record of a collection.
func (s *SQLiteStore) storedInitiativeLinkLists(ctx context.Context, key, field, list string) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+s.metadataRecordKeySQL("record_key")+`,`+s.jsonText("data", list)+` FROM workspace_metadata_records WHERE workspace_key=? AND field=?`, key, field)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	lists := map[string][]string{}
	for rows.Next() {
		var id string
		var stored sql.NullString
		if err := rows.Scan(&id, &stored); err != nil {
			return nil, err
		}
		var ids []string
		if stored.String != "" {
			if err := json.Unmarshal([]byte(stored.String), &ids); err != nil {
				return nil, fmt.Errorf("%s of %s: %w", list, field, err)
			}
		}
		lists[id] = ids
	}
	return lists, rows.Err()
}
