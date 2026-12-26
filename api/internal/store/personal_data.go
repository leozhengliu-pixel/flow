package store

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Personal data rights: "Download your data" exports and account erasure.
//
// An export is a job row in personal_data_exports; the server builds the zip
// in the background, keeps it in object storage and serves it to its owner
// until expires_at. Erasure removes a person's personal data and leaves the
// workspace content they authored attributed to their pseudonymous "Deleted
// user" identity (domain.DeletedUserIdentity): the account id stays, the
// account row keeps no name, email, avatar, password or sign-in method
// (deleted_at is set), and a workspace keeps them as a former member with the
// departure role "erased".

var (
	// ErrPersonalDataExportLimited refuses an export over the rate limit.
	ErrPersonalDataExportLimited = errors.New("too many data exports requested; try again later")
	// ErrErasedFromWorkspace refuses adding back an account whose personal
	// data a workspace admin erased from that workspace: its old content is
	// attributed to the same pseudonymous id, so rejoining would re-identify it.
	ErrErasedFromWorkspace = errors.New("this account's personal data was erased from the workspace; it cannot join it again")
	// ErrPersonalDataExportGone is returned by FinishPersonalDataExport when
	// the job was expired or deleted while it was being built (a workspace
	// purge or an account erasure): the caller deletes the archive it wrote.
	ErrPersonalDataExportGone = errors.New("personal data export was withdrawn")
)

// DepartureRoleErased marks a former member whose personal data was erased
// (their account was deleted, or a workspace admin erased them).
const DepartureRoleErased = "erased"

// A workspace-only erasure is complete after both the stored copies and
// the audit chain have been scrubbed. Account erasure ends at deleted_at.
const departureRoleErasing = "erasing"

func (s *SQLiteStore) CompleteWorkspaceErasure(ctx context.Context, workspaceID, userID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE workspace_departures SET role=? WHERE workspace_id=? AND user_id=? AND role=?`, DepartureRoleErased, workspaceID, userID, departureRoleErasing)
	return err
}

// Export job states.
const (
	PersonalDataExportQueued    = "queued"
	PersonalDataExportRunning   = "running"
	PersonalDataExportCompleted = "completed"
	PersonalDataExportFailed    = "failed"
	PersonalDataExportExpired   = "expired"
)

// PersonalDataExportRecord is an export job with its owner and object.
type PersonalDataExportRecord struct {
	domain.PersonalDataExport
	UserID    string
	ObjectKey string
}

// createPersonalDataSchema is schema migration 24: the export jobs and the
// deletion stamp of erased accounts.
func (s *SQLiteStore) createPersonalDataSchema(ctx context.Context) error {
	idType := "TEXT"
	if s.dialect == "mysql" {
		idType = "VARCHAR(191)"
	}
	prefix := "CREATE INDEX IF NOT EXISTS "
	if s.dialect == "mysql" {
		prefix = "CREATE INDEX "
	}
	if err := s.applyMigrationStatements(ctx, []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS personal_data_exports (id %[1]s PRIMARY KEY, user_id %[1]s NOT NULL, status VARCHAR(16) NOT NULL, object_key VARCHAR(512) NOT NULL DEFAULT '', size BIGINT NOT NULL DEFAULT 0, error_text VARCHAR(512) NOT NULL DEFAULT '', created_at VARCHAR(40) NOT NULL, completed_at VARCHAR(40), expires_at VARCHAR(40))`, idType),
		prefix + "personal_data_exports_user_idx ON personal_data_exports(user_id,created_at)",
	}); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `ALTER TABLE auth_users ADD COLUMN deleted_at VARCHAR(40)`)
	if err != nil {
		message := strings.ToLower(err.Error())
		if strings.Contains(message, "duplicate column") || strings.Contains(message, "already exists") {
			return nil
		}
	}
	return err
}

const personalDataExportColumns = `id,user_id,status,object_key,size,error_text,created_at,completed_at,expires_at`

func scanPersonalDataExport(row interface{ Scan(...any) error }) (PersonalDataExportRecord, error) {
	var item PersonalDataExportRecord
	var created string
	var completed, expires sql.NullString
	if err := row.Scan(&item.ID, &item.UserID, &item.Status, &item.ObjectKey, &item.Size, &item.Error, &created, &completed, &expires); err != nil {
		return item, err
	}
	item.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	if completed.Valid {
		item.CompletedAt = parseOptionalTime(completed.String)
	}
	if expires.Valid {
		item.ExpiresAt = parseOptionalTime(expires.String)
	}
	return item, nil
}

// CreatePersonalDataExport queues an export for userID. At most limit
// exports may be requested in window, and a queued or running one is
// returned instead of starting another (created is false then).
func (s *SQLiteStore) CreatePersonalDataExport(ctx context.Context, userID string, now time.Time, window time.Duration, limit int) (PersonalDataExportRecord, bool, error) {
	var item PersonalDataExportRecord
	var created bool
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		var err error
		item, created, err = s.createPersonalDataExport(ctx, userID, now, window, limit)
		return err
	}, nil)
	return item, created, err
}

