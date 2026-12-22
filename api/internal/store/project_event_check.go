package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"

	"flow/api/internal/domain"
)

const ProjectEventProofBytes = 64 << 10

// ProjectEventCurrent binds an event to one live journal entry. For a new
// proof, also compare the complete source to the canonical row. A nil value
// checks only the version already proved by that comparison. Neither path
// authenticates the viewer.
func (s *SQLiteStore) ProjectEventCurrent(ctx context.Context, workspace, workspaceID, epoch, id, version string, expected []byte) (bool, error) {
	return s.checkProjectEvent(ctx, workspace, workspaceID, epoch, id, version, expected, nil, nil)
}

// ReadProjectEvent returns a bounded canonical project only when the complete
// row and its record fence agree in one live snapshot. The caller must still
// apply viewer-specific projection and validate immediately before delivery.
func (s *SQLiteStore) ReadProjectEvent(ctx context.Context, workspace, workspaceID, epoch, id, version string) (domain.Project, bool, error) {
	var p domain.Project
	ok, err := s.checkProjectEvent(ctx, workspace, workspaceID, epoch, id, version, nil, &p, nil)
	if !ok || len(p.DependencyIDs) != 0 {
		return domain.Project{}, false, err
	}
	return p, true, nil
}

func (s *SQLiteStore) checkProjectEvent(ctx context.Context, workspace, workspaceID, epoch, id, version string, expected []byte, target *domain.Project, refs []ProjectEventDependency) (bool, error) {
	return s.readProjectEventProof(ctx, workspace, workspaceID, epoch, id, version, expected, target, refs, nil)
}

// ProveLiveProject compares an installed project with a versioned SQL image.
// It returns a token for the final delivery check, including the directory
// version if the displayed users came from a separate table.
func (s *SQLiteStore) ProveLiveProject(ctx context.Context, workspace, workspaceID, epoch, id, version string, expected []byte) (string, error) {
	if version == "" || len(expected) == 0 {
		return "", nil
	}
	var proof string
	ok, err := s.readProjectEventProof(ctx, workspace, workspaceID, epoch, id, version, expected, nil, nil, &proof)
	if !ok {
		return "", err
	}
	return proof, err
}

