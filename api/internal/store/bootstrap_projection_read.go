package store

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// IssueBootstrapRead owns the HTTP paged bootstrap's projected headers and
// streamed body references. Data is an intermediate projection, not a public
// response: opaque body tokens must pass through WriteJSON. The handler's dead
// project/initiative updates, provider jobs, comment actions and loop history
// fields are omitted before materialization; the handler supplies their final
// nil/empty response shapes.
type IssueBootstrapRead struct {
	Data       domain.Bootstrap
	body       *bootstrapBodyProjection
	owner      *ResourceRead
	access     AccessContext
	epoch      string
	head       string
	keyed      bool
	principal  string
	borrowed   bool
	sessionSQL bool
	eventHead  int64
	output     *issueBootstrapOutput
	once       sync.Once
	// resident: Data came from a shared image that matches the pinned
	// source's projected fields. It holds
	// every value itself (no body tokens); the caller encodes it as flag-off
	// does, and WriteJSON refuses it.
	resident            bool
	sessionImageHit     bool // SQL matched the image directly. The pinned source can be older.
	encodingGenerations [len(bootstrapEncodingFields)]IssueBootstrapGeneration
}

type residentBootstrapKey struct{}
type bootstrapPolicyOwnerKey struct{}
type bootstrapJournalHeadKey struct{}
type pagedBootstrapBodiesKey struct{}

var issueBootstrapOmissions = []string{
	"ProjectUpdates", "InitiativeUpdates", "ProviderJobs", "CommentActions",
	"LoopRuns", "LoopVersions", "LoopAttachments",
}

var installedIssueBootstrapOmissions = slices.Concat(issueBootstrapOmissions, []string{
	"Issues", "Comments", "Activities", "Notifications", "NotificationDeliveries", "NextIssueNumber",
})

// Both resident reuse and its view use the bounded projection's omissions.
// The allocation sequence (NextIssueNumber) is needed only by writers.
var residentBootstrapFields, residentAuthenticatedBootstrapFields, residentBootstrapZeroFields = func() ([]string, []string, []int) {
	var fields, authenticated []string
	var zero []int
	typ := reflect.TypeFor[domain.Bootstrap]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		name := jsonFieldName(field)
		if name == "-" || slices.Contains(installedIssueBootstrapOmissions, field.Name) {
			zero = append(zero, i)
		} else {
			fields = append(fields, name)
			if name != "issueSuggestions" {
				authenticated = append(authenticated, name)
			}
		}
	}
	return fields, authenticated, zero
}()

// WithResidentBootstrap lets BeginIssueBootstrapRead serve a read whose
// caller encodes Data itself (IssueBootstrapRead.Resident) from the resident
// decoded image of the workspace's generation.
func WithResidentBootstrap(ctx context.Context) context.Context {
	return context.WithValue(ctx, residentBootstrapKey{}, true)
}

// WithBootstrapJournalHead captures a replay cursor in the bootstrap's SQL snapshot.
func WithBootstrapJournalHead(ctx context.Context) context.Context {
	return context.WithValue(ctx, bootstrapJournalHeadKey{}, true)
}

// WithPagedBootstrapBodiesOmitted tells BeginIssueBootstrapRead that the
// caller sends the paged bootstrap without project descriptions and document
// bodies (PagedIssueBootstrapBodies): a bounded projection then neither
// tokenizes nor reads them and marks the rows itself. A resident read still
// shares the image's complete values; the caller omits them from its copy.
func WithPagedBootstrapBodiesOmitted(ctx context.Context) context.Context {
	return context.WithValue(ctx, pagedBootstrapBodiesKey{}, true)
}

func pagedBootstrapBodiesOmitted(ctx context.Context) bool {
	omitted, _ := ctx.Value(pagedBootstrapBodiesKey{}).(bool)
	return omitted
}

// EventHead is the legacy change cursor captured by the session projection.
func (r *IssueBootstrapRead) EventHead() int64 { return r.eventHead }

func (r *IssueBootstrapRead) JournalSnapshot() (epoch, head string) {
	return r.epoch, r.head
}

