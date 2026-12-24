package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Editor requests use a SQL snapshot or the copy at a checked revision.
// Both use the same per-document commit fence.
// Other resident mutations still use the legacy display and viewer protocol.

// Resident write counters (load measurement and tests).
var (
	residentWritesMade     atomic.Int64
	residentWritesFellBack atomic.Int64
	residentOrdinalWalks   atomic.Int64
	residentWriteReasons   sync.Map // reason -> *atomic.Int64
	residentSaveLookups    sync.Map // outcome -> *atomic.Int64
)

func countSaveLookup(outcome string) {
	count, _ := residentSaveLookups.LoadOrStore(outcome, new(atomic.Int64))
	count.(*atomic.Int64).Add(1)
}

// ResidentWriteStatsForTesting reports the resident write counters, with the
// fallback reasons as "fallback:<reason>" and how document saves found their
// projects as "project-index.<outcome>". "installed-copy.used" and ".moved"
// count those prepared from the copy, and those that then had to read again.
// "save-unpublished.<reason>" counts those that left the copy without the save.
func ResidentWriteStatsForTesting() map[string]int64 {
	stats := map[string]int64{"made": residentWritesMade.Load(), "fellBack": residentWritesFellBack.Load(), "ordinalWalks": residentOrdinalWalks.Load()}
	residentWriteReasons.Range(func(key, value any) bool {
		stats["fallback:"+key.(string)] = value.(*atomic.Int64).Load()
		return true
	})
	residentSaveLookups.Range(func(key, value any) bool {
		stats[key.(string)] = value.(*atomic.Int64).Load()
		return true
	})
	return stats
}

// residentWriteBeforeCommit runs between a resident write's preparation and
// its commit (tests).
var residentWriteBeforeCommit atomic.Pointer[func()]

// SetResidentWriteBeforeCommitForTesting installs hook to run between a
// resident write's preparation and its commit, and returns a restore
// function.
func SetResidentWriteBeforeCommitForTesting(hook func()) func() {
	if hook == nil {
		residentWriteBeforeCommit.Store(nil)
	} else {
		residentWriteBeforeCommit.Store(&hook)
	}
	return func() { residentWriteBeforeCommit.Store(nil) }
}

// residentFallback gives the reason an attempt was retried, refused, or
// handed to the scoped writer.
type residentFallback string

func (r residentFallback) Error() string { return "resident write falls back: " + string(r) }

func residentFallbackReason(err error) (string, bool) {
	var fallback residentFallback
	if errors.As(err, &fallback) {
		return string(fallback), true
	}
	return "", false
}

func noteResidentFallback(reason string) {
	residentWritesFellBack.Add(1)
	counter, _ := residentWriteReasons.LoadOrStore(reason, &atomic.Int64{})
	counter.(*atomic.Int64).Add(1)
}

// residentWriteOutcome is what a committed resident write hands back to the
// scoped writer's caller.
type residentWriteOutcome struct {
	commitUnknown bool
	deadlock      bool
	written       bool
	event         domain.DomainEvent
	realtime      json.RawMessage
}

// residentRecordChange is one stored record the edit replaces.
type residentRecordChange struct {
	field         string
	id            string
	ordinal       int
	order         int
	before, after any
	raw, previous []byte
	// displayOnly: the rows differ only in display data, which the
	// scoped writer's array fast path does not write.
	displayOnly   bool
	packDocument  bool
	resourcePatch *documentResourcePatch
}

// residentDocumentEdit is one prepared edit: everything the commit writes.
type residentDocumentEdit struct {
	store     *SQLiteStore
	workspace string
	eventType string
	stored    *metadataLogicalSource
	base      *documentPointBase
	owner     *ResourceRead
	profile   *documentUpdateImageProfile
	keys      []string
	content   domain.Bootstrap
	data      domain.Bootstrap
	before    domain.Bootstrap
	aggregate string
	changes   []residentRecordChange
	payload   json.RawMessage
	previous  json.RawMessage
	realtime  json.RawMessage
	users     []domain.User
	candidate *metadataLogicalSource
	// rebased: a change took a record another server committed beside
	// the pinned generation (rebaseRecord).
	rebased bool
	// viewerChanged records a profile refresh or a change of viewer.
	viewerChanged bool
	actor         domain.User
	lookups       *issueEditorLookups
	optimistic    bool
	unchanged     bool
	authzEpoch    string
	deadline      time.Time
	saveFence     *documentSaveFence
	writesPolicy  bool
	packDocument  bool
	noticeBatch   []documentNoticeRow
	scalarNotices bool
}

func (e *residentDocumentEdit) release() {
	if e.candidate != nil {
		e.candidate.Release()
		e.candidate = nil
	}
}

// Scope paged verification to the editor's incremental retry. A journal
// generation change must still refuse the save without starting a full load.
type documentSaveCatchUpKey struct{}

type documentSaveLockedHookKey struct{}

// Only legacy mutations may hand off to the scoped image writer.
func (s *SQLiteStore) writeResidentDocument(ctx context.Context, workspace, eventType string, payload any, request *documentUpdateImageProfile, mutate func(*domain.Bootstrap) (string, error), webhookEnabled bool, outcome *residentWriteOutcome) (handled bool, err error) {
	optimistic := request.request.EditorSave && s.DocumentPointSaveEnabled()
	finish := func(reason string) (bool, error) {
		if optimistic {
			traceDocumentFallback(ctx, reason, "refused")
			if outcome.deadlock || reason == "authorization changed" {
				return true, ErrDatabaseWriteBusy
			}
			if reason == residentSaveBeforeCommitDeadline {
				return true, errDocumentSaveDeadline
			}
			return true, ErrConcurrentWrite
		}
		traceDocumentFallback(ctx, reason, "scoped")
		return false, nil
	}
	switch {
	case s.metadataResidency == nil:
		return finish("bounded metadata unavailable")
	case ctx.Value(metadataTimestampOperationKey{}) != nil:
		return finish("timestamp operation")
	case !optimistic && len(request.scope.IssueIDs) != 0:
		return finish("explicit issue scope")
	}
	var retryUntil time.Time
	scalarNotices := false
	deadlineRetries := 0
	retryWindow := documentSaveRetryWindow
	attemptLimit := residentWriteAttempts
	if optimistic {
		attemptLimit = documentSaveAttempts
		if s.dialect == "mysql" {
			retryWindow = mysqlDocumentSaveRetryWindow
		}
	}
	for attempt := 1; ; attempt++ {
		outcome.deadlock = false
		handled, reason, err := s.writeResidentDocumentOnce(ctx, workspace, eventType, payload, request, mutate, webhookEnabled, outcome, optimistic, scalarNotices)
		if handled {
			return handled, err
		}
		if optimistic && request.request.InstalledCopy && (reason == residentStampMoved || reason == residentCopyBudget || reason == residentCopyRefused) {
			// Switching sources once leaves the SQL writer its full retry allowance.
			request = &documentUpdateImageProfile{request: request.request, scope: request.scope}
			request.request.InstalledCopy = false
			if reason == residentStampMoved {
				countSaveLookup("installed-copy.moved")
			}
			traceDocumentFallback(ctx, reason, "retry")
			attempt--
			continue
		}
		if attempt >= attemptLimit {
			return finish(reason)
		}
		if reason == residentSaveBeforeCommitDeadline {
			if deadlineRetries >= mysqlDocumentSaveDeadlineRetries {
				return finish(reason)
			}
			deadlineRetries++
		} else if reason == residentNoticeKeyConflict {
			// The scoped history may omit a stored key. Rebuild the edit
			// and use point reads for the rest of this request.
			scalarNotices = true
		} else if !residentRaceReason(reason) {
			return finish(reason)
		}
		if optimistic {
			if retryUntil.IsZero() {
				retryUntil = time.Now().Add(retryWindow)
			} else if attempt >= minimumDocumentSaveAttempts && time.Now().After(retryUntil) {
				return finish(reason)
			}
			traceDocumentFallback(ctx, reason, "retry")
			if err := concurrentWriteBackoff(ctx, attempt); err != nil {
				return true, err
			}
		} else if reason == residentBehind {
			if s.coordinator == nil {
				return finish(reason)
			}
			if err := s.RefreshInstalledMetadataSource(ctx, workspace); err != nil {
				return true, PreWriteDatabaseError(err)
			}
		}
		if !optimistic {
			traceDocumentFallback(ctx, reason, "retry")
		}
		traceMark(ctx, "retry")
	}
}

