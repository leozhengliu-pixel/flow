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
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	jsoniter "github.com/json-iterator/go"
)

const resourceWindowMaxWork = 128 << 20
const resourceWindowKeyBytes = 8 << 10

// ResourceWindowRead owns the complete admitted window summary graph. Global
// window projection still scales with summaries; this is not a 2 MiB page.
type ResourceWindowRead struct {
	Data              domain.Bootstrap
	Revision          string
	owner             *ResourceRead
	work              uint64
	projectPolicyOnly bool
	peopleOnly        bool
	trashViewer       *resourceAccessPolicy
}

func (r *ResourceWindowRead) Close() {
	if r != nil {
		r.Data, r.Revision = domain.Bootstrap{}, ""
		r.owner.Close()
	}
}

func (r *ResourceWindowRead) reserve(ctx context.Context, cost uint64) error {
	if cost > resourceWindowMaxWork-r.work {
		return ErrMetadataWorkBudget
	}
	if err := r.owner.reserve(ctx, cost); err != nil {
		return err
	}
	r.work += cost
	return nil
}

// A window uses one installed or SQL snapshot. Its revision binds pagination;
// only an authorization change makes an already selected snapshot unsafe.
func (s *SQLiteStore) BeginResourceWindowRead(ctx context.Context, workspace, userID string, key *domain.APIKey, kind string) (_ *ResourceWindowRead, err error) {
	return s.beginResourceWindowRead(ctx, workspace, userID, key, kind, false)
}

func (s *SQLiteStore) beginResourceWindowRead(ctx context.Context, workspace, userID string, key *domain.APIKey, kind string, projectPolicyOnly bool) (_ *ResourceWindowRead, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	stamp, epoch, err := s.accessStampAndEpoch(ctx, workspace)
	if err != nil {
		return nil, err
	}
	r := &ResourceWindowRead{owner: &ResourceRead{store: s}, projectPolicyOnly: projectPolicyOnly}
	if projectPolicyOnly && userID != "" && kind == "people" {
		r.peopleOnly, kind = true, "members"
	}
	handedOff := false
	defer func() {
		if !handedOff {
			r.Close()
		}
	}()
	if err = r.reserve(ctx, 2<<20); err != nil {
		return nil, err
	}
	s.mu.RLock()
	_, exists := s.workspaces[workspace]
	s.metadataResidency.mu.Lock()
	source := s.metadataResidency.logical[workspace]
	current := exists && source != nil && source.Stamp() == stamp && !source.behind.Load()
	if current {
		err = source.Retain()
	}
	s.metadataResidency.mu.Unlock()
	s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	if current {
		r.owner.source = source
		err = r.installed(trackMetadataWorkDemand(ctx), kind, userID)
	} else {
		stamp, epoch, err = r.canonical(trackMetadataWorkDemand(ctx), workspace, kind, userID)
	}
	if err != nil {
		return nil, resourceWindowBudgetError(err)
	}
	output := r.owner.metadataOutputContext(ctx)
	r.Data, r.Revision, err = s.resourceWindowProjectAt(output, workspace, userID, key, r.Data, stamp, epoch)
	if err == nil {
		err = metadataOutputError(output)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	handedOff = true
	return r, nil
}

// A window that cannot fit even on an idle server needs compatibility reads.
// Temporary contention still asks the client to retry.
func resourceWindowBudgetError(err error) error {
	if errors.Is(err, ErrMetadataWorkBudget) && !MetadataWorkContended(err) {
		return errors.Join(ErrMetadataPageBudget, err)
	}
	return err
}

func resourceWindowCollections(kind string) ([]string, error) {
	switch kind {
	case "core", "documents", "projects", "initiatives", "cycles":
		return []string{"documents", "projects", "initiatives", "cycles"}, nil
	case "trash":
		return []string{"documents", "projects", "initiatives", "cycles", "trash"}, nil
	case "users", "members", "teamMembers", "departedMembers", "invitations":
		return nil, nil
	}
	return nil, ErrMetadataRecordQuery
}

// resourceWindowCycleFields are what a cycle needs besides the summary fields:
// its team decides who may read it, its number is its address, and its dates
// are shown and sorted by.
var resourceWindowCycleFields = [...]string{"teamId", "number", "startsAt", "endsAt"}

func resourceWindowHeaderField(collection, field string) bool {
	if collection == "cycles" && slices.Contains(resourceWindowCycleFields[:], field) {
		return true
	}
	return (metadataSummaryFields[field] || field == "resources") && field != "milestones"
}

var resourceWindowProjectPolicyFields = [...]string{"id", "teamIds", "labelIds", "archivedAt"}

func resourceWindowNativeFields(collection string, typ reflect.Type, policyOnly bool) []string {
	fields := []string{}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if policyOnly && slices.Contains(resourceWindowProjectPolicyFields[:], name) || !policyOnly && resourceWindowHeaderField(collection, name) {
			fields = append(fields, field.Name)
		}
	}
	return fields
}

// Membership projection supplies the directory rows from SQL.
func (r *ResourceWindowRead) coreFields() []string {
	if r.peopleOnly {
		return []string{"teams", "teamSettings", "teamParents", "workspaceSettings", "userSettings", "settings"}
	}
	return resourceWindowCoreFields
}

