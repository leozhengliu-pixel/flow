package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// DiscussionWrite declares one comment, reaction or thread subscription write
// admitted from a SQL snapshot (WithWriteAuthority). The writer reads everything it needs through
// its own transaction, so it neither waits for the installed workspace nor
// holds the process or workspace lock. The callback may run once per attempt.
type DiscussionWrite struct {
	IssueID   string
	CommentID string
	// Text is the body an edit stores, for its @mentions. A comment creation
	// is described by its own input (MutateIssueCommentCreation).
	Text     string
	BodyData map[string]any
	Session  string // Browser session. Other credentials use the ordinary writer.
	// PreviousValues records the issue's changed fields when a webhook
	// receiver exists, as the /api/issues reaction does.
	PreviousValues bool
	PlainEdit      bool // A comment.updated replacement with no notification recipients.
	MentionsOnly   bool // A comment.updated callback that only notifies mentions.
	BuildSummary   bool // The edit may also summarize replies.
}

// ErrDiscussionWriteUnsupported is returned before the callback runs: the
// caller must authorize against the installed workspace and use the ordinary
// writer.
var ErrDiscussionWriteUnsupported = errors.New("discussion write needs the installed workspace")
var errDiscussionAudience = errors.New("comment edit needs full notification inputs")

type discussionWriteKey struct{}

func WithDiscussionWrite(ctx context.Context, write DiscussionWrite) context.Context {
	return context.WithValue(ctx, discussionWriteKey{}, &write)
}

func discussionWriteFrom(ctx context.Context) *DiscussionWrite {
	write, _ := ctx.Value(discussionWriteKey{}).(*DiscussionWrite)
	return write
}

func (s *SQLiteStore) discussionWriteSupported(ctx context.Context, eventType string, write *DiscussionWrite) bool {
	actor, ok := actorFromContext(ctx)
	authority := writeAuthorityFrom(ctx)
	if !ok || authority == nil || authority.actor != actor.ID || write.IssueID == "" || write.Session == "" ||
		!s.metadataResidency.requireCoverage || !s.RecordJournalReady() || !metadataOutputOwnerPresent(ctx) || issueRenumbering(ctx) {
		return false
	}
	if creation := issueCommentCreation(ctx); creation != nil || eventType == "comment.created" {
		return creation != nil && eventType == "comment.created"
	}
	if eventType == "issue.reaction_toggled" {
		// Other identifiers do not name one kind of record in the event log.
		return eventAggregateRef(eventType, write.IssueID).Kind == "issues"
	}
	return write.CommentID != "" && boundedIssueDiscussionEvent(eventType)
}

func (s *SQLiteStore) writeDiscussion(ctx context.Context, workspace, eventType string, payload any, write *DiscussionWrite, mutate func(*domain.Bootstrap) (string, error)) error {
	if workspace == "" || mutate == nil || !s.discussionWriteSupported(ctx, eventType, write) {
		return ErrDiscussionWriteUnsupported
	}
	traceStart(ctx, "discussion")
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	ctx = withIssueRecordWriteAdmission(ctx, s)
	var committed *discussionCommit
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		return s.retryMetadataWriteWork(ctx, func(ctx context.Context, stopWorkRetry func()) error {
			var err error
			committed, err = s.tryDiscussionWrite(ctx, workspace, eventType, payload, write, mutate, stopWorkRetry)
			if err == errDiscussionAudience {
				full := *write
				full.PlainEdit, full.MentionsOnly = false, false
				write = &full
				committed, err = s.tryDiscussionWrite(ctx, workspace, eventType, payload, write, mutate, stopWorkRetry)
			}
			if sqliteBusy(err) {
				return errors.Join(ErrConcurrentWrite, err)
			}
			return err
		})
	}, nil)
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	if err != nil {
		return err
	}
	if committed.metadata {
		s.dropMetadataCache(ctx, workspace)
	}
	s.publishMutation(ctx, workspace, committed.event, committed.realtime)
	traceMark(ctx, "publish")
	return nil
}

