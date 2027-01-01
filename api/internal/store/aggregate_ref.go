package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
)

// Typed aggregate references.
//
// An event names the record it changed as a RecordKey: Kind is the Bootstrap
// JSON collection, ID the record key. A publication resolves a typed
// reference in that one collection by key: a point the write declared is
// read from the callback's selection, an installed collection through its
// frame's ID index (built once per frame), a callback-owned collection in
// memory. It never consults the ID prefix table and never searches another
// collection, so it cannot reach the whole-image search
// (aggregateImageSearches). A record absent from its collection resolves to
// no entity.
//
// A reference without a Kind is an unmigrated caller. eventAggregateRef
// types it when its event is listed in aggregateEventKinds; otherwise it
// keeps the prefix table and, when that misses, the counted whole-image
// search. A write's declared scope does not type its event: some unlisted
// events (label edits, for one) publish the record the prefix table names,
// which may be another collection's, and keep doing so until they are
// listed on purpose.
//
// Keyed kinds are collections of records with a string ID (one record per
// key). The discussion maps (comments, activities) hold records under their
// parent's key: their kind names the one field the record is searched in.

// aggregateExternal is the kind of an aggregate that names no metadata
// record (a batch, a provider, a record in its own table): it resolves to no
// entity without a search.
const aggregateExternal = "external"

// aggregateEventKinds lists the events whose aggregate ID always names a
// top-level record of the given collection (or no metadata record), on every
// writer that emits them. aggregate_ref_guard_test.go pins the hot events
// that must stay here and classifies every other hot event.
var aggregateEventKinds = map[string]string{
	// Issues, and issue comments (their aggregate is the issue).
	"issue.created":               "issues",
	"issue.updated":               "issues",
	"issue.deleted":               "issues",
	"issue.reaction_toggled":      "issues",
	"issue.relation_added":        "issues",
	"issue.relation_removed":      "issues",
	"issue.link_created":          "issues",
	"issue.reminder_created":      "issues",
	"issue.releases_updated":      "issues",
	"issue.shared":                "issues",
	"issue.unshared":              "issues",
	"issue.loop_run_created":      "issues",
	"issue.permissions_updated":   "issues",
	"issue.permission_updated":    "issues",
	"issue.permission_deleted":    "issues",
	"issue.suggestions_pruned":    "issues",
	"issue.suggestion_accepted":   "issueSuggestions",
	"issue.suggestion_dismissed":  "issueSuggestions",
	"issue.batch_updated":         aggregateExternal,
	"issue.suggestions_generated": "issues",
	"comment.created":             "issues",
	"comment.updated":             "issues",
	"comment.resolved":            "issues",
	"comment.unresolved":          "issues",
	"comment.deleted":             "issues",
	"comment.reaction_toggled":    "issues",
	"comment.thread_subscription": "issues",
	"comment.actions_started":     "issues",
	"comment.actions_updated":     "issues",
	// Projects and the records they embed (their aggregate is the project).
	"project.created":                     "projects",
	"project.updated":                     "projects",
	"project.deleted":                     "projects",
	"project.resource_created":            "projects",
	"project.resource_updated":            "projects",
	"project.resource_deleted":            "projects",
	"project.milestone_created":           "projects",
	"project.milestone_updated":           "projects",
	"project.milestone_deleted":           "projects",
	"project.milestones_reordered":        "projects",
	"project.commented":                   "projects",
	"project.comment_updated":             "projects",
	"project.comment_resolved":            "projects",
	"project.comment_unresolved":          "projects",
	"project.comment_deleted":             "projects",
	"project.comment_reaction_toggled":    "projects",
	"project.comment_thread_subscription": "projects",
	"project.update_created":              "projects",
	"project.update_updated":              "projects",
	"project.update_deleted":              "projects",
	"project.update_commented":            "projects",
	"project.update_reaction_toggled":     "projects",
	"project.reminder_created":            "projects",
	"project.relation_created":            "projects",
	"project.relation_updated":            "projectRelations",
	"project.relation_deleted":            "projectRelations",
	// Documents and the records they embed (their aggregate is the document).
	"document.created":                     "documents",
	"document.updated":                     "documents",
	"document.deleted":                     "documents",
	"document.restored":                    "documents",
	"document.revision_restored":           "documents",
	"document.revision_imported":           "documents",
	"document.comment_created":             "documents",
	"document.comment_updated":             "documents",
	"document.comment_resolved":            "documents",
	"document.comment_unresolved":          "documents",
	"document.comment_deleted":             "documents",
	"document.comment_reaction_toggled":    "documents",
	"document.comment_thread_subscription": "documents",
	"document.permission_updated":          "documents",
	"document.permission_deleted":          "documents",
	"document.attachment_saved":            "documents",
	"document.attachment_deleted":          "documents",
	"document.reminder_created":            "documents",
	"document.subscribers_added":           "documents",
	"document.subscriber_removed":          "documents",
	// Integrations and API keys.
	"integration.updated":              "integrationConnections",
	"integration.oauth_refreshed":      "integrationConnections",
	"integration.oauth_revoked":        "integrationConnections",
	"integration.oauth_error":          "integrationConnections",
	"integration.oauth_expired":        "integrationConnections",
	"integration.oauth_unavailable":    "integrationConnections",
	"integration.connection_tested":    "integrationConnections",
	"integration.connected":            aggregateExternal,
	"integration.oauth_started":        aggregateExternal,
	"integration.oauth_completed":      aggregateExternal,
	"integration.oauth_tokens_secured": aggregateExternal,
	"api_key.created":                  "apiKeys",
	"api_key.updated":                  "apiKeys",
	"api_key.secret_rotated":           "apiKeys",
	"api_key.revoked":                  "apiKeys",
	// Audit entries name the audited record. These audit records kept in
	// their own tables. audit.chat_integration names either a binding or
	// a connection and stays untyped.
	"audit.agent_session":                aggregateExternal,
	"audit.agent_run_mcp":                aggregateExternal,
	"audit.coding_mcp":                   aggregateExternal,
	"audit.coding_environment":           aggregateExternal,
	"audit.code_host_account":            aggregateExternal,
	"audit.personal_connection":          aggregateExternal,
	"audit.workspace_member":             "users",
	"audit.oauth_application_credential": "oauthApplications",
}

