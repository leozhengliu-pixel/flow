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

// Cycle settings can change without advancing the authorization epoch.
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
func (s *SQLiteStore) checkPriorityInputs(ctx context.Context, tx *sqlTx, read *IssueWriteAuthorizationRead, p *issuePriorityInputs) error {
	team := p.target.Team.ID
	settings := p.data.CycleSettings[team]
	cycle := issueUpdateReadsCurrentCycle(domain.IssueUpdateInput{}, *p.target, settings, false)
	triage := p.target.State.Type == "backlog" && p.target.TriagedAt == nil && p.data.WorkspaceSettings.FeatureFlags["triage-intelligence"]
	sla, _ := p.data.Settings["sla"].(map[string]any)
	business := sla["enabled"] != false && slices.ContainsFunc(p.data.SLARules, func(rule domain.SLARule) bool {
		return rule.Enabled && !rule.Removes() && rule.BusinessHours && (len(rule.TeamIDs) == 0 || slices.Contains(rule.TeamIDs, team))
	})
	if p.target.CycleID != nil && !triage && !business {
		return nil
	}
	if !issueKeyUsable(RecordKey{"cycleSettings", team}) {
		return errMutationCopyStale
	}

	// Three capped rows, driver copies, key parameters and typed decoding.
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
	var columns []string
	var joins, order string
	var args, dest []any
	where := "w.workspace_key=? AND w.workspace_id=?"
	type inputRow struct {
		size sql.NullInt64
		raw  []byte
	}
	var cycles, policy, current inputRow
	point := func(alias, field string, ids []string, row *inputRow) {
		joins += " LEFT JOIN workspace_metadata_records " + alias + " ON " + alias + ".workspace_key=w.workspace_key AND " + alias + ".field='" + field + "'"
		if len(ids) > 0 {
			key, values := bindBootstrapRecordKeys(alias+".record_key", ids, s.dialect == "sqlite")
			joins += " AND " + key
			args = append(args, values...)
		}
		size := metadataByteLength(s.dialect, alias+".data")
		columns = append(columns, size, "CASE WHEN "+size+"<="+strconv.Itoa(MetadataRecordPageMaxBytes)+" THEN "+alias+".data END")
		dest = append(dest, &row.size, &row.raw)
	}
	if p.target.CycleID == nil {
		point("cs", "cycleSettings", []string{team}, &cycles)
		where += " AND " + shape("cycleSettings", "map")
	}
	if triage || business {
		point("ts", "teamSettings", []string{team}, &policy)
		where += " AND " + shape("teamSettings", "map")
	}
	if cycle {
		ids, known, err := p.cycleKeys(ctx, read.pointStamp)
		if err != nil {
			return err
		}
		where += " AND " + shape("cycles", "array")
		if !known || len(ids) > 0 {
			// Without a complete key list use the row writer's team/status
			// selector. Only the first matching cycle reaches the callback.
			point("c", "cycles", ids, &current)
			joins += " AND " + recordJournalIdentitySQL(s.dialect, s.jsonText("c.data", "teamId")) + "=? AND " + recordJournalIdentitySQL(s.dialect, s.jsonText("c.data", "status")) + "='current'"
			args = append(args, team)
			order = " ORDER BY c.collection_order,c.record_key"
		}
	}
	query := "SELECT " + strings.Join(columns, ",") + " FROM workspace_states w" + joins + " WHERE " + where + order + " LIMIT 1"
	err = tx.QueryRowContext(ctx, query, append(args, read.query.Workspace, read.pointStamp.workspaceID)...).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return errMutationCopyStale
	}
	if err != nil {
		return err
	}
	for _, row := range []*inputRow{&cycles, &policy, &current} {
		if row.size.Valid && (row.raw == nil || int64(len(row.raw)) != row.size.Int64) {
			return errMutationCopyStale
		}
	}
	if p.target.CycleID == nil {
		var live domain.CycleSettings
		if cycles.raw != nil && json.Unmarshal(cycles.raw, &live) != nil {
			return errMutationCopyStale
		}
		if live.Enabled != settings.Enabled || settings.Enabled && (p.target.State.Type == "started" && (live.AutoAddActive || live.AutoAddStarted) != (settings.AutoAddActive || settings.AutoAddStarted) ||
			p.target.State.Type == "completed" && live.AutoAddCompleted != settings.AutoAddCompleted ||
			p.target.DueDate != nil && live.AutoAddDueDate != settings.AutoAddDueDate) {
			return errMutationCopyStale
		}
	}
	if triage || business {
		var live struct {
			TeamID        string `json:"teamId"`
			TriageEnabled bool   `json:"triageEnabled"`
			Timezone      string `json:"timezone"`
		}
		if policy.raw != nil && json.Unmarshal(policy.raw, &live) != nil {
			return errMutationCopyStale
		}
		if live.TeamID != "" && live.TeamID != team {
			return errMutationCopyStale
		}
		if live.TeamID == "" {
			live.Timezone = "Etc/UTC"
			live.TriageEnabled = false
		}
		before := p.data.TeamSettings[team]
		if triage && live.TriageEnabled != before.TriageEnabled || business && live.Timezone != before.Timezone {
			return errMutationCopyStale
		}
	}
	if cycle {
		var live struct {
			ID, TeamID, Status string
			StartsAt, EndsAt   time.Time
		}
		if current.raw != nil && (json.Unmarshal(current.raw, &live) != nil || live.TeamID != team || live.Status != "current" || live.ID == "") {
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
		if current.raw != nil {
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