// DeliveryAuthority identifies the live authority to check before sending a
// prepared HTTP bootstrap to another request in the same batch.
func (r *IssueBootstrapRead) DeliveryAuthority() (workspaceID, epoch string) {
	if r.borrowed || r.keyed || r.principal == "" {
		return "", ""
	}
	return r.Data.Workspace.ID, r.epoch
}

func residentBootstrapRequested(ctx context.Context) bool {
	requested, _ := ctx.Value(residentBootstrapKey{}).(bool)
	return requested
}

// Resident reports that Data holds the complete values (read from the
// resident image): the caller encodes Data directly after Prepare, and
// WriteJSON is not available.
func (r *IssueBootstrapRead) Resident() bool { return r != nil && r.resident }

func (r *IssueBootstrapRead) findResidentImage(ctx context.Context, workspace string) (*coldDecodedImage, error) {
	image, _, err := r.owner.store.metadataResidency.readResidentImage(ctx, workspace, r.residentImageRequest())
	return image, err
}

// residentImageRequest asks for the image of the read's pinned generation.
func (r *IssueBootstrapRead) residentImageRequest() residentImageRequest {
	request := residentImageRequest{source: r.owner.source, scope: residentImageBootstrap, session: r.sessionSQL}
	if r.principal != "" {
		request.scope = residentImageAuthenticatedBootstrap
	}
	return request
}

func (r *IssueBootstrapRead) useResidentImage(ctx context.Context, image *coldDecodedImage) error {
	view := residentBootstrapView(image)
	if err := image.admitBootstrapView(ctx, r.owner, view); err != nil {
		return err
	}
	if r.sessionImageHit {
		// The stamped image owns the snapshot's nil/empty shape.
		view.IssueSuggestions = view.IssueSuggestions[:0:0]
	} else if r.principal != "" {
		// The team filter drops all suggestions when there are no inline
		// issues. Preserve the pinned slice's nil/empty JSON shape.
		index, _, _ := metadataLogicalField("issueSuggestions")
		nilValue, err := r.owner.source.fields[index].isNil(ctx)
		if err != nil {
			return err
		}
		view.IssueSuggestions = nil
		if !nilValue {
			view.IssueSuggestions = []domain.IssueSuggestion{}
		}
	}
	if r.sessionSQL {
		image.markUsed()
	}
	r.Data, r.resident = view, true
	r.setEncodingGenerations(image)
	return nil
}

// A session may have already patched a generation ahead of this replica.
// Keep it as a candidate until SQL identifies the snapshot. Only a cache hit
// leaves room for a patch: a cold build followed by a racing commit falls
// back to the bounded projection instead of building twice.
func (r *IssueBootstrapRead) sessionImageCandidate(ctx context.Context, workspace string) (*coldDecodedImage, bool) {
	budget := coldDecodeCacheBudget()
	installed := r.owner.source.Stamp()
	if budget <= 0 || installed.workspaceID == "" || installed.revision < 0 || r.owner.source.behind.Load() {
		return nil, false
	}
	key := coldDecodeCacheKey{workspace: workspace, stripped: pagedBootstrapBodiesOmitted(ctx), session: true}
	cached := r.owner.store.metadataResidency.cachedImage(key)
	if cached != nil && cached.bytes <= budget && metadataStampPrecedes(installed, cached.sessionStamp) {
		return cached, true
	}
	key.session = false
	cached = r.owner.store.metadataResidency.cachedImage(key)
	var full *coldDecodedImage
	if key.stripped {
		full = r.owner.store.metadataResidency.cachedResidentImage(workspace)
	}
	image, err := r.findResidentImage(ctx, workspace)
	if err != nil || image == nil || image.bytes > budget {
		return nil, false
	}
	return image, image == cached || image == full
}

