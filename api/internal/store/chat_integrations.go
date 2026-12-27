package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"flow/api/internal/domain"
)

func (s *SQLiteStore) EnsureChatIntegrationsSchema(ctx context.Context) error {
	blob := "BLOB"
	if s.dialect == "mysql" {
		blob = "LONGBLOB"
	}
	if s.dialect == "postgres" {
		blob = "BYTEA"
	}
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS chat_integrations (connection_id VARCHAR(191) PRIMARY KEY,workspace_key VARCHAR(191) NOT NULL,provider VARCHAR(32) NOT NULL,app_id VARCHAR(191) NOT NULL,tenant_key VARCHAR(191) NOT NULL,payload ` + blob + ` NOT NULL,UNIQUE(workspace_key,provider),UNIQUE(provider,app_id,tenant_key))`,
		`CREATE TABLE IF NOT EXISTS chat_bindings (id VARCHAR(191) PRIMARY KEY,workspace_key VARCHAR(191) NOT NULL,connection_id VARCHAR(191) NOT NULL,chat_id VARCHAR(191) NOT NULL,payload ` + blob + ` NOT NULL,UNIQUE(connection_id,chat_id))`,
		`CREATE TABLE IF NOT EXISTS chat_identities (workspace_key VARCHAR(191) NOT NULL,connection_id VARCHAR(191) NOT NULL,user_id VARCHAR(191) NOT NULL,open_id VARCHAR(191) NOT NULL,payload ` + blob + ` NOT NULL,PRIMARY KEY(workspace_key,connection_id,user_id),UNIQUE(connection_id,open_id))`,
		`CREATE TABLE IF NOT EXISTS chat_actions (id VARCHAR(191) PRIMARY KEY,workspace_key VARCHAR(191) NOT NULL,connection_id VARCHAR(191) NOT NULL,user_id VARCHAR(191) NOT NULL,expires_at BIGINT NOT NULL,payload ` + blob + ` NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS chat_messages (id VARCHAR(191) PRIMARY KEY,workspace_key VARCHAR(191) NOT NULL,connection_id VARCHAR(191) NOT NULL,message_id VARCHAR(191) NOT NULL,issue_id VARCHAR(191) NOT NULL,created_at BIGINT NOT NULL,payload ` + blob + ` NOT NULL,UNIQUE(connection_id,message_id))`,
		`CREATE TABLE IF NOT EXISTS chat_request_limits (scope_key VARCHAR(191) PRIMARY KEY,next_at BIGINT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS chat_jobs (id VARCHAR(191) PRIMARY KEY,workspace_key VARCHAR(191) NOT NULL,connection_id VARCHAR(191) NOT NULL,kind VARCHAR(64) NOT NULL,dedup_key VARCHAR(191) NOT NULL,payload ` + blob + ` NOT NULL,status VARCHAR(32) NOT NULL,attempts INTEGER NOT NULL,run_at BIGINT NOT NULL,lease_until BIGINT NOT NULL,last_error VARCHAR(1000) NOT NULL,UNIQUE(connection_id,kind,dedup_key))`,
	} {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	for _, statement := range []string{
		`CREATE INDEX IF NOT EXISTS chat_jobs_due ON chat_jobs(workspace_key,kind,status,run_at)`,
		`CREATE INDEX IF NOT EXISTS chat_jobs_retention ON chat_jobs(status,run_at)`,
		`CREATE INDEX IF NOT EXISTS chat_messages_issue ON chat_messages(connection_id,issue_id,created_at)`,
		`CREATE INDEX IF NOT EXISTS chat_messages_retention ON chat_messages(created_at)`,
		`CREATE INDEX IF NOT EXISTS chat_actions_expiry ON chat_actions(expires_at)`,
	} {
		if s.dialect == "mysql" {
			statement = strings.Replace(statement, "CREATE INDEX IF NOT EXISTS", "CREATE INDEX", 1)
		}
		if _, err := s.db.ExecContext(ctx, statement); err != nil && !(s.dialect == "mysql" && isDuplicateIndex(err)) {
			return err
		}
	}
	return nil
}

func validChatKey(values ...string) bool {
	for _, value := range values {
		if value == "" || len(value) > 191 {
			return false
		}
	}
	return true
}

func (s *SQLiteStore) PutChatIntegration(ctx context.Context, item domain.ChatIntegrationRecord) error {
	if !validChatKey(item.WorkspaceKey, item.ConnectionID, item.AppID, item.Provider) || len(item.TenantKey) > 191 || (item.Provider != "feishu" && item.Provider != "lark") {
		return ErrIssueQuery
	}
	item.UpdatedAt = time.Now().UTC()
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var workspace, provider string
	err = tx.QueryRowContext(ctx, `SELECT workspace_key,provider FROM chat_integrations WHERE connection_id=?`, item.ConnectionID).Scan(&workspace, &provider)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `INSERT INTO chat_integrations(connection_id,workspace_key,provider,app_id,tenant_key,payload) VALUES(?,?,?,?,?,?)`, item.ConnectionID, item.WorkspaceKey, item.Provider, item.AppID, item.TenantKey, raw)
	} else if err == nil {
		if workspace != item.WorkspaceKey || provider != item.Provider {
			return ErrAuthForbidden
		}
		_, err = tx.ExecContext(ctx, `UPDATE chat_integrations SET app_id=?,tenant_key=?,payload=? WHERE connection_id=? AND workspace_key=? AND provider=?`, item.AppID, item.TenantKey, raw, item.ConnectionID, item.WorkspaceKey, item.Provider)
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if item.Connected {
		s.chatSnapshotFlags.Store(item.WorkspaceKey, true)
	} else {
		// Another provider of the workspace may still be connected.
		s.forgetChatSnapshotFlag(item.WorkspaceKey)
	}
	return nil
}

func (s *SQLiteStore) ChatIntegration(ctx context.Context, workspace, provider string) (domain.ChatIntegrationRecord, error) {
	var raw []byte
	var item domain.ChatIntegrationRecord
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, provider})
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM chat_integrations WHERE workspace_key=? AND provider=?`+filter, args...).Scan(&raw)
	if err == nil {
		err = json.Unmarshal(raw, &item)
	}
	return item, err
}

var ErrChatRecordDecode = errors.New("cannot decode stored chat record")

func decodeChatRecord(raw []byte, item any) error {
	if err := json.Unmarshal(raw, item); err != nil {
		return ErrChatRecordDecode
	}
	return nil
}

func (s *SQLiteStore) ChatIntegrationByID(ctx context.Context, provider, id string) (domain.ChatIntegrationRecord, error) {
	var raw []byte
	var item domain.ChatIntegrationRecord
	query := `SELECT payload FROM chat_integrations WHERE provider=? AND connection_id=?`
	args := []any{provider, id}
	if owner := DeliveryWorkspaceID(ctx); owner != "" {
		query += " AND EXISTS (SELECT 1 FROM workspace_states w WHERE w.workspace_key=chat_integrations.workspace_key AND " + s.metadataRecordKeyEquals("w.workspace_id", "?") + ")"
		args = append(args, owner)
	}
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&raw)
	if err == nil {
		err = decodeChatRecord(raw, &item)
	}
	return item, err
}