func (r *ResourceWindowRead) installed(ctx context.Context, kind, userID string) error {
	collections, err := resourceWindowCollections(kind)
	if err != nil {
		return err
	}
	fields := append([]string{"workspace", "viewer", "viewerRole"}, r.coreFields()...)
	fields = append(fields, collections...)
	nextField, _ := reflect.TypeFor[domain.Bootstrap]().FieldByName("NextIssueNumber")
	nextNode := r.owner.source.fields[nextField.Index[0]]
	if err := r.reserve(ctx, nextNode.cost*8+128<<10); err != nil {
		return err
	}
	return r.readWindowFields(ctx, userID, fields, collections, &nextNode)
}

func (r *ResourceWindowRead) readWindowFields(ctx context.Context, userID string, fields, collections []string, nextNode *metadataLogicalNode) error {
	target := reflect.ValueOf(&r.Data).Elem()
	for _, name := range fields {
		index, field, _ := metadataLogicalField(name)
		node := r.owner.source.fields[index]
		value := target.Field(field.Index[0])
		if r.peopleOnly && (name == "userSettings" || name == "settings") {
			id := map[string]string{"userSettings": userID, "settings": "calendarAvailability"}[name]
			if err := node.MapEntries(ctx, func(key, child metadataLogicalNode) error {
				match, err := key.StringEqual(ctx, id)
				if err != nil || !match {
					return err
				}
				item, err := r.windowField(ctx, name, child)
				if err == nil {
					value.Set(reflect.MakeMapWithSize(value.Type(), 1))
					value.SetMapIndex(reflect.ValueOf(id), item)
				}
				return err
			}); err != nil {
				return err
			}
			continue
		}
		if name == "threadSubscriptions" && userID != "" {
			r.Data.ThreadSubscriptions = []domain.ThreadSubscription{}
			if err := r.visitViewerThreads(ctx, node, userID, func(child metadataLogicalNode) error {
				if child.cost > (resourceWindowMaxWork-512)/8 {
					return ErrMetadataWorkBudget
				}
				if err := r.reserve(ctx, child.cost*8+512); err != nil {
					return err
				}
				item, err := child.WireValue(ctx, int(child.cost))
				if err == nil {
					r.Data.ThreadSubscriptions = append(r.Data.ThreadSubscriptions, item.Interface().(domain.ThreadSubscription))
				}
				return err
			}); err != nil {
				return err
			}
			continue
		}
		if !slices.Contains(collections, name) {
			item, err := r.windowField(ctx, name, node)
			if err != nil {
				return err
			}
			value.Set(item)
			continue
		}
		count, _, err := metadataLogicalCollectionSize(ctx, node)
		if err != nil {
			return err
		}
		// Allocate the owned backing slice once, and leave room for projection
		// and response copies. Each selected child is admitted independently.
		rowWork := uint64(value.Type().Elem().Size())*3 + 256
		if uint64(count) > (resourceWindowMaxWork-r.work)/rowWork {
			return ErrMetadataWorkBudget
		}
		if err := r.reserve(ctx, uint64(count)*rowWork+4096); err != nil {
			return err
		}
		value.Set(reflect.MakeSlice(value.Type(), count, count))
		selected := resourceWindowNativeFields(name, node.typ.Elem(), name == "projects" && r.projectPolicyOnly)
		if name == "trash" {
			selected = directoryOutputFields(node.typ.Elem(), "Payload", "Links")
		}
		if err := r.owner.nativeArray(ctx, node, func(index int, child metadataLogicalNode) error {
			item, err := r.windowHeader(ctx, child, selected)
			if name == "trash" && err == nil {
				entry := item.Interface().(domain.TrashEntry)
				entry.Payload, err = r.trashPayload(ctx, child)
				item = reflect.ValueOf(entry)
			}
			if err != nil {
				if name == "trash" && userID != "" && errors.Is(err, ErrResourceAccessChanged) && !errors.Is(err, ErrMetadataWorkBudget) {
					return nil
				}
				return err
			}
			value.Index(index).Set(item)
			return nil
		}); err != nil {
			return err
		}
	}
	r.Data.Trash = slices.DeleteFunc(r.Data.Trash, func(entry domain.TrashEntry) bool { return entry.ID == "" })
	if nextNode == nil {
		return ctx.Err()
	}
	next, err := nextNode.Value(ctx, int(nextNode.cost))
	if err != nil {
		return err
	}
	r.Data.NextIssueNumber = int(next.Int())
	return ctx.Err()
}

func (r *ResourceWindowRead) windowField(ctx context.Context, name string, node metadataLogicalNode) (reflect.Value, error) {
	// The decoder owns its output, so projection can use it in place. The
	// typed team fields need an allowance for decoder windows and for the
	// derived team maps and copies. Keep the wider allowance for other core
	// fields, including the open-ended settings map and its JSON projection.
	copies := uint64(32)
	switch name {
	case "teams", "teamSettings", "teamParents", "cycleSettings":
		copies = 4
	}
	if node.cost > (resourceWindowMaxWork-(128<<10))/copies {
		return reflect.Value{}, ErrMetadataWorkBudget
	}
	if err := r.reserve(ctx, node.cost*copies+128<<10); err != nil {
		return reflect.Value{}, err
	}
	return node.Value(ctx, int(node.cost))
}

