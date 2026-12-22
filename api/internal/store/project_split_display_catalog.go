package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"flow/api/internal/domain"
)

// This field belongs only to the private catalog. Its nested ID objects
// support the existing relation index and predicates without caching names.
const projectCatalogDisplayKey = "_flowProjectDisplay"

func catalogProjectDisplay(m projectSplitCompactMarker, fields map[string]json.RawMessage, lead []byte, duplicate bool, used int) (int, error) {
	if duplicate || fields["lead"] != nil || fields["creator"] != nil {
		return 0, errProjectSplitMismatch
	}
	refs, err := parseProjectSplitDisplayRefs(m, lead, fields["creatorId"])
	if err != nil {
		return 0, err
	}
	put := func(name string, raw []byte) {
		fields[name] = raw
		used += len(name) + len(raw) + 4
	}
	if refs.leadID != "" {
		put("lead", []byte(`{"id":`+string(lead)+"}"))
	}
	if refs.creator {
		put("creator", []byte(`{"id":`+string(fields["creatorId"])+"}"))
	}
	if !refs.explicitID && refs.creator {
		used -= len("creatorId") + len(fields["creatorId"]) + 4
		delete(fields, "creatorId")
	}
	if refs.leadID != "" || refs.creator {
		put(projectCatalogDisplayKey, []byte("true"))
	}
	return used, nil
}

func (d *projectSplitDisplayRefs) projectShell(p *domain.Project) {
	if d.leadID != "" {
		p.Lead = &domain.User{ID: d.leadID}
	}
	if d.creator {
		p.Creator = &domain.User{ID: d.creatorID}
	}
	if !d.explicitID {
		p.CreatorID = ""
	}
}

// Required IDs have no embedded fallback. The page owns distinct copies
// even if the same person has both roles on several projects.
func (read *ProjectDirectoryQueryRead) requireProjectDisplay(project domain.Project) error {
	if read.required == nil {
		read.required = make(map[string]bool)
	}
	for _, user := range []*domain.User{project.Lead, project.Creator} {
		if user != nil {
			if !validProjectChildID(user.ID) {
				return errProjectSplitMismatch
			}
			read.required[user.ID] = false
		}
	}
	if project.Lead == nil && project.Creator == nil {
		return errProjectSplitMismatch
	}
	return nil
}

func canReadProjectRecord(p *resourceAccessPolicy, project domain.Project) bool {
	return p == nil || p.projectAllowed(project) && (!p.selected() || slices.ContainsFunc(project.TeamIDs, p.teamAllowed))
}

// Only selected summaries are resolved. The caller keeps the same snapshot
// open until all users have been copied and closes SQL cursors first.
func (s *SQLiteStore) restoreCatalogDisplays(ctx context.Context, tx *sqlTx, workspace string, items []MetadataRecord, policy *resourceAccessPolicy) error {
	read := &ProjectDirectoryQueryRead{owner: &ResourceRead{store: s}}
	defer read.Close()
	var positions []int
	for i := range items {
		item := &items[i]
		if item.Key.Kind != "projects" || !bytes.Contains(item.Data, []byte(`"`+projectCatalogDisplayKey+`"`)) {
			continue
		}
		if err := read.owner.reserve(ctx, uint64(len(item.Data))*6+8192); err != nil {
			return err
		}
		var row struct {
			Display bool         `json:"_flowProjectDisplay"`
			ID      string       `json:"id"`
			TeamIDs []string     `json:"teamIds"`
			Lead    *domain.User `json:"lead"`
			Creator *domain.User `json:"creator"`
		}
		if err := json.Unmarshal(item.Data, &row); err != nil {
			return err
		}
		if !row.Display {
			continue
		}
		project := domain.Project{ID: row.ID, TeamIDs: row.TeamIDs, Lead: row.Lead, Creator: row.Creator}
		if !canReadProjectRecord(policy, project) {
			*item = MetadataRecord{Key: item.Key, Missing: true}
			continue
		}
		if project.ID != item.Key.ID {
			return errProjectSplitMismatch
		}
		if err := read.requireProjectDisplay(project); err != nil {
			return err
		}
		read.Page.Items = append(read.Page.Items, project)
		positions = append(positions, i)
	}
	if len(positions) == 0 {
		return ctx.Err()
	}
	if err := read.overlayProjectDirectory(ctx, tx, workspace); err != nil {
		return err
	}
	for j, i := range positions {
		item := &items[i]
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(item.Data, &fields); err != nil {
			return err
		}
		delete(fields, projectCatalogDisplayKey)
		project := &read.Page.Items[j]
		for name, user := range map[string]*domain.User{"lead": project.Lead, "creator": project.Creator} {
			if user == nil {
				continue
			}
			encoded, err := json.Marshal(user)
			if err != nil {
				return err
			}
			fields[name] = encoded
		}
		data, err := marshalMetadataRawObject(fields)
		if err != nil {
			return err
		}
		if len(data) > metadataSummaryMaxBytes {
			return ErrMetadataCatalogGap
		}
		item.Data = data
	}
	return ctx.Err()
}

// Bound the logical detail independently of the small physical header.
type projectRecordSink struct {
	data  bytes.Buffer
	limit int
}

var errProjectRecordFull = errors.New("expanded project exceeds record budget")

func (w *projectRecordSink) Write(data []byte) (int, error) {
	if len(data) > w.limit-w.data.Len() {
		return 0, errProjectRecordFull
	}
	return w.data.Write(data)
}

func (s *SQLiteStore) expandRecordProject(ctx context.Context, tx *sqlTx, policy *resourceAccessPolicy, item *MetadataRecord, remaining int) error {
	// The catalog grant permits fetching the parent. Check the parent's own
	// grant before touching any child row or display identity.
	var header struct {
		ID      string          `json:"id"`
		TeamIDs []string        `json:"teamIds"`
		Marker  json.RawMessage `json:"_flowProjectSplit"`
	}
	if err := json.Unmarshal(item.Data, &header); err != nil {
		return err
	}
	if header.Marker == nil {
		return nil
	}
	if remaining <= 0 {
		return errProjectRecordFull
	}
	if header.ID != item.Key.ID || !canReadProjectRecord(policy, domain.Project{ID: header.ID, TeamIDs: header.TeamIDs}) {
		return ErrAuthForbidden
	}
	phase, err := projectCatalogPhase(ctx, tx, policy.workspace)
	if err != nil {
		return err
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, 2*MetadataRecordPageMaxBytes); err != nil {
		return err
	}
	out := projectRecordSink{limit: remaining}
	if err := owner.writeExpandedProject(ctx, tx, policy.workspace, item.Key.ID, phase, &out); err != nil {
		return err
	}
	item.Data = out.data.Bytes()
	return ctx.Err()
}
