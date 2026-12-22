package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// Resolve indirections (template, workflow, issue family and team ancestry)
// on the same snapshot as the final projection. The lock pass checks that
// every issue used to choose references still has the same stored bytes.
func (in *issueLifecycleInputs) directory(ctx context.Context, tx *sqlTx, stamp copyStamp, payload any) (*lifecycleDirectory, error) {
	g := in.grant
	s, ws := g.store, g.workspace
	d := s.lifecycleDirectory()
	d.reserve = in.owner.reserve
	if strings.HasPrefix(g.event, "subscription.") || strings.HasPrefix(g.event, "issue.relation_") {
		return d, nil
	}
	d.add("users", g.actor)
	d.add("userSettings", g.actor)
	d.add("settings", "sla")
	read := func(names ...string) (domain.Bootstrap, error) {
		var data domain.Bootstrap
		owner := &ResourceRead{store: s}
		defer owner.Close()
		fields := append(slices.Clone(names), "workspace", "viewer", "viewerRole")
		if err := s.issueLifecycleSource(d.context(ctx), owner, tx, ws, stamp, fields); err != nil {
			return data, err
		}
		return data, portfolioReadFields(ctx, owner, owner.source, &data, names...)
	}
	rows := s.newIssueMutationRows(tx, ws)
	defer rows.Close()
	plan := &issueLockPlan{wanted: map[string]bool{}, expected: map[string][32]byte{}}
	preview := context.WithValue(ctx, issueLockPlanKey{}, plan)
	var update domain.IssueUpdateInput
	var ids []string
	switch v := payload.(type) {
	case domain.IssueCreateInput:
		d.add("teams", v.TeamID)
		d.add("issueTemplates", v.TemplateID)
		d.add("labels", v.LabelIDs...)
		update = domain.IssueUpdateInput{AssigneeID: v.AssigneeID, DelegateID: v.DelegateID, ProjectID: v.ProjectID, CycleID: v.CycleID, StateID: v.StateID}
		automation, err := read("issueTemplates", "workflowDefinitions", "triageRoutingRules", "triageResponsibilities")
		if err != nil {
			return nil, err
		}
		d.creation(v.TeamID, automation)
		if v.ParentID != nil && *v.ParentID != "" {
			children, err := s.issueCreateFamilyIDs(ctx, tx, ws, "parent_id", *v.ParentID, rows.owner)
			if err != nil {
				return nil, err
			}
			ids = append(children, *v.ParentID)
		}
	case domain.BatchIssueUpdateInput:
		update = v.Update
		targets, _ := ctx.Value(issueRecordMutationContext{}).([]string)
		loaded, _, _, err := s.loadIssueBatchRows(preview, tx, ws, rows, targets, update, update.StateID != nil || update.ParentID != nil)
		if err != nil {
			return nil, err
		}
		if update.TeamID != nil {
			names := map[string]bool{}
			for _, issue := range loaded {
				for _, label := range issue.Labels {
					names[strings.ToLower(strings.TrimSpace(label.Name))] = true
				}
			}
			if len(names) != 0 {
				where, args := bindList("LOWER(TRIM("+s.jsonText("data", "name")+"))", sortedKeys(names))
				d.match("labels", where, args...)
			}
			d.linked("documents", "issueId", plan.wanted)
			documents, err := read("documents")
			if err != nil {
				return nil, err
			}
			for _, document := range documents.Documents {
				d.add("projects", document.ProjectIDs...)
			}
		}
	case *issueDeleteImage:
		copy := *v
		copy.selection.Principal = ""
		a := &scopedImageAttempt{owner: rows.owner, rows: rows}
		if _, err := copy.loadRecords(preview, a, tx, ws, MutationScope{IssueIDs: v.recordIDs}, nil); err != nil {
			return nil, err
		}
		d.links(copy.deleting)
	case string: // Restore one trash entry and the descendants deleted with it.
		d.add("trash", v)
		root, err := read("trash")
		if err != nil {
			return nil, err
		}
		for _, entry := range root.Trash {
			if entry.ID == v && entry.ResourceType == "issue" {
				d.match("trash", s.jsonText("data", "links.deletedWithIssueId")+"=?", entry.ResourceID)
			}
		}
		family, err := read("trash")
		if err != nil {
			return nil, err
		}
		request, ok := mutationScopeFromContext(ctx)
		if !ok || request.Resolve == nil {
			return nil, ErrBoundedMetadataCoverage
		}
		scope := request.Resolve(family)
		ids = scope.IssueIDs
		if len(ids) > maxScopedIssues {
			return nil, ErrIssueRestoreNeedsFullWrite
		}
		d.restore(family.Trash, scope.Resources)
	default:
		return nil, ErrBoundedMetadataCoverage
	}
	for batch := range slices.Chunk(ids, 1000) {
		if _, err := rows.load(preview, batch, false); err != nil {
			return nil, err
		}
	}
	for _, result := range rows.results {
		for id, record := range result {
			plan.expected[id] = sha256.Sum256(record.raw)
			d.issue(record.issue)
		}
	}
	in.plan = plan
	d.target("teams", update.TeamID)
	d.target("projects", update.ProjectID)
	d.target("states", update.StateID)
	d.target("cycles", update.CycleID)
	d.target("users", update.AssigneeID)
	d.target("users", update.DelegateID)
	if update.LabelIDs != nil {
		d.add("labels", (*update.LabelIDs)...)
	}
	if update.SubscriberIDs != nil {
		d.add("users", (*update.SubscriberIDs)...)
	}
	if err := issueHotMentionIDs(update.DescriptionData, func(id string) error { d.add("users", id); return nil }); err != nil {
		return nil, err
	}
	if update.Description != nil || update.DescriptionData != nil || update.DescriptionState != nil || update.ContentState != nil {
		texts := map[string]bool{}
		if update.Description != nil {
			texts[*update.Description] = true
		} else {
			for _, result := range rows.results {
				for _, record := range result {
					texts[record.issue.Description] = true
				}
			}
		}
		if d.mentions(texts) {
			mentioned, err := read("users")
			if err != nil {
				return nil, err
			}
			for _, user := range mentioned.Users {
				d.add("users", user.ID)
			}
			delete(d.extra, "users")
		}
	}
	if g.event == "issue.batch_updated" || g.event == "issue.created" {
		d.linked("issueSuggestions", "issueId", plan.wanted)
		d.linked("issueSlas", "issueId", plan.wanted)
		// Event IDs include the prior ordinal. No event bodies are inputs.
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='slaEvents'", ws).Scan(&in.slaEvents); err != nil {
			return nil, err
		}
	}
	owners := map[string]bool{}
	for {
		teams := sortedKeys(d.ids["teams"])
		if len(teams) == 0 {
			break
		}
		d.add("teamSettings", teams...)
		d.add("teamParents", teams...)
		settings, err := read("teamSettings", "teamParents")
		if err != nil {
			return nil, err
		}
		for _, id := range teams {
			policy := settings.TeamSettings[id]
			d.add("teams", policy.ParentTeamID, settings.TeamParents[id])
			if g.event == "issue.created" {
				d.add("users", policy.TriageActionUserIDs...)
				if policy.TriageAction == "teamOwner" {
					owners[id] = true
				}
			}
		}
		if len(d.ids["teams"]) == len(teams) {
			break
		}
		if len(d.ids["teams"]) > maxScopedIssues {
			return nil, ErrMetadataWorkBudget
		}
	}
	if len(owners) != 0 {
		where, args := bindList(s.jsonText("data", "teamId"), sortedKeys(owners))
		d.match("teamMembers", where+" AND "+s.jsonText("data", "role")+"='owner'", args...)
		people, err := read("teamMembers")
		if err != nil {
			return nil, err
		}
		for _, member := range people.TeamMembers {
			d.add("users", member.UserID)
		}
	}
	teams, users := sortedKeys(d.ids["teams"]), sortedKeys(d.ids["users"])
	d.add("cycleSettings", teams...)
	d.add("notificationPreferences", users...)
	d.linked("members", "user.id", d.ids["users"])
	d.linked("pushSubscriptions", "userId", d.ids["users"])
	d.linked("teamMembers", "userId", d.ids["users"])
	team := s.jsonText("data", "teamId")
	where, args := bindList("COALESCE("+team+",'')", append(teams, ""))
	d.match("states", where, args...)
	if len(teams) > 0 && (g.event == "issue.created" || g.event == "issue.batch_updated") {
		where, args = bindList(team, teams)
		d.match("cycles", where+" AND "+s.jsonText("data", "status")+"='current'", args...)
	}
	return d, nil
}

