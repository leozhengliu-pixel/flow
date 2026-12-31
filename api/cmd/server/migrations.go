package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func migrationByID(data *domain.Bootstrap, id string) (*domain.MigrationJob, error) {
	index := slices.IndexFunc(data.MigrationJobs, func(item domain.MigrationJob) bool { return item.ID == id })
	if index < 0 {
		return nil, errNotFound
	}
	return &data.MigrationJobs[index], nil
}

func publicMigration(job domain.MigrationJob) domain.MigrationJob { job.Bundle = nil; return job }

func migrationReadFailed(w http.ResponseWriter, data domain.Bootstrap, err error) bool {
	failed := err != nil || data.Workspace.ID == ""
	if failed && !writeStoreReadUnavailable(w, err) {
		writeError(w, http.StatusInternalServerError, "Could not read migration data")
	}
	return failed
}

// Invitations and remote changes may already be committed. Keep their IDs in the response.
func writeMigrationResult(w http.ResponseWriter, job domain.MigrationJob, status int, err error) {
	if err != nil {
		// Older settings pages display only the first ten warnings.
		job.Errors = append([]string{"Could not confirm saved mappings. Keep this result and check the destination before repeating any changes."}, job.Errors...)
		status = http.StatusMultiStatus
	}
	writeJSON(w, status, publicMigration(job))
}

func (s *server) listMigrations(w http.ResponseWriter, r *http.Request) {
	data := s.workspaceData(r)
	result := make([]domain.MigrationJob, 0, len(data.MigrationJobs))
	for _, job := range data.MigrationJobs {
		if s.authDisabled || job.UserID == data.Viewer.ID {
			result = append(result, publicMigration(job))
		}
	}
	writeArrayPage(w, r, result)
}

func (s *server) getMigration(w http.ResponseWriter, r *http.Request) {
	data := s.workspaceData(r)
	job, err := migrationByID(&data, r.PathValue("id"))
	if err != nil || (!s.authDisabled && job.UserID != data.Viewer.ID) {
		writeError(w, http.StatusNotFound, "migration not found")
		return
	}
	writeJSON(w, http.StatusOK, publicMigration(*job))
}

func (s *server) downloadMigrationManifest(w http.ResponseWriter, r *http.Request) {
	data := s.workspaceData(r)
	job, err := migrationByID(&data, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "migration not found")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", job.ID+"-manifest.json"))
	_ = json.NewEncoder(w).Encode(map[string]any{"version": 1, "migration": publicMigration(*job), "limitations": map[string]string{"identifier": "Target workspaces assign their own human-readable issue identifiers; sourceId is retained in mappings and metadata comments.", "updatedAt": "Linear public API does not accept updatedAt; the original value is retained in the metadata comment.", "startedAt": "Linear public API does not accept startedAt; the original value is retained in the metadata comment.", "sla": "Linear internal SLA timestamps are retained as import metadata when the target API rejects them."}})
}

const migrationSizeAdvice = "Export a smaller, self-contained bundle and upload it again."

