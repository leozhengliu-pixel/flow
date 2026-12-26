package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"weak"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// Only the summary edit can use this contract. A non-nil empty slice also
// means an edit, so inspecting the keys of the marshalled input is unsafe.
func (s *SQLiteStore) scopedProjectSummary(ctx context.Context, workspace, event, id string, payload any, scope MetadataRecordScope) (string, bool) {
	input, ok := payload.(domain.ProjectMutationInput)
	if !ok || event != "project.updated" || input.Summary == nil ||
		!reflect.DeepEqual(input, domain.ProjectMutationInput{Summary: input.Summary}) ||
		!s.SmallRecordWritesEnabled() || workspace == "" || !scopedSelectionWrite(ctx) ||
		id == "" || !utf8.ValidString(id) || !validMetadataKey(RecordKey{"projects", id}) ||
		len(scope.Read)+len(scope.Fields) != 0 || len(scope.Write) != 1 || scope.Write[0] != (RecordKey{"projects", id}) ||
		!utf8.ValidString(*input.Summary) || strings.ContainsRune(*input.Summary, 0) || len(*input.Summary) > MetadataRecordPageMaxBytes {
		return "", false
	}
	plan, _ := ctx.Value(postCommitPlanKey{}).(*PostCommitPlan)
	_, fields := metadataFieldsFromContext(ctx)
	_, records := metadataRecordScopeFromContext(ctx)
	_, content := mutationScopeFromContext(ctx)
	if plan == nil || plan.event != event || len(plan.jobs) != 0 || CompletesPostCommitWork(ctx) ||
		fields || records || content || UsesIssueRecordMutations(ctx) || metadataScopeResolver(ctx) != nil ||
		projectRecordSelectionEnabled(ctx) || len(metadataAppendKinds(ctx)) != 0 ||
		ctx.Value(metadataTimestampInputsKey{}) != nil || ctx.Value(metadataTimestampOperationKey{}) != nil ||
		ctx.Value(projectResourceCredentialKey{}) != nil {
		return "", false
	}
	actor, ok := actorFromContext(ctx)
	if !ok || actor.ID == "" || actor.App || actor.Via != nil {
		return "", false
	}
	// HTTP requests must carry the original session. Internal callers
	// without an audit request still have to prove active membership.
	if audit, ok := AuditRequestFrom(ctx); ok {
		session, ok := ctx.Value(projectResourceSessionKey{}).(projectResourceSession)
		if !ok || session.token == "" || session.methodAllowed == nil || audit.ActorType != AuditActorUser || audit.UserID != actor.ID || audit.ActorID != actor.ID {
			return "", false
		}
	}
	return *input.Summary, true
}

var errProjectSummaryScope = errors.New("project summary needs the general scoped writer")

// TryProjectSummary returns false only before the edit callback. HTTP callers
// must restore ordinary freshness and authorization before a general write.
func (s *SQLiteStore) TryProjectSummary(ctx context.Context, workspace, workspaceID, id string, input domain.ProjectMutationInput, scope MetadataRecordScope, mutate func(*domain.Bootstrap) error) (bool, error) {
	summary, ok := s.scopedProjectSummary(ctx, workspace, "project.updated", id, input, scope)
	if !ok || workspaceID == "" {
		return false, nil
	}
	return s.writeProjectSummary(ctx, workspace, workspaceID, id, summary, mutate)
}