func (r *ResourceWindowRead) windowHeader(ctx context.Context, node metadataLogicalNode, fields []string) (reflect.Value, error) {
	node.sparse = true
	children := make([]struct {
		name string
		node metadataLogicalNode
	}, 0, len(fields))
	cost := uint64(256)
	value := reflect.New(node.typ).Elem()
	if err := node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		name := key.String()
		if !slices.Contains(fields, name) {
			return nil
		}
		if r.trashViewer != nil && name == "Title" {
			return child.StringPrefix(ctx, 2000*utf8.UTFMax, trashTitle(value.FieldByName(name).Addr().Interface().(*string)))
		}
		if child.cost > (resourceWindowMaxWork-cost)/4 {
			return ErrMetadataWorkBudget
		}
		cost += child.cost * 4
		children = append(children, struct {
			name string
			node metadataLogicalNode
		}{name, child})
		return nil
	}); err != nil {
		return reflect.Value{}, err
	}
	if err := r.reserve(ctx, cost); err != nil {
		return reflect.Value{}, err
	}
	for _, child := range children {
		var field reflect.Value
		var err error
		if child.node.unavailable {
			field, err = child.node.WireValue(ctx, int(child.node.cost))
		} else {
			field, err = child.node.Value(ctx, int(child.node.cost))
		}
		if err != nil {
			return reflect.Value{}, err
		}
		value.FieldByName(child.name).Set(field)
	}
	return value, nil
}

func (r *ResourceWindowRead) visitViewerThreads(ctx context.Context, node metadataLogicalNode, userID string, visit func(metadataLogicalNode) error) error {
	return r.owner.nativeArray(ctx, node, func(_ int, child metadataLogicalNode) error {
		owner, err := issueHotField(ctx, child, "UserID")
		if err != nil {
			return err
		}
		match, err := owner.StringEqual(ctx, userID)
		if err != nil || !match {
			return err
		}
		return visit(child)
	})
}

type resourceWindowTrashHeader struct {
	Issue *struct {
		Permissions []domain.IssuePermission `json:"permissions,omitempty"`
	} `json:"issue,omitempty"`
	ID              string   `json:"id"`
	SlugID          string   `json:"slugId"`
	PreviousSlugIDs []string `json:"previousSlugIds,omitempty"`
	Title           string   `json:"title"`
	Icon            string   `json:"icon,omitempty"`
	Color           string   `json:"color,omitempty"`
	TeamIDs         []string `json:"teamIds"`
	InheritedTeams  []string `json:"inheritedTeamIds,omitempty"`
	ProjectIDs      []string `json:"projectIds"`
}

func trashTitle(title *string) func([]byte) error {
	return func(chunk []byte) error {
		*title += TruncateRunes(string(chunk), 2000-utf8.RuneCountInString(*title))
		return nil
	}
}

func (r *ResourceWindowRead) trashPayload(ctx context.Context, trash metadataLogicalNode) (json.RawMessage, error) {
	var node metadataLogicalNode
	if err := trash.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		if key.String() == "Payload" {
			node = child
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return r.trashHeader(ctx, node)
}

func (r *ResourceWindowRead) trashHeader(ctx context.Context, node metadataLogicalNode) (json.RawMessage, error) {
	cursor := metadataLogicalCursor{node, node.offset + 16, ctx}
	present, err := cursor.byte()
	if err != nil {
		return nil, err
	}
	if present == 0 {
		return nil, ErrResourceAccessChanged
	}
	length, err := cursor.uint()
	if err != nil {
		return nil, err
	}
	if length > uint64(node.size) || cursor.offset+int64(length) > node.offset+node.size {
		return nil, ErrMetadataRecordQuery
	}
	return r.readTrashPayload(ctx, node.source, cursor.offset, int64(length), true)
}

type trashHeaderReader struct {
	io.ReaderAt
	err error
}

func (r *trashHeaderReader) ReadAt(p []byte, offset int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, offset)
	// A complete read may still report io.EOF.
	if err != nil && n < len(p) && r.err == nil {
		r.err = err
	}
	return n, err
}

