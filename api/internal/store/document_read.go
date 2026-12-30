package store

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

type optionalResourceWindowKey struct{}

// DocumentReadRequest describes the repository's document selection contracts.
// Ref is empty for list authorization; Suffix is the indexed document API's
// additional reference rule. ProjectIDs includes proposed PATCH attachments.
type DocumentReadRequest struct {
	Window             []RecordKey // Optional read-only resource window. Retry individual refs on refusal.
	Ref                string
	ProjectIDs         []string
	TeamIDs            []string
	Trash              bool
	TrashOnly          bool
	Suffix             bool
	ReadOnly           bool
	ProjectionFallback bool
	// AuthorizationOnly omits the body and history for a PATCH preflight.
	AuthorizationOnly bool
	// PointPolicy selects only the policy used by single-document routes.
	PointPolicy bool
	Subscribers bool
	// History, with AuthorizationOnly, reads the document header the history
	// route's auxiliary read selects: every field except the current body
	// and attachments, versions included (their offloaded bodies unread).
	History bool
	// Summary allows a large live record's wire body to be read independently
	// of its projected metadata. Small and trashed records use the usual read.
	Summary bool
	// WireBody selects the streaming body for the editor's log-aware read.
	WireBody bool
	// Versioned requires a certified source for the editor's record revision.
	Versioned bool
	// StreamJSON is for detail callers that encode one field at a time.
	StreamJSON bool
	// SkipProjects leaves out the reciprocal project closure (the projects
	// that list the document as a resource): a caller that never reads
	// Data.Projects does not pay a scan of every project of the workspace.
	// Proposed ProjectIDs are not affected: they are still selected.
	SkipProjects bool
	// RecheckCredential reauthenticates a detail retry across an epoch change
	// or a point-policy retry with a new SQL snapshot.
	RecheckCredential func(context.Context) (*domain.APIKey, error)
}

// DocumentRead owns native callback inputs as well as their response lifetime.
// In particular, ContentData retains its installed Go types.
type DocumentRead struct {
	Data        domain.Bootstrap
	WireSummary bool
	owner       *ResourceRead
	stamp       copyStamp
	epoch       string
	workspace   string
	installed   bool
	origin      DocumentReadOrigin

	detailOrdinal int // one-based occurrence selected by the detail policy
	windowPolicy  *resourceAccessPolicy
	windowIDs     map[string]string
}

// DocumentReadOrigin names the metadata source a DocumentRead selected its
// document, grants and policy from.
type DocumentReadOrigin string

const (
	// DocumentReadInstalled: the installed source of the SQL generation
	// the read is authorized at.
	DocumentReadInstalled DocumentReadOrigin = "installed"
	// DocumentReadCanonical: canonical rows of that generation.
	DocumentReadCanonical DocumentReadOrigin = "canonical"
	// DocumentReadCaller: the caller-owned workspace snapshot of that
	// generation.
	DocumentReadCaller DocumentReadOrigin = "caller"
	// DocumentReadUnverifiedInstalled: an installed source with an unknown
	// stamp (this server's own patches, installedGenerationBehind), used
	// when canonical hydration is refused.
	DocumentReadUnverifiedInstalled DocumentReadOrigin = "unverified-installed"
	// DocumentReadStaleInstalled: an installed source that provably lacks
	// a commit of that generation (a known older revision, an unknown stamp
	// whose publication committed an older revision, or marked behind). A
	// viewer's read never selects a document from it.
	DocumentReadStaleInstalled DocumentReadOrigin = "stale-installed"
)

// InstalledSource reports whether the read selected its document from the
// current installed source, the one the auxiliary history read uses, rather
// than from canonical rows or a projection fallback.
func (r *DocumentRead) InstalledSource() bool {
	return r != nil && r.installed
}

// Origin reports the metadata source the read selected its document and
// grants from.
func (r *DocumentRead) Origin() DocumentReadOrigin {
	if r == nil {
		return ""
	}
	return r.origin
}

// RefuseDocumentCanonicalHydrationForTesting makes BeginDocumentRead refuse
// canonical hydration, as an oversized or over-budget workspace row does,
// until it is called with false.
func (s *SQLiteStore) RefuseDocumentCanonicalHydrationForTesting(refuse bool) {
	s.documentCanonicalRefused.Store(refuse)
}

// ValidateAuthority checks live authorization before a request publishes
// further rows (such as comments or version bodies) selected by this read.
func (r *DocumentRead) ValidateAuthority(ctx context.Context) error {
	if r == nil || r.owner == nil || r.owner.store == nil || r.workspace == "" {
		return errMetadataLogicalClosed
	}
	if r.origin == DocumentReadStaleInstalled {
		// The grants came from an older generation than r.stamp: no live
		// check of r.stamp can vouch for them.
		return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	s := r.owner.store
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == s.db && s.db.Stats().MaxOpenConnections == 1 {
		// As AuthzEpoch: a live read cannot take SQLite's sole connection
		// while the caller holds a snapshot on it.
		return ErrRecordJournalUnavailable
	}
	// A live read: never an enclosing snapshot's older revision.
	live := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{})
	return r.validateAuthorityStamp(live)
}