type discussionCommit struct {
	event    domain.DomainEvent
	realtime json.RawMessage
	metadata bool
}

func (s *SQLiteStore) tryDiscussionWrite(ctx context.Context, workspace, eventType string, payload any, write *DiscussionWrite, mutate func(*domain.Bootstrap) (string, error), stopWorkRetry func()) (_ *discussionCommit, err error) {
	attempt := &boundedDiscussionAttempt{owner: &ResourceRead{store: s}, data: &domain.Bootstrap{}}
	kept := false
	defer func() {
		if !kept {
			attempt.Close()
		}
	}()
	if err := attempt.owner.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return nil, PreWriteDatabaseError(err)
	}
	defer tx.Rollback()
	// SQLite cannot upgrade a read transaction another writer overtook.
	if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
		return nil, err
	}
	base, err := tx.smallRecordBase(ctx, workspace, true)
	if err != nil {
		return nil, err
	}
	authority := writeAuthorityFrom(ctx)
	if base.workspaceID != authority.workspaceID {
		return nil, ErrResourceAccessChanged
	}
	// Do no work for an authority that has already moved.
	if epoch, err := readAuthzEpoch(ctx, tx, base.workspaceID); err != nil {
		return nil, beforeCommitReadError(ctx, err)
	} else if epoch != authority.epoch {
		return nil, ErrResourceAccessChanged
	}
	// Row locks follow one order in every writer: the session, metadata, the
	// issue, its content, and the authority last.
	if _, err := lockSessionLifetime(ctx, tx, workspace, write.Session, authority.actor); err != nil {
		if errors.Is(err, ErrAuthExpired) {
			return nil, ErrAuthForbidden
		}
		return nil, err
	}
	small := newSmallRecordAttempt(s, tx, attempt.owner, workspace, base, nil)
	inputs := &discussionWriteInputs{boundedDiscussionAttempt: attempt, small: small, write: write, event: eventType, creation: issueCommentCreation(ctx)}
	inputs.plainEdit = write.PlainEdit && eventType == "comment.updated"
	tx.beginIssueInbox()
	if err := inputs.load(ctx); err != nil {
		return nil, err
	}
	data := attempt.data
	// The point read contains the issue team. A parent or a grant to
	// another team needs the rest of the directory from this transaction.
	readers := s.newIssueReadersLookup(ctx, tx, workspace, *data)
	readers.admit = func(cost uint64) error { return attempt.owner.reserve(ctx, cost) }
	local := readers.policy
	readers.policy = func(ids []string) (domain.Bootstrap, error) {
		if len(ids) == 1 && len(data.Teams) == 1 && data.Teams[0].ID == ids[0] && data.TeamSettings[ids[0]].ParentTeamID == "" {
			return local(ids)
		}
		return inputs.loadTeamDirectory(ctx)
	}
	var formerErr error
	var former map[string]bool
	data.FormerMembers = func() map[string]bool {
		if former == nil {
			former, formerErr = readFormerMembers(ctx, tx, base.workspaceID, nil)
		}
		return former
	}
	if err := attempt.reserveContent(ctx, *data, payload); err != nil {
		return nil, err
	}
	// Keep the fixed callback allowance for every write. Only mentions
	// can create notices on edits, even when replies supply a summary.
	var audience domain.Bootstrap
	if inputs.notifies() {
		audience = *data
		if inputs.mentionsOnly() {
			audience.Comments = nil
			audience.Issues = []domain.Issue{{ID: write.IssueID}}
		}
	}
	if err := attempt.reserveCallbackNotifications(ctx, audience, 1); err != nil {
		return nil, err
	}
	before := domain.Bootstrap{Issues: data.Issues, Comments: data.Comments, ThreadSubscriptions: data.ThreadSubscriptions}
	cost, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(before), 0)
	if err != nil {
		return nil, err
	}
	if err := attempt.owner.reserve(ctx, cost*2); err != nil {
		return nil, err
	}
	before = cloneBootstrap(before)
	traceMark(ctx, "load")
	if !registerMetadataOutputClose(ctx, attempt.Close) {
		return nil, ErrDiscussionWriteUnsupported
	}
	kept = true
	stopWorkRetry()
	data.IssueReaders = readers.readers
	if inputs.plainEdit {
		data.HasAudience = &inputs.hasAudience
	}
	aggregate, err := tx.mutateWithIssueInbox(data, mutate)
	data.FormerMembers, data.IssueReaders, data.HasAudience = nil, nil, nil
	if readers.err != nil {
		return nil, readers.err
	}
	traceMark(ctx, "mutate")
	if formerErr != nil {
		return nil, formerErr
	}
	if err != nil {
		return nil, err
	}
	if inputs.plainEdit && (inputs.hasAudience || len(data.Notifications) != 0 || len(data.NotificationDeliveries) != 0) {
		return nil, errDiscussionAudience
	}
	if err := inputs.persist(ctx, before); err != nil {
		return nil, err
	}
	publication, err := inputs.persistSubscriptions(ctx, before.ThreadSubscriptions)
	if err != nil {
		return nil, err
	}
	defer publication.Close()
	if err := attempt.reserveValue(ctx, payload); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	previous := false
	if write.PreviousValues && s.webhookConfigured() {
		source, err := s.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			return nil, err
		}
		small.source = source
		previous, err = small.fencedWebhookNeeded(ctx)
		small.source = nil
		source.Release()
		if err != nil {
			return nil, err
		}
	}
	outputs, err := s.prepareMetadataAggregateResolvedOutputs(ctx, func(prior bool) (metadataAggregateNode, error) {
		issues := data.Issues
		if prior {
			issues = before.Issues
		}
		if len(issues) == 0 {
			return nil, nil
		}
		return metadataAggregateNativeNode{reflect.ValueOf(&issues[0]).Elem()}, nil
	}, aggregate, previous, raw, eventType, true)
	if err != nil {
		return nil, err
	}
	// The realtime payload is delivered after this returns.
	attempt.owner.release = append(attempt.owner.release, outputs.Close)
	event := domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregate, Payload: raw,
		PreviousValues: outputs.PreviousValues, CreatedAt: time.Now().UTC()}
	// Policy changes wait for this shared lock until the commit. One committed
	// since the admission refuses the write.
	if err := s.lockWriteAuthority(ctx, tx, authority, authzEpochShared); err != nil {
		return nil, err
	}
	if err := small.insertEvent(ctx, event, event.PreviousValues); err != nil {
		return nil, err
	}
	install := func() error { return nil }
	if publication != nil {
		install = publication.Install
	} else if tx.metadataWritten {
		install = func() error {
			s.markUnpublished(workspace)
			return nil
		}
	}
	if err := tx.commit(install); err != nil {
		if errors.Is(err, ErrCommitOutcomeUnknown) && boundedIssueDiscussionEvent(eventType) {
			s.recoverDiscussionEvent(ctx, tx, workspace, event, outputs.RealtimePayload)
		}
		return nil, err
	}
	traceMark(ctx, "persist")
	return &discussionCommit{event: event, realtime: outputs.RealtimePayload, metadata: tx.metadataWritten}, nil
}

