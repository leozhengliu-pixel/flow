package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

const DelegationRefusal = "application cannot access or accept delegation in this team"

type delegationInstructionsKey struct{}

// WithDelegationInstructions attaches instructions for an agent that the
// mutation in ctx delegates an issue to. They become part of the task prompt
// created in the same commit as the delegation.
func WithDelegationInstructions(ctx context.Context, instructions string) context.Context {
	return context.WithValue(ctx, delegationInstructionsKey{}, strings.TrimSpace(instructions))
}

// The task and issue update share a commit: an accepted delegation cannot lose
// its execution request when a process exits before sending a webhook.
func syncApplicationTask(ctx context.Context, tx *sqlTx, workspace string, issue domain.Issue, previous []byte) error {
	// Only the stored task anchor is read from the previous payload.
	var old struct {
		AgentSessionID string `json:"agentSessionId,omitempty"`
	}
	if len(previous) > 0 {
		admission := issueRecordWriteAdmission(ctx)
		release, err := reserveIssueRecordDecoding(ctx, admission, previous)
		if err != nil {
			return err
		}
		err = json.Unmarshal(previous, &old)
		release()
		if err != nil {
			return err
		}
	}
	if old.AgentSessionID != "" && (old.AgentSessionID != issue.AgentSessionID || issue.Delegate == nil) {
		if _, err := tx.ExecContext(ctx, `UPDATE application_agent_tasks SET status='canceled',version=version+1 WHERE id=? AND workspace_key=? AND status IN ('pending','active','awaitingInput')`, old.AgentSessionID, workspace); err != nil {
			return err
		}
	}
	if issue.Delegate == nil || !issue.Delegate.App || issue.AgentSessionID == "" || old.AgentSessionID == issue.AgentSessionID {
		return nil
	}
	var app domain.ApplicationInstallation
	var appRaw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM application_installations WHERE workspace_key=? AND user_id=?`, workspace, issue.Delegate.ID).Scan(&appRaw); err != nil {
		return ErrAuthForbidden
	}
	if admission := issueRecordWriteAdmission(ctx); admission != nil {
		work, err := metadataAggregatePayloadJSONWork(ctx, appRaw)
		if err != nil {
			return err
		}
		_, release, err := admission.tryAdmitAdditionalMetadataWork(ctx, int(work))
		if err != nil {
			return err
		}
		defer release()
	}
	if err := json.Unmarshal(appRaw, &app); err != nil {
		return err
	}
	readable, err := applicationReadsTeamTx(ctx, tx, workspace, app, issue.Team.ID)
	if err != nil {
		return err
	}
	if !readable {
		return invalidValue("invalid input: " + DelegationRefusal)
	}
	if agent := app.User(); !agent.Active || issue.Team.RetiredAt != nil || !slices.Contains(agent.AppScopes, "app:assignable") {
		return ErrAuthForbidden
	}
	actor, _ := ctx.Value(actorContextKey{}).(domain.User)
	if actor.ID == "" {
		actor = issue.Creator
	}
	task := domain.AgentTask{ID: issue.AgentSessionID, WorkspaceKey: workspace, IssueID: issue.ID, TeamID: issue.Team.ID, AppUserID: issue.Delegate.ID, CreatorID: actor.ID, Status: "pending", Trigger: "delegation", Prompt: issue.Title, Version: 1, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if instructions, _ := ctx.Value(delegationInstructionsKey{}).(string); instructions != "" {
		task.Prompt = issue.Title + "\n\n" + instructions
	}
	if admission := issueRecordWriteAdmission(ctx); admission != nil {
		_, release, err := admission.reserveMetadataAggregatePayload(ctx, task)
		if err != nil {
			return err
		}
		defer release()
	}
	raw, err := json.Marshal(task)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO application_agent_tasks(id,workspace_key,issue_id,app_user_id,status,version,data,created_at) VALUES(?,?,?,?,?,1,?,?) ON CONFLICT(id) DO NOTHING`, task.ID, workspace, issue.ID, task.AppUserID, task.Status, raw, formatStoredTime(task.CreatedAt))
	return err
}

// agentTaskColumns are the columns scanAgentTask reads: the stored task and
// the columns that are authoritative over its JSON (status, version and the
// archive stamp, which writers that replace data cannot undo).
const agentTaskColumns = "data,status,version,archived_at,archived_by"