func (r *ResourceWindowRead) readTrashPayload(ctx context.Context, input io.ReaderAt, offset, length int64, installed bool) (json.RawMessage, error) {
	source := &trashHeaderReader{ReaderAt: input}
	scanner := metadataCollectionScanner{ctx: ctx, input: bufio.NewReaderSize(io.NewSectionReader(source, offset, length), metadataRecordChunkBytes)}
	if err := scanner.spaces(); err != nil {
		return nil, err
	}
	var result resourceWindowTrashHeader
	first, err := scanner.peek()
	if err == nil && first == 'n' {
		err = scanner.literal("null")
	} else if err == nil {
		err = scanner.object(func(key, value metadataCollectionRange) error {
			// Every case-folded alias of these ASCII fields fits this bound,
			// including JSON unicode escape spellings.
			if key.size > 256 {
				return nil
			}
			raw := make([]byte, int(key.size))
			if _, err := source.ReadAt(raw, offset+key.offset); err != nil {
				return err
			}
			var name string
			if err := json.Unmarshal(raw, &name); err != nil {
				return err
			}
			field, ok := resourceWindowJSONField(reflect.TypeFor[resourceWindowTrashHeader](), name)
			if !ok {
				return nil
			}
			target := reflect.ValueOf(&result).Elem().Field(field.Index[0])
			if field.Name == "Title" && r.trashViewer != nil {
				_, err := VisitMetadataJSONStringChunks(ctx, io.NewSectionReader(source, offset+value.offset, value.size), trashTitle(&result.Title))
				return err
			}
			if field.Name == "Issue" {
				// Bound the permissions separately from the issue body.
				body := io.NewSectionReader(source, offset+value.offset, value.size)
				var grants metadataCollectionRange
				err := visitCredentialFields(ctx, body, value.size, field.Type.Elem(), func(_ int, part metadataCollectionRange) error {
					grants = part
					return nil
				})
				if err != nil || grants.size == 0 {
					return err
				}
				if p := r.trashViewer; p != nil && grants.size != int64(len("null")) || grants.size > metadataSummaryMaxBytes {
					result.Issue = nil
					subject := reflect.TypeFor[struct {
						Type string `json:"subjectType"`
					}]()
					return credentialScanner(ctx, body, grants.offset, grants.size).array(func(grant metadataCollectionRange) error {
						row := io.NewSectionReader(body, grant.offset, grant.size)
						if p == nil || grant.size > metadataSummaryMaxBytes {
							return visitCredentialFields(ctx, row, grant.size, subject, func(int, metadataCollectionRange) error { return ErrMetadataWorkBudget })
						}
						var g domain.IssuePermission
						err := json.NewDecoder(row).Decode(&g)
						if err == nil && g.Role != "" && !strings.EqualFold(g.Role, "none") && issueFacetGrant(p.metadata, p.teams, g.SubjectType, g.SubjectID) {
							target.Set(reflect.New(field.Type.Elem()))
							result.Issue.Permissions = []domain.IssuePermission{g} // One match suffices for trashHidden.
						}
						return err
					}, 0)
				}
				target.Set(reflect.New(field.Type.Elem()))
				target = target.Elem().FieldByName("Permissions")
				value = metadataCollectionRange{value.offset + grants.offset, grants.size}
			}
			if value.size < 0 || !installed && value.size > metadataSummaryMaxBytes || uint64(value.size) > resourceWindowMaxWork/4 {
				return ErrMetadataWorkBudget
			}
			if err := r.reserve(ctx, uint64(value.size)*4+2048); err != nil {
				return err
			}
			raw = make([]byte, int(value.size))
			if _, err := source.ReadAt(raw, offset+value.offset); err != nil {
				return err
			}
			if err := r.admitJSON(ctx, raw, target.Type()); err != nil {
				return err
			}
			return json.Unmarshal(raw, target.Addr().Interface())
		}, 0)
	}
	if err == nil {
		err = scanner.end()
	}
	if source.err != nil {
		return nil, source.err
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !installed || errors.Is(err, ErrMetadataWorkBudget) {
			return nil, err
		}
		return nil, ErrResourceAccessChanged
	}
	if err := r.admitEncoding(ctx, result); err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func resourceWindowJSONField(typ reflect.Type, name string) (reflect.StructField, bool) {
	var folded reflect.StructField
	found := false
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" || field.Tag.Get("json") == "-" {
			continue
		}
		key := strings.Split(field.Tag.Get("json"), ",")[0]
		if key == "" {
			key = field.Name
		}
		if key == name {
			return field, true
		}
		if !found && strings.EqualFold(key, name) {
			folded, found = field, true
		}
	}
	return folded, found
}

// History rows repeat the same small set of keys on every point. Cache only
// this fixed schema, never input names. Include the quotes so escaped and
// folded spellings still go through the normal decoder on a miss.
var progressPointFields = func() map[string]reflect.Type {
	typ := reflect.TypeFor[domain.ProjectProgressHistoryPoint]()
	fields := make(map[string]reflect.Type, typ.NumField())
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if name == "" || !utf8.ValidString(name) {
			continue
		}
		if field, ok := resourceWindowJSONField(typ, name); ok {
			key, _ := json.Marshal(name)
			fields[string(key)] = field.Type
		}
	}
	return fields
}()

func resourceWindowKeyType(typ reflect.Type, key []byte) (reflect.Type, error) {
	if typ == reflect.TypeFor[domain.ProjectProgressHistoryPoint]() {
		if field := progressPointFields[string(key)]; field != nil {
			return field, nil
		}
	}
	var name string
	if err := json.Unmarshal(key, &name); err != nil {
		return nil, err
	}
	field, ok := resourceWindowJSONField(typ, name)
	if !ok {
		return nil, nil
	}
	return field.Type, nil
}