const (
	residentWriteAttempts            = 3
	documentSaveAttempts             = 20
	minimumDocumentSaveAttempts      = 4
	documentSaveRetryWindow          = 650 * time.Millisecond
	documentSaveCommitLimit          = 750 * time.Millisecond
	mysqlDocumentSaveCommitLimit     = 1500 * time.Millisecond
	mysqlDocumentSaveDeadlineRetries = 2
	// A rollback and a new generation can take longer than the local race
	// window on MySQL. Each transaction still has its own short deadline.
	mysqlDocumentSaveRetryWindow = 4 * time.Second
	largeDocumentSaveLimit       = 10 * time.Second
	maxInlineDocumentSaveLimit   = time.Minute
	packedDocumentSaveLimit      = 30 * time.Second
)

const (
	residentNoticeKeyConflict        = "notice key conflict"
	residentBehind                   = "generation behind the stored stamp"
	residentStampMoved               = "stored stamp moved"
	residentCopyBudget               = "installed copy work budget"
	residentCopyRefused              = "installed copy refusal"
	residentSaveBeforeCommitDeadline = "document transaction deadline"
	residentChunkedBody              = "document body stored in chunks"
)

// residentRaceReason: the fallback was caused by a concurrent write, so the
// edit can be prepared again on the generation that write installed.
func residentRaceReason(reason string) bool {
	switch reason {
	case residentBehind, "generation stamp unknown", "authorization changed", "generation changed during the callback", "stored stamp moved before the rebase",
		"generation replaced before the lock", residentStampMoved, "concurrent commit", "content rows changed", "callback lookups changed",
		"record conflicts with its stored row":
		return true
	}
	return false
}

func (s *SQLiteStore) writeResidentDocumentOnce(ctx context.Context, workspace, eventType string, payload any, request *documentUpdateImageProfile, mutate func(*domain.Bootstrap) (string, error), webhookEnabled bool, outcome *residentWriteOutcome, optimistic, scalarNotices bool) (handled bool, reason string, err error) {
	edit := &residentDocumentEdit{store: s, workspace: workspace, eventType: eventType,
		profile: &documentUpdateImageProfile{request: request.request, scope: request.scope}, optimistic: optimistic, scalarNotices: scalarNotices}
	defer edit.release()
	if optimistic {
		traceStart(ctx, "document-point")
	} else {
		traceStart(ctx, "resident")
	}
	err = edit.prepare(ctx, payload, mutate, webhookEnabled)
	if edit.saveFence != nil && edit.saveFence.installed && errors.Is(err, ErrAuthForbidden) {
		// Confirm the role and workspace settings in one SQL snapshot.
		err = residentFallback(residentCopyRefused)
	}
	if errors.Is(err, ErrMetadataWorkBudget) && !optimistic {
		// The scoped writer can stream records the in-memory edit cannot
		// admit. Nothing has reached the write transaction yet.
		err = residentFallback("output work budget")
	}
	if err == nil {
		traceMark(ctx, "prepare")
		if hook := residentWriteBeforeCommit.Load(); hook != nil {
			(*hook)()
		}
		err = edit.commit(ctx, outcome)
		if outcome.commitUnknown {
			return true, "", err
		}
		if optimistic && !outcome.written && edit.saveFence.installed && errors.Is(err, ErrMetadataWorkBudget) {
			err = residentFallback(residentCopyBudget)
		}
		if optimistic && !outcome.written && edit.saveFence.installed && errors.Is(err, ErrConcurrentWrite) {
			// A changed input gets the full SQL retry allowance.
			err = residentFallback(residentStampMoved)
		}
	}
	if optimistic && !outcome.written && errors.Is(err, ErrConcurrentWrite) {
		err = residentFallback("concurrent commit")
	}
	if reason, fallback := residentFallbackReason(err); fallback {
		// The scoped writer admits its own work and runs the callback
		// again: nothing of this attempt is kept.
		if edit.owner != nil {
			edit.owner.Close()
		}
		noteResidentFallback(reason)
		return false, reason, nil
	}
	if err == nil && outcome.written {
		residentWritesMade.Add(1)
	} else if !outcome.written {
		if edit.owner != nil {
			// Conflict responses still carry the callback's current document.
			// A work-budget retry must release the old attempt before waiting.
			if errors.Is(err, ErrMetadataWorkBudget) {
				edit.owner.Close()
			}
		}
		switch {
		case errors.Is(err, ErrMetadataWorkBudget):
			traceDocumentFallback(ctx, "output work budget", "work-wait")
		case errors.Is(err, ErrRecordJournalCoverage), errors.Is(err, ErrRecordJournalUnavailable):
			traceDocumentFallback(ctx, "record journal coverage", "refused")
		case errors.Is(err, ErrBoundedMetadataCoverage):
			traceDocumentFallback(ctx, "point input coverage", "refused")
		case errors.Is(err, ErrRecordSpoolContended):
			traceDocumentFallback(ctx, "spool contention", "refused")
		case errors.Is(err, ErrDocumentSavePendingCheckpoint):
			traceDocumentFallback(ctx, "pending checkpoint", "refused")
		case errors.Is(err, errDocumentSaveDeadline):
			traceDocumentFallback(ctx, residentSaveBeforeCommitDeadline, "refused")
		case errors.Is(err, ErrDatabaseWriteBusy):
			traceDocumentFallback(ctx, "database lock wait", "refused")
		}
	}
	return true, "", err
}

// Keep legacy callback selection separate from the SQL snapshot.
func (e *residentDocumentEdit) prepare(ctx context.Context, payload any, mutate func(*domain.Bootstrap) (string, error), webhookEnabled bool) error {
	s := e.store
	owner := &ResourceRead{store: s}
	e.owner = owner
	if !registerMetadataOutputClose(ctx, owner.Close) {
		owner.Close()
		return ErrBoundedMetadataCoverage
	}
	if e.optimistic {
		return e.prepareSQL(ctx, payload, mutate, webhookEnabled)
	}
	stored, err := s.retainMetadataLogicalSource(ctx, e.workspace)
	if err != nil {
		if errors.Is(err, ErrBoundedMetadataCoverage) {
			return residentFallback("workspace not installed")
		}
		return err
	}
	e.stored, owner.source = stored, stored
	if stored.Stamp().revision < 0 || stored.behind.Load() {
		return residentFallback("generation stamp unknown")
	}
	if current, err := s.residentStampCurrent(ctx, nil, e.workspace, stored); err != nil {
		return err
	} else if !current {
		return residentFallback(residentBehind)
	}
	if err := owner.reserve(ctx, 128<<10); err != nil {
		return err
	}
	base, err := readDocumentPointBase(ctx, owner, stored, e.profile.request, false)
	if err != nil {
		return err
	}
	e.base = base
	traceMark(ctx, "point_read")
	if base.data.Workspace.ID == "" || base.data.Workspace.ID != stored.Stamp().workspaceID {
		return residentFallback("workspace identity")
	}
	if current, err := s.metadataResidency.documentPointDisplayCurrent(ctx, e.workspace, stored); err != nil {
		return err
	} else if !current {
		return residentFallback("display refresh pending")
	}
	traceMark(ctx, "display_check")
	actor, hasActor := actorFromContext(ctx)
	actor = mutationInputActor(actor)
	e.actor = actor
	if hasActor && !e.optimistic {
		user, viewer := residentActorState(base.data, actor)
		if !user {
			return residentFallback("actor differs from its stored user")
		}
		e.viewerChanged = !viewer
	}
	var role string
	var teams []string
	applyRole := false
	if hasActor {
		var takeViewer bool
		var decision *bool
		if e.viewerChanged {
			decision = &takeViewer
		}
		role, teams, applyRole, err = s.boundedActorDirectory(ctx, base.data.Workspace.ID, actor.ID, owner, base.data.Viewer.ID, decision)
		if e.viewerChanged {
			written := actor
			restoreStoredViewer(ctx, takeViewer, base.data.Viewer, &written)
			e.viewerChanged = written.ID == actor.ID
		}
		if err != nil {
			return err
		}
	}
	return e.runCallback(ctx, payload, mutate, webhookEnabled, role, teams, applyRole)
}

