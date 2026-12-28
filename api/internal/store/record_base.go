package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"flow/api/internal/domain"
)

// ErrConcurrentWrite reports that a full-workspace mutation would overwrite
// or delete a record another server changed after the mutation loaded it.
// The store retries such a mutation on fresh records before returning it.
var ErrConcurrentWrite = errors.New("this change conflicts with a change made at the same time; try again")

// fullMutationAttempts bounds how often a write reruns after a concurrent
// record change (a full-workspace mutation, an issue or metadata write whose
// merge conflicted); the last conflict is returned as ErrConcurrentWrite.
const fullMutationAttempts = 5

// A full-workspace mutation (mutateFull) loads every issue and content
// record outside its write transaction, runs the callback and then replaces
// the collections. Standalone record transactions (issue creation, scoped
// issue and comment writes, agent replies) commit on other servers without
// the workspace lock in that window. recordBase remembers what the mutation
// loaded so the replace can tell its own changes from theirs:
//
//   - a row it did not load was committed meanwhile and is kept;
//   - a row it loaded that changed or disappeared meanwhile is left as the
//     other server wrote it when the callback did not change that record,
//     and is a conflict (ErrConcurrentWrite) when it did;
//   - a row it loaded and the callback removed is deleted only while it is
//     still as loaded.
type recordBase struct {
	// issues is nil when the issues were not loaded from their records.
	issues      map[string]recordFingerprint
	lastNumber  int
	checkNumber bool
	checkCycles bool
	// Only the ordinary full loader can certify the reference refresh.
	checkReferences, resolvedIssues bool
	// content holds the loaded records by kind; a kind missing from it was
	// not loaded from records.
	content map[string]map[contentRecordKey]recordFingerprint
	// progressProjects names the projects whose progress the mutation
	// changes. Their progress is computed inside the write transaction, after
	// their rows are locked, from the issue rows as committed (see
	// persistWorkspaceTx): the issues loaded before it may lack another
	// server's issue write.
	progressProjects []string
	// A private team patch loads its issues only after the metadata locks.
	privateTeam      string
	privateIssueKeys []string
}

// recordFingerprint hashes a record as stored when loaded and as the
// callback received it (encoded the way the replace encodes it).
type recordFingerprint struct{ stored, loaded [32]byte }

type contentRecordKey struct{ resource, id string }

func newRecordBase() *recordBase {
	return &recordBase{content: map[string]map[contentRecordKey]recordFingerprint{}}
}

func (base *recordBase) contentKind(kind string) map[contentRecordKey]recordFingerprint {
	if base == nil {
		return nil
	}
	return base.content[kind]
}

func (base *recordBase) issueRecords() map[string]recordFingerprint {
	if base == nil {
		return nil
	}
	return base.issues
}

// fingerprintLoaded records how each loaded record reads in data, the
// snapshot the callback is about to receive.
func (base *recordBase) fingerprintLoaded(data domain.Bootstrap) error {
	for _, issue := range data.Issues {
		fingerprint, ok := base.issues[issue.ID]
		if !ok {
			continue
		}
		values, err := issueRecordValues("", issue)
		if err != nil {
			return err
		}
		fingerprint.loaded = sha256.Sum256(values[len(values)-1].([]byte))
		base.issues[issue.ID] = fingerprint
	}
	if err := fingerprintContent(base.content["activity"], data.Activities); err != nil {
		return err
	}
	if err := fingerprintContent(base.content["comment"], data.Comments); err != nil {
		return err
	}
	if err := fingerprintContent(base.content["notification"], notificationRecords(data.Notifications)); err != nil {
		return err
	}
	return fingerprintContent(base.content["delivery"], map[string][]domain.NotificationDelivery{"": data.NotificationDeliveries})
}

func fingerprintContent[T any](records map[contentRecordKey]recordFingerprint, items map[string][]T) error {
	if records == nil {
		return nil
	}
	for resource, values := range items {
		for _, value := range values {
			id, hash, err := contentRecordHash(value)
			if err != nil {
				return err
			}
			key := contentRecordKey{resource, id}
			if fingerprint, ok := records[key]; ok {
				fingerprint.loaded = hash
				records[key] = fingerprint
			}
		}
	}
	return nil
}

// contentRecordHash is a content record's id and the hash of the payload
// syncContentRecords would write for it.
func contentRecordHash[T any](value T) (string, [32]byte, error) {
	raw, err := marshalMetadataJSON(value)
	if err != nil {
		return "", [32]byte{}, err
	}
	var identity struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &identity); err != nil {
		return "", [32]byte{}, err
	}
	return identity.ID, sha256.Sum256(raw), nil
}

