package store

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

type IssueDeleteSelection struct {
	ID           string
	KeepChildren bool
	Principal    string
	Key          *domain.APIKey
}

func (s *SQLiteStore) DeleteIssueScoped(ctx context.Context, workspace string, selection IssueDeleteSelection, payload any, authorize func(domain.Bootstrap, domain.Issue) bool, mutate func(*domain.Bootstrap, []string) error) error {
	recordIDs, _ := ctx.Value(issueRecordMutationContext{}).([]string)
	profile := &issueDeleteImage{
		selection: selection, authorize: authorize, recordIDs: recordIDs,
	}
	if binding, ok := ctx.Value(issueDeleteSessionKey{}).(issueDeleteSession); ok {
		if !binding.matches(ctx, s, workspace, profile) {
			return ErrAuthForbidden
		}
		if len(recordIDs) == 1 && recordIDs[0] == selection.ID {
			profile.session = &binding
		}
	}
	ctx = WithoutIssueRecordMutations(ctx)
	if len(recordIDs) > 1 {
		// An empty Trash has no existing order to prepend to. Write the
		// new array in chunks instead of splitting a second complete image.
		ctx = withLegacyMetadataStreamedOrder(ctx, "trash")
	}
	ctx = withMutationAggregateID(ctx, selection.ID)
	ctx, _, callback := collectMutationAudit(ctx, workspace, func(data *domain.Bootstrap) (string, error) {
		return selection.ID, mutate(data, profile.family)
	})
	return s.mutateBoundedScopedImage(ctx, workspace, "issue.deleted", payload, profile, callback)
}

// IssueDeleteAncestorLimit reports an incomplete chain after the authorization read reached its bound.
func IssueDeleteAncestorLimit(issues []domain.Issue, issue domain.Issue) bool {
	if len(issues) < 64 {
		return false
	}
	for steps := 0; issue.ParentID != nil && *issue.ParentID != "" && steps < len(issues); steps++ {
		index := slices.IndexFunc(issues, func(parent domain.Issue) bool { return parent.ID == *issue.ParentID })
		if index < 0 {
			return true
		}
		issue = issues[index]
	}
	return false
}

var ErrIssueDeleteAncestors = errors.New("Try a smaller selection to check inherited issue permissions")

var (
	errIssueDeleteScope   = errors.New("issue mutation scope exceeds 1000 records")
	errIssueDeleteFamily  = errors.New("issue deletion requires a batch job")
	errIssueDeleteInvalid = errors.New("invalid issue mutation scope")
)

// Both routes report the linked-record limit. A single deletion keeps its
// existing batch-job response for a family that is too large on its own.
func IssueDeleteLimit(err error, selection bool) bool {
	return errors.Is(err, errIssueDeleteScope) || selection && errors.Is(err, errIssueDeleteFamily)
}

type issueDeleteImage struct {
	session    *issueDeleteSession
	selection  IssueDeleteSelection
	authorize  func(domain.Bootstrap, domain.Issue) bool
	recordIDs  []string
	deleting   map[string]bool
	ordinals   map[string][]int
	removals   coldPublishKeyRead
	policy     domain.Bootstrap
	family     []string
	lockKeys   []RecordKey
	inlineRoot bool
	inline     string
}

func (*issueDeleteImage) kind() scopedImageWriteKind { return scopedImageIssueDelete }

func (*issueDeleteImage) pointFields() []string {
	fields := make([]string, 0, len(issueDeleteRows)+1)
	for _, link := range issueDeleteRows {
		fields = append(fields, link.field)
	}
	return fields
}

func (p *issueDeleteImage) extraFields() []string {
	return append(p.pointFields(), "trash")
}

func (p *issueDeleteImage) resolve(_ context.Context, _ *ResourceRead, _ *metadataLogicalSource) (MutationScope, error) {
	if len(p.recordIDs) == 0 || len(p.recordIDs) > 1000 {
		return MutationScope{}, errIssueDeleteInvalid
	}
	return MutationScope{IssueIDs: p.recordIDs}, nil
}