// sessionSnapshotImage runs only against the exact source of this SQL
// snapshot. Nothing here waits for a build or publishes a workspace.
func (r *IssueBootstrapRead) sessionSnapshotImage(ctx context.Context, workspace string, stamp copyStamp, image *coldDecodedImage, patch bool) *coldDecodedImage {
	budget := coldDecodeCacheBudget()
	if budget <= 0 || stamp.workspaceID == "" || stamp.revision < 0 || r.owner.source.Stamp() != stamp || r.owner.source.behind.Load() {
		return nil
	}
	residency := r.owner.store.metadataResidency
	request := r.residentImageRequest()
	request.stripped = pagedBootstrapBodiesOmitted(ctx)
	if patch && image != nil && image.sessionStamp.revision <= stamp.revision && image.bytes <= budget/2 && ctx.Value(authorizationSnapshotKey{}) == nil {
		if unlock, ok := residency.residentBuilds.tryLock(workspace); ok {
			defer unlock()
			// Another request may have patched this exact revision while
			// we recovered the source, with different frame origins.
			key := coldDecodeCacheKey{workspace: workspace, stripped: request.stripped, session: true}
			if cached := residency.cachedImage(key); cached != nil && cached.sessionStamp == stamp && cached.bytes <= budget {
				return cached
			}
			current, _ := residency.residentImageFrom(ctx, workspace, request, image, true)
			return current
		}
	}
	current, _ := residency.currentResidentImage(ctx, workspace, request)
	if current != nil && current.bytes <= budget {
		return current
	}
	return nil
}

// beginPolicySnapshot opens the read's SQL snapshot and binds the generation
// exact at it, with a bounded amount of work however many writers commit
// meanwhile. Under twenty concurrent OAuth flows the read used to open its
// snapshot four times, rebuild the image of each newer installed generation
// in between, wait out a 2 s refresh behind the writers' lock and then read
// every row of its fields anyway: about 11 s.
//
// Readers waiting for an image build leave SQL connections free, so the
// image of the installed generation is found before the snapshot opens. When
// the snapshot is ahead of that generation:
//   - a local commit and its install can straddle the snapshot's first read:
//     the read gives the install one short window and opens it again;
//   - when the installed generation is the snapshot's (adopted), the read
//     finds that generation's shared image once, again outside the snapshot;
//   - a generation still behind is refreshed from the known publication
//     once, only while no writer holds the lock (it never queues);
//   - after that the read binds its snapshot's own generation in place
//     (recoverSnapshotSource: derived from the known publication and the
//     rows changed since, when it can) and patches the image it found with
//     the fields that changed (residentImageFrom).
func (r *IssueBootstrapRead) beginPolicySnapshot(ctx context.Context, workspace string) (_ *sqlTx, err error) {
	s := r.owner.store
	resident := residentBootstrapRequested(ctx)
	var tx *sqlTx
	defer func() {
		if err != nil && tx != nil {
			_ = tx.Rollback()
		}
	}()
	var image *coldDecodedImage
	var patch bool
	if resident && r.sessionSQL {
		image, patch = r.sessionImageCandidate(ctx, workspace)
	} else if resident {
		if image, err = r.findResidentImage(ctx, workspace); err != nil {
			return nil, err
		}
	}
	found := r.owner.source
	refreshed, refound := false, false
	for attempt := 1; ; attempt++ {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, err
		}
		if !s.RecordJournalReady() {
			if r.sessionSQL {
				return nil, ErrRecordJournalUnavailable
			}
			break
		}
		if r.sessionSQL {
			observeBootstrapSnapshot(ctx, true)
		}
		var stamp copyStamp
		stamp, r.epoch, err = s.accessStampAndEpochFrom(ctx, tx, workspace)
		if err != nil {
			return nil, err
		}
		if r.sessionSQL {
			// Require positive revision evidence even for sources whose write
			// committed without an exact stamp. Never install on this read.
			if r.epoch == "" {
				return nil, ErrRecordJournalUnavailable
			}
			if patch && image.sessionStamp.workspaceID != "" && image.sessionStamp == stamp && ctx.Value(authorizationSnapshotKey{}) == nil {
				r.sessionImageHit = true
				break
			}
			recoverSource := found.Stamp() != stamp || found.behind.Load()
			if recoverSource {
				recovery := telemetry.Begin(ctx, telemetry.BootstrapSnapshotRecover)
				err = r.owner.recoverSnapshotSource(ctx, tx, workspace, stamp, residentBootstrapFields)
				recovery.End()
				if err != nil {
					return nil, err
				}
			}
			if resident && (image == nil || recoverSource || image.sessionStamp.workspaceID != "") {
				image = r.sessionSnapshotImage(ctx, workspace, stamp, image, patch)
			}
			break
		}
		err = checkDirectorySource(r.owner.source, stamp)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrResourceAccessChanged) {
			return nil, accessChangedDuringRead(err)
		}
		if r.owner.adoptDirectorySnapshotSource(ctx, workspace, stamp) {
			if !resident || refound {
				break
			}
			// An unrelated commit leaves the image's frames current.
			current, err := coldImageCurrent(ctx, image, r.owner.source, residentAuthenticatedBootstrapFields)
			if err != nil {
				return nil, err
			}
			if current {
				found = r.owner.source
				break
			}
			refound = true
			if err := tx.Rollback(); err != nil {
				return nil, err
			}
			tx = nil
			if image, err = r.findResidentImage(ctx, workspace); err != nil {
				return nil, err
			}
			found = r.owner.source
			continue
		}
		if attempt == 1 || !refreshed {
			if err := tx.Rollback(); err != nil {
				return nil, err
			}
			tx = nil
			if attempt == 1 {
				wait := telemetry.Begin(ctx, telemetry.BootstrapSnapshotRetry)
				err = concurrentWriteBackoff(ctx, attempt)
				wait.End()
				if err != nil {
					return nil, err
				}
			} else {
				refreshed = true
				refresh := telemetry.Begin(ctx, telemetry.BootstrapSnapshotRefresh)
				s.tryRefreshKnownMetadataSourceNow(ctx, workspace)
				refresh.End()
			}
			continue
		}
		recovery := telemetry.Begin(ctx, telemetry.BootstrapSnapshotRecover)
		err = r.owner.recoverSnapshotSource(ctx, tx, workspace, stamp, residentBootstrapFields)
		recovery.End()
		if err != nil {
			return nil, err
		}
		break
	}
	if !r.sessionSQL && image != nil && r.owner.source != found {
		// The snapshot's generation is not the one the image decodes.
		if image, err = s.metadataResidency.residentImageFrom(ctx, workspace, r.residentImageRequest(), image, false); err != nil {
			return nil, err
		}
	}
	if image != nil {
		held := len(r.owner.release)
		if err := r.useResidentImage(ctx, image); err != nil {
			if !r.sessionSQL || !errors.Is(err, ErrMetadataWorkBudget) {
				return nil, err
			}
			// View admission can reserve the containers before declining
			// the strings. Return both before trying the bounded projection.
			for _, release := range r.owner.release[held:] {
				release()
			}
			r.owner.release = r.owner.release[:held]
			if r.sessionImageHit {
				return tx, r.owner.recoverSnapshotSource(ctx, tx, workspace, image.sessionStamp, residentBootstrapFields)
			}
		}
	}
	return tx, nil
}