// Count typed values before json.Unmarshal, not just JSON bytes or objects.
// For example [null,null] still allocates two full User structs in []User.
func resourceWindowTypedJSONWork(ctx context.Context, raw []byte, typ reflect.Type) (uint64, error) {
	if !json.Valid(raw) {
		var value struct{}
		return 0, json.Unmarshal(raw, &value)
	}
	base, err := metadataAggregatePayloadJSONWork(ctx, raw)
	if err != nil {
		return 0, err
	}
	if base > resourceWindowMaxWork {
		return 0, ErrMetadataWorkBudget
	}
	var readers [metadataLogicalDepth]*bufio.Reader
	var walk func([]byte, reflect.Type, int) error
	walk = func(raw []byte, typ reflect.Type, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth >= metadataLogicalDepth {
			return ErrMetadataWorkBudget
		}
		cost := uint64(typ.Size())*2 + 128
		if cost > resourceWindowMaxWork-base {
			return ErrMetadataWorkBudget
		}
		base += cost
		if typ.Kind() == reflect.Pointer {
			return walk(raw, typ.Elem(), depth+1)
		}
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || typ.Kind() == reflect.Interface {
			return nil
		}
		switch typ.Kind() {
		case reflect.Slice, reflect.Array:
			if raw[0] != '[' {
				return nil
			}
		case reflect.Struct:
			if typ == reflect.TypeFor[time.Time]() || raw[0] != '{' {
				return nil
			}
			for i := 0; i < typ.NumField(); i++ {
				field := typ.Field(i)
				if field.Anonymous && strings.Split(field.Tag.Get("json"), ",")[0] == "" {
					return ErrBoundedMetadataCoverage
				}
			}
		case reflect.Map:
			if raw[0] != '{' {
				return nil
			}
		default:
			return nil
		}
		if readers[depth] == nil {
			readers[depth] = bufio.NewReaderSize(bytes.NewReader(raw), 256)
		} else {
			readers[depth].Reset(bytes.NewReader(raw))
		}
		scanner := metadataCollectionScanner{ctx: ctx, input: readers[depth]}
		switch typ.Kind() {
		case reflect.Slice, reflect.Array:
			return scanner.array(func(value metadataCollectionRange) error {
				return walk(raw[value.offset:value.offset+value.size], typ.Elem(), depth+1)
			}, depth)
		case reflect.Struct:
			return scanner.object(func(key, value metadataCollectionRange) error {
				field, err := resourceWindowKeyType(typ, raw[key.offset:key.offset+key.size])
				if err != nil || field == nil {
					return err
				}
				return walk(raw[value.offset:value.offset+value.size], field, depth+1)
			}, depth)
		case reflect.Map:
			return scanner.object(func(_, value metadataCollectionRange) error {
				part := uint64(typ.Key().Size())*2 + 128
				if part > resourceWindowMaxWork-base {
					return ErrMetadataWorkBudget
				}
				base += part
				return walk(raw[value.offset:value.offset+value.size], typ.Elem(), depth+1)
			}, depth)
		}
		return nil
	}
	if err := walk(raw, typ, 0); err != nil {
		return 0, err
	}
	return base, nil
}

func (r *ResourceWindowRead) admitJSON(ctx context.Context, raw []byte, typ reflect.Type) error {
	cost, err := resourceWindowTypedJSONWork(ctx, raw, typ)
	if err != nil {
		return err
	}
	if cost > (resourceWindowMaxWork-r.work)/3 {
		return ErrMetadataWorkBudget
	}
	return r.reserve(ctx, cost*3+1)
}

func (r *ResourceWindowRead) admitEncoding(ctx context.Context, value any) error {
	cost, err := metadataAggregatePayloadEncodingWork(ctx, reflect.ValueOf(value), 0)
	if err != nil {
		return err
	}
	return r.reserve(ctx, uint64(cost)+4096)
}

func (r *ResourceWindowRead) canonical(ctx context.Context, workspace, kind, userID string) (stamp copyStamp, epoch string, err error) {
	collections, err := resourceWindowCollections(kind)
	if err != nil {
		return stamp, epoch, err
	}
	// Fixed scratch covers bounded SQL key/value rows, the original 2 MiB
	// core raw accumulation and its active JSON preflight keys/codec buffers.
	if err := r.reserve(ctx, 16<<20); err != nil {
		return stamp, epoch, err
	}
	s := r.owner.store
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return stamp, epoch, err
	}
	defer tx.Rollback()
	stamp, epoch, err = s.accessStampAndEpochFrom(ctx, tx, workspace)
	if err != nil {
		return stamp, epoch, err
	}
	r.Data, err = r.canonicalCore(ctx, tx, workspace, userID)
	if err == nil {
		err = r.canonicalCollections(ctx, tx, workspace, collections, 0, nil)
	}
	if err != nil {
		return stamp, epoch, err
	}
	normalizeStoredMetadata(&r.Data)
	return stamp, epoch, tx.Rollback()
}