// Only a new live image may capture its version from the row being decoded.
// Rechecks and replay always require a specific version.
func (s *SQLiteStore) readProjectEventProof(ctx context.Context, workspace, workspaceID, epoch, id, version string, expected []byte, target *domain.Project, refs []ProjectEventDependency, capture *string) (bool, error) {
	fresh := capture != nil && target != nil
	if fresh && version != "" || !fresh && version == "" || capture != nil && (len(refs) != 0 || fresh != (expected == nil)) {
		return false, nil
	}
	if !s.RealtimeEpochsReady() || workspace == "" || workspaceID == "" || epoch == "" || id == "" || !validMetadataKey(RecordKey{"projects", id}) {
		return false, nil
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return false, err
	}
	coverage, args := recordJournalCoverageSQL(s.db, workspace)
	var liveKey, liveID, generation string
	var policy, revision int64
	var gaps int
	var raw []byte
	fields := []any{&liveKey, &liveID, &generation, &policy, &revision, &gaps}
	var body, join string
	var phase int
	split := s.db.projectSplitReads.Load()
	if expected != nil || target != nil {
		if expected != nil && (len(expected) == 0 || len(expected) > ProjectEventProofBytes) {
			return false, nil
		}
		admitted, release, err := s.admitMetadataWork(ctx, 4*ProjectEventProofBytes)
		if err != nil {
			return false, err
		}
		defer release()
		ctx = admitted
		body = ",CASE WHEN " + metadataByteLength(s.dialect, "p.data") + "<=? THEN p.data END"
		args = append(args, ProjectEventProofBytes)
		fields = append(fields, &raw)
		if split {
			body += ",COALESCE((SELECT phase FROM project_split_state WHERE workspace_id=w.workspace_id),0)"
			fields = append(fields, &phase)
		}
		join = " JOIN workspace_metadata_records p ON " + s.metadataRecordKeyEquals("p.workspace_key", "w.workspace_key") + " AND " + s.metadataRecordKeyEquals("p.field", "v.field") + " AND " + s.metadataRecordKeyEquals("p.record_key", "v.record_key")
	}
	q := "SELECT w.workspace_key,w.workspace_id,m.generation,COALESCE(a.epoch,0),v.version," + coverage + body +
		" FROM workspace_states w CROSS JOIN record_journal_mode m LEFT JOIN workspace_authz_epochs a ON a.workspace_id=" + recordJournalIdentity(s.db, "w.workspace_id") +
		" JOIN record_versions v ON v.workspace_key=" + recordJournalIdentity(s.db, "w.workspace_key") + join +
		" WHERE w.workspace_key=? AND m.id=1 AND m.enabled=1 AND " + s.metadataRecordKeyEquals("v.field", "'projects'") + " AND " + s.metadataRecordKeyEquals("v.record_key", "?") + " AND v.deleted=0"
	extra, args := s.projectDependencyPredicates(refs, append(args, workspace, id))
	var reader metadataRowReader = s.db
	var tx *sqlTx
	if body != "" && split {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return false, err
		}
		defer func() {
			if tx != nil {
				tx.Rollback()
			}
		}()
		reader = tx
	}
	if body == "" {
		root, users, valid := projectEventFence(version)
		if !valid {
			return false, nil
		}
		if users > 0 {
			version = root
			extra += " AND EXISTS(SELECT 1 FROM metadata_field_versions u WHERE u.workspace_key=w.workspace_key AND u.field='users' AND u.version=?)"
			args = append(args, users)
		}
		// Only the final version check is a standalone short read. Keep
		// the epoch, coverage and all referenced versions in one statement.
		ctx = s.db.withCriticalReads(ctx)
	}
	err = reader.QueryRowContext(ctx, q+extra, args...).Scan(fields...)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if capture != nil && gaps != 0 {
		return false, ErrRecordJournalCoverage
	}
	if gaps != 0 || liveKey != workspace || liveID != workspaceID || generation == "" || generation+":"+strconv.FormatInt(policy, 10) != epoch {
		return false, nil
	}
	current := strconv.FormatInt(revision, 10)
	if !fresh && current != version {
		return false, nil
	}
	if tx != nil && len(raw) > 0 {
		var users int64
		raw, users, err = s.expandEventProject(ctx, tx, workspace, id, raw, phase, capture != nil)
		if err != nil {
			return false, err
		}
		if users > 0 {
			current += "@users=" + strconv.FormatInt(users, 10)
		}
		err = tx.Rollback()
		tx = nil
		if err != nil {
			return false, err
		}
	}
	if target == nil {
		if expected == nil {
			return true, nil
		}
		same, err := s.projectEventJSONEqual(ctx, raw, expected)
		if same && capture != nil {
			*capture = current
		}
		return same, err
	}
	if len(raw) == 0 || len(raw) > ProjectEventProofBytes {
		return false, nil
	}
	ok, err := s.decodeProjectEvent(ctx, raw, id, target)
	if ok && capture != nil {
		*capture = current
	}
	return ok, err
}

func (s *SQLiteStore) decodeProjectEvent(ctx context.Context, raw []byte, id string, target *domain.Project) (bool, error) {
	cost, err := resourceWindowTypedJSONWork(ctx, raw, reflect.TypeFor[domain.Project]())
	if err != nil {
		return false, err
	}
	if cost > (2<<20)/3 {
		return false, nil
	}
	decode, release, err := s.tryAdmitAdditionalMetadataWork(ctx, int(cost)*3+1)
	if err != nil {
		return false, err
	}
	defer release()
	var item domain.Project
	if err := json.Unmarshal(raw, &item); err != nil {
		return false, err
	}
	if item.ID != id || item.DescriptionOmitted || item.ProgressHistoryCompact {
		return false, nil
	}
	n, err := MetadataJSONEncodingWork(decode, item)
	if err != nil {
		return false, err
	}
	if n > 2<<20 {
		return false, nil
	}
	encode, end, err := s.tryAdmitAdditionalMetadataWork(decode, n)
	if err != nil {
		return false, err
	}
	defer end()
	encoded, err := json.Marshal(item)
	if err != nil {
		return false, err
	}
	same, err := s.projectEventJSONEqual(encode, raw, encoded)
	if err != nil || !same {
		return false, err
	}
	*target = item
	return true, nil
}