// issueBootstrapOutput is a prepared read's bound output and the stream's
// admitted scratch (Prepare).
type issueBootstrapOutput struct {
	source       *metadataLogicalSource
	replacements map[int64]metadataLogicalNode
	scratch      *ResourceRead
}

// ErrAccessChanged reports that the workspace's authorization changed while
// a read held its access, so its projection may be stale. The principal may
// well still have access: a caller can read again (a fresh read refuses a
// principal who lost it). Callers that do not retry see ErrAuthForbidden.
var ErrAccessChanged = fmt.Errorf("%w: workspace authorization changed during the read", ErrAuthForbidden)

func accessChangedDuringRead(err error) error {
	if errors.Is(err, ErrAuthForbidden) {
		return ErrAccessChanged
	}
	return err
}

func (r *IssueBootstrapRead) Close() {
	if r != nil {
		r.once.Do(func() {
			r.Data = domain.Bootstrap{}
			r.access = AccessContext{}
			r.principal = ""
			if r.output != nil {
				r.output.scratch.Close()
				r.output = nil
			}
			if r.body != nil {
				r.body.Close()
				r.body = nil
			}
			if r.owner != nil {
				r.owner.Close()
				r.owner = nil
			}
		})
	}
}

func (r *IssueBootstrapRead) TransferOutput(ctx context.Context) error {
	if r == nil || !registerMetadataOutputClose(ctx, r.Close) {
		r.Close()
		return recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
	}
	return nil
}