func (r *ResourceWindowRead) canonicalCollections(ctx context.Context, tx *sqlTx, workspace string, collections []string, start int, visit func(int, RecordKey, int64) error) error {
	for _, collection := range collections {
		if collection == "projects" && r.projectPolicyOnly {
			if err := r.canonicalProjectPolicy(ctx, tx, workspace); err != nil {
				return err
			}
			continue
		}
		for offset := start; ; offset += 128 {
			rows, err := tx.QueryContext(ctx, `SELECT LENGTH(record_key),CASE WHEN LENGTH(record_key)<=? THEN record_key ELSE NULL END,LENGTH(data) FROM workspace_metadata_records WHERE workspace_key=? AND field=? ORDER BY collection_order,record_key LIMIT 128 OFFSET ?`, resourceWindowKeyBytes/4, workspace, collection, offset)
			if err != nil {
				return err
			}
			type candidate struct {
				id   string
				size int64
			}
			candidates := []candidate{}
			for rows.Next() {
				var keyBytes, size int64
				var id sql.NullString
				if err := rows.Scan(&keyBytes, &id, &size); err != nil {
					rows.Close()
					return err
				}
				if keyBytes < 0 || keyBytes > resourceWindowKeyBytes/4 || !id.Valid {
					rows.Close()
					return ErrMetadataWorkBudget
				}
				candidates = append(candidates, candidate{id: id.String, size: size})
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			for i, item := range candidates {
				if visit != nil {
					if err := visit(offset+i, RecordKey{Kind: collection, ID: item.id}, item.size); err != nil {
						return err
					}
					continue
				}
				raw, err := r.canonicalSummary(ctx, tx, workspace, RecordKey{Kind: collection, ID: item.id}, item.size)
				if err != nil {
					return err
				}
				_, field, _ := metadataLogicalField(collection)
				target := reflect.ValueOf(&r.Data).Elem().Field(field.Index[0])
				if err := r.admitJSON(ctx, raw, target.Type().Elem()); err != nil {
					return err
				}
				value := reflect.New(target.Type().Elem())
				if err := json.Unmarshal(raw, value.Interface()); err != nil {
					return err
				}
				target.Set(reflect.Append(target, value.Elem()))
			}
			if len(candidates) < 128 {
				break
			}
		}
	}
	return nil
}

func (r *ResourceWindowRead) canonicalProjectPolicy(ctx context.Context, tx *sqlTx, workspace string) error {
	// The manifest needs only project visibility and label counts. Project JSON
	// bodies can be large, so extract the four fields before transferring rows.
	s := r.owner.store
	projectJSON := "json_object"
	if s.dialect == "postgres" {
		projectJSON = "jsonb_build_object"
	}
	var fields []string
	for _, name := range resourceWindowProjectPolicyFields {
		field := "json_extract(data,'$." + name + "')"
		switch s.dialect {
		case "mysql":
			field = "JSON_EXTRACT(CONVERT(data USING utf8mb4),'$." + name + "')"
		case "postgres":
			field = "(flow_utf8(data)::jsonb -> '" + name + "')"
		}
		fields = append(fields, "'"+name+"'", field)
	}
	value := projectJSON + "(" + strings.Join(fields, ",") + ")"
	if s.dialect == "postgres" {
		value = "(" + value + ")::text"
	}
	query := `SELECT CASE WHEN LENGTH(record_key)<=? THEN record_key ELSE NULL END,CASE WHEN ` + r.owner.byteLength(value) + `<=? THEN ` + value + ` ELSE NULL END
		FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' ORDER BY collection_order,record_key LIMIT 128 OFFSET ?`
	type policyHeader struct {
		ID         string     `json:"id"`
		TeamIDs    []string   `json:"teamIds"`
		LabelIDs   []string   `json:"labelIds"`
		ArchivedAt *time.Time `json:"archivedAt"`
	}
	for offset := 0; ; offset += 128 {
		rows, err := tx.QueryContext(ctx, query, resourceWindowKeyBytes/4, metadataSummaryMaxBytes, workspace, offset)
		if err != nil {
			return err
		}
		count := 0
		for rows.Next() {
			var key sql.NullString
			var raw []byte
			if err := rows.Scan(&key, &raw); err != nil {
				rows.Close()
				return err
			}
			if !key.Valid || len(key.String) > resourceWindowKeyBytes/4 {
				rows.Close()
				return ErrMetadataWorkBudget
			}
			if raw == nil {
				rows.Close()
				return ErrMetadataPageBudget
			}
			// The fixed SQL scratch covers the raw row. In this typed
			// header only the strings and []string backing arrays grow
			// with the input. Each array slot consumes at least three
			// JSON bytes including its separator. Charge for decoding,
			// slice growth and the copies used by project projection.
			work := uint64(len(raw))*20 + uint64(reflect.TypeFor[domain.Project]().Size())*4 + 1024
			if err := r.reserve(ctx, work); err != nil {
				rows.Close()
				return err
			}
			var project policyHeader
			if err := json.Unmarshal(raw, &project); err != nil {
				rows.Close()
				return err
			}
			r.Data.Projects = append(r.Data.Projects, domain.Project{ID: project.ID, TeamIDs: project.TeamIDs, LabelIDs: project.LabelIDs, ArchivedAt: project.ArchivedAt})
			count++
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if count < 128 {
			return nil
		}
	}
}

func (r *ResourceWindowRead) canonicalCore(ctx context.Context, tx *sqlTx, workspace, userID string) (domain.Bootstrap, error) {
	s := r.owner.store
	root := map[string]json.RawMessage{}
	fields := append([]string{"workspace", "viewer", "viewerRole", metadataCollectionsKey}, r.coreFields()...)
	remaining := 2 << 20
	for _, field := range fields {
		expression := s.jsonText("data", field)
		var size sql.NullInt64
		var value sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT LENGTH(`+expression+`),CASE WHEN LENGTH(`+expression+`)<=? THEN `+expression+` ELSE NULL END FROM workspace_states WHERE workspace_key=?`, MetadataRecordPageMaxBytes, workspace).Scan(&size, &value); err != nil {
			return domain.Bootstrap{}, err
		}
		if size.Valid && size.Int64 > MetadataRecordPageMaxBytes {
			return domain.Bootstrap{}, ErrMetadataPageBudget
		}
		if !value.Valid {
			continue
		}
		raw := json.RawMessage(value.String)
		if field == "viewerRole" {
			raw, _ = json.Marshal(value.String)
		}
		remaining -= len(raw)
		if remaining < 0 {
			return domain.Bootstrap{}, ErrMetadataPageBudget
		}
		root[field] = raw
	}
	var collections map[string]string
	if raw := root[metadataCollectionsKey]; len(raw) > 0 {
		if err := r.admitJSON(ctx, raw, reflect.TypeFor[map[string]string]()); err != nil {
			return domain.Bootstrap{}, err
		}
		if err := json.Unmarshal(raw, &collections); err != nil {
			return domain.Bootstrap{}, err
		}
	}
	delete(root, metadataCollectionsKey)
	for _, field := range r.coreFields() {
		kind := collections[field]
		if kind == "" {
			continue
		}
		array := []json.RawMessage{}
		object := map[string]json.RawMessage{}
		where := "workspace_key=? AND field=?"
		args := []any{resourceWindowKeyBytes / 4, MetadataRecordPageMaxBytes, workspace, field}
		if r.peopleOnly && (field == "userSettings" || field == "settings") {
			where += " AND " + s.metadataRecordKeyEquals("record_key", "?")
			args = append(args, map[string]string{"userSettings": userID, "settings": "calendarAvailability"}[field])
		} else if field == "threadSubscriptions" && userID != "" {
			where += " AND " + s.metadataRecordKeyEquals(s.jsonText("data", "userId"), "?")
			args = append(args, userID)
		}
		for offset := 0; ; offset += 128 {
			rows, err := tx.QueryContext(ctx, `SELECT LENGTH(record_key),CASE WHEN LENGTH(record_key)<=? THEN record_key ELSE NULL END,LENGTH(data),CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE `+where+` ORDER BY collection_order,record_key LIMIT 128 OFFSET ?`, append(args, offset)...)
			if err != nil {
				return domain.Bootstrap{}, err
			}
			count := 0
			for rows.Next() {
				var keyBytes int64
				var id sql.NullString
				var size int
				var raw []byte
				if err := rows.Scan(&keyBytes, &id, &size, &raw); err != nil {
					rows.Close()
					return domain.Bootstrap{}, err
				}
				if keyBytes < 0 || keyBytes > resourceWindowKeyBytes/4 || !id.Valid {
					rows.Close()
					return domain.Bootstrap{}, ErrMetadataWorkBudget
				}
				remaining -= size
				if size > MetadataRecordPageMaxBytes || raw == nil || remaining < 0 {
					rows.Close()
					return domain.Bootstrap{}, ErrMetadataPageBudget
				}
				if err := r.reserve(ctx, uint64(len(id.String))*8+uint64(len(raw))*4+1024); err != nil {
					rows.Close()
					return domain.Bootstrap{}, err
				}
				if kind == "array" {
					array = append(array, raw)
				} else {
					object[id.String] = raw
				}
				count++
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return domain.Bootstrap{}, err
			}
			if count < 128 {
				break
			}
		}
		var value any = object
		if kind == "array" {
			value = array
		}
		if err := r.admitEncoding(ctx, value); err != nil {
			return domain.Bootstrap{}, err
		}
		root[field], _ = json.Marshal(value)
	}
	if err := r.admitEncoding(ctx, root); err != nil {
		return domain.Bootstrap{}, err
	}
	raw, err := json.Marshal(root)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if err := r.admitJSON(ctx, raw, reflect.TypeFor[domain.Bootstrap]()); err != nil {
		return domain.Bootstrap{}, err
	}
	var data domain.Bootstrap
	err = json.Unmarshal(raw, &data)
	if userID != "" {
		data.ThreadSubscriptions = slices.DeleteFunc(data.ThreadSubscriptions, func(item domain.ThreadSubscription) bool { return item.UserID != userID })
	}
	return data, err
}

func (r *ResourceWindowRead) canonicalSummary(ctx context.Context, tx *sqlTx, workspace string, key RecordKey, size int64) (json.RawMessage, error) {
	reader := &canonicalMetadataReader{ctx: ctx, tx: tx, workspace: workspace, key: key, size: size}
	iter := jsoniter.Parse(jsoniter.ConfigCompatibleWithStandardLibrary, reader, 4096)
	return projectLegacyRecordHeader(iter, reader, func(field string) bool { return resourceWindowHeaderField(key.Kind, field) })
}

// TrashWindowPage uses the access snapshot's team policy. The caller checks
// the live credential and epoch again before delivering the encoded page.
func (s *SQLiteStore) TrashWindowPage(ctx context.Context, access AccessContext, q PageRequest, development bool) (RecordPage, error) {
	p := access.policy
	if access.checkBinding(s) != nil || p.pointContent != nil || p.projectRef != "" {
		return RecordPage{}, ErrAuthForbidden
	}
	limit, budget, err := metadataPageLimits(q)
	if err != nil || q.Kind != "trash" || !s.BoundedMetadataEnabled() {
		return RecordPage{}, ErrMetadataRecordQuery
	}
	ctx = trackMetadataWorkDemand(context.WithValue(ctx, metadataWorkLeaseKey{}, nil))
	stamp := p.stamp
	source, err := s.retainTrashSource(ctx, p)
	if err != nil {
		return RecordPage{}, err
	}
	var tx *sqlTx
	if source != nil {
		defer source.Release()
	} else {
		var held bool
		if tx, held = heldWorkspaceReader(ctx, s, p.workspace); !held {
			if err := requireUnpinnedWorkspace(ctx); err != nil {
				return RecordPage{}, err
			}
			tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
			if err != nil {
				return RecordPage{}, err
			}
			defer tx.Rollback()
		}
		stamp, err = s.projectReadStamp(ctx, tx, access)
		if errors.Is(err, ErrAuthForbidden) {
			return RecordPage{}, errors.Join(err, ErrResourceAccessChanged)
		}
		if err != nil {
			return RecordPage{}, err
		}
	}
	// Raw collection positions are distinct from the previous visible offsets.
	q.Order = "trash-position-v1"
	page := RecordPage{Items: []MetadataRecord{}, Revision: strconv.FormatInt(stamp.revision, 10), AuthzEpoch: access.AuthzEpoch}
	start, err := ResourceWindowCursor(access, q, page.Revision)
	if err != nil {
		return RecordPage{}, err
	}
	remaining, next := int64(budget-4096), start
	hidden := p.teams.trashHidden(p.metadata, true, nil)
	roles := NewDocumentRoleEvaluator(p.metadata, p.key)
	visit := func(index int, entry domain.TrashEntry) error {
		if entry.ID == "" || !development && hidden(entry) ||
			len(entry.TeamIDs) > 0 && !slices.ContainsFunc(entry.TeamIDs, access.TeamInCredential) {
			return nil
		}
		var doc domain.Document
		if p.selected() && entry.ResourceType == "document" && json.Unmarshal(entry.Payload, &doc) == nil && !roles.WithinKeyTeams(doc) {
			return nil
		}
		var payload map[string]json.RawMessage
		if json.Unmarshal(entry.Payload, &payload) == nil && payload != nil {
			delete(payload, "issue")
			delete(payload, "inheritedTeamIds")
			payload["deletedAt"], _ = json.Marshal(entry.DeletedAt)
			entry.Payload, _ = json.Marshal(payload)
		}
		entry.Links = nil
		raw, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		item := MetadataRecord{Key: RecordKey{Kind: q.Kind, ID: entry.ID}, Version: page.Revision, Data: raw}
		size, err := item.recordJSONBytes()
		if err != nil {
			return err
		}
		if len(page.Items) == limit || size+1 > remaining {
			if len(page.Items) == 0 {
				return ErrMetadataPageBudget
			}
			page.HasMore, next = true, index
			return ErrMetadataIterationDone
		}
		remaining -= size + 1
		page.Items = append(page.Items, item)
		return nil
	}
	r := &ResourceWindowRead{owner: &ResourceRead{store: s}, trashViewer: p}
	if err = r.reserve(ctx, 2<<20); err == nil {
		err = r.visitTrashHeaders(ctx, source, tx, p.workspace, start, development, visit)
	}
	if errors.Is(err, ErrMetadataIterationDone) {
		page.Next, err = SealResourceWindowCursor(access, q, page.Revision, next)
	}
	if err != nil {
		r.Close()
		return RecordPage{}, resourceWindowBudgetError(err)
	}
	if !registerMetadataOutputClose(ctx, r.Close) {
		r.Close()
		return RecordPage{}, recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
	}
	return page, ctx.Err()
}

// visitTrashHeaders borrows one exact installed source or its SQL snapshot.
// Only the page's encoded records survive a visit.
func (r *ResourceWindowRead) visitTrashHeaders(ctx context.Context, source *metadataLogicalSource, tx *sqlTx, workspace string, start int, development bool, visit func(int, domain.TrashEntry) error) error {
	typ := reflect.TypeFor[domain.TrashEntry]()
	// Bound the work of scanning hidden rows as well as the encoded page.
	// Apply the window's row allowance only to positions visited on this page.
	rowWork := uint64(typ.Size())*3 + 256
	maxRows := int(resourceWindowMaxWork / rowWork)
	if source == nil {
		if err := r.reserve(ctx, 2<<20); err != nil {
			return err
		}
		return r.canonicalCollections(ctx, tx, workspace, []string{"trash"}, start, func(index int, key RecordKey, size int64) error {
			if index-start >= maxRows {
				return ErrMetadataWorkBudget
			}
			scratch := ResourceWindowRead{owner: &ResourceRead{store: r.owner.store}, work: r.work, trashViewer: r.trashViewer}
			defer scratch.Close()
			snapshot := &metadataCollectionSnapshot{store: r.owner.store, tx: tx, workspace: workspace}
			input := &metadataGenericJSONWindow{input: &metadataSnapshotReaderAt{ctx: ctx, snapshot: snapshot, key: key, size: size}}
			var entry domain.TrashEntry
			var used int64
			if err := visitCredentialFields(ctx, input, size, typ, func(i int, part metadataCollectionRange) (err error) {
				row := io.NewSectionReader(input, part.offset, part.size)
				switch typ.Field(i).Name {
				case "Links":
					return nil
				case "Title":
					_, err = VisitMetadataJSONStringChunks(ctx, row, trashTitle(&entry.Title))
					return err
				case "Payload":
					entry.Payload, err = scratch.readTrashPayload(ctx, input, part.offset, part.size, false)
					return err
				}
				if used += part.size; used+int64(len(entry.Payload)) > metadataSummaryMaxBytes {
					return ErrMetadataPageBudget
				}
				return json.NewDecoder(row).Decode(reflect.ValueOf(&entry).Elem().Field(i).Addr().Interface())
			}); err != nil {
				return err
			}
			return visit(index, entry)
		})
	}
	selected := directoryOutputFields(typ, "Payload", "Links")
	field, _, _ := metadataLogicalField("trash")
	return r.owner.nativeArray(ctx, source.fields[field], func(index int, child metadataLogicalNode) error {
		if index < start {
			return nil
		}
		if index-start >= maxRows {
			return ErrMetadataWorkBudget
		}
		scratch := ResourceWindowRead{owner: &ResourceRead{store: r.owner.store}, work: r.work, trashViewer: r.trashViewer}
		defer scratch.Close()
		item, err := scratch.windowHeader(ctx, child, selected)
		if err != nil {
			return err
		}
		entry := item.Interface().(domain.TrashEntry)
		entry.Payload, err = scratch.trashPayload(ctx, child)
		if err != nil {
			if errors.Is(err, ErrResourceAccessChanged) && !errors.Is(err, ErrMetadataWorkBudget) && !development {
				return nil
			}
			return err
		}
		if err := scratch.admitEncoding(ctx, entry); err != nil {
			return err
		}
		return visit(index, entry)
	})
}