func (e *residentDocumentEdit) runCallback(ctx context.Context, payload any, mutate func(*domain.Bootstrap) (string, error), webhookEnabled bool, role string, teams []string, applyRole bool) error {
	base, s, owner := e.base, e.store, e.owner
	actor, hasActor := e.actor, e.actor.ID != ""
	selected, found := base.selectedDocument()
	if !e.optimistic && found && e.profile.request.ReadExistingIssue && selected.IssueID != "" {
		return residentFallback("linked issue scope")
	}
	resource := e.profile.request.Ref
	if base.best >= 0 {
		resource = base.selectedID
	}
	e.keys = scopedResourceKeys(append(slices.Clone(e.profile.scope.Resources), resource), nil)

	// The content rows and lookups are read in their own read transaction;
	// the commit reads the rows again under the lock.
	reader, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer reader.Rollback()
	rows := s.newIssueChildContentRows(reader, e.workspace)
	defer rows.Close()
	loaded, err := rows.loadMutationScope(ctx, e.keys)
	if err != nil {
		return err
	}
	e.content = residentContentCopy(loaded)
	if !e.optimistic && !residentContentDisplayCurrent(e.content, base.data.Users) {
		return residentFallback("content display refresh pending")
	}

	data := e.inputs(actor, hasActor)
	data.Issues = []domain.Issue{}
	if e.optimistic {
		data.Issues = base.data.Issues
	}
	data.Comments, data.Activities = e.content.Comments, e.content.Activities
	data.Notifications, data.NotificationDeliveries = e.content.Notifications, e.content.NotificationDeliveries
	if applyRole {
		data.ViewerRole = role
	}
	if hasActor {
		data.ViewerTeamIDs = teams
		if e.optimistic {
			// Membership rows may change without touching the logical stamp.
			// The callback uses ViewerTeamIDs for the actor's live grants.
			data.TeamMembers = slices.DeleteFunc(slices.Clone(data.TeamMembers), func(member domain.TeamMember) bool {
				return member.UserID == actor.ID && !slices.Contains(teams, member.TeamID)
			})
		}
	}
	// The callback owns its inputs; the base keeps the stored records.
	data = exactCopyValue(reflect.ValueOf(data)).Interface().(domain.Bootstrap)
	if e.optimistic {
		users := data.Users
		data.Users = base.data.Users
		refreshDisplayReferences(&data)
		data.Users = users
	}
	if err := reserveCycleScheduleClone(ctx, owner, data); err != nil {
		return err
	}
	e.before = cloneCallbackInput(data)
	lookups, err := e.editorLookups(ctx, reader, data.Workspace.ID, scopedImageEditorDocument(e.profile, data))
	if err != nil {
		return err
	}
	defer func() {
		if e.lookups != lookups {
			lookups.close()
		}
	}()
	lookups.install(&data)
	if err := e.profile.reserveCallback(ctx, owner, data, payload); err != nil {
		return err
	}
	traceMark(ctx, "load")
	aggregate, callbackErr := mutate(&data)
	data.FormerMembers, data.IssueReaders, data.CollaborationUpdates, data.CollaborationWork = nil, nil, nil, nil
	if err := lookups.check(); err != nil {
		return err
	}
	if e.optimistic && (callbackErr == nil || errors.Is(callbackErr, ErrNoMutation)) {
		// Check after the callback authorizes the document. A caller without
		// edit access must not learn that a checkpoint is pending.
		if err := e.checkEditorCheckpoint(ctx, reader); err != nil {
			callbackErr = err
		}
	} else if e.optimistic && e.saveFence.installed {
		if errors.Is(callbackErr, ErrMetadataWorkBudget) {
			return residentFallback(residentCopyBudget)
		}
		// Only the SQL callback can return a refusal and its current document.
		return residentFallback(residentCopyRefused)
	}
	// The read transaction ends before anything else touches the database
	// (SQLite may run it on the one connection).
	rows.Close()
	_ = reader.Rollback()
	traceMark(ctx, "callback")
	if e.optimistic && e.base.best >= 0 && errors.Is(callbackErr, ErrNoMutation) {
		// A peer can change the row after the comparison. Check the same
		// preimage and grant under lock before acknowledging a no-op.
		e.unchanged, e.data = true, e.before
		e.lookups = lookups
		e.owner.release = append(e.owner.release, lookups.close)
		return nil
	}
	if callbackErr != nil {
		if e.optimistic {
			stamp, epoch, err := e.saveAccessStamp(ctx, nil)
			if err != nil {
				return err
			}
			if epoch != e.authzEpoch || stamp.workspaceID != e.saveFence.stamp.workspaceID {
				return residentFallback("authorization changed")
			}
			if e.saveFence.installed && stamp != e.saveFence.stamp {
				return residentFallback(residentStampMoved)
			}
		} else if current, err := s.residentStampCurrent(ctx, nil, e.workspace, e.stored); err != nil {
			return err
		} else if !current {
			return residentFallback("generation changed during the callback")
		}
		return callbackErr
	}
	var validation scopedImageWriteProfile = e.profile
	if e.eventType == "document.created" {
		validation = &portfolioDocumentImage{create: &PortfolioDocumentCreate{}}
	}
	if err := scopedImageCheckAggregate(ctx, validation, e.before, data, aggregate); err != nil {
		return err
	}
	if err := validation.validate(e.before, data); err != nil {
		return err
	}
	e.data, e.aggregate = data, aggregate
	if e.optimistic && e.base.best >= 0 {
		e.aggregate = e.base.selectedID
	}
	// Keep the original lookup results until the commit transaction checks
	// them. Neither the callback nor its read transaction runs again there.
	if lookups.formerLoaded || lookups.updatesLoaded {
		if !e.optimistic {
			return residentFallback("callback read a lookup")
		}
		e.lookups = lookups
		e.owner.release = append(e.owner.release, lookups.close)
	}
	if err := e.prepareNoticeBatch(ctx); err != nil {
		return err
	}
	return e.outputs(ctx, payload, webhookEnabled)
}

// inputs is the document callback's input as documentUpdateAttempt's
// callbackInputs reads it from the displayed, actor-substituted source, here
// taken from the base (whose display refresh and actor substitution change
// nothing). Containers are shared with the base until the caller copies.
func (e *residentDocumentEdit) inputs(actor domain.User, hasActor bool) domain.Bootstrap {
	base := e.base
	var data domain.Bootstrap
	source, target := reflect.ValueOf(base.data), reflect.ValueOf(&data).Elem()
	for _, name := range documentUpdateCallbackFields {
		index, _, _ := metadataLogicalField(name)
		target.Field(index).Set(source.Field(index))
	}
	users := base.data.Users
	if hasActor {
		data.Viewer = actor
		users = residentActorUsers(base.data.Users, actor)
	}
	e.users = users
	for _, user := range users {
		data.Users = append(data.Users, domain.User{ID: user.ID, Name: user.Name, Email: user.Email, App: user.App, Active: user.Active,
			AppTeamIDs: user.AppTeamIDs, AppScopes: user.AppScopes, AppAllPublicTeams: user.AppAllPublicTeams})
	}
	data.PushSubscriptions = base.data.PushSubscriptions
	profile := e.profile
	profile.documentIndex = -1
	if base.documentsPresent {
		data.Documents = []domain.Document{}
	}
	for _, record := range base.documents {
		if record.ordinal == base.best {
			profile.documentIndex = len(data.Documents)
		}
		data.Documents = append(data.Documents, record.value)
		profile.documentOrdinals = append(profile.documentOrdinals, record.ordinal)
	}
	data.Subscriptions = base.subscriptions
	if base.projectsPresent {
		data.Projects = []domain.Project{}
	}
	for _, record := range base.projects {
		project := record.value
		data.Projects = append(data.Projects, domain.Project{ID: project.ID, Name: project.Name, TeamIDs: project.TeamIDs, Resources: project.Resources})
		profile.projectOrdinals = append(profile.projectOrdinals, record.ordinal)
	}
	return data
}

