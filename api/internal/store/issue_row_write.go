package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// issueRowWrite updates one issue from locked rows. It retains the installed
// inputs before opening the transaction and checks them against SQL under
// the row locks. The transaction takes no store or residency lock.
//
// Lock order: referenced metadata rows (and the documents a team move
// changes), the issue rows by ID, the number sequence, changed notification
// and delivery rows, document versions, the authorization epoch. The callback
// runs before the first row is written.
type issueRowWrite struct {
	store         *SQLiteStore
	authority     *WriteAuthority
	workspace, id string
	expected      *int64
	scope         IssueMutationScope
	input         domain.IssueUpdateInput
	actor         domain.User
	role          string
	mutate        func(*domain.Bootstrap, *domain.Issue) error
	mutationKey   string
	chat          bool // A chat subscription needs the previous values.
	// A callback can reach a record no lock was planned for, such as the
	// state an automation moves a parent to. The next attempt locks it too.
	extraRefs   map[RecordKey]bool
	extraIssues map[string]bool

	result   domain.Issue
	event    domain.DomainEvent
	realtime json.RawMessage
	written  []string
	affected []domain.IssueVersion
}

var errIssueUpdateUncertain = errors.New("issue update outcome unknown, check the issue before retrying")

func (s *SQLiteStore) newIssueRowWrite(ctx context.Context, workspace, id string, expected *int64, scope IssueMutationScope, mutate func(*domain.Bootstrap, *domain.Issue) error) (*issueRowWrite, error) {
	authority := writeAuthorityFrom(ctx)
	input, typed := scope.Payload.(domain.IssueUpdateInput)
	actor, found := actorFromContext(ctx)
	if !found || actor.App || actor.ID != authority.actor || workspace != authority.workspace {
		return nil, ErrAuthForbidden
	}
	if !typed || scope.archive != nil || !s.BoundedMetadataEnabled() || !s.RecordJournalReady() {
		return nil, ErrIssueWriteShape
	}
	w := &issueRowWrite{store: s, authority: authority, workspace: workspace, id: id, expected: expected, scope: scope, input: input.SetReferences(),
		actor: mutationInputActor(actor), mutate: mutate, mutationKey: ChatMutationKey(ctx), extraRefs: map[RecordKey]bool{}, extraIssues: map[string]bool{}}
	// Read these before the transaction: it may own the only connection.
	role, status, err := s.WorkspaceRole(ctx, authority.workspaceID, actor.ID)
	if err != nil {
		return nil, PreWriteDatabaseError(err)
	}
	if status != "active" {
		return nil, ErrAuthForbidden
	}
	w.role = role
	w.chat = s.webhookConfigured() && s.chatSnapshotFlag(ctx, workspace)
	return w, nil
}