// Release the preparation connection before rechecking inputs in the write transaction.
func (s *SQLiteStore) writeProjectSummary(ctx context.Context, workspace, workspaceID, id, summary string, mutate func(*domain.Bootstrap) error) (handled bool, err error) {
	if mutationTraceFrom(ctx) == nil {
		var trace *mutationTrace
		ctx, trace = startMutationTrace(ctx)
		defer func() { trace.report(workspace, "project.updated", err) }()
	}
	traceStart(ctx, "project-summary")
	ctx = telemetry.WithWork(ctx, telemetry.WorkWrite)
	defer telemetry.BeginMutation(ctx, "project.updated").End()
	ctx = trackMetadataWorkDemand(ctx)
	// Check the local default before opening either SQL transaction.
	// A workspace switch still uses the original ordered account write.
	s.mu.RLock()
	localDefault := s.lastWorkspaceKey == workspace
	s.mu.RUnlock()
	// A retry revalidates the actor but must not treat another request's
	// later workspace selection as an instruction to switch back.
	keepSelection := false
	called := false
	// Bind the project body, directory and root image to the versions
	// read with the header. SQLite already pins reads in its transaction.
	// End this snapshot before the callback. The write transaction below
	// must still lock and check current rows, including the session.
	initial := s.recordTxOptions()
	if s.dialect != "sqlite" {
		initial = metadataReadOptions(s.dialect)
	} else if s.standaloneSQLite() {
		initial = sqlitePreparation
	}
	err = s.smallRecordAttempts(ctx, workspace, false, initial, func(ctx context.Context, a *smallRecordAttempt) error {
		if workspaceID != "" && workspaceID != a.base.workspaceID {
			return ErrResourceAccessChanged
		}
		f, err := a.readProjectResourceFence(ctx, id, true)
		if err == nil && f == nil && called {
			return a.refuseDeletedProject(ctx, mutate)
		}
		if errors.Is(err, ErrMetadataFieldInline) || err == nil && f == nil {
			return errProjectSummaryScope
		}
		if err != nil {
			return err
		}
		a.base.revision = f.revision
		// The answer uses the team policy from admission. A retry with
		// another epoch needs a new admission as well as a new preimage.
		authority := writeAuthorityFrom(ctx)
		if authority != nil && (authority.workspaceID != a.base.workspaceID || authority.epoch != f.generation+":"+strconv.FormatInt(f.epoch.Int64, 10)) {
			return ErrResourceAccessChanged
		}
		f.summarySnapshot = true
		var actor domain.Bootstrap
		if err := f.authorize(ctx, a, &actor); err != nil {
			return err
		}
		var selected bool
		var projectRaw []byte
		prior, versions, err := f.summaryInputs(ctx, a, &actor, &selected, &projectRaw)
		if err != nil {
			return err
		}
		if !called {
			keepSelection = localDefault && selected
		}
		// The callback and events use the session actor. Joining the
		// directory is independent of changing the workspace default.
		if keepSelection && f.member != nil {
			if f.member.insert {
				f.member.directoryOnly = true
			} else {
				f.member = nil
			}
		} else if !keepSelection && f.checkSummaryProfile && f.member == nil {
			// An explicit workspace switch must persist and install the
			// account selection even for the stored viewer.
			f.member = &summaryMemberWrite{prior: actor.Viewer}
		}
		// A scoped callback sees all current team grants. The subset used
		// to authorize this project is insufficient for that contract.
		actor.ViewerTeamIDs = []string{}
		if err := a.readMemberTeams(ctx, actor.Viewer.ID, func(id string) {
			actor.ViewerTeamIDs = append(actor.ViewerTeamIDs, id)
		}); err != nil {
			return err
		}
		f.checkActorTeams = true
		if err := a.tx.Rollback(); err != nil {
			return err
		}
		actor.Users = []domain.User{actor.Viewer}
		actor.Projects = []domain.Project{prior}
		next := exactCopyValue(reflect.ValueOf(actor)).Interface().(domain.Bootstrap)
		called = true
		err = mutate(&next)
		unchanged := errors.Is(err, ErrNoMutation)
		if err != nil && !unchanged {
			return err
		}
		if len(next.Projects) != 1 || len(ctx.Value(postCommitPlanKey{}).(*PostCommitPlan).jobs) != 0 {
			return ErrMetadataRecordQuery
		}
		updated := next.Projects[0]
		expected := prior
		expected.Summary = summary
		if !unchanged {
			expected.UpdatedAt = updated.UpdatedAt
		}
		actor.Projects[0] = expected
		if !reflect.DeepEqual(actor, next) || unchanged && prior.Summary != summary {
			return ErrMetadataRecordQuery
		}
		traceMark(ctx, "callback")
		// Compute offsets in the pinned preimage outside both transactions.
		// A retry always reads the body and project version together again.
		var patch func() error
		if !unchanged {
			patch, err = a.prepareSummaryPatch(ctx, f.physicalKey(), projectRaw, updated)
			if err != nil {
				return err
			}
		}
		installOnly := s.writeMu.shared == nil && (f.member == nil || keepSelection)
		locked := !installOnly
		if locked {
			if err := s.writeMu.LockContext(ctx); err != nil {
				return err
			}
			traceLocked(ctx)
		}
		unlock := func() {
			if locked {
				traceUnlocked(ctx)
				s.writeMu.Unlock()
				locked = false
			}
		}
		defer unlock()
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		a.tx = tx
		defer func() { _ = a.tx.Rollback() }()
		lock := func() error {
			if err := f.lockRecords(ctx, a, actor); err != nil {
				return err
			}
			writing := ""
			if f.member != nil && f.member.insert {
				writing = "users"
			}
			if err := lockFieldVersions(a.tx, workspace, []string{"users", "projectStatuses"}, versions, writing); err != nil {
				return err
			}
			return f.lockPolicy(ctx, a, actor)
		}
		if unchanged {
			if err := lock(); err != nil {
				return err
			}
			return ErrNoMutation
		}
		if err := f.checkSummaryPreparation(ctx, a, actor); err != nil {
			return err
		}
		// A local peer may have installed a different project during the
		// callback. Retain the new image until the install compares it
		// again. Keep the original SQL stamp and all version checks.
		current, err := s.retainMetadataLogicalSource(ctx, a.workspace)
		if err != nil {
			return err
		}
		if current.Stamp().workspaceID != a.base.workspaceID {
			current.Release()
			return ErrResourceAccessChanged
		}
		a.owner.source.Release()
		a.source, a.owner.source = current, current
		candidate, err := f.summaryCandidate(ctx, a, updated)
		if err != nil {
			return err
		}
		if f.member != nil {
			rotated, err := f.member.candidate(ctx, a, candidate, actor.Viewer)
			candidate.Release()
			if err != nil {
				return err
			}
			candidate = rotated
		}
		a.fenceRecipients = true
		// The next local writer needs the installed source and policy.
		// Event numbering has its own database lock and still precedes delivery.
		a.summaryInstall = installOnly
		// The patch changes one project record. Bind this proof to the
		// single expected advance. Only a committed, exact installation
		// can match it, never a partial projection or a missed peer.
		if installOnly && (f.member == nil || !f.member.insert) && a.source.certifiesSplitSave(a.base) {
			candidate.splitSave = a.base
			candidate.splitSave.revision++
			if f.member == nil && s.dialect != "sqlite" {
				candidate.summary = &saveSummaryProof{base: a.base, id: id, epoch: f.generation + ":" + strconv.FormatInt(f.epoch.Int64, 10), source: weak.Make(candidate)}
			}
		}
		if !installOnly {
			a.afterInstall = unlock
		}
		return a.commitResolvedEvent(ctx, candidate, "project.updated", id, domain.ProjectMutationInput{Summary: &summary}, func(before bool) (metadataAggregateNode, error) {
			if before {
				return metadataAggregateNativeNode{reflect.ValueOf(prior)}, nil
			}
			return metadataAggregateNativeNode{reflect.ValueOf(updated)}, nil
		}, func() error {
			if err := lock(); err != nil {
				return err
			}
			err := a.tx.checkProjectWriter(ctx, a.workspace)
			if err != nil {
				return err
			}
			if a.tx.projectRoot.id != a.base.workspaceID {
				return ErrConcurrentWrite
			}
			a.recordFenced = true
			traceMark(ctx, "summary-fenced")
			if err := patch(); err != nil {
				return err
			}
			// The canonical row stays locked by this transaction until commit.
			// Only this exact postimage may be projected before the checkpoint.
			if !f.blob {
				a.tx.patchedProject = &recordJournalDirty{workspace: workspace, field: "projects", id: id, source: "workspace_metadata_records"}
			}
			if f.member != nil {
				if err := f.member.persist(ctx, a, actor.Viewer); err != nil {
					return err
				}
			}
			// MySQL installations without search triggers need this write in
			// the same transaction. Read the actual postimage, preserving
			// unknown legacy search fields and the database's JSON encoding.
			var raw []byte
			if err := a.tx.QueryRowContext(ctx, "SELECT "+projectRecordWithoutProgressSQL(a.tx.dialect)+" FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", workspace, f.physicalKey()).Scan(&raw); err != nil {
				return err
			}
			cost, err := metadataAggregatePayloadJSONWork(ctx, raw)
			if err != nil {
				return err
			}
			if err := a.owner.reserve(ctx, cost+uint64(len(raw))*8+1024); err != nil {
				return err
			}
			return syncMetadataSearchDocument(ctx, a.tx, workspace, "projects", id, raw)
		}, func() error {
			if authority != nil {
				if err := authority.CheckDeadline(); err != nil {
					return err
				}
			}
			// The session row is locked, but wall-clock expiry need not
			// change any counter while the journal or search index is written.
			if f.expires != nil && !f.expires.After(time.Now()) {
				return ErrAuthForbidden
			}
			if session, ok := ctx.Value(projectResourceSessionKey{}).(projectResourceSession); ok {
				if expires, ok := a.tx.projectSessionExpiry(session.token, actor.Viewer.ID); ok {
					if !expires.After(time.Now()) {
						return ErrAuthForbidden
					}
					return nil
				}
				err := lockDocumentEditorSession(ctx, a.tx, session.token, actor.Viewer.ID)
				if errors.Is(err, ErrAuthExpired) {
					return ErrAuthForbidden // As before the edit.
				}
				return err
			}
			return nil
		})
	})
	if errors.Is(err, errProjectSummaryScope) {
		if called {
			return true, ErrDatabaseWriteBusy
		}
		return false, nil
	}
	return true, err
}

