package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"

	"flow/api/internal/domain"
)

// The document edit's point reads (bounded metadata on; the edit itself is
// resident_document_write.go).
//
// A document edit reads, of the generation it pinned, only what its
// callback reads and what it may write: the authorization collections and the
// user directory, the edited document and its subscriptions, and the
// projects the edit may link or unlink (the request's projects, the
// document's, and those that list it as a resource). Each is read at its
// ordinal from the logical source. The project index provides the ordinals
// of linked projects without reading unrelated project frames. Before, the
// edit took the decoded image of the whole generation, which a generation
// written by another write first had to decode: 2-5 s per edit in a workspace
// of a few thousand projects, waited for under each edit (#284).

// documentPointRecord is a stored record of the pinned generation and its
// ordinal in its collection.
type documentPointRecord[T any] struct {
	ordinal int
	value   T
}

// documentPointBase is what an edit read of the pinned generation.
type documentPointBase struct {
	// data holds the callback's authorization collections
	// (documentUpdateCallbackFields), the complete user directory and the
	// push subscriptions as the callback reads them (UserID, Enabled).
	data                              domain.Bootstrap
	documentsPresent, projectsPresent bool
	// best is the ordinal of the selected document (-1: none), selectedID
	// its ID, documents every stored record with that ID.
	best          int
	selectedID    string
	documents     []documentPointRecord[domain.Document]
	subscriptions []domain.Subscription
	projects      []documentPointRecord[domain.Project]
	projectIndex  *documentProjectIndex
	documentIndex *documentPointIndex
}

// selectedDocument is the stored record at the selected ordinal.
func (b *documentPointBase) selectedDocument() (domain.Document, bool) {
	for _, record := range b.documents {
		if record.ordinal == b.best {
			return record.value, true
		}
	}
	return domain.Document{}, false
}

// documentPointStringEqual reports whether record's string field name holds
// want without decoding it. An absent field decodes as "".
func documentPointStringEqual(ctx context.Context, record metadataLogicalNode, name, want string) (bool, error) {
	node, err := legacyMetadataRecordField(ctx, record, name)
	if err != nil {
		return false, err
	}
	if node.typ == nil {
		return want == "", nil
	}
	return node.StringEqual(ctx, want)
}

// readDocumentPointBase reads the edit's base from source, as
// documentUpdateAttempt.callbackInputs selects it from the scoped writer's
// source. An installed save reads the document itself from SQL after
// selecting the linked projects. A resident edit also checks project display.
func readDocumentPointBase(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource, request DocumentUpdateWriteRequest, installedSave bool) (*documentPointBase, error) {
	base := &documentPointBase{best: -1}
	target := reflect.ValueOf(&base.data).Elem()
	for _, name := range documentUpdateCallbackFields {
		if request.InstalledCopy && (name == "members" || name == "teamMembers" || name == "auditLog" || name == "favorites") {
			continue // A text save reads live memberships and appends its own audit entry.
		}
		index, _, ok := metadataLogicalField(name)
		if !ok {
			return nil, ErrMetadataRecordQuery
		}
		value, err := cycleScheduleNativeValue(ctx, owner, source.fields[index])
		if err != nil {
			return nil, err
		}
		target.Field(index).Set(value)
	}
	users, _, _ := metadataLogicalField("users")
	value, err := cycleScheduleNativeValue(ctx, owner, source.fields[users])
	if err != nil {
		return nil, err
	}
	base.data.Users = value.Interface().([]domain.User)
	push, _, _ := metadataLogicalField("pushSubscriptions")
	if err := source.fields[push].Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
		value, err := owner.projectNode(ctx, node, "UserID", "Enabled")
		if err != nil {
			return err
		}
		if err := owner.reserve(ctx, uint64(reflect.TypeFor[domain.PushSubscription]().Size())*2+128); err != nil {
			return err
		}
		base.data.PushSubscriptions = append(base.data.PushSubscriptions, value.Interface().(domain.PushSubscription))
		return nil
	}); err != nil {
		return nil, err
	}
	if err := base.readDocuments(ctx, owner, source, request.Ref, installedSave); err != nil {
		return nil, err
	}
	if err := base.readSubscriptions(ctx, owner, source); err != nil {
		return nil, err
	}
	wanted := slices.Clone(request.ProjectIDs)
	if document, ok := base.selectedDocument(); ok {
		wanted = append(wanted, document.ProjectIDs...)
	}
	for _, id := range wanted {
		if err := owner.reserve(ctx, uint64(len(id))*8+128); err != nil {
			return nil, err
		}
	}
	return base, base.readProjects(ctx, owner, source, wanted, !installedSave)
}