func (s *SQLiteStore) createPersonalDataExport(ctx context.Context, userID string, now time.Time, window time.Duration, limit int) (PersonalDataExportRecord, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PersonalDataExportRecord{}, false, err
	}
	defer tx.Rollback()
	pending, err := scanPersonalDataExport(tx.QueryRowContext(ctx, `SELECT `+personalDataExportColumns+` FROM personal_data_exports WHERE user_id=? AND status IN ('queued','running') ORDER BY created_at DESC LIMIT 1`, userID))
	if err == nil {
		return pending, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return PersonalDataExportRecord{}, false, err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_data_exports WHERE user_id=? AND created_at>?`, userID, formatStoredTime(now.Add(-window))).Scan(&count); err != nil {
		return PersonalDataExportRecord{}, false, err
	}
	if count >= limit {
		return PersonalDataExportRecord{}, false, ErrPersonalDataExportLimited
	}
	item := PersonalDataExportRecord{UserID: userID, PersonalDataExport: domain.PersonalDataExport{ID: idgen.New("pdx_"), Status: PersonalDataExportQueued, CreatedAt: now.UTC()}}
	if _, err := tx.ExecContext(ctx, `INSERT INTO personal_data_exports(id,user_id,status,created_at) VALUES(?,?,?,?)`, item.ID, userID, item.Status, formatStoredTime(item.CreatedAt)); err != nil {
		return PersonalDataExportRecord{}, false, err
	}
	return item, true, tx.Commit()
}

// PersonalDataExport reads one of userID's exports.
func (s *SQLiteStore) PersonalDataExport(ctx context.Context, userID, id string) (PersonalDataExportRecord, error) {
	return scanPersonalDataExport(s.db.QueryRowContext(ctx, `SELECT `+personalDataExportColumns+` FROM personal_data_exports WHERE id=? AND user_id=?`, id, userID))
}

// ListPersonalDataExports lists userID's exports, newest first.
func (s *SQLiteStore) ListPersonalDataExports(ctx context.Context, userID string) ([]PersonalDataExportRecord, error) {
	return s.queryPersonalDataExports(ctx, `SELECT `+personalDataExportColumns+` FROM personal_data_exports WHERE user_id=? ORDER BY created_at DESC LIMIT 20`, userID)
}

func (s *SQLiteStore) queryPersonalDataExports(ctx context.Context, query string, args ...any) ([]PersonalDataExportRecord, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []PersonalDataExportRecord{}
	for rows.Next() {
		item, err := scanPersonalDataExport(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// StartPersonalDataExport claims a queued export for building.
func (s *SQLiteStore) StartPersonalDataExport(ctx context.Context, id string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE personal_data_exports SET status='running' WHERE id=? AND status='queued'`, id)
	if err != nil {
		return false, err
	}
	count, _ := result.RowsAffected()
	return count == 1, nil
}

// FinishPersonalDataExport records a built export (objectKey and size, until
// expires) or its failure (errText). It returns ErrPersonalDataExportGone
// when the job no longer waits for its archive (expired or deleted since it
// started), so the archive is not left in object storage unrecorded.
func (s *SQLiteStore) FinishPersonalDataExport(ctx context.Context, id, objectKey string, size int64, errText string, now, expires time.Time) error {
	status := PersonalDataExportCompleted
	if errText != "" {
		status, objectKey, size = PersonalDataExportFailed, "", 0
	}
	matched, err := s.execUploadTransition(ctx, `UPDATE personal_data_exports SET status=?,object_key=?,size=?,error_text=?,completed_at=?,expires_at=? WHERE id=? AND status IN ('queued','running')`, status, objectKey, size, storableText(errText, 512), formatStoredTime(now), formatStoredTime(expires), id)
	if err != nil {
		return err
	}
	if !matched {
		return ErrPersonalDataExportGone
	}
	return nil
}

// LivePersonalDataExports lists the exports of userIDs that are queued,
// being built, downloadable or awaiting removal of their archive.
func (s *SQLiteStore) LivePersonalDataExports(ctx context.Context, userIDs []string) ([]PersonalDataExportRecord, error) {
	items := []PersonalDataExportRecord{}
	for start := 0; start < len(userIDs); start += 500 {
		clause, args := bindList("user_id", userIDs[start:min(start+500, len(userIDs))])
		page, err := s.queryPersonalDataExports(ctx, `SELECT `+personalDataExportColumns+` FROM personal_data_exports WHERE `+clause+` AND (status IN ('queued','running','completed') OR (status='expired' AND object_key<>'')) ORDER BY created_at`, args...)
		if err != nil {
			return nil, err
		}
		items = append(items, page...)
	}
	return items, nil
}

// ExpiredPersonalDataExports lists exports whose download expired but whose
// object is still kept, and exports stuck before completion past cutoff.
func (s *SQLiteStore) ExpiredPersonalDataExports(ctx context.Context, now time.Time, afterID string, limit int) ([]PersonalDataExportRecord, error) {
	stamp := formatStoredTime(now)
	return s.queryPersonalDataExports(ctx, `SELECT `+personalDataExportColumns+` FROM personal_data_exports WHERE id>? AND ((status='expired' AND object_key<>'') OR (status='completed' AND expires_at<?) OR (status IN ('queued','running') AND created_at<?)) ORDER BY id LIMIT ?`, afterID, stamp, formatStoredTime(now.Add(-24*time.Hour)), limit)
}