// readIssueRecordsWithBase reads the workspace's issues like
// readIssueRecords and remembers each stored payload's hash in base.
func (s *SQLiteStore) readIssueRecordsWithBase(ctx context.Context, workspace string, base *recordBase) ([]domain.Issue, error) {
	// The counter and the collection must come from one statement, even
	// when the last issue was deleted and the sequence is still ahead.
	rows, err := s.db.QueryContext(ctx, `SELECT i.id,i.data,n.last_number
		FROM (SELECT COALESCE(MAX(last_number),0) AS last_number FROM issue_number_sequences WHERE workspace_key=?) n
		LEFT JOIN issue_records i ON i.workspace_key=? ORDER BY i.collection_order,i.id`, workspace, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	issues := []domain.Issue{}
	fingerprints := map[string]recordFingerprint{}
	for rows.Next() {
		var id sql.NullString
		var raw []byte
		if err := rows.Scan(&id, &raw, &base.lastNumber); err != nil {
			return nil, err
		}
		if !id.Valid {
			continue
		}
		var issue domain.Issue
		if err := json.Unmarshal(raw, &issue); err != nil {
			return nil, err
		}
		normalizeIssueRecord(&issue)
		// The stored encoder removes NUL. Only use reference IDs that
		// survive that encoding exactly.
		if base.checkReferences && (id.String != issue.ID || strings.ContainsRune(issue.Team.ID, 0) ||
			strings.ContainsRune(issue.State.ID, 0) || strings.ContainsRune(issue.State.Type, 0) ||
			strings.ContainsRune(issue.Creator.ID, 0) || issue.Project != nil && strings.ContainsRune(issue.Project.ID, 0)) {
			base.checkReferences = false
		}
		issues = append(issues, issue)
		fingerprints[id.String] = recordFingerprint{stored: sha256.Sum256(raw)}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	base.issues = fingerprints
	return issues, nil
}

// The literal hydrator and bounded image must encounter malformed rows in the
// same order. MySQL can read through content_resource_order_idx because both
// hydrators group the results by resource.
func contentRecordHydrationOrder(dialect string) string {
	if dialect == "mysql" {
		return "resource_id,created_at,id"
	}
	return "created_at,id"
}

// readContentRecordsWithBase reads one kind like readContentRecords and
// remembers each stored payload's hash in base.
func readContentRecordsWithBase[T any](ctx context.Context, s *SQLiteStore, workspace, kind string, base *recordBase) (map[string][]T, error) {
	if base == nil {
		return readContentRecords[T](ctx, s, workspace, kind, nil)
	}
	query := `SELECT resource_id,id,data FROM workspace_content_records WHERE workspace_key=? AND kind=? ORDER BY ` + contentRecordHydrationOrder(s.dialect)
	rows, err := s.db.QueryContext(ctx, query, workspace, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := map[string][]T{}
	fingerprints := map[contentRecordKey]recordFingerprint{}
	for rows.Next() {
		var key contentRecordKey
		var raw []byte
		if err := rows.Scan(&key.resource, &key.id, &raw); err != nil {
			return nil, err
		}
		var item T
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		values[key.resource] = append(values[key.resource], item)
		fingerprints[key] = recordFingerprint{stored: sha256.Sum256(raw)}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	base.content[kind] = fingerprints
	return values, nil
}

// Lock all existing issues in key order. If another create committed
// between this scan and the sequence lock, repeat with its rows too.
func lockReplacementIssues(ctx context.Context, tx *sqlTx, workspace string, expected *int) error {
	table, order := issueLockOrder(tx.dialect)
	rows, err := tx.QueryContext(ctx, "SELECT id FROM "+table+" WHERE workspace_key=? ORDER BY "+order+" FOR UPDATE", workspace)
	if err != nil {
		return err
	}
	var held int64
	for rows.Next() {
		held++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	last, err := lockIssueCreateSequence(ctx, tx, workspace, " FOR UPDATE")
	if err != nil {
		return err
	}
	if expected != nil && *expected != last {
		return ErrConcurrentWrite
	}
	var count int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_records WHERE workspace_key=?`, workspace).Scan(&count); err != nil {
		return err
	}
	if count != held {
		return ErrConcurrentWrite
	}
	return nil
}

// lockReplacedRecords takes, in one order (issues, issue number sequence,
// content records), the row locks a based replace needs on MySQL and
// PostgreSQL, so no standalone record transaction commits a change to a
// loaded row between the replace's comparison and its write. SQLite has a
// single writer: a transaction that read before another one committed
// fails to write instead.
func (s *SQLiteStore) lockReplacedRecords(ctx context.Context, tx *sqlTx, workspace string, base *recordBase, issues bool, kinds []string) error {
	if base == nil || s.dialect == "sqlite" {
		return nil
	}
	if issues && base.issues != nil {
		var expected *int
		if base.checkNumber {
			expected = &base.lastNumber
		}
		if err := lockReplacementIssues(ctx, tx, workspace, expected); err != nil {
			return err
		}
	}
	locked := []any{workspace}
	for _, kind := range kinds {
		if base.content[kind] != nil {
			locked = append(locked, kind)
		}
	}
	if len(locked) == 1 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(locked)-1), ",")
	return lockRows(ctx, tx, `SELECT id FROM workspace_content_records WHERE workspace_key=? AND kind IN (`+placeholders+`) ORDER BY `+rowLockOrder(tx.dialect, "kind,resource_id,id")+` FOR UPDATE`, locked...)
}

// rowLockOrder matches Go's sorted key batches on PostgreSQL regardless
// of the database locale. Only pass comma-separated SQL column names.
func rowLockOrder(dialect, columns string) string {
	if dialect == "postgres" {
		return strings.ReplaceAll(columns, ",", ` COLLATE "C",`) + ` COLLATE "C"`
	}
	return columns
}

// postgresPageLock selects at most one page of unique keys before sorting
// for a waiting lock. Repeat the predicate to recheck rows after a wait.
// The inner scan stays unlocked and can use the index collation.
func postgresPageLock(table, where, keys, page string, args []any) (string, []any) {
	from := " FROM " + table + " WHERE " + where
	return from + " AND (" + keys + ") IN (SELECT " + keys + from + page + ") ORDER BY " + rowLockOrder("postgres", keys) + " FOR UPDATE OF " + table, append(args, args...)
}

func lockRows(ctx context.Context, tx *sqlTx, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
	}
	err = rows.Err()
	rows.Close()
	return err
}