// chatSnapshotFlag reports whether a connected chat application record exists
// for the workspace. The answer is read from the database once and then kept
// current by PutChatIntegration, DeleteChatIntegration and workspace
// rename/deletion, so mutations do not query on every write. A read error is
// not cached and does not force snapshots.
func (s *SQLiteStore) chatSnapshotFlag(ctx context.Context, workspace string) bool {
	value, ok := s.chatSnapshotFlags.Load(workspace)
	if !ok {
		// Concurrent readers share a marker until a write or retirement replaces it.
		value, _ = s.chatSnapshotFlags.LoadOrStore(workspace, new(bool))
	}
	if needed, ready := value.(bool); ready {
		return needed
	}
	needed, err := s.chatSnapshotsNeeded(ctx, workspace)
	if err != nil {
		s.chatSnapshotFlags.CompareAndDelete(workspace, value)
		return false
	}
	beforeCachePublish(ctx)
	s.chatSnapshotFlags.CompareAndSwap(workspace, value, needed)
	return needed
}

func (s *SQLiteStore) forgetChatSnapshotFlag(workspaces ...string) {
	for _, workspace := range workspaces {
		s.chatSnapshotFlags.Delete(workspace)
	}
}

// chatSnapshotsNeeded reads the authoritative app records independently from
// legacy connection display metadata, which can lag after a partial setup.
func (s *SQLiteStore) chatSnapshotsNeeded(ctx context.Context, workspace string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM chat_integrations WHERE workspace_key=? LIMIT 2`, workspace)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var record domain.ChatIntegrationRecord
		if err = rows.Scan(&raw); err != nil {
			return false, err
		}
		if err = json.Unmarshal(raw, &record); err != nil {
			return false, err
		}
		if record.Connected {
			return true, nil
		}
	}
	return false, rows.Err()
}

// DeleteChatIntegration atomically revokes bindings, queued work and actions.
func (s *SQLiteStore) DeleteChatIntegration(ctx context.Context, workspace, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM connector_secrets WHERE id IN (SELECT id FROM chat_actions WHERE workspace_key=? AND connection_id=? AND id LIKE 'chat_oauth_%')`, workspace, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM chat_reply_leases WHERE workspace_key=? AND job_id IN (SELECT id FROM chat_jobs WHERE workspace_key=? AND connection_id=?)`, workspace, workspace, id); err != nil {
		return err
	}
	for _, table := range []string{"chat_bindings", "chat_initiative_bindings", "chat_thread_items", "chat_threads", "chat_intake_requests", "chat_identities", "chat_actions", "chat_messages", "chat_jobs", "chat_integrations"} {
		if _, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE workspace_key=? AND connection_id=?`, workspace, id); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.forgetChatSnapshotFlag(workspace)
	return nil
}