// outputs derives the changed rows, the payloads and the next generation from
// the base's records and the callback's result.
func (e *residentDocumentEdit) outputs(ctx context.Context, payload any, webhookEnabled bool) error {
	base, before, after := e.base, e.before, e.data
	if !reflect.DeepEqual(before.Favorites, after.Favorites) {
		return residentFallback("favorites changed")
	}
	if !reflect.DeepEqual(before.Issues, after.Issues) || !reflect.DeepEqual(before.Comments, after.Comments) ||
		!reflect.DeepEqual(before.Activities, after.Activities) {
		return residentFallback("records beside the document changed")
	}
	if !e.optimistic && (!reflect.DeepEqual(before.Notifications, after.Notifications) ||
		!reflect.DeepEqual(before.NotificationDeliveries, after.NotificationDeliveries)) {
		return residentFallback("content rows changed by callback")
	}
	if len(e.profile.documentOrdinals) > 1 {
		return residentFallback("document stored more than once")
	}
	if e.eventType == "document.created" {
		next := after.Documents[0]
		e.changes = append(e.changes, residentRecordChange{field: "documents", id: next.ID, after: next})
		e.writesPolicy = true
		e.profile.documentIndex = 0
	}
	for index, record := range base.documents {
		if reflect.DeepEqual(before.Documents[index], after.Documents[index]) {
			continue
		}
		next := after.Documents[index]
		e.changes = append(e.changes, residentRecordChange{field: "documents", id: next.ID, ordinal: record.ordinal, before: record.value, after: next})
	}
	for index, record := range base.projects {
		if reflect.DeepEqual(before.Projects[index].Resources, after.Projects[index].Resources) {
			continue
		}
		next := record.value
		next.Resources = after.Projects[index].Resources
		e.changes = append(e.changes, residentRecordChange{field: "projects", id: next.ID, ordinal: record.ordinal, before: record.value, after: next})
	}
	if len(e.changes) == 0 {
		return residentFallback("no record changed")
	}
	raw, release, err := e.store.encodeMetadataMutationPayload(ctx, payload)
	if err != nil {
		return err
	}
	e.payload = raw
	e.owner.release = append(e.owner.release, release)
	if len(raw) >= packedFullDocumentMin && e.store.db.canPackFullDocument() {
		if !e.optimistic {
			return residentFallback("large document save")
		}
		e.packDocument = true
	}
	if e.optimistic && e.profile.documentIndex >= 0 {
		// This route already resolved the document. In particular, upgraded
		// rows can have IDs without the prefix used by new documents.
		e.realtime = e.payload
		if webhookEnabled || !oversizedDocumentUpdate(e.eventType, e.payload) {
			index := e.profile.documentIndex
			resolve := func(prior bool) (metadataAggregateNode, error) {
				doc := after.Documents[index]
				if prior && e.eventType == "document.created" {
					return nil, nil
				}
				if prior {
					doc = base.documents[index].value
				}
				return metadataAggregateNativeNode{value: reflect.ValueOf(doc)}, nil
			}
			if err := e.preparePublication(ctx, resolve, webhookEnabled); err != nil {
				return err
			}
		}
		traceMark(ctx, "publication")
		return e.encodeSQLChanges(ctx)
	}
	// The next generation: the pinned one with the changed records
	// replaced, every other frame shared.
	next, err := e.generation(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if next != nil {
			next.Release()
		}
	}()
	traceMark(ctx, "generation")
	// The aggregate's previous values and realtime entity, as the scoped
	// writer resolves them: before is the pinned generation with the loaded
	// content, after the next one with the callback's.
	e.realtime = e.payload
	if webhookEnabled || !oversizedDocumentUpdate(e.eventType, e.payload) {
		priorImage, err := boundedDiscussionEventSource(ctx, e.stored, domain.Bootstrap{Issues: []domain.Issue{},
			Comments: e.content.Comments, Activities: e.content.Activities, Notifications: e.content.Notifications, NotificationDeliveries: e.content.NotificationDeliveries})
		if err != nil {
			return err
		}
		defer priorImage.Release()
		nextImage, err := boundedDiscussionEventSource(ctx, next, after)
		if err != nil {
			return err
		}
		defer nextImage.Release()
		ref := eventAggregateRef(e.eventType, e.aggregate)
		resolve := func(prior bool) (metadataAggregateNode, error) {
			if prior {
				return metadataAggregateResolveRef(ctx, metadataAggregateImage{Source: priorImage}, ref)
			}
			return metadataAggregateResolveRef(ctx, metadataAggregateImage{Source: nextImage}, ref)
		}
		if err := e.preparePublication(ctx, resolve, webhookEnabled); err != nil {
			return err
		}
	}
	traceMark(ctx, "publication")
	// The rows: each record rebased onto its stored row as the scoped
	// writer rebases it under its lock (rebaseMetadata). The stored rows are
	// read at the pinned generation's stamp; the commit proves the stamp
	// unchanged, so they are the rows it writes over.
	if err := e.rebase(ctx); err != nil {
		return err
	}
	if e.rebased {
		// The generation holds the rebased records.
		next.Release()
		if next, err = e.generation(ctx); err != nil {
			next = nil
			return err
		}
	}
	traceMark(ctx, "rebase")
	e.candidate, err = metadataLogicalInstalledCandidate(ctx, next)
	return err
}

func (e *residentDocumentEdit) preparePublication(ctx context.Context, resolve func(bool) (metadataAggregateNode, error), webhookEnabled bool) error {
	publication, err := e.store.prepareMetadataAggregateResolvedOutputs(ctx, resolve, e.aggregate, webhookEnabled, e.payload, e.eventType, true)
	if err != nil {
		return err
	}
	e.previous, e.realtime = publication.PreviousValues, publication.RealtimePayload
	e.owner.release = append(e.owner.release, publication.Close)
	return nil
}

// generation is the pinned generation with each change's record replaced at
// its ordinal (each field's changes are in ordinal order) and, when the edit
// changes it, the actor as the viewer.
func (e *residentDocumentEdit) generation(ctx context.Context) (*metadataLogicalSource, error) {
	nodes := map[string]*documentUpdateCollection{}
	for _, change := range e.changes {
		collection := nodes[change.field]
		if collection == nil {
			collection = &documentUpdateCollection{}
			nodes[change.field] = collection
		}
		collection.ordinals = append(collection.ordinals, change.ordinal)
		collection.nodes = append(collection.nodes, legacyMetadataWriteNativeRecord{value: reflect.ValueOf(change.after)})
	}
	next, err := e.stored.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if collection := nodes[name]; collection != nil {
			collection.base = original
			if name == "projects" {
				collection.projects = e.base.projectIndex
			}
			if name == "documents" {
				collection.documents = e.base.documentIndex
			}
			return *collection, true, nil
		}
		if name == "viewer" && e.viewerChanged {
			// As prepareLegacyActorImage writes it.
			return legacyActorUserNode{value: reflect.ValueOf(e.actor)}, true, nil
		}
		return metadataAggregateStoredNode{value: original}, false, nil
	})
	if err != nil {
		return nil, err
	}
	if nodes["projects"] != nil && e.base.projectIndex != nil {
		if _, err := buildDocumentProjectIndex(ctx, next, e.base.projectIndex, e.changes, !e.optimistic); err != nil {
			next.Release()
			return nil, err
		}
	}
	if nodes["documents"] != nil && e.base.documentIndex != nil {
		field, _, _ := metadataLogicalField("documents")
		if _, err := buildDocumentPointIndex(ctx, next.fields[field], e.base.documentIndex, e.changes); err != nil {
			next.Release()
			return nil, err
		}
	}
	return next, nil
}