func (r *DocumentRead) validateAuthorityStamp(ctx context.Context) error {
	stamp, epoch, err := r.owner.store.accessStampAndEpoch(ctx, r.workspace)
	if err != nil {
		return err
	}
	checkRevision := epoch == "" || r.origin == DocumentReadUnverifiedInstalled || r.origin == DocumentReadStaleInstalled
	if stamp.workspaceID != r.stamp.workspaceID || epoch != r.epoch || checkRevision && stamp != r.stamp {
		return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	return ctx.Err()
}

// LoadRevisionBodies loads the offloaded bodies of the selected versions
// under this read's owner, as the auxiliary history read does.
func (r *DocumentRead) LoadRevisionBodies(ctx context.Context, revisions []domain.DocumentRevision) error {
	if r == nil || r.owner == nil || r.owner.source == nil {
		return errMetadataLogicalClosed
	}
	if len(revisions) > 200 {
		return ErrMetadataRecordQuery
	}
	value := &DocumentDirectoryValue{Document: domain.Document{Revisions: revisions}, owner: r.owner}
	return value.revisions(ctx, r.Data.Workspace.URLKey)
}

func (r *DocumentRead) Close() {
	if r == nil {
		return
	}
	r.Data = domain.Bootstrap{}
	r.windowPolicy, r.windowIDs = nil, nil
	r.owner.Close()
}

func (r *DocumentRead) WorkspaceRevision() string {
	return strconv.FormatInt(r.stamp.revision, 10)
}

var documentReadPolicyFields = []string{"teams", "teamSettings", "teamParents", "workspaceSettings"}

func documentReadRank(item domain.Document, request DocumentReadRequest) int {
	switch {
	case request.Ref == "":
		return 0
	case item.ID == request.Ref || item.SlugID == request.Ref:
		return 3
	case slices.Contains(item.PreviousSlugIDs, request.Ref):
		return 2
	case request.Suffix && domain.SlugSuffix(request.Ref) != "" && domain.SlugSuffix(item.SlugID) == domain.SlugSuffix(request.Ref):
		return 1
	}
	return 0
}

// BeginDocumentRead selects only the winning document and reciprocal project
// closure. Headers are transient, including on the canonical fallback. A caller
// lending a workspace snapshot owns its final live authority revalidation.
func (s *SQLiteStore) BeginDocumentRead(ctx context.Context, workspace, userID string, key *domain.APIKey, request DocumentReadRequest) (_ *DocumentRead, err error) {
	if len(request.Window) > 0 {
		if !s.BoundedMetadataEnabled() || len(request.Window) > MetadataRecordBatchMaxKeys {
			return nil, ErrMetadataRecordQuery
		}
		ctx = context.WithValue(ctx, optionalResourceWindowKey{}, true)
		request = DocumentReadRequest{Window: request.Window, ReadOnly: true, Suffix: true}
	}
	if !s.BoundedMetadataEnabled() {
		collections := []string{"documents", "projects"}
		if request.Trash {
			collections = append(collections, "trash")
		}
		data, err := s.SelectedDocumentMetadata(ctx, workspace, userID, key, collections, func(source domain.Bootstrap) (MetadataRecordScope, bool) {
			scope := MetadataRecordScope{Fields: append(slices.Clone(documentReadPolicyFields), "favorites")}
			best, rank := -1, 0
			for index, item := range source.Documents {
				if next := documentReadRank(item, request); next > rank {
					best, rank = index, next
				}
			}
			if best >= 0 && !request.TrashOnly {
				item := source.Documents[best]
				scope.Read = append(scope.Read, RecordKey{Kind: "documents", ID: item.ID})
				for _, project := range source.Projects {
					if slices.Contains(item.ProjectIDs, project.ID) || slices.Contains(request.ProjectIDs, project.ID) || slices.ContainsFunc(project.Resources, func(resource domain.ProjectResource) bool { return resource.ID == item.ID }) {
						scope.Read = append(scope.Read, RecordKey{Kind: "projects", ID: project.ID})
					}
				}
			}
			if request.Trash {
				for _, entry := range source.Trash {
					var item domain.Document
					if entry.ResourceType == "document" && json.Unmarshal(entry.Payload, &item) == nil && (documentReadRank(item, request) != 0 || request.Suffix && (entry.ID == request.Ref || entry.ResourceID == request.Ref)) {
						scope.Read = append(scope.Read, RecordKey{Kind: "trash", ID: entry.ID})
					}
				}
			}
			return scope, true
		})
		if request.ProjectionFallback && errors.Is(err, ErrMetadataPageBudget) {
			// The scoped read refused an oversized selection. The caller owns
			// the fallback projection and its authorization.
			return &DocumentRead{}, errors.Join(ErrResourceAccessChanged, err)
		}
		return &DocumentRead{Data: data}, err
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	owner := &ResourceRead{store: s}
	read := &DocumentRead{owner: owner}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if err = owner.reserve(ctx, 2<<20); err != nil {
		return nil, err
	}
	existing, borrowed := ctx.Value(workspaceReadKey{}).(workspaceRead)
	borrowed = borrowed && existing.database == s.db && existing.workspace == workspace
	var tx *sqlTx
	var callerData, policy domain.Bootstrap
	if borrowed {
		tx, callerData = existing.reader, existing.metadata
		if tx == nil {
			return nil, ErrMetadataRecordQuery
		}
	} else {
		defer func() {
			if tx != nil {
				_ = tx.Rollback()
			}
		}()
	}
	var stamp copyStamp
	var epoch string
	var source *metadataLogicalSource
	var current bool
	const publicationAttempts = 5
	for attempt := 1; ; attempt++ {
		if !borrowed {
			tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
			if err != nil {
				return nil, err
			}
		}
		stamp, epoch, err = s.accessStampAndEpochFrom(ctx, tx, workspace)
		if err != nil {
			return nil, err
		}
		if request.PointPolicy && !borrowed {
			s.mu.RLock()
			policy = s.workspaces[workspace]
			source, err = s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
			s.mu.RUnlock()
		} else {
			source, err = s.retainMetadataLogicalSource(ctx, workspace)
		}
		if err != nil {
			return nil, err
		}
		current = source.Stamp() == stamp && !source.behind.Load()
		stale := !current && errors.Is(checkDirectorySource(source, stamp), ErrResourceAccessChanged)
		if !request.PointPolicy || borrowed || epoch == "" || !stale || attempt > publicationAttempts {
			owner.source = source
			break
		}
		// A point preflight can arrive between commit and publication. Leave
		// the connection available while waiting for the new source or reading
		// journal deltas for a peer commit.
		source.Release()
		if err = tx.Rollback(); err != nil {
			return nil, err
		}
		tx = nil
		if attempt == publicationAttempts {
			refresh := telemetry.Begin(ctx, telemetry.DocumentPolicySnapshotRefresh)
			s.tryRefreshKnownMetadataSource(ctx, workspace)
			refresh.End()
		} else if err = concurrentWriteBackoff(ctx, attempt); err != nil {
			return nil, err
		}
	}
	snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
	snapshot = owner.metadataOutputContext(snapshot)
	read.stamp, read.epoch, read.workspace = stamp, epoch, workspace
	if request.PointPolicy && key != nil && request.RecheckCredential != nil {
		checked, err := request.RecheckCredential(snapshot)
		if err != nil {
			return nil, err
		}
		if checked == nil || !reflect.DeepEqual(resourceAccessCredential(key), resourceAccessCredential(checked)) {
			return nil, ErrAuthForbidden
		}
	}
	owner.image = s.metadataResidency.cachedResidentImage(workspace)
	if request.PointPolicy && !borrowed && policy.Workspace.ID == stamp.workspaceID && source.Stamp().workspaceID == stamp.workspaceID && !source.lacksCommit(stamp) {
		read.installed, read.origin = current, DocumentReadInstalled
		if !current {
			read.origin = DocumentReadUnverifiedInstalled
		}
		if err = read.readDocumentAuthorization(snapshot, request, policy, userID); err != nil {
			return nil, err
		}
		if err = tx.Rollback(); err != nil {
			return nil, err
		}
		if err = read.ValidateAuthority(ctx); err != nil {
			return nil, err
		}
		return read, nil
	}
	if len(request.Window) > 0 && !current {
		return nil, ErrResourceAccessChanged
	}
	// A selector run against an older source can miss a new alias, even if
	// the canonical body for every previously known ID is still available.
	var recovered DocumentReadOrigin
	if !current && epoch != "" {
		switch {
		case callerData.Workspace.ID == stamp.workspaceID:
			candidate, err := read.documentCallerSource(snapshot, callerData, stamp, request)
			if err != nil {
				return nil, err
			}
			owner.source.Release()
			owner.source = candidate
			recovered = DocumentReadCaller
		case !s.documentCanonicalRefused.Load() && source.lacksCommit(stamp):
			if source.Stamp().workspaceID != stamp.workspaceID {
				return nil, ErrAuthForbidden
			}
			fields := append([]string{"workspace", "viewer", "documents"}, documentReadPolicyFields...)
			if !request.SkipProjects {
				fields = append(fields, "projects")
			}
			if !request.PointPolicy {
				fields = append(fields, "favorites")
			}
			if request.Trash {
				fields = append(fields, "trash")
			}
			recovery := telemetry.Begin(snapshot, telemetry.DocumentPolicySnapshotRecover)
			err := owner.recoverSnapshotSource(snapshot, tx, workspace, stamp, fields)
			recovery.End()
			if err != nil {
				return nil, err
			}
			recovered = DocumentReadCanonical
		}
	}
	canonical := false
	scope, selected, err := read.documentLegacyScope(snapshot, request, new(documentNativeChoice))
	if err != nil {
		return nil, err
	}
	valid := selected && validateMetadataRecordScope(scope) == nil
	// Validate related keys in pages and project them from one generation.
	wide := selected && request.Suffix && request.ReadOnly && request.Trash && !request.PointPolicy && len(scope.Write)+len(scope.Read) > MetadataRecordBatchMaxKeys
	if wide {
		for page := range slices.Chunk(slices.Concat(scope.Write, scope.Read), MetadataRecordBatchMaxKeys) {
			if err := validateMetadataRecordScope(MetadataRecordScope{Fields: scope.Fields, Read: page}); err != nil {
				return nil, err
			}
		}
		if !current && recovered == "" {
			if epoch == "" || s.documentCanonicalRefused.Load() || source.Stamp().workspaceID != stamp.workspaceID {
				return nil, ErrResourceAccessChanged
			}
			fields := append([]string{"workspace", "viewer", "documents", "projects", "favorites", "trash"}, documentReadPolicyFields...)
			if err := owner.recoverSnapshotSource(snapshot, tx, workspace, stamp, fields); err != nil {
				return nil, err
			}
			recovered = DocumentReadCanonical
		}
		valid = true
	}
	fallback := !valid
	if fallback && !request.ProjectionFallback {
		return nil, ErrResourceAccessChanged
	}
	if !current && recovered == "" {
		if valid && !s.documentCanonicalRefused.Load() {
			var raw []byte
			var size int
			err = s.db.QueryRowContext(snapshot, `SELECT LENGTH(data),CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END FROM workspace_states WHERE workspace_key=?`, MetadataRecordPageMaxBytes, workspace).Scan(&size, &raw)
			if err == nil && size <= MetadataRecordPageMaxBytes && raw != nil {
				if err = read.documentMarkerWork(snapshot, workspace, scope); err != nil {
					return nil, err
				}
				read.Data, err = s.decodeWorkspaceMetadata(WithMetadataRecords(snapshot, scope), workspace, raw, tx)
				canonical = err == nil
			}
			if err != nil && !errors.Is(err, ErrMetadataPageBudget) && !errors.Is(err, ErrMetadataRecordQuery) {
				return nil, err
			}
		}
		if !canonical {
			if !request.ProjectionFallback {
				return nil, ErrResourceAccessChanged
			}
			// The old server's selector/budget fallback reads its installed
			// projection when there is no caller-owned workspace snapshot.
			// When that source provably lacks a commit of the SQL generation
			// this read is authorized at, its grants, teams and roles may
			// predate a revocation: a viewer's read never selects a
			// document from it (below).
			fallback, err = true, nil
			read.Data = domain.Bootstrap{}
		}
	}
	read.installed = current && !fallback
	switch {
	case recovered != "":
		read.origin = recovered
	case canonical:
		read.origin = DocumentReadCanonical
	case fallback && callerData.Workspace.ID != "":
		read.origin = DocumentReadCaller
	case current:
		read.origin = DocumentReadInstalled
	case source.lacksCommit(stamp):
		// As installedGenerationBehind: a known older revision, a
		// generation marked behind, or an unknown stamp whose publication
		// committed an older revision provably lacks a commit.
		read.origin = DocumentReadStaleInstalled
	default:
		// An unknown stamp (this server's own patches, last committed at
		// this revision) is no evidence of another commit.
		read.origin = DocumentReadUnverifiedInstalled
	}
	if fallback && recovered == "" && callerData.Workspace.ID != "" {
		candidate, captureErr := read.documentCallerSource(snapshot, callerData, stamp, request)
		if captureErr != nil {
			return nil, captureErr
		}
		owner.source.Release()
		owner.source = candidate
	}
	if !canonical {
		for _, kind := range append([]string{"workspace", "viewer"}, documentReadPolicyFields...) {
			if err = read.documentNativeField(snapshot, kind, request.ReadOnly); err != nil {
				return nil, err
			}
		}
	}
	if len(request.Window) > 0 {
		// Resolve before projection. A hidden winner must never expose a lower-ranked alias.
		read.windowIDs = map[string]string{}
		seen := map[string]int{}
		for _, k := range request.Window {
			point := DocumentReadRequest{Ref: k.ID, Suffix: true, Trash: true, ReadOnly: true}
			var choice documentNativeChoice
			scope, ok, err := read.documentLegacyScope(snapshot, point, &choice)
			if err != nil || k.Kind != "documents" || k.ID == "" || !ok || len(scope.Read) != 0 || validateMetadataRecordScope(scope) != nil {
				return nil, ErrMetadataRecordQuery
			}
			if choice.id == "" {
				continue
			}
			read.windowIDs[k.ID] = choice.id
			if ordinal, ok := seen[choice.id]; ok {
				if ordinal != choice.ordinal {
					return nil, ErrMetadataRecordQuery
				}
				continue
			}
			seen[choice.id] = choice.ordinal
			doc, err := read.loadDocumentRecord(snapshot, choice.ordinal, choice.node, point)
			if err != nil {
				return nil, err
			}
			// With no matching project the single projection keeps dangling links.
			if len(doc.ProjectIDs) > 0 && len(scope.Write) == 1 {
				return nil, ErrMetadataRecordQuery
			}
			read.Data.Documents = append(read.Data.Documents, doc)
		}
	} else if !canonical && !request.TrashOnly && request.Ref != "" {
		var choice documentNativeChoice
		choice, err = read.documentChoice(snapshot, request)
		if err != nil {
			return nil, err
		}
		if choice.id != "" {
			if fallback {
				err = owner.visitNative(snapshot, "documents", func(_ int, candidate metadataLogicalNode) error {
					return owner.withHeader(snapshot, candidate, []string{"ID", "SlugID", "PreviousSlugIDs"}, func(header reflect.Value) error {
						if documentReadRank(header.Interface().(domain.Document), request) == 0 {
							return nil
						}
						value, err := read.loadDocumentRecord(snapshot, -1, candidate, request)
						if err == nil {
							read.Data.Documents = append(read.Data.Documents, value)
						}
						return err
					})
				})
			} else {
				var value domain.Document
				value, err = read.loadDocumentRecord(snapshot, choice.ordinal, choice.node, request)
				if err == nil {
					read.Data.Documents = []domain.Document{value}
				}
			}
			if err != nil {
				return nil, err
			}
		}
	}
	if !canonical && len(read.Data.Documents) > 0 {
		if wide {
			directory := DocumentDirectoryRead{owner: owner, Data: read.Data}
			if err = directory.readLinkedProjects(snapshot, true); err != nil {
				return nil, err
			}
			read.Data.Projects = directory.Data.Projects
		} else if !request.SkipProjects {
			if err = read.documentProjects(snapshot, request.ProjectIDs, request.ReadOnly); err != nil {
				return nil, err
			}
		}
		if !request.PointPolicy {
			if err = read.documentFavorites(snapshot); err != nil {
				return nil, err
			}
		}
	}
	if (!wide || userID == "") && !canonical && request.Trash && (request.Suffix || fallback || len(read.Data.Documents) == 0) {
		if err = read.documentTrash(snapshot, request); err != nil {
			return nil, err
		}
	}
	if read.origin == DocumentReadStaleInstalled && userID != "" && (len(read.Data.Documents) > 0 || len(read.Data.Trash) > 0) {
		// No source of this read's generation is available: canonical
		// hydration was refused and the installed source provably lacks a
		// commit. A stale source may still deny (nothing selected), but
		// it never authorizes a document. Callers retry an authority
		// change and finally answer it as retryable (503).
		return nil, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	if request.PointPolicy {
		err = read.projectDocumentAuthorization(snapshot, request, read.Data, userID)
	} else if userID != "" {
		err = read.documentProjectionWork(snapshot, stamp.workspaceID, userID)
		if err == nil {
			var access AccessContext
			read.Data, access, err = s.projectDocumentRecordMetadataWithAccess(snapshot, workspace, userID, key, read.Data, nil, nil, nil)
			if err == nil && wide {
				read.windowPolicy = access.policy
				err = read.documentTrash(snapshot, request)
			}
		}
	} else {
		stripTrashLinks(&read.Data)
		read.Data.ViewerRole = "admin"
	}
	if err != nil {
		return nil, err
	}
	if !borrowed {
		if err = tx.Rollback(); err != nil {
			return nil, err
		}
		if err = read.validateAuthorityStamp(ctx); err != nil {
			return nil, err
		}
	}
	// A borrowed read preserves its enclosing snapshot, including pool size
	// one. Its enclosing boundary owns the final live authority revalidation.
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return read, nil
}

func (r *DocumentRead) WindowDocument(ref string) (domain.Document, bool) {
	for _, doc := range r.Data.Documents {
		if doc.ID == r.windowIDs[ref] {
			return doc, true
		}
	}
	return domain.Document{}, false
}

// ProjectWindowLinks runs after document grants have been evaluated on the original links.
func (r *DocumentRead) ProjectWindowLinks(ctx context.Context, doc *domain.Document) error {
	if r.windowPolicy == nil {
		return nil
	}
	if doc.DeletedAt != nil && len(doc.ProjectIDs) > 0 {
		directory := DocumentDirectoryRead{owner: r.owner, Data: domain.Bootstrap{Documents: []domain.Document{*doc}}}
		if err := directory.readLinkedProjects(ctx, true); err != nil {
			return err
		}
		doc.ProjectIDs = slices.DeleteFunc(doc.ProjectIDs, func(id string) bool { return !r.windowPolicy.projectByID(directory.Data, id, true) })
	}
	doc.InheritedTeamIDs = slices.DeleteFunc(slices.Clone(doc.InheritedTeamIDs), func(id string) bool { return !r.windowPolicy.teamAllowed(id) })
	return nil
}

func (r *DocumentRead) loadDocumentRecord(ctx context.Context, ordinal int, node metadataLogicalNode, request DocumentReadRequest) (domain.Document, error) {
	if request.AuthorizationOnly && request.History {
		value, err := (&DocumentDirectoryRead{owner: r.owner}).header(ctx, node, directoryOutputFields(reflect.TypeFor[domain.Document](), "Content", "ContentState", "ContentData", "Attachments"))
		if err != nil {
			return domain.Document{}, err
		}
		return value.Interface().(domain.Document), nil
	}
	if request.AuthorizationOnly {
		fields := []string{
			"ID", "SlugID", "PreviousSlugIDs", "Creator", "TeamIDs",
			"InheritedTeamIDs", "IssueTeamID", "ProjectIDs", "IssueID", "Permissions", "Restricted",
			"Version", "ContentVersion", "CollaborationID",
		}
		if request.Subscribers {
			fields = append(fields, "SubscriberIDs")
		}
		value, err := r.owner.projectNode(ctx, node, fields...)
		if err != nil {
			return domain.Document{}, err
		}
		return value.Interface().(domain.Document), nil
	}
	if request.Summary && !request.ProjectionFallback && (request.WireBody || node.cost >= 1<<20) {
		doc, err := r.loadDocumentSummary(ctx, node)
		if err == nil {
			r.WireSummary = true
		}
		return doc, err
	}
	if node.cost <= (uint64(metadataWorkBytes())-(128<<10))/8 {
		value, err := r.owner.residentRecord(ctx, "documents", ordinal, node, request.ReadOnly)
		if err != nil {
			return domain.Document{}, err
		}
		return value.Interface().(domain.Document), nil
	}

	// Rich document bodies have many small logical frames. Charge decoded
	// values and their scratch first, then preflight actual JSON encoding work.
	const scratch = 1 << 20
	if node.cost > (uint64(metadataWorkBytes())-scratch)/2 {
		return domain.Document{}, ErrMetadataWorkBudget
	}
	decodeWork := node.cost*2 + scratch
	if err := r.owner.reserve(ctx, decodeWork); err != nil {
		return domain.Document{}, err
	}
	var value reflect.Value
	var err error
	if request.ReadOnly {
		value, err = node.WireValue(ctx, int(node.cost))
	} else {
		value, err = node.Value(ctx, int(node.cost))
	}
	if err != nil {
		return domain.Document{}, err
	}
	if request.StreamJSON {
		return value.Interface().(domain.Document), nil
	}
	encodeWork, err := metadataAggregatePayloadEncodingWork(ctx, value, 0)
	if err != nil {
		return domain.Document{}, err
	}
	if uint64(encodeWork) > uint64(metadataWorkBytes())-decodeWork {
		return domain.Document{}, ErrMetadataWorkBudget
	}
	if err := r.owner.reserve(ctx, uint64(encodeWork)); err != nil {
		return domain.Document{}, err
	}
	return value.Interface().(domain.Document), nil
}

func (r *DocumentRead) loadDocumentSummary(ctx context.Context, node metadataLogicalNode) (domain.Document, error) {
	fields := make([]string, 0, reflect.TypeFor[domain.Document]().NumField())
	for field := range reflect.TypeFor[domain.Document]().Fields() {
		switch field.Name {
		case "Content", "ContentState", "ContentData", "Revisions":
		default:
			fields = append(fields, field.Name)
		}
	}
	value, err := r.owner.projectNode(ctx, node, fields...)
	if err != nil {
		return domain.Document{}, err
	}
	document := value.Interface().(domain.Document)
	err = node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		if key.String() != "Revisions" {
			return nil
		}
		return child.Children(ctx, func(_ reflect.Value, revision metadataLogicalNode) error {
			value, err := r.owner.projectNode(ctx, revision, "ID", "DocumentID", "Title", "Author", "BotActor", "AuthorIDs", "CreatedAt", "StartedAt")
			if err == nil {
				document.Revisions = append(document.Revisions, value.Interface().(domain.DocumentRevision))
			}
			return err
		})
	})
	return document, err
}

// Preflight the columns actually transferred by the legacy live projector in
// the same repeatable snapshot. Installation JSON and its derived users have
// their own reader, registered into this read's output lifetime above.
func (r *DocumentRead) documentProjectionWork(ctx context.Context, accessWorkspaceID, userID string, actorIDs ...string) error {
	if err := r.documentPrincipalWork(ctx, accessWorkspaceID, userID); err != nil {
		return err
	}
	return r.documentRosterWork(ctx, userID, actorIDs...)
}

func (r *DocumentRead) documentPrincipalWork(ctx context.Context, accessWorkspaceID, userID string) error {
	// ResolveAccess runs before and after projection. Its principal query has
	// an independent workspace binding and can repeat the user on each grant.
	return r.documentProjectionRows(ctx,
		[]string{"u.id", "u.email", "u.name", "u.display_name", "u.avatar_url", "u.email_verified_at", "u.active", "u.deleted_at", "m.role", "m.status", "t.team_id", "t.role"},
		`FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id WHERE m.workspace_id=? AND m.user_id=?`,
		accessWorkspaceID, userID)
}

func (r *DocumentRead) documentRosterWork(ctx context.Context, userID string, actorIDs ...string) error {
	role, _, err := r.owner.store.WorkspaceRole(ctx, r.Data.Workspace.ID, userID)
	if err != nil {
		return err
	}
	return r.documentDirectoryProjectionWork(ctx, userID, role, actorIDs...)
}

// Read application members in directory order, including suspended accounts.
// Close the cursor before resolving policy or reading larger installations.
func (r *DocumentRead) projectViewerWork(ctx context.Context, tx *sqlTx, userID string) (bool, error) {
	workspace, s := r.Data.Workspace.ID, r.owner.store
	selection, args := taskMemberSelection(workspace, []string{userID})
	size := r.documentProjectionQuery([]string{"team_id", "user_id", "role", "joined_at", "origin"},
		"FROM team_memberships m WHERE workspace_id=?"+selection)
	guard := "0"
	var bindings []any
	if s.dialect == "sqlite" {
		// Dynamic storage types can change ID equality or fail numeric scans.
		guard = `CASE WHEN EXISTS (SELECT 1 FROM workspace_memberships m LEFT JOIN auth_users u ON u.id=m.user_id
			WHERE m.workspace_id=? AND (typeof(m.user_id)<>'text' OR typeof(u.id)<>'text' OR typeof(u.active)<>'integer'))
			OR EXISTS (SELECT 1 FROM team_memberships WHERE workspace_id=? AND typeof(user_id)<>'text')
			OR EXISTS (SELECT 1 FROM team_default_favorites WHERE workspace_key=? AND typeof(position) NOT IN ('integer','real'))
			THEN 1 ELSE 0 END`
		bindings = []any{workspace, workspace, r.Data.Workspace.URLKey}
	}
	length := r.owner.byteLength("a.data")
	query := "SELECT row_count,byte_count," + guard + ",apps.id,COALESCE(" + length + ",0),CASE WHEN " + length + "<=? THEN a.data END FROM (" + size + `) projection_work
		LEFT JOIN (SELECT u.id,u.display_name FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id
			WHERE m.workspace_id=? AND SUBSTR(u.id,1,4)='app_') apps ON 1=1
		LEFT JOIN application_installations a ON a.user_id=apps.id ORDER BY lower(apps.display_name),apps.id`
	bindings = append(append(bindings, metadataRecordChunkBytes), args...)
	rows, err := s.db.QueryContext(ctx, query, append(bindings, workspace)...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var apps []projectInstallation
	var count, sizeBytes int64
	for rows.Next() {
		var full, n int64
		var id, raw sql.RawBytes
		if err := rows.Scan(&count, &sizeBytes, &full, &id, &n, &raw); err != nil || full != 0 {
			return false, err
		}
		if bytes.HasPrefix(id, []byte("app_")) {
			if int64(len(raw)) != n {
				raw = nil // The ordinary reader checks the length and streams large records.
			}
			if err := r.owner.reserve(ctx, 4096+uint64(len(id))+uint64(len(raw))); err != nil {
				return false, err
			}
			apps = append(apps, projectInstallation{tx, string(id), bytes.Clone(raw)})
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, app := range apps {
		owned := context.WithValue(ctx, projectInstallationKey{}, app)
		if err := s.decorateAppUser(owned, &domain.User{ID: app.id}); err != nil {
			return false, err
		}
	}
	return true, r.reserveDocumentProjection(ctx, count, sizeBytes)
}

func (r *DocumentRead) documentDirectoryProjectionWork(ctx context.Context, userID, role string, actorIDs ...string) error {
	identity := `COALESCE((SELECT i.subject FROM auth_identities i WHERE i.user_id=u.id AND (i.provider IN ('oidc','saml') OR (i.provider='scim' AND i.issuer=m.workspace_id)) ORDER BY CASE WHEN i.provider='scim' THEN 0 ELSE 1 END,i.created_at,i.id LIMIT 1),'')`
	memberColumns := []string{"u.id", "u.email", "u.name", "u.display_name", "u.avatar_url", "u.email_verified_at", "u.active", "u.deleted_at", "m.role", "m.status", "m.joined_at", "m.last_seen_at", identity}
	var queries []string
	var bindings []any
	add := func(columns []string, from string, args ...any) {
		queries = append(queries, r.documentProjectionQuery(columns, from))
		bindings = append(bindings, args...)
	}
	selection, args := taskMemberSelection(r.Data.Workspace.ID, actorIDs)
	add(memberColumns, `FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id WHERE m.workspace_id=?`+selection, args...)
	add(
		[]string{"team_id", "user_id", "role", "joined_at", "origin"},
		`FROM team_memberships m WHERE workspace_id=?`+selection, args...)
	add(
		[]string{"d.id", "d.team_id", "d.resource_type", "d.resource_id", "d.position", "d.created_at", "d.updated_at"},
		`FROM team_default_favorites d JOIN team_memberships tm ON tm.team_id=d.team_id AND tm.workspace_id=? AND tm.user_id=? JOIN workspace_memberships m ON m.workspace_id=tm.workspace_id AND m.user_id=tm.user_id AND m.status='active' WHERE d.workspace_key=?`,
		r.Data.Workspace.ID, userID, r.Data.Workspace.URLKey)
	add([]string{"resource_type", "resource_id"},
		`FROM team_default_favorite_overrides WHERE workspace_key=? AND user_id=? AND hidden=1`,
		r.Data.Workspace.URLKey, userID)
	if isWorkspaceAdminRole(role) && selection == "" {
		// team_ids is decoded as []string, including short and empty elements.
		add([]string{"id", "workspace_id", "email", "role", "team_ids", "inviter_id", "status", "expires_at", "created_at", "accepted_at"},
			`FROM workspace_invitations WHERE workspace_id=?`, r.Data.Workspace.ID)
		add([]string{"u.id", "u.email", "u.name", "u.display_name", "u.avatar_url", "d.role", "d.joined_at", "d.left_at"},
			`FROM workspace_departures d JOIN auth_users u ON u.id=d.user_id WHERE d.workspace_id=? AND NOT EXISTS (SELECT 1 FROM workspace_memberships m WHERE m.workspace_id=d.workspace_id AND m.user_id=d.user_id)`,
			r.Data.Workspace.ID)
		add([]string{"u.id", "u.email", "u.name", "u.display_name", "u.avatar_url", "u.created_at", "u.updated_at"},
			`FROM workspace_metadata_records r JOIN auth_users u ON u.id=r.record_key WHERE r.workspace_key=? AND r.field='users' AND r.record_key LIKE 'app_%' AND u.active=0 AND NOT EXISTS (SELECT 1 FROM workspace_memberships m WHERE m.workspace_id=? AND m.user_id=u.id) AND NOT EXISTS (SELECT 1 FROM workspace_departures d WHERE d.workspace_id=? AND d.user_id=u.id)`,
			r.Data.Workspace.URLKey, r.Data.Workspace.ID, r.Data.Workspace.ID)
	}
	// Admit the same rows and bytes in one round trip before loading them.
	return r.admitDocumentProjection(ctx, "SELECT SUM(row_count),SUM(byte_count) FROM ("+strings.Join(queries, " UNION ALL ")+") projection_work", bindings...)
}

func (r *DocumentRead) documentProjectionRows(ctx context.Context, columns []string, from string, args ...any) error {
	return r.admitDocumentProjection(ctx, r.documentProjectionQuery(columns, from), args...)
}

func (r *DocumentRead) documentProjectionQuery(columns []string, from string) string {
	length := "0"
	for _, column := range columns {
		// Projection columns include numeric scalars; PostgreSQL's byte
		// length function accepts text or bytea, without implicit casts.
		if r.owner.store.dialect == "postgres" {
			column = "CAST(" + column + " AS TEXT)"
		}
		length += "+COALESCE(" + r.owner.byteLength(column) + ",0)"
	}
	return "SELECT COUNT(*) AS row_count,COALESCE(SUM(" + length + "),0) AS byte_count " + from
}

func (r *DocumentRead) admitDocumentProjection(ctx context.Context, query string, args ...any) error {
	var count, size int64
	if err := r.owner.store.db.QueryRowContext(ctx, query, args...).Scan(&count, &size); err != nil {
		return err
	}
	return r.reserveDocumentProjection(ctx, count, size)
}

func (r *DocumentRead) reserveDocumentProjection(ctx context.Context, count, size int64) error {
	if count < 0 || size < 0 || uint64(count) > uint64(metadataWorkBytes())/4096 || uint64(size) > uint64(metadataWorkBytes())/32 {
		return ErrMetadataWorkBudget
	}
	if count == 0 && size == 0 {
		return nil
	}
	// Fixed records, slice growth, maps, repeated principal checks, parsed
	// timestamps and JSON escaping remain charged through response encoding.
	return r.owner.reserve(ctx, uint64(size)*32+uint64(count)*4096)
}

func (r *DocumentRead) documentCallerSource(ctx context.Context, data domain.Bootstrap, stamp copyStamp, request DocumentReadRequest) (*metadataLogicalSource, error) {
	candidate := domain.Bootstrap{Workspace: data.Workspace, Viewer: data.Viewer, Teams: data.Teams, TeamSettings: data.TeamSettings, TeamParents: data.TeamParents, WorkspaceSettings: data.WorkspaceSettings}
	projectIDs, documentIDs := slices.Clone(request.ProjectIDs), []string{}
	for _, item := range data.Documents {
		if request.TrashOnly || documentReadRank(item, request) == 0 {
			continue
		}
		if err := r.owner.reserve(ctx, uint64(reflect.TypeFor[domain.Document]().Size())*2+2048); err != nil {
			return nil, err
		}
		candidate.Documents = append(candidate.Documents, item)
		projectIDs = append(projectIDs, item.ProjectIDs...)
		documentIDs = append(documentIDs, item.ID)
	}
	for _, item := range data.Projects {
		if !slices.Contains(projectIDs, item.ID) && !slices.ContainsFunc(item.Resources, func(resource domain.ProjectResource) bool { return slices.Contains(documentIDs, resource.ID) }) {
			continue
		}
		if err := r.owner.reserve(ctx, uint64(reflect.TypeFor[domain.Project]().Size())*2+2048); err != nil {
			return nil, err
		}
		candidate.Projects = append(candidate.Projects, item)
	}
	for _, item := range data.Favorites {
		if item.ResourceType == "document" && slices.Contains(documentIDs, item.ResourceID) {
			if err := r.owner.reserve(ctx, uint64(reflect.TypeFor[domain.Favorite]().Size())*2+2048); err != nil {
				return nil, err
			}
			candidate.Favorites = append(candidate.Favorites, item)
		}
	}
	exactTrash := request.Suffix && slices.ContainsFunc(data.Trash, func(item domain.TrashEntry) bool {
		return item.ResourceType == "document" && (item.ID == request.Ref || item.ResourceID == request.Ref)
	})
	if request.Trash {
		for _, item := range data.Trash {
			if item.ResourceType != "document" {
				continue
			}
			match := exactTrash && (item.ID == request.Ref || item.ResourceID == request.Ref)
			if !exactTrash {
				if err := r.documentJSONHeader(ctx, bytes.NewReader(item.Payload), 0, int64(len(item.Payload)), func(header domain.Document) error {
					match = documentReadRank(header, request) != 0
					return nil
				}); err != nil {
					return nil, err
				}
			}
			if match {
				if err := r.owner.reserve(ctx, uint64(reflect.TypeFor[domain.TrashEntry]().Size())*2+2048); err != nil {
					return nil, err
				}
				item.Links = nil
				candidate.Trash = append(candidate.Trash, item)
			}
		}
	}
	return captureMetadataLogicalSource(ctx, candidate, stamp)
}

func (r *DocumentRead) documentMarkerWork(ctx context.Context, workspace string, scope MetadataRecordScope) error {
	s := r.owner.store
	for _, key := range append(slices.Clone(scope.Read), scope.Write...) {
		if key.Kind != "documents" && key.Kind != "trash" {
			continue
		}
		var size int
		var raw []byte
		if err := s.db.QueryRowContext(ctx, `SELECT LENGTH(data),CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND `+s.metadataRecordKeyEquals("record_key", "?"), MetadataRecordPageMaxBytes, workspace, key.Kind, key.ID).Scan(&size, &raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		if raw == nil {
			continue
		}
		if err := r.owner.reserve(ctx, uint64(size)*32+4096); err != nil {
			return err
		}
		document := raw
		if key.Kind == "trash" {
			var entry struct{ Payload json.RawMessage }
			if err := json.Unmarshal(raw, &entry); err != nil {
				return err
			}
			document = entry.Payload
		}
		var header struct {
			Revisions []struct {
				Offloaded map[string]string `json:"_offloaded"`
			}
		}
		if json.Unmarshal(document, &header) != nil {
			continue
		}
		var count uint64
		for _, revision := range header.Revisions {
			if revision.Offloaded["body"] == "document" {
				count++
			}
		}
		if count != 0 {
			if uint64(size) > uint64(metadataWorkBytes())/16/count {
				return ErrMetadataWorkBudget
			}
			if err := r.owner.reserve(ctx, uint64(size)*16*count); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *DocumentRead) documentLegacyScope(ctx context.Context, request DocumentReadRequest, choice *documentNativeChoice) (MetadataRecordScope, bool, error) {
	scope := MetadataRecordScope{Fields: append(slices.Clone(documentReadPolicyFields), "favorites")}
	if request.Ref == "" {
		return scope, true, nil
	}
	var err error
	*choice, err = r.documentChoice(ctx, request)
	if err != nil {
		return scope, false, err
	}
	if choice.id != "" && !request.TrashOnly {
		scope.Write = append(scope.Write, RecordKey{Kind: "documents", ID: choice.id})
		err := r.owner.withHeader(ctx, choice.node, []string{"ProjectIDs"}, func(value reflect.Value) error {
			if request.SkipProjects {
				return nil
			}
			projectIDs := append(slices.Clone(value.Interface().(domain.Document).ProjectIDs), request.ProjectIDs...)
			return r.visitDocumentProjects(ctx, projectIDs, []string{choice.id}, func(_ int, _ metadataLogicalNode, projectID string) error {
				if err := r.owner.reserve(ctx, uint64(len(projectID))*16+2048); err != nil {
					return err
				}
				scope.Write = append(scope.Write, RecordKey{Kind: "projects", ID: projectID})
				return nil
			})
		})
		if err != nil || !request.Suffix {
			return scope, true, err
		}
	}
	selected := request.Suffix
	if request.Trash {
		if request.Suffix {
			_, err := r.documentNativeTrash(ctx, request, func(id string, _ metadataLogicalNode) error {
				if err := r.owner.reserve(ctx, uint64(len(id))*16+2048); err != nil {
					return err
				}
				scope.Read = append(scope.Read, RecordKey{Kind: "trash", ID: id})
				return nil
			})
			return scope, true, err
		}
		err := r.owner.visitNative(ctx, "trash", func(_ int, node metadataLogicalNode) error {
			return r.owner.withHeader(ctx, node, []string{"ID", "ResourceType", "ResourceID"}, func(value reflect.Value) error {
				item := value.Interface().(domain.TrashEntry)
				if item.ResourceType == "document" && (item.ResourceID == request.Ref || request.Suffix && item.ID == request.Ref) {
					if err := r.owner.reserve(ctx, uint64(len(item.ID))*16+2048); err != nil {
						return err
					}
					scope.Read = append(scope.Read, RecordKey{Kind: "trash", ID: item.ID})
					selected = true
				}
				return nil
			})
		})
		return scope, selected, err
	}
	return scope, selected, nil
}

// documentProjectMatch reports whether the project record node is one of
// projectIDs or lists one of documentIDs as a resource, comparing the IDs in
// place: only a matching project's ID is decoded (visit's id is empty
// otherwise). Decoding every project's ID header read each project record
// several times, most of a project-linking edit's authorization (#284).
func (r *DocumentRead) documentProjectMatch(ctx context.Context, node metadataLogicalNode, projectIDs, documentIDs []string, visit func(string, bool) error) error {
	match := false
	for _, want := range projectIDs {
		var err error
		if match, err = documentPointStringEqual(ctx, node, "ID", want); err != nil {
			return err
		}
		if match {
			break
		}
	}
	if !match {
		resources, err := legacyMetadataRecordField(ctx, node, "Resources")
		if err != nil {
			return err
		}
		if resources.typ != nil {
			err = r.owner.nativeArray(ctx, resources, func(_ int, resource metadataLogicalNode) error {
				for _, want := range documentIDs {
					found, err := documentPointStringEqual(ctx, resource, "ID", want)
					if err != nil {
						return err
					}
					if found {
						match = true
						return ErrMetadataIterationDone
					}
				}
				return nil
			})
			if err != nil && !errors.Is(err, ErrMetadataIterationDone) {
				return err
			}
		}
	}
	if !match {
		return visit("", false)
	}
	return r.owner.withHeader(ctx, node, []string{"ID"}, func(value reflect.Value) error {
		return visit(value.Interface().(domain.Project).ID, true)
	})
}

func (r *DocumentRead) documentNativeField(ctx context.Context, kind string, wire bool) error {
	field, _, _ := metadataLogicalField(kind)
	node := r.owner.source.fields[field]
	var value reflect.Value
	var err error
	if resident := r.owner.residentField(kind); resident.IsValid() {
		value, err = r.owner.ownedResidentValue(ctx, node, resident)
	} else {
		value, err = r.owner.node(ctx, node, wire)
	}
	if err == nil {
		reflect.ValueOf(&r.Data).Elem().Field(field).Set(value)
	}
	return err
}

type documentNativeChoice struct {
	node    metadataLogicalNode
	id      string
	ordinal int
}

func (r *DocumentRead) documentChoice(ctx context.Context, request DocumentReadRequest) (documentNativeChoice, error) {
	best, rank := documentNativeChoice{}, 0
	if request.Ref != "" && !request.Suffix {
		field, _, _ := metadataLogicalField("documents")
		if lookup := r.owner.source.fields[field].documentPointIndex(); lookup != nil {
			ordinal, _ := lookup.resolve(request.Ref)
			if ordinal >= 0 {
				row := lookup.rows[ordinal]
				best = documentNativeChoice{node: row.node, id: row.id, ordinal: ordinal}
			}
			return best, ctx.Err()
		}
	}
	if decoded := r.owner.residentField("documents"); decoded.IsValid() {
		documents := decoded.Interface().([]domain.Document)
		for ordinal, item := range documents {
			if next := documentReadRank(item, request); next > rank {
				best.id, best.ordinal, rank = item.ID, ordinal, next
				if rank == 3 {
					break
				}
			}
		}
		if rank == 0 {
			return best, ctx.Err()
		}
		err := r.owner.visitResidentOrdinals(ctx, "documents", len(documents), []int{best.ordinal}, func(_ int, node metadataLogicalNode) error {
			best.node = node
			return nil
		})
		return best, err
	}
	err := r.owner.visitNative(ctx, "documents", func(ordinal int, node metadataLogicalNode) error {
		return r.owner.withHeader(ctx, node, []string{"ID", "SlugID", "PreviousSlugIDs"}, func(value reflect.Value) error {
			item := value.Interface().(domain.Document)
			if next := documentReadRank(item, request); next > rank {
				best, rank = documentNativeChoice{node, item.ID, ordinal}, next
			}
			if rank == 3 {
				return ErrMetadataIterationDone
			}
			return nil
		})
	})
	return best, err
}

func (r *DocumentRead) documentProjects(ctx context.Context, proposed []string, wire bool) error {
	ids, documentIDs := slices.Clone(proposed), []string{}
	for _, item := range r.Data.Documents {
		ids = append(ids, item.ProjectIDs...)
		documentIDs = append(documentIDs, item.ID)
	}
	return r.visitDocumentProjects(ctx, ids, documentIDs, func(ordinal int, node metadataLogicalNode, _ string) error {
		value, err := r.owner.residentRecord(ctx, "projects", ordinal, node, wire)
		if err == nil {
			r.Data.Projects = append(r.Data.Projects, value.Interface().(domain.Project))
		}
		return err
	})
}

func (r *DocumentRead) visitDocumentProjects(ctx context.Context, ids, documents []string, visit func(int, metadataLogicalNode, string) error) error {
	field, _, _ := metadataLogicalField("projects")
	projects := r.owner.source.fields[field]
	if index := projects.documentProjectIndex(); index != nil {
		for _, ordinal := range index.selected(ids, documents) {
			if err := ctx.Err(); err != nil {
				return err
			}
			row := index.rows[ordinal]
			if err := visit(ordinal, row.node, row.id); err != nil {
				if errors.Is(err, ErrMetadataIterationDone) {
					return nil
				}
				return err
			}
		}
		return nil
	}
	if decoded := r.owner.residentField("projects"); decoded.IsValid() {
		projects := decoded.Interface().([]domain.Project)
		var ordinals []int
		for i, project := range projects {
			if slices.Contains(ids, project.ID) || slices.ContainsFunc(project.Resources, func(resource domain.ProjectResource) bool {
				return slices.Contains(documents, resource.ID)
			}) {
				ordinals = append(ordinals, i)
			}
		}
		return r.owner.visitResidentOrdinals(ctx, "projects", len(projects), ordinals, func(ordinal int, node metadataLogicalNode) error {
			return visit(ordinal, node, projects[ordinal].ID)
		})
	}
	// The collection's child index, not a sequential read of every project
	// record's bytes (visitNative): a project's progress history makes its
	// record large, and reading past it was most of this walk.
	if projects.blocked || projects.typ.Kind() != reflect.Slice {
		return ErrBoundedMetadataCoverage
	}
	err := projects.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		ordinal := int(key.Int())
		return r.documentProjectMatch(ctx, node, ids, documents, func(id string, match bool) error {
			if match {
				return visit(ordinal, node, id)
			}
			return nil
		})
	})
	if errors.Is(err, ErrMetadataIterationDone) {
		return nil
	}
	return err
}

func (r *DocumentRead) documentFavorites(ctx context.Context) error {
	ids := []string{}
	for _, item := range r.Data.Documents {
		ids = append(ids, item.ID)
	}
	names := []string{"ID", "UserID", "ResourceType", "ResourceID"}
	return r.owner.visitNative(ctx, "favorites", func(_ int, node metadataLogicalNode) error {
		return r.owner.withHeader(ctx, node, names, func(value reflect.Value) error {
			item := value.Interface().(domain.Favorite)
			if item.ResourceType != "document" || !slices.Contains(ids, item.ResourceID) {
				return nil
			}
			owned, err := r.owner.projectNode(ctx, node, names...)
			if err == nil {
				r.Data.Favorites = append(r.Data.Favorites, owned.Interface().(domain.Favorite))
			}
			return err
		})
	})
}

func (r *DocumentRead) documentTrash(ctx context.Context, request DocumentReadRequest) error {
	if p := r.windowPolicy; p != nil {
		window := ResourceWindowRead{owner: r.owner}
		hidden := p.teams.trashHidden(r.Data, true, nil)
		fields := directoryOutputFields(reflect.TypeFor[domain.TrashEntry](), "Links")
		_, err := r.documentNativeTrash(ctx, request, func(_ string, node metadataLogicalNode) error {
			header, err := window.windowHeader(ctx, node, []string{"ResourceType", "TeamIDs", "DeletedBy"})
			if err != nil || hidden(header.Interface().(domain.TrashEntry)) {
				return err
			}
			value, err := window.windowHeader(ctx, node, fields)
			if err != nil {
				return err
			}
			entry := value.Interface().(domain.TrashEntry)
			if err := window.admitJSON(ctx, entry.Payload, reflect.TypeFor[domain.Document]()); err != nil && !documentAuxiliaryInvalidJSON(err) {
				return err
			}
			r.Data.Trash = append(r.Data.Trash, entry)
			return nil
		})
		return err
	}
	_, err := r.documentNativeTrash(ctx, request, func(id string, node metadataLogicalNode) error {
		value, err := r.owner.node(ctx, node, request.ReadOnly)
		if err == nil {
			r.Data.Trash = append(r.Data.Trash, value.Interface().(domain.TrashEntry))
		}
		return err
	})
	return err
}

func (r *DocumentRead) documentPayloadHeader(ctx context.Context, node metadataLogicalNode, visit func(domain.Document) error) error {
	var payload metadataLogicalNode
	if err := node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		if key.String() == "Payload" {
			payload = child
		}
		return nil
	}); err != nil {
		return err
	}
	cursor := metadataLogicalCursor{payload, payload.offset + 16, ctx}
	var prefix [9]byte
	if err := cursor.read(prefix[:1]); err != nil || prefix[0] == 0 {
		return err
	}
	length, err := r.owner.nativeUint(&cursor)
	if err != nil {
		return err
	}
	if length > uint64(payload.size) || cursor.offset+int64(length) > payload.offset+payload.size {
		return ErrMetadataRecordQuery
	}
	return r.documentJSONHeader(ctx, payload.source, cursor.offset, int64(length), visit)
}

func (r *DocumentRead) documentJSONHeader(ctx context.Context, source io.ReaderAt, offset, length int64, visit func(domain.Document) error) error {
	scratch := &ResourceRead{store: r.owner.store}
	defer scratch.Close()
	if err := scratch.reserve(ctx, metadataRecordChunkBytes+4096); err != nil {
		return err
	}
	reader := io.NewSectionReader(source, offset, length)
	scanner := metadataCollectionScanner{ctx: ctx, input: bufio.NewReaderSize(reader, metadataRecordChunkBytes)}
	if err := scanner.spaces(); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	var header domain.Document
	selectField := func(key, value metadataCollectionRange) error {
		if key.size > 256 {
			return nil
		}
		if err := scratch.reserve(ctx, uint64(key.size)*4+4096); err != nil {
			return err
		}
		raw := make([]byte, int(key.size))
		if _, err := source.ReadAt(raw, offset+key.offset); err != nil {
			return err
		}
		var name string
		if err := json.Unmarshal(raw, &name); err != nil {
			return err
		}
		field, found := resourceWindowJSONField(reflect.TypeFor[domain.Document](), name)
		if !found || !slices.Contains([]string{"ID", "SlugID", "PreviousSlugIDs"}, field.Name) {
			return nil
		}
		if value.size < 0 || uint64(value.size) > resourceWindowMaxWork {
			return ErrMetadataWorkBudget
		}
		if err := scratch.reserve(ctx, uint64(value.size)+4096); err != nil {
			return err
		}
		raw = make([]byte, int(value.size))
		if _, err := source.ReadAt(raw, offset+value.offset); err != nil {
			return err
		}
		cost, err := resourceWindowTypedJSONWork(ctx, raw, field.Type)
		if err != nil {
			return err
		}
		if cost > resourceWindowMaxWork/3 {
			return ErrMetadataWorkBudget
		}
		if err := scratch.reserve(ctx, cost*3+4096); err != nil {
			return err
		}
		return json.Unmarshal(raw, reflect.ValueOf(&header).Elem().Field(field.Index[0]).Addr().Interface())
	}
	var err error
	if next, peekErr := scanner.peek(); peekErr != nil {
		err = peekErr
	} else if next == 'n' {
		err = scanner.literal("null")
	} else {
		err = scanner.object(selectField, 0)
	}
	if err == nil {
		err = scanner.end()
	}
	if errors.Is(err, errMetadataCollectionJSON) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return nil
	}
	var syntax *json.SyntaxError
	var valueType *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &valueType) {
		return nil
	}
	if err != nil {
		return err
	}
	return visit(header)
}

func (r *DocumentRead) documentNativeTrash(ctx context.Context, request DocumentReadRequest, visit func(string, metadataLogicalNode) error) (bool, error) {
	exact, selected := false, false
	if request.Suffix {
		err := r.owner.visitNative(ctx, "trash", func(_ int, node metadataLogicalNode) error {
			return r.owner.withHeader(ctx, node, []string{"ID", "ResourceID", "ResourceType"}, func(value reflect.Value) error {
				entry := value.Interface().(domain.TrashEntry)
				exact = exact || entry.ResourceType == "document" && (entry.ID == request.Ref || entry.ResourceID == request.Ref)
				return nil
			})
		})
		if err != nil {
			return false, err
		}
	}
	err := r.owner.visitNative(ctx, "trash", func(_ int, node metadataLogicalNode) error {
		return r.owner.withHeader(ctx, node, []string{"ID", "ResourceID", "ResourceType"}, func(value reflect.Value) error {
			entry := value.Interface().(domain.TrashEntry)
			if entry.ResourceType != "document" {
				return nil
			}
			match := func() error {
				selected = true
				return visit(entry.ID, node)
			}
			if exact {
				if entry.ID == request.Ref || entry.ResourceID == request.Ref {
					return match()
				}
				return nil
			}
			return r.documentPayloadHeader(ctx, node, func(header domain.Document) error {
				if documentReadRank(header, request) != 0 {
					return match()
				}
				return nil
			})
		})
	})
	return selected, err
}
