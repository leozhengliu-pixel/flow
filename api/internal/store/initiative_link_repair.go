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

// CompleteInitiativeLinks adds a project to every initiative that the project
// names and that does not name it back, and returns how many links it completed
// (limit 0: all of them). selected limits the links. A link to an initiative
// that does not exist is left as it is.
//
// The opposite state, an initiative that names a project which does not name
// it, is not completed: a server of an earlier version leaves it behind when a
// link is removed from the project, so completing it would undo the removal.
func CompleteInitiativeLinks(data *domain.Bootstrap, limit int, selected func(projectID, initiativeID string) bool) int {
	initiatives := make(map[string]int, len(data.Initiatives))
	stored := map[initiativeLink]bool{}
	for i, initiative := range data.Initiatives {
		initiatives[initiative.ID] = i
		for _, id := range initiative.ProjectIDs {
			stored[initiativeLink{id, initiative.ID}] = true
		}
	}
	completed := 0
	for _, project := range data.Projects {
		for _, id := range project.Initiatives {
			if limit > 0 && completed == limit {
				return completed
			}
			link := initiativeLink{project.ID, id}
			index, exists := initiatives[id]
			if !exists || stored[link] || selected != nil && !selected(project.ID, id) {
				continue
			}
			stored[link] = true
			completed++
			// The list can be shared with the installed workspace.
			initiative := &data.Initiatives[index]
			initiative.ProjectIDs = append(slices.Clone(initiative.ProjectIDs), project.ID)
		}
	}
	return completed
}

// RepairInitiativeLinks completes the initiative links that only the project
// holds. Project edits stored the link on the project alone, and a server of an
// earlier version still does during a rolling upgrade, while the access to an
// initiative follows from its own list. The links are compared in SQL rows
// first: a workspace without such a link is not written and not loaded, so the
// pass is safe to repeat.
func (s *SQLiteStore) RepairInitiativeLinks(ctx context.Context) error {
	total := 0
	for _, key := range s.WorkspaceKeys() {
		pending, err := s.pendingInitiativeLinks(ctx, key)
		if err != nil {
			return fmt.Errorf("workspace %q: %w", key, err)
		}
		// The pending count bounds the passes, whatever a write leaves.
		for ; pending > 0; pending -= initiativeLinkRepairBatch {
			completed, err := s.repairWorkspaceInitiativeLinks(ctx, key)
			if err != nil {
				return fmt.Errorf("workspace %q: %w", key, err)
			}
			total += completed
			if completed < initiativeLinkRepairBatch {
				break
			}
		}
	}
	if total > 0 {
		slog.Info("completed initiative links stored on the project only", "links", total)
	}
	return nil
}

// initiativeLinkBasis are the links a repair completes. The write changes only
// the initiatives, so it locks and compares the projects that name them.
type initiativeLinkBasis struct{ links []initiativeLink }

type initiativeLinkBasisKey struct{}

func initiativeLinkBasisFrom(ctx context.Context) *initiativeLinkBasis {
	basis, _ := ctx.Value(initiativeLinkBasisKey{}).(*initiativeLinkBasis)
	return basis
}

// records names the projects for rebaseMetadata, which locks their rows and
// takes over what another writer stored in them.
func (b *initiativeLinkBasis) records() map[string][]string {
	if b == nil || len(b.links) == 0 {
		return nil
	}
	var projects []string
	for _, link := range b.links {
		projects = append(projects, link.project)
	}
	slices.Sort(projects)
	return map[string][]string{"projects": slices.Compact(projects)}
}

// check fails with a conflict on every project that no longer names one of the
// initiatives, or that is gone: the repair then starts again from fresh records.
func (b *initiativeLinkBasis) check(projects []domain.Project) error {
	if b == nil || len(b.links) == 0 {
		return nil
	}
	stored := make(map[string][]string, len(projects))
	for _, project := range projects {
		stored[project.ID] = project.Initiatives
	}
	var conflicts []metadataRecordKey
	for _, link := range b.links {
		// A project can miss many links. It is one record to read again.
		key := metadataRecordKey{"projects", link.project}
		if !slices.Contains(stored[link.project], link.initiative) && !slices.Contains(conflicts, key) {
			conflicts = append(conflicts, key)
		}
	}
	if len(conflicts) == 0 {
		return nil
	}
	return &metadataConflictError{keys: conflicts}
}

func (s *SQLiteStore) repairWorkspaceInitiativeLinks(ctx context.Context, key string) (completed int, err error) {
	basis := &initiativeLinkBasis{}
	write := WithColdWork(WithMetadataFields(WithoutIssueRecordMutations(ctx), "projects", "initiatives"), "initiative link repair")
	write = context.WithValue(write, initiativeLinkBasisKey{}, basis)
	err = s.rerunBackgroundWrite(write, "initiative link repair", key, func() error {
		completed = 0
		return s.MutateWorkspace(write, key, "workspace.initiative_links_repaired", "", nil, func(data *domain.Bootstrap) error {
			basis.links = nil
			completed = CompleteInitiativeLinks(data, initiativeLinkRepairBatch, func(project, initiative string) bool {
				basis.links = append(basis.links, initiativeLink{project, initiative})
				return true
			})
			if completed == 0 {
				return ErrNoMutation
			}
			return nil
		})
	})
	return completed, err
}

// pendingInitiativeLinks counts the workspace's links that only the project
// holds. A workspace that still keeps one of the collections in its root
// document counts as one pending link, which the write then decides.
func (s *SQLiteStore) pendingInitiativeLinks(ctx context.Context, key string) (int, error) {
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
	stored := map[initiativeLink]bool{}
	for initiative, ids := range initiatives {
		for _, project := range ids {
			stored[initiativeLink{project, initiative}] = true
		}
	}
	pending := 0
	for project, ids := range projects {
		for _, initiative := range ids {
			link := initiativeLink{project, initiative}
			if _, exists := initiatives[initiative]; exists && !stored[link] {
				stored[link] = true
				pending++
			}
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