// persist writes what the callback changed. Other comments of the thread and
// the issue are inputs only, except for the issue's own reaction.
func (r *discussionWriteInputs) persist(ctx context.Context, before domain.Bootstrap) error {
	data, tx, workspace, issue := r.data, r.small.tx, r.small.workspace, r.write.IssueID
	if len(data.Issues) != len(before.Issues) {
		return fmt.Errorf("%w: discussion callback changed its issue scope", ErrBoundedMetadataCoverage)
	}
	if err := r.reserveContent(ctx, *data, nil); err != nil {
		return err
	}
	if tx.dialect == "mysql" {
		if err := tx.beginRecordJournal(ctx); err != nil {
			return err
		}
	}
	if r.event == "issue.reaction_toggled" {
		if err := validateScopedIssueReaction(domain.Bootstrap{Issues: before.Issues}, domain.Bootstrap{Issues: data.Issues}); err != nil {
			return err
		}
		_, err := r.owner.store.writeIssueRecordBatch(ctx, tx, workspace, data.Issues, *data, map[string][]byte{issue: r.issueRaw})
		return err
	}
	if !reflect.DeepEqual(before.Issues, data.Issues) {
		return fmt.Errorf("%w: discussion callback changed its issue", ErrBoundedMetadataCoverage)
	}
	comments, deleted := data.Comments[issue], ""
	if r.creation != nil {
		if err := keepCreatedComment(data, issue, len(before.Comments[issue])); err != nil {
			return err
		}
	} else {
		previous := make(map[string]domain.Comment, len(before.Comments[issue]))
		for _, comment := range before.Comments[issue] {
			previous[comment.ID] = comment
		}
		present := false
		changed := []domain.Comment{}
		for _, comment := range comments {
			present = present || comment.ID == r.write.CommentID
			if !reflect.DeepEqual(previous[comment.ID], comment) {
				changed = append(changed, comment)
			}
		}
		if len(changed) > 1 || len(changed) == 1 && changed[0].ID != r.write.CommentID {
			return fmt.Errorf("%w: discussion callback changed another comment", ErrBoundedMetadataCoverage)
		}
		if !present && len(before.Comments[issue]) != 0 {
			deleted = r.write.CommentID
		}
		data.Comments = map[string][]domain.Comment{issue: changed}
	}
	if deleted != "" {
		return persistDiscussion(ctx, tx, workspace, issue, deleted, domain.Bootstrap{Activities: data.Activities})
	}
	// A delivery worker or the recipient can change these rows without the
	// issue lock. Take them only now, and only as this attempt read them.
	if err := r.lockNotifications(ctx); err != nil {
		return err
	}
	tx.commentCreateJournal = r.creation != nil
	var verified [][]byte
	group := r.reuseInbox && issueRecordWriteAdmission(ctx) == r.owner.store && tx.database == r.owner.store.db
	if group {
		verified = r.notificationRows
	}
	return r.persistNativeNotifications(ctx, tx, workspace, issue, r.notifications, r.deliveries, verified, group)
}