// commit checks the prepared inputs under lock before writing the edit.
func (e *residentDocumentEdit) commit(ctx context.Context, outcome *residentWriteOutcome) error {
	s := e.store
	if e.optimistic {
		limit := documentSaveCommitLimit
		if s.dialect == "mysql" {
			// Include the journal and index statements that round-trip to MySQL
			// before commit. They share the transaction's deadline with the write.
			limit = mysqlDocumentSaveCommitLimit
		}
		if e.packDocument {
			limit = packedDocumentSaveLimit
		} else {
			large := oversizedDocumentUpdate(e.eventType, e.payload)
			writeBytes := int64(len(e.payload)) + int64(len(e.previous))
			for _, change := range e.changes {
				if change.field != "documents" || change.displayOnly {
					continue
				}
				before, after := len(change.previous), len(change.raw)
				large = large || max(before, after) >= domain.MaxRealtimeLivePayloadBytes/2
				writeBytes += int64(before) + int64(after)
			}
			if large {
				// SQLite tokenizes both the old and the new text when replacing
				// an inline search entry. Under instrumentation this can take
				// about a second per MiB, even for a short title edit. Include
				// both row images and the event bytes in the bounded deadline.
				limit = min(maxInlineDocumentSaveLimit, largeDocumentSaveLimit+time.Duration(writeBytes>>20)*time.Second)
			}
		}
		commitCtx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		retryDeadline := s.dialect == "mysql" && limit == mysqlDocumentSaveCommitLimit
		err := e.commitRows(commitCtx, outcome, retryDeadline)
		if outcome.commitUnknown {
			return err
		}
		if !outcome.written && errors.Is(commitCtx.Err(), context.DeadlineExceeded) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == residentFallback(residentSaveBeforeCommitDeadline) {
				return err
			}
			return errDocumentSaveDeadline
		}
		if !outcome.written && sqliteBusy(err) {
			return residentFallback("concurrent commit")
		}
		return residentDeadlockFallback(err, outcome)
	}
	apply := func(ctx context.Context) error {
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		traceLocked(ctx)
		defer traceUnlocked(ctx)
		// A workspace no longer installed (or installed anew) is left to
		// the scoped writer, which reports it.
		installed, err := s.retainMetadataLogicalSource(ctx, e.workspace)
		if err != nil {
			return residentFallback("workspace not installed")
		}
		same := installed == e.stored
		installed.Release()
		if !same {
			return residentFallback("generation replaced before the lock")
		}
		return e.commitRows(ctx, outcome, false)
	}
	if s.coordinator != nil {
		return residentDeadlockFallback(s.coordinator.WithWorkspaceLock(ctx, e.workspace, func() error { return apply(ctx) }), outcome)
	}
	return residentDeadlockFallback(apply(ctx), outcome)
}

func (e *residentDocumentEdit) commitRows(ctx context.Context, outcome *residentWriteOutcome, retryDeadline bool) (err error) {
	s := e.store
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
		outcome.commitUnknown = err != nil && tx.commitStarted && !outcome.written
		// A deadline is safe to retry before COMMIT or after a confirmed rollback.
		if retryDeadline && err != nil && !tx.commitStarted && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = residentFallback(residentSaveBeforeCommitDeadline)
		}
	}()
	if e.optimistic {
		if err := e.lockEditorSave(ctx, tx); err != nil {
			return err
		}
	}
	if hook, ok := ctx.Value(documentSaveLockedHookKey{}).(func()); ok && e.optimistic {
		hook()
	}
	check, err := e.commitStamp(ctx, tx)
	baseStamp := check.stamp
	if err != nil {
		return err
	}
	if e.optimistic {
		if baseStamp.workspaceID != e.saveFence.stamp.workspaceID {
			return ErrAuthForbidden
		}
		if err := e.checkSaveFence(ctx, tx, check); err != nil {
			return err
		}
	} else if baseStamp != e.stored.Stamp() {
		return residentFallback(residentStampMoved)
	}
	if e.viewerChanged {
		written := e.actor
		if err := s.recheckViewer(ctx, tx, e.workspace, e.base.data.Viewer, &written, true); err != nil {
			return err
		}
		if written.ID != e.actor.ID {
			// The prepared publication contains the proposed viewer.
			return residentFallback("callback lookups changed")
		}
	}
	// A save writes content rows only for its notices, which compares them.
	if !e.optimistic {
		if err := e.checkContent(ctx, tx); err != nil {
			return err
		}
	}
	if err := e.checkLookups(ctx, tx); err != nil {
		return err
	}
	if e.optimistic {
		// Discard a stale audience before taking any page locks. The final
		// authority lock still follows the content and version locks.
		if len(e.noticeBatch) > 0 {
			epoch, err := readAuthzEpoch(ctx, tx, baseStamp.workspaceID)
			if err != nil {
				return beforeCommitReadError(ctx, err)
			}
			if epoch != e.authzEpoch {
				if writeAuthorityFrom(ctx) != nil {
					return ErrResourceAccessChanged
				}
				return residentFallback("authorization changed")
			}
		}
		if err := e.writeNotifications(ctx, tx); err != nil {
			return err
		}
		if err := e.lockSaveVersions(ctx, tx); err != nil {
			return err
		}
		if err := e.lockEditorSaveEpoch(ctx, tx); err != nil {
			return err
		}
		if check := e.profile.request.CheckEditorRole; check != nil && e.saveFence.create == nil {
			i := e.profile.documentIndex
			if i < 0 || i >= len(e.before.Documents) || !check(e.before, e.before.Documents[i]) {
				return ErrAuthForbidden
			}
		}
		if e.unchanged {
			return ErrNoMutation
		}
		if create := e.saveFence.create; create != nil {
			a := newSmallRecordAttempt(s, tx, e.owner, e.workspace, baseStamp, nil)
			if err := create.prependOrder(ctx, a); err != nil {
				return err
			}
			e.changes[0].order = create.order
		}
	}
	if err := e.writeRows(ctx, tx); err != nil {
		return err
	}
	if err := e.writeViewer(ctx, tx); err != nil {
		return err
	}
	traceMark(ctx, "records")
	if err := e.writeEvent(ctx, tx, baseStamp, outcome); err != nil {
		return err
	}
	if e.optimistic {
		return e.commitEditorSave(ctx, tx, baseStamp, outcome)
	}
	candidate := e.candidate
	publication, err := s.prepareLegacyResidentPublication(ctx, tx, e.workspace, candidate, baseStamp, true, true)
	if err != nil {
		return err
	}
	e.candidate = nil
	defer publication.Close()
	if err := tx.Commit(); err != nil {
		if errors.Is(err, ErrConcurrentWrite) {
			// Another server committed metadata since the stamp was
			// read: the scoped writer rebases onto it.
			return residentFallback("concurrent commit")
		}
		return err
	}
	outcome.written = true
	if err := publication.Install(); err != nil {
		return err
	}
	traceMark(ctx, "commit")
	return nil
}

