package store

import (
	"bytes"
	"context"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// A journal sequence is not a metadata revision. Only transactions with a
// proven metadata write count towards the revision difference. External
// events may intervene, but never inside one of those transactions.
type documentMixedWindow struct {
	versions map[RecordKey]int64
	linked   map[string]string // project -> document changed in the same transaction
	metadata int64
}

func (w *documentMixedWindow) accept(before *coldPublishState, entry projectJournalEntry) bool {
	if entry.EventOnly {
		return len(entry.Records) == 0 && len(entry.Invalidations) == 1 && entry.Invalidations[0] == "workspace"
	}
	if len(entry.Invalidations) != 0 || len(entry.Records) == 0 {
		return false
	}
	var project, document string
	external := false
	for _, d := range entry.Records {
		k := d.Key
		version, err := strconv.ParseInt(d.Version, 10, 64)
		if err != nil || version <= 0 || d.Deleted || k.ID == "" || !validMetadataKey(k) {
			return false
		}
		switch k.Kind {
		// Field history is an independent content row written with the
		// issue. No metadata normalizer reads it.
		case "issues", issueFieldHistoryKind, "comments", "activities", "notifications", "notificationDeliveries":
			external = true
			continue
		case "projects":
			if project != "" {
				return false
			}
			project = k.ID
		case "documents":
			if document != "" {
				return false
			}
			document = k.ID
		default:
			return false
		}
		// Unknown content kinds retain their kind but their ID is a JSON
		// pair. They must never count as a metadata transaction. Refuse
		// lossy key conversions (JSON replaces invalid UTF-8 with U+FFFD).
		if k.ID[0] == '[' || !utf8.ValidString(k.ID) || strings.ContainsRune(k.ID, utf8.RuneError) {
			return false
		}
		start := before.records[k.Kind][k.ID]
		if start.physical || start.version <= 0 {
			return false
		}
		last := w.versions[k]
		if last == 0 {
			last = start.version
		}
		if version != last+1 {
			return false
		}
		w.versions[k] = version
	}
	// A metadata row named "comments" and a content row have the same
	// public kind. A transaction containing both a proven metadata write
	// and such a row has only one counter increment, so cannot be split.
	if external {
		return project == "" && document == ""
	}
	if project != "" && document != "" {
		if prior := w.linked[project]; prior != "" && prior != document {
			return false
		}
		w.linked[project] = document
	}
	w.metadata++
	return true
}

// A title edit can also update an existing project resource. Check every
// other field, including membership, order and reverse links. A new link
// must not become invisible to the document callback.
func mixedResourceTitles(before, after []domain.ProjectResource, document string) bool {
	if document == "" || len(before) != len(after) || (before == nil) != (after == nil) {
		return false
	}
	changed := false
	for i, r := range before {
		if r.Title != after[i].Title {
			if changed || r.Type != "document" || r.ID != document {
				return false
			}
			r.Title = after[i].Title
			changed = true
		}
		if !reflect.DeepEqual(r, after[i]) {
			return false
		}
	}
	return changed
}

// Compare bytes, matching stageCanonicalHeaders, not the connection's
// collation. The exact baseline rejects duplicate physical keys. Also
// reject a different physical key whose embedded ID won the logical index.
func mixedDocumentOrdinal(records map[string]coldPublishRecord, key string, ordinal int) bool {
	before, ok := records[key]
	if !ok || before.physical {
		return false
	}
	rank := 0
	for id, record := range records {
		if record.order < before.order || record.order == before.order && id < key {
			rank++
		}
	}
	return rank == ordinal
}

// Recover only a small inline document at its original canonical ordinal.
// All aliases, inherited permissions, relations and body fields must match.
// A replacement is private to this editor until ordinary commit validation.
func (base *coldPublishBase) mixedDocumentFields(ctx context.Context, tx *sqlTx, retained *ResourceRead, index *documentPointIndex, key RecordKey, version int64) (int, map[string]reflect.Value) {
	before := base.state.records["documents"][key.ID]
	if index == nil || len(index.rows) != len(base.state.records["documents"]) || len(index.byID[key.ID]) != 1 || !coldPublishPatchShape("documents", base.source, base.state) {
		return 0, nil
	}
	ordinal := index.byID[key.ID][0]
	if !mixedDocumentOrdinal(base.state.records["documents"], key.ID, ordinal) {
		return 0, nil
	}

	const limit = 256 << 10
	work := &ResourceRead{store: retained.store}
	defer work.Close()
	if work.reserve(ctx, 2*limit) != nil {
		return 0, nil
	}
	predicate := retained.store.metadataRecordKeyEquals("r.record_key", "?")
	physical := "0"
	args := []any{limit, base.workspace, key.ID}
	if tx.dialect == "sqlite" {
		predicate = "r.record_key IN (?,?)"
		physical = "CASE WHEN typeof(r.record_key)='text' AND typeof(v.record_key)='text' THEN 0 ELSE 1 END"
		args = append(args, []byte(key.ID))
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.workspace_key,r.field,r.record_key,v.workspace_key,v.field,v.record_key,`+physical+`,r.collection_order,v.version,CASE WHEN `+metadataByteLength(tx.dialect, "r.data")+`<=? THEN r.data END
 FROM workspace_metadata_records r LEFT JOIN record_versions v ON v.workspace_key=r.workspace_key AND v.field=r.field AND v.record_key=r.record_key AND v.deleted=0
 WHERE r.workspace_key=? AND r.field='documents' AND `+predicate, args...)
	if err != nil {
		return 0, nil
	}
	defer rows.Close()
	var order, current int64
	var workspace, versionWorkspace string
	var recordKey, versionKey RecordKey
	var nonText int
	var raw []byte
	if !rows.Next() || rows.Scan(&workspace, &recordKey.Kind, &recordKey.ID, &versionWorkspace, &versionKey.Kind, &versionKey.ID, &nonText, &order, &current, &raw) != nil || rows.Next() || rows.Err() != nil ||
		workspace != base.workspace || versionWorkspace != workspace || recordKey != key || versionKey != key || nonText != 0 || order != before.order || current != version ||
		len(raw) == 0 || bytes.Contains(raw, offloadMarkerBytes) || bytes.Contains(raw, documentMarkerBytes) || isPackedDocumentRecord(key.Kind, raw) {
		return 0, nil
	}
	cost, err := metadataAggregatePayloadJSONWork(ctx, raw)
	if err != nil || work.reserve(ctx, cost) != nil {
		return 0, nil
	}
	value, err := decodeColdPublishRow(raw, reflect.TypeFor[domain.Document]())
	if err != nil {
		return 0, nil
	}
	doc := value.Interface().(domain.Document)
	if doc.ID != key.ID || doc.ContentOmitted || doc.CreatedAt.IsZero() {
		return 0, nil
	}
	normalizeDocumentPermissions(&doc)
	prior, err := cycleScheduleNativeValue(ctx, work, index.rows[ordinal].node)
	if err != nil {
		return 0, nil
	}
	old := prior.Interface().(domain.Document)
	if doc.Version < old.Version {
		return 0, nil
	}
	old.Title, old.UpdatedAt, old.UpdatedBy, old.Version = doc.Title, doc.UpdatedAt, doc.UpdatedBy, doc.Version
	if !reflect.DeepEqual(doc, old) {
		return 0, nil
	}
	keep := boundedDiscussionAttempt{owner: retained}
	if retained.reserve(ctx, uint64(len(doc.Title))+256) != nil || doc.UpdatedBy != nil && keep.reserveValue(ctx, doc.UpdatedBy) != nil {
		return 0, nil
	}
	return ordinal, map[string]reflect.Value{"Title": reflect.ValueOf(doc.Title), "UpdatedAt": reflect.ValueOf(doc.UpdatedAt), "UpdatedBy": reflect.ValueOf(doc.UpdatedBy), "Version": reflect.ValueOf(doc.Version)}
}

func documentSourceResult(ctx context.Context, result string) *metadataLogicalSource {
	if trace := mutationTraceFrom(ctx); trace != nil {
		trace.mu.Lock()
		trace.attrs = append(trace.attrs, "save_source_skip", result)
		trace.mu.Unlock()
	}
	return nil
}