// lockNotifications checks that the rows are still the ones the callback
// coalesced into, locking them in key order.
func (r *discussionWriteInputs) lockNotifications(ctx context.Context) error {
	if len(r.notificationRows) != r.notifications+r.deliveries || len(r.data.Notifications) < r.notifications || len(r.data.NotificationDeliveries) < r.deliveries {
		return fmt.Errorf("%w: discussion callback removed a notification", ErrBoundedMetadataCoverage)
	}
	tx := r.small.tx
	table := "workspace_content_records"
	if tx.dialect == "mysql" {
		table += " FORCE INDEX (PRIMARY)"
	}
	lock := func(kind, resource string, raw [][]byte, idAt func(int) string) error {
		if len(raw) == 0 {
			return nil
		}
		expected := make(map[string][]byte, len(raw))
		rowBytes := func(id string) int { return len(expected[id]) + 2*len(id) }
		keyBytes, totalBytes := 0, 0
		for i, body := range raw {
			id := idAt(i)
			if r.reuseInbox && (id == "" || !utf8.ValidString(id) || strings.ContainsRune(id, 0) ||
				kind == "notification" && r.data.Notifications[i].IssueID != resource ||
				tx.issueInbox.content[kind][contentRecordKey{resource, id}].stored != sha256.Sum256(body)) {
				r.reuseInbox = false
			}
			if prior, duplicate := expected[id]; duplicate {
				r.reuseInbox = false
				if !bytes.Equal(prior, body) {
					return ErrConcurrentWrite
				}
				continue
			}
			expected[id] = body
			keyBytes += len(id) + 8
			totalBytes += rowBytes(id)
		}
		ids := sortedKeys(expected)
		prefix := "SELECT id FROM " + table + " WHERE workspace_key=? AND kind=? AND resource_id=? AND "
		scope := []any{r.small.workspace, kind, resource}
		// A single locking query already orders by the primary key. Discover
		// MySQL's column order before choosing boundaries between pages.
		if tx.dialect == "mysql" && len(ids) > 1 && (len(ids) > recordFenceBatch || totalBytes > issueMutationRowsBatchBytes) {
			var ordered []string
			if keyBytes > 1<<20 || len(ids)+len(scope) > 65535 {
				// Page the fixed scope when even the key list needs splitting.
				where, args := "1=1", scope
				for len(ordered) < len(ids) {
					page, err := queryStrings(ctx, tx, prefix+where+" ORDER BY id LIMIT 500", args...)
					if err != nil {
						return err
					}
					for _, id := range page {
						if _, ok := expected[id]; ok {
							ordered = append(ordered, id)
						}
					}
					if len(page) < 500 {
						break
					}
					where, args = "id>?", append(scope, page[len(page)-1])
				}
			} else {
				where, args := bindList("id", ids)
				var err error
				ordered, err = queryStrings(ctx, tx, prefix+where+" ORDER BY id", append(scope, args...)...)
				if err != nil {
					return err
				}
				for _, id := range ordered {
					if _, ok := expected[id]; !ok {
						return ErrConcurrentWrite
					}
				}
			}
			if len(ordered) != len(ids) {
				return ErrConcurrentWrite
			}
			ids = ordered
		}
		for len(ids) > 0 {
			end, bytes := 1, rowBytes(ids[0])
			for end < min(len(ids), recordFenceBatch) && bytes+rowBytes(ids[end]) <= issueMutationRowsBatchBytes {
				bytes += rowBytes(ids[end])
				end++
			}
			page := ids[:end]
			where, args := bindList("id", page)
			// Compare in SQL so a resized row never enters the driver.
			where += " AND CASE id" + strings.Repeat(" WHEN ? THEN data=?", end) + " END"
			for _, id := range page {
				args = append(args, id, expected[id])
			}
			locked, err := queryStrings(ctx, tx, prefix+where+" ORDER BY "+rowLockOrder(tx.dialect, "id")+r.small.lock, append(scope, args...)...)
			if err != nil {
				return err
			}
			if len(locked) != end {
				return ErrConcurrentWrite
			}
			// Unique exact IDs from this primary-key scope also establish
			// distinct upsert targets under the database collation.
			if r.reuseInbox && !slices.Equal(page, locked) {
				for _, id := range locked {
					if !slices.Contains(page, id) {
						r.reuseInbox = false
					}
				}
			}
			ids = ids[end:]
		}
		return nil
	}
	if err := lock("delivery", "", r.notificationRows[r.notifications:], func(i int) string { return r.data.NotificationDeliveries[i].ID }); err != nil {
		return err
	}
	return lock("notification", r.write.IssueID, r.notificationRows[:r.notifications], func(i int) string { return r.data.Notifications[i].ID })
}