// The project was deleted after the callback had seen it. Let the callback
// answer as for an unknown project, but only while the caller's access holds.
func (a *smallRecordAttempt) refuseDeletedProject(ctx context.Context, mutate func(*domain.Bootstrap) error) error {
	if authority := writeAuthorityFrom(ctx); authority != nil {
		epoch, err := readAuthzEpoch(ctx, a.tx, a.base.workspaceID)
		if err != nil {
			return err
		}
		if authority.workspaceID != a.base.workspaceID || authority.epoch != epoch {
			return ErrResourceAccessChanged
		}
	}
	var actor domain.Bootstrap
	if err := (&projectResourceFence{summarySnapshot: true}).authorize(ctx, a, &actor); err != nil {
		return err
	}
	if err := a.tx.Rollback(); err != nil {
		return err
	}
	if err := mutate(&domain.Bootstrap{}); err != nil {
		return err
	}
	return ErrDatabaseWriteBusy
}

// A queued writer may have lost its race before opening the write
// transaction. Reject only known conflicts here, before preparing the
// publication, event, and journal. A matching sample proves nothing:
// lock still validates every input (including the session) before commit.
func (f *projectResourceFence) checkSummaryPreparation(ctx context.Context, a *smallRecordAttempt, actor domain.Bootstrap) error {
	var root, project int64
	var epoch sql.NullInt64
	query := `SELECT b.version,p.version,e.epoch FROM record_versions b
		JOIN record_versions p ON p.workspace_key=b.workspace_key AND p.field='projects' AND ` + a.store.metadataRecordKeyEquals("p.record_key", "?") + `
		JOIN record_journal_mode m ON m.id=1 AND m.enabled=1 AND m.capturing=1 AND m.generation=?
		LEFT JOIN workspace_authz_epochs e ON e.workspace_id=?
        WHERE b.workspace_key=? AND b.field='@core' AND b.record_key='root' AND b.deleted=0 AND p.deleted=0`
	err := a.tx.QueryRowContext(ctx, query, f.project.ID, f.generation, a.base.workspaceID, a.workspace).Scan(&root, &project, &epoch)
	if errors.Is(err, sql.ErrNoRows) {
		// Leave missing records, legacy SQLite blob keys and journal
		// transitions to the full fence, which handles all representations.
		return nil
	}
	if err != nil {
		return err
	}
	if root != f.root {
		traceMark(ctx, "summary-stale-root")
		return ErrConcurrentWrite
	}
	if project != f.version {
		traceMark(ctx, "summary-stale-project")
		return &errRecordVersionConflict{keys: []metadataRecordKey{{"projects", f.project.ID}}}
	}
	if f.epoch.Valid && epoch.Valid && epoch.Int64 > f.epoch.Int64 {
		if writeAuthorityFrom(ctx) != nil {
			return ErrResourceAccessChanged
		}
		// Preserve the same error precedence as the final fence, even
		// on the last retry. A suspended member must still be denied.
		if err := f.lockActor(ctx, a, actor); err != nil {
			return err
		}
		traceMark(ctx, "summary-stale-epoch")
		return ErrConcurrentWrite
	}
	return nil
}