type aggregateMarker struct{ event, id string }

// Fixed markers affect publication only. Some events also name real records.
var aggregateMarkers = map[aggregateMarker]bool{
	{"agent.sessions_purged", "agent_sessions"}:                    true,
	{"ai.conversation_created", "ai"}:                              true,
	{"custom_emoji.created", "custom_emoji"}:                       true,
	{"cycles.automatically_maintained", "cycles"}:                  true,
	{"drafts.deleted", "all"}:                                      true,
	{"notification.welcome_test", "welcome"}:                       true,
	{"project_update_settings.updated", "project_update_settings"}: true,
	{"release_pipeline.created", "release_pipeline"}:               true,
	{"release_pipeline.reordered", "release_pipelines"}:            true,
	{"review.imported", "review-import"}:                           true,
	{"schedules.maintained", "advanced_schedules"}:                 true,
	{"webhook.deleted", "audit_log_stream"}:                        true,
	{"webhook.updated", "application_webhooks"}:                    true,
	{"webhook.updated", "audit_log_stream"}:                        true,
}

// eventAggregateRef is the reference an event's aggregate ID names.
func eventAggregateRef(event, id string) RecordKey {
	if aggregateMarkers[aggregateMarker{event, id}] {
		return RecordKey{Kind: aggregateExternal, ID: id}
	}
	return storedEventAggregateRef(event, id)
}

func storedEventAggregateRef(event, id string) RecordKey {
	// Triage uses the same event for a single issue and a batch marker.
	if event == "issue.suggestions_generated" && id == "issue_suggestions_batch" {
		return RecordKey{Kind: aggregateExternal, ID: id}
	}
	// A full discussion writer can publish an earlier embedded value
	// for an imported issue ID. Keep that ordering for the previous
	// values and realtime entity, and leave the event field unknown.
	if event == "issue.reaction_toggled" || event == "issue.link_created" {
		if field, _ := metadataAggregatePrefixField(id); field != "issues" {
			return RecordKey{ID: id}
		}
	}
	// A milestone keeps its comments under its own ID, inside its project.
	if strings.HasPrefix(event, "comment.") && strings.HasPrefix(id, "project_milestone_") {
		return RecordKey{ID: id}
	}
	// Imported connection IDs can also name an earlier embedded entity.
	// Keep that existing publication order for unrecognised IDs.
	if event == "integration.updated" && !strings.HasPrefix(id, "integration_") && !strings.HasPrefix(id, "chat_") {
		return RecordKey{ID: id}
	}
	if kind := aggregateEventKinds[event]; kind != "" && id != "" {
		return RecordKey{Kind: kind, ID: id}
	}
	return RecordKey{ID: id}
}