// persistSubscriptions writes the changed thread subscriptions. The returned
// publication is nil unless this replica's image is exactly the predecessor.
func (r *discussionWriteInputs) persistSubscriptions(ctx context.Context, before []domain.ThreadSubscription) (_ *metadataLogicalPublication, err error) {
	next := r.data.ThreadSubscriptions
	if len(before) == len(next) && (len(next) == 0 || reflect.DeepEqual(before, next)) {
		return nil, nil
	}
	if err := validateDiscussionThreadEdits(before, next, r.write.IssueID); err != nil {
		return nil, err
	}
	s, tx, workspace := r.owner.store, r.small.tx, r.small.workspace
	changes, _, err := scaleRecordChanges(ctx, r.owner, domain.Bootstrap{ThreadSubscriptions: before}, domain.Bootstrap{ThreadSubscriptions: next})
	if err != nil {
		return nil, err
	}
	for _, change := range changes {
		if change.field != "threadSubscriptions" {
			return nil, ErrBoundedMetadataCoverage
		}
	}
	if !r.split["threadSubscriptions"] {
		if err := ensureOAuthMetadataShape(ctx, tx, workspace, "threadSubscriptions", "array", r.small.lock); err != nil {
			return nil, err
		}
	}
	if err := scaleWriteChanges(ctx, tx, workspace, issueReferences{}, changes); err != nil {
		return nil, err
	}
	source, err := s.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		return nil, err
	}
	// The publication compares against this generation when it installs.
	r.owner.release = append(r.owner.release, source.Release)
	if source.Stamp() != r.small.base || source.behind.Load() {
		return nil, nil
	}
	installed, updated, ordinals, ok, err := r.installedSubscriptions(ctx, source, before, next)
	if err != nil || !ok {
		return nil, err
	}
	candidate, err := s.discussionThreadPostimage(ctx, source, installed, updated, r.write.IssueID, ordinals)
	if err != nil {
		return nil, err
	}
	publication, err := s.prepareMetadataLogicalPublication(ctx, tx, workspace, candidate, r.small.base, true, false)
	if err != nil {
		candidate.Release()
		return nil, err
	}
	publication.capture.recordFenced = true
	publication.expected, publication.summaryInstall = source, true
	return publication, nil
}

