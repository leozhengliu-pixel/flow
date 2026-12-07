package store

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

func (r *ResourceDirectoryRead) projectLabelPage(userID string) {
	role := r.Data.ViewerRole
	allowed := visibleTeamSet(&r.Data, userID, role)
	scope := viewerTeamScope(r.Data, allowed, userID, role)
	r.labelContentTeams = scope.Content
	filterBootstrapTeams(&r.Data, scope, role == "guest")
	r.Data.IssueCollectionPaged = true
}

type labelProjectRef struct {
	teams    []string
	archived bool
}

type labelInitiativeRef struct {
	id, lead        string
	teams, projects []string
}

type labelCountIndex struct {
	projects, projectLabels       map[string][]labelProjectRef
	initiatives, initiativeLabels map[string][]labelInitiativeRef
}

func (r *ResourceDirectoryRead) labelCountIndexFor(ctx context.Context, kind string, fallback func(func(int64) error) (*labelCountIndex, error)) (*labelCountIndex, error) {
	index, err := directoryIndexFor(ctx, r.owner, kind, func(reserve func(int64) error) (*labelCountIndex, error) {
		return r.buildLabelCountIndex(ctx, kind, nil, nil, reserve)
	})
	if errors.Is(err, errDirectoryIndexFull) {
		return fallback(func(bytes int64) error { return r.owner.reserve(ctx, uint64(bytes)) })
	}
	return index, err
}

// A full index is reusable for every page of its frame. When the process
// budget is occupied, retain just the IDs and label links this page needs.
func (r *ResourceDirectoryRead) buildLabelCountIndex(ctx context.Context, kind string, ids, labels map[string]bool, reserveBytes func(int64) error) (*labelCountIndex, error) {
	index := &labelCountIndex{}
	if kind == "projects" {
		index.projects, index.projectLabels = make(map[string][]labelProjectRef), make(map[string][]labelProjectRef)
	} else {
		index.initiatives, index.initiativeLabels = make(map[string][]labelInitiativeRef), make(map[string][]labelInitiativeRef)
	}
	reserve := func(id string, fields ...[]string) error {
		cost := int64(256 + 4*len(id))
		for _, values := range fields {
			for _, value := range values {
				cost += int64(128 + 4*len(value))
			}
		}
		return reserveBytes(cost)
	}
	pageLabels := func(ids []string) []string {
		ids = distinctLabelRefs(ids)
		if labels != nil {
			ids = slices.DeleteFunc(ids, func(id string) bool { return !labels[id] })
		}
		return ids
	}
	stage, examined := telemetry.Begin(ctx, telemetry.DirectoryRows), 0
	defer func() { stage.EndDirectoryRows(examined) }()
	err := visitDirectoryHeaders(ctx, r.owner, kind, resourceDirectoryLabelPolicy[kind], func(_ metadataLogicalNode, v reflect.Value) error {
		examined++
		if kind == "projects" {
			p := v.Interface().(domain.Project)
			byID, links := ids == nil || ids[p.ID], pageLabels(p.LabelIDs)
			if !byID && len(links) == 0 {
				return nil
			}
			if err := reserve(p.ID, p.TeamIDs, links); err != nil {
				return err
			}
			ref := labelProjectRef{teams: p.TeamIDs, archived: p.ArchivedAt != nil}
			if byID {
				index.projects[p.ID] = append(index.projects[p.ID], ref)
			}
			for _, label := range links {
				index.projectLabels[label] = append(index.projectLabels[label], ref)
			}
			return nil
		}
		i := v.Interface().(domain.Initiative)
		if ids != nil && !ids[i.ID] {
			return nil
		}
		links := pageLabels(i.LabelIDs)
		if err := reserve(i.ID, []string{i.LeadTeamID}, i.ContributingTeamIDs, i.ProjectIDs, links); err != nil {
			return err
		}
		ref := labelInitiativeRef{id: i.ID, lead: i.LeadTeamID, teams: i.ContributingTeamIDs, projects: i.ProjectIDs}
		index.initiatives[i.ID] = append(index.initiatives[i.ID], ref)
		for _, label := range links {
			index.initiativeLabels[label] = append(index.initiativeLabels[label], ref)
		}
		return nil
	})
	return index, err
}

func (r *ResourceDirectoryRead) pageInitiativeCountIndex(ctx context.Context, labels map[string]bool, reserve func(int64) error) (*labelCountIndex, error) {
	ids := map[string]bool{}
	stage, examined := telemetry.Begin(ctx, telemetry.DirectoryRows), 0
	err := visitDirectoryHeaders(ctx, r.owner, "initiatives", []string{"ID", "LabelIDs"}, func(_ metadataLogicalNode, v reflect.Value) error {
		examined++
		i := v.Interface().(domain.Initiative)
		if !ids[i.ID] && slices.ContainsFunc(i.LabelIDs, func(id string) bool { return labels[id] }) {
			if err := reserve(int64(128 + 4*len(i.ID))); err != nil {
				return err
			}
			ids[i.ID] = true
		}
		return nil
	})
	stage.EndDirectoryRows(examined)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	// An occurrence with no matching label can still hide a duplicate ID.
	return r.buildLabelCountIndex(ctx, "initiatives", ids, labels, reserve)
}