func (e *residentDocumentEdit) commitStamp(ctx context.Context, tx *sqlTx) (documentSaveCheck, error) {
	if e.optimistic && e.saveFence.create == nil {
		return e.readSaveCheck(ctx, tx)
	}
	// A viewer change writes the root after notifications. Lock it at the
	// stamp read, before content, in the same order as personal data erasure.
	lock := ""
	if e.viewerChanged && tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	var check documentSaveCheck
	var err error
	if e.store.metadataResidency.requireCoverage {
		check.stamp, err = readMetadataStampWithCoverageLocked(ctx, tx, e.workspace, lock)
	} else {
		check.stamp, err = readMetadataStampLocked(ctx, tx, e.workspace, lock)
	}
	return check, err
}

// lockEditorSave keeps a checkpoint or permission change from passing the
// editor's preimage check and then committing ahead of this save.
func (e *residentDocumentEdit) lockEditorSave(ctx context.Context, tx *sqlTx) error {
	if err := lockDocumentJournalMode(ctx, tx); err != nil {
		return err
	}
	if token := e.profile.request.EditorSessionToken; token != "" {
		deadline, err := lockSessionLifetime(ctx, tx, e.workspace, token, e.actor.ID)
		if err != nil {
			return err
		}
		e.deadline = deadline
	}
	if e.saveFence.create == nil {
		a := newSmallRecordAttempt(e.store, tx, e.owner, e.workspace, e.saveStamp(), nil)
		err := tx.measureWriteLock(ctx, func() error {
			return a.lockRecord(ctx, "documents", e.base.selectedID)
		})
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConcurrentWrite
		}
		if err != nil {
			return err
		}
	}
	if head := e.profile.request.BodyGeneration; head != nil {
		if head.Workspace != e.workspace || head.RecordID != e.base.selectedID {
			return ErrDocumentBodyGeneration
		}
		var seed []byte
		err := tx.QueryRowContext(ctx, "SELECT seed FROM document_body_generations WHERE workspace_key=? AND record_id=? AND collaboration_id=?",
			e.workspace, head.RecordID, head.CollaborationID).Scan(&seed)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !bytes.Equal(seed, head.Seed) {
			return ErrDocumentBodyGeneration
		}
		if err != nil {
			return err
		}
	}
	return e.checkEditorCheckpoint(ctx, tx)
}

// A legacy record can acquire normalized permissions even when the editor
// only changes its title. Decide before taking the lock to avoid two shared
// holders upgrading to exclusive during journal capture.
func (e *residentDocumentEdit) lockEditorSaveEpoch(ctx context.Context, tx *sqlTx) error {
	mode := authzEpochShared
	if e.writesPolicy {
		mode = authzEpochExclusive
	}
	authority := writeAuthorityFrom(ctx)
	if authority == nil {
		// A background fold or an internal edit has no HTTP admission.
		authority = &WriteAuthority{workspace: e.workspace, workspaceID: e.saveStamp().workspaceID, epoch: e.authzEpoch}
	}
	err := tx.measureWriteLock(ctx, func() error {
		return e.store.lockWriteAuthority(ctx, tx, authority, mode)
	})
	if errors.Is(err, ErrResourceAccessChanged) && writeAuthorityFrom(ctx) == nil {
		return residentFallback("authorization changed")
	}
	return err
}

// residentDeadlockFallback turns a transaction the database rolled back to
// break a lock cycle into a race: nothing was written, and the edit is
// prepared again.
func residentDeadlockFallback(err error, outcome *residentWriteOutcome) error {
	if !outcome.written && !outcome.commitUnknown && databaseDeadlock(err) {
		outcome.deadlock = true
		return residentFallback("concurrent commit")
	}
	if !outcome.written && databaseLockWait(err) {
		return fmt.Errorf("%w: %w", ErrDatabaseWriteBusy, err)
	}
	return err
}

// checkContent reads the edit's content rows again in the write transaction:
// the stamp does not cover them.
func (e *residentDocumentEdit) checkContent(ctx context.Context, tx *sqlTx) error {
	rows := e.store.newIssueChildContentRows(tx, e.workspace)
	defer rows.Close()
	loaded, err := rows.loadMutationScope(ctx, e.keys)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(residentContentCopy(loaded), e.content) {
		return residentFallback("content rows changed")
	}
	return nil
}

func (e *residentDocumentEdit) checkLookups(ctx context.Context, tx *sqlTx) error {
	before := e.lookups
	if before == nil {
		return nil
	}
	current, err := e.editorLookups(ctx, tx, before.workspaceID, before.documentID)
	if err != nil {
		return err
	}
	defer current.close()
	if before.formerLoaded {
		current.former = map[string]bool{}
		if err := current.loadFormer(); err != nil {
			return err
		}
		if !reflect.DeepEqual(current.former, before.former) {
			return residentFallback("callback lookups changed")
		}
	}
	if before.updatesLoaded {
		updates, _, err := current.loadUpdates(before.documentID)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(updates, before.updates) {
			return residentFallback("callback lookups changed")
		}
	}
	return nil
}

func (e *residentDocumentEdit) writeNotifications(ctx context.Context, tx *sqlTx) error {
	if len(e.noticeBatch) > 0 {
		return e.writeNoticeBatch(ctx, tx)
	}
	if reflect.DeepEqual(e.before.Notifications, e.data.Notifications) &&
		reflect.DeepEqual(e.before.NotificationDeliveries, e.data.NotificationDeliveries) {
		return nil
	}
	return e.writeNotificationDelta(ctx, tx)
}

// rebase replaces each change's before and after with what rebaseMetadata
// makes of them against the stored row, and serializes both.
func (e *residentDocumentEdit) rebase(ctx context.Context) error {
	s := e.store
	reader, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer reader.Rollback()
	if current, err := s.residentStampCurrent(ctx, reader, e.workspace, e.stored); err != nil {
		return err
	} else if !current {
		return residentFallback("stored stamp moved before the rebase")
	}
	refs := newIssueReferences(domain.Bootstrap{Users: e.users})
	for index := range e.changes {
		if err := e.rebaseRecord(ctx, reader, refs, &e.changes[index]); err != nil {
			return err
		}
	}
	return nil
}

