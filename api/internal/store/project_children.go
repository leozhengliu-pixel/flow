package store

import (
	"slices"

	"flow/api/internal/domain"
)

// ProjectChildren operates on one authorized project in the caller's snapshot.
// Bind it inside each mutation attempt to that attempt's editable project.
// Returned slices and pointers borrow the project and must not outlive it.
type ProjectChildren struct {
	CommentList
	project *domain.Project
}

func ChildrenOf(project *domain.Project) ProjectChildren {
	return ProjectChildren{CommentList: CommentsOf(&project.Comments), project: project}
}

// CommentList shares comment editing rules with MCP's other parent types.
// Keep the slice header with its owner when appending or removing a thread.
type CommentList struct {
	items *[]domain.Comment
}

func CommentsOf(items *[]domain.Comment) CommentList {
	return CommentList{items: items}
}

func (c CommentList) Comments() []domain.Comment {
	return *c.items
}

func (c CommentList) Comment(id string) *domain.Comment {
	for i := range *c.items {
		if (*c.items)[i].ID == id {
			return &(*c.items)[i]
		}
	}
	return nil
}

func (c CommentList) AddComment(comment domain.Comment) {
	*c.items = append(*c.items, comment)
}

// DeleteComment also removes direct replies, preserving the order of survivors.
// The caller checks existence and permissions before making any changes.
func (c CommentList) DeleteComment(id string) {
	*c.items = slices.DeleteFunc(*c.items, func(item domain.Comment) bool {
		return item.ID == id || item.ParentID != nil && *item.ParentID == id
	})
}

func (c ProjectChildren) Revisions() []domain.ProjectDescriptionRevision {
	return c.project.DescriptionRevisions
}

// Both histories are newest first. Always keep the previous slice intact
// since the mutation can still need the original for comparison or events.
func (c ProjectChildren) AddRevision(revision domain.ProjectDescriptionRevision) {
	c.project.DescriptionRevisions = prependRevision(c.Revisions(), revision)
}

func (c ProjectChildren) DeleteRevision(id string) {
	c.project.DescriptionRevisions = slices.DeleteFunc(c.Revisions(), func(item domain.ProjectDescriptionRevision) bool {
		return item.ID == id
	})
}

func prependRevision(history []domain.ProjectDescriptionRevision, revision domain.ProjectDescriptionRevision) []domain.ProjectDescriptionRevision {
	next := make([]domain.ProjectDescriptionRevision, len(history)+1)
	next[0] = revision
	copy(next[1:], history)
	return next
}

func (c ProjectChildren) Milestones() []domain.ProjectMilestone {
	return c.project.Milestones
}

func (c ProjectChildren) Milestone(id string) *domain.ProjectMilestone {
	for i := range c.project.Milestones {
		if c.project.Milestones[i].ID == id {
			return &c.project.Milestones[i]
		}
	}
	return nil
}

func (c ProjectChildren) AddMilestone(item domain.ProjectMilestone) {
	c.project.Milestones = append(c.project.Milestones, item)
}

func AddMilestoneRevision(milestone *domain.ProjectMilestone, revision domain.ProjectDescriptionRevision) {
	milestone.DescriptionRevisions = prependRevision(milestone.DescriptionRevisions, revision)
}

// DeleteMilestone returns the original value and position for the deletion
// event. Missing IDs leave the project unchanged and return position -1.
func (c ProjectChildren) DeleteMilestone(id string) (domain.ProjectMilestone, int) {
	items := c.Milestones()
	index := slices.IndexFunc(items, func(item domain.ProjectMilestone) bool { return item.ID == id })
	if index < 0 {
		return domain.ProjectMilestone{}, -1
	}
	removed := items[index]
	c.project.Milestones = slices.DeleteFunc(items, func(item domain.ProjectMilestone) bool { return item.ID == id })
	return removed, index
}

// ReorderMilestones publishes only complete permutations. Each lookup
// consumes its key so neither duplicate nor unknown IDs can be accepted.
func (c ProjectChildren) ReorderMilestones(ids []string) bool {
	items := c.Milestones()
	if len(items) != len(ids) {
		return false
	}
	positions := make(map[string]int, len(items))
	for i := range items {
		positions[items[i].ID] = i
	}
	ordered := make([]domain.ProjectMilestone, len(items))
	for i, id := range ids {
		index, ok := positions[id]
		if !ok {
			return false
		}
		ordered[i] = items[index]
		delete(positions, id)
	}
	c.project.Milestones = ordered
	return true
}

// OmitHistory trims a list response. The input can be a shallow copy of a
// detail record, so detach milestones before stripping their history.
func (c ProjectChildren) OmitHistory() {
	p := c.project
	p.Comments, p.CommentAttachments, p.DescriptionRevisions = nil, nil, nil
	p.Milestones = slices.Clone(p.Milestones)
	for i := range p.Milestones {
		p.Milestones[i].DescriptionRevisions = nil
	}
}