func distinctLabelRefs(ids []string) []string {
	unique := slices.Clone(ids)
	slices.Sort(unique)
	unique = slices.Compact(unique)
	if len(unique) > 0 && unique[0] == "" {
		unique = unique[1:]
	}
	return unique
}

// CountLabelPage overlays the legacy viewer counts for the selected labels.
// A selected-team key recounts using its narrower project and initiative scope.
func (r *ResourceDirectoryRead) CountLabelPage(ctx context.Context, tokens []ResourceDirectoryToken, initiatives bool) error {
	if !r.labelPage || len(tokens) == 0 {
		return nil
	}
	if err := r.prepare(); err != nil {
		return err
	}
	projection := telemetry.Begin(ctx, telemetry.DirectoryProjection)
	defer projection.End()
	selected := r.key != nil && (r.key.TeamRestriction == "selected" || r.key.TeamRestriction == "" && len(r.key.TeamIDs) > 0)
	labels := make(map[string]bool, len(tokens))
	for _, token := range tokens {
		at, ok := r.indices["labels"][token.Ordinal]
		if !ok {
			return ErrMetadataRecordQuery
		}
		label := &r.Data.Labels[at]
		label.IssueCount = 0
		if label.ID != "" && (!selected || len(r.key.TeamIDs) != 0) {
			labels[label.ID] = true
		}
	}
	if len(labels) == 0 || r.noPortfolioLabelLinks {
		return ctx.Err()
	}
	var initiativeIndex *labelCountIndex
	if r.Data.ViewerRole != "guest" && (!selected || initiatives) {
		var err error
		initiativeIndex, err = r.labelCountIndexFor(ctx, "initiatives", func(reserve func(int64) error) (*labelCountIndex, error) {
			return r.pageInitiativeCountIndex(ctx, labels, reserve)
		})
		if err != nil {
			return err
		}
	}
	projects, err := r.labelCountIndexFor(ctx, "projects", func(reserve func(int64) error) (*labelCountIndex, error) {
		ids := map[string]bool{}
		if initiativeIndex != nil {
			for label := range labels {
				for _, initiative := range initiativeIndex.initiativeLabels[label] {
					for _, ref := range initiativeIndex.initiatives[initiative.id] {
						for _, id := range ref.projects {
							if !ids[id] {
								if err := reserve(int64(128 + 4*len(id))); err != nil {
									return nil, err
								}
								ids[id] = true
							}
						}
					}
				}
			}
		}
		return r.buildLabelCountIndex(ctx, "projects", ids, labels, reserve)
	})
	if err != nil {
		return err
	}
	stage, examined := telemetry.Begin(ctx, telemetry.DirectoryRows), 0
	defer func() { stage.EndDirectoryRows(examined) }()
	content := func(id string) bool { return r.labelContentTeams[id] }
	keyTeam := func(id string) bool { return slices.Contains(r.key.TeamIDs, id) }
	projectVisible := func(p labelProjectRef, restricted bool) bool {
		if restricted {
			return slices.ContainsFunc(p.teams, func(id string) bool { return content(id) && keyTeam(id) })
		}
		return len(p.teams) == 0 || slices.ContainsFunc(p.teams, content)
	}
	linkedProjectVisible := func(ids []string, restricted bool) bool {
		for _, id := range ids {
			for _, project := range projects.projects[id] {
				examined++
				if projectVisible(project, restricted) {
					return true
				}
			}
		}
		return false
	}
	initiativeVisible := func(i labelInitiativeRef) bool {
		// The original projection excludes all occurrences of a hidden ID.
		for _, ref := range initiativeIndex.initiatives[i.id] {
			examined++
			if ref.lead != "" {
				if !content(ref.lead) {
					return false
				}
			} else if len(ref.teams)+len(ref.projects) > 0 && !slices.ContainsFunc(ref.teams, content) && !linkedProjectVisible(ref.projects, false) {
				return false
			}
		}
		return !selected || (i.lead == "" || keyTeam(i.lead)) && linkedProjectVisible(i.projects, true)
	}
	counts := make(map[string]int, len(tokens))
	visibility := make(map[string]bool)
	for _, token := range tokens {
		if err := ctx.Err(); err != nil {
			return err
		}
		at, ok := r.indices["labels"][token.Ordinal]
		if !ok {
			return ErrMetadataRecordQuery
		}
		label := &r.Data.Labels[at]
		count, found := counts[label.ID]
		if !found {
			for _, p := range projects.projectLabels[label.ID] {
				examined++
				if !p.archived && projectVisible(p, selected) {
					count++
				}
			}
			if initiativeIndex != nil {
				for _, i := range initiativeIndex.initiativeLabels[label.ID] {
					examined++
					if !selected {
						visible, checked := visibility[i.id]
						if !checked {
							visible = initiativeVisible(i)
							if err := r.owner.reserve(ctx, uint64(128+4*len(i.id))); err != nil {
								return err
							}
							visibility[i.id] = visible
						}
						if visible {
							count++
						}
					} else if initiativeVisible(i) {
						count++
					}
				}
			}
			counts[label.ID] = count
		}
		label.IssueCount = count
	}
	return nil
}