// StreamString borrows its chunk buffer only until visit returns. It accepts
// unchanged body tokens and newly generated literal strings.
func (r *IssueBootstrapRead) StreamString(ctx context.Context, value string, visit func([]byte) error) error {
	if r == nil || r.body == nil && !r.resident || r.owner == nil || visit == nil {
		return ErrBoundedMetadataCoverage
	}
	if node, found := r.body.originalString(value); found {
		if node.typ.Kind() != reflect.String {
			return ErrBoundedMetadataCoverage
		}
		cursor := metadataLogicalCursor{node, node.offset + 16, ctx}
		length, err := r.owner.nativeUint(&cursor)
		if err != nil {
			return err
		}
		for length > 0 {
			size := min(length, uint64(len(r.owner.buffer)))
			if err := cursor.read(r.owner.buffer[:size]); err != nil {
				return err
			}
			if err := visit(r.owner.buffer[:size]); err != nil {
				return err
			}
			length -= size
		}
		return ctx.Err()
	}
	for len(value) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		size := min(len(value), len(r.owner.buffer))
		copy(r.owner.buffer[:], value[:size])
		if err := visit(r.owner.buffer[:size]); err != nil {
			return err
		}
		value = value[size:]
	}
	return ctx.Err()
}

// BeginIssueBootstrapRead preserves the paged accessor's source distinction:
// authenticated explicit snapshots retain all handed collections; ordinary
// and development reads clear the five heavy collections before projection.
// An optional session projection runs synchronously in the owned snapshot.
// It must not retain the context or read, or write a response. Failed work
// admission can retry the complete projection.
func (s *SQLiteStore) BeginIssueBootstrapRead(ctx context.Context, workspace, userID string, key *domain.APIKey, session ...func(context.Context, *IssueBootstrapRead) error) (*IssueBootstrapRead, error) {
	_, borrowed := ctx.Value(workspaceReadKey{}).(workspaceRead)
	var project func(context.Context, *IssueBootstrapRead) error
	if len(session) != 0 {
		if len(session) != 1 || session[0] == nil || borrowed || workspace == "" || userID == "" || key != nil {
			return nil, ErrBoundedMetadataCoverage
		}
		project = session[0]
	}
	if !residentBootstrapRequested(ctx) || borrowed {
		return s.beginIssueBootstrapRead(ctx, workspace, userID, key, project)
	}
	deadline := time.Now().Add(time.Duration(metadataWorkRetryWait.Load()))
	for {
		attempt, demand := withMetadataWorkDemand(ctx)
		read, err := s.beginIssueBootstrapRead(attempt, workspace, userID, key, project)
		// A failed attempt has closed its projection and rolled back its SQL
		// snapshot. The next attempt resolves source and authority afresh.
		if !MetadataWorkContended(err) || !s.awaitMetadataWork(ctx, demand, deadline) {
			return read, err
		}
	}
}

