package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
)

var errPriorityNeedsInstall = errors.New("issue priority requires synchronous progress initialization")

// Only the point handler carries the policy epoch checked by the transaction.
// Comparing the whole input keeps new fields on the serialized path by default.
func (s *SQLiteStore) priorityPointWrite(ctx context.Context, workspace string, scope IssueMutationScope) bool {
	input, ok := scope.Payload.(domain.IssueUpdateInput)
	if !ok || input.Priority == nil || len(scope.RelatedIDs) != 0 || scope.IncludeFamily || scope.NewParentID != "" ||
		!s.BoundedMetadataEnabled() || !s.RecordJournalReady() || issueRenumbering(ctx) || ChatMutationKey(ctx) != "" {
		return false
	}
	read, _ := ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead)
	return read.HasPointPolicy() && read.pointPolicyNeutral && read.pointEpoch != "" && read.owner != nil &&
		read.owner.store == s && read.query.Workspace == workspace &&
		reflect.DeepEqual(input, domain.IssueUpdateInput{Title: input.Title, Priority: input.Priority, ExpectedVersion: input.ExpectedVersion})
}

// Take the policy and a retained source under the same installation barrier.
// No database call or traversal under mu. All selectors use this one source.
func (s *SQLiteStore) issuePointImage(ctx context.Context, workspace string, archive bool) (domain.Bootstrap, *metadataLogicalSource, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	data, found, err := s.storedWorkspaceForReadLocked(ctx, workspace)
	if err != nil {
		return domain.Bootstrap{}, nil, err
	}
	if !found {
		return domain.Bootstrap{}, nil, sql.ErrNoRows
	}
	src, err := s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	if err != nil {
		return domain.Bootstrap{}, nil, err
	}
	if archive {
		if src.behind.Load() || src.Stamp().revision < 0 || data.Workspace.ID == "" || src.Stamp().workspaceID != data.Workspace.ID {
			src.Release()
			return domain.Bootstrap{}, nil, errMutationCopyStale
		}
		return data, src, nil
	}
	read := ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead)
	if src.behind.Load() || data.Workspace.ID != read.pointStamp.workspaceID || src.Stamp().workspaceID != data.Workspace.ID {
		src.Release()
		return domain.Bootstrap{}, nil, errPriorityNeedsInstall
	}
	return data, src, nil
}

func (s *SQLiteStore) issueInputSource(ctx context.Context, workspace string, src *metadataLogicalSource) (*metadataLogicalSource, error) {
	if src == nil {
		return s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	}
	if err := src.Retain(); err != nil {
		return nil, err
	}
	return src, nil
}

type issuePriorityInputs struct {
	source  *metadataLogicalSource
	data    *domain.Bootstrap
	target  *domain.Issue
	recheck bool
}

// Automation settings can change without advancing the authorization epoch.
// For priority edits read both the epoch and the retained image's revision
// after locking the issue, before running any automation.
func (s *SQLiteStore) issuePointEpoch(ctx context.Context, tx *sqlTx, read *IssueWriteAuthorizationRead, priority *issuePriorityInputs) (string, error) {
	if priority == nil {
		return readAuthzEpoch(ctx, tx, read.pointStamp.workspaceID)
	}
	stamp, epoch, err := s.accessStampAndEpochFrom(ctx, tx, read.query.Workspace)
	if err == nil && stamp.workspaceID != read.pointStamp.workspaceID {
		return "", ErrAuthForbidden
	}
	priority.recheck = priority.source.behind.Load() || priority.source.Stamp() != stamp
	return epoch, err
}