// typedEventAggregateRef keeps a typed reference and types an untyped one
// from its event.
func typedEventAggregateRef(event string, ref RecordKey) RecordKey {
	if ref.Kind != "" {
		return ref
	}
	return eventAggregateRef(event, ref.ID)
}

// aggregateRefField is the Bootstrap field of a reference kind and whether it
// is keyed (a slice of records with a string ID).
func aggregateRefField(kind string) (index int, keyed, ok bool) {
	if kind == aggregateExternal {
		return -1, false, true
	}
	index, field, found := metadataLogicalField(kind)
	if !found || field.Tag.Get("json") == "-" {
		return 0, false, false
	}
	switch field.Type.Kind() {
	case reflect.Slice:
		if elem := field.Type.Elem(); elem.Kind() == reflect.Struct {
			id, hasID := elem.FieldByName("ID")
			return index, true, hasID && len(id.Index) == 1 && id.Type.Kind() == reflect.String
		}
	case reflect.Map:
		// Records held under their parent's key.
		switch kind {
		case "comments", "activities", "projectUpdates", "initiativeUpdates":
			return index, false, true
		}
	}
	return 0, false, false
}

var errAggregateRefKind = errors.New("aggregate reference kind is not a record collection")

// metadataAggregateResolveRef resolves a reference in a logical image; an
// untyped one takes the legacy resolution.
func metadataAggregateResolveRef(ctx context.Context, image metadataAggregateImage, ref RecordKey) (metadataAggregateNode, error) {
	found, err := metadataAggregateResolveIn(ctx, image, ref, true)
	if check := aggregateRefChecker(); check != nil && err == nil && ref.Kind != "" && ref.ID != "" {
		checkLogicalAggregateRef(ctx, image, ref, found, *check)
	}
	return found, err
}

// metadataAggregateResolveIn looks for the reference in its collection: by
// key, or (byKey false, the check) with the legacy search limited to it.
func metadataAggregateResolveIn(ctx context.Context, image metadataAggregateImage, ref RecordKey, byKey bool) (metadataAggregateNode, error) {
	if ref.Kind == "" {
		return metadataAggregateResolve(ctx, image, ref.ID)
	}
	if err := validateMetadataRecordScope(image.Scope); err != nil {
		return nil, err
	}
	_, keyed, ok := aggregateRefField(ref.Kind)
	if !ok {
		return nil, fmt.Errorf("%w: %w %q", ErrMetadataRecordQuery, errAggregateRefKind, ref.Kind)
	}
	if ref.ID == "" {
		return nil, ctx.Err()
	}
	if ref.Kind == aggregateExternal {
		return nil, ctx.Err()
	}
	var found metadataAggregateNode
	err := image.visit(ctx, func(name string, node metadataAggregateNode) error {
		if name != ref.Kind {
			return nil
		}
		var err error
		if keyed && byKey {
			found, err = metadataAggregateRecordByKey(ctx, name, node, ref.ID)
		} else {
			found, err = metadataAggregateFind(ctx, node, ref.ID)
		}
		if err != nil {
			return err
		}
		return errMetadataAggregateStop
	})
	if errors.Is(err, errMetadataAggregateStop) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	return found, ctx.Err()
}

