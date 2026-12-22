package store

import (
	"slices"
	"strings"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// Keep the receipt separate from queued jobs and from the domain event.
// The caller owns the response, while the write attempt owns next.
type projectDisplayReceipt struct {
	workspace, project, actor, name string
	lead, creator                   bool
}

func scopedProjectDisplay(workspace, id string, actor domain.User, next *domain.Bootstrap, changes []metadataRecordChange) projectDisplayReceipt {
	var none projectDisplayReceipt
	if len(changes) != 2 || len(next.Projects) != 1 || len(next.Users) != 1 || next.Projects[0].ID != id || next.Users[0].ID != actor.ID || next.Users[0].DisplayName != actor.DisplayName || actor.ID == "" || !actor.Active || actor.Deleted || next.Users[0].Deleted || actor.App || actor.Via != nil || actor.OAuthClientID != "" {
		return none
	}
	// scaleWriteChanges sorts the fields and overwrites raw for a merge.
	// Only direct writes have the very same IDs and name as this callback.
	if changes[0].field != "projects" || changes[0].key != id || changes[1].field != "users" || changes[1].key != actor.ID {
		return none
	}
	for _, change := range changes {
		if change.skipped || change.drop || change.insert || change.merged || len(change.raw) == 0 {
			return none
		}
	}
	for _, s := range []string{actor.ID, id, actor.DisplayName} {
		if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
			return none
		}
	}
	p := next.Projects[0]
	return projectDisplayReceipt{workspace: workspace, project: id, actor: actor.ID, name: actor.DisplayName, lead: displayRoleMatches(p.Lead, actor.ID), creator: displayRoleMatches(p.Creator, actor.ID) && (p.CreatorID == "" || p.CreatorID == actor.ID)}
}

func displayRoleMatches(ref *domain.User, actor string) bool {
	return ref != nil && ref.ID == actor && !ref.Deleted && !ref.App && ref.Via == nil && ref.OAuthClientID == ""
}

// ApplyProjectDisplay updates only the response copy after a successful edit.
func (p *PostCommitPlan) ApplyProjectDisplay(workspace, actor string, project *domain.Project) {
	result := p.projectDisplay
	if actor == "" || result.actor != actor || result.workspace != workspace || result.project != project.ID {
		return
	}
	apply := func(ref **domain.User) {
		if displayRoleMatches(*ref, actor) {
			owned := **ref
			owned.DisplayName = result.name
			owned.AppScopes = slices.Clone(owned.AppScopes)
			owned.AppTeamIDs = slices.Clone(owned.AppTeamIDs)
			if owned.OutOfOfficeUntil != nil {
				at := *owned.OutOfOfficeUntil
				owned.OutOfOfficeUntil = &at
			}
			*ref = &owned
		}
	}
	if result.lead {
		apply(&project.Lead)
	}
	if result.creator && (project.CreatorID == "" || project.CreatorID == actor) {
		apply(&project.Creator)
	}
}