func (f *projectResourceFence) summaryCandidate(ctx context.Context, a *smallRecordAttempt, updated domain.Project) (*metadataLogicalSource, error) {
	if a.source.Stamp() != a.base || a.source.behind.Load() {
		candidate, err := f.candidate(ctx, a, updated)
		if err != nil {
			return nil, err
		}
		// Fork replaces an existing ID at its local ordinal. The peer's
		// SQL order can differ after deletion and recreation. Keep only
		// lookup data here, never a display proof for a lagging directory.
		field, _, _ := metadataLogicalField("projects")
		if prior := a.source.fields[field].documentProjectIndex(); prior != nil {
			var changes []residentRecordChange
			switch matches := prior.projects[updated.ID]; len(matches) {
			case 0:
				// A peer created the project. Decode the new row from the
				// candidate without assuming an insertion position.
			case 1:
				changes = []residentRecordChange{{field: "projects", ordinal: matches[0], after: updated}}
			default:
				return candidate, nil
			}
			if _, err := buildDocumentProjectIndex(ctx, candidate, prior, changes, false); err != nil {
				candidate.Release()
				return nil, err
			}
		}
		return candidate, nil
	}
	ordinal, _, err := findProjectWriteNode(ctx, a.source, updated.ID)
	if err != nil {
		return nil, err
	}
	candidate, err := a.replaceFields(ctx, "projects", ordinal, map[string]reflect.Value{"Summary": reflect.ValueOf(updated.Summary), "UpdatedAt": reflect.ValueOf(updated.UpdatedAt)})
	if err != nil {
		return nil, err
	}
	if err := keepSummaryProjectIndex(ctx, a.source, candidate, updated); err != nil {
		candidate.Release()
		return nil, err
	}
	return candidate, nil
}