func (s *server) previewMigration(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(128 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid migration bundle")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "migration bundle is required")
		return
	}
	defer file.Close()
	if header.Size > 128<<20 {
		writeAPIError(w, http.StatusRequestEntityTooLarge, apiErrorInvalidInput, "Upload a self-contained bundle of 128 MiB or less.")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(file, 128<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read migration bundle")
		return
	}
	var bundle domain.MigrationBundle
	if json.Unmarshal(raw, &bundle) != nil || bundle.Workspace.ID == "" {
		writeError(w, http.StatusBadRequest, "unsupported migration bundle")
		return
	}
	if bundle.Version == 0 {
		bundle.Version = 1
	}
	if bundle.Source == "" {
		bundle.Source = "flow"
	}
	if bundle.ExportedAt.IsZero() {
		bundle.ExportedAt = time.Now().UTC()
	}
	normalizedRaw, _ := json.Marshal(bundle)
	data, err := s.workspaceDataWithError(r)
	if migrationReadFailed(w, data, err) {
		markCreateReceiptRefused(w)
		return
	}
	now := time.Now().UTC()
	job := domain.MigrationJob{ID: idgen.New("migration_"), UserID: data.Viewer.ID, Filename: header.Filename, Source: bundle.Source, Target: "flow", Status: "mapping", Phase: "review", Counts: migrationCounts(bundle), Mappings: buildMigrationMappings(bundle, data), Errors: []string{}, Bundle: normalizedRaw, CreatedAt: now, UpdatedAt: now}
	err = s.store.MutateWorkspaceWithAggregate(r.Context(), workspaceKey(r), "migration.previewed", map[string]any{"filename": header.Filename, "source": bundle.Source}, func(next *domain.Bootstrap) (string, error) {
		next.MigrationJobs = append([]domain.MigrationJob{job}, next.MigrationJobs...)
		appendAudit(next, "previewed", "migration", job.ID, migrationCountsMetadata(job.Counts))
		return job.ID, nil
	})
	respondBudgetedMutation(w, err, http.StatusCreated, publicMigration(job), migrationSizeAdvice)
}

func migrationCounts(bundle domain.MigrationBundle) map[string]int {
	comments, relations, attachments := 0, 0, 0
	projectUpdates, initiativeUpdates := 0, 0
	for _, values := range bundle.Comments {
		comments += len(values)
	}
	for _, values := range bundle.ProjectUpdates {
		projectUpdates += len(values)
	}
	for _, values := range bundle.InitiativeUpdates {
		initiativeUpdates += len(values)
	}
	for _, issue := range bundle.Issues {
		relations += len(issue.Relations)
		attachments += len(issue.Attachments)
	}
	return map[string]int{"users": len(bundle.Users), "teams": len(bundle.Teams), "projects": len(bundle.Projects), "projectUpdates": projectUpdates, "cycles": len(bundle.Cycles), "initiatives": len(bundle.Initiatives), "initiativeUpdates": initiativeUpdates, "issues": len(bundle.Issues), "comments": comments, "attachments": attachments, "relations": relations, "releases": len(bundle.Releases), "customers": len(bundle.Customers), "customerRequests": len(bundle.CustomerRequests), "slaRules": len(bundle.SLARules)}
}

func migrationMapping(entityType, sourceID, sourceName, targetID, targetName, action string) domain.MigrationEntityMapping {
	return domain.MigrationEntityMapping{ID: idgen.New("migration_mapping_"), EntityType: entityType, SourceID: sourceID, SourceName: sourceName, TargetID: targetID, TargetName: targetName, Action: action, Status: "pending", Metadata: map[string]any{}}
}

func buildMigrationMappings(bundle domain.MigrationBundle, target domain.Bootstrap) []domain.MigrationEntityMapping {
	result := []domain.MigrationEntityMapping{}
	for _, user := range bundle.Users {
		index := slices.IndexFunc(target.Users, func(item domain.User) bool {
			return user.Email != "" && strings.EqualFold(item.Email, user.Email) || strings.EqualFold(item.DisplayName, user.DisplayName)
		})
		if index >= 0 {
			result = append(result, migrationMapping("user", user.ID, user.DisplayName, target.Users[index].ID, target.Users[index].DisplayName, "map"))
		} else {
			result = append(result, migrationMapping("user", user.ID, user.DisplayName, "", "", "review"))
		}
	}
	for _, team := range bundle.Teams {
		index := slices.IndexFunc(target.Teams, func(item domain.Team) bool {
			return strings.EqualFold(item.Key, team.Key) || strings.EqualFold(item.Name, team.Name)
		})
		if index >= 0 {
			result = append(result, migrationMapping("team", team.ID, team.Name, target.Teams[index].ID, target.Teams[index].Name, "map"))
		} else {
			result = append(result, migrationMapping("team", team.ID, team.Name, "", "", "create"))
		}
	}
	for _, project := range bundle.Projects {
		index := slices.IndexFunc(target.Projects, func(item domain.Project) bool { return strings.EqualFold(item.Name, project.Name) })
		if index >= 0 {
			result = append(result, migrationMapping("project", project.ID, project.Name, target.Projects[index].ID, target.Projects[index].Name, "map"))
		} else {
			result = append(result, migrationMapping("project", project.ID, project.Name, "", "", "create"))
		}
	}
	for _, item := range bundle.Cycles {
		result = append(result, migrationMapping("cycle", item.ID, item.Name, "", "", "create"))
	}
	for _, item := range bundle.Initiatives {
		result = append(result, migrationMapping("initiative", item.ID, item.Name, "", "", "create"))
	}
	for _, item := range bundle.Releases {
		result = append(result, migrationMapping("release", item.ID, item.Name, "", "", "create"))
	}
	for _, item := range bundle.Customers {
		result = append(result, migrationMapping("customer", item.ID, item.Name, "", "", "create"))
	}
	return result
}

func (s *server) updateMigrationMappings(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Mappings     []domain.MigrationEntityMapping `json:"mappings"`
		Target       string                          `json:"target"`
		TargetTeamID string                          `json:"targetTeamId"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var updated domain.MigrationJob
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "migration.mappings_updated", id, input, func(data *domain.Bootstrap) error {
		job, err := migrationByID(data, id)
		if err != nil {
			return err
		}
		if job.Status != "mapping" && job.Status != "failed" {
			return errInvalid
		}
		// Mappings are edited in place, so compare against a snapshot.
		before := jsonSnapshot(job)
		for _, patch := range input.Mappings {
			index := slices.IndexFunc(job.Mappings, func(item domain.MigrationEntityMapping) bool {
				return item.EntityType == patch.EntityType && item.SourceID == patch.SourceID
			})
			if index < 0 {
				continue
			}
			if patch.TargetID != "" {
				job.Mappings[index].TargetID = patch.TargetID
				job.Mappings[index].TargetName = patch.TargetName
			}
			if slices.Contains([]string{"map", "create", "invite", "skip", "metadata"}, patch.Action) {
				job.Mappings[index].Action = patch.Action
			}
			job.Mappings[index].Error = ""
			job.Mappings[index].Status = "pending"
		}
		if input.Target != "" {
			if input.Target == "linear" && job.Target != "linear" {
				for index := range job.Mappings {
					if slices.Contains([]string{"user", "team", "project"}, job.Mappings[index].EntityType) {
						job.Mappings[index].TargetID = ""
						job.Mappings[index].TargetName = ""
						if job.Mappings[index].EntityType == "user" {
							job.Mappings[index].Action = "review"
						} else {
							job.Mappings[index].Action = "create"
						}
					}
				}
			}
			job.Target = input.Target
		}
		if input.TargetTeamID != "" {
			job.TargetTeamID = input.TargetTeamID
		}
		if unchangedJSON(before, job) {
			updated = *job
			return store.ErrNoMutation
		}
		job.UpdatedAt = time.Now().UTC()
		updated = *job
		return nil
	})
	respondMutation(w, err, http.StatusOK, publicMigration(updated))
}

func (s *server) inviteMigrationUsers(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	data, readErr := s.workspaceDataWithError(r)
	if migrationReadFailed(w, data, readErr) {
		return
	}
	job, err := migrationByID(&data, id)
	if err != nil {
		writeError(w, http.StatusNotFound, "migration not found")
		return
	}
	var bundle domain.MigrationBundle
	if json.Unmarshal(job.Bundle, &bundle) != nil {
		writeError(w, http.StatusBadRequest, "migration bundle is unavailable")
		return
	}
	sourceUsers := map[string]domain.User{}
	for _, user := range bundle.Users {
		sourceUsers[user.ID] = user
	}
	teamIDs := []string{}
	if job.TargetTeamID != "" {
		teamIDs = []string{job.TargetTeamID}
	} else if len(data.Teams) > 0 {
		teamIDs = []string{data.Teams[0].ID}
	}
	updatedMappings := []domain.MigrationEntityMapping{}
	for i, mapping := range job.Mappings {
		if mapping.EntityType != "user" || mapping.Action != "invite" || mapping.Status == "invited" {
			continue
		}
		source := sourceUsers[mapping.SourceID]
		if strings.TrimSpace(source.Email) == "" {
			mapping.Status = "failed"
			mapping.Error = "source user has no email"
			job.Mappings[i] = mapping
			updatedMappings = append(updatedMappings, mapping)
			continue
		}
		invitation, inviteErr := s.store.Invite(r.Context(), data.Workspace.ID, data.Viewer.ID, source.Email, "member", teamIDs)
		if inviteErr != nil {
			mapping.Status = "failed"
			mapping.Error = inviteErr.Error()
		} else {
			mapping.TargetID = invitation.ID
			mapping.TargetName = invitation.Email
			mapping.Status = "invited"
			if s.mailer != nil {
				if mailErr := s.mailer.sendInvitation(requestMailContext(r), invitation.Email, data.Workspace.Name, data.Viewer, invitation.Token); mailErr != nil {
					mapping.Error = store.DeliveryErrorText("invitation created but email failed: "+mailErr.Error(), 512)
				}
			}
		}
		job.Mappings[i] = mapping
		updatedMappings = append(updatedMappings, mapping)
	}
	if len(updatedMappings) > 0 {
		err = s.store.MutateWorkspace(r.Context(), workspaceKey(r), "migration.users_invited", id, nil, func(next *domain.Bootstrap) error {
			current, findErr := migrationByID(next, id)
			if findErr != nil {
				return findErr
			}
			for _, patch := range updatedMappings {
				index := slices.IndexFunc(current.Mappings, func(item domain.MigrationEntityMapping) bool {
					return item.EntityType == patch.EntityType && item.SourceID == patch.SourceID
				})
				if index >= 0 {
					current.Mappings[index] = patch
				}
			}
			current.UpdatedAt = time.Now().UTC()
			*job = *current
			return nil
		})
	}
	writeMigrationResult(w, *job, http.StatusOK, err)
}

func (s *server) executeMigration(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Target       string `json:"target"`
		TargetTeamID string `json:"targetTeamId"`
		APIToken     string `json:"apiToken"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	data, readErr := s.workspaceDataWithError(r)
	if migrationReadFailed(w, data, readErr) {
		return
	}
	job, err := migrationByID(&data, id)
	if err != nil {
		writeError(w, http.StatusNotFound, "migration not found")
		return
	}
	if input.Target == "" {
		input.Target = job.Target
	}
	if input.Target == "linear" {
		s.executeLinearMigration(w, r, *job, input.TargetTeamID, input.APIToken)
		return
	}
	// Keep the caller's projected rows and memberships for unmapped issues.
	viewer := domain.Bootstrap{Viewer: data.Viewer, ViewerRole: data.ViewerRole, Teams: data.Teams, TeamMembers: data.TeamMembers}
	var updated domain.MigrationJob
	err = s.store.MutateWorkspace(r.Context(), workspaceKey(r), "migration.executed", id, map[string]any{"target": "flow"}, func(next *domain.Bootstrap) error {
		current, err := migrationByID(next, id)
		if err != nil {
			return err
		}
		if current.Status != "mapping" && current.Status != "failed" {
			return errInvalid
		}
		var bundle domain.MigrationBundle
		if json.Unmarshal(current.Bundle, &bundle) != nil {
			return errInvalid
		}
		current.Status, current.Phase, current.Progress = "running", "entities", 5
		target := input.TargetTeamID
		if !s.authDisabled && target == "" && migrationNeedsIssueTeam(current, bundle) {
			// A key may omit an ancestor from the directory. Evaluate the
			// content boundary against the full team graph before filtering.
			policy := viewer
			policy.Teams, policy.TeamSettings = next.Teams, next.TeamSettings
			store.OmitAdminPrivateTeamsFromDirectory(&policy)
			rows := teamSet(viewer)
			for _, team := range policy.Teams {
				if rows[team.ID] && team.ArchivedAt == nil && team.RetiredAt == nil {
					target = team.ID
					break
				}
			}
			if target == "" {
				return errIssueTeamRequired
			}
		}
		if err := applyFlowMigration(next, current, bundle, target); err != nil {
			current.Status = "failed"
			migrationErrorSummary(current, err)
			return err
		}
		now := time.Now().UTC()
		current.Status, current.Phase, current.Progress, current.CompletedAt, current.UpdatedAt = "completed", "complete", 100, &now, now
		updated = *current
		appendAudit(next, "completed", "migration", id, migrationCountsMetadata(current.Counts))
		return nil
	})
	respondBudgetedMutation(w, err, http.StatusOK, publicMigration(updated), migrationSizeAdvice)
}

func migrationNeedsIssueTeam(job *domain.MigrationJob, bundle domain.MigrationBundle) bool {
	if len(bundle.Issues) == 0 {
		return false
	}
	mapped := make(map[string]bool, len(bundle.Teams))
	for _, team := range bundle.Teams {
		mapped[team.ID] = true
	}
	for _, mapping := range job.Mappings {
		if mapping.EntityType == "team" && mapping.Action == "map" && mapping.TargetID != "" {
			mapped[mapping.SourceID] = true
		}
	}
	return slices.ContainsFunc(bundle.Issues, func(issue domain.Issue) bool { return !mapped[issue.Team.ID] })
}

func migrationCountsMetadata(counts map[string]int) map[string]any {
	result := map[string]any{}
	for key, value := range counts {
		result[key] = value
	}
	return result
}

func migrationErrorSummary(job *domain.MigrationJob, err error) {
	job.Errors = append(job.Errors, err.Error())
	job.UpdatedAt = time.Now().UTC()
}

func completeMapping(job *domain.MigrationJob, entityType, sourceID, targetID, targetName string) {
	index := slices.IndexFunc(job.Mappings, func(item domain.MigrationEntityMapping) bool {
		return item.EntityType == entityType && item.SourceID == sourceID
	})
	if index < 0 {
		job.Mappings = append(job.Mappings, migrationMapping(entityType, sourceID, sourceID, targetID, targetName, "create"))
		index = len(job.Mappings) - 1
	}
	job.Mappings[index].TargetID = targetID
	job.Mappings[index].TargetName = targetName
	job.Mappings[index].Status = "completed"
}
func migrationID(kind string) string {
	return fmt.Sprintf("%s_migration_%s", kind, idgen.Stamp())
}

func applyFlowMigration(data *domain.Bootstrap, job *domain.MigrationJob, bundle domain.MigrationBundle, fallbackTeamID string) error {
	for _, mapping := range job.Mappings {
		if mapping.EntityType == "user" && mapping.Action == "review" {
			return fmt.Errorf("user %q still needs a mapping", mapping.SourceName)
		}
	}
	teamMap, userMap, stateMap, labelGroupMap, labelMap, projectMap, milestoneMap, cycleMap, initiativeMap, issueMap, customerMap, releaseMap, pipelineMap, slaRuleMap, issueSLAMap := map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}
	existingProjects, importedInitiatives := map[string]bool{}, map[string]bool{}
	for _, mapping := range job.Mappings {
		switch mapping.EntityType {
		case "user":
			if mapping.Action == "map" {
				userMap[mapping.SourceID] = mapping.TargetID
			}
		case "team":
			if mapping.Action == "map" {
				teamMap[mapping.SourceID] = mapping.TargetID
			}
		case "project":
			if mapping.Action == "map" {
				projectMap[mapping.SourceID] = mapping.TargetID
				existingProjects[mapping.TargetID] = true
			}
		}
	}
	if fallbackTeamID == "" && len(data.Teams) > 0 {
		fallbackTeamID = data.Teams[0].ID
	}
	for _, source := range bundle.Teams {
		if teamMap[source.ID] != "" {
			continue
		}
		oldID := source.ID
		id := migrationID("team")
		source.ID = id
		source.Key = uniqueMigratedTeamKey(data, source.Key)
		data.Teams = append(data.Teams, source)
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[id] = newTeamSettings(data, source, domain.CurrentCreationDefaults().Team)
		teamMap[oldID] = id
		completeMapping(job, "team", oldID, id, source.Name)
	}
	for _, source := range bundle.States {
		targetTeamID := mapOne(source.TeamID, teamMap, fallbackTeamID)
		index := slices.IndexFunc(data.States, func(item domain.WorkflowState) bool {
			return strings.EqualFold(item.Name, source.Name) && (item.TeamID == targetTeamID || item.TeamID == "")
		})
		if index >= 0 {
			stateMap[source.ID] = data.States[index].ID
			completeMapping(job, "state", source.ID, data.States[index].ID, data.States[index].Name)
			if mapping := findMigrationMapping(job, "state", source.ID); mapping != nil {
				mapping.Action = "map"
			}
			continue
		}
		oldID := source.ID
		source.ID = migrationID("state")
		source.TeamID = targetTeamID
		source.Default = false
		source.Reserved = false
		data.States = append(data.States, source)
		stateMap[oldID] = source.ID
		completeMapping(job, "state", oldID, source.ID, source.Name)
	}
	for _, source := range bundle.LabelGroups {
		index := slices.IndexFunc(data.LabelGroups, func(item domain.LabelGroup) bool {
			return item.ResourceType == source.ResourceType && strings.EqualFold(item.Name, source.Name)
		})
		if index >= 0 {
			labelGroupMap[source.ID] = data.LabelGroups[index].ID
			completeMapping(job, "labelGroup", source.ID, data.LabelGroups[index].ID, data.LabelGroups[index].Name)
			if mapping := findMigrationMapping(job, "labelGroup", source.ID); mapping != nil {
				mapping.Action = "map"
			}
			continue
		}
		oldID := source.ID
		source.ID = migrationID("label_group")
		source.Scope = fallbackTeamID
		data.LabelGroups = append(data.LabelGroups, source)
		labelGroupMap[oldID] = source.ID
		completeMapping(job, "labelGroup", oldID, source.ID, source.Name)
	}
	for _, source := range bundle.Labels {
		index := slices.IndexFunc(data.Labels, func(item domain.IssueLabel) bool {
			return item.ResourceType == source.ResourceType && strings.EqualFold(item.Name, source.Name)
		})
		if index >= 0 {
			labelMap[source.ID] = data.Labels[index].ID
			completeMapping(job, "label", source.ID, data.Labels[index].ID, data.Labels[index].Name)
			if mapping := findMigrationMapping(job, "label", source.ID); mapping != nil {
				mapping.Action = "map"
			}
			continue
		}
		oldID := source.ID
		source.ID = migrationID("label")
		source.Scope = fallbackTeamID
		source.GroupID = labelGroupMap[source.GroupID]
		source.CreatorID = data.Viewer.ID
		data.Labels = append(data.Labels, source)
		labelMap[oldID] = source.ID
		completeMapping(job, "label", oldID, source.ID, source.Name)
	}
	// Resolve parents within each discussion, including replies listed before the root.
	importComments := func(comments []domain.Comment, recordMappings bool) {
		ids := make(map[string]string, len(comments))
		for i := range comments {
			oldID := comments[i].ID
			comments[i].ID = migrationID("comment")
			comments[i].User = data.Viewer
			ids[oldID] = comments[i].ID
			if recordMappings {
				completeMapping(job, "comment", oldID, comments[i].ID, comments[i].Body)
			}
		}
		for i := range comments {
			if parent := comments[i].ParentID; parent != nil {
				comments[i].ParentID = optionalString(ids[*parent])
			}
		}
	}
	for _, source := range bundle.Projects {
		if projectMap[source.ID] != "" {
			continue
		}
		oldID := source.ID
		source.ID = migrationID("project")
		source.SlugID, source.PreviousSlugIDs = domain.SlugWithSuffix(source.Name, domain.NewSlugSuffix()), nil
		source.TeamIDs = mapIDs(source.TeamIDs, teamMap, fallbackTeamID)
		source.LabelIDs = mapIDs(source.LabelIDs, labelMap, "")
		source.MemberIDs = mapIDs(source.MemberIDs, userMap, "")
		if source.Lead != nil {
			if id := userMap[source.Lead.ID]; id != "" {
				source.Lead = userByID(data, id)
			} else {
				source.Lead = nil
			}
		}
		for i := range source.Milestones {
			oldMilestoneID := source.Milestones[i].ID
			source.Milestones[i].ID = migrationID("milestone")
			source.Milestones[i].ProjectID = source.ID
			milestoneMap[oldMilestoneID] = source.Milestones[i].ID
			completeMapping(job, "milestone", oldMilestoneID, source.Milestones[i].ID, source.Milestones[i].Name)
		}
		importComments(source.Comments, false)
		data.Projects = append(data.Projects, source)
		projectMap[oldID] = source.ID
		completeMapping(job, "project", oldID, source.ID, source.Name)
	}
	for sourceID, updates := range bundle.ProjectUpdates {
		targetID := projectMap[sourceID]
		if targetID == "" {
			continue
		}
		for i := range updates {
			updates[i].ID = migrationID("project_update")
			updates[i].ProjectID = targetID
			updates[i].User = data.Viewer
			importComments(updates[i].Comments, false)
			for j := range updates[i].Attachments {
				updates[i].Attachments[j].ID = migrationID("attachment")
				updates[i].Attachments[j].Creator = data.Viewer
			}
		}
		data.ProjectUpdates[targetID] = append(data.ProjectUpdates[targetID], updates...)
		sortProjectUpdates(data.ProjectUpdates[targetID])
	}
	for _, source := range bundle.Cycles {
		oldID := source.ID
		source.ID = migrationID("cycle")
		source.TeamID = mapOne(source.TeamID, teamMap, fallbackTeamID)
		data.Cycles = append(data.Cycles, source)
		cycleMap[oldID] = source.ID
		completeMapping(job, "cycle", oldID, source.ID, source.Name)
	}
	firstInitiative := len(data.Initiatives)
	for _, source := range bundle.Initiatives {
		oldID := source.ID
		source.ID = migrationID("initiative")
		source.SlugID, source.PreviousSlugIDs = domain.SlugWithSuffix(source.Name, domain.NewSlugSuffix()), nil
		source.ProjectIDs = mapIDs(source.ProjectIDs, projectMap, "")
		source.ParentInitiativeIDs = []string{}
		source.LeadTeamID = mapOne(source.LeadTeamID, teamMap, "")
		source.ContributingTeamIDs = mapIDs(source.ContributingTeamIDs, teamMap, "")
		source.LabelIDs = mapIDs(source.LabelIDs, labelMap, "")
		source.Creator = data.Viewer
		importComments(source.Comments, false)
		data.Initiatives = append(data.Initiatives, source)
		initiativeMap[oldID] = source.ID
		importedInitiatives[source.ID] = true
		completeMapping(job, "initiative", oldID, source.ID, source.Name)
	}
	// A parent can come after its child in the bundle.
	for i, source := range bundle.Initiatives {
		parents := mapIDs(source.ParentInitiativeIDs, initiativeMap, "")
		if len(parents) == 0 {
			continue
		}
		input := domain.InitiativeMutationInput{ParentInitiativeIDs: &parents}
		if err := applyInitiativeUpdate(data, &data.Initiatives[firstInitiative+i], input); err != nil {
			return err
		}
	}
	for sourceID, updates := range bundle.InitiativeUpdates {
		targetID := initiativeMap[sourceID]
		if targetID == "" {
			continue
		}
		for i := range updates {
			updates[i].ID = migrationID("initiative_update")
			updates[i].InitiativeID = targetID
			updates[i].User = data.Viewer
			importComments(updates[i].Comments, false)
			for j := range updates[i].Attachments {
				updates[i].Attachments[j].ID = migrationID("attachment")
				updates[i].Attachments[j].Creator = data.Viewer
			}
		}
		data.InitiativeUpdates[targetID] = append(data.InitiativeUpdates[targetID], updates...)
		sortInitiativeUpdates(data.InitiativeUpdates[targetID])
	}
	for _, source := range bundle.Projects {
		if targetID := projectMap[source.ID]; targetID != "" {
			if index := slices.IndexFunc(data.Projects, func(item domain.Project) bool { return item.ID == targetID }); index >= 0 {
				// An existing project the source was mapped to keeps its links.
				links := []string{}
				if existingProjects[targetID] {
					links = append(links, data.Projects[index].Initiatives...)
				}
				for _, id := range mapIDs(source.Initiatives, initiativeMap, "") {
					links = appendUnique(links, id)
				}
				data.Projects[index].Initiatives = links
			}
		}
	}
	// The source can name a link on either record. An imported initiative is
	// always new, so no removal can be undone here: complete both records.
	store.CompleteInitiativeLinks(data, 0, func(_, initiativeID string) bool { return importedInitiatives[initiativeID] })
	for _, initiative := range data.Initiatives {
		if importedInitiatives[initiative.ID] {
			syncInitiativeProjects(data, initiative.ID, nil, initiative.ProjectIDs)
		}
	}
	for _, source := range bundle.Customers {
		oldID := source.ID
		source.ID = migrationID("customer")
		source.OwnerID = mapOne(source.OwnerID, userMap, "")
		data.Customers = append(data.Customers, source)
		customerMap[oldID] = source.ID
		completeMapping(job, "customer", oldID, source.ID, source.Name)
	}
	for _, source := range bundle.ReleasePipelines {
		oldID := source.ID
		source.ID = migrationID("release_pipeline")
		source.TeamIDs = mapIDs(source.TeamIDs, teamMap, fallbackTeamID)
		data.ReleasePipelines = append(data.ReleasePipelines, source)
		pipelineMap[oldID] = source.ID
		completeMapping(job, "releasePipeline", oldID, source.ID, source.Name)
	}
	for _, source := range bundle.Releases {
		oldID := source.ID
		source.ID = migrationID("release")
		source.PipelineID = mapOne(source.PipelineID, pipelineMap, "")
		source.ProjectIDs = mapIDs(source.ProjectIDs, projectMap, "")
		source.IssueIDs = []string{}
		source.Creator = data.Viewer
		data.Releases = append(data.Releases, source)
		releaseMap[oldID] = source.ID
		completeMapping(job, "release", oldID, source.ID, source.Name)
	}
	nextNumber := nextIssueNumber(data.Issues)
	for _, source := range bundle.Issues {
		oldID := source.ID
		if err := checkIssueTitle(source.Title); err != nil {
			return fmt.Errorf("%w (issue %.64q)", err, oldID)
		}
		if len("migration:"+job.ID+":"+oldID) > 191 {
			return fmt.Errorf("%w: issue id %.64q is longer than %d bytes", errInvalid, oldID, 191-len("migration:"+job.ID+":"))
		}
		source.ID = migrationID("issue")
		source.Team = teamForMigration(data, mapOne(source.Team.ID, teamMap, fallbackTeamID))
		source.Number = nextNumber
		source.Identifier = fmt.Sprintf("%s-%d", source.Team.Key, nextNumber)
		nextNumber++
		if id := stateMap[source.State.ID]; id != "" {
			if index := slices.IndexFunc(data.States, func(item domain.WorkflowState) bool { return item.ID == id }); index >= 0 {
				source.State = data.States[index]
			}
		}
		mappedLabels := []domain.IssueLabel{}
		for _, label := range source.Labels {
			if id := labelMap[label.ID]; id != "" {
				if index := slices.IndexFunc(data.Labels, func(item domain.IssueLabel) bool { return item.ID == id }); index >= 0 {
					mappedLabels = append(mappedLabels, data.Labels[index])
				}
			}
		}
		source.Labels = mappedLabels
		source.Creator = data.Viewer
		if source.Assignee != nil {
			source.Assignee = userByID(data, userMap[source.Assignee.ID])
		}
		if source.Project != nil {
			if id := projectMap[source.Project.ID]; id != "" {
				if p, err := fullProjectByID(data, id); err == nil {
					source.Project = &domain.ProjectSummary{ID: p.ID, Name: p.Name, Icon: p.Icon, Color: p.Color}
				}
			} else {
				source.Project = nil
			}
		}
		if source.CycleID != nil {
			if id := cycleMap[*source.CycleID]; id != "" {
				source.CycleID = &id
			} else {
				source.CycleID = nil
			}
		}
		if source.ProjectMilestoneID != nil {
			if id := milestoneMap[*source.ProjectMilestoneID]; id != "" {
				source.ProjectMilestoneID = &id
			} else {
				source.ProjectMilestoneID = nil
			}
		}
		source.ParentID = nil
		source.SubIssueIDs = []string{}
		source.Relations = []domain.IssueRelation{}
		for attachmentIndex := range source.Attachments {
			source.Attachments[attachmentIndex].ID = migrationID("attachment")
			source.Attachments[attachmentIndex].IssueID = source.ID
			source.Attachments[attachmentIndex].Creator = data.Viewer
		}
		source.SubscriberIDs = mapIDs(source.SubscriberIDs, userMap, data.Viewer.ID)
		source.ExternalSource = "migration:" + job.ID + ":" + oldID
		data.Issues = append(data.Issues, source)
		issueMap[oldID] = source.ID
		completeMapping(job, "issue", oldID, source.ID, source.Identifier)
	}
	for _, source := range bundle.Issues {
		targetID := issueMap[source.ID]
		index := slices.IndexFunc(data.Issues, func(item domain.Issue) bool { return item.ID == targetID })
		if index < 0 {
			continue
		}
		if source.ParentID != nil {
			if id := issueMap[*source.ParentID]; id != "" {
				data.Issues[index].ParentID = &id
			}
		}
		for _, relation := range source.Relations {
			if related := issueMap[relation.RelatedIssueID]; related != "" {
				relation.ID = migrationID("relation")
				relation.IssueID = targetID
				relation.RelatedIssueID = related
				data.Issues[index].Relations = append(data.Issues[index].Relations, relation)
			}
		}
		if comments := bundle.Comments[source.ID]; len(comments) > 0 {
			importComments(comments, true)
			data.Comments[targetID] = append(data.Comments[targetID], comments...)
		}
		if events := bundle.Activities[source.ID]; len(events) > 0 {
			for eventIndex := range events {
				events[eventIndex].ID = migrationID("activity")
				events[eventIndex].Actor = data.Viewer
			}
			data.Activities[targetID] = append(data.Activities[targetID], events...)
		}
	}
	for _, source := range bundle.Releases {
		if index := slices.IndexFunc(data.Releases, func(item domain.Release) bool { return item.ID == releaseMap[source.ID] }); index >= 0 {
			data.Releases[index].IssueIDs = mapIDs(source.IssueIDs, issueMap, "")
		}
	}
	for _, source := range bundle.CustomerRequests {
		oldID := source.ID
		source.ID = migrationID("customer_request")
		source.CustomerID = customerMap[source.CustomerID]
		source.IssueID = issueMap[source.IssueID]
		source.ProjectID = projectMap[source.ProjectID]
		data.CustomerRequests = append(data.CustomerRequests, source)
		completeMapping(job, "customerRequest", oldID, source.ID, source.Body)
	}
	for _, source := range bundle.SLARules {
		oldID := source.ID
		source.ID = migrationID("sla_rule")
		source.TeamIDs = mapIDs(source.TeamIDs, teamMap, fallbackTeamID)
		data.SLARules = append(data.SLARules, source)
		slaRuleMap[oldID] = source.ID
		completeMapping(job, "slaRule", oldID, source.ID, source.Name)
	}
	for _, source := range bundle.IssueSLAs {
		if id := issueMap[source.IssueID]; id != "" {
			oldID := source.ID
			source.ID = migrationID("issue_sla")
			source.IssueID = id
			source.RuleID = mapOne(source.RuleID, slaRuleMap, "")
			data.IssueSLAs = append(data.IssueSLAs, source)
			issueSLAMap[oldID] = source.ID
			completeMapping(job, "issueSLA", oldID, source.ID, source.Status)
		}
	}
	for _, source := range bundle.SLAEvents {
		if id := issueMap[source.IssueID]; id != "" {
			oldID := source.ID
			source.ID = migrationID("sla_event")
			source.IssueID = id
			source.SLAID = issueSLAMap[source.SLAID]
			data.SLAEvents = append(data.SLAEvents, source)
			completeMapping(job, "slaEvent", oldID, source.ID, source.Type)
		}
	}
	for _, source := range bundle.Subscriptions {
		oldID := source.ID
		if source.ResourceType == "issue" {
			source.ResourceID = issueMap[source.ResourceID]
		} else if source.ResourceType == "project" {
			source.ResourceID = projectMap[source.ResourceID]
		}
		if source.ResourceID == "" {
			continue
		}
		source.ID = migrationID("subscription")
		source.UserID = mapOne(source.UserID, userMap, data.Viewer.ID)
		data.Subscriptions = append(data.Subscriptions, source)
		completeMapping(job, "subscription", oldID, source.ID, source.ResourceType)
	}
	job.Progress = 95
	job.Phase = "relations"
	return nil
}

