package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// Project and initiative detail carry denormalized document links. Check the
// ACLs of the restricted documents among those references before returning them.
func (r *ResourceRead) filterRestrictedDocumentLinks(ctx context.Context, p *resourceAccessPolicy, data *domain.Bootstrap, policyForDocument func(domain.Document) (domain.Bootstrap, error)) error {
	var ids []string
	for _, project := range data.Projects {
		for _, resource := range project.Resources {
			if resource.Type == "document" && resource.ID != "" {
				ids = append(ids, resource.ID)
			}
		}
	}
	for _, initiative := range data.Initiatives {
		for _, resource := range initiative.Resources {
			if resource.Type == "document" {
				if id := initiativeDocumentResourceID(resource); id != "" {
					ids = append(ids, id)
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	visible := func(document domain.Document) (bool, error) {
		policy, scope := p.metadata, p.teams
		if policyForDocument != nil {
			var err error
			policy, err = policyForDocument(document)
			if err != nil {
				return false, err
			}
			teams := visibleTeamSet(&policy, policy.Viewer.ID, policy.ViewerRole)
			scope = viewerTeamScope(policy, teams, policy.Viewer.ID, policy.ViewerRole)
		}
		links := NewDocumentLinkScope(policy.Teams, policy.TeamSettings)
		return bootstrapDocumentVisible(&policy, document, scope, links) &&
			(!p.selected() || documentWithinKeyTeams(document, p.key, links)), nil
	}
	hidden := make(map[string]bool)
	for chunk := range slices.Chunk(ids, 64) {
		if err := r.readRestrictedDocumentLinks(ctx, p.workspace, chunk, visible, hidden); err != nil {
			return err
		}
	}
	HideRestrictedDocumentLinks(data, hidden)
	return nil
}

func (r *ResourceRead) readRestrictedDocumentLinks(ctx context.Context, workspace string, ids []string, visible func(domain.Document) (bool, error), hidden map[string]bool) error {
	s := r.store
	clause, args := bindList("record_key", ids)
	restricted := s.jsonText("data", "restricted")
	if s.dialect == "sqlite" {
		restricted += "=1"
	} else {
		restricted += "='true'"
	}
	where := "workspace_key=? AND field='documents' AND " + clause + " AND " + restricted
	args = append([]any{workspace}, args...)
	columns := []string{"record_key", s.jsonText("data", "creator.id"), s.jsonText("data", "teamIds"), s.jsonText("data", "inheritedTeamIds"), s.jsonText("data", "permissions")}
	if err := r.preflight(ctx, columns, where, args...); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+strings.Join(columns, ",")+" FROM workspace_metadata_records WHERE "+where, args...)
	if err != nil {
		return err
	}
	var documents []domain.Document
	defer rows.Close()
	for rows.Next() {
		document := domain.Document{Restricted: true}
		var creator, teams, inherited, grants sql.NullString
		if err := rows.Scan(&document.ID, &creator, &teams, &inherited, &grants); err != nil {
			return err
		}
		if !slices.Contains(ids, document.ID) {
			continue
		}
		document.Creator.ID = creator.String
		for _, field := range []struct {
			raw sql.NullString
			dst any
		}{{teams, &document.TeamIDs}, {inherited, &document.InheritedTeamIDs}, {grants, &document.Permissions}} {
			if field.raw.Valid {
				if err := json.Unmarshal([]byte(field.raw.String), field.dst); err != nil {
					return err
				}
			}
		}
		documents = append(documents, document)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Scoped policy may need to query a linked team's ACL in this transaction.
	rows.Close()
	for _, document := range documents {
		allowed, err := visible(document)
		if err != nil {
			return err
		}
		if !allowed {
			hidden[document.ID] = true
		}
	}
	return nil
}