func (s *SQLiteStore) beginIssueBootstrapRead(ctx context.Context, workspace, userID string, key *domain.APIKey, project func(context.Context, *IssueBootstrapRead) error) (_ *IssueBootstrapRead, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	read := &IssueBootstrapRead{owner: &ResourceRead{store: s}, principal: userID, keyed: key != nil, sessionSQL: project != nil}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if err := read.owner.reserve(ctx, 2<<20); err != nil {
		return nil, err
	}
	held, borrowed := ctx.Value(workspaceReadKey{}).(workspaceRead)
	borrowed = borrowed && held.database == s.db
	if borrowed && held.reader == nil {
		return nil, ErrMetadataRecordQuery
	}
	read.borrowed = borrowed
	handed := borrowed && userID != "" && (workspace == "" || workspace == held.workspace)
	if handed {
		workspace = held.workspace
		stamp, _, stampErr := s.accessStampAndEpoch(ctx, workspace)
		if stampErr != nil {
			return nil, stampErr
		}
		read.owner.source, err = captureMetadataLogicalSource(ctx, held.metadata, stamp)
	} else {
		installed, found, beginErr := s.BeginInstalledMetadataRead(ctx, workspace)
		if beginErr != nil {
			return nil, beginErr
		}
		if !found {
			if userID == "" {
				return nil, sql.ErrNoRows
			}
			return nil, ErrAuthForbidden
		}
		defer installed.Close()
		workspace = installed.workspace
		read.owner.source, err = installed.retainSource(ctx, workspace)
	}
	if err != nil {
		return nil, err
	}
	tx := held.reader
	if userID != "" && !borrowed {
		tx, err = read.beginPolicySnapshot(ctx, workspace)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
	} else if !handed && residentBootstrapRequested(ctx) {
		image, err := read.findResidentImage(ctx, workspace)
		if err != nil {
			return nil, err
		}
		if image != nil {
			if err := read.useResidentImage(ctx, image); err != nil {
				return nil, err
			}
		}
	}
	// The response's metadata from here on: the path that serves the read
	// and its own duration (issue #283 telemetry).
	projectionStarted := time.Now()
	served := "bounded"
	if read.resident {
		served = "resident"
	}
	defer func() {
		elapsed := time.Since(projectionStarted)
		telemetry.RecordKind(ctx, telemetry.BootstrapProjection, served, projectionStarted, elapsed)
		traceResidentImage(ctx, func(s *telemetry.BootstrapImageSample) { s.Served, s.Projection = served, elapsed })
	}()
	if !read.resident {
		omitted := issueBootstrapOmissions
		if !handed {
			omitted = installedIssueBootstrapOmissions
		}
		read.body, err = s.beginBootstrapBodyProjectionWithOptions(ctx, read.owner.source, bootstrapBodyProjectionOptions{
			OmittedRootFields: omitted, OmitResourceBodies: pagedBootstrapBodiesOmitted(ctx),
		})
		if err != nil {
			return nil, err
		}
		read.Data = read.body.Data
		if !handed {
			read.Data.Issues = []domain.Issue{}
			read.Data.Comments = map[string][]domain.Comment{}
			read.Data.Activities = map[string][]domain.ActivityEvent{}
			read.Data.Notifications = []domain.Notification{}
			read.Data.NotificationDeliveries = []domain.NotificationDelivery{}
		}
	}
	snapshot := read.owner.metadataOutputContext(ctx)
	if userID == "" {
		if read.resident {
			// The development read decorates Data itself: it owns a copy.
			read.Data = coldImageCopy(ctx, read.Data, nil)
		}
		read.Data.ViewerRole = "admin"
		if read.Data.Workspace.URLKey == "" || read.Data.Viewer.ID == "" {
			return read, ctx.Err()
		}
		if !borrowed {
			tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
			if err != nil {
				return nil, err
			}
			defer tx.Rollback()
		}
		snapshot = context.WithValue(snapshot, workspaceReadKey{}, workspaceRead{
			database: s.db, workspace: workspace, reader: tx, metadata: read.Data,
		})
		if err := read.favoriteWork(snapshot); err != nil {
			return nil, err
		}
		if err := s.ApplyTeamDefaultFavorites(snapshot, &read.Data, read.Data.Viewer.ID); err != nil {
			return nil, err
		}
		return read, ctx.Err()
	}
	snapshot = context.WithValue(snapshot, workspaceReadKey{}, workspaceRead{
		database: s.db, workspace: workspace, reader: tx, metadata: read.Data,
	})
	document := &DocumentRead{Data: read.Data, owner: read.owner}
	if read.epoch != "" {
		// The policy snapshot already carries the live epoch for delivery.
		// Use one admitted principal row for the viewer and avoid building a
		// second team policy that neither projection nor encoding consumes.
		user, role, _, principalErr := s.resourceAccessPrincipal(snapshot, read.Data.Workspace.ID, userID, func(bytes uint64) error {
			return read.owner.reserve(snapshot, bytes)
		})
		if principalErr != nil {
			return nil, principalErr
		}
		if err := document.documentDirectoryProjectionWork(snapshot, userID, role); err != nil {
			return nil, err
		}
		data := CloneHydratedReadSnapshot(snapshot, read.Data)
		stripTrashLinks(&data)
		read.Data, err = s.pagedWorkspaceProjection(snapshot, data, userID, &domain.WorkspaceMember{User: user, Role: role}, read.body)
		if err != nil {
			return nil, err
		}
	} else {
		// Borrowed and compatibility reads retain the original access checks.
		memoContext, _ := withResourcePolicyMemo(snapshot, read.owner)
		if err := document.documentProjectionWork(memoContext, read.Data.Workspace.ID, userID); err != nil {
			return nil, err
		}
		read.access, err = s.ResolveAccess(memoContext, workspace, userID, key)
		if err != nil {
			return nil, err
		}
		read.Data, err = s.PagedWorkspaceMetadata(memoContext, workspace, userID)
	}
	if outputErr := metadataOutputError(snapshot); outputErr != nil {
		return nil, outputErr
	}
	if err != nil {
		return nil, err
	}
	if read.epoch != "" && snapshot.Value(bootstrapJournalHeadKey{}) == true && key == nil {
		if head, err := s.RecordJournalHead(snapshot, read.Data.Workspace.ID); err == nil {
			read.head = head
		}
	}
	read.Data.ProjectUpdates, read.Data.InitiativeUpdates = nil, nil
	read.Data.ProviderJobs, read.Data.CommentActions = nil, nil
	read.Data.LoopRuns, read.Data.LoopVersions, read.Data.LoopAttachments = nil, nil, nil
	if project != nil {
		read.eventHead, err = s.WorkspaceChangeHead(snapshot, workspace)
		if err != nil {
			return nil, err
		}
		// Only the resident bootstrap loop retries a busy policy admission
		// after releasing the projection and its SQL reader.
		if residentBootstrapRequested(ctx) {
			snapshot = context.WithValue(snapshot, bootstrapPolicyOwnerKey{}, s)
		}
		if err := project(snapshot, read); err != nil {
			return nil, err
		}
		if err := metadataOutputError(snapshot); err != nil {
			return nil, err
		}
	}
	if !borrowed {
		if err := tx.Rollback(); err != nil {
			return nil, err
		}
		if read.sessionSQL {
			observeBootstrapSnapshot(ctx, false)
		}
		if err := read.validateAccess(ctx); err != nil {
			return nil, err
		}
	}
	return read, ctx.Err()
}