// metadataAggregateRecordByKey is the first record of a keyed collection
// node with the ID, as the collection's ordered walk would find it.
func metadataAggregateRecordByKey(ctx context.Context, field string, node metadataAggregateNode, id string) (metadataAggregateNode, error) {
	switch n := node.(type) {
	case metadataAggregateOverlayNode:
		if metadataRecordSelected(n.scope, n.field, id, false) {
			// A selected point replaces every stored occurrence; an
			// absent one is a tombstone.
			if value, ok := n.selectedRecord(id); ok {
				countAggregateRecords(1)
				return metadataAggregateNativeNode{value}, nil
			}
			return nil, ctx.Err()
		}
		return metadataAggregateRecordByKey(ctx, field, n.base, id)
	case metadataAggregateCompactCollection:
		found, err := metadataAggregateRecordByKey(ctx, field, n.base, id)
		if err != nil || found == nil {
			return nil, err
		}
		excluded := "Rows"
		if n.field == "migrationJobs" {
			excluded = "Bundle"
		}
		return metadataAggregateCompactNode{base: found, excluded: excluded}, nil
	case metadataAggregateNativeNode:
		value := n.value
		if value.Kind() != reflect.Slice {
			break
		}
		for i := 0; i < value.Len(); i++ {
			countAggregateRecords(1)
			if key, ok := metadataRecordValueKey(value.Index(i)); ok && key == id {
				return metadataAggregateNativeNode{value.Index(i)}, ctx.Err()
			}
		}
		return nil, ctx.Err()
	case metadataAggregateStoredNode:
		if ordinals, ok := residentRecordOrdinals(ctx, field, n.value); ok {
			// The resident image decoded this frame: it knows the
			// record's ordinal, so only that record is read.
			countAggregateRecords(1)
			if positions := ordinals[id]; len(positions) > 0 {
				return metadataLogicalChildAt(ctx, n.value, positions[0])
			}
			return nil, ctx.Err()
		}
		if documents := n.value.documentPointIndex(); documents != nil && field == "documents" {
			// The documents frame's ID index (document_point_index.go),
			// carried from frame to frame by the document writers.
			countAggregateRecords(1)
			if ordinals := documents.byID[id]; len(ordinals) > 0 {
				return metadataAggregateStoredNode{documents.rows[ordinals[0]].node}, ctx.Err()
			}
			return nil, ctx.Err()
		}
		if projects := n.value.documentProjectIndex(); projects != nil && n.value.typ == reflect.TypeFor[[]domain.Project]() {
			// Ordinals are kept in collection order.
			countAggregateRecords(1)
			if ordinals := projects.projects[id]; len(ordinals) > 0 {
				return metadataAggregateStoredNode{projects.rows[ordinals[0]].node}, ctx.Err()
			}
			return nil, ctx.Err()
		}
		index, indexed, err := metadataAggregateRecordIndexOf(ctx, n.value)
		if err != nil {
			return nil, err
		}
		if indexed {
			countAggregateRecords(1)
			if records := index.users[id]; len(records) > 0 {
				return metadataAggregateStoredNode{records[0].node}, ctx.Err()
			}
			return nil, ctx.Err()
		}
	}
	return metadataAggregateCollectionScan(ctx, node, id)
}

// metadataLogicalChildAt is the collection's record at ordinal (its child
// headers are walked, no record is read).
func metadataLogicalChildAt(ctx context.Context, collection metadataLogicalNode, ordinal int) (metadataAggregateNode, error) {
	var found metadataAggregateNode
	err := collection.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		if int(key.Int()) == ordinal {
			found = metadataAggregateStoredNode{child}
			return errMetadataAggregateStop
		}
		return nil
	})
	if errors.Is(err, errMetadataAggregateStop) {
		err = nil
	}
	return found, err
}

// metadataAggregateRecordIndexOf is a collection frame's ID index; building
// it reads every record's ID once per frame (counted).
func metadataAggregateRecordIndexOf(ctx context.Context, collection metadataLogicalNode) (metadataLogicalUserIndex, bool, error) {
	if collection.source != nil {
		if index, found := collection.source.userIndex(collection); found {
			return index, index.complete, nil
		}
	}
	index, ok, err := metadataAggregateUserIndexOf(ctx, collection)
	if err == nil && ok {
		records := 0
		for _, list := range index.users {
			records += len(list)
		}
		countAggregateRecords(records)
	}
	return index, ok, err
}

// metadataAggregateCollectionScan walks one collection's records in order
// and compares their IDs (a collection the index cannot hold).
func metadataAggregateCollectionScan(ctx context.Context, node metadataAggregateNode, id string) (metadataAggregateNode, error) {
	var found metadataAggregateNode
	err := metadataAggregateSparse(node).nodeChildren(ctx, func(_ reflect.Value, child metadataAggregateNode) error {
		path, ok := child.nodeType().FieldByName("ID")
		if !ok || path.Type.Kind() != reflect.String {
			return nil
		}
		countAggregateRecords(1)
		idNode, err := metadataAggregateIDNode(ctx, child, path.Index)
		if err != nil {
			return err
		}
		match, err := metadataAggregateStringEqual(ctx, idNode, id)
		if match {
			found = child
			return errMetadataAggregateStop
		}
		return err
	})
	if errors.Is(err, errMetadataAggregateStop) {
		err = nil
	}
	return found, err
}