func (d *lifecycleDirectory) issue(issue domain.Issue) {
	d.add("teams", issue.Team.ID)
	d.add("states", issue.State.ID)
	d.target("cycles", issue.CycleID)
	if issue.Project != nil {
		d.add("projects", issue.Project.ID)
	}
	for _, user := range []*domain.User{&issue.Creator, issue.Assignee, issue.Delegate} {
		if user != nil {
			d.add("users", user.ID)
		}
	}
	d.add("users", issue.SubscriberIDs...)
	for _, label := range issue.Labels {
		d.add("labels", label.ID)
	}
}

func (d *lifecycleDirectory) creation(team string, data domain.Bootstrap) {
	for _, template := range data.IssueTemplates {
		d.add("teams", template.TeamID)
		d.add("projects", template.ProjectID)
		d.add("users", template.AssigneeID)
		d.add("labels", template.LabelIDs...)
		for _, child := range template.SubIssues {
			d.add("teams", child.TeamID)
			d.add("users", child.AssigneeID)
			d.add("labels", child.LabelIDs...)
		}
	}
	for _, workflow := range data.WorkflowDefinitions {
		if !workflow.Enabled || workflow.Trigger != "issueCreated" || workflow.TeamID != "" && workflow.TeamID != team {
			continue
		}
		d.write[RecordKey{"workflowDefinitions", workflow.ID}] = true
		d.add("users", workflow.CreatorID)
		for _, action := range workflow.Actions {
			d.add("teams", action.Config["teamId"])
			d.add("labels", action.Config["labelId"])
			d.add("users", action.Config["recipientId"], action.Config["userId"])
		}
	}
	for _, rule := range data.TriageRoutingRules {
		if rule.Enabled && rule.TeamID == team {
			d.add("labels", rule.LabelIDs...)
			for _, responsibility := range data.TriageResponsibilities {
				if responsibility.ID == rule.ResponsibilityID {
					d.write[RecordKey{"triageResponsibilities", responsibility.ID}] = true
					d.add("users", responsibility.UserIDs...)
				}
			}
		}
	}
}