func (e *residentDocumentEdit) rebaseRecord(ctx context.Context, reader *sqlTx, refs issueReferences, change *residentRecordChange) error {
	field, kind, ok := metadataRecordType(change.field)
	if !ok || !utf8.ValidString(change.id) {
		return residentFallback("record not rebased by row")
	}
	work := &ResourceRead{store: e.store}
	defer work.Close()
	length := work.byteLength("data")
	const from = ` FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`
	var size int64
	if err := reader.QueryRowContext(ctx, "SELECT "+length+",collection_order"+from, e.workspace, change.field, change.id).Scan(&size, &change.order); errors.Is(err, sql.ErrNoRows) {
		return residentFallback("record row missing")
	} else if err != nil {
		return err
	}
	if size < 0 || size > int64(metadataWorkBytes()/3) {
		return ErrMetadataWorkBudget
	}
	canPack := change.field == "documents" && e.store.db.canPackFullDocument()
	if canPack && (size >= packedFullDocumentMin || e.packDocument) {
		if !e.optimistic {
			return residentFallback("large document row")
		}
		// The exact installed stamp covers the preimage, including bodies
		// that are larger than the normal row comparison budget.
		change.packDocument, e.packDocument = true, true
		e.writesPolicy = true
		return nil
	}
	if err := work.reserve(ctx, uint64(size)*3+4096); err != nil {
		return err
	}
	var row []byte
	if err := reader.QueryRowContext(ctx, "SELECT CASE WHEN "+length+"<=? THEN data ELSE NULL END,collection_order"+from,
		size, e.workspace, change.field, change.id).Scan(&row, &change.order); err != nil {
		return err
	}
	if row == nil || int64(len(row)) != size {
		return residentFallback("stored stamp moved before the rebase")
	}
	if change.field == "projects" {
		phase, err := e.store.coldProjectPhase(ctx, reader, e.saveStamp())
		if err != nil {
			return err
		}
		if phase >= projectSplitCompact {
			return e.prepareDocumentResources(ctx, reader, work, change, row, phase)
		}
		// Never merge an orphaned compact header as an ordinary project.
		if _, err := legacySummaryImage(ctx, work, row); err != nil {
			return err
		}
	}
	if isPackedDocumentRecord(change.field, row) {
		if !e.optimistic || !canPack {
			return residentFallback(residentChunkedBody)
		}
		change.packDocument, e.packDocument = true, true
		e.writesPolicy = true
		return nil
	}
	base, releaseBase, err := e.store.encodeMetadataMutationPayload(ctx, change.before)
	if err != nil {
		return err
	}
	defer func() {
		if releaseBase != nil {
			releaseBase()
		}
	}()
	ours, releaseOurs, err := e.store.encodeMetadataMutationPayload(ctx, change.after)
	if err != nil {
		return err
	}
	defer func() {
		if releaseOurs != nil {
			releaseOurs()
		}
	}()
	// Display comparison parses member maps and may encode display-stripped
	// copies. The canonical read and the two typed encodings already own
	// their output buffers.
	if err := work.reserve(ctx, uint64(len(base)+len(ours))*8+uint64(size)*5+64<<10); err != nil {
		return err
	}
	same, err := storedRecordEqualOwned(ctx, work, reader, refs, change.field, row, base)
	if err != nil {
		return err
	}
	if !same {
		result, err := mergeWithStoredRecordOwned(ctx, work, refs, field, kind, change.id, base, ours, row)
		if err != nil {
			return err
		}
		if result.conflict {
			return residentFallback("record conflicts with its stored row")
		}
		if !result.unchanged {
			if err := e.adoptRebasedRecord(ctx, work, change, kind, result); err != nil {
				return err
			}
			e.rebased = true
			releaseBase()
			releaseOurs()
			releaseBase, releaseOurs = nil, nil
			base, releaseBase, err = e.store.encodeMetadataMutationPayload(ctx, change.before)
			if err != nil {
				return err
			}
			ours, releaseOurs, err = e.store.encodeMetadataMutationPayload(ctx, change.after)
			if err != nil {
				return err
			}
		}
	}
	change.displayOnly = refs.equalDisplayData(base, ours)
	if e.optimistic && !change.displayOnly && !e.writesPolicy {
		e.writesPolicy = !editorPolicyUnchanged(change.field, row, StripJSONNUL(ours))
	}
	change.previous, change.raw = base, ours
	e.owner.release = append(e.owner.release, releaseBase, releaseOurs)
	releaseBase, releaseOurs = nil, nil
	return nil
}

// A document edit can change only a project's resources. Full-row merge
// would interpret a compact header's absent children as deletions. Keep
// the exact installed project and patch one physical member instead.
type documentResourcePatch struct {
	image        projectResourceImage
	phase        int
	compact      bool
	offset, size int64
	value        []byte
}

// rebase has checked the installed stamp in this repeatable read snapshot.
// Check the physical parent and its children here, before taking any locks.
func (e *residentDocumentEdit) prepareDocumentResources(ctx context.Context, reader *sqlTx, work *ResourceRead, change *residentRecordChange, row []byte, phase int) error {
	a := newSmallRecordAttempt(e.store, reader, work, e.workspace, e.saveStamp(), e.stored)
	image, err := a.projectResourceImage(ctx, change.id, "")
	if err != nil {
		return err
	}
	if image.size != int64(len(row)) {
		return ErrRecordJournalCoverage
	}
	if err := work.reserve(ctx, 128<<10); err != nil {
		return err
	}
	index, err := projectSplitCompactHeader(ctx, legacySessionJSONPart{bytes.NewReader(row), 0, image.size}, change.id, phase)
	if err != nil {
		return err
	}
	if index.compact {
		if reader.dialect == "sqlite" {
			if err := rejectCompactProjectAliases(ctx, reader, e.workspace, change.id); err != nil {
				return err
			}
		}
		// Reuse the header above instead of spooling and parsing it again.
		writer := projectSplitCompactWriter{ctx: ctx, out: io.Discard}
		if err := writer.expand(index, work, reader, e.workspace, change.id); err != nil {
			return err
		}
	} else if err := work.writeExpandedProject(ctx, reader, e.workspace, change.id, phase, io.Discard); err != nil {
		// A mixed-phase embedded project must still match its child rows.
		return err
	}
	ranges := index.resourceRanges()
	part := ranges[0]
	if part.field != "resources" {
		part = ranges[1]
	}
	value, err := encodeOwnedMetadataValue(ctx, e.owner, change.after.(domain.Project).Resources)
	if err != nil {
		return err
	}
	if err := e.owner.reserve(ctx, uint64(len(part.prefix)+len(value))*2+128); err != nil {
		return err
	}
	value = StripJSONNUL(value)
	if part.prefix != "" {
		value = append([]byte(part.prefix), value...)
	}
	if image.size-part.size+int64(len(value)) > metadataLogicalFrameBytes {
		return ErrMetadataWorkBudget
	}
	change.resourcePatch = &documentResourcePatch{
		image: image, phase: phase, compact: index.compact,
		offset: part.offset, size: part.size, value: value,
	}
	return nil
}

func (p *documentResourcePatch) apply(ctx context.Context, a *smallRecordAttempt, id string) error {
	// The document and epoch are locked already. In particular never
	// queue behind a writer which may next require either of them.
	if a.lock != "" {
		a.lock += " NOWAIT"
		a.shareLock += " NOWAIT"
	}
	if err := a.lockRecord(ctx, "projects", id); err != nil {
		if errors.Is(err, sql.ErrNoRows) || databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572" {
			return ErrConcurrentWrite
		}
		return err
	}
	if err := a.lockResourceSplitPhase(ctx, id, p.phase, p.compact); err != nil {
		return err
	}
	current, err := a.projectResourceImage(ctx, id, a.shareLock)
	if err != nil {
		return err
	}
	if current != p.image {
		return ErrConcurrentWrite
	}
	expr := "CAST(SUBSTR(CAST(data AS BLOB),1,?) || ? || SUBSTR(CAST(data AS BLOB),?) AS BLOB)"
	switch a.tx.dialect {
	case "mysql":
		expr = "CONCAT(SUBSTR(data,1,?),?,SUBSTR(data,?))"
	case "postgres":
		expr = "SUBSTR(data,1,?) || ?::bytea || SUBSTR(data,?)"
	}
	return a.recordPatch(ctx, "projects", id, expr, []any{p.offset, p.value, p.offset + p.size + 1})()
}

// Compare the actual stored policy paths with the proposed row, before
// the write transaction. Comparing two normalized Go values would miss
// synthesized fields. Reuse the journal path list and the existing rebase
// scratch admission. Packed records lack a comparable preimage.
func editorPolicyUnchanged(field string, stored, next []byte) bool {
	if bytes.Equal(stored, next) {
		return true
	}
	var paths []string
	for _, p := range journalPolicyFields {
		if p.field == field {
			paths = p.paths
			break
		}
	}
	if len(paths) == 0 {
		return false
	}
	var before, after map[string]json.RawMessage
	if json.Unmarshal(stored, &before) != nil || json.Unmarshal(next, &after) != nil {
		return false
	}
	for _, path := range paths {
		name, sub, nested := strings.Cut(path, ".")
		left, right := before[name], after[name]
		if bytes.Equal(left, right) {
			continue
		}
		if !nested || strings.Contains(sub, ".") {
			return false
		}
		var a, b map[string]json.RawMessage
		if json.Unmarshal(left, &a) != nil || json.Unmarshal(right, &b) != nil || !bytes.Equal(a[sub], b[sub]) {
			return false
		}
	}
	return true
}

func (e *residentDocumentEdit) adoptRebasedRecord(ctx context.Context, work *ResourceRead, change *residentRecordChange, kind reflect.Type, result storedMerge) error {
	for _, record := range []struct {
		raw    []byte
		target *any
	}{{result.theirs, &change.before}, {result.merged, &change.after}} {
		cost, err := largeRowTypedJSONWork(ctx, work, record.raw, kind)
		if err != nil {
			return err
		}
		if err := e.owner.reserve(ctx, cost); err != nil {
			return err
		}
		value, err := decodeMetadataRecord(kind, record.raw, reflect.ValueOf(*record.target))
		if err != nil {
			return err
		}
		*record.target = value.Interface()
	}
	return nil
}