func scanAgentTask(scan func(...any) error) (domain.AgentTask, error) {
	task, err := scanStoredAgentTask(scan)
	return task.AgentTask, err
}

// Only the stored JSON carries failed sends. Older servers count claims in
// attempts and can drop this field when replacing the task.
type storedAgentTask struct {
	domain.AgentTask
	FailedSends   uint8 `json:"failedSends,omitempty"`
	BeforeDeletes int64 `json:"beforeDeletes,omitempty"`
	Acknowledged  bool  `json:"acknowledged,omitempty"`
	lease         string
	raw           []byte
}

// Deleting earlier replies advances the activity version but leaves the
// current prompt and its delivery in place. Other activities clear this range.
func (t storedAgentTask) deliveryVersion(version int64) bool {
	return t.Version == version || t.BeforeDeletes > 0 && t.BeforeDeletes <= version && version < t.Version
}

func scanStoredAgentTask(scan func(...any) error) (storedAgentTask, error) {
	var task storedAgentTask
	var raw []byte
	var status, archivedAt, archivedBy string
	var version int64
	if err := scan(&raw, &status, &version, &archivedAt, &archivedBy); err != nil {
		return task, err
	}
	if err := json.Unmarshal(raw, &task); err != nil {
		return task, err
	}
	task.raw = raw
	task.Status, task.Version = status, version
	task.ArchivedAt, task.ArchivedBy = nil, ""
	if archivedAt != "" {
		at, err := time.Parse(time.RFC3339Nano, archivedAt)
		if err != nil {
			return task, err
		}
		task.ArchivedAt, task.ArchivedBy = &at, archivedBy
	}
	return task, nil
}

func (s *SQLiteStore) AgentTask(ctx context.Context, workspace, id string) (domain.AgentTask, error) {
	query, args := streamWorkspaceQuery(ctx, `SELECT `+agentTaskColumns+` FROM application_agent_tasks WHERE workspace_key=? AND id=?`, workspace, id)
	return scanAgentTask(s.db.QueryRowContext(ctx, query, args...).Scan)
}

// A SQLite BLOB column can also contain text. Compare the bytes in either case.
func (s *SQLiteStore) agentTaskDataMatch() string {
	if s.dialect == "sqlite" {
		return "CAST(data AS BLOB)=?"
	}
	return "data=?"
}

func (s *SQLiteStore) storedAgentTask(ctx context.Context, workspace, id string) (storedAgentTask, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+agentTaskColumns+`,lease_until FROM application_agent_tasks WHERE workspace_key=? AND id=?`, workspace, id)
	var lease string
	task, err := scanStoredAgentTask(func(fields ...any) error { return row.Scan(append(fields, &lease)...) })
	task.lease = lease
	return task, err
}

// ListAgentTasks lists a resource's sessions (or, with appUserID and no
// resource, an application's open sessions), newest first. Archived sessions
// are left out: they are no longer part of the resource's activity.
func (s *SQLiteStore) ListAgentTasks(ctx context.Context, workspace, issueID, appUserID string) ([]domain.AgentTask, error) {
	return s.listAgentTasks(ctx, workspace, issueID, appUserID, false)
}

// ListAgentTasksIncludingArchived is ListAgentTasks with archived sessions.
func (s *SQLiteStore) ListAgentTasksIncludingArchived(ctx context.Context, workspace, issueID, appUserID string) ([]domain.AgentTask, error) {
	return s.listAgentTasks(ctx, workspace, issueID, appUserID, true)
}