// RetainPersonalDataArchive leaves a failed worker deletion for maintenance,
// even if the account and its export job are already gone.
func (s *SQLiteStore) RetainPersonalDataArchive(ctx context.Context, id, key string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO personal_data_exports(id,user_id,status,object_key,created_at) VALUES(?,'','expired',?,?)
		ON CONFLICT(id) DO UPDATE SET object_key=excluded.object_key`, id, key, formatStoredTime(time.Now()))
	return err
}

// ExpirePersonalDataExport clears only the archive that was removed.
func (s *SQLiteStore) ExpirePersonalDataExport(ctx context.Context, item PersonalDataExportRecord) (bool, error) {
	statement := `UPDATE personal_data_exports SET status='expired',object_key='',size=0`
	if item.UserID == "" {
		statement = `DELETE FROM personal_data_exports`
	}
	result, err := s.db.ExecContext(ctx, statement+` WHERE id=? AND user_id=? AND status=? AND object_key=?`, item.ID, item.UserID, item.Status, item.ObjectKey)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// AccountSignInEvent is a sign-in notification the account was sent (new
// device or location), without the device fingerprint key.
type AccountSignInEvent struct {
	Kind      string    `json:"kind"`
	CreatedAt time.Time `json:"createdAt"`
}

// AccountSignInEvents lists the sign-in notifications sent to userID, newest
// first, at most accountSignInEventLimit. Rows written before fixed-width
// times hold RFC3339Nano text, which misorders events within one second
// (stored_time.go), so they are ordered by decoded time; when the cap cuts a
// second, the whole second is read so the newest of it are kept.
func (s *SQLiteStore) AccountSignInEvents(ctx context.Context, userID string) ([]AccountSignInEvent, error) {
	if err := s.ensureAccountEmailEvents(ctx); err != nil {
		return nil, err
	}
	rows, err := s.accountSignInEventRows(ctx, `SELECT kind,created_at FROM auth_email_events WHERE user_id=? ORDER BY created_at DESC LIMIT ?`, userID, accountSignInEventLimit)
	if err != nil || len(rows) < accountSignInEventLimit {
		return accountSignInEventsByTime(rows), err
	}
	last := rows[len(rows)-1].raw
	if rows, err = s.accountSignInEventRows(ctx, `SELECT kind,created_at FROM auth_email_events WHERE user_id=? AND created_at>=? ORDER BY created_at DESC`, userID, last[:min(len(last), storedTimeSecond)]); err != nil {
		return nil, err
	}
	items := accountSignInEventsByTime(rows)
	return items[:min(len(items), accountSignInEventLimit)], nil
}

const accountSignInEventLimit = 500

type accountSignInEventRow struct {
	item     AccountSignInEvent
	raw, key string
}

func (s *SQLiteStore) accountSignInEventRows(ctx context.Context, query string, args ...any) ([]accountSignInEventRow, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []accountSignInEventRow{}
	for rows.Next() {
		var row accountSignInEventRow
		if err := rows.Scan(&row.item.Kind, &row.raw); err != nil {
			return nil, err
		}
		row.item.CreatedAt, _ = time.Parse(time.RFC3339Nano, row.raw)
		row.key = normalizeStoredTime(row.raw)
		items = append(items, row)
	}
	return items, rows.Err()
}

func accountSignInEventsByTime(rows []accountSignInEventRow) []AccountSignInEvent {
	slices.SortStableFunc(rows, func(a, b accountSignInEventRow) int { return strings.Compare(b.key, a.key) })
	items := make([]AccountSignInEvent, len(rows))
	for index, row := range rows {
		items[index] = row.item
	}
	return items
}

// AccountWorkspaces lists every workspace userID has a membership row in
// (any status) or left, by key.
func (s *SQLiteStore) AccountWorkspaces(ctx context.Context, userID string) ([]string, error) {
	return s.accountWorkspaceKeys(ctx, `SELECT workspace_id FROM workspace_memberships WHERE user_id=? UNION SELECT workspace_id FROM workspace_departures WHERE user_id=?`, userID, userID)
}

// SoleAdminWorkspaces lists the workspaces (by key) in which userID is the
// only active owner or admin: deleting the account there would leave the
// workspace without anyone who can manage it.
func (s *SQLiteStore) SoleAdminWorkspaces(ctx context.Context, userID string) ([]string, error) {
	return s.accountWorkspaceKeys(ctx, `SELECT m.workspace_id FROM workspace_memberships m WHERE m.user_id=? AND m.status='active' AND m.role IN ('admin','owner')
		AND NOT EXISTS (SELECT 1 FROM workspace_memberships o JOIN auth_users u ON u.id=o.user_id
 WHERE o.workspace_id=m.workspace_id AND o.user_id<>m.user_id AND o.status='active' AND o.role IN ('owner','admin') AND u.active=1 AND u.deleted_at IS NULL)`, userID)
}

func (s *SQLiteStore) accountWorkspaceKeys(ctx context.Context, ids string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT workspace_id, workspace_key FROM workspace_states WHERE workspace_id IN (`+ids+`)`, args...)
	if err != nil {
		return nil, err
	}
	type workspace struct{ ID, Key string }
	var workspaces []workspace
	for rows.Next() {
		var w workspace
		if err := rows.Scan(&w.ID, &w.Key); err != nil {
			rows.Close()
			return nil, err
		}
		workspaces = append(workspaces, w)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(workspaces))
	for _, w := range workspaces {
		if data, ok := s.storedWorkspace(w.Key); !ok || data.Workspace.ID != w.ID {
			if err := s.ReloadWorkspace(ctx, w.Key); err != nil {
				return nil, errors.Join(ErrDatabaseWriteBusy, err)
			}
			if data, ok := s.storedWorkspace(w.Key); !ok || data.Workspace.ID != w.ID {
				return nil, ErrDatabaseWriteBusy
			}
		}
		keys = append(keys, w.Key)
	}
	return keys, nil
}