func (r *IssueBootstrapRead) validateAccess(ctx context.Context) error {
	s := r.owner.store
	if r.epoch != "" {
		workspaceID := r.Data.Workspace.ID
		current, err := s.AuthzEpoch(ctx, workspaceID)
		if err != nil {
			return err
		}
		if current == r.epoch || !r.keyed && s.sessionPolicyEpoch(ctx, workspaceID, r.epoch) != "" {
			return nil
		}
		return ErrAccessChanged
	}
	err := s.ValidateAccess(ctx, r.access)
	if errors.Is(err, ErrAuthForbidden) && s.SessionAccessEpoch(ctx, r.access) != "" {
		return nil
	}
	return accessChangedDuringRead(err)
}

func (r *IssueBootstrapRead) favoriteWork(ctx context.Context) error {
	document := &DocumentRead{Data: r.Data, owner: r.owner}
	if err := document.documentProjectionRows(ctx,
		[]string{"d.id", "d.team_id", "d.resource_type", "d.resource_id", "d.position", "d.created_at", "d.updated_at"},
		`FROM team_default_favorites d JOIN team_memberships tm ON tm.team_id=d.team_id AND tm.workspace_id=? AND tm.user_id=? JOIN workspace_memberships m ON m.workspace_id=tm.workspace_id AND m.user_id=tm.user_id AND m.status='active' WHERE d.workspace_key=?`,
		r.Data.Workspace.ID, r.Data.Viewer.ID, r.Data.Workspace.URLKey); err != nil {
		return err
	}
	return document.documentProjectionRows(ctx, []string{"resource_type", "resource_id"},
		`FROM team_default_favorite_overrides WHERE workspace_key=? AND user_id=? AND hidden=1`,
		r.Data.Workspace.URLKey, r.Data.Viewer.ID)
}