func (w *issueRowWrite) readIssue(ctx context.Context, tx *sqlTx, id string) (domain.Issue, error) {
	var raw []byte
	var issue domain.Issue
	if err := tx.QueryRowContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND id=?`, w.workspace, id).Scan(&raw); err != nil {
		return issue, err
	}
	err := json.Unmarshal(raw, &issue)
	normalizeIssueRecord(&issue)
	return issue, err
}

// ancestors walks up from each start and returns the issues it passes.
func (w *issueRowWrite) ancestors(ctx context.Context, tx *sqlTx, starts ...string) ([]string, error) {
	seen := map[string]bool{}
	for _, id := range starts {
		for id != "" && !seen[id] {
			if len(seen) > 64 {
				return nil, w.refuse(ctx, tx, fmt.Errorf("%w: issue ancestor limit exceeded", ErrInvalidValue))
			}
			var parent sql.NullString
			err := tx.QueryRowContext(ctx, `SELECT parent_id FROM issue_records WHERE workspace_key=? AND id=?`, w.workspace, id).Scan(&parent)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return nil, err
			}
			seen[id] = true
			id = parent.String
		}
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

func (w *issueRowWrite) children(ctx context.Context, tx *sqlTx, parents ...string) ([]string, error) {
	return childIssueIDs(ctx, tx, w.workspace, parents...)
}

func childIssueIDs(ctx context.Context, tx *sqlTx, workspace string, parents ...string) ([]string, error) {
	where, args := bindList("parent_id", parents)
	rows, err := tx.QueryContext(ctx, `SELECT id FROM issue_records WHERE workspace_key=? AND `+where+` ORDER BY id LIMIT 1001`, append([]any{workspace}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// readIssueRows reads issue bodies by ID, FOR UPDATE in ID order when lock is
// set. reserve, if any, admits the memory of what was read.
func readIssueRows(ctx context.Context, tx *sqlTx, workspace string, ids []string, lock bool, reserve func(context.Context, uint64) error) (map[string][]byte, error) {
	return readIssueRowsOwned(ctx, tx, workspace, ids, lock, false, reserve, nil)
}

// Split the raw bytes out of the same allowance when their lifetime is shorter.
func readIssueRowsOwned(ctx context.Context, tx *sqlTx, workspace string, ids []string, lock, noWait bool, reserve func(context.Context, uint64) error, rawOwner *ResourceRead) (map[string][]byte, error) {
	table, order, suffix := "issue_records", "id", ""
	switch tx.dialect {
	case "mysql":
		table += " FORCE INDEX (PRIMARY)"
	case "postgres":
		order += ` COLLATE "C"`
	}
	if lock && tx.dialect != "sqlite" {
		suffix = " FOR UPDATE"
		if noWait {
			suffix += " NOWAIT"
		}
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	result := map[string][]byte{}
	for part := range slices.Chunk(slices.Compact(ids), recordFenceBatch) {
		where, args := bindList("id", part)
		rows, err := tx.QueryContext(ctx, `SELECT id,data FROM `+table+` WHERE workspace_key=? AND `+where+` ORDER BY `+order+suffix, append([]any{workspace}, args...)...)
		if err != nil {
			return nil, err
		}
		var cost, rawBytes uint64
		for rows.Next() {
			var id string
			var raw []byte
			if err := rows.Scan(&id, &raw); err != nil {
				rows.Close()
				return nil, err
			}
			result[id] = raw
			rawBytes += uint64(len(raw))
			cost += uint64(len(raw))*8 + 4096
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		if reserve != nil {
			if rawOwner != nil && rawBytes > 0 {
				if err := rawOwner.reserve(ctx, rawBytes); err != nil {
					return nil, err
				}
				cost -= rawBytes
			}
			if err := reserve(ctx, cost+4096); err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

// family returns the issues to lock and, in the order the callback sees
// them, the issues to load. A state or parent change locks the target, its
// parents up to the root and its children: writers of one family then take
// turns at the parent, so each sees the others' sub-issues.
func (w *issueRowWrite) family(ctx context.Context, tx *sqlTx, target domain.Issue) (lock map[string]bool, load []string, err error) {
	parents := []string{w.scope.NewParentID, optionalString(target.ParentID)}
	above, err := w.ancestors(ctx, tx, parents...)
	if err != nil {
		return nil, nil, err
	}
	load = slices.Concat([]string{w.id}, w.scope.RelatedIDs, above)
	slices.Sort(load)
	lock = map[string]bool{w.id: true}
	for id := range w.extraIssues {
		lock[id] = true
	}
	if !w.scope.IncludeFamily {
		return lock, slices.Compact(load), nil
	}
	below, err := w.children(ctx, tx, w.id)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range slices.Concat(above, below) {
		lock[id] = true
	}
	siblings := below
	if target.ParentID != nil {
		if siblings, err = w.children(ctx, tx, w.id, *target.ParentID); err != nil {
			return nil, nil, err
		}
	}
	load = slices.Compact(load)
	for _, id := range siblings {
		if !slices.Contains(load, id) {
			load = append(load, id)
		}
	}
	if len(load) > 1000 {
		return nil, nil, w.refuse(ctx, tx, fmt.Errorf("%w: issue family exceeds the synchronous mutation limit", ErrInvalidValue))
	}
	return lock, load, nil
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func issueRefKeys(issue domain.Issue) map[RecordKey]bool {
	refs := map[RecordKey]bool{{"states", issue.State.ID}: true, {"teams", issue.Team.ID}: true}
	if issue.Project != nil {
		refs[RecordKey{"projects", issue.Project.ID}] = true
	}
	if issue.CycleID != nil {
		refs[RecordKey{"cycles", *issue.CycleID}] = true
	}
	for _, label := range issue.Labels {
		refs[RecordKey{"labels", label.ID}] = true
	}
	return refs
}

func (w *issueRowWrite) moves(target domain.Issue) bool {
	return w.input.TeamID != nil && *w.input.TeamID != target.Team.ID
}

// references lists the records this update starts to refer to, and the
// projects whose milestones or teams decide the outcome. An unusable key
// requires the SQL root check for inline collections.
func (w *issueRowWrite) references(target domain.Issue) (refs, projects map[RecordKey]bool, unusable bool) {
	refs, projects = maps.Clone(w.extraRefs), map[RecordKey]bool{}
	for kind, id := range map[string]*string{"states": w.input.StateID, "projects": w.input.ProjectID, "cycles": w.input.CycleID, "teams": w.input.TeamID, "teamSettings": w.input.TeamID} {
		if id != nil && (*id != "" || kind != "projects" && kind != "cycles") {
			refs[RecordKey{kind, *id}] = true
		}
	}
	if w.input.LabelIDs != nil {
		for _, id := range *w.input.LabelIDs {
			refs[RecordKey{"labels", id}] = true
		}
	}
	if target.Project != nil && (w.input.ProjectMilestoneID != nil || w.moves(target)) {
		refs[RecordKey{"projects", target.Project.ID}] = true
	}
	for key := range refs {
		if !issueKeyUsable(key) {
			unusable = true
			delete(refs, key)
		} else if key.Kind == "projects" {
			projects[key] = true
		}
	}
	return refs, projects, unusable
}

// lockReferences holds refs FOR SHARE and documents FOR UPDATE, in one pass,
// and reports any referenced keys absent from workspace_metadata_records.
func (w *issueRowWrite) lockReferences(ctx context.Context, tx *sqlTx, refs map[RecordKey]bool, documents []RecordKey) ([]RecordKey, error) {
	var before, after []RecordKey
	for key := range refs {
		if key.Kind < "documents" {
			before = append(before, key)
		} else {
			after = append(after, key)
		}
	}
	missingBefore, err := lockReferencedRecords(ctx, tx, w.workspace, before)
	if err != nil {
		return nil, err
	}
	if _, err := lockRecordRows(ctx, tx, w.workspace, documents, true); err != nil {
		return nil, err
	}
	missingAfter, err := lockReferencedRecords(ctx, tx, w.workspace, after)
	if err != nil {
		return nil, err
	}
	return slices.Concat(missingBefore, missingAfter), nil
}

// issueUpdateReadsStates reports whether an update can look up a status. The
// fields cleared below only set their own value, or records that hold none.
// Closing a parent or its children follows a status change, never a new
// parent. A field added later reads the statuses until it is listed here.
func issueUpdateReadsStates(input domain.IssueUpdateInput, assigneeIsApp bool) bool {
	if !assigneeIsApp { // Assigning an agent delegates to it and starts the issue.
		input.AssigneeID = nil
	}
	if input.CycleID != nil && *input.CycleID == "" { // Entering a cycle leaves the backlog.
		input.CycleID = nil
	}
	input.AddedLabelIDs, input.RemovedLabelIDs, input.AddedLabelsRaw, input.RemovedLabelsRaw, input.ClearLabels = nil, nil, nil, nil, nil
	input.AddedSubscriberIDs, input.RemovedSubscriberIDs, input.AddedSubscribersRaw, input.RemovedSubscribersRaw, input.ClearSubscribers = nil, nil, nil, nil, nil
	input.ExpectedVersion, input.ExpectedDocumentVersion = nil, nil
	input.Title, input.Icon, input.Priority, input.Estimate, input.SortOrder = nil, nil, nil, nil, nil
	input.Description, input.DescriptionState, input.DescriptionData, input.ContentState, input.DocumentUpdateIDs = nil, nil, nil, nil, nil
	input.ProjectID, input.ProjectMilestoneID, input.ParentID, input.LabelIDs, input.SubscriberIDs = nil, nil, nil, nil, nil
	input.DueDate, input.Recurrence, input.NextOccurrenceAt, input.SnoozedUntil = nil, nil, nil, nil
	input.SLABreachesAt, input.SLAType, input.Archived = nil, nil, nil
	return !reflect.ValueOf(input).IsZero()
}

// issueUpdateReadsCurrentCycle reports whether the team's automation, which
// follows every change, can put the issue into its current cycle.
func issueUpdateReadsCurrentCycle(input domain.IssueUpdateInput, target domain.Issue, settings domain.CycleSettings, newState bool) bool {
	if !settings.Enabled || optionalString(input.CycleID) != "" || target.CycleID != nil && input.CycleID == nil && input.TeamID == nil {
		return false // It ends in a cycle already.
	}
	// A team move retimes a legacy schedule and can supply its first due date.
	retime := input.TeamID != nil && *input.TeamID != target.Team.ID && target.Recurrence != ""
	active := settings.AutoAddActive || settings.AutoAddStarted
	return active && (newState || target.State.Type == "started") ||
		settings.AutoAddCompleted && (newState || target.State.Type == "completed") ||
		settings.AutoAddDueDate && (retime || target.DueDate != nil || input.DueDate != nil || input.Recurrence != nil || input.NextOccurrenceAt != nil)
}

// loadPoints reads the records named by the issues and the input.
func (w *issueRowWrite) loadPoints(ctx context.Context, rows *issueRowInputs, target domain.Issue, issues []domain.Issue, refs, complete map[RecordKey]bool, documents []RecordKey) error {
	keys := slices.Concat(slices.Collect(maps.Keys(refs)), documents)
	users := map[string]bool{w.actor.ID: true}
	projects := map[string]bool{}
	for key := range complete {
		projects[key.ID] = true
	}
	ids, teams := []string{}, map[string]bool{}
	for _, issue := range issues {
		ids = append(ids, issue.ID)
		teams[issue.Team.ID] = true
		for _, user := range []*domain.User{&issue.Creator, issue.Assignee, issue.Delegate} {
			if user != nil {
				users[user.ID] = true
			}
		}
		for _, id := range issue.SubscriberIDs {
			users[id] = true
		}
		for _, label := range issue.Labels {
			keys = append(keys, RecordKey{"labels", label.ID})
		}
		if issue.Project != nil {
			projects[issue.Project.ID] = true
		}
	}
	for _, id := range []*string{w.input.AssigneeID, w.input.DelegateID} {
		if id != nil {
			users[*id] = true
		}
	}
	if w.input.SubscriberIDs != nil {
		for _, id := range *w.input.SubscriberIDs {
			users[id] = true
		}
	}
	if err := issueHotMentionIDs(w.input.DescriptionData, func(id string) error { users[id] = true; return nil }); err != nil {
		return err
	}
	if w.input.Description != nil || w.input.DescriptionData != nil || w.input.DescriptionState != nil || w.input.ContentState != nil {
		text := target.Description
		if w.input.Description != nil {
			text = *w.input.Description
		}
		mentioned, err := rows.mentioned(ctx, text)
		if err != nil {
			return err
		}
		for _, key := range mentioned {
			users[key.ID] = true
		}
	}
	for id := range users {
		keys = append(keys, RecordKey{"users", id}, RecordKey{"notificationPreferences", id})
	}
	keys = append(keys, RecordKey{"userSettings", w.actor.ID}, RecordKey{"settings", "sla"})
	subscriptions, err := rows.related(ctx, "pushSubscriptions", "userId", slices.Sorted(maps.Keys(users)))
	if err != nil {
		return err
	}
	agreements, err := rows.related(ctx, "issueSlas", "issueId", ids)
	if err != nil {
		return err
	}
	if err := rows.refresh(ctx, slices.Concat(keys, subscriptions, agreements)); err != nil {
		return err
	}
	if w.input.TeamID != nil {
		teams[*w.input.TeamID] = true
	}
	// Users are loaded, so the assignee's own row tells whether it is an agent.
	var assignee domain.User
	if w.input.AssigneeID != nil {
		if row, found := rows.rows[RecordKey{"users", *w.input.AssigneeID}]; found {
			if err := json.Unmarshal(row.Data, &assignee); err != nil {
				return err
			}
		}
	}
	states := issueUpdateReadsStates(w.input, assignee.App)
	if states {
		if err := rows.loadStates(ctx, teams); err != nil {
			return err
		}
	}
	team := target.Team.ID
	if w.input.TeamID != nil {
		team = *w.input.TeamID
	}
	var cycles domain.CycleSettings
	if row, found := rows.rows[RecordKey{"cycleSettings", team}]; found {
		if err := json.Unmarshal(row.Data, &cycles); err != nil {
			return err
		}
	}
	if issueUpdateReadsCurrentCycle(w.input, target, cycles, states) {
		if err := rows.read(ctx, `workspace_key=? AND field='cycles' AND `+w.store.jsonText("data", "status")+`='current' AND `+w.store.jsonText("data", "teamId")+`=?`, w.workspace, team); err != nil {
			return err
		}
	}
	if w.moves(target) {
		// The destination may have its own labels of the same names.
		names := make([]string, len(target.Labels))
		for i, label := range target.Labels {
			names[i] = label.Name
		}
		if err := rows.loadLabelsNamed(ctx, names); err != nil {
			return err
		}
		for _, key := range documents {
			var document documentScopeLinks
			if row, found := rows.rows[key]; found {
				if err := json.Unmarshal(row.Data, &document); err != nil {
					return err
				}
			}
			for _, id := range document.ProjectIDs {
				projects[id] = true
			}
		}
	}
	full := map[string]bool{}
	for key := range complete {
		full[key.ID] = true
	}
	return rows.loadProjects(ctx, projects, full)
}

// refuse reports an outcome that writes nothing. It still belongs to the
// admitted authority: a revoked one learns neither the row nor the reason.
func (w *issueRowWrite) refuse(ctx context.Context, tx *sqlTx, outcome error) error {
	if err := w.store.lockWriteAuthority(ctx, tx, w.authority, authzEpochShared); err != nil {
		return err
	}
	return outcome
}

// commit reports a COMMIT whose outcome is unknown: the database may have
// written all the same. After every other failure it has rolled back.
func (w *issueRowWrite) commit(ctx context.Context, tx *sqlTx) error {
	err := tx.Commit()
	if err != nil && tx.commitStarted {
		// Not to be retried here, nor answered as busy.
		slog.ErrorContext(ctx, "issue update commit outcome unknown", "workspace", w.workspace, "cause", DatabaseErrorCode(err))
		// If it did, neither the installed copy nor the cached records know.
		w.store.markSaveUnpublished(w.workspace, "", true)
		drop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		w.store.invalidateIssueRecords(drop, w.workspace, w.written)
		return errors.Join(ErrCommitOutcomeUnknown, errIssueUpdateUncertain)
	}
	return err
}

// Only the target needs locking when no input or earlier attempt
// requires references, a move or family locks. Recompute the family
// and check all callback changes against the lock set in either case.
func (w *issueRowWrite) plainDirectLock() bool {
	if len(w.extraRefs) != 0 || len(w.extraIssues) != 0 || w.scope.IncludeFamily || w.scope.NewParentID != "" {
		return false
	}
	return w.input.StateID == nil &&
		w.input.ProjectID == nil &&
		w.input.CycleID == nil &&
		w.input.TeamID == nil &&
		w.input.LabelIDs == nil && !w.input.EditsLabels() &&
		w.input.ProjectMilestoneID == nil &&
		w.input.ParentID == nil
}

func (w *issueRowWrite) apply(ctx context.Context, stopWorkRetry func()) error {
	s := w.store
	w.written, w.affected = nil, nil
	rows := &issueRowInputs{issueHotInputs: issueHotInputs{store: s}, workspace: w.workspace, workspaceID: w.authority.workspaceID, rows: map[RecordKey]metadataCacheRow{}, projects: map[string]issueProjectRow{}}
	stored, source, err := rows.retainInstalled(ctx)
	if err != nil {
		return err
	}
	releaseSource := func() {
		if source != nil {
			source.Release()
			source = nil
		}
		stored = domain.Bootstrap{}
	}
	defer releaseSource()
	points := source.prepareMoveDocuments(ctx, w.input.TeamID)
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// SQLite cannot upgrade a read transaction another writer overtook.
	if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
		return err
	}
	rows.tx = tx
	defer rows.close()
	direct := w.plainDirectLock()
	var seed domain.Issue
	var documents, missing []RecordKey
	var refs, projects map[RecordKey]bool
	var unusable bool
	planned := map[string]bool{w.id: true}
	if !direct {
		seed, err = w.readIssue(ctx, tx, w.id)
		if errors.Is(err, sql.ErrNoRows) {
			return w.refuse(ctx, tx, err) // Deleted since the request was admitted.
		}
		if err != nil {
			return err
		}
		refs, projects, unusable = w.references(seed)
		if w.moves(seed) {
			if documents, err = rows.related(ctx, "documents", "issueId", []string{w.id}); err != nil {
				return err
			}
		}
		planned, _, err = w.family(ctx, tx, seed)
		if err != nil {
			return err
		}
		missing, err = w.lockReferences(ctx, tx, refs, documents)
		if err != nil {
			return err
		}
	}
	rawOwner := &ResourceRead{store: s}
	defer rawOwner.Close()
	locked, err := readIssueRowsOwned(ctx, tx, w.workspace, slices.Collect(maps.Keys(planned)), true, false, rows.reserve, rawOwner)
	if err != nil {
		return err
	}
	prior := lockedIssueRows{tx, w.workspace, tx.metadataWrites, locked}
	raw, found := locked[w.id]
	if !found {
		return w.refuse(ctx, tx, sql.ErrNoRows)
	}
	var original domain.Issue
	if err := json.Unmarshal(raw, &original); err != nil {
		return err
	}
	normalizeIssueRecord(&original)
	w.result = original
	// The plan came from unlocked rows. Under the lock it must still hold.
	needed, load, err := w.family(ctx, tx, original)
	if err != nil {
		return err
	}
	for id := range needed {
		if !planned[id] {
			return ErrConcurrentWrite
		}
	}
	// A first assignment can add a project to an empty lock plan.
	checkProject := len(projects) != 0 || w.input.ProjectMilestoneID != nil || w.moves(original)
	if !direct && (original.Team.ID != seed.Team.ID || checkProject && !reflect.DeepEqual(original.Project, seed.Project)) {
		return ErrConcurrentWrite
	}
	otherIDs := slices.DeleteFunc(slices.Clone(load), func(id string) bool { return planned[id] })
	others, err := readIssueRowsOwned(ctx, tx, w.workspace, otherIDs, false, false, rows.reserve, rawOwner)
	if err != nil {
		return err
	}
	receipt := issueMutationReceipt{issueID: w.id}
	if w.scope.RebaseVersion != nil {
		*w.scope.RebaseVersion = 0
	}
	if w.mutationKey != "" {
		applied, found, err := readChatMutationReceipt(ctx, tx, w.workspace, w.actor.ID, w.mutationKey)
		if err != nil {
			return err
		}
		if found {
			if applied.issueID != w.id {
				return w.refuse(ctx, tx, ErrIssueQuery)
			}
			if w.scope.RebaseVersion != nil {
				*w.scope.RebaseVersion = applied.rebaseVersion
			}
			return w.refuse(ctx, tx, ErrNoMutation)
		}
	}
	if w.expected != nil {
		if err := checkIssueFieldVersion(ctx, tx, w.workspace, original, *w.expected, w.scope.Payload); err != nil {
			return w.refuse(ctx, tx, err)
		}
	}
	previous := map[string]domain.Issue{}
	issues := []domain.Issue{}
	for _, id := range load {
		raw, found := locked[id]
		if !found {
			if raw, found = others[id]; !found {
				continue
			}
		}
		var issue, before domain.Issue
		if err := errors.Join(json.Unmarshal(raw, &issue), json.Unmarshal(raw, &before)); err != nil {
			return err
		}
		normalizeIssueRecord(&issue)
		normalizeIssueRecord(&before)
		issues, previous[id] = append(issues, issue), before
	}
	moving := w.moves(original)
	next := 0
	if moving {
		if err := s.checkIssueDocuments(ctx, tx, w.workspace, []string{w.id}, documents); err != nil {
			return err
		}
		if next, err = s.lockedNextIssueNumber(ctx, tx, w.workspace); err != nil {
			return err
		}
	}
	fromCopy := false
	if !unusable && len(missing) == 0 && source != nil {
		fromCopy, err = rows.matchesInstalled(ctx, stored.Workspace.ID, source)
		if err != nil {
			return err
		}
	}
	if fromCopy {
		if moving && len(documents) != 0 {
			if err := rows.refresh(ctx, documents); err != nil {
				return err
			}
		}
	} else {
		releaseSource()
		if err := rows.load(ctx); err != nil {
			return err
		}
		if rows.workspaceID != w.authority.workspaceID {
			return ErrResourceAccessChanged
		}
		if err := w.loadPoints(ctx, rows, original, issues, refs, projects, documents); err != nil {
			return err
		}
		stored, source, err = rows.assemble(ctx)
		if err != nil {
			return err
		}
	}

	fields := issueRecordCallbackFields(w.scope.Payload)
	storedMetadata := stored
	metadata := issueUpdateMetadata(stored, fields...)
	metadata.Viewer, metadata.ViewerRole = w.actor, w.role
	metadata.Issues, metadata.NextIssueNumber = issues, next
	target := &metadata.Issues[slices.IndexFunc(metadata.Issues, func(issue domain.Issue) bool { return issue.ID == w.id })]
	states, err := s.loadIssueWorkflowStatesFrom(ctx, w.workspace, &metadata, w.scope.Payload, source)
	if err != nil {
		return err
	}
	defer states.close()
	metadata.States, storedMetadata.States = states.states, slices.Clone(states.states)
	inputs, err := s.loadIssueProjectInputsFrom(ctx, w.workspace, &metadata, *target, w.input, source, points)
	if err != nil {
		return err
	}
	defer inputs.close()
	inputs.installProjects(&metadata, &storedMetadata)
	if moving {
		users := []string{metadata.Viewer.ID}
		for _, user := range metadata.Users {
			users = append(users, user.ID)
		}
		if metadata.Members, metadata.TeamMembers, err = inputs.issueMoveAudience(ctx, tx, rows.workspaceID, users); err != nil {
			return err
		}
		storedMetadata.Members, storedMetadata.TeamMembers = slices.Clone(metadata.Members), slices.Clone(metadata.TeamMembers)
	}
	editor, err := newIssueEditorLookups(ctx, inputs, tx, w.workspace, rows.workspaceID, *target)
	if err != nil {
		return err
	}
	defer editor.close()
	// Both commit paths have finished reading the inputs. The event and
	// realtime payloads own their bytes, and publication reads no input source.
	commit := func() error {
		editor.close()
		inputs.close()
		states.close()
		releaseSource()
		return w.commit(ctx, tx)
	}
	editor.liveMembers = true
	metadata.Activities = map[string][]domain.ActivityEvent{}
	metadata.Comments = map[string][]domain.Comment{}
	metadata.ActivityHistoryHeads = map[string]domain.ActivityEvent{}
	metadata.ActivityHistoryLoader = func(issueID string) (domain.ActivityHistorySnapshot, error) {
		return loadIssueHistoryHead(ctx, tx, w.workspace, issueID)
	}
	inbox, err := loadIssueInbox(ctx, tx, w.workspace, w.id)
	if err != nil {
		return err
	}
	metadata.Notifications = cloneSnapshotValue(reflect.ValueOf(inbox.notifications)).Interface().([]domain.Notification)
	metadata.NotificationDeliveries = cloneSnapshotValue(reflect.ValueOf(inbox.deliveries)).Interface().([]domain.NotificationDelivery)
	editor.install(&metadata)
	if !slices.Contains(fields, "projects") {
		metadata.Projects = nil
		copyMutationProjects(&metadata, storedMetadata)
	}
	recipients := w.chat
	if !recipients && s.webhookConfigured() {
		if fromCopy {
			if recipients, err = logicalWebhookRecipients(ctx, source); err != nil {
				return err
			}
		} else if recipients, err = rows.recipientsConfigured(ctx); err != nil {
			return err
		}
	}
	stopWorkRetry()
	err = w.mutate(&metadata, target)
	metadata.CollaborationUpdates, metadata.FormerMembers, metadata.IssueReaders, metadata.CollaborationWork = nil, nil, nil, nil
	if editor.err != nil {
		return editor.err
	}
	if metadata.ActivityHistoryError != nil {
		return metadata.ActivityHistoryError
	}
	restoreUnlistedMetadata(&metadata, storedMetadata, fields)
	if err != nil {
		if errors.Is(err, ErrNoMutation) && w.scope.Payload.(domain.IssueUpdateInput).EditsLabels() {
			w.result.Labels = target.Labels
		}
		if refused := w.refuse(ctx, tx, err); refused != err || !errors.Is(err, ErrNoMutation) || w.mutationKey == "" {
			return refused
		}
		if receiptErr := writeChatMutationReceipt(ctx, tx, w.workspace, w.actor.ID, w.mutationKey, receipt); receiptErr != nil {
			return receiptErr
		}
		if commitErr := commit(); commitErr != nil {
			return commitErr
		}
		return err
	}
	target.Version = original.Version + 1
	target.UpdatedAt = time.Now().UTC()
	w.result = *target
	changed, err := w.checkLocks(previous, metadata.Issues, planned, refs)
	if err != nil {
		return err
	}
	scopes := []metadataRecordChange(nil)
	if original.Team.ID != w.result.Team.ID {
		if scopes, err = w.documentScopes(ctx, tx, rows, storedMetadata.Documents, metadata.Documents); err != nil {
			return err
		}
	}
	if w.input.StateID != nil && original.State.ID != w.result.State.ID {
		inbox.owner = &ResourceRead{store: s}
		defer inbox.owner.Close()
	}
	notifications, deliveries, err := inbox.lockChanged(ctx, tx, w.workspace, metadata.Notifications, metadata.NotificationDeliveries)
	if err != nil {
		return err
	}
	if len(scopes) != 0 {
		keys := make([]RecordKey, len(scopes))
		for i, change := range scopes {
			keys[i] = RecordKey{change.field, change.key}
		}
		slices.SortFunc(keys, compareRecordKeys)
		for part := range slices.Chunk(keys, recordFenceBatch) {
			if _, err := tx.lockRecordVersions(w.workspace, part, true); err != nil {
				return err
			}
		}
	}
	mode := authzEpochExclusive
	if IssueUpdatePolicyNeutral(w.input) {
		mode = authzEpochShared
	}
	if err := s.lockWriteAuthority(ctx, tx, w.authority, mode); err != nil {
		return err
	}

	writeCtx := withIssueRecordWriteAdmission(context.WithValue(ctx, inboxGroupLockKey{}, &inbox), s)
	if err := w.persistChanges(writeCtx, tx, prior, metadata, previous, changed); err != nil {
		return err
	}
	// Only the decoded issues are needed for activity history and publication.
	clear(locked)
	clear(others)
	raw = nil
	rawOwner.Close()
	if moving {
		if err := advanceIssueNumberSequence(ctx, tx, w.workspace, metadata.Issues); err != nil {
			return err
		}
	}
	if err := writeIssueActivities(writeCtx, tx, w.workspace, metadata.Activities, metadata.ActivityHistoryHeads); err != nil {
		return err
	}
	for resource, head := range metadata.ActivityHistoryHeads {
		if head.Type != "issue.updated" || !hasIssueActivityChanges(head.Metadata) {
			continue
		}
		if err := deleteIssueActivity(ctx, tx, w.workspace, resource, head.ID); err != nil {
			return err
		}
	}
	if err := inbox.writeChanged(writeCtx, tx, w.workspace, notifications, deliveries); err != nil {
		return err
	}
	if err := writeMetadataRecordUpserts(ctx, tx, w.workspace, scopes); err != nil {
		return err
	}
	if len(scopes) != 0 {
		tx.metadataWritten = true // The upserts leave this to their caller.
	}
	// Progress is rebuilt from the committed issue rows by its own job.
	stale, err := inputs.progressProjects(ctx, slices.Collect(maps.Values(previous)), metadata.Issues, storedMetadata.TeamSettings, nil)
	if err != nil {
		return err
	}
	tx.progressJobs = append(tx.progressJobs, stale...)
	output := &ResourceRead{store: s}
	defer output.Close()
	receipts := []domain.Issue{w.result, original}
	if err := projectLiveIssueLabels(ctx, tx, w.workspace, receipts, output); err != nil {
		return err
	}
	w.result = receipts[0]
	payload, before, err := issueUpdateEventFields(ctx, output, receipts[1], w.result, w.scope.Payload, recipients)
	if err != nil {
		return err
	}
	// The event leaves with the request. Its bytes must not outlive a lease.
	payload, before = slices.Clone(payload), slices.Clone(before)
	w.event = domain.DomainEvent{ID: idgen.New("evt_"), Type: "issue.updated", AggregateID: w.id, Payload: payload, PreviousValues: before, CreatedAt: time.Now().UTC()}
	realtime, err := s.encodeMetadataRealtimePayload(ctx, output, payload, w.result, w.event.Type)
	if err != nil {
		return err
	}
	w.realtime = slices.Clone(realtime)
	if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: w.event.ID, Type: w.event.Type, AggregateID: w.id, Payload: payload, PreviousValues: before, CreatedAt: w.event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: rows.workspaceID, WorkspaceKey: w.workspace}); err != nil {
		return err
	}
	if w.mutationKey != "" {
		if w.scope.RebaseVersion != nil && w.expected != nil && *w.expected == original.Version {
			receipt.rebaseVersion = w.result.Version
		}
		if err := writeChatMutationReceipt(ctx, tx, w.workspace, w.actor.ID, w.mutationKey, receipt); err != nil {
			return err
		}
	}
	if err := w.authority.CheckDeadline(); err != nil {
		return err
	}
	metadataWritten := tx.metadataWritten
	if err := commit(); err != nil {
		return err
	}
	if w.scope.RebaseVersion != nil {
		*w.scope.RebaseVersion = receipt.rebaseVersion
	}
	if metadataWritten {
		// The installed copy lacks the documents that moved with the issue.
		s.markUnpublished(w.workspace)
		s.dropMetadataCache(ctx, w.workspace)
	}
	return nil
}

func (w *issueRowWrite) persistChanges(writeCtx context.Context, tx *sqlTx, prior lockedIssueRows, metadata domain.Bootstrap, previous map[string]domain.Issue, changed []domain.Issue) error {
	s, locked := w.store, prior.rows
	// Only a status transition with distinct, unchanged locked preimages
	// can prepare history without another issue lock after the epoch.
	group := len(changed) > 1 && w.input.StateID != nil && tx.expectedEpoch == nil && prior.writes == tx.metadataWrites &&
		reflect.DeepEqual(w.input, domain.IssueUpdateInput{StateID: w.input.StateID, ExpectedVersion: w.input.ExpectedVersion})
	drop, _ := writeCtx.Value(issueFamilyWorkKey{}).(func())
	var scratch int
	if group {
		seen := make(map[string]bool, len(changed))
		for _, issue := range changed {
			old := previous[issue.ID]
			if seen[issue.ID] || old.ID != issue.ID || len(locked[issue.ID]) == 0 || len(locked[issue.ID]) > 64<<10 ||
				issue.Version != old.Version+1 || old.State.ID == issue.State.ID || issue.State.Type != "completed" && issue.State.Type != "canceled" {
				group = false
				break
			}
			work, err := metadataRecordEncodingWork(writeCtx, reflect.ValueOf(issue))
			decode, decodeErr := issueRecordDecodeWork(writeCtx, locked[issue.ID])
			if err != nil || decodeErr != nil || work > metadataWorkBytes()/2 || issue.AgentSessionID != old.AgentSessionID {
				group = false
				break
			}
			scratch = max(scratch, 2*work, int(decode))
			seen[issue.ID] = true
		}
	}
	group = group && s.issueGroupsFitPacket(writeCtx, tx, w.workspace, changed) && len(locked) != 0
	if group {
		// Reserve one row before writing history. An upsert can flush between rows.
		_, release, err := s.tryMetadataWork(writeCtx, scratch, true)
		group = err == nil
		if group {
			defer release()
			writeCtx = context.WithValue(writeCtx, issueFamilyWorkKey{}, &resourceReadAllowance{owners: 1, available: uint64(scratch)})
		}
	}
	if group {
		prepared := context.WithValue(writeCtx, legacyIssueHistoryPreparedKey{}, true)
		for part := range slices.Chunk(changed, 100) {
			if err := s.recordIssueFieldHistory(writeCtx, tx, w.workspace, part, locked); err != nil {
				return err
			}
			if _, err := s.writeIssueRecordBatch(prepared, tx, w.workspace, part, metadata, locked); err != nil {
				return err
			}
		}
	}
	if drop != nil {
		drop()
	}
	for _, issue := range changed {
		if !group {
			if err := s.writeIssueRecordLocked(writeCtx, tx, w.workspace, issue, prior, metadata); err != nil {
				return err
			}
		}
		w.written = append(w.written, issue.ID)
		if issue.ID != w.id && issue.Version != previous[issue.ID].Version {
			w.affected = append(w.affected, domain.IssueVersion{ID: issue.ID, Version: issue.Version})
		}
	}
	return nil
}

// checkLocks returns the changed issues, and asks for another attempt when the
// callback changed an issue or took up a reference that is not locked.
func (w *issueRowWrite) checkLocks(previous map[string]domain.Issue, issues []domain.Issue, locked map[string]bool, refs map[RecordKey]bool) ([]domain.Issue, error) {
	var changed []domain.Issue
	missing := false
	for _, issue := range issues {
		before := previous[issue.ID]
		if reflect.DeepEqual(before, issue) {
			continue
		}
		changed = append(changed, issue)
		if !locked[issue.ID] {
			w.extraIssues[issue.ID], missing = true, true
		}
		old := issueRefKeys(before)
		for key := range issueRefKeys(issue) {
			if !old[key] && !refs[key] {
				w.extraRefs[key], missing = true, true
			}
		}
	}
	if missing {
		return nil, ErrConcurrentWrite
	}
	return changed, nil
}

// documentScopes changes the derived team scope inside each locked document
// row and leaves every other stored byte of its fields alone.
func (w *issueRowWrite) documentScopes(ctx context.Context, tx *sqlTx, rows *issueRowInputs, before, after []domain.Document) ([]metadataRecordChange, error) {
	next, _ := documentScopes(before, after)
	var changes []metadataRecordChange
	for index, document := range next {
		if reflect.DeepEqual(document, before[index]) {
			continue
		}
		row, found := rows.rows[RecordKey{"documents", document.ID}]
		if !found {
			inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, w.workspace, "documents")
			if err != nil {
				return nil, err
			}
			if inline {
				return nil, ErrIssueWriteShape
			}
			return nil, ErrConcurrentWrite
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(row.Data, &fields); err != nil {
			return nil, err
		}
		delete(fields, "inheritedTeamIds")
		delete(fields, "issueTeamId")
		var err error
		if len(document.InheritedTeamIDs) != 0 {
			if fields["inheritedTeamIds"], err = json.Marshal(document.InheritedTeamIDs); err != nil {
				return nil, err
			}
		}
		if document.IssueTeamID != "" {
			if fields["issueTeamId"], err = json.Marshal(document.IssueTeamID); err != nil {
				return nil, err
			}
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		changes = append(changes, metadataRecordChange{field: "documents", key: document.ID, base: row.Data, raw: raw, order: row.Order, orderKnown: true})
	}
	return changes, nil
}

// issueInbox is what the issue's notifications and deliveries were when the
// callback read them.
type issueInbox struct {
	notifications     []domain.Notification
	deliveries        []domain.NotificationDelivery
	owner             *ResourceRead
	notices, channels map[contentRecordKey]lockedContentRow
}

type issueInboxWriteKey struct{}

func (b *issueInbox) writeChanged(ctx context.Context, tx *sqlTx, workspace string, notifications []domain.Notification, deliveries []domain.NotificationDelivery) error {
	defer b.owner.Close()
	ctx = context.WithValue(ctx, issueInboxWriteKey{}, true)
	var page *issueContentBatch
	release := func() {}
	defer func() { release() }()
	base := context.WithValue(ctx, inboxGroupLockKey{}, true)
	locked := base
	// Only a complete set of existing rows can share an upsert page.
	start := func(count, cached int) {
		store := issueRecordWriteAdmission(ctx)
		if count < 2 || count != cached || store == nil || b.owner == nil || b.owner.store != store || store.db != tx.database {
			return
		}
		pageCtx := context.WithValue(base, legacyContentWriteBudgetKey{}, store)
		page, release = issueContentPage(pageCtx, true)
		page.commentInbox = true
		locked = context.WithValue(pageCtx, issueContentPageKey{}, page)
	}
	finish := func() error {
		if page == nil {
			return nil
		}
		err := page.flush(locked, tx)
		release()
		page, release, locked = nil, func() {}, base
		return err
	}
	// Consume each comparison once. After a point lookup, another spelling
	// of the same database key could already have been written.
	write := func(rows map[contentRecordKey]lockedContentRow, kind, resource, id string, item any) error {
		key := contentRecordKey{resource, id}
		row, ok := rows[key]
		if !ok {
			if err := finish(); err != nil {
				return err
			}
			clear(rows)
			return writeContentRecord(ctx, tx, workspace, kind, resource, item)
		}
		delete(rows, key)
		var writes uint64
		err := page.writeRow(locked, tx, release, func() error {
			// A retry can follow a successful flush of earlier rows.
			writes = tx.metadataWrites
			before := row
			if page != nil && page.limit > 1 {
				before.batch = page
			}
			return writeContentRecord(locked, tx, workspace, kind, resource, item, before)
		})
		if tx.metadataWrites != writes || !errors.Is(err, ErrMetadataWorkBudget) {
			return err
		}
		b.notices, b.channels = nil, nil
		b.owner.Close()
		return writeContentRecord(ctx, tx, workspace, kind, resource, item)
	}
	writeKind := func(kind string, rows *map[contentRecordKey]lockedContentRow, count int, at func(int) (string, string, any)) error {
		start(count, len(*rows))
		probe := page == nil
		for i := 0; i < count; {
			resource, id, item := at(i)
			if probe && len(*rows) == 0 && count-i > 1 {
				n, err := insertIssueInboxPage(ctx, tx, workspace, kind, resource, i, count, at)
				if err != nil {
					return err
				}
				if n > 0 {
					i += n
					continue
				}
				probe = false // Avoid overlapping probes on a run of stored rows.
			}
			if err := write(*rows, kind, resource, id, item); err != nil {
				return err
			}
			i++
		}
		return finish()
	}
	if err := writeKind("notification", &b.notices, len(notifications), func(i int) (string, string, any) {
		n := notifications[i]
		return cmp.Or(n.IssueID, n.SourceID), n.ID, n
	}); err != nil {
		return err
	}
	return writeKind("delivery", &b.channels, len(deliveries), func(i int) (string, string, any) {
		return "", deliveries[i].ID, deliveries[i]
	})
}

// The loaded window cannot prove absence. Check one resource at a time and
// retain the point comparison for stored keys and ambiguous spellings.
func insertIssueInboxPage(ctx context.Context, tx *sqlTx, workspace, kind, resource string, start, count int, at func(int) (string, string, any)) (int, error) {
	store := issueRecordWriteAdmission(ctx)
	if store == nil || !store.BoundedMetadataEnabled() || store.db != tx.database || resource != "" && !plainContentKey.MatchString(resource) {
		return 0, nil
	}
	ctx = context.WithValue(ctx, legacyContentWriteBudgetKey{}, store)
	page, release := issueContentPage(ctx, true)
	defer release()
	if page.limit == 1 {
		return 0, nil
	}
	page.commentInbox = true
	ctx = context.WithValue(ctx, issueContentPageKey{}, page)
	limit := min(count-start, page.limit)
	if tx.dialect == "sqlite" {
		limit = min(limit, 90)
	}
	ids, seen := make([]string, 0, limit), map[string]bool{}
	size := 1024 + 2*(len(workspace)+len(resource))
	for i := range limit {
		r, id, _ := at(start + i)
		if r != resource || !plainContentKey.MatchString(id) || seen[strings.ToLower(id)] {
			break
		}
		size += 64 + 2*len(id)
		if tx.dialect == "mysql" && (tx.readImportPacket(ctx) != nil || size > tx.importPacket) {
			break
		}
		seen[strings.ToLower(id)] = true
		ids = append(ids, id)
	}
	if len(ids) < 2 {
		return 0, nil
	}
	where, args := bindList("id", ids)
	length := (&ResourceRead{store: store}).byteLength("data")
	var largest sql.NullInt64
	query := "SELECT MAX(" + length + ") FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND " + where
	if err := tx.QueryRowContext(ctx, query, append([]any{workspace, kind, resource}, args...)...).Scan(&largest); err != nil || largest.Valid {
		return 0, err
	}
	for i, id := range ids {
		_, _, item := at(start + i)
		if err := tx.admitStatementWriteBytes(len(contentRecordUpsertSuffix)); err != nil {
			return 0, err
		}
		write := func() error { return insertInboxRow(ctx, tx, workspace, kind, resource, id, item, store, page) }
		if err := page.writeRow(ctx, tx, release, write); err != nil {
			return 0, err
		}
	}
	return len(ids), page.flush(ctx, tx)
}

func loadIssueInbox(ctx context.Context, tx *sqlTx, workspace, id string) (issueInbox, error) {
	inbox := issueInbox{notifications: []domain.Notification{}}
	tx.inboxReads = make(map[contentRecordKey]inboxRead)
	rows, err := tx.QueryContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? ORDER BY created_at DESC LIMIT 1000`, workspace, id)
	if err != nil {
		return inbox, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var item domain.Notification
		if err := rows.Scan(&raw); err != nil {
			return inbox, err
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return inbox, err
		}
		fields, readAt, _ := occurrenceFingerprint(raw)
		tx.inboxReads[contentRecordKey{id, item.ID}] = inboxRead{fields: fields, read: readAt != nil}
		inbox.notifications = append(inbox.notifications, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return inbox, err
	}
	inbox.deliveries, err = issueNotificationDeliveries(ctx, tx, workspace, inbox.notifications)
	return inbox, err
}