func (*issueDeleteImage) actorRole(ctx context.Context, tx *sqlTx, workspaceID, actorID string) (string, error) {
	var role, status string
	err := tx.QueryRowContext(ctx, `SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, actorID).Scan(&role, &status)
	return activeMutationRole(role, status, err)
}

// The mutation never relies on a request-owned issue header for write access.
// Reapply the issue visibility and role checks to the current transaction.
func (p *issueDeleteImage) checkAccess(ctx context.Context, s *SQLiteStore, tx *sqlTx, workspace string, owner *ResourceRead, source *metadataLogicalSource) error {
	if p.selection.Principal == "" {
		return nil
	}
	caller, err := owner.installedResourcePolicy(ctx)
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{
		database: s.db, workspace: workspace, reader: tx, metadata: caller,
	})
	policy := &IssueWriteAuthorizationRead{owner: &ResourceRead{store: s, source: source}, query: IssueRecordQuery{
		Workspace: workspace, Archived: "all", Filter: IssueFilter{Field: "id", Values: p.recordIDs},
	}}
	// This owner borrows the attempt's source.
	if err := source.Retain(); err != nil {
		return err
	}
	defer policy.owner.Close()
	if err := policy.loadPolicy(ctx, p.selection.Principal, p.selection.Key); err != nil {
		return err
	}
	user, role, members, err := s.resourceAccessPrincipal(ctx, caller.Workspace.ID, p.selection.Principal)
	if err != nil {
		return err
	}
	caller.Viewer, caller.ViewerRole, caller.TeamMembers = user, role, members
	visible := visibleIssueTeams(caller, user.ID, role)
	active := len(caller.Teams) - len(ArchivedTeamIDs(caller))
	policy.query.Access = &IssueRecordAccess{UserID: user.ID, WorkspaceID: caller.Workspace.ID,
		Admin: isWorkspaceAdminRole(role) && len(visible) == active, WorkspaceAdmin: isWorkspaceAdminRole(role),
		VisibleTeamIDs: visible, ArchivedTeamIDs: ArchivedTeamIDs(caller)}
	if (&resourceAccessPolicy{key: p.selection.Key}).selected() {
		policy.query.AllowedTeamIDs = append([]string{}, p.selection.Key.TeamIDs...)
	}
	if err := policy.loadIssueHeaders(ctx); err != nil {
		return err
	}
	for _, issue := range policy.Data.Issues {
		if slices.Contains(p.recordIDs, issue.ID) && p.authorize != nil {
			if p.authorize(policy.Data, issue) {
				p.deleting[issue.ID] = true
			} else if len(p.recordIDs) > 1 && IssueDeleteAncestorLimit(policy.Data.Issues, issue) {
				return ErrIssueDeleteAncestors
			}
		}
		if len(p.deleting) == len(p.recordIDs) {
			p.policy = policy.Data
			return nil
		}
	}
	return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
}

func (p *issueDeleteImage) loadRecords(ctx context.Context, attempt *scopedImageAttempt, tx *sqlTx, workspace string, scope MutationScope, source *metadataLogicalSource, simple bool) (map[string]storedIssueRecord, error) {
	s := attempt.owner.store
	p.deleting = map[string]bool{}
	p.family, p.policy = nil, domain.Bootstrap{}
	records, err := attempt.issueRecords(ctx, scope.IssueIDs, simple)
	if err != nil {
		return nil, err
	}
	if len(records) != len(p.recordIDs) {
		return records, nil
	}
	if err := p.checkAccess(ctx, s, tx, workspace, attempt.owner, source); err != nil {
		return nil, err
	}
	add := func(ids []string, raw bool) error {
		missing := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { _, ok := records[id]; return ok })
		if len(missing) != 0 {
			found, err := attempt.issueRecords(ctx, missing, false)
			if err != nil {
				return err
			}
			maps.Copy(records, found)
		}
		if !raw {
			if len(records) > 1000 {
				return errIssueDeleteScope
			}
			return nil
		}
		// Use the stored child representation even for explicit targets.
		// The sorted locking pass checks these same bytes before mutation.
		for _, id := range ids {
			record, ok := records[id]
			if !ok {
				continue
			}
			record.issue = domain.Issue{}
			if err := json.Unmarshal(record.raw, &record.issue); err != nil {
				return err
			}
			records[id] = record
		}
		return nil
	}
	// Discover the explicit targets and their links before walking the family.
	var linked, ancestors []string
	for _, id := range scope.IssueIDs {
		p.deleting[id] = true
		if record, ok := records[id]; ok {
			if record.issue.ParentID != nil {
				linked = append(linked, *record.issue.ParentID)
				ancestors = append(ancestors, *record.issue.ParentID)
			}
			for _, relation := range record.issue.Relations {
				linked = append(linked, relation.IssueID, relation.RelatedIssueID)
			}
		}
	}
	if simple && len(linked) > 0 {
		return nil, errIssueDeleteComplex
	}
	if err := add(linked, false); err != nil {
		return nil, err
	}
	// Include inherited grants in the preimage and the same sorted lock pass.
	walked := map[string]bool{}
	for depth := 1; len(ancestors) > 0; depth++ {
		var next []string
		for _, id := range ancestors {
			if parent := records[id].issue.ParentID; !walked[id] && parent != nil && *parent != "" {
				walked[id] = true
				next = append(next, *parent)
			}
		}
		if depth >= 63 && len(next) > 0 {
			return nil, ErrIssueDeleteAncestors
		}
		if err := add(next, false); err != nil {
			return nil, err
		}
		ancestors = next
	}
	children, err := issueDeleteChildren(ctx, tx, workspace, scope.IssueIDs, 1001, simple)
	if err != nil {
		return nil, err
	}
	if len(children) > 1000 {
		return nil, errIssueDeleteFamily
	}
	if simple && len(children) > 0 {
		return nil, errIssueDeleteComplex
	}
	parents := slices.Clone(scope.IssueIDs)
	if err := add(children, true); err != nil {
		return nil, err
	}
	if len(records) > 1000 {
		return nil, errIssueDeleteFamily
	}
	// A relation endpoint does not count as a discovered child on recheck.
	seen := map[string]bool{}
	for _, id := range append(slices.Clone(scope.IssueIDs), children...) {
		seen[id] = true
	}
	if !p.selection.KeepChildren {
		for level := children; len(level) > 0; {
			parents = append(parents, level...)
			found, err := issueDeleteChildren(ctx, tx, workspace, level, 1001, false)
			if err != nil {
				return nil, err
			}
			level = slices.DeleteFunc(found, func(id string) bool { return seen[id] })
			for _, id := range level {
				seen[id] = true
			}
			if err := add(level, true); err != nil {
				return nil, err
			}
			if len(records) > 1000 {
				return nil, errIssueDeleteFamily
			}
		}
	}
	if !p.selection.KeepChildren {
		childrenByParent := map[string][]string{}
		for id, record := range records {
			if parent := record.issue.ParentID; parent != nil {
				childrenByParent[*parent] = append(childrenByParent[*parent], id)
			}
		}
		queue := slices.Clone(p.recordIDs)
		for i := 0; i < len(queue); i++ {
			slices.Sort(childrenByParent[queue[i]])
			for _, child := range childrenByParent[queue[i]] {
				if !p.deleting[child] && (p.selection.Principal == "" || p.authorize(p.policy, records[child].issue)) {
					p.deleting[child] = true
					p.policy.Issues = append(p.policy.Issues, records[child].issue)
					queue = append(queue, child)
				}
			}
		}
		p.family = queue[len(p.recordIDs):]
		// The family limit has already been checked. Read descendant links
		// in batches and lock their endpoints with the family in one sorted pass.
		endpoints := map[string]bool{}
		for _, id := range p.family {
			for _, relation := range records[id].issue.Relations {
				for _, target := range []string{relation.IssueID, relation.RelatedIssueID} {
					if _, loaded := records[target]; target != "" && !loaded {
						endpoints[target] = true
						if len(endpoints) == issueMutationRowsBatchSize {
							if err := add(sortedKeys(endpoints), false); err != nil {
								return nil, err
							}
							clear(endpoints)
						}
					}
				}
			}
		}
		if err := add(sortedKeys(endpoints), false); err != nil {
			return nil, err
		}
	}
	if !simple && tx.dialect != "sqlite" {
		maps.DeleteFunc(seen, func(id string, _ bool) bool { _, loaded := records[id]; return !loaded })
		probe := issueDeleteImage{selection: p.selection, deleting: p.deleting, lockKeys: []RecordKey{}, inline: "COALESCE(" + s.jsonText("data", metadataCollectionsKey+".trash") + ",'')<>'array' OR NOT (" + journalNoInlineArraySQL(tx.dialect, "data", "trash") + ")"}
		if slices.ContainsFunc(sortedKeys(p.deleting), func(id string) bool { return records[id].issue.Project != nil }) {
			probe.inline += " OR NOT (" + journalNoInlineArraySQL(tx.dialect, "data", "projects") + ")"
		}
		if _, err := probe.inputs(ctx, attempt.rows.owner, source); err != nil {
			return nil, err
		}
		roots, err := issueDeleteIDs(ctx, tx, "SELECT workspace_key FROM workspace_states WHERE workspace_key=(SELECT workspace_key FROM workspace_states WHERE workspace_key=? AND ("+probe.inline+") LIMIT 1) FOR UPDATE", workspace)
		if err != nil {
			return nil, err
		}
		p.inlineRoot = len(roots) > 0
		// Yield linked rows to an in-flight issue edit before retrying.
		if _, err := lockRecordRows(ctx, tx, workspace, probe.lockKeys, true); err != nil {
			return nil, err
		} else if err := lockDiscoveredIssues(ctx, attempt.rows, records, len(probe.lockKeys) != 0); err != nil {
			return nil, err
		} else if err := checkDeleteChildren(ctx, tx, workspace, parents, seen); err != nil {
			return nil, err
		}
	}
	if !simple {
		if err := lockIssuePermissions(ctx, tx, workspace, sortedKeys(p.deleting)); err != nil {
			return nil, err
		}
	}
	return records, nil
}

// The issue and permission rows are already held. Take existing child
// rows by primary key before a deletion can move the workspace epoch.
func lockIssueDeleteContent(ctx context.Context, tx *sqlTx, workspace string, resources []string, deliveries map[string]bool) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	table := "workspace_content_records"
	if tx.dialect == "mysql" {
		table += " FORCE INDEX (PRIMARY)"
	}
	resources = slices.Sorted(slices.Values(resources))
	for _, kind := range []string{"activity", "comment", "delivery", "notification"} {
		keys, column, prefix := resources, "resource_id", ""
		if kind == "delivery" {
			keys, column, prefix = sortedKeys(deliveries), "id", "resource_id='' AND "
		}
		for batch := range slices.Chunk(keys, recordFenceBatch) {
			where, args := bindList(column, batch)
			query := "SELECT id FROM " + table + " WHERE workspace_key=? AND kind=? AND " + prefix + where + " ORDER BY " + rowLockOrder(tx.dialect, "resource_id,id") + " FOR UPDATE"
			if err := lockRows(ctx, tx, query, append([]any{workspace, kind}, args...)...); err != nil {
				return err
			}
		}
	}
	return nil
}

// lockIssuePermissions takes the grants of already locked issues in primary
// key order, before a family deletion can move the authorization epoch.
func lockIssuePermissions(ctx context.Context, tx *sqlTx, workspace string, ids []string) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	index := ""
	if tx.dialect == "mysql" {
		index = " FORCE INDEX (PRIMARY)"
	}
	for batch := range slices.Chunk(ids, issueRecordBatchSize) {
		clause, args := bindList("issue_id", batch)
		if err := lockRows(ctx, tx, "SELECT issue_id FROM issue_permission_records"+index+" WHERE workspace_key=? AND "+clause+" ORDER BY "+rowLockOrder(tx.dialect, "issue_id,subject_type,subject_id")+" FOR UPDATE", append([]any{workspace}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

// After locking every discovered issue, repeat the indexed child lookup.
// A child that arrived during discovery belongs to a fresh attempt.
func checkDeleteChildren[T any](ctx context.Context, tx *sqlTx, workspace string, parents []string, records map[string]T) error {
	children, err := issueDeleteChildren(ctx, tx, workspace, parents, 1001, false)
	if err != nil {
		return err
	}
	for _, id := range children {
		if _, ok := records[id]; !ok {
			return ErrConcurrentWrite
		}
	}
	return nil
}

func issueDeleteChildren(ctx context.Context, tx *sqlTx, workspace string, parents []string, limit int, locking bool) ([]string, error) {
	parents = slices.Clone(parents)
	slices.Sort(parents)
	parents = slices.Compact(parents)
	ids := []string{}
	lock := ""
	if locking && tx.dialect != "sqlite" {
		lock = " FOR UPDATE NOWAIT"
	}
	for start := 0; start < len(parents) && len(ids) < limit; start += 500 {
		where, args := bindList("parent_id", parents[start:min(start+500, len(parents))])
		args = append(append([]any{workspace}, args...), limit-len(ids))
		found, err := issueDeleteIDs(ctx, tx, `SELECT id FROM issue_records WHERE workspace_key=? AND `+where+` ORDER BY parent_id,id LIMIT ?`+lock, args...)
		if err != nil {
			return nil, deleteLockError(err)
		}
		ids = append(ids, found...)
	}
	return ids, nil
}

func issueDeleteIDs(ctx context.Context, tx *sqlTx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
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

// Link-only rows keep their native bodies in the source. The callback needs
// only their ID and the field it clears, or the full removed preference row.
var issueDeleteRows = []struct {
	field, key string
	link       bool
}{
	{"asks", "IssueID", false}, {"customerRequests", "IssueID", true}, {"documents", "IssueID", true},
	{"drafts", "ResourceID", false}, {"favorites", "ResourceID", false}, {"issueSlas", "IssueID", false},
	{"issueSuggestions", "IssueID", false}, {"projectTemplates", "IssueIDs", true}, {"releases", "IssueIDs", true},
	{"slaEvents", "IssueID", false}, {"subscriptions", "ResourceID", false},
}

func (p *issueDeleteImage) inputs(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource) (domain.Bootstrap, error) {
	data := domain.Bootstrap{}
	p.ordinals = map[string][]int{}
	out := reflect.ValueOf(&data).Elem()
	for _, name := range []string{"workspace", "viewer", "viewerRole"} {
		index, _, _ := metadataLogicalField(name)
		value, err := cycleScheduleNativeValue(ctx, owner, source.fields[index])
		if err != nil {
			return data, err
		}
		out.Field(index).Set(value)
	}
	if len(p.deleting) == 0 {
		return data, nil
	}
	for _, selected := range issueDeleteRows {
		index, _, _ := metadataLogicalField(selected.field)
		outField := out.Field(index)
		err := scopedImageVisit(ctx, source, selected.field, func(ordinal int, node metadataLogicalNode) error {
			// Most records are unrelated. Read the link once, without a
			// projection of every other field or the record ID.
			key, err := legacyMetadataRecordField(ctx, node, selected.key)
			if err != nil || key.typ == nil {
				return err
			}
			if key.typ.Kind() == reflect.String && len(p.deleting) == 1 {
				matched, err := key.StringEqual(ctx, p.selection.ID)
				if err != nil || !matched {
					return err
				}
			} else {
				// Decode a family link once for the set lookup, even when many
				// descendants are being removed.
				scratch := &ResourceRead{store: owner.store, allowance: owner.allowance}
				defer scratch.Close()
				value, err := scratch.node(ctx, key, false)
				if err != nil {
					return err
				}
				if value.Kind() == reflect.String {
					if !p.deleting[value.String()] {
						return nil
					}
				} else if !slices.ContainsFunc(value.Interface().([]string), func(id string) bool { return p.deleting[id] }) {
					return nil
				}
			}
			if p.lockKeys != nil {
				if len(p.lockKeys) == 0 || p.lockKeys[len(p.lockKeys)-1].Kind != selected.field {
					p.inline += " OR COALESCE(" + owner.store.jsonText("data", metadataCollectionsKey+"."+selected.field) + ",'')<>'array' OR NOT (" + journalNoInlineArraySQL(owner.store.dialect, "data", selected.field) + ")"
				}
				id, err := legacyScheduleParentID(ctx, owner, node)
				p.lockKeys = append(p.lockKeys, RecordKey{selected.field, id})
				return err
			}
			if selected.link {
				header, err := cycleScheduleProjectNode(ctx, owner, node, selected.key, "ID")
				if err != nil {
					return err
				}
				outField.Set(reflect.Append(outField, header))
			}
			if err := owner.reserve(ctx, uint64(node.typ.Size())*2+128); err != nil {
				return err
			}
			if !selected.link {
				value, err := cycleScheduleNativeValue(ctx, owner, node)
				if err != nil {
					return err
				}
				outField.Set(reflect.Append(outField, value))
			}
			p.ordinals[selected.field] = append(p.ordinals[selected.field], ordinal)
			return nil
		})
		if err != nil {
			return data, err
		}
	}
	return data, nil
}

type issueDeleteEvent struct {
	domain.DomainEvent
	realtime json.RawMessage
}

func (p *PostCommitPlan) AddIssueDelete(id string, payload any) error {
	event := &issueDeleteEvent{DomainEvent: domain.DomainEvent{Type: "issue.deleted", AggregateID: id}}
	var err error
	if p.encodeDelete != nil {
		err = p.encodeDelete(event, payload)
	} else {
		event.Payload, err = json.Marshal(payload)
		event.realtime = enrichRealtimePayload(event.Payload, nil, event.Type)
	}
	if err == nil {
		p.ExtraDeletes = append(p.ExtraDeletes, event)
	}
	return err
}

func (r *ResourceRead) issueDeleteRealtime(ctx context.Context, id string, raw json.RawMessage) (json.RawMessage, error) {
	// A deleted issue has no postimage. The callback supplies its audience.
	publication, err := r.store.prepareMetadataAggregateResolvedOutputs(ctx, func(bool) (metadataAggregateNode, error) { return nil, ctx.Err() }, id, false, raw, "issue.deleted", true)
	if err != nil {
		return nil, err
	}
	r.release = append(r.release, publication.Close)
	return publication.RealtimePayload, nil
}

func (p *PostCommitPlan) CaptureIssueTrash(data *domain.Bootstrap, value any, links domain.TrashLinks, save func() error) error {
	if p.issueTrash == nil {
		return save()
	}
	return p.issueTrash(data, value, links, save)
}

func (p *issueDeleteImage) reserveCallback(ctx context.Context, owner *ResourceRead, data domain.Bootstrap, payload any) error {
	if plan, _ := ctx.Value(postCommitPlanKey{}).(*PostCommitPlan); plan != nil {
		plan.encodeDelete = func(event *issueDeleteEvent, payload any) error {
			raw, release, err := owner.store.encodeMetadataMutationPayload(ctx, payload)
			if err != nil {
				return err
			}
			owner.release = append(owner.release, release)
			event.Payload = raw
			event.realtime, err = owner.issueDeleteRealtime(ctx, event.AggregateID, raw)
			return err
		}
		// Each trash entry is encoded separately. Keep its payload and captured
		// links, releasing encoder scratch before starting the next issue.
		plan.issueTrash = func(data *domain.Bootstrap, value any, links domain.TrashLinks, save func() error) error {
			_, release, err := owner.store.reserveMetadataAggregatePayload(ctx, []any{value, links})
			if err != nil {
				return err
			}
			defer release()
			if err := save(); err != nil {
				return err
			}
			size, err := bootstrapNativeBytes(ctx, reflect.ValueOf(data.Trash[0]), 0)
			if err != nil {
				return err
			}
			return owner.reserve(ctx, size+128)
		}
		owner.release = append(owner.release, func() { plan.encodeDelete, plan.issueTrash, plan.ExtraDeletes = nil, nil, nil })
	} else if err := (&boundedDiscussionAttempt{owner: owner}).reserveContent(ctx, data, payload); err != nil {
		return err
	}
	// Prepending retains both backing arrays during growth. Content reads
	// already own the issue history and existing notifications.
	return owner.reserve(ctx, uint64(len(p.deleting))*(2*uint64(reflect.TypeFor[domain.TrashEntry]().Size())+1024)+64<<10)
}

func (p *issueDeleteImage) validate(before, after domain.Bootstrap) error {
	if len(after.Trash) != len(p.deleting) || len(before.Issues)-len(after.Issues) != len(p.deleting) {
		return ErrBoundedMetadataCoverage
	}
	seen := map[string]bool{}
	for _, entry := range after.Trash {
		if entry.ResourceType != "issue" || !p.deleting[entry.ResourceID] || seen[entry.ResourceID] {
			return ErrBoundedMetadataCoverage
		}
		seen[entry.ResourceID] = true
	}
	for _, issue := range after.Issues {
		if p.deleting[issue.ID] {
			return ErrBoundedMetadataCoverage
		}
	}
	return nil
}

func (p *issueDeleteImage) image(ctx context.Context, _ *ResourceRead, source *metadataLogicalSource, before, after domain.Bootstrap) (*metadataLogicalSource, error) {
	p.removals = coldPublishKeyRead{fields: map[string]bool{}}
	frames, err := newMetadataLogicalBuilderIn(ctx, source.spoolGroup())
	if err != nil {
		return nil, err
	}
	defer frames.Close()
	return source.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
		overlay := issueDeleteCollection{base: original}
		if name == "trash" && len(after.Trash) > 0 {
			overlay.shape, err = legacyDiscussionShape(frames, original.typ, false)
			for i := range after.Trash {
				overlay.prefix = append(overlay.prefix, legacyMetadataWriteNativeRecord{reflect.ValueOf(after.Trash[i])})
			}
			return overlay, true, err
		}
		for _, selected := range issueDeleteRows {
			if name != selected.field || len(p.ordinals[name]) == 0 {
				continue
			}
			index, _, _ := metadataLogicalField(name)
			old, next := reflect.ValueOf(before).Field(index), reflect.ValueOf(after).Field(index)
			if selected.link && old.Len() != next.Len() {
				return nil, false, ErrBoundedMetadataCoverage
			}
			overlay.remove, overlay.fields = map[int]bool{}, map[int]map[string]reflect.Value{}
			j := 0
			for i, ordinal := range p.ordinals[name] {
				switch {
				case selected.link:
					oldField, nextField := old.Index(i).FieldByName(selected.key), next.Index(i).FieldByName(selected.key)
					if !metadataValueEqual(oldField, nextField) {
						overlay.fields[ordinal] = map[string]reflect.Value{selected.key: nextField}
					}
				case j < next.Len() && metadataValueEqual(old.Index(i), next.Index(j)):
					j++
				default:
					overlay.remove[ordinal] = true
				}
			}
			if !selected.link && j != next.Len() {
				return nil, false, ErrBoundedMetadataCoverage
			}
			if drops := len(overlay.remove); drops > 0 && !original.generic && !original.blocked && !original.unavailable {
				if count, _, err := metadataLogicalCollectionSize(ctx, original); err == nil && legacyMetadataPointFits(drops, count-drops) {
					p.removals.fields[name] = true
					p.removals.rows += count
				}
			}
			return overlay, len(overlay.remove)+len(overlay.fields) != 0, nil
		}
		return metadataAggregateStoredNode{original}, false, nil
	})
}

type issueDeleteCollection struct {
	base, shape metadataLogicalNode
	prefix      []metadataAggregateNode
	remove      map[int]bool
	fields      map[int]map[string]reflect.Value
}

func (n issueDeleteCollection) logicalBase() metadataLogicalNode {
	if n.shape.typ != nil {
		return n.shape
	}
	return n.base
}
func (n issueDeleteCollection) nodeType() reflect.Type { return n.base.typ }
func (n issueDeleteCollection) nodeValue(ctx context.Context, limit int) (reflect.Value, error) {
	return metadataAggregateMaterializeChildren(ctx, n, limit)
}
func (n issueDeleteCollection) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	pos := 0
	for _, entry := range n.prefix {
		if err := visit(reflect.ValueOf(pos), entry); err != nil {
			return err
		}
		pos++
	}
	return n.base.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		i := int(key.Int())
		if n.remove[i] {
			return nil
		}
		var entry metadataAggregateNode = metadataAggregateStoredNode{node}
		if patch := n.fields[i]; len(patch) > 0 {
			entry = legacyDiscussionNativeDelta{base: node, changed: patch}
		}
		err := visit(reflect.ValueOf(pos), entry)
		pos++
		return err
	})
}

func (p *issueDeleteImage) persistDeleted(ctx context.Context, tx *sqlTx, workspace string, loaded map[string]domain.Issue) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ids := slices.Sorted(maps.Keys(p.deleting))
	deltas := map[issueStatsKey]int64{}
	for _, id := range ids {
		issue, ok := loaded[id]
		if !ok {
			return nil, ErrBoundedMetadataCoverage
		}
		addIssueStats(deltas, issueStatsOf(issue), -1)
		delete(loaded, id)
	}
	if err := writeIssueStats(ctx, tx, workspace, deltas); err != nil {
		return nil, err
	}
	for _, table := range []string{"issue_label_records", "issue_permission_records", "issue_subscriber_records", "issue_actor_records",
		"issue_attribute_records", "issue_attachment_records", "issue_search_documents", "issue_identifier_aliases"} {
		if err := deleteRowsByIDs(ctx, tx, table, "issue_id", workspace, ids); err != nil {
			return nil, err
		}
	}
	if err := deleteRowsByIDs(ctx, tx, "issue_records", "id", workspace, ids); err != nil {
		return nil, err
	}
	// Apply the total alongside issue creation totals after the policy check.
	removed := len(ids)
	counts := tx.pendingIssueCounts(ctx)
	counts.totals = append(counts.totals, func() error {
		_, err := tx.ExecContext(ctx, `UPDATE issue_collection_counts SET total=total-? WHERE workspace_key=?`, removed, workspace)
		return err
	})
	return ids, nil
}