// Match the locked thread against the installed generation. Keep their
// native order and positions for publication, including an empty selection
// when creating the first subscription. A concurrent change skips installation.
func (r *discussionWriteInputs) installedSubscriptions(ctx context.Context, source *metadataLogicalSource, before, next []domain.ThreadSubscription) (installed, updated []domain.ThreadSubscription, ordinals []int, ok bool, err error) {
	if err := source.Retain(); err != nil {
		return nil, nil, nil, false, err
	}
	read := &issueHotInputs{store: r.owner.store, source: source}
	r.owner.release = append(r.owner.release, read.close)
	issues := map[string]bool{r.write.IssueID: true}
	threads := map[string]bool{r.subscriptionThread: true}
	index, _, _ := metadataLogicalField("threadSubscriptions")
	ordinals = make([]int, 0, len(before))
	err = source.fields[index].Children(ctx, func(ordinal reflect.Value, record metadataLogicalNode) error {
		if match, err := issueHotMatches(ctx, record, "CommentID", threads); err != nil || !match {
			return err
		}
		if match, err := issueHotMatches(ctx, record, "IssueID", issues); err != nil || !match {
			return err
		}
		ordinals = append(ordinals, int(ordinal.Int()))
		return read.appendSelected(ctx, index, []metadataLogicalIndexed{{node: record}})
	})
	if err != nil {
		return nil, nil, nil, false, err
	}
	installed = read.data.ThreadSubscriptions
	byID := func(a, b domain.ThreadSubscription) int { return strings.Compare(a.ID, b.ID) }
	if len(installed) != len(before) || len(before) > 0 && !reflect.DeepEqual(slices.SortedFunc(slices.Values(installed), byID), before) {
		return nil, nil, nil, false, nil
	}
	values := make(map[string]domain.ThreadSubscription, len(next))
	for _, item := range next {
		values[item.ID] = item
	}
	for _, item := range installed {
		if value, found := values[item.ID]; found {
			delete(values, item.ID)
			updated = append(updated, value)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(values)) {
		updated = append(updated, values[id])
	}
	return installed, updated, ordinals, true, nil
}