// nativeAggregateEntityRef is nativeAggregateEntity for a reference: a typed
// one is looked up in its collection only.
func nativeAggregateEntityRef(data domain.Bootstrap, ref RecordKey) any {
	if ref.Kind == "" {
		return nativeAggregateEntity(data, ref.ID)
	}
	index, keyed, ok := aggregateRefField(ref.Kind)
	if !ok || ref.ID == "" {
		return nil
	}
	var entity any
	if index < 0 {
		// aggregateExternal
	} else if field := reflect.ValueOf(&data).Elem().Field(index); keyed {
		for i := 0; i < field.Len(); i++ {
			countAggregateRecords(1)
			if key, ok := metadataRecordValueKey(field.Index(i)); ok && key == ref.ID {
				entity = field.Index(i).Interface()
				break
			}
		}
	} else {
		entity = findAggregateValue(field, ref.ID)
	}
	entity = nativeAggregateEntityOutput(entity)
	if check := aggregateRefChecker(); check != nil {
		checkAggregateRef(ref, func() (any, any, any) {
			var within any
			if index >= 0 {
				within = nativeAggregateEntityOutput(findAggregateValue(reflect.ValueOf(&data).Elem().Field(index), ref.ID))
			}
			return realtimeJSONValue(entity), realtimeJSONValue(nativeAggregateEntity(data, ref.ID)), realtimeJSONValue(within)
		}, *check)
	}
	return entity
}

// nativeAggregateEntityOutput applies nativeAggregateEntity's output rules
// to the one record found.
func nativeAggregateEntityOutput(entity any) any {
	switch value := entity.(type) {
	case domain.Project:
		OmitProjectProgress(&value)
		return value
	case domain.ImportJob:
		value.Rows = nil
		return value
	case domain.MigrationJob:
		value.Bundle = nil
		return value
	}
	return entity
}

// aggregateRefCheck, while set (tests), compares every typed resolution
// with the legacy resolution of its ID and reports each difference.
var aggregateRefCheck atomic.Pointer[func(string)]

func aggregateRefChecker() *func(string) {
	if !testing.Testing() {
		return nil
	}
	return aggregateRefCheck.Load()
}

// Only the test differential runs the legacy lookup alongside the writer.
// Keep those extra reads visible separately, without changing the spool's
// monotonic counters. Like CountMetadataReadsForTesting, these process-wide
// measurements require an isolated workload.
var aggregateCheckSpoolReads, aggregateCheckSpoolBytes atomic.Int64

func AggregateCheckSpoolReadsForTesting() int64 {
	if !testing.Testing() {
		return 0
	}
	return aggregateCheckSpoolReads.Load()
}

func AggregateCheckSpoolBytesForTesting() int64 {
	if !testing.Testing() {
		return 0
	}
	return aggregateCheckSpoolBytes.Load()
}

// CheckAggregateRefsForTesting compares typed aggregate resolutions with the
// legacy resolution until stop is called; report receives each difference.
// A nested check replaces the running one until it stops. report receives
// "" for each comparison that matched. A nil report pauses the comparison
// itself, including the legacy lookup and publication.
func CheckAggregateRefsForTesting(report func(string)) (stop func()) {
	if !testing.Testing() {
		return func() {}
	}
	var check *func(string)
	if report != nil {
		check = &report
	}
	previous := aggregateRefCheck.Swap(check)
	return func() { aggregateRefCheck.Store(previous) }
}

// AggregateRefFixedPrefix marks a reported difference that typing fixes: the
// legacy search found a value outside the reference's collection, and the
// typed value is the legacy search's result within it.
const AggregateRefFixedPrefix = "fixed: "