// Cycle IDs and their team are covered by the policy epoch, but status
// is not. Include inactive cycles: one of them may now be current. Only
// use the retained key set when it fits a single batch and is certified.
func (p *issuePriorityInputs) cycleKeys(ctx context.Context, admitted copyStamp) ([]string, bool, error) {
	if p.source.Stamp().revision < admitted.revision || p.source.behind.Load() {
		return nil, false, nil
	}
	var ids []string
	index, _, _ := metadataLogicalField("cycles")
	err := p.source.fields[index].Children(ctx, func(_ reflect.Value, row metadataLogicalNode) error {
		team, err := issueHotField(ctx, row, "TeamID")
		if err != nil {
			return err
		}
		if match, err := team.StringEqual(ctx, p.target.Team.ID); err != nil || !match {
			return err
		}
		key, err := issueHotField(ctx, row, "ID")
		if err != nil {
			return err
		}
		if key.cost > 1024 || len(ids) == recordFenceBatch {
			return errMetadataAggregateStop
		}
		id, ok, err := metadataLogicalPlainString(ctx, key)
		if err != nil {
			return err
		}
		if !ok || !issueKeyUsable(RecordKey{"cycles", id}) {
			return errMetadataAggregateStop
		}
		ids = append(ids, id)
		return nil
	})
	if errors.Is(err, errMetadataAggregateStop) {
		return nil, false, nil
	}
	return ids, true, err
}

