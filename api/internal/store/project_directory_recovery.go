package store

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

// recoverStoredProjects supplies only the projects field to raw directory
// recovery. Policy and every other field still come from the same SQL read.
// A normalized publication is usable only if its project display fields
// survived normalization unchanged. The viewer projection replaces counts.
func (r *ResourceRead) recoverStoredProjects(ctx context.Context, tx *sqlTx, workspace string, stamp copyStamp, fields []string) (bool, error) {
	s := r.store
	if coldIncrementalDisabled.Load() || s.metadataResidency == nil || !s.metadataResidency.requireCoverage || !s.RecordJournalReady() {
		return false, nil
	}
	known, ok := knownColdPublication(coldLabelCacheKey{s.metadataResidency, workspace})
	if !ok {
		return false, nil
	}
	defer known.source.Release()
	before := known.state
	if before == nil || !known.source.rawProjectDirectory || known.source.behind.Load() || known.source.Stamp() != before.stamp ||
		before.stamp.revision < 0 || before.stamp.revision >= stamp.revision || stamp.workspaceID == "" || before.stamp.workspaceID != stamp.workspaceID ||
		before.generation == "" || !coldPublishPatchShape("projects", known.source, before) {
		return false, nil
	}
	current, err := readMetadataStampWithCoverage(ctx, tx, workspace)
	if errors.Is(err, ErrRecordJournalCoverage) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current != stamp {
		return false, nil
	}
	node, done, err := r.storedProjectField(ctx, tx, workspace, stamp, known)
	if errors.Is(err, errColdPublishInexact) || errors.Is(err, ErrMetadataWorkBudget) || errors.Is(err, errMetadataWorkContended) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer done()
	return true, r.readDirectorySource(ctx, tx, workspace, fields, false, map[string]metadataLogicalNode{"projects": node})
}

// Keep the comparison's keys, order and frame offsets under a temporary
// allowance. The changed bodies use the same per-record admission as a full
// recovery. The returned field stays live until the caller has shared it.
func (r *ResourceRead) storedProjectField(ctx context.Context, tx *sqlTx, workspace string, stamp copyStamp, known coldPublishKnown) (metadataLogicalNode, func(), error) {
	s := r.store
	var empty metadataLogicalNode
	var repair bool
	var rootBytes, rows, keyBytes int64
	if err := tx.QueryRowContext(ctx, `SELECT (`+s.recordJournalWorkspaceMarkersSQL()+`),`+r.byteLength("w.data")+`,
		p.row_count,p.key_bytes FROM workspace_states w CROSS JOIN
		(SELECT COUNT(*) AS row_count,COALESCE(SUM(`+r.byteLength("record_key")+`),0) AS key_bytes
		 FROM workspace_metadata_records WHERE workspace_key=? AND field='projects') p
		WHERE w.workspace_key=?`, workspace, workspace).Scan(&repair, &rootBytes, &rows, &keyBytes); err != nil {
		return empty, nil, err
	}
	before := known.state
	if repair || rootBytes > coldPublishRootBytes || rows == 0 || rows > int64(metadataWorkBytes())/1024 || keyBytes > int64(metadataWorkBytes()) {
		return empty, nil, coldPublishInexact("project directory coverage or size")
	}
	release, err := r.retain(ctx, uint64(rootBytes)*8+uint64(keyBytes)*4+uint64(rows+int64(len(before.records["projects"])))*1024)
	if err != nil {
		return empty, nil, err
	}
	defer release()
	after, err := s.readColdPublishInputs(ctx, tx, workspace, stamp, nil, true)
	if err != nil {
		return empty, nil, err
	}
	if after.generation != before.generation || after.manifestRows != before.manifestRows || !coldPublishPatchShape("projects", known.source, after) {
		return empty, nil, coldPublishInexact("project directory generation or shape")
	}
	old, next := before.records["projects"], after.records["projects"]
	if int64(len(next)) != rows {
		return empty, nil, coldPublishInexact("project row count")
	}
	var keys []string
	for id, record := range next {
		if record.version <= 0 {
			return empty, nil, coldPublishInexact("missing project version")
		}
		prior, found := old[id]
		if found && (prior.version <= 0 || prior.version > record.version) {
			return empty, nil, coldPublishInexact("project version history")
		}
		if !found || prior != record {
			keys = append(keys, id)
			// Bound point reads. Larger changes use the paged reader.
			if len(keys) > metadataRecoveryPageRows {
				return empty, nil, coldPublishInexact("project directory change count")
			}
		}
	}
	index, _, _ := metadataLogicalField("projects")
	node := known.source.fields[index]
	if len(keys) == 0 && len(old) == len(next) {
		return node, func() {}, nil
	}
	// Use the publication patcher's byte order, key checks and frame copy.
	// Its normalizer is deliberately absent from this path.
	plan := &coldPublishPlan{
		before: map[string][]string{"projects": coldPublishRecoveryOrder(old, false)},
		order:  map[string][]string{"projects": coldPublishRecoveryOrder(next, false)},
		keys:   map[string][]string{"projects": keys},
	}
	ctx = metadataLogicalSourceScratchContext(ctx, known.source)
	b, err := newMetadataLogicalBuilderIn(ctx, known.source.spoolGroup())
	if err != nil {
		return empty, nil, err
	}
	b.storage.types, b.storage.times = slices.Clone(node.source.types), slices.Clone(node.source.times)
	if err := b.inheritLocations(node.source); err != nil {
		b.Close()
		return empty, nil, err
	}
	recovery := &metadataLogicalRecovery{ctx: ctx, store: s, tx: tx, workspace: workspace}
	defer recovery.releaseWork()
	plan.rawProject = func(id string) (reflect.Value, error) {
		row := metadataRecoveryRow{key: metadataRecoveryRowKey{id: id, blob: next[id].physical}}
		where, _, length, _, _ := recovery.canonicalColumns()
		args := append(recovery.canonicalArgs("projects"), row.key.sqlValue(s.dialect))
		if err := tx.QueryRowContext(ctx, "SELECT "+length+" FROM workspace_metadata_records WHERE "+where+" AND record_key=?", args...).Scan(&row.size); err != nil {
			return reflect.Value{}, err
		}
		value := reflect.New(reflect.TypeFor[domain.Project]()).Elem()
		err := recovery.visitCanonicalRow("projects", row, func(_ string, raw []byte) error {
			return recovery.decodeBytes(ctx, raw, value, func() error { return nil })
		}, nil)
		return value, err
	}
	if err := s.patchColdPublicationField(ctx, b, "projects", node, plan, nil); err != nil {
		b.Close()
		return empty, nil, err
	}
	if err := b.storage.settle(); err != nil {
		b.Close()
		return empty, nil, err
	}
	return b.source.fields[index], b.Close, nil
}