func (d *lifecycleDirectory) links(ids map[string]bool) {
	for _, link := range issueDeleteRows {
		switch link.key {
		case "IssueIDs":
			for _, id := range sortedKeys(ids) {
				d.match(link.field, d.store.searchJSONArrayMember("data", "issueIds"), id)
			}
		case "IssueID":
			d.linked(link.field, "issueId", ids)
		case "ResourceID":
			d.linked(link.field, "resourceId", ids)
		}
	}
}

func (d *lifecycleDirectory) restore(entries []domain.TrashEntry, resources []string) {
	ids := map[string]bool{}
	for _, entry := range entries {
		if entry.ResourceType != "issue" || !slices.Contains(resources, entry.ResourceID) {
			continue
		}
		ids[entry.ResourceID] = true
		var body struct{ Issue domain.Issue }
		if json.Unmarshal(entry.Payload, &body) == nil {
			d.issue(body.Issue)
		}
		if links := entry.Links; links != nil {
			d.add("releases", links.ReleaseIDs...)
			d.add("projectTemplates", links.ProjectTemplateIDs...)
			d.add("customerRequests", links.CustomerRequestIDs...)
			d.add("documents", links.DocumentIDs...)
			for _, favorite := range links.Favorites {
				d.add("favorites", favorite.ID)
				d.add("favoriteFolders", favorite.FolderID)
			}
			for _, subscription := range links.Subscriptions {
				d.add("subscriptions", subscription.ID)
			}
			for _, draft := range links.Drafts {
				d.add("drafts", draft.ID)
			}
			for _, ask := range links.Asks {
				d.add("asks", ask.ID)
			}
			for _, sla := range links.IssueSLAs {
				d.add("issueSlas", sla.ID)
			}
			for _, event := range links.SLAEvents {
				d.add("slaEvents", event.ID)
			}
		}
	}
	// A project may have been trashed after its issue. Restore records
	// the detached issue on that project's trash entry for later relinking.
	if projects := sortedKeys(d.ids["projects"]); len(projects) > 0 {
		where, args := bindList(d.store.jsonText("data", "resourceId"), projects)
		d.match("trash", d.store.jsonText("data", "resourceType")+"='project' AND "+where, args...)
	}
	d.links(ids)
}

func (d *lifecycleDirectory) mentions(texts map[string]bool) bool {
	var mentioned bool
	for text := range texts {
		if !strings.Contains(text, "@") {
			continue
		}
		mentioned = true
		for _, field := range []string{"email", "name", "displayName"} {
			handle := "LOWER(" + d.store.jsonText("data", field) + ")"
			if field == "displayName" {
				handle = "REPLACE(" + handle + ",' ','')"
			}
			query := "INSTR(?, '@'||" + handle + ")>0"
			switch d.store.dialect {
			case "mysql":
				query = "INSTR(?, CONCAT('@'," + handle + "))>0"
			case "postgres":
				query = "STRPOS(?, '@'||" + handle + ")>0"
			}
			d.match("users", handle+"<>'' AND "+query, strings.ToLower(text))
		}
	}
	return mentioned
}