// lockChanged returns only the new and changed records. It locks the stored
// rows of the changed ones and requires that they are still what the callback
// read: the recipient may have read, snoozed or archived one meanwhile, and
// a delivery may have been sent.
func (b *issueInbox) lockChanged(ctx context.Context, tx *sqlTx, workspace string, notifications []domain.Notification, deliveries []domain.NotificationDelivery) ([]domain.Notification, []domain.NotificationDelivery, error) {
	changedDeliveries, storedDeliveries := changedRecords(b.deliveries, deliveries, func(item domain.NotificationDelivery) string { return item.ID })
	changed, stored := changedRecords(b.notifications, notifications, func(item domain.Notification) string { return item.ID })
	if err := lockUnchangedContent(ctx, tx, workspace, "delivery", storedDeliveries, func(domain.NotificationDelivery) string { return "" }, nil, b.owner, &b.channels); err != nil {
		return nil, nil, err
	}
	resource := func(item domain.Notification) string { return cmp.Or(item.IssueID, item.SourceID) }
	// A read alone can start a fresh occurrence under the existing lock.
	// Other changes need another callback before locking the policy epoch.
	resolve := func(key contentRecordKey, raw []byte) bool {
		i := slices.IndexFunc(changed, func(n domain.Notification) bool {
			return n.ID == key.id && resource(n) == key.resource
		})
		return i >= 0 && resolveIssueRead(ctx, key, tx.inboxReads[key], raw, &changed[i])
	}
	err := lockUnchangedContent(ctx, tx, workspace, "notification", stored, resource, resolve, b.owner, &b.notices)
	return changed, changedDeliveries, err
}