// OtherWorkspaceMemberships reports whether userID belongs to (or left) any
// workspace other than workspaceID.
func (s *SQLiteStore) OtherWorkspaceMemberships(ctx context.Context, workspaceID, userID string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT workspace_id FROM workspace_memberships WHERE user_id=? AND workspace_id<>? UNION SELECT workspace_id FROM workspace_departures WHERE user_id=? AND workspace_id<>? AND role NOT IN (?,?)) other`, userID, workspaceID, userID, workspaceID, DepartureRoleErased, departureRoleErasing).Scan(&count)
	return count > 0, err
}

// ErasedFromWorkspace reports whether userID's personal data was erased from
// the workspace.
func (s *SQLiteStore) ErasedFromWorkspace(ctx context.Context, workspaceID, userID string) (bool, error) {
	erased, _, err := s.WorkspaceErasureStatus(ctx, workspaceID, userID)
	return erased, err
}

// WorkspaceErasureStarted checks the event committed with the first cleanup,
// before the membership and its directory links are removed.
func (s *SQLiteStore) WorkspaceErasureStarted(ctx context.Context, workspaceID, userID string) (bool, error) {
	// Seek by person even when statistics still describe small workspaces.
	table, workspace := "domain_events", "workspace_id=?"
	switch s.dialect {
	case "sqlite":
		table += " INDEXED BY domain_events_aggregate_idx"
	case "mysql":
		table += " FORCE INDEX (domain_events_aggregate_idx)"
	case "postgres":
		// Keep workspace as a filter. The bound workspace ID is never NULL.
		workspace = "workspace_id IS NOT DISTINCT FROM ?"
	}
	var started bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+table+` WHERE `+workspace+` AND event_type='workspace_member.erased' AND aggregate_id=? LIMIT 1)`, workspaceID, eventAggregateKey(userID)).Scan(&started)
	return started, err
}

// WorkspaceErasureStatus distinguishes a committed departure from a finished workspace erasure.
func (s *SQLiteStore) WorkspaceErasureStatus(ctx context.Context, workspaceID, userID string) (erased, complete bool, err error) {
	var role string
	err = s.db.QueryRowContext(ctx, `SELECT role FROM workspace_departures WHERE workspace_id=? AND user_id=?`, workspaceID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	complete = role == DepartureRoleErased
	return role == departureRoleErasing || complete, complete, err
}

func (s *SQLiteStore) refuseErasedMember(ctx context.Context, q metadataReader, workspaceID, userID string) error {
	rows, err := q.QueryContext(ctx, `SELECT 1 FROM workspace_departures WHERE workspace_id=? AND user_id=? AND role IN (?,?)`, workspaceID, userID, DepartureRoleErased, departureRoleErasing)
	if err != nil {
		return err
	}
	erased := rows.Next()
	if err := rows.Close(); err != nil {
		return err
	}
	if erased {
		return ErrErasedFromWorkspace
	}
	return nil
}

// One nonlocking owner scan supplies both passes. Keep one batch in memory
// and spill larger selections to the private record spool. A delete must
// name precisely the keys locked before the first version change.
func (s *SQLiteStore) eraseMySQLInbox(ctx context.Context, tx *sqlTx, workspace, userID string) error {
	const source = " FROM workspace_content_records FORCE INDEX (content_owner_idx) WHERE workspace_key=? AND kind IN ('delivery','notification') AND owner_id=?"
	// Two 191-character keys, the kind, SQL arguments and encoding buffers.
	_, release, err := s.tryAdmitAdditionalMetadataWork(ctx, recordFenceBatch*4096+64<<10)
	if err != nil {
		return err
	}
	defer release()
	rows, err := tx.QueryContext(ctx, "SELECT kind,resource_id,id"+source+" ORDER BY kind,resource_id,id", workspace, userID)
	if err != nil {
		return err
	}
	defer rows.Close()
	type key [3]string
	batch := make([]key, 0, recordFenceBatch)
	var spool *RecordSpool
	var buf *bufio.Writer
	var enc *json.Encoder
	count := 0
	for rows.Next() {
		var k key
		if err := rows.Scan(&k[0], &k[1], &k[2]); err != nil {
			return err
		}
		if len(batch) == cap(batch) {
			spool, err = NewRecordSpool()
			if err != nil {
				return err
			}
			defer spool.Close()
			buf = bufio.NewWriter(spool)
			enc = json.NewEncoder(buf)
			for _, saved := range batch {
				if err := enc.Encode(saved); err != nil {
					return err
				}
			}
			batch = batch[:0]
		}
		if enc != nil {
			if err := enc.Encode(k); err != nil {
				return err
			}
		} else {
			batch = append(batch, k)
		}
		count++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if buf != nil {
		if err := buf.Flush(); err != nil {
			return err
		}
	}
	apply := func(keys []key, deleting bool) error {
		for len(keys) > 0 {
			kind := keys[0][0]
			args := []any{workspace, kind, userID}
			for len(keys) > 0 && keys[0][0] == kind {
				args = append(args, keys[0][1], keys[0][2])
				keys = keys[1:]
			}
			n := (len(args) - 3) / 2
			const pair = "(resource_id=? AND id=?)"
			pairs := "(" + strings.Repeat(pair+" OR ", n-1) + pair + ")"
			const prefix = " WHERE workspace_key=? AND kind=? AND "
			const table = "workspace_content_records FORCE INDEX (PRIMARY)"
			if deleting {
				// Ownership was checked under the row locks. Use only the
				// primary keys for the journal preimage and the delete.
				args = slices.Delete(args, 2, 3)
				result, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND "+pairs, args...)
				if err != nil {
					return err
				}
				affected, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if affected != int64(n) {
					return ErrConcurrentWrite
				}
			} else {
				ids, err := queryStrings(ctx, tx, "SELECT id FROM "+table+prefix+"owner_id=? AND "+pairs+" ORDER BY "+rowLockOrder(tx.dialect, "resource_id,id")+" FOR UPDATE", args...)
				if err != nil {
					return err
				}
				if len(ids) != n {
					return ErrConcurrentWrite
				}
			}
		}
		return nil
	}
	for _, deleting := range []bool{false, true} {
		if spool == nil {
			if err := apply(batch, deleting); err != nil {
				return err
			}
			continue
		}
		if _, err := spool.Seek(0, 0); err != nil {
			return err
		}
		dec := json.NewDecoder(spool)
		for remaining := count; remaining > 0; {
			batch = batch[:min(remaining, cap(batch))]
			for i := range batch {
				if err := dec.Decode(&batch[i]); err != nil {
					return err
				}
			}
			if err := apply(batch, deleting); err != nil {
				return err
			}
			remaining -= len(batch)
		}
	}
	// Read committed also sees arrivals before the first locked key.
	var remaining int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*)"+source, workspace, userID).Scan(&remaining); err != nil {
		return err
	}
	if remaining != 0 {
		return ErrConcurrentWrite
	}
	return nil
}

// ErasePersonFromWorkspace removes userID from the workspace and deletes the
// personal data the workspace's tables keep about them outside its metadata:
// the membership and team memberships (kept as a former member with the
// departure role "erasing" until cleanup completes), SCIM links, search history, recently viewed,
// notifications and their deliveries, and linked chat accounts. The person's
// pseudonymous identity stays on what they authored. The workspace's
// metadata (directory, settings, agent chats, keys) is the caller's
// mutation; ScrubPersonCopies rewrites the stored copies of their identity.
func (s *SQLiteStore) ErasePersonFromWorkspace(ctx context.Context, workspaceKey, userID string) error {
	data, ok := s.storedWorkspace(workspaceKey)
	if !ok {
		return ErrAuthForbidden
	}
	workspaceID := data.Workspace.ID
	now := time.Now().UTC()
	var replaced string
	var event domain.DomainEvent
	var member int
	if err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		v, err := s.lockViewerTx(ctx, tx, workspaceID, userID)
		if err != nil {
			return err
		}
		if err := v.requireOtherAdmin(ctx, tx); err != nil {
			return err
		}
		// Delete Inbox rows before the root and membership changes.
		if tx.dialect == "mysql" {
			if err := s.eraseMySQLInbox(ctx, tx, workspaceKey, userID); err != nil {
				return fmt.Errorf("erase workspace member: %w", err)
			}
		} else {
			if tx.dialect == "postgres" {
				for _, kind := range []string{"delivery", "notification"} {
					if err := lockRows(ctx, tx, `SELECT id FROM workspace_content_records WHERE workspace_key=? AND kind=? AND owner_id=? ORDER BY `+rowLockOrder(tx.dialect, "resource_id,id")+` FOR UPDATE`, workspaceKey, kind, userID); err != nil {
						return err
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_content_records WHERE workspace_key=? AND kind IN ('notification','delivery') AND owner_id=?`, workspaceKey, userID); err != nil {
				return fmt.Errorf("erase workspace member: %w", err)
			}
		}
		replaced, err = s.replaceLockedViewer(ctx, tx, v)
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, userID).Scan(&member); err != nil {
			return err
		}
		if member > 0 {
			if err := s.refuseErasedMember(ctx, tx, workspaceID, userID); err != nil {
				return err
			}
			if err := recordWorkspaceDepartureTx(ctx, tx, workspaceID, userID, now); err != nil {
				return err
			}
		}
		stamp := formatStoredTime(now)
		statements := []struct {
			query string
			args  []any
		}{
			// People who were never a member here keep a departure too (with the
			// person's account still present), so they stay former members.
			{`INSERT INTO workspace_departures(workspace_id,user_id,role,joined_at,left_at) SELECT ?,id,?,?,? FROM auth_users WHERE id=? ON CONFLICT(workspace_id,user_id) DO NOTHING`, []any{workspaceID, departureRoleErasing, stamp, stamp, userID}},
			{`UPDATE workspace_departures SET role=? WHERE workspace_id=? AND user_id=? AND role<>?`, []any{departureRoleErasing, workspaceID, userID, DepartureRoleErased}},
			// Invitations to the person's address name them too.
			{`DELETE FROM workspace_invitations WHERE workspace_id=? AND lower(email)=(SELECT lower(email) FROM auth_users WHERE id=?)`, []any{workspaceID, userID}},
			{`DELETE FROM team_memberships WHERE workspace_id=? AND user_id=?`, []any{workspaceID, userID}},
			{`DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, []any{workspaceID, userID}},
			{`DELETE FROM scim_group_memberships WHERE workspace_id=? AND user_id=?`, []any{workspaceID, userID}},
			{`DELETE FROM scim_team_memberships WHERE workspace_id=? AND user_id=?`, []any{workspaceID, userID}},
			{`DELETE FROM scim_user_roles WHERE workspace_id=? AND user_id=?`, []any{workspaceID, userID}},
			{`DELETE FROM auth_identities WHERE user_id=? AND provider IN ('scim',?) AND issuer=?`, []any{userID, scimDeletedProvider, workspaceID}},
			{`DELETE FROM search_history WHERE workspace_id=? AND user_id=?`, []any{workspaceID, userID}},
			{`DELETE FROM recently_viewed WHERE workspace_id=? AND user_id=?`, []any{workspaceID, userID}},
			{`DELETE FROM connector_secrets WHERE id IN (SELECT id FROM chat_actions WHERE workspace_key=? AND user_id=? AND id LIKE 'chat_oauth_%')`, []any{workspaceKey, userID}},
			{`DELETE FROM chat_actions WHERE workspace_key=? AND user_id=?`, []any{workspaceKey, userID}},
			{`DELETE FROM chat_identities WHERE workspace_key=? AND user_id=?`, []any{workspaceKey, userID}},
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
				return fmt.Errorf("erase workspace member: %w", err)
			}
		}
		if member > 0 {
			if event, err = recordMemberStatusTx(ctx, tx, workspaceID, userID, DepartureRoleErased); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	s.accountAccessChanged(userID)
	s.reloadReplacedViewer(ctx, replaced)
	if member > 0 {
		s.publishMemberStatus(ctx, workspaceID, event)
	}
	return nil
}

// DeleteAgentSessionRuns removes chat runs and any remaining session state.
func (s *SQLiteStore) DeleteAgentSessionRuns(ctx context.Context, workspaceKey string, sessionIDs []string) error {
	for batch := range slices.Chunk(sessionIDs, 128) {
		where, args := bindList("session_id", batch)
		// Keep the owner on each run until its suspension is gone.
		if _, err := s.db.ExecContext(ctx, `DELETE FROM agent_session_states WHERE `+where+` AND workspace_key=?`, append(args, workspaceKey)...); err != nil {
			return err
		}
		if err := s.deleteChatRuns(ctx, workspaceKey, where, false, args...); err != nil {
			return err
		}
	}
	return nil
}

// DeleteUserChatRuns includes chats purged before the current erasure.
func (s *SQLiteStore) DeleteUserChatRuns(ctx context.Context, workspaceKey, userID string) error {
	where := s.jsonText("principal", "mode") + `='user' AND ` + s.jsonText("principal", "userId") + `=?`
	return s.deleteChatRuns(ctx, workspaceKey, where, true, userID)
}

func (s *SQLiteStore) deleteChatRuns(ctx context.Context, workspaceKey, where string, orphaned bool, args ...any) error {
	match := `SELECT id FROM agent_runs WHERE workspace_key=? AND kind='chat' AND ` + where
	args = append([]any{workspaceKey}, args...)
	for after := ""; ; {
		ids, err := queryStrings(ctx, s.db, match+` AND id>? ORDER BY id LIMIT 32`, append(args, after)...)
		if err != nil || len(ids) == 0 {
			return err
		}
		if err := s.deleteChatRunPage(ctx, workspaceKey, ids, orphaned); err != nil {
			return err
		}
		after = ids[len(ids)-1]
	}
}

func (s *SQLiteStore) deleteChatRunPage(ctx context.Context, workspaceKey string, ids []string, orphaned bool) error {
	// Commit each child delete separately and keep runs until last so erasure can resume after interruption.
	runs, args := bindList("run_id", ids)
	args = append(args, workspaceKey)
	for _, table := range []string{"agent_run_activities", "agent_run_changes", "agent_run_keys", "agent_run_states", "agent_run_tokens", "agent_run_tool_calls"} {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+runs+` AND workspace_key=?`, args...); err != nil {
			return err
		}
	}
	where, _ := bindList("id", ids)
	if orphaned {
		// Another run may now own the suspension for the same session.
		if _, err := s.db.ExecContext(ctx, `DELETE FROM agent_session_states WHERE workspace_key=? AND (session_id,run_id) IN
			(SELECT session_id,id FROM agent_runs WHERE `+where+` AND workspace_key=?)`, append([]any{workspaceKey}, args...)...); err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM agent_runs WHERE `+where+` AND workspace_key=?`, args...)
	return err
}