// readDocuments selects the document as documentUpdateImageProfile.resolve
// does (the first whose ID or slug is ref, else the first whose previous
// slugs hold it) and reads every stored record with its ID. For an installed
// save the index supplies the identity and ordinal, leaving only ProjectIDs
// to read before readSaveDocument supplies the complete record.
func (b *documentPointBase) readDocuments(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource, ref string, installedSave bool) error {
	index, _, _ := metadataLogicalField("documents")
	lookup, err := buildDocumentPointIndex(ctx, source.fields[index], nil, nil)
	if err != nil {
		return err
	}
	if lookup != nil {
		b.documentIndex, b.documentsPresent = lookup, lookup.present
		best, ordinals := lookup.resolve(ref)
		b.best = best
		if best >= 0 {
			b.selectedID = lookup.rows[best].id
		}
		for _, ordinal := range ordinals {
			if err := b.readDocument(ctx, owner, ordinal, lookup.rows[ordinal].node, installedSave); err != nil {
				return err
			}
		}
		return nil
	}
	if installedSave {
		return ErrBoundedMetadataCoverage
	}
	absent, err := source.fields[index].isNil(ctx)
	if err != nil {
		return err
	}
	b.documentsPresent = !absent
	rank := 0
	var selected metadataLogicalNode
	err = scopedImageVisit(ctx, source, "documents", func(ordinal int, node metadataLogicalNode) error {
		next := 0
		for _, name := range []string{"ID", "SlugID"} {
			match, err := documentPointStringEqual(ctx, node, name, ref)
			if err != nil {
				return err
			}
			if match {
				next = 2
				break
			}
		}
		if next == 0 && rank == 0 && ref != "" {
			previous, err := legacyMetadataRecordField(ctx, node, "PreviousSlugIDs")
			if err != nil {
				return err
			}
			if previous.typ != nil {
				if err := previous.Children(ctx, func(_ reflect.Value, slug metadataLogicalNode) error {
					match, err := slug.StringEqual(ctx, ref)
					if match {
						next = 1
						return errMetadataAggregateStop
					}
					return err
				}); err != nil && !errors.Is(err, errMetadataAggregateStop) {
					return err
				}
			}
		}
		if next > rank {
			b.best, rank, selected = ordinal, next, node
		}
		if rank == 2 {
			// Nothing ranks higher.
			return errMetadataAggregateStop
		}
		return nil
	})
	if err != nil && !errors.Is(err, errMetadataAggregateStop) {
		return err
	}
	if b.best < 0 {
		return nil
	}
	header, err := owner.projectNode(ctx, selected, "ID")
	if err != nil {
		return err
	}
	b.selectedID = header.Interface().(domain.Document).ID
	if err := owner.reserve(ctx, uint64(len(b.selectedID))*8+4096); err != nil {
		return err
	}
	return scopedImageVisit(ctx, source, "documents", func(ordinal int, node metadataLogicalNode) error {
		match, err := documentPointStringEqual(ctx, node, "ID", b.selectedID)
		if err != nil || !match {
			return err
		}
		return b.readDocument(ctx, owner, ordinal, node, false)
	})
}

func (b *documentPointBase) readDocument(ctx context.Context, owner *ResourceRead, ordinal int, node metadataLogicalNode, projectsOnly bool) error {
	var value reflect.Value
	var err error
	if projectsOnly {
		value, err = owner.projectNode(ctx, node, "ProjectIDs")
	} else {
		value, err = cycleScheduleNativeValue(ctx, owner, node)
	}
	if err != nil {
		return err
	}
	if err := owner.reserve(ctx, 128); err != nil {
		return err
	}
	b.documents = append(b.documents, documentPointRecord[domain.Document]{ordinal, value.Interface().(domain.Document)})
	return nil
}

// readSubscriptions reads the selected document's subscriptions as the
// callback reads them (ResourceType, ResourceID, UserID).
func (b *documentPointBase) readSubscriptions(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource) error {
	if b.best < 0 {
		return nil
	}
	return scopedImageVisit(ctx, source, "subscriptions", func(_ int, node metadataLogicalNode) error {
		match, err := documentPointStringEqual(ctx, node, "ResourceType", "document")
		if err != nil || !match {
			return err
		}
		if match, err = documentPointStringEqual(ctx, node, "ResourceID", b.selectedID); err != nil || !match {
			return err
		}
		value, err := owner.projectNode(ctx, node, "ResourceType", "ResourceID", "UserID")
		if err != nil {
			return err
		}
		if err := owner.reserve(ctx, uint64(reflect.TypeFor[domain.Subscription]().Size())*2+128); err != nil {
			return err
		}
		b.subscriptions = append(b.subscriptions, value.Interface().(domain.Subscription))
		return nil
	})
}