// The issue is locked. Compare just the inputs to its team's automation in
// one snapshot, without taking metadata locks after the issue lock.
func (s *SQLiteStore) checkPriorityInputs(ctx context.Context, tx *sqlTx, read *IssueWriteAuthorizationRead, p *issuePriorityInputs, priority int) error {
	issue := *p.target
	issue.Priority = priority
	team := issue.Team.ID
	settings := p.data.CycleSettings[team]
	cycle := issueUpdateReadsCurrentCycle(domain.IssueUpdateInput{}, issue, settings, false)
	flag := p.data.WorkspaceSettings.FeatureFlags["triage-intelligence"]
	triage := flag && issue.State.Type == "backlog" && issue.TriagedAt == nil
	sla, _ := p.data.Settings["sla"].(map[string]any)
	enabled := sla["enabled"] != false
	if !issueKeyUsable(RecordKey{"cycleSettings", team}) {
		return errMutationCopyStale
	}

	// Decode one capped row at a time. Keep only keys and rule decisions.
	_, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 4<<20)
	if err != nil {
		return err
	}
	defer release()
	// Match inlineMetadataFields. A missing or null value can take its
	// first record even when the manifest has no entry yet.
	shape := func(field, kind string) string {
		manifest := recordJournalIdentitySQL(s.dialect, s.jsonText("w.data", metadataCollectionsKey+"."+field))
		return "(" + s.jsonText("w.data", field) + " IS NULL OR " + manifest + "='" + kind + "')"
	}
	// Keep the point lookups independent and the arrays in collection order.
	// A separate header distinguishes empty collections from an inline field.
	header := "SELECT NULL AS field,0 AS collection_order,NULL AS record_key,0 AS row_size,NULL AS body FROM workspace_states w WHERE w.workspace_key=? AND w.workspace_id=?"
	args := []any{read.query.Workspace, read.pointStamp.workspaceID}
	size := metadataByteLength(s.dialect, "r.data")
	columns := "SELECT r.field,r.collection_order,r.record_key," + size + ",CASE WHEN " + size + "<=" + strconv.Itoa(MetadataRecordPageMaxBytes) + " THEN r.data END FROM workspace_metadata_records r WHERE r.workspace_key=? AND r.field='"
	var selects []string
	add := func(field, kind, condition string, values ...any) {
		header += " AND " + shape(field, kind)
		query := columns + field + "' AND " + condition
		if field == "cycles" {
			query = "SELECT * FROM (" + query + " ORDER BY r.collection_order,r.record_key LIMIT 1) current_cycle"
		}
		selects = append(selects, query)
		args = append(args, read.query.Workspace)
		args = append(args, values...)
	}
	point := func(field, id string) {
		key, values := bindBootstrapRecordKeys("r.record_key", []string{id}, s.dialect == "sqlite")
		add(field, "map", key, values...)
	}
	point("settings", "sla")
	point("workspaceSettings", "featureFlags")
	var deadlines prioritySLACheck
	if enabled {
		if err := deadlines.retain(p.data, issue); err != nil {
			return err
		}
		// Only retained agreements can change this edit's notice. Read them by
		// key instead of searching every agreement of the workspace.
		if len(deadlines.agreements) == 0 {
			header += " AND " + shape("issueSlas", "array")
		} else {
			keys, values := bindBootstrapRecordKeys("r.record_key", deadlines.agreementKeys(), s.dialect == "sqlite")
			add("issueSlas", "array", keys, values...)
		}
		scope := s.jsonText("r.data", "teamIds") + " IS NULL OR " + s.jsonArrayLength("r.data", "teamIds") + "=0 OR " + s.searchJSONArrayMember("r.data", "teamIds")
		values := []any{team}
		if len(deadlines.existing) != 0 {
			keys, ids := bindBootstrapRecordKeys("r.record_key", deadlines.existing, s.dialect == "sqlite")
			scope += " OR " + keys
			values = append(values, ids...)
		}
		add("slaRules", "array", "("+scope+")", values...)
	}
	if issue.CycleID == nil {
		point("cycleSettings", team)
	}
	if triage || deadlines.business {
		point("teamSettings", team)
	}
	if cycle {
		ids, known, err := p.cycleKeys(ctx, read.pointStamp)
		if err != nil {
			return err
		}
		if known && len(ids) == 0 {
			header += " AND " + shape("cycles", "array")
		} else {
			condition := recordJournalIdentitySQL(s.dialect, s.jsonText("r.data", "teamId")) + "=? AND " + recordJournalIdentitySQL(s.dialect, s.jsonText("r.data", "status")) + "='current'"
			values := []any{team}
			if known {
				keys, keysArgs := bindBootstrapRecordKeys("r.record_key", ids, s.dialect == "sqlite")
				condition += " AND " + keys
				values = append(values, keysArgs...)
			}
			add("cycles", "array", condition, values...)
		}
	}
	// Allow one header and one overflow sentinel in addition to the batch.
	query := "SELECT field,row_size,body FROM (" + header + " UNION ALL " + strings.Join(selects, " UNION ALL ") +
		") priority_inputs ORDER BY field,collection_order,record_key LIMIT " + strconv.Itoa(recordFenceBatch+2)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var found bool
	var count int
	var cycles, policy, current []byte
	var liveSLA struct {
		Enabled  *bool
		WorkWeek string
	}
	var flags struct {
		Triage bool `json:"triage-intelligence"`
	}
	for rows.Next() {
		var field sql.NullString
		var n int
		var raw []byte
		if err := rows.Scan(&field, &n, &raw); err != nil {
			return err
		}
		if !field.Valid {
			found = true
			continue
		}
		count++
		if count > recordFenceBatch || raw == nil || len(raw) != n {
			return errMutationCopyStale
		}
		switch field.String {
		case "cycleSettings":
			cycles = raw
		case "teamSettings":
			policy = raw
		case "cycles":
			current = raw
		case "settings":
			if json.Unmarshal(raw, &liveSLA) != nil {
				return errMutationCopyStale
			}
		case "workspaceSettings":
			if json.Unmarshal(raw, &flags) != nil {
				return errMutationCopyStale
			}
		case "issueSlas", "slaRules":
			if err := deadlines.compare(field.String, raw, issue); err != nil {
				return err
			}
		default:
			return errMutationCopyStale
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !found || len(deadlines.rules) != 0 || len(deadlines.agreements) != 0 || flag != flags.Triage ||
		enabled != (liveSLA.Enabled == nil || *liveSLA.Enabled) ||
		deadlines.business && (sla["workWeek"] == "sunThu") != (liveSLA.WorkWeek == "sunThu") {
		return errMutationCopyStale
	}
	if p.target.CycleID == nil {
		var live domain.CycleSettings
		if cycles != nil && json.Unmarshal(cycles, &live) != nil {
			return errMutationCopyStale
		}
		if live.Enabled != settings.Enabled || settings.Enabled && (p.target.State.Type == "started" && (live.AutoAddActive || live.AutoAddStarted) != (settings.AutoAddActive || settings.AutoAddStarted) ||
			p.target.State.Type == "completed" && live.AutoAddCompleted != settings.AutoAddCompleted ||
			p.target.DueDate != nil && live.AutoAddDueDate != settings.AutoAddDueDate) {
			return errMutationCopyStale
		}
	}
	if triage || deadlines.business {
		var live struct {
			TeamID        string `json:"teamId"`
			TriageEnabled bool   `json:"triageEnabled"`
			Timezone      string `json:"timezone"`
		}
		if policy != nil && json.Unmarshal(policy, &live) != nil {
			return errMutationCopyStale
		}
		if live.TeamID != "" && live.TeamID != team {
			return errMutationCopyStale
		}
		before := p.data.TeamSettings[team]
		if triage && (live.TeamID != "" && live.TriageEnabled) != (before.TeamID != "" && before.TriageEnabled) ||
			deadlines.business && priorityTimezone(live.Timezone) != priorityTimezone(before.Timezone) {
			return errMutationCopyStale
		}
	}
	if cycle {
		var live struct {
			ID, TeamID, Status string
			StartsAt, EndsAt   time.Time
		}
		if current != nil && (json.Unmarshal(current, &live) != nil || live.TeamID != team || live.Status != "current" || live.ID == "") {
			return errMutationCopyStale
		}
		for _, retained := range p.data.Cycles {
			if retained.TeamID != team || retained.Status != "current" {
				continue
			}
			if retained.ID != live.ID || settings.AutoAddDueDate && p.target.DueDate != nil &&
				(!live.StartsAt.Equal(retained.StartsAt) || !live.EndsAt.Equal(retained.EndsAt)) {
				return errMutationCopyStale
			}
			return nil
		}
		if current != nil {
			return errMutationCopyStale
		}
	}
	return nil
}

// A priority edit leaves progress contributions unchanged. An empty history
// still needs its first point. Schedule it before the callback or roll back
// and use the synchronous writer, never replay a callback for this fallback.
func (s *SQLiteStore) preparePriorityProgress(ctx context.Context, tx *sqlTx, workspace string, data *domain.Bootstrap, inputs *issueHotInputs) error {
	if inputs == nil {
		return nil
	}
	projects, err := inputs.progressProjects(ctx, data.Issues, data.Issues, data.TeamSettings, nil)
	if err != nil || len(projects) == 0 {
		return err
	}
	queued, err := s.deferIssueProgress(ctx, tx, workspace, projects, nil, nil)
	if err != nil {
		return err
	}
	if !queued {
		return errPriorityNeedsInstall
	}
	return nil
}

// The callback may also apply cycle automation or update SLA display fields.
// It cannot move, renumber or change the contribution of any issue.
func priorityPostimage(previous map[string]domain.Issue, issues []domain.Issue, id string, title *string) bool {
	if len(previous) != len(issues) {
		return false
	}
	found := false
	for i := range issues {
		issue := &issues[i]
		before, ok := previous[issue.ID]
		if !ok {
			return false
		}
		if issue.ID == id {
			if found {
				return false
			}
			found = true
			// A title edit has no effect on the project contribution. Accept
			// exactly the normalized request value on the locked target row.
			if title != nil {
				before.Title = *title
			}
			before.Priority, before.PriorityLabel = issue.Priority, issue.PriorityLabel
			before.UpdatedAt, before.CycleID = issue.UpdatedAt, issue.CycleID
			before.SLABreachesAt, before.SLAType = issue.SLABreachesAt, issue.SLAType
		}
		if !reflect.DeepEqual(&before, issue) {
			return false
		}
	}
	return found
}