// CollectAggregateRefDiffsForTesting checks typed resolutions until finish,
// which prints the differences and the fixed values (once each) to out and
// returns 1 when a difference other than a fixed one was found.
func CollectAggregateRefDiffsForTesting() (finish func(out io.Writer) int) {
	if !testing.Testing() {
		return func(io.Writer) int { return 0 }
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	stop := CheckAggregateRefsForTesting(func(diff string) {
		if diff != "" {
			mu.Lock()
			seen[diff] = true
			mu.Unlock()
		}
	})
	return func(out io.Writer) int {
		stop()
		mu.Lock()
		defer mu.Unlock()
		var fixed, diffs []string
		for diff := range seen {
			if rest, ok := strings.CutPrefix(diff, AggregateRefFixedPrefix); ok {
				fixed = append(fixed, rest)
			} else {
				diffs = append(diffs, diff)
			}
		}
		slices.Sort(fixed)
		slices.Sort(diffs)
		if len(fixed) > 0 {
			fmt.Fprintln(out, "typed aggregate resolutions that fix the legacy resolution (it found a value outside the record's collection):")
			for _, diff := range fixed {
				fmt.Fprintln(out, "  "+diff)
			}
		}
		if len(diffs) == 0 {
			return 0
		}
		fmt.Fprintln(out, "typed aggregate resolutions differ from the legacy resolution:")
		for _, diff := range diffs {
			fmt.Fprintln(out, "  "+diff)
		}
		return 1
	}
}

// checkAggregateRef runs values (typed, legacy and legacy-within-the-kind
// values) without counting their work. A typed value that differs from the
// legacy one is a difference unless it is the legacy search's result within
// the reference's collection: the legacy search then found an unrelated
// value elsewhere (an embedded copy with the ID, or another collection's
// record), which typing fixes. An external reference has no collection.
func checkAggregateRef(ref RecordKey, values func() (any, any, any), report func(string)) {
	reads, searches := aggregateRecordReads.Load(), aggregateImageSearches.Load()
	calls, bytes := metadataLogicalSpoolReadCalls.Load(), metadataLogicalSpoolReadBytes.Load()
	typed, legacy, within := values()
	aggregateCheckSpoolReads.Add(metadataLogicalSpoolReadCalls.Load() - calls)
	aggregateCheckSpoolBytes.Add(metadataLogicalSpoolReadBytes.Load() - bytes)
	aggregateRecordReads.Store(reads)
	aggregateImageSearches.Store(searches)
	switch {
	case reflect.DeepEqual(typed, legacy):
		report("")
	case ref.Kind != aggregateExternal && reflect.DeepEqual(typed, within):
		report(fmt.Sprintf("%saggregate %s/%s: typed %s, legacy %s", AggregateRefFixedPrefix, ref.Kind, ref.ID, aggregateRefCheckSummary(typed), aggregateRefCheckSummary(legacy)))
	default:
		report(fmt.Sprintf("aggregate %s/%s: typed %s, legacy %s, legacy within %s", ref.Kind, ref.ID,
			aggregateRefCheckSummary(typed), aggregateRefCheckSummary(legacy), aggregateRefCheckSummary(within)))
	}
}

func checkLogicalAggregateRef(ctx context.Context, image metadataAggregateImage, ref RecordKey, found metadataAggregateNode, report func(string)) {
	// A request cancelled between the two readings is no difference.
	ctx = context.WithoutCancel(ctx)
	value := func(node metadataAggregateNode, err error) any {
		if err == nil {
			var json any
			if json, err = metadataAggregateJSONNode(ctx, node, metadataWorkBytes()); err == nil {
				return json
			}
		}
		return "error: " + err.Error()
	}
	checkAggregateRef(ref, func() (any, any, any) {
		return value(found, nil), value(metadataAggregateResolve(ctx, image, ref.ID)), value(metadataAggregateResolveIn(ctx, image, ref, false))
	}, report)
}

func aggregateRefCheckSummary(value any) string {
	switch value := value.(type) {
	case nil:
		return "absent"
	case [2]string:
		return fmt.Sprintf("previous %.300s realtime %.300s", value[0], value[1])
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		if len(keys) > 8 {
			keys = append(keys[:8], "...")
		}
		return fmt.Sprintf("{%s} id=%v", strings.Join(keys, ","), value["id"])
	}
	raw, _ := json.Marshal(value)
	if len(raw) > 200 {
		raw = append(raw[:200], "..."...)
	}
	return string(raw)
}

func aggregateJSONValueRef(data domain.Bootstrap, ref RecordKey) any {
	return realtimeJSONValue(nativeAggregateEntityRef(data, ref))
}