// readProjects reads the stored records of the projects the edit may change:
// those wanted (the request's and the document's) and those that list the
// document as a resource.
func (b *documentPointBase) readProjects(ctx context.Context, owner *ResourceRead, source *metadataLogicalSource, wanted []string, checkDisplay bool) error {
	read := func(ordinal int, node metadataLogicalNode) error {
		value, err := cycleScheduleNativeValue(ctx, owner, node)
		if err != nil {
			return err
		}
		if err := owner.reserve(ctx, 128); err != nil {
			return err
		}
		b.projects = append(b.projects, documentPointRecord[domain.Project]{ordinal, value.Interface().(domain.Project)})
		return nil
	}
	lookup, err := buildDocumentProjectIndex(ctx, source, nil, nil, checkDisplay)
	if err != nil {
		return err
	}
	if lookup != nil {
		b.projectIndex, b.projectsPresent = lookup, lookup.present
		var documents []string
		if b.best >= 0 {
			documents = []string{b.selectedID}
		}
		for _, ordinal := range lookup.selected(wanted, documents) {
			if err := read(ordinal, lookup.rows[ordinal].node); err != nil {
				return err
			}
		}
		return nil
	}
	index, _, _ := metadataLogicalField("projects")
	absent, err := source.fields[index].isNil(ctx)
	if err != nil {
		return err
	}
	b.projectsPresent = !absent
	return scopedImageVisit(ctx, source, "projects", func(ordinal int, node metadataLogicalNode) error {
		match := false
		for _, id := range wanted {
			var err error
			if match, err = documentPointStringEqual(ctx, node, "ID", id); err != nil {
				return err
			}
			if match {
				break
			}
		}
		if !match && b.best >= 0 {
			resources, err := legacyMetadataRecordField(ctx, node, "Resources")
			if err != nil {
				return err
			}
			if resources.typ != nil {
				if err := resources.Children(ctx, func(_ reflect.Value, resource metadataLogicalNode) error {
					found, err := documentPointStringEqual(ctx, resource, "ID", b.selectedID)
					if found {
						match = true
						return errMetadataAggregateStop
					}
					return err
				}); err != nil && !errors.Is(err, errMetadataAggregateStop) {
					return err
				}
			}
		}
		if !match {
			return nil
		}
		return read(ordinal, node)
	})
}

// documentPointDisplayFields are the collections whose embedded people the
// scoped writer's display refresh (refreshLegacyDisplayImage) rewrites from
// the user directory.
var documentPointDisplayFields = []string{"members", "projects", "initiatives", "projectUpdates", "initiativeUpdates"}

// documentDisplayMemo remembers, per workspace, the records whose embedded
// people equal the user directory of one users frame: a record whose frame
// is unchanged since is not read again. The records of the last complete
// check are kept, so the memo holds at most one generation's records.
type documentDisplayMemo struct {
	mu      sync.Mutex
	users   coldFrameKey
	current map[coldFrameKey]struct{}
}

// documentDisplayMemoMax bounds the records one workspace's memo keeps; a
// larger workspace is checked without it.
const documentDisplayMemoMax = 1 << 17

// documentPointDisplayCurrent reports whether the scoped writer's display
// refresh changes nothing in source (the check refreshLegacyDisplayImage
// makes of each collection, metadataAggregateRefreshCollection.unchanged),
// reading only the records not known current from an earlier check.
func (r *metadataResidency) documentPointDisplayCurrent(ctx context.Context, workspace string, source *metadataLogicalSource) (bool, error) {
	usersIndex, _, _ := metadataLogicalField("users")
	usersKey, keyed := coldFrameKeyOf(source.fields[usersIndex])
	r.mu.Lock()
	if r.documentDisplay == nil {
		r.documentDisplay = map[string]*documentDisplayMemo{}
	}
	memo := r.documentDisplay[workspace]
	if memo == nil {
		memo = &documentDisplayMemo{}
		r.documentDisplay[workspace] = memo
	}
	r.mu.Unlock()
	memo.mu.Lock()
	defer memo.mu.Unlock()
	known := memo.current
	if !keyed || memo.users != usersKey {
		known = nil
	}
	seen := map[coldFrameKey]struct{}{}
	var walk func(field string, node metadataLogicalNode) (bool, error)
	walk = func(field string, node metadataLogicalNode) (bool, error) {
		if node.blocked || node.unavailable || node.generic {
			return false, nil
		}
		same, nested := true, node.typ.Kind() == reflect.Map
		err := node.Children(ctx, func(_ reflect.Value, child metadataLogicalNode) error {
			var err error
			if nested {
				same, err = walk(field, child)
			} else {
				key, keyed := coldFrameKeyOf(child)
				if _, ok := known[key]; keyed && ok {
					seen[key] = struct{}{}
					return nil
				}
				_, same, err = metadataAggregateRefreshRecord{source: source, field: field, base: metadataAggregateStoredNode{value: child}}.unchanged(ctx)
				if same && keyed && len(seen) < documentDisplayMemoMax {
					seen[key] = struct{}{}
				}
			}
			if err == nil && !same {
				return errMetadataAggregateStop
			}
			return err
		})
		if errors.Is(err, errMetadataAggregateStop) {
			err = nil
		}
		return same, err
	}
	for _, name := range documentPointDisplayFields {
		index, _, _ := metadataLogicalField(name)
		node := source.fields[index]
		if name == "projects" && keyed {
			if projects := node.documentProjectIndex(); projects != nil {
				if display := projects.display.Load(); display != nil && display.users == usersKey {
					if !display.current {
						return false, nil
					}
					continue
				}
			}
		}
		same, err := walk(name, node)
		if err != nil || !same {
			return false, err
		}
	}
	if keyed {
		memo.users, memo.current = usersKey, seen
	}
	return true, nil
}