// EraseAccount deletes userID's account-level personal data and turns the
// account into its pseudonymous tombstone: no email (so the address can sign
// up again), name, avatar, password, sign-in methods, sessions, tokens,
// search history, recently viewed, chat links, signing key, invitations to
// the address or export jobs. Callers erase the person from
// every workspace first (memberships are refused here) and delete what lives
// in object storage and behind provider credentials (personal connections,
// code host accounts) through their own helpers.
func (s *SQLiteStore) EraseAccount(ctx context.Context, userID string) error {
	// Created on first use; the transaction below must not fail on it.
	if err := s.ensureAccountEmailEvents(ctx); err != nil {
		return err
	}
	if err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		if err := lockAccountRows(ctx, tx, userID); err != nil {
			return err
		}
		var email sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT email FROM auth_users WHERE id=?", userID).Scan(&email); err != nil {
			return err
		}
		memberships, err := queryStrings(ctx, tx, "SELECT workspace_id FROM workspace_memberships WHERE user_id=? ORDER BY workspace_id", userID)
		if err != nil {
			return err
		}
		for _, workspaceID := range memberships {
			v := lockedViewer{workspaceID: workspaceID, userID: userID}
			if err := v.requireOtherAdmin(ctx, tx); err != nil {
				return err
			}
		}
		if len(memberships) > 0 {
			return fmt.Errorf("erase the account from its %d workspaces first", len(memberships))
		}
		anonymous := domain.DeletedUserIdentity(userID)
		stamp := formatStoredTime(time.Now())
		statements := []struct {
			query string
			args  []any
		}{
			{`DELETE FROM auth_session_security WHERE token_hash IN (SELECT token_hash FROM auth_sessions WHERE user_id=?)`, []any{userID}},
			{`DELETE FROM auth_sessions WHERE user_id=?`, []any{userID}},
			{`DELETE FROM auth_identities WHERE user_id=?`, []any{userID}},
			{`DELETE FROM auth_tokens WHERE user_id=?`, []any{userID}},
			{`DELETE FROM auth_email_events WHERE user_id=?`, []any{userID}},
			{`DELETE FROM search_history WHERE user_id=?`, []any{userID}},
			{`DELETE FROM recently_viewed WHERE user_id=?`, []any{userID}},
			{`DELETE FROM connector_secrets WHERE id IN (SELECT id FROM chat_actions WHERE user_id=? AND id LIKE 'chat_oauth_%')`, []any{userID}},
			{`DELETE FROM chat_actions WHERE user_id=?`, []any{userID}},
			{`DELETE FROM chat_identities WHERE user_id=?`, []any{userID}},
			{`DELETE FROM coding_signing_keys WHERE user_id=?`, []any{userID}},
			// Leave archives completed after the server's pass for maintenance.
			{`DELETE FROM personal_data_exports WHERE user_id=? AND object_key=''`, []any{userID}},
			{`UPDATE personal_data_exports SET status='expired',user_id='' WHERE user_id=? AND object_key<>''`, []any{userID}},
			{`UPDATE workspace_departures SET role=? WHERE user_id=?`, []any{DepartureRoleErased, userID}},
			{`UPDATE auth_users SET email=NULL,name=?,display_name=?,avatar_url='',password_hash='',email_verified_at=NULL,active=0,deleted_at=?,updated_at=? WHERE id=?`, []any{anonymous.Name, anonymous.DisplayName, stamp, stamp, userID}},
		}
		if email.String != "" {
			statements = append(statements, struct {
				query string
				args  []any
			}{`DELETE FROM workspace_invitations WHERE lower(email)=?`, []any{normalizeEmail(email.String)}})
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
				return fmt.Errorf("erase account: %w", err)
			}
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM auth_account_state WHERE user_id=?`, userID)
		return err
	}); err != nil {
		return err
	}
	s.accountAccessChanged(userID)
	return nil
}

// personScrubTargets are the stored JSON values that can hold a copy of a
// person's identity (an issue's creator or assignee, a comment's author, an
// activity's actor, a notification's actor, a mention's label, an event's
// payload). Reads refresh people from the workspace directory, so these
// copies are never shown, but erasure must not leave them at rest. Each
// column's update is written out (value, then the scope, then the keys) so
// the metadata write scan sees every statement; the writes run in a
// transaction, which moves the metadata revision.
var personScrubTargets = []struct {
	table   string
	scope   string
	byID    bool
	keys    []string
	columns []string
	updates map[string]string
}{
	{"issue_records", "workspace_key", false, []string{"id"}, []string{"data", "list_data"}, map[string]string{
		"data":      `UPDATE issue_records SET data=? WHERE workspace_key=? AND id=?`,
		"list_data": `UPDATE issue_records SET list_data=? WHERE workspace_key=? AND id=?`,
	}},
	{"workspace_content_records", "workspace_key", false, []string{"kind", "resource_id", "id"}, []string{"data"}, map[string]string{
		"data": `UPDATE workspace_content_records SET data=? WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?`,
	}},
	{"workspace_metadata_records", "workspace_key", false, []string{"field", "record_key"}, []string{"data"}, map[string]string{
		"data": `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`,
	}},
	{"workspace_states", "workspace_key", false, nil, []string{"data"}, map[string]string{
		"data": `UPDATE workspace_states SET data=? WHERE workspace_key=?`,
	}},
	{"domain_events", "workspace_id", true, []string{"id"}, []string{"payload", "previous_values"}, map[string]string{
		"payload":         `UPDATE domain_events SET payload=? WHERE workspace_id=? AND id=?`,
		"previous_values": `UPDATE domain_events SET previous_values=? WHERE workspace_id=? AND id=?`,
	}},
}

// personalPayloadKeys are blanked in the events about the person themselves
// (their profile, username and identity updates).
var personalPayloadKeys = map[string]bool{"displayName": true, "username": true, "avatarUrl": true, "jobTitle": true, "email": true, "name": true, "phoneNumber": true}

// ScrubPersonCopies rewrites every stored copy of userID's identity in the
// workspace to the pseudonymous "Deleted user" one, blanks the personal
// fields of the events about them, and reloads the workspace. It returns
// how many values it rewrote.
func (s *SQLiteStore) ScrubPersonCopies(ctx context.Context, workspaceKey, userID string) (int, error) {
	data, ok := s.storedWorkspace(workspaceKey)
	if !ok {
		return 0, ErrAuthForbidden
	}
	anonymous := domain.DeletedUserIdentity(userID)
	bounded := s.BoundedMetadataEnabled()
	writeCtx, release := ctx, func() {}
	if bounded {
		if parent, ok := ctx.Value(metadataWorkLeaseKey{}).(*metadataWorkLease); ok && parent.budget == s.metadataResidency.work {
			budget := s.metadataResidency.work
			budget.mu.Lock()
			// ReloadWorkspace borrows this same caller lease after commit:
			// it needs the resident policy allowance plus its 2 MiB parser.
			insufficient := parent.live && parent.bytes < metadataPolicyBytes+scrubFixedWork
			budget.mu.Unlock()
			if insufficient {
				return 0, ErrMetadataWorkBudget
			}
		}
		var err error
		writeCtx, release, err = s.admitMetadataWork(ctx, scrubFixedWork)
		if err != nil {
			return 0, err
		}
		defer release()
	}
	changed := 0
	apply := func() error {
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		count, err := s.scrubPersonCopies(writeCtx, workspaceKey, data.Workspace.ID, anonymous)
		changed = count
		return err
	}
	var err error
	if s.coordinator != nil {
		err = s.coordinator.WithWorkspaceLock(ctx, workspaceKey, apply)
	} else {
		err = apply()
	}
	release()
	if err != nil {
		return changed, err
	}
	if changed > 0 {
		if err := s.ReloadWorkspace(ctx, workspaceKey); err != nil {
			return changed, err
		}
		s.dropMetadataCache(ctx, workspaceKey)
		if cache := s.hotCache(); cache != nil {
			_, _ = cache.CacheIncr(ctx, s.issueQueryGenKey(workspaceKey))
		}
	}
	return changed, nil
}

// PersonalDataLeaks lists the stored values of the workspace (as
// "table.column") that still contain any of texts, among those
// ScrubPersonCopies rewrites. It verifies an erasure.
func (s *SQLiteStore) PersonalDataLeaks(ctx context.Context, workspaceKey string, texts ...string) []string {
	data, ok := s.storedWorkspace(workspaceKey)
	if !ok {
		return nil
	}
	leaks := []string{}
	for _, target := range personScrubTargets {
		scope := any(workspaceKey)
		if target.byID {
			scope = data.Workspace.ID
		}
		for _, column := range target.columns {
			for _, text := range texts {
				if strings.TrimSpace(text) == "" {
					continue
				}
				var count int
				err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+target.table+` WHERE `+target.scope+`=? AND `+s.textCast(column)+` LIKE ? ESCAPE '!'`, scope, labelReferencePattern(text)).Scan(&count)
				if err != nil || count > 0 {
					leaks = append(leaks, fmt.Sprintf("%s.%s (%q)", target.table, column, text))
				}
			}
		}
	}
	return leaks
}

// personTextColumns are the scrubbed columns stored as text rather than as
// a blob (bytes on PostgreSQL).
var personTextColumns = map[string]bool{"previous_values": true}

// textCast reads a scrubbed column as text, for LIKE.
func (s *SQLiteStore) textCast(column string) string {
	switch s.dialect {
	case "mysql":
		return "CAST(" + column + " AS CHAR)"
	case "postgres":
		if personTextColumns[column] {
			return column
		}
		return "flow_utf8(" + column + ")"
	default:
		return "CAST(" + column + " AS TEXT)"
	}
}

func (s *SQLiteStore) scrubPersonCopies(ctx context.Context, workspaceKey, workspaceID string, anonymous domain.User) (int, error) {
	// All callers must read their pages under the same project fence, even
	// when this store has no resident work pool.
	return s.scrubPersonCopiesBounded(ctx, workspaceKey, workspaceID, anonymous)
}

// ScrubPersonJSON rewrites the copies of a person in a stored JSON value:
// an object with the person's id and a name, email or avatar becomes the
// pseudonymous identity, and a mention of them is relabelled "Deleted user".
// With aboutPerson (an event whose aggregate is the person), the personal
// fields anywhere in the value are blanked too. It reports whether anything
// changed; invalid JSON is left as it is.
func ScrubPersonJSON(raw []byte, anonymous domain.User, aboutPerson bool) ([]byte, bool) {
	return scrubPersonJSON(raw, anonymous, aboutPerson, nil)
}

func scrubPersonJSON(raw []byte, anonymous domain.User, aboutPerson bool, directory func(any) bool) ([]byte, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return raw, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return raw, false
	}
	changed := directory != nil && directory(value)
	var walk func(any)
	walk = func(node any) {
		switch typed := node.(type) {
		case map[string]any:
			id, _ := typed["id"].(string)
			userID, _ := typed["userId"].(string)
			if id == anonymous.ID {
				_, hasDisplay := typed["displayName"]
				_, hasEmail := typed["email"]
				_, hasAvatar := typed["avatarUrl"]
				if hasDisplay || hasEmail || hasAvatar {
					if typed["name"] != anonymous.Name || typed["displayName"] != anonymous.DisplayName || typed["email"] != "" || typed["deleted"] != true {
						changed = true
					}
					typed["name"], typed["displayName"], typed["email"], typed["deleted"] = anonymous.Name, anonymous.DisplayName, "", true
					for _, key := range []string{"avatarUrl", "username", "jobTitle", "userId"} {
						if _, ok := typed[key]; ok {
							delete(typed, key)
							changed = true
						}
					}
				}
			}
			if (id == anonymous.ID || userID == anonymous.ID) && typed["label"] != nil && typed["label"] != anonymous.DisplayName {
				typed["label"], changed = anonymous.DisplayName, true
			}
			// Records about the person (audit metadata, membership changes)
			// name them next to their id.
			if userID == anonymous.ID {
				for _, key := range []string{"userName", "userDisplayName", "userEmail", "userAvatarUrl"} {
					if text, ok := typed[key].(string); ok && text != "" && text != anonymous.DisplayName {
						typed[key], changed = "", true
						if key == "userName" || key == "userDisplayName" {
							typed[key] = anonymous.DisplayName
						}
					}
				}
			}
			if aboutPerson {
				for key, child := range typed {
					if text, ok := child.(string); ok && text != "" && personalPayloadKeys[key] && text != anonymous.Name && text != anonymous.DisplayName {
						typed[key], changed = "", true
					}
				}
			}
			for _, child := range typed {
				walk(child)
			}
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(value)
	if !changed {
		return raw, false
	}
	next, err := json.Marshal(value)
	if err != nil {
		return raw, false
	}
	return StripJSONNUL(next), true
}