func (s *SQLiteStore) listAgentTasks(ctx context.Context, workspace, issueID, appUserID string, includeArchived bool) ([]domain.AgentTask, error) {
	where, args := "workspace_key=?", []any{workspace}
	if !includeArchived {
		where += " AND archived_at=''"
	}
	if issueID != "" {
		where += " AND issue_id=?"
		args = append(args, issueID)
	}
	if appUserID != "" {
		where += " AND app_user_id=?"
		args = append(args, appUserID)
		if issueID == "" {
			where += " AND status IN ('pending','active','awaitingInput')"
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+agentTaskColumns+` FROM application_agent_tasks WHERE `+where+` ORDER BY created_at DESC,id DESC LIMIT ?`, append(args, domain.MaxListPageSize)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []domain.AgentTask{}
	for rows.Next() {
		task, err := scanAgentTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		result = append(result, task)
	}
	return result, rows.Err()
}

func (s *SQLiteStore) AgentActivities(ctx context.Context, workspace, id, after string) ([]domain.AgentActivity, error) {
	if _, err := s.AgentTask(ctx, workspace, id); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM application_agent_activities WHERE session_id=? AND id>? ORDER BY id LIMIT ?`, id, after, domain.MaxListPageSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []domain.AgentActivity{}
	for rows.Next() {
		var raw []byte
		var activity domain.AgentActivity
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &activity); err != nil {
			return nil, err
		}
		result = append(result, activity)
	}
	return result, rows.Err()
}

func (s *SQLiteStore) AppendAgentActivity(ctx context.Context, workspace, id string, expected int64, activity domain.AgentActivity) (domain.AgentTask, error) {
	return s.AppendAgentActivityForRun(ctx, workspace, id, expected, activity, nil)
}

// AppendAgentActivityForRun checks the accepted attempt in the session write when a worker posts the activity.
func (s *SQLiteStore) AppendAgentActivityForRun(ctx context.Context, workspace, id string, expected int64, activity domain.AgentActivity, run *AgentRun) (domain.AgentTask, error) {
	return s.appendAgentActivityForRun(ctx, workspace, id, expected, activity, run, nil)
}

type activityReceiptWriter func(*sqlTx, domain.AgentTask) error

// AppendWorkerActivity commits the worker's receipt with the session and activity.
func (s *SQLiteStore) AppendWorkerActivity(ctx context.Context, run AgentRun, task domain.AgentTask, activity domain.AgentActivity, key string, encode func(domain.AgentTask) ([]byte, error)) ([]byte, error) {
	if key == "" {
		next, err := s.AppendAgentActivityForRun(ctx, task.WorkspaceKey, task.ID, task.Version, activity, &run)
		if err != nil {
			return nil, err
		}
		return encode(next)
	}
	var body []byte
	save := func(tx *sqlTx, next domain.AgentTask) error {
		var err error
		body, err = encode(next)
		if err != nil {
			return err
		}
		inserted, err := insertAgentRunKey(ctx, tx, run, key, body)
		if err == nil && !inserted {
			return ErrIssueVersion
		}
		return err
	}
	for attempt := 1; ; attempt++ {
		_, err := s.appendAgentActivityForRun(ctx, task.WorkspaceKey, task.ID, task.Version, activity, &run, save)
		if err == nil {
			return body, nil
		}
		// The receipt confirms a lost commit reply or identifies the winner
		// after a concurrent copy took the session version or key.
		uncertain := MayHaveCommitted(err)
		if uncertain || errors.Is(err, ErrIssueVersion) || errors.Is(err, ErrAgentTaskArchived) {
			cached, found, readErr := s.AgentRunKey(ctx, run.ID, key)
			if found {
				return cached, nil
			}
			if readErr != nil && !uncertain {
				return nil, readErr
			}
			return nil, err
		}
		temporary := errors.Is(err, ErrDatabaseUnavailable) || IsDatabaseConnectionError(err) ||
			IsDatabaseLockConflict(err) || DatabaseWriteContended(err)
		if !temporary || attempt == 3 || concurrentWriteBackoff(ctx, attempt) != nil {
			return nil, err
		}
	}
}

func (s *SQLiteStore) appendAgentActivityForRun(ctx context.Context, workspace, id string, expected int64, activity domain.AgentActivity, run *AgentRun, save activityReceiptWriter) (domain.AgentTask, error) {
	if run != nil && (run.WorkspaceKey != workspace || run.SessionID != id) {
		return domain.AgentTask{}, ErrIssueVersion
	}
	for range 5 {
		stored, err := s.storedAgentTask(ctx, workspace, id)
		if err != nil {
			return domain.AgentTask{}, err
		}
		if stored.Version != expected && stored.ArchivedAt == nil {
			return stored.AgentTask, ErrIssueVersion
		}
		task, err := s.appendAgentActivity(ctx, stored, activity, "", run, save)
		if err != errAgentTaskChanged {
			return task, err
		}
	}
	return domain.AgentTask{}, ErrIssueVersion
}

var errAgentTaskChanged = errors.New("agent task changed while saving activity")

func (s *SQLiteStore) appendAgentActivity(ctx context.Context, stored storedAgentTask, activity domain.AgentActivity, deliveryLease string, run *AgentRun, save activityReceiptWriter) (domain.AgentTask, error) {
	task := stored.AgentTask
	workspace, id, expected := task.WorkspaceKey, task.ID, task.Version
	if task.ArchivedAt != nil {
		// An archived session is closed for good: a run that was still writing
		// (or a late webhook, a coding session's progress, a reply) cannot
		// reopen it or bring it back into the activity.
		return task, ErrAgentTaskArchived
	}
	terminal := task.Status == "complete" || task.Status == "error" || task.Status == "canceled"
	var phase domain.CodingSessionPhase
	if task.CodingSessionID != "" && (terminal && task.Status != "canceled" && (activity.Type == "thought" || activity.Type == "action" || activity.Type == "elicitation") ||
		task.Status == "awaitingInput" && activity.Type == "action" && task.PendingTool == nil) {
		var err error
		if phase, err = s.codingAnchorPhase(ctx, workspace, task); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return task, err
		}
	}
	if terminal && codingAnchorAccepts(phase, activity.Type) {
		// A delegation task reused as a coding anchor: the delegating agent's
		// own reply (or error) ends it while the session still works or waits
		// for its approval, so the session's progress and questions reopen it
		// instead of being dropped. A canceled anchor (a person's stop, a
		// revocation) stays closed.
		terminal = false
	}
	if terminal && activity.Type != "retry" && activity.Type != "prompt" && activity.Type != "feedback" && activity.Type != "deleted" || !terminal && activity.Type == "retry" {
		return task, ErrIssueVersion
	}
	if task.Status == "awaitingInput" && activity.Type != "prompt" && activity.Type != "canceled" && activity.Type != "feedback" && activity.Type != "deleted" && (activity.Type != "thought" || task.PendingTool != nil) &&
		(activity.Type != "action" || task.PendingTool != nil || !codingAnchorAccepts(phase, activity.Type)) {
		// A coding anchor's question was answered outside the thread (the
		// session's approve route): once the session works again its
		// decision and progress are recorded. A pending tool approval
		// still needs its answer.
		return task, ErrIssueVersion
	}
	switch activity.Type {
	case "feedback":
		if task.Status == "pending" || task.Status == "active" || activity.ActorID == "" || activity.Body == "" || len(activity.Body) > 32 || strings.TrimSpace(activity.Body) != activity.Body {
			return task, ErrIssueQuery
		}
		targetID, _ := activity.Metadata["activityId"].(string)
		if _, ok := activity.Metadata["enabled"].(bool); !ok {
			return task, ErrIssueQuery
		}
		var raw []byte
		var target domain.AgentActivity
		if err := s.db.QueryRowContext(ctx, `SELECT data FROM application_agent_activities WHERE session_id=? AND id=?`, id, targetID).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return task, ErrIssueQuery
			}
			return task, err
		}
		if err := json.Unmarshal(raw, &target); err != nil {
			return task, err
		}
		if target.Type != "response" && target.Type != "elicitation" && target.Type != "error" {
			return task, ErrIssueQuery
		}
	case "deleted":
		// A person removes one of the agent's replies from the thread (the reference app's comment menu "Delete").
		// It is a marker activity: the reply stays in the log but is no longer shown, and the session state is unchanged.
		targetID, _ := activity.Metadata["activityId"].(string)
		if activity.ActorID == "" || targetID == "" {
			return task, ErrIssueQuery
		}
		var raw []byte
		var target domain.AgentActivity
		if err := s.db.QueryRowContext(ctx, `SELECT data FROM application_agent_activities WHERE session_id=? AND id=?`, id, targetID).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return task, ErrIssueQuery
			}
			return task, err
		}
		if err := json.Unmarshal(raw, &target); err != nil {
			return task, err
		}
		if target.Type != "response" && target.Type != "elicitation" && target.Type != "error" {
			return task, ErrIssueQuery
		}
	case "thought", "action", "output":
		task.Status = "active"
	case "response":
		task.Status = "complete"
	case "error":
		task.Status = "error"
	case "elicitation":
		task.Status = "awaitingInput"
		task.PendingTool = activity.ToolCall
	case "prompt":
		task.DeliveredAt, task.LastActivityAt = nil, nil
		task.Status = "pending"
		if activity.Signal == "stop" {
			task.Status = "canceled"
			task.PendingTool = nil
			break
		}
		if task.PendingTool != nil {
			if activity.ToolCall == nil || (activity.ToolCall.Status != "approved" && activity.ToolCall.Status != "rejected") {
				return task, ErrIssueQuery
			}
			call := *task.PendingTool
			call.Status = activity.ToolCall.Status
			task.PendingTool = &call
		}
	case "retry":
		task.DeliveredAt, task.LastActivityAt = nil, nil
		task.Status = "pending"
		task.PendingTool = nil
	case "canceled":
		task.Status = "canceled"
		task.PendingTool = nil
		activity.Signal = "stop"
	default:
		return task, ErrIssueQuery
	}
	bodyLimit := 64 << 10
	if activity.Type == "response" {
		bodyLimit = 1 << 20
	}
	if len(activity.Body) > bodyLimit || len(activity.URL) > 2048 {
		return task, ErrIssueQuery
	}
	task.Version++
	task.UpdatedAt = time.Now().UTC()
	activity.CreatedAt = task.UpdatedAt
	activity.SessionID = id
	activity.ID = fmt.Sprintf("%020d", task.Version)
	if activity.Type == "prompt" && strings.TrimSpace(activity.Body) != "" {
		if task.InitialPrompt == "" {
			task.InitialPrompt = task.Prompt
		}
		task.Prompt = activity.Body
	}
	if activity.Type == "action" {
		task.PendingTool = nil
	}
	replacedEphemeral := applyAgentActivityTiming(&task, &activity)
	next := storedAgentTask{AgentTask: task}
	if activity.Type == "deleted" {
		next = stored
		next.AgentTask = task
		if next.BeforeDeletes == 0 {
			next.BeforeDeletes = expected
		}
	}
	taskRaw, err := json.Marshal(next)
	if err != nil {
		return task, err
	}
	activityRaw, err := json.Marshal(activity)
	if err != nil {
		return task, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return task, err
	}
	defer tx.Rollback()
	lease := ""
	if task.Status == "active" {
		lease = formatStoredTime(task.UpdatedAt.Add(5 * time.Minute))
	}
	query := `UPDATE application_agent_tasks SET status=?,version=?,data=?,next_attempt='',lease_until=?,stale_at=? WHERE workspace_key=? AND id=? AND version=? AND archived_at='' AND ` + s.agentTaskDataMatch()
	args := []any{task.Status, task.Version, taskRaw, lease, agentTaskStaleAt(task), workspace, id, expected, stored.raw}
	if activity.Type == "deleted" {
		query = `UPDATE application_agent_tasks SET version=?,data=? WHERE workspace_key=? AND id=? AND version=? AND archived_at='' AND ` + s.agentTaskDataMatch()
		args = []any{task.Version, taskRaw, workspace, id, expected, stored.raw}
	}
	if deliveryLease != "" {
		query += " AND status='pending' AND lease_until=? AND lease_until>?"
		args = append(args, deliveryLease, formatStoredTime(time.Now()))
	}
	if run != nil {
		// Hold the claim before updating its session, in workspace rename order.
		if s.dialect == "sqlite" && s.db.Stats().MaxOpenConnections != 1 {
			if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
				return task, err
			}
		}
		err := tx.QueryRowContext(ctx, heldAgentRunSQL+fenceLock(tx, false), run.ID, run.Attempts, run.LeaseOwner).Scan(new(int))
		if errors.Is(err, sql.ErrNoRows) {
			return task, ErrAgentRunLeaseLost
		}
		if err != nil {
			return task, err
		}
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return task, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return task, err
	}
	if count != 1 {
		return task, errAgentTaskChanged
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO application_agent_activities(session_id,id,data,created_at) VALUES(?,?,?,?)`, id, activity.ID, activityRaw, formatStoredTime(activity.CreatedAt)); err != nil {
		return task, err
	}
	if err = s.deleteEphemeralActivity(ctx, tx, id, replacedEphemeral); err != nil {
		return task, err
	}
	if save != nil {
		if err = save(tx, task); err != nil {
			return task, err
		}
	}
	if err = tx.Commit(); err != nil {
		return task, err
	}
	if task.Status == "canceled" {
		// A worker running this session learns it at once (AgentRunsToCancel), not on its next heartbeat.
		s.agentRunCancel.wake()
	}
	if sink := s.realtime(); sink != nil {
		// Clients refresh the task panel of this resource on the push instead of polling.
		resourceID := task.IssueID
		if resourceID == "" {
			resourceID = task.ResourceID
		}
		payload, _ := json.Marshal(map[string]any{"taskId": task.ID, "resourceId": resourceID, "resourceType": task.ResourceType, "version": task.Version})
		sink(workspace, domain.RealtimeEvent{ID: fmt.Sprintf("agent_%s_%d", id, task.Version), Type: "agent_task.updated", AggregateID: resourceID, Payload: payload, CreatedAt: task.UpdatedAt})
	}
	if listener := s.agentReplies.Load(); listener != nil && agentReplyActivity(activity.Type) {
		(*listener)(ctx, task, activity)
	}
	return task, nil
}

// AgentReplyListener hears every reply an agent posts to a session — a
// response, a question (elicitation) or an error, the activities that show as
// a reply in the thread — after it is committed. The server uses it to put the
// reply in the Inbox of the people in the thread.
type AgentReplyListener func(ctx context.Context, task domain.AgentTask, activity domain.AgentActivity)

// SetAgentReplyListener installs (or, with nil, removes) the reply listener.
func (s *SQLiteStore) SetAgentReplyListener(listener AgentReplyListener) {
	if listener == nil {
		s.agentReplies.Store(nil)
		return
	}
	s.agentReplies.Store(&listener)
}

// agentTaskStaleAt is the stale_at column: when the pending or active session
// goes stale (domain.AgentTask.StaleAt) in a fixed-width UTC format that
// compares as text on every dialect, or empty.
func agentTaskStaleAt(task domain.AgentTask) string {
	if at := task.StaleAt(); at != nil {
		return agentTaskTimeColumn(*at)
	}
	return ""
}

func agentTaskTimeColumn(at time.Time) string {
	return formatStoredTime(at)
}

func agentReplyActivity(kind string) bool {
	return kind == "response" || kind == "elicitation" || kind == "error"
}

func (s *SQLiteStore) PendingApplicationTasks(ctx context.Context) ([]domain.AgentTask, error) {
	now := formatStoredTime(time.Now())
	rows, err := s.db.QueryContext(ctx, `SELECT `+agentTaskColumns+` FROM application_agent_tasks WHERE status IN ('pending','active') AND archived_at='' AND next_attempt<=? AND lease_until<=? ORDER BY next_attempt,id LIMIT 16`, now, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []domain.AgentTask{}
	for rows.Next() {
		task, err := scanAgentTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		result = append(result, task)
	}
	return result, rows.Err()
}

func (s *SQLiteStore) ClaimApplicationTask(ctx context.Context, task *domain.AgentTask) (bool, error) {
	return s.claimApplicationTask(ctx, task, agentSessionNeverDue)
}

// ClaimDueApplicationTask checks the schedule again when claiming a listed task.
func (s *SQLiteStore) ClaimDueApplicationTask(ctx context.Context, task *domain.AgentTask) (bool, error) {
	return s.claimApplicationTask(ctx, task, formatStoredTime(time.Now()))
}

func (s *SQLiteStore) claimApplicationTask(ctx context.Context, task *domain.AgentTask, due string) (bool, error) {
	now := time.Now().UTC()
	lease := formatStoredTime(now.Add(5 * time.Minute))
	result, err := s.db.ExecContext(ctx, `UPDATE application_agent_tasks SET lease_until=? WHERE id=? AND version=? AND status IN ('pending','active') AND archived_at='' AND lease_until<=? AND next_attempt<=?`, lease, task.ID, task.Version, formatStoredTime(now), due)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return false, err
	}
	task.DeliveryLease = lease
	return true, nil
}

func (s *SQLiteStore) FinishApplicationDelivery(ctx context.Context, task domain.AgentTask, success bool) error {
	if success {
		return s.MarkAgentTaskDelivered(ctx, task, time.Now())
	}
	for range 5 {
		err := s.recordFailedApplicationSend(ctx, task)
		if err != errAgentTaskChanged {
			return err
		}
	}
	return ErrIssueVersion
}

func (s *SQLiteStore) recordFailedApplicationSend(ctx context.Context, task domain.AgentTask) error {
	current, err := s.storedAgentTask(ctx, task.WorkspaceKey, task.ID)
	if err != nil {
		return err
	}
	if task.DeliveryLease == "" || current.lease != task.DeliveryLease || !current.deliveryVersion(task.Version) || current.Status != "pending" {
		return ErrIssueVersion
	}
	// A plan or link can acknowledge this prompt without changing its version.
	if current.Acknowledged {
		return s.DeferApplicationDelivery(ctx, task, 24*time.Hour+time.Minute)
	}
	if int(current.FailedSends) >= len(domain.WebhookRetrySchedule) {
		_, err := s.appendAgentActivity(ctx, current, domain.AgentActivity{
			ActorID: task.AppUserID, Type: "error", Body: "The application did not accept this task after four attempts. Check its endpoint and select Retry.",
		}, task.DeliveryLease, nil, nil)
		return err
	}
	when := time.Now().Add(domain.WebhookRetrySchedule[current.FailedSends])
	current.FailedSends++
	raw, err := json.Marshal(current)
	if err != nil {
		return err
	}
	err = agentTaskWriteResult(s.db.ExecContext(ctx, `UPDATE application_agent_tasks SET lease_until='',next_attempt=?,data=? WHERE id=? AND version=? AND lease_until=? AND lease_until>? AND archived_at='' AND `+s.agentTaskDataMatch(),
		formatStoredTime(when), raw, task.ID, current.Version, task.DeliveryLease, formatStoredTime(time.Now()), current.raw))
	if err == ErrIssueVersion {
		return errAgentTaskChanged
	}
	return err
}

// DeferApplicationDelivery releases the lease without counting a send.
func (s *SQLiteStore) DeferApplicationDelivery(ctx context.Context, task domain.AgentTask, delay time.Duration) error {
	for range 5 {
		err := agentTaskWriteResult(s.db.ExecContext(ctx, `UPDATE application_agent_tasks SET lease_until='',next_attempt=? WHERE id=? AND version=? AND lease_until=? AND archived_at='' AND status IN ('pending','active')`, formatStoredTime(time.Now().Add(delay)), task.ID, task.Version, task.DeliveryLease))
		if err != ErrIssueVersion {
			return err
		}
		current, err := s.storedAgentTask(ctx, task.WorkspaceKey, task.ID)
		if err != nil {
			return err
		}
		if current.Status != "pending" && current.Status != "active" || task.DeliveryLease == "" || current.lease != task.DeliveryLease || current.Version == task.Version || !current.deliveryVersion(task.Version) {
			return ErrIssueVersion
		}
		task.Version = current.Version
	}
	return ErrIssueVersion
}

func agentTaskWriteResult(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return ErrIssueVersion
	}
	return err
}

func (s *SQLiteStore) ApplicationWebhookSecret(ctx context.Context, id string) (string, error) {
	var secret string
	err := s.db.QueryRowContext(ctx, `SELECT webhook_secret FROM application_installations WHERE id=?`, id).Scan(&secret)
	return secret, err
}

func (s *SQLiteStore) CreateMentionTask(ctx context.Context, task domain.AgentTask) error {
	if !strings.HasPrefix(task.ID, "mention_") {
		return ErrIssueQuery
	}
	task.Status = "pending"
	task.Version = 1
	task.CreatedAt = time.Now().UTC()
	task.UpdatedAt = task.CreatedAt
	raw, err := json.Marshal(task)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO application_agent_tasks(id,workspace_key,issue_id,app_user_id,status,version,data) VALUES(?,?,?,?,?,1,?) ON CONFLICT(id) DO NOTHING`, task.ID, task.WorkspaceKey, task.IssueID, task.AppUserID, "pending", raw)
	return err
}

func IsAgentTaskMissing(err error) bool { return errors.Is(err, sql.ErrNoRows) }
