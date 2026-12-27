package store

import (
	"context"
	"encoding/json"
	"strings"

	"flow/api/internal/domain"
)

type ProjectUpdateReminderFlags struct {
	Missing bool
	Due     bool
	DueUnix string             // Empty for legacy reminders only, "unknown" for missing or mixed project dates.
	Covered map[[3]string]bool // Recipient, type (empty for dismissal), date (* for active legacy rows).
}

// ProjectReminderFlags reads a batch of scheduled projects at once. Older
// project notifications used an empty resource ID, so also check that bucket.
func (s *SQLiteStore) ProjectReminderFlags(ctx context.Context, data *domain.Bootstrap, projectIDs []string, pending map[[3]string]string, headers *AdvancedScheduleRead) (map[string]ProjectUpdateReminderFlags, error) {
	flags := make(map[string]ProjectUpdateReminderFlags, len(projectIDs))
	if len(projectIDs) == 0 {
		return flags, nil
	}
	for _, id := range projectIDs {
		flags[id] = ProjectUpdateReminderFlags{Covered: make(map[[3]string]bool)}
	}
	const batchSize = 128
	for ; len(projectIDs) > batchSize; projectIDs = projectIDs[batchSize:] {
		if _, err := s.projectReminderBatch(ctx, data, projectIDs[:batchSize], pending, nil, flags); err != nil {
			return nil, err
		}
	}
	resources := make([]string, 0, len(projectIDs)+1)
	resources = append(resources, projectIDs...)
	resources = append(resources, "")
	return s.projectReminderBatch(ctx, data, resources, pending, headers, flags)
}

func (s *SQLiteStore) projectReminderBatch(ctx context.Context, data *domain.Bootstrap, resources []string, pending map[[3]string]string, headers *AdvancedScheduleRead, flags map[string]ProjectUpdateReminderFlags) (map[string]ProjectUpdateReminderFlags, error) {
	clause, ids := bindList("resource_id", resources)
	status := map[bool]string{false: "status IN ('read','unread')", true: "status IN ('archived','deleted')"}[pending != nil]
	rows, err := s.db.QueryContext(ctx, `SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND `+clause+" AND "+status, append([]any{data.Workspace.URLKey}, ids...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var resource string
		var raw []byte
		var item domain.Notification
		if err := rows.Scan(&resource, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		current, selected := flags[item.ProjectID]
		if !selected || (resource != "" && resource != item.ProjectID) || item.ScheduleArchive && item.DeletedAt == nil ||
			(item.Type != "projectUpdateReminder" && item.Type != "projectUpdateDueReminder") {
			continue
		}
		stamp := item.GroupKey[strings.LastIndexByte(item.GroupKey, ':')+1:]
		if key := [3]string{item.ProjectID, item.RecipientID, stamp}; item.DeletedAt != nil || pending[key] == item.Type {
			current.Covered[[3]string{item.RecipientID, "", stamp}] = true
			delete(pending, key)
			continue
		}
		if pending != nil || item.ArchivedAt != nil {
			continue
		}
		current.Covered[[3]string{item.RecipientID, item.Type, stamp}] = true
		if resource == "" {
			current.Covered[[3]string{item.RecipientID, item.Type, "*"}] = true
			stamp = current.DueUnix
		} else if stamp == "" || current.DueUnix != "" && current.DueUnix != stamp {
			stamp = "unknown"
		}
		current.DueUnix = stamp
		current.Missing = current.Missing || item.Type == "projectUpdateReminder"
		current.Due = current.Due || item.Type == "projectUpdateDueReminder"
		flags[item.ProjectID] = current
	}
	if len(pending) > 0 && headers != nil {
		if err := portfolioReadFields(ctx, headers.owner, headers.owner.source, data, "users", "notificationPreferences", "members"); err != nil {
			return nil, err
		}
	}
	data.FormerMembers = s.formerMemberLookup(ctx, s.db, data)
	return flags, rows.Err()
}