func mapOne(id string, mapping map[string]string, fallback string) string {
	if value := mapping[id]; value != "" {
		return value
	}
	return fallback
}
func mapIDs(ids []string, mapping map[string]string, fallback string) []string {
	result := []string{}
	for _, id := range ids {
		if value := mapOne(id, mapping, fallback); value != "" && !slices.Contains(result, value) {
			result = append(result, value)
		}
	}
	return result
}
func teamForMigration(data *domain.Bootstrap, id string) domain.Team {
	for _, item := range data.Teams {
		if item.ID == id {
			return item
		}
	}
	if len(data.Teams) > 0 {
		return data.Teams[0]
	}
	return domain.Team{}
}
func uniqueMigratedTeamKey(data *domain.Bootstrap, key string) string {
	base := strings.ToUpper(strings.TrimSpace(key))
	if base == "" {
		base = "IMP"
	}
	if len(base) > 5 {
		base = base[:5]
	}
	candidate := base
	for suffix := 2; slices.ContainsFunc(data.Teams, func(item domain.Team) bool { return strings.EqualFold(item.Key, candidate) }); suffix++ {
		candidate = fmt.Sprintf("%s%d", base, suffix)
	}
	return candidate
}
func (s *server) rollbackMigration(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	snapshot, readErr := s.workspaceDataWithError(r)
	if migrationReadFailed(w, snapshot, readErr) {
		return
	}
	existing, findErr := migrationByID(&snapshot, id)
	if findErr != nil {
		writeError(w, http.StatusNotFound, "migration not found")
		return
	}
	if existing.Target == "linear" {
		var input struct {
			APIToken string `json:"apiToken"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		s.rollbackLinearMigration(w, r, *existing, input.APIToken)
		return
	}
	var updated domain.MigrationJob
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "migration.rolled_back", id, nil, func(data *domain.Bootstrap) error {
		job, err := migrationByID(data, id)
		if err != nil {
			return err
		}
		if job.Status != "completed" && job.Status != "failed" {
			return errInvalid
		}
		created := func(kind, id string) bool {
			return slices.ContainsFunc(job.Mappings, func(item domain.MigrationEntityMapping) bool {
				return item.EntityType == kind && item.TargetID == id && item.Action == "create" && item.Status == "completed"
			})
		}
		data.Issues = slices.DeleteFunc(data.Issues, func(item domain.Issue) bool { return created("issue", item.ID) })
		data.States = slices.DeleteFunc(data.States, func(item domain.WorkflowState) bool { return created("state", item.ID) })
		data.Labels = slices.DeleteFunc(data.Labels, func(item domain.IssueLabel) bool { return created("label", item.ID) })
		data.LabelGroups = slices.DeleteFunc(data.LabelGroups, func(item domain.LabelGroup) bool { return created("labelGroup", item.ID) })
		removeTarget := func(kind, id string, removed map[string]bool) bool {
			if !created(kind, id) {
				return false
			}
			removed[id] = true
			return true
		}
		removedProjects, removedCycles := map[string]bool{}, map[string]bool{}
		data.Projects = slices.DeleteFunc(data.Projects, func(item domain.Project) bool { return removeTarget("project", item.ID, removedProjects) })
		data.Cycles = slices.DeleteFunc(data.Cycles, func(item domain.Cycle) bool { return removeTarget("cycle", item.ID, removedCycles) })
		for i := range data.Issues {
			issue := &data.Issues[i]
			if issue.Project != nil && removedProjects[issue.Project.ID] {
				issue.Project, issue.ProjectMilestoneID = nil, nil
			}
			if issue.CycleID != nil && removedCycles[*issue.CycleID] {
				issue.CycleID = nil
			}
		}
		removedInitiatives := map[string]bool{}
		data.Initiatives = slices.DeleteFunc(data.Initiatives, func(item domain.Initiative) bool {
			return removeTarget("initiative", item.ID, removedInitiatives)
		})
		data.InitiativeRelations = slices.DeleteFunc(data.InitiativeRelations, func(link domain.InitiativeRelation) bool {
			return link.Type == "parent" && removedInitiatives[link.InitiativeID] && removedInitiatives[link.RelatedInitiativeID]
		})
		data.Releases = slices.DeleteFunc(data.Releases, func(item domain.Release) bool { return created("release", item.ID) })
		data.ReleasePipelines = slices.DeleteFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool { return created("releasePipeline", item.ID) })
		data.Customers = slices.DeleteFunc(data.Customers, func(item domain.Customer) bool { return created("customer", item.ID) })
		data.CustomerRequests = slices.DeleteFunc(data.CustomerRequests, func(item domain.CustomerRequest) bool { return created("customerRequest", item.ID) })
		data.SLARules = slices.DeleteFunc(data.SLARules, func(item domain.SLARule) bool { return created("slaRule", item.ID) })
		data.IssueSLAs = slices.DeleteFunc(data.IssueSLAs, func(item domain.IssueSLA) bool { return created("issueSLA", item.ID) })
		data.SLAEvents = slices.DeleteFunc(data.SLAEvents, func(item domain.SLAEvent) bool { return created("slaEvent", item.ID) })
		data.Subscriptions = slices.DeleteFunc(data.Subscriptions, func(item domain.Subscription) bool { return created("subscription", item.ID) })
		for projectID := range data.ProjectUpdates {
			if created("project", projectID) {
				delete(data.ProjectUpdates, projectID)
			}
		}
		for initiativeID := range data.InitiativeUpdates {
			if created("initiative", initiativeID) {
				delete(data.InitiativeUpdates, initiativeID)
			}
		}
		for targetID := range data.Comments {
			if created("issue", targetID) {
				delete(data.Comments, targetID)
			}
		}
		job.Status, job.Phase, job.Progress = "rolled_back", "complete", 100
		job.UpdatedAt = time.Now().UTC()
		updated = *job
		appendAudit(data, "rolled_back", "migration", id, nil)
		return nil
	})
	respondMutation(w, err, http.StatusOK, publicMigration(updated))
}

func (s *server) downloadMigrationBundle(w http.ResponseWriter, r *http.Request) {
	data, readErr := s.workspaceDataWithError(r)
	if migrationReadFailed(w, data, readErr) {
		return
	}
	s.filterCycleResources(r, &data)
	bundle := domain.MigrationBundle{Version: 1, Source: "flow", ExportedAt: time.Now().UTC(), Workspace: data.Workspace, Users: data.Users, Teams: data.Teams, States: data.States, Labels: data.Labels, LabelGroups: data.LabelGroups, Projects: data.Projects, ProjectUpdates: data.ProjectUpdates, Cycles: data.Cycles, Initiatives: data.Initiatives, InitiativeUpdates: data.InitiativeUpdates, Issues: data.Issues, Comments: data.Comments, Activities: data.Activities, Releases: data.Releases, ReleasePipelines: data.ReleasePipelines, Customers: data.Customers, CustomerRequests: data.CustomerRequests, SLARules: data.SLARules, IssueSLAs: data.IssueSLAs, SLAEvents: data.SLAEvents, Subscriptions: data.Subscriptions}
	s.recordAudit(r.Context(), data.Workspace.URLKey, newAuditEntry(requestActor(s, r), "downloaded", "migration_bundle", data.Workspace.ID, map[string]any{"issues": len(data.Issues), "users": len(data.Users)}))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", data.Workspace.URLKey+"-migration-bundle.json"))
	_ = json.NewEncoder(w).Encode(bundle)
}