// writeRows writes each changed record's row as the scoped writer's array
// fast path does (writeArray): at its stored order, skipped when only its
// display data differ (compared before the lock).
func (e *residentDocumentEdit) writeRows(ctx context.Context, tx *sqlTx) error {
	for index := range e.changes {
		change := &e.changes[index]
		if change.packDocument {
			if err := checkDocumentBodyReplacement(ctx, tx, e.workspace, change.id); err != nil {
				return err
			}
			plan := &legacyMetadataWritePlan{store: e.store, tx: tx, workspace: e.workspace}
			doc := change.after.(domain.Document)
			owner := &ResourceRead{store: e.store}
			compacted, err := plan.writePackedFullDocument(ctx, owner, doc, change.id, change.order)
			owner.Close()
			if err != nil {
				return err
			}
			if compacted != nil {
				doc.Revisions = compacted
				change.after = doc
			}
			// Alias requests can already have built a publication image.
			e.release()
			continue
		}
		if change.displayOnly {
			continue
		}
		if patch := change.resourcePatch; patch != nil {
			a := newSmallRecordAttempt(e.store, tx, e.owner, e.workspace, e.saveStamp(), e.stored)
			if err := patch.apply(ctx, a, change.id); errors.Is(err, ErrConcurrentWrite) {
				return residentFallback("concurrent commit")
			} else if err != nil {
				return err
			}
			continue
		}
		if err := writeOwnedMetadataRecordRow(ctx, e.store, tx, e.workspace, metadataRecordKey{change.field, change.id}, metadataRecord{data: change.raw, order: change.order}, change.previous); err != nil {
			return err
		}
	}
	return nil
}

// writeViewer stores the actor as the workspace's viewer (a root field) when
// the edit changes it, as the scoped writer's metadata persistence does.
func (e *residentDocumentEdit) writeViewer(ctx context.Context, tx *sqlTx) error {
	if !e.viewerChanged {
		return nil
	}
	id := e.base.data.Workspace.ID
	before := domain.Bootstrap{Workspace: domain.Workspace{ID: id}, Viewer: e.base.data.Viewer}
	target := domain.Bootstrap{Workspace: domain.Workspace{ID: id}, Viewer: e.actor}
	_, err := e.store.writeLegacyMetadataSlowFields(ctx, tx, e.workspace, before, target, []string{"viewer"}, newIssueReferences(domain.Bootstrap{Users: e.users}))
	return err
}

func (e *residentDocumentEdit) writeEvent(ctx context.Context, tx *sqlTx, baseStamp copyStamp, outcome *residentWriteOutcome) error {
	s := e.store
	if !e.optimistic {
		budget := &boundedDiscussionAttempt{owner: e.owner}
		if err := budget.reserveValue(ctx, s.viewer); err != nil {
			return err
		}
		viewerRaw, _ := json.Marshal(s.viewer)
		if len(viewerRaw) == 0 || string(viewerRaw) == "{}" {
			if err := budget.reserveValue(ctx, e.data.Viewer); err != nil {
				return err
			}
			viewerRaw, _ = json.Marshal(e.data.Viewer)
		}
		if err := writeAccountMetadata(ctx, tx, e.workspace, viewerRaw); err != nil {
			return err
		}
	}
	event := domain.DomainEvent{ID: idgen.New("evt_"), Type: e.eventType, AggregateID: e.aggregate,
		Payload: e.payload, PreviousValues: e.previous, CreatedAt: time.Now().UTC()}
	scratch := &ResourceRead{store: s}
	defer scratch.Close()
	storedPrevious, err := storedEventPreviousValuesOwned(ctx, scratch, tx, e.workspace, event.Type, e.aggregate, e.previous)
	if err != nil {
		return err
	}
	if _, err := insertDomainEvent(ctx, tx, domainEventRow{
		ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, Payload: event.Payload,
		PreviousValues: storedPrevious, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano),
		WorkspaceID: baseStamp.workspaceID, WorkspaceKey: e.workspace,
	}); err != nil {
		return err
	}
	outcome.event, outcome.realtime = event, e.realtime
	return nil
}

// residentStampCurrent reports whether workspace's stored metadata stamp is
// still source's (read outside any write transaction when tx is nil).
func (s *SQLiteStore) residentStampCurrent(ctx context.Context, tx *sqlTx, workspace string, source *metadataLogicalSource) (bool, error) {
	var reader metadataRowReader = s.db
	if tx != nil {
		reader = tx
	}
	stamp, err := readMetadataStamp(ctx, reader, workspace)
	if err != nil {
		return false, err
	}
	return stamp == source.Stamp(), nil
}

// residentDocumentSelect is documentUpdateImageProfile.resolve's choice: the
// first document whose ID or slug is ref, else the first whose previous slugs
// hold it.
func residentDocumentSelect(documents []domain.Document, ref string) (domain.Document, int) {
	best, rank := -1, 0
	for ordinal, document := range documents {
		next := 0
		if document.ID == ref || document.SlugID == ref {
			next = 2
		} else if ref != "" && slices.Contains(document.PreviousSlugIDs, ref) {
			next = 1
		}
		if next > rank {
			best, rank = ordinal, next
		}
	}
	if best < 0 {
		return domain.Document{}, -1
	}
	return documents[best], best
}

// residentActorUsers is the user directory with the actor substituted as
// prepareLegacyActorImage substitutes it: the first record with its ID, or
// appended.
func residentActorUsers(users []domain.User, actor domain.User) []domain.User {
	index := slices.IndexFunc(users, func(user domain.User) bool { return user.ID == actor.ID })
	out := slices.Clone(users)
	if index < 0 {
		return append(out, actor)
	}
	out[index] = actor
	return out
}

// residentActorState reports what substituting actor (prepareLegacyActorImage)
// changes: user is whether the actor's stored user record stays as stored,
// viewer whether the stored viewer does. An actor with request attribution
// (Via) is never treated as unchanged.
func residentActorState(image domain.Bootstrap, actor domain.User) (user, viewer bool) {
	if actor.Via != nil {
		return false, false
	}
	index := slices.IndexFunc(image.Users, func(user domain.User) bool { return user.ID == actor.ID })
	user = index >= 0 && reflect.DeepEqual(image.Users[index], actor)
	return user, reflect.DeepEqual(image.Viewer, actor)
}

// residentContentDisplayCurrent: the display refresh changes none of the
// people embedded in data's comments, activities and notifications.
func residentContentDisplayCurrent(data domain.Bootstrap, directory []domain.User) bool {
	users := make(map[string]domain.User, len(directory))
	for _, user := range directory {
		users[user.ID] = user
	}
	same := func(value domain.User) bool {
		current, ok := users[value.ID]
		return !ok || reflect.DeepEqual(current, value)
	}
	for _, items := range data.Comments {
		for _, item := range items {
			if !same(item.User) {
				return false
			}
		}
	}
	for _, items := range data.Activities {
		for _, item := range items {
			if !same(item.Actor) {
				return false
			}
		}
	}
	for _, item := range data.Notifications {
		if !same(item.Actor) {
			return false
		}
	}
	return true
}

// residentContentCopy is an exact, owned copy of loaded content rows (the
// loader clears its results when closed).
func residentContentCopy(loaded domain.Bootstrap) domain.Bootstrap {
	content := domain.Bootstrap{Comments: loaded.Comments, Activities: loaded.Activities,
		Notifications: loaded.Notifications, NotificationDeliveries: loaded.NotificationDeliveries}
	return exactCopyValue(reflect.ValueOf(content)).Interface().(domain.Bootstrap)
}