// Prepare checks the read's authority, then admits and binds its output and
// the stream's scratch, so that every refusal comes before the caller writes
// anything (a response that has begun can only be cut off). WriteJSON
// prepares a read that was not prepared. A failed Prepare closes the
// projection: the read can only be closed.
func (r *IssueBootstrapRead) Prepare(ctx context.Context) error {
	if r == nil || r.body == nil && !r.resident || r.owner == nil {
		return ErrBoundedMetadataCoverage
	}
	if r.output != nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A handed read keeps the caller's authority snapshot, as the original
	// paged accessor does. A separate live read also cannot use its sole SQL
	// connection while that caller still owns the transaction.
	if r.principal != "" && !r.borrowed {
		if err := r.validateAccess(ctx); err != nil {
			return err
		}
	}
	if r.resident {
		// Data is complete and owned: nothing to bind, and the caller's
		// encoder needs no stream scratch.
		return nil
	}
	output, replacements, err := r.body.bind(ctx, r.Data)
	if err != nil {
		return err
	}
	if len(output.stores) != 1 {
		return ErrBoundedMetadataCoverage
	}
	scratch := &ResourceRead{store: r.owner.store}
	if err := scratch.reserve(context.WithValue(ctx, metadataWorkLeaseKey{}, nil), logicalJSONStreamWork); err != nil {
		scratch.Close()
		return err
	}
	r.output = &issueBootstrapOutput{source: output, replacements: replacements, scratch: scratch}
	return nil
}

// WriteJSON is the only public encoding boundary for Data. Binding finishes
// before the first write, and the encoder retains exact opaque source nodes.
func (r *IssueBootstrapRead) WriteJSON(ctx context.Context, dst io.Writer, rewrite ...MetadataJSONRewriter) (err error) {
	return r.WriteJSONWithFields(ctx, dst, nil, rewrite...)
}

// WriteJSONWithFields lets an owning snapshot stream SQL-backed root fields
// while retaining the same native metadata and body restoration boundary.
func (r *IssueBootstrapRead) WriteJSONWithFields(ctx context.Context, dst io.Writer, fieldWriter func(string, *bufio.Writer, *json.Encoder) (bool, error), rewrite ...MetadataJSONRewriter) (err error) {
	if r == nil || r.body == nil || r.resident || r.owner == nil || dst == nil || len(rewrite) > 1 {
		return ErrBoundedMetadataCoverage
	}
	if err := r.Prepare(ctx); err != nil {
		return err
	}
	output, replacements, scratch := r.output.source, r.output.replacements, r.output.scratch
	defer scratch.Close()
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	ctx = metadataLogicalSourceScratchContext(ctx, output)
	stream := &logicalJSONStream{
		ctx: ctx, owner: scratch, view: &WebhookAggregateRead{store: r.owner.store},
		out: bufio.NewWriterSize(dst, 64<<10),
	}
	if len(rewrite) == 1 {
		stream.rewrite = rewrite[0]
	}
	stream.replace = func(node metadataLogicalNode) (metadataLogicalNode, error) {
		if node.source != output.stores[0] {
			return node, nil
		}
		if original, found := replacements[node.offset]; found {
			return original, nil
		}
		return node, nil
	}
	defer func() {
		for _, release := range stream.view.releases {
			release()
		}
		if stream.stage != nil {
			err = errors.Join(err, stream.stage.Close())
		}
	}()
	plan, err := stream.view.plan(ctx, reflect.TypeFor[domain.Bootstrap]())
	if err != nil {
		return err
	}
	if err := stream.text("{"); err != nil {
		return err
	}
	first := true
	encoder := json.NewEncoder(stream.out)
	for _, field := range plan {
		if len(field.index) != 1 {
			return ErrBoundedMetadataCoverage
		}
		node := output.fields[field.index[0]]
		omit, err := stream.view.omitted(ctx, node, field)
		if err != nil {
			return err
		}
		if omit {
			continue
		}
		if !first {
			if err := stream.text(","); err != nil {
				return err
			}
		}
		first = false
		if err := stream.stringString(field.name); err != nil {
			return err
		}
		if err := stream.text(":"); err != nil {
			return err
		}
		if fieldWriter != nil {
			handled, err := fieldWriter(field.name, stream.out, encoder)
			if err != nil {
				return err
			}
			if handled {
				continue
			}
		}
		if err := stream.write(webhookJSONValue{node: node, quoted: field.quoted}, 1); err != nil {
			return err
		}
	}
	if err := stream.text("}\n"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return stream.out.Flush()
}