func changedRecords[T any](before, after []T, id func(T) string) (changed []T, stored map[string]T) {
	known := make(map[string]T, len(before))
	for _, item := range before {
		known[id(item)] = item
	}
	stored = map[string]T{}
	for _, item := range after {
		old, exists := known[id(item)]
		if exists && reflect.DeepEqual(old, item) {
			continue
		}
		changed = append(changed, item)
		if exists {
			stored[id(item)] = old
		}
	}
	return changed, stored
}

func lockUnchangedContent[T any](ctx context.Context, tx *sqlTx, workspace, kind string, stored map[string]T, resource func(T) string, resolve func(contentRecordKey, []byte) bool, owner *ResourceRead, locked *map[contentRecordKey]lockedContentRow) error {
	// The optional allowance covers one kind's keys and retained driver
	// copies. Keep the point reader for oversized or unadmitted bodies.
	columns := "id,data"
	room := 0
	if owner != nil && owner.store.db == tx.database && len(stored) > 0 {
		// Allow for the actor and group metadata in addition to delivery fields.
		cost := min(issueContentPageBytes, 64<<10+(8<<10)*len(stored))
		if _, release, err := owner.store.tryMetadataWork(ctx, cost, true); err == nil {
			owner.release = append(owner.release, release)
			columns += ",record_version,resource_id"
			*locked = make(map[contentRecordKey]lockedContentRow)
			room = cost
		}
	}
	byResource := map[string][]string{}
	for id, item := range stored {
		byResource[resource(item)] = append(byResource[resource(item)], id)
	}
	table, order := "workspace_content_records", rowLockOrder(tx.dialect, "id")
	if tx.dialect == "mysql" {
		table += " FORCE INDEX (PRIMARY)"
	}
	for _, resource := range slices.Sorted(maps.Keys(byResource)) {
		ids := byResource[resource]
		slices.Sort(ids)
		for part := range slices.Chunk(ids, recordFenceBatch) {
			where, args := bindList("id", part)
			rows, err := tx.QueryContext(ctx, `SELECT `+columns+` FROM `+table+` WHERE workspace_key=? AND kind=? AND resource_id=? AND `+where+` ORDER BY `+order+fenceLock(tx, true), append([]any{workspace, kind, resource}, args...)...)
			if err != nil {
				return err
			}
			same := 0
			for rows.Next() {
				var id string
				var raw []byte
				var item T
				var version int
				var physical string
				dest := []any{&id, &raw}
				if *locked != nil {
					dest = append(dest, &version, &physical)
				}
				if err := rows.Scan(dest...); err != nil {
					rows.Close()
					return err
				}
				if err := json.Unmarshal(raw, &item); err != nil {
					rows.Close()
					return err
				}
				key := contentRecordKey{resource, id}
				if reflect.DeepEqual(item, stored[id]) || resolve != nil && resolve(key, raw) {
					same++
					cost := 512 + 4*(cap(raw)+len(id)+len(resource))
					if *locked != nil && physical == resource && cost <= room && len(raw) <= metadataWorkBytes()/8 &&
						StripNUL(id) == id && StripNUL(resource) == resource {
						(*locked)[key] = lockedContentRow{raw: raw, version: version, exists: true}
						room -= cost
					}
				}
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			if same != len(part) {
				return ErrConcurrentWrite
			}
		}
	}
	return nil
}

// updateIssueRows runs the write until it no longer conflicts with another
// write of the same records.
func (s *SQLiteStore) updateIssueRows(ctx context.Context, workspace, id string, expected *int64, scope IssueMutationScope, mutate func(*domain.Bootstrap, *domain.Issue) error) (domain.Issue, error) {
	w, err := s.newIssueRowWrite(ctx, workspace, id, expected, scope, mutate)
	if err != nil {
		return domain.Issue{}, err
	}
	// Reads cannot use up the memory reserved for writes.
	err = mutationAttempts(withCriticalAdmission(ctx), fullMutationAttempts, func(ctx context.Context) error {
		return s.retryMetadataWriteWork(ctx, w.apply)
	}, nil)
	if err != nil && !MayHaveCommitted(err) {
		// Nothing is written. A statement that lost its transaction to the
		// ended request may not say so itself.
		err = PreWriteDatabaseError(errors.Join(err, ctx.Err()))
	}
	if errors.Is(err, ErrBoundedMetadataCoverage) {
		err = ErrIssueWriteShape
	}
	return s.finishIssueUpdate(ctx, workspace, id, w.result, w.written, w.affected, w.event, w.realtime, err)
}