func (s *SQLiteStore) ChatBindings(ctx context.Context, workspace, connection string) ([]domain.ChatBinding, error) {
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, connection})
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM chat_bindings WHERE workspace_key=? AND connection_id=?`+filter+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []domain.ChatBinding{}
	for rows.Next() {
		var raw []byte
		var item domain.ChatBinding
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = decodeChatRecord(raw, &item); err != nil {
			return nil, err
		}
		item.NormalizeProjects()
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *SQLiteStore) PutChatBinding(ctx context.Context, workspace string, item domain.ChatBinding) error {
	item.NormalizeProjects()
	if !validChatKey(workspace, item.ID, item.ConnectionID, item.ChatID, item.TeamID) || len(item.ProjectIDs) > 50 {
		return ErrIssueQuery
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = chatRequireConnection(ctx, tx, workspace, item.ConnectionID, ""); err != nil {
		return err
	}
	var owner, connection string
	err = tx.QueryRowContext(ctx, `SELECT workspace_key,connection_id FROM chat_bindings WHERE id=?`, item.ID).Scan(&owner, &connection)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `INSERT INTO chat_bindings(id,workspace_key,connection_id,chat_id,payload) VALUES(?,?,?,?,?)`, item.ID, workspace, item.ConnectionID, item.ChatID, raw)
	} else if err == nil {
		if owner != workspace || connection != item.ConnectionID {
			return ErrAuthForbidden
		}
		_, err = tx.ExecContext(ctx, `UPDATE chat_bindings SET chat_id=?,payload=? WHERE id=? AND workspace_key=? AND connection_id=?`, item.ChatID, raw, item.ID, workspace, item.ConnectionID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// RecordChatBindingSkip keeps a binding's latest skipped event on its stored
// payload (lastSkipped) and changes nothing else. The write only applies to
// the payload it read, so a concurrent save or revocation is never undone; it
// rereads and retries a few times, then gives up. A missing binding is not an
// error.
func (s *SQLiteStore) RecordChatBindingSkip(ctx context.Context, workspace, connection, id string, skip domain.ChatBindingSkip) error {
	value, err := json.Marshal(skip)
	if err != nil {
		return err
	}
	for range 3 {
		var raw []byte
		err := s.db.QueryRowContext(ctx, `SELECT payload FROM chat_bindings WHERE workspace_key=? AND connection_id=? AND id=?`, workspace, connection, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return err
		}
		fields["lastSkipped"] = value
		rewritten, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		result, err := s.db.ExecContext(ctx, `UPDATE chat_bindings SET payload=? WHERE workspace_key=? AND connection_id=? AND id=? AND payload=?`, rewritten, workspace, connection, id, raw)
		if err != nil {
			return err
		}
		if changed, err := result.RowsAffected(); err != nil || changed > 0 {
			return err
		}
	}
	return errors.New("chat binding changed while recording its skipped event")
}

func (s *SQLiteStore) DeleteChatBinding(ctx context.Context, workspace, connection, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM chat_bindings WHERE workspace_key=? AND connection_id=? AND id=?`, workspace, connection, id)
	return err
}

func (s *SQLiteStore) UpdateChatPersonalDelivery(ctx context.Context, workspace, connection string, item domain.ChatIdentity, state string) error {
	before := []byte(item.StoredPayload)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(before, &fields); err != nil {
		return err
	}
	delete(fields, "personalDelivery")
	if state != "" {
		fields["personalDelivery"], _ = json.Marshal(state)
	}
	after, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{after, workspace, connection, item.UserID, item.OpenID, before})
	_, err = s.db.ExecContext(ctx, `UPDATE chat_identities SET payload=? WHERE workspace_key=? AND connection_id=? AND user_id=? AND open_id=? AND payload=?`+filter, args...)
	return err
}