// The root and project versions are captured by the resource fence. Sample
// both cold collection counters before loading the selected display records.
func (f *projectResourceFence) summaryInputs(ctx context.Context, a *smallRecordAttempt, actor *domain.Bootstrap, current *bool, projectRaw *[]byte) (domain.Project, map[string]int64, error) {
	var empty domain.Project
	var viewer, workspace []byte
	var users, statuses sql.NullInt64
	var selected sql.NullString
	var eligible bool
	var split int
	s := a.store
	q := "SELECT " + s.jsonText("w.data", "viewer") + "," + s.jsonText("w.data", "workspace") + ",u.version,p.version,CASE WHEN " +
		journalNoInlineArraySQL(s.dialect, "w.data", "users") + " AND " + journalNoInlineArraySQL(s.dialect, "w.data", "projectStatuses") +
		" AND " + s.jsonText("w.data", metadataCollectionsKey+".users") + "='array' AND " + s.jsonText("w.data", metadataCollectionsKey+".projectStatuses") + `='array' THEN 1 ELSE 0 END,
		(SELECT last_workspace_key FROM account_state WHERE id=1),
		CASE WHEN EXISTS (` + eligibleViewer + ` AND v.workspace_id=w.workspace_id AND v.user_id=` + s.jsonText("w.data", "viewer.id") + `) THEN 1 ELSE 0 END
		FROM workspace_states w LEFT JOIN metadata_field_versions u ON u.workspace_key=w.workspace_key AND u.field='users'
		LEFT JOIN metadata_field_versions p ON p.workspace_key=w.workspace_key AND p.field='projectStatuses'
		WHERE w.workspace_key=? AND w.workspace_id=? AND ` + metadataByteLength(s.dialect, "w.data") + "<=?"
	if err := a.tx.QueryRowContext(ctx, q, a.workspace, a.base.workspaceID, MetadataRecordPageMaxBytes).Scan(&viewer, &workspace, &users, &statuses, &split, &selected, &eligible); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return empty, nil, errProjectSummaryScope
		}
		return empty, nil, err
	}
	*current = selected.Valid && selected.String == a.workspace
	if split != 1 {
		traceMark(ctx, "summary-fallback-inline")
		return empty, nil, errProjectSummaryScope
	}
	versions := map[string]int64{}
	if users.Valid {
		versions["users"] = users.Int64
	}
	if statuses.Valid {
		versions["projectStatuses"] = statuses.Int64
	}
	if err := a.owner.reserve(ctx, 16*uint64(len(viewer)+len(workspace))+8192); err != nil {
		return empty, nil, err
	}
	var installed domain.User
	if err := json.Unmarshal(viewer, &installed); err != nil {
		return empty, nil, err
	}
	if _, session := ctx.Value(projectResourceSessionKey{}).(projectResourceSession); session {
		if err := f.checkPreparedAccount(ctx, a, actor.Viewer); err != nil {
			return empty, nil, err
		}
		f.checkSummaryProfile = true
	}
	// Only the scoped writer decides, under the root lock, whether an editor
	// replaces a stored viewer who left. An active one always stays.
	if !eligible && installed.ID != actor.Viewer.ID {
		return empty, nil, errProjectSummaryScope
	}
	if !resourceWireEqual(installed, actor.Viewer) {
		if _, session := ctx.Value(projectResourceSessionKey{}).(projectResourceSession); !session ||
			installed.ID == actor.Viewer.ID || !validMetadataKey(RecordKey{"users", actor.Viewer.ID}) || !utf8.ValidString(actor.Viewer.ID) {
			traceMark(ctx, "summary-fallback-viewer")
			return empty, nil, errProjectSummaryScope
		}
		f.member = &summaryMemberWrite{prior: installed}
	}
	if err := json.Unmarshal(workspace, &actor.Workspace); err != nil {
		return empty, nil, err
	}
	if actor.Workspace.ID != a.base.workspaceID || actor.Workspace.URLKey != a.workspace {
		return empty, nil, ErrResourceAccessChanged
	}

	// A partial candidate must carry the complete project and its historical
	// arrays. Never rebuild it from the resource writer's abbreviated header.
	read := func(field string, key any, target any) error {
		var raw []byte
		err := a.tx.QueryRowContext(ctx, "SELECT CASE WHEN "+metadataByteLength(s.dialect, "data")+"<=? THEN data END FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", MetadataRecordPageMaxBytes, a.workspace, field, key).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			traceMark(ctx, "summary-fallback-missing-"+field)
			return errProjectSummaryScope
		}
		if err != nil {
			return err
		}
		if raw == nil && field == "projects" {
			var size int64
			q := "SELECT " + metadataByteLength(s.dialect, "data") + " FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?"
			if err := a.tx.QueryRowContext(ctx, q, a.workspace, key).Scan(&size); err != nil {
				return err
			}
			// Even a plain string needs 16 bytes of decoding work per byte
			// for each of the three images below. Reject before allocation.
			if size <= MetadataRecordPageMaxBytes || size > int64(metadataWorkBytes()/(3*16+8)) {
				return ErrMetadataWorkBudget
			}
			if err := a.owner.reserve(ctx, uint64(size)+3*MetadataRecordPageMaxBytes); err != nil {
				return err
			}
			reader := canonicalMetadataReader{ctx: ctx, tx: a.tx, workspace: a.workspace,
				key: RecordKey{"projects", f.project.ID}, blobKey: f.blob, size: size, pageBytes: MetadataRecordPageMaxBytes}
			raw = make([]byte, size)
			if _, err := io.ReadFull(&reader, raw); err != nil {
				return err
			}
		}
		if raw == nil {
			traceMark(ctx, "summary-fallback-row-size")
			return errProjectSummaryScope
		}
		if field == "projects" {
			*projectRaw = raw
		}
		work, err := metadataAggregatePayloadJSONWork(ctx, raw)
		if err != nil {
			return err
		}
		if err := a.owner.reserve(ctx, work*3+uint64(len(raw))*8+1024); err != nil {
			return err
		}
		return unmarshalMetadataRecord(raw, target)
	}
	var project domain.Project
	if err := read("projects", f.physicalKey(), &project); err != nil {
		return empty, nil, err
	}
	if project.ID != f.project.ID || !reflect.DeepEqual(project.TeamIDs, f.project.TeamIDs) {
		return empty, nil, ErrConcurrentWrite
	}
	// Preserve stored history and description markers, even on an
	// older row. Only summary and updatedAt are replaced in SQL.
	data := domain.Bootstrap{Projects: []domain.Project{project}}
	seen := map[string]bool{}
	if f.member != nil {
		if err := f.member.readDirectory(ctx, a, actor.Viewer); err != nil {
			return empty, nil, err
		}
		// The old callback refreshes project references before inserting a
		// joining member. A missing actor must not rewrite a legacy reference.
		seen[actor.Viewer.ID] = true
		if !f.member.insert {
			data.Users = append(data.Users, actor.Viewer)
		}
	}
	for _, ref := range []*domain.User{&actor.Viewer, project.Lead, project.Creator} {
		if ref == nil || seen[ref.ID] {
			continue
		}
		var user domain.User
		if err := read("users", ref.ID, &user); err != nil {
			return empty, nil, err
		}
		if user.ID != ref.ID || user.ID == actor.Viewer.ID && !resourceWireEqual(user, actor.Viewer) {
			traceMark(ctx, "summary-fallback-user")
			return empty, nil, errProjectSummaryScope
		}
		seen[user.ID] = true
		data.Users = append(data.Users, user)
	}
	if project.Status.ID != "" {
		var status domain.ProjectStatus
		if err := read("projectStatuses", project.Status.ID, &status); err != nil {
			return empty, nil, err
		}
		if status.ID != project.Status.ID {
			return empty, nil, errProjectSummaryScope
		}
		data.ProjectStatuses = []domain.ProjectStatus{status}
	}
	refreshDisplayReferences(&data)
	if len(data.ProjectStatuses) == 1 {
		data.Projects[0].Status = data.ProjectStatuses[0]
	}
	for i := range data.Projects[0].Resources {
		if data.Projects[0].Resources[i].PinnedTeamIDs == nil {
			data.Projects[0].Resources[i].PinnedTeamIDs = []string{}
		}
	}
	// Keep the row's own count when the copy is behind. Never enumerate
	// issues outside this actor's visible teams, or write a derived count.
	// An exact generation can already hold its authorized display count.
	if a.source.Stamp() == a.base && !a.source.behind.Load() {
		_, node, err := findProjectWriteNode(ctx, a.source, project.ID)
		if err != nil {
			return empty, nil, err
		}
		header, err := a.owner.projectNode(ctx, node, "IssueCount")
		if err != nil {
			return empty, nil, err
		}
		data.Projects[0].IssueCount = header.Interface().(domain.Project).IssueCount
	}
	return data.Projects[0], versions, nil
}