func (s *SQLiteStore) PutChatIdentity(ctx context.Context, workspace, connection string, item domain.ChatIdentity) error {
	if !validChatKey(workspace, connection, item.UserID, item.OpenID, item.TenantKey) {
		return ErrIssueQuery
	}
	raw, err := json.Marshal(persistedChatIdentity{item, item.AuthProvider, item.AuthIssuer, item.MFAVerifiedAt, item.AuthenticatedAt})
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = chatRequireConnection(ctx, tx, workspace, connection, item.TenantKey); err != nil {
		return err
	}
	var owner string
	err = tx.QueryRowContext(ctx, `SELECT user_id FROM chat_identities WHERE connection_id=? AND open_id=?`, connection, item.OpenID).Scan(&owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && owner != item.UserID {
		return ErrAuthForbidden
	}
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT user_id FROM chat_identities WHERE workspace_key=? AND connection_id=? AND user_id=?`, workspace, connection, item.UserID).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `INSERT INTO chat_identities(workspace_key,connection_id,user_id,open_id,payload) VALUES(?,?,?,?,?)`, workspace, connection, item.UserID, item.OpenID, raw)
	} else if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE chat_identities SET open_id=?,payload=? WHERE workspace_key=? AND connection_id=? AND user_id=?`, item.OpenID, raw, workspace, connection, item.UserID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func chatRequireConnection(ctx context.Context, tx *sqlTx, workspace, connection, tenant string) error {
	query := `SELECT tenant_key FROM chat_integrations WHERE workspace_key=? AND connection_id=?`
	if tx.dialect != "sqlite" {
		query += ` FOR UPDATE`
	}
	var actual string
	err := tx.QueryRowContext(ctx, query, workspace, connection).Scan(&actual)
	if err != nil {
		return err
	}
	if tenant != "" && tenant != actual {
		return ErrAuthForbidden
	}
	return nil
}

func (s *SQLiteStore) ChatIdentityForUser(ctx context.Context, workspace, connection, userID string) (domain.ChatIdentity, error) {
	return s.chatIdentity(ctx, workspace, connection, "user_id", userID)
}
func (s *SQLiteStore) ChatIdentityForOpenID(ctx context.Context, workspace, connection, openID string) (domain.ChatIdentity, error) {
	return s.chatIdentity(ctx, workspace, connection, "open_id", openID)
}
func (s *SQLiteStore) chatIdentity(ctx context.Context, workspace, connection, field, value string) (domain.ChatIdentity, error) {
	var raw []byte
	var saved persistedChatIdentity
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, connection, value})
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM chat_identities WHERE workspace_key=? AND connection_id=? AND `+field+`=?`+filter, args...).Scan(&raw)
	if err == nil {
		err = json.Unmarshal(raw, &saved)
	}
	item := saved.ChatIdentity
	item.AuthProvider = saved.AuthProvider
	item.AuthIssuer = saved.AuthIssuer
	item.MFAVerifiedAt = saved.MFAVerifiedAt
	item.AuthenticatedAt = saved.AuthenticatedAt
	item.StoredPayload = string(raw)
	return item, err
}

type persistedChatIdentity struct {
	domain.ChatIdentity
	AuthProvider    string     `json:"authProvider"`
	AuthIssuer      string     `json:"authIssuer"`
	MFAVerifiedAt   *time.Time `json:"mfaVerifiedAt,omitempty"`
	AuthenticatedAt time.Time  `json:"authenticatedAt"`
}

func (s *SQLiteStore) DeleteChatIdentity(ctx context.Context, workspace, connection, userID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM connector_secrets WHERE id IN (SELECT id FROM chat_actions WHERE workspace_key=? AND connection_id=? AND user_id=? AND id LIKE 'chat_oauth_%')`, workspace, connection, userID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM chat_actions WHERE workspace_key=? AND connection_id=? AND user_id=?`, workspace, connection, userID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM chat_identities WHERE workspace_key=? AND connection_id=? AND user_id=?`, workspace, connection, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// revokeChatIdentities removes every chat platform binding of a member, in all
// workspaces. A binding carries the authentication of the session that
// consented to it, so revoking sessions or resetting a password must end it too.
func revokeChatIdentities(ctx context.Context, exec chatJobExecer, userID string) error {
	if userID == "" {
		return nil
	}
	_, err := exec.ExecContext(ctx, `DELETE FROM chat_identities WHERE user_id=?`, userID)
	return err
}

func (s *SQLiteStore) PutChatAction(ctx context.Context, item domain.ChatAction) error {
	if !validChatKey(item.ID, item.WorkspaceKey, item.ConnectionID) || len(item.Payload) > 65536 || !item.ExpiresAt.After(time.Now()) || item.ExpiresAt.After(time.Now().Add(31*24*time.Hour)) {
		return ErrIssueQuery
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO chat_actions(id,workspace_key,connection_id,user_id,expires_at,payload) SELECT ?,?,?,?,?,? WHERE EXISTS(SELECT 1 FROM chat_integrations WHERE workspace_key=? AND connection_id=?) ON CONFLICT(id) DO NOTHING`, item.ID, item.WorkspaceKey, item.ConnectionID, item.UserID, item.ExpiresAt.UnixMilli(), raw, item.WorkspaceKey, item.ConnectionID)
	return err
}
func (s *SQLiteStore) GetChatAction(ctx context.Context, workspace, connection, id string) (domain.ChatAction, error) {
	var raw []byte
	var item domain.ChatAction
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, connection, id, time.Now().UnixMilli()})
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM chat_actions WHERE workspace_key=? AND connection_id=? AND id=? AND expires_at>?`+filter, args...).Scan(&raw)
	if err == nil {
		err = decodeChatRecord(raw, &item)
	}
	return item, err
}
func (s *SQLiteStore) ConsumeChatAction(ctx context.Context, workspace, connection, id string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM chat_actions WHERE workspace_key=? AND connection_id=? AND id=? AND expires_at>?`, workspace, connection, id, time.Now().UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (s *SQLiteStore) UpdateChatAction(ctx context.Context, item domain.ChatAction) error {
	if len(item.Payload) > 65536 || !json.Valid(item.Payload) {
		return ErrIssueQuery
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE chat_actions SET payload=? WHERE workspace_key=? AND connection_id=? AND id=? AND expires_at>?`, raw, item.WorkspaceKey, item.ConnectionID, item.ID, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *SQLiteStore) PutChatMessage(ctx context.Context, item domain.ChatMessage) error {
	if !validChatKey(item.ID, item.WorkspaceKey, item.ConnectionID, item.ChatID, item.MessageID, item.IssueID) {
		return ErrIssueQuery
	}
	item.UpdatedAt = time.Now().UTC()
	if item.CreatedAt.IsZero() {
		item.CreatedAt = item.UpdatedAt
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = chatRequireConnection(ctx, tx, item.WorkspaceKey, item.ConnectionID, ""); err != nil {
		return err
	}
	var existing []byte
	err = tx.QueryRowContext(ctx, `SELECT payload FROM chat_messages WHERE workspace_key=? AND connection_id=? AND message_id=?`, item.WorkspaceKey, item.ConnectionID, item.MessageID).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		raw, e := json.Marshal(item)
		if e != nil {
			return e
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO chat_messages(id,workspace_key,connection_id,message_id,issue_id,created_at,payload) VALUES(?,?,?,?,?,?,?)`, item.ID, item.WorkspaceKey, item.ConnectionID, item.MessageID, item.IssueID, item.CreatedAt.UnixMilli(), raw)
	} else if err == nil {
		var previous domain.ChatMessage
		if e := json.Unmarshal(existing, &previous); e != nil {
			return e
		}
		item.CreatedAt = previous.CreatedAt
		item.ID = previous.ID
		raw, e := json.Marshal(item)
		if e != nil {
			return e
		}
		_, err = tx.ExecContext(ctx, `UPDATE chat_messages SET issue_id=?,payload=? WHERE workspace_key=? AND connection_id=? AND message_id=?`, item.IssueID, raw, item.WorkspaceKey, item.ConnectionID, item.MessageID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) ChatMessagesForIssue(ctx context.Context, workspace, connection, issueID string) ([]domain.ChatMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM chat_messages WHERE workspace_key=? AND connection_id=? AND issue_id=? AND created_at>=? ORDER BY created_at DESC,id LIMIT 100`, workspace, connection, issueID, time.Now().Add(-14*24*time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []domain.ChatMessage{}
	for rows.Next() {
		var raw []byte
		var item domain.ChatMessage
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
func (s *SQLiteStore) ChatMessage(ctx context.Context, workspace, connection, messageID string) (domain.ChatMessage, error) {
	var raw []byte
	var item domain.ChatMessage
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM chat_messages WHERE workspace_key=? AND connection_id=? AND message_id=?`, workspace, connection, messageID).Scan(&raw)
	if err == nil {
		err = json.Unmarshal(raw, &item)
	}
	return item, err
}

func (s *SQLiteStore) EnqueueChatJob(ctx context.Context, item domain.ChatJob) (bool, error) {
	return s.enqueueChatJob(ctx, s.db, item)
}

type chatJobExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *SQLiteStore) enqueueChatJob(ctx context.Context, exec chatJobExecer, item domain.ChatJob) (bool, error) {
	if !validChatKey(item.ID, item.WorkspaceKey, item.ConnectionID, item.Kind, item.DedupKey) || len(item.Payload) > 1<<20 || !json.Valid(item.Payload) {
		return false, ErrIssueQuery
	}
	if item.RunAt.IsZero() {
		item.RunAt = time.Now().UTC()
	}
	filter, args := s.deliveryOwnerFilter(ctx, item.WorkspaceKey, []any{item.ID, item.WorkspaceKey, item.ConnectionID, item.Kind, item.DedupKey, []byte(item.Payload), item.RunAt.UnixMilli(), item.WorkspaceKey, item.ConnectionID})
	result, err := exec.ExecContext(ctx, `INSERT INTO chat_jobs(id,workspace_key,connection_id,kind,dedup_key,payload,status,attempts,run_at,lease_until,last_error) SELECT ?,?,?,?,?,?,'pending',0,?,0,'' WHERE EXISTS(SELECT 1 FROM chat_integrations WHERE workspace_key=? AND connection_id=?)`+filter+` ON CONFLICT DO NOTHING`, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// EnqueueChatJobAfterCooldown admits one job per scope and elapsed interval,
// atomically with the queue write so a failed enqueue does not consume the slot.
func (s *SQLiteStore) EnqueueChatJobAfterCooldown(ctx context.Context, item domain.ChatJob, scope string, interval time.Duration) (bool, error) {
	if !validChatKey(scope) || interval < time.Millisecond || item.RunAt.IsZero() {
		return false, ErrIssueQuery
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO chat_request_limits(scope_key,next_at) VALUES(?,0) ON CONFLICT DO NOTHING`, scope); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE chat_request_limits SET next_at=? WHERE scope_key=? AND next_at<=?`, item.RunAt.Add(interval).UnixMilli(), scope, item.RunAt.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	inserted, err := s.enqueueChatJob(ctx, tx, item)
	if err != nil || !inserted {
		return false, err
	}
	return true, tx.Commit()
}

func (s *SQLiteStore) ClaimChatJobs(ctx context.Context, workspace, kind string, limit int, now time.Time) ([]domain.ChatJob, error) {
	jobs, _, err := s.ClaimChatJobBatch(ctx, workspace, kind, limit, now)
	return jobs, err
}

// ClaimChatJobBatch also reports whether an expired reply was closed.
// A closed reply takes a slot in the selection but yields no job to run.
func (s *SQLiteStore) ClaimChatJobBatch(ctx context.Context, workspace, kind string, limit int, now time.Time) ([]domain.ChatJob, bool, error) {
	limit = max(1, min(limit, 100))
	if _, err := s.db.ExecContext(ctx, `UPDATE chat_jobs SET status='failed',last_error=CASE WHEN kind='personal' AND last_error LIKE '%is unconfirmed.%' THEN last_error ELSE 'Attempt limit reached after expired worker lease' END,lease_until=0,run_at=? WHERE workspace_key=? AND kind=? AND kind<>'dm_reply' AND status='processing' AND attempts>=8 AND lease_until<=?`, now.UnixMilli(), workspace, kind, now.UnixMilli()); err != nil {
		return nil, false, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,connection_id,dedup_key,payload,status,attempts,run_at,lease_until,last_error FROM chat_jobs WHERE workspace_key=? AND kind=? AND (attempts<8 OR kind='dm_reply') AND run_at<=? AND (status='pending' OR (status='processing' AND lease_until<=?)) ORDER BY run_at,id LIMIT ?`, workspace, kind, now.UnixMilli(), now.UnixMilli(), limit)
	if err != nil {
		return nil, false, err
	}
	var candidates []domain.ChatJob
	for rows.Next() {
		item := domain.ChatJob{WorkspaceKey: workspace, Kind: kind}
		var run, lease int64
		if err = rows.Scan(&item.ID, &item.ConnectionID, &item.DedupKey, &item.Payload, &item.Status, &item.Attempts, &run, &lease, &item.LastError); err != nil {
			rows.Close()
			return nil, false, err
		}
		item.RunAt = time.UnixMilli(run)
		item.LeaseUntil = time.UnixMilli(lease)
		candidates = append(candidates, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, false, err
	}
	claimed := []domain.ChatJob{}
	closedReply := false
	for _, item := range candidates {
		if kind == "dm_reply" && item.Status == "processing" && item.Attempts >= 8 {
			// An unfinished agent run still needs a successor to reconcile it.
			var reply struct {
				Started bool
				Final   json.RawMessage
			}
			if json.Unmarshal(item.Payload, &reply) != nil || !reply.Started || reply.Final != nil {
				if err := s.FinishChatJob(ctx, item, "failed", time.Time{}, "Attempt limit reached after expired worker lease"); err != nil {
					return nil, false, err
				}
				closedReply = true
				continue
			}
		}
		lease := now.Add(time.Minute).UnixMilli()
		result, err := s.db.ExecContext(ctx, `UPDATE chat_jobs SET status='processing',attempts=attempts+1,lease_until=? WHERE id=? AND workspace_key=? AND attempts=? AND run_at<=? AND (status='pending' OR (status='processing' AND lease_until<=?))`, lease, item.ID, workspace, item.Attempts, now.UnixMilli(), now.UnixMilli())
		if err != nil {
			return nil, false, err
		}
		n, _ := result.RowsAffected()
		if n == 1 {
			item.Status = "processing"
			item.Attempts++
			item.LeaseUntil = time.UnixMilli(lease)
			claimed = append(claimed, item)
		}
	}
	return claimed, closedReply, nil
}

// Seven waits of 10, 20, …, 640 seconds plus the same jitter on each wait.
func (s *SQLiteStore) PersonalChatDeadline(ctx context.Context, job domain.ChatJob, id, uuid string) (time.Time, time.Time, error) {
	var claimed string
	var limit sql.NullInt64
	filter, args := s.deliveryOwnerFilter(ctx, job.WorkspaceKey, []any{uuid + ":" + job.ID, job.WorkspaceKey, id})
	err := s.db.QueryRowContext(ctx, `SELECT `+s.jsonText("data", "updatedAt")+`,(SELECT next_at FROM chat_request_limits WHERE scope_key=?)
		FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' AND resource_id='' AND id=?`+filter, args...).Scan(&claimed, &limit)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	at, err := time.Parse(time.RFC3339Nano, claimed)
	until := at.Add((1270 + 7*time.Duration(job.ID[len(job.ID)-1]%5)) * time.Second)
	if limit.Valid && time.UnixMilli(limit.Int64).Before(until) {
		until = time.UnixMilli(limit.Int64)
	}
	return at, until, err
}

func (s *SQLiteStore) FinishChatJob(ctx context.Context, item domain.ChatJob, status string, runAt time.Time, lastError string) error {
	attempt := ""
	if status == "deferred" && item.Kind == "personal" && item.Attempts > 0 {
		status, lastError, attempt = "pending", item.LastError, ",attempts=attempts-1"
	} else if status != "pending" && status != "completed" && status != "failed" {
		return ErrIssueQuery
	} else if item.Attempts >= 8 && status == "pending" && item.Kind != "dm_reply" {
		status = "failed"
	}
	if status != "pending" {
		runAt = time.Now().UTC()
	}
	lastError = storableText(lastError, 1000) // VARCHAR(1000); bytes <= characters
	filter, args := s.deliveryOwnerFilter(ctx, item.WorkspaceKey, []any{status, runAt.UnixMilli(), lastError, item.ID, item.WorkspaceKey, item.ConnectionID, item.LeaseUntil.UnixMilli(), item.Attempts})
	result, err := s.db.ExecContext(ctx, `UPDATE chat_jobs SET status=?,run_at=?,lease_until=0,last_error=?`+attempt+` WHERE id=? AND workspace_key=? AND connection_id=? AND status='processing' AND lease_until=? AND attempts=?`+filter, args...)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n != 1 {
		return errors.New("chat job claim no longer owned")
	}
	return nil
}

// PurgeChatHistory removes a bounded page from each retention class. Completed
// inbox IDs survive at least 30 days so delayed platform retries stay deduped.
func (s *SQLiteStore) PurgeChatHistory(ctx context.Context, now time.Time) error {
	if err := s.purgeChatMutationReceipts(ctx, now); err != nil {
		return err
	}
	if err := s.purgeChatThreads(ctx, now); err != nil {
		return err
	}
	classes := []struct {
		table, key, predicate string
		before                int64
	}{
		{"chat_actions", "id", "expires_at<=?", now.UnixMilli()},
		{"chat_reply_leases", "thread_key", "lease_until<=? AND NOT EXISTS(SELECT 1 FROM chat_jobs WHERE id=chat_reply_leases.job_id AND status IN ('pending','processing'))", now.UnixMilli()},
		{"chat_jobs", "id", "status IN ('completed','failed') AND run_at<?", now.Add(-30 * 24 * time.Hour).UnixMilli()},
		{"chat_messages", "id", "created_at<?", now.Add(-30 * 24 * time.Hour).UnixMilli()},
		{"chat_request_limits", "scope_key", "next_at<? AND NOT EXISTS(SELECT 1 FROM chat_jobs WHERE id=substr(chat_request_limits.scope_key,34) AND status IN ('pending','processing'))", now.Add(-24 * time.Hour).UnixMilli()},
	}
	for _, item := range classes {
		rows, err := s.db.QueryContext(ctx, `SELECT `+item.key+` FROM `+item.table+` WHERE `+item.predicate+` LIMIT 500`, item.before)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			continue
		}
		if item.table == "chat_actions" {
			for _, id := range ids {
				if strings.HasPrefix(id, "chat_oauth_") {
					if err = s.DeleteConnectorSecret(ctx, id); err != nil {
						return err
					}
				}
			}
		}
		clause, args := bindList(item.key, ids)
		if _, err = s.db.ExecContext(ctx, `DELETE FROM `+item.table+` WHERE `+clause+` AND `+item.predicate, append(args, item.before)...); err != nil {
			return err
		}
	}
	return nil
}

func ChatRecordID(parts ...string) string {
	return fmt.Sprintf("chat_%x", sha256.Sum256([]byte(strings.Join(parts, "\x00"))))
}

// ChatMessageRetryDeadline reserves five minutes for clock differences.
// The 32-character message UUID and separator precede the job ID so
// PurgeChatHistory can retain the deadline across a delayed lease takeover.
func (s *SQLiteStore) ChatMessageRetryDeadline(ctx context.Context, jobID, uuid string, now time.Time) (time.Time, error) {
	scope := uuid + ":" + jobID
	if len(uuid) != 32 || !validChatKey(jobID, scope) {
		return time.Time{}, ErrIssueQuery
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO chat_request_limits(scope_key,next_at) VALUES(?,?) ON CONFLICT(scope_key) DO NOTHING`, scope, now.Add(55*time.Minute).UnixMilli())
	if err != nil {
		return time.Time{}, err
	}
	var until int64
	if err := s.db.QueryRowContext(ctx, `SELECT next_at FROM chat_request_limits WHERE scope_key=?`, scope).Scan(&until); err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(until), nil
}

// DeferChatRequests shares the platform's retry time across workers and new notices.
func (s *SQLiteStore) DeferChatRequests(ctx context.Context, scope string, until time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_request_limits SET next_at=? WHERE scope_key=? AND next_at<?`, until.UnixMilli(), scope, until.UnixMilli())
	return err
}

// ReserveChatRequest serializes an application's outbound message requests
// across replicas. The conservative application-wide limit also protects the
// platform's lower per-group quota without storing group membership data.
func (s *SQLiteStore) ReserveChatRequest(ctx context.Context, scope string, interval time.Duration, now time.Time) (time.Time, error) {
	if !validChatKey(scope) || interval < time.Millisecond {
		return time.Time{}, ErrIssueQuery
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO chat_request_limits(scope_key,next_at) VALUES(?,?) ON CONFLICT(scope_key) DO NOTHING`, scope, now.Add(interval).UnixMilli())
	if err != nil {
		return time.Time{}, err
	}
	n, _ := result.RowsAffected()
	if n == 1 {
		return now, nil
	}
	for attempt := 0; attempt < 16; attempt++ {
		var previous int64
		if err = s.db.QueryRowContext(ctx, `SELECT next_at FROM chat_request_limits WHERE scope_key=?`, scope).Scan(&previous); err != nil {
			return time.Time{}, err
		}
		next := max(now.UnixMilli(), previous)
		if next > now.Add(15*time.Second).UnixMilli() {
			return time.UnixMilli(next), errors.New("Chat message rate queue is full")
		}
		result, err = s.db.ExecContext(ctx, `UPDATE chat_request_limits SET next_at=? WHERE scope_key=? AND next_at=?`, next+interval.Milliseconds(), scope, previous)
		if err != nil {
			return time.Time{}, err
		}
		n, _ = result.RowsAffected()
		if n == 1 {
			return time.UnixMilli(next), nil
		}
	}
	return time.Time{}, errors.New("Chat message rate reservation busy")
}
