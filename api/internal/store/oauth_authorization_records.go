package store

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func oauthPolicyMetadata(ctx context.Context, tx metadataReader, workspace, lock string) (domain.Bootstrap, error) {
	return readOAuthPolicy(ctx, tx, workspace, "field='oauthApplications'", nil, lock)
}

func (s *SQLiteStore) oauthCredentialPolicy(ctx context.Context, workspace, clientID string) (domain.Bootstrap, error) {
	var policy domain.Bootstrap
	var err error
	switch {
	case s.dialect == "mysql":
		query, args := mysqlOAuthCredentialPolicyQuery(workspace, clientID)
		policy, err = decodeOAuthPolicy(s.db.QueryContext(ctx, query, args...))
	case ctx.Value(pollingCredentialKey{}) == true:
		clause := "(field='oauthApplications' AND " + s.jsonText("data", "clientId") + "=?)"
		policy, err = readOAuthPolicy(ctx, s.db, workspace, clause, []any{clientID}, "")
	default:
		policy, err = oauthPolicyMetadata(ctx, s.db, workspace, "")
	}
	policy.OAuthApplications = slices.DeleteFunc(policy.OAuthApplications, func(app domain.OAuthApplication) bool { return app.ClientID != clientID })
	return policy, err
}

func mysqlOAuthCredentialPolicyQuery(workspace, clientID string) (string, []any) {
	const selectRow = `SELECT field,record_key,data FROM `
	const settings = selectRow + `workspace_metadata_records WHERE workspace_key=? AND `
	const apps = selectRow + `workspace_metadata_records FORCE INDEX (` + mysqlOAuthClientIndexName + `) WHERE workspace_key=? AND field='oauthApplications' AND `
	// Preserve application precedence by record key, including legacy rows
	// whose client ID only the Go decoder can establish.
	return settings + `field='workspaceSettings' AND record_key='reviewThirdPartyApplications' UNION ALL ` +
			settings + `field='settings' AND record_key='applicationPolicies' UNION ALL ` +
			apps + `oauth_client_digest=UNHEX(SHA2(?,256)) UNION ALL ` +
			apps + `oauth_client_digest IS NULL ORDER BY field,record_key`,
		[]any{workspace, workspace, workspace, clientID, workspace}
}

func (s *SQLiteStore) oauthClientLookup(client, clientID string) (table, predicate string, args []any) {
	table = "workspace_metadata_records"
	predicate = s.metadataRecordKeyEquals(client, "?")
	args = []any{clientID}
	if s.dialect == "mysql" && clientID != "" {
		table += " FORCE INDEX (" + mysqlOAuthClientIndexName + ")"
		predicate = "(oauth_client_digest=UNHEX(SHA2(?,256)) OR oauth_client_digest IS NULL) AND " + predicate
		args = append(args, clientID)
	}
	return table, predicate, args
}

func readOAuthPolicy(ctx context.Context, tx metadataReader, workspace, appClause string, args []any, lock string) (domain.Bootstrap, error) {
	if writer, ok := tx.(*sqlTx); ok && lock != "" {
		lock = " ORDER BY " + rowLockOrder(writer.dialect, "field,record_key") + lock
	}
	return decodeOAuthPolicy(tx.QueryContext(ctx, `SELECT field,record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND ((field='workspaceSettings' AND record_key='reviewThirdPartyApplications') OR (field='settings' AND record_key='applicationPolicies') OR `+appClause+`)`+lock, append([]any{workspace}, args...)...))
}

func decodeOAuthPolicy(rows *sql.Rows, err error) (domain.Bootstrap, error) {
	data := domain.Bootstrap{Settings: map[string]any{}}
	if err != nil {
		return data, err
	}
	defer rows.Close()
	for rows.Next() {
		var field, id string
		var raw []byte
		if err := rows.Scan(&field, &id, &raw); err != nil {
			return data, err
		}
		if field == "oauthApplications" {
			var app domain.OAuthApplication
			err = json.Unmarshal(raw, &app)
			app.ClientSecret = ""
			data.OAuthApplications = append(data.OAuthApplications, app)
		} else if field == "workspaceSettings" {
			err = json.Unmarshal(raw, &data.WorkspaceSettings.ReviewThirdPartyApplications)
		} else {
			var value any
			err = json.Unmarshal(raw, &value)
			data.Settings[id] = value
		}
		if err != nil {
			return data, err
		}
	}
	return data, rows.Err()
}

func (tx *sqlTx) lockSQLiteOAuthWriter(ctx context.Context) error {
	if tx.dialect != "sqlite" {
		return nil
	}
	// Credential activity uses its own connection. Take the SQLite write lock
	// before reading policy so activity cannot invalidate the write snapshot.
	err := tx.beginRecordJournal(ctx)
	if err == nil && tx.journalToken == "" {
		// The journal context table exists even when journaling is disabled.
		// An empty UPDATE takes the same lock without changing its row.
		_, err = tx.ExecContext(ctx, `UPDATE record_journal_context SET tx_id=tx_id WHERE 0`)
	}
	if sqliteBusy(err) {
		return errors.Join(ErrDatabaseWriteBusy, err)
	}
	return PreWriteDatabaseError(err)
}

func returnOAuthConflict(err error) error { return err }

const oauthPolicyRows = "field='oauthApplications' OR (field='settings' AND record_key='applicationPolicies') OR (field='workspaceSettings' AND record_key='reviewThirdPartyApplications')"

func oauthRecordMatch(tx *sqlTx) string { return labelReferenceText(tx.dialect) + " LIKE ? ESCAPE '!'" }

func lockApplicationRows(ctx context.Context, tx *sqlTx, a domain.ApplicationInstallation) error {
	match := oauthRecordMatch(tx)
	where := "(field='users' AND record_key=?)"
	args := []any{a.UserID, labelReferencePattern(a.ClientID), labelReferencePattern(a.UserID)}
	if a.Active {
		where += " OR (field='oauthAuthorizations' AND " + match + " AND " + match + ") OR " + oauthPolicyRows
	} else {
		where += " OR (field='oauthAuthorizations' AND (" + match + " OR " + match + ")) OR (field='apiKeys' AND " + match + ")"
		args = append(args, labelReferencePattern(a.UserID))
	}
	if err := lockMetadataRowsBeforeEpoch(ctx, tx, a.WorkspaceKey, where, args...); err != nil || tx.dialect == "sqlite" {
		return err
	}
	if _, err := tx.lockRecordVersions(a.WorkspaceKey, []RecordKey{{"@core", "root"}, {"users", a.UserID}}, true); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,'users',0) ON CONFLICT(workspace_key,field) DO UPDATE SET version=metadata_field_versions.version", a.WorkspaceKey)
	return err
}

// The legacy metadata writer replaces absent rows, so these targeted writes must
// share its lock until both SQL and the immutable cache replacement are visible.
func (s *SQLiteStore) oauthMetadataTransaction(ctx context.Context, workspace string, mutate func(*sqlTx, string, domain.Bootstrap) (domain.Bootstrap, error)) error {
	if s.BoundedMetadataEnabled() {
		return s.boundedOAuthMetadataTransaction(ctx, workspace, mutate)
	}
	write := func(ctx context.Context) error {
		tx, err := s.lockWorkspaceWritesTx(ctx)
		if err != nil {
			return err
		}
		defer s.unlockWorkspaceWrites()
		defer tx.Rollback()
		current, ok := s.workspaces[workspace]
		if !ok {
			return ErrAuthForbidden
		}
		if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
			return err
		}
		lock := ""
		if s.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		next, err := mutate(tx, lock, current)
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		// The callback wrote workspace_metadata_records itself (an app user,
		// API keys, grants), so the shared copy of those rows is stale: drop
		// it, or a reload on any server (a peer applying this change, or the
		// next mutation's reload under the coordinator) reads the old rows and
		// loses the change, e.g. an installed app no longer accepts
		// delegation there.
		s.dropMetadataCache(ctx, workspace)
		s.setWorkspaceLocked(workspace, next)
		return nil
	}
	apply := func() error { return mutationAttempts(ctx, fullMutationAttempts, write, returnOAuthConflict) }
	for attempt := 1; ; attempt++ {
		var err error
		if s.coordinator != nil {
			err = s.coordinator.WithWorkspaceLock(ctx, workspace, apply)
		} else {
			err = apply()
		}
		if attempt >= fullMutationAttempts || !retryCredentialPlan(ctx, err, attempt) {
			return err
		}
	}
}

func ensureOAuthMetadataShape(ctx context.Context, tx *sqlTx, workspace, field, shape, lock string) error {
	if tx.dialect != "sqlite" && slices.Contains(tx.oauthArrays, field) {
		return nil
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_states WHERE workspace_key=?`+lock, workspace).Scan(&raw); err != nil {
		return err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return err
	}
	shapes := map[string]string{}
	if err := json.Unmarshal(root[metadataCollectionsKey], &shapes); err != nil {
		return err
	}
	if shapes[field] == shape {
		return nil
	}
	if value := bytes.TrimSpace(root[field]); shapes[field] == "" && len(value) > 0 && !bytes.Equal(value, []byte("null")) &&
		!bytes.Equal(value, []byte("[]")) && !bytes.Equal(value, []byte("{}")) {
		// Entries kept inline would be replaced by an empty collection.
		return ErrMetadataFieldInline
	}
	shapes[field] = shape
	var err error
	root[metadataCollectionsKey], err = json.Marshal(shapes)
	if err != nil {
		return err
	}
	if shape == "array" {
		root[field] = json.RawMessage(`[]`)
	} else {
		root[field] = json.RawMessage(`{}`)
	}
	raw, err = json.Marshal(root)
	if err != nil {
		return err
	}
	// The root JSON is parsed in SQL, where PostgreSQL refuses \u0000.
	raw = StripJSONNUL(raw)
	_, err = tx.ExecContext(ctx, `UPDATE workspace_states SET data=? WHERE workspace_key=?`, raw, workspace)
	return err
}

func oauthRecordEvent(ctx context.Context, tx *sqlTx, workspaceID, eventType, id string, values ...any) (domain.DomainEvent, error) {
	now := time.Now().UTC()
	event := domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: id, Payload: json.RawMessage(`null`), CreatedAt: now}
	if len(values) > 0 {
		payload, err := json.Marshal(values[0])
		if err != nil {
			return event, err
		}
		event.Payload = payload
	}
	_, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: id, Payload: []byte(event.Payload), PreviousValues: []byte(nil), CreatedAt: now.Format(time.RFC3339Nano), WorkspaceID: workspaceID})
	return event, err
}

func (s *SQLiteStore) publishOAuthRecordEvent(workspace string, event domain.DomainEvent) {
	if sink := s.webhook(); sink != nil {
		sink(workspace, event)
	}
	if sink := s.realtime(); sink != nil && !domain.RoutineCredentialEvent(event.Type) {
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, CreatedAt: event.CreatedAt})
	}
}

func (s *SQLiteStore) CreateOAuthAuthorizationGrant(ctx context.Context, code string, grant domain.OAuthAuthorizationCode, authorization domain.OAuthAuthorization, approved func(*domain.Bootstrap, string, []string) bool) (domain.OAuthAuthorizationCode, error) {
	var event domain.DomainEvent
	initial, proposed := grant, authorization
	err := s.oauthMetadataTransaction(ctx, grant.WorkspaceKey, func(tx *sqlTx, lock string, current domain.Bootstrap) (domain.Bootstrap, error) {
		grant, authorization = initial, proposed
		tx.oauthArrays = []string{"oauthAuthorizations"}
		if grant.Actor == "app" {
			client, err := s.oauthClientInTransaction(ctx, tx, grant.ClientID)
			if err != nil {
				return current, err
			}
			if client.HomeWorkspaceKey != "" && !client.PublicEnabled && client.HomeWorkspaceKey != grant.WorkspaceKey {
				return current, ErrAuthForbidden
			}
			if client.AllowedScopes != nil && slices.ContainsFunc(grant.Scopes, func(scope string) bool { return !slices.Contains(client.AllowedScopes, scope) }) {
				return current, ErrAuthForbidden
			}
			var installed domain.ApplicationInstallation
			installation := domain.ApplicationInstallation{ClientID: grant.ClientID, Name: client.ClientName, AvatarURL: client.LogoURI, InstalledBy: grant.InstallerID, Scopes: grant.Scopes, TeamIDs: grant.TeamIDs, AllPublicTeams: grant.AllPublicTeams, WithoutRealtime: !grant.Realtime, Active: true}
			var previous []byte
			if findErr := tx.QueryRowContext(ctx, `SELECT data FROM application_installations WHERE workspace_key=? AND client_id=?`, grant.WorkspaceKey, grant.ClientID).Scan(&previous); findErr == nil {
				var old domain.ApplicationInstallation
				if err := json.Unmarshal(previous, &old); err != nil {
					return current, err
				}
				installation.WebhookURL = old.WebhookURL
				if old.Active {
					// Authorizing an installed application again ("Update
					// access", or "Continue" when nothing new is asked) adds
					// the requested scopes to the installed ones and keeps
					// its installer and team access. The
					// code (and so the token) carries every installed scope.
					installation.InstalledBy, installation.TeamIDs, installation.AllPublicTeams = old.InstalledBy, old.TeamIDs, old.AllPublicTeams
					installation.Scopes = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(old.Scopes), grant.Scopes...))))
					installation.WithoutRealtime = old.WithoutRealtime && !grant.Realtime
					grant.Scopes, grant.TeamIDs, grant.AllPublicTeams = slices.Clone(installation.Scopes), slices.Clone(old.TeamIDs), old.AllPublicTeams
					authorization.Scopes = slices.Clone(installation.Scopes)
				}
			} else if !errors.Is(findErr, sql.ErrNoRows) {
				return current, findErr
			}
			// The administrator authorizing now must be an active admin; the
			// installer named on an existing installation may not be anymore.
			if err := activeWorkspaceAdminTx(ctx, tx, lock, current.Workspace.ID, grant.InstallerID); err != nil {
				return current, err
			}
			current, installed, err = s.writeApplicationInstallationTx(ctx, tx, lock, current, installation, "")
			if err != nil {
				return current, err
			}
			grant.UserID = installed.UserID
			authorization.UserID = installed.UserID
			authorization.Actor = "app"
			authorization.InstallerID = grant.InstallerID
		}
		if err := oauthActiveMembership(ctx, tx, current.Workspace.ID, grant.UserID, lock); err != nil {
			return current, err
		}
		if grant.Actor != "app" {
			where := oauthPolicyRows + " OR (field='oauthAuthorizations' AND " + oauthRecordMatch(tx) + " AND " + oauthRecordMatch(tx) + ")"
			if err := lockMetadataRowsBeforeEpoch(ctx, tx, grant.WorkspaceKey, where, labelReferencePattern(grant.ClientID), labelReferencePattern(grant.UserID)); err != nil {
				return current, err
			}
		}
		policy, err := oauthPolicyMetadata(ctx, tx, grant.WorkspaceKey, lock)
		if err != nil {
			return current, err
		}
		if approved != nil && !approved(&policy, grant.ClientID, grant.Scopes) {
			return current, ErrAuthForbidden
		}
		rows, err := tx.QueryContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='oauthAuthorizations' AND `+oauthRecordMatch(tx)+` AND `+oauthRecordMatch(tx)+` ORDER BY collection_order,record_key`+lock, grant.WorkspaceKey, labelReferencePattern(grant.ClientID), labelReferencePattern(grant.UserID))
		if err != nil {
			return current, err
		}
		var existing *domain.OAuthAuthorization
		for rows.Next() {
			var raw []byte
			var candidate domain.OAuthAuthorization
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return current, err
			}
			if err := json.Unmarshal(raw, &candidate); err != nil {
				rows.Close()
				return current, err
			}
			if candidate.RevokedAt == nil && candidate.ClientID == grant.ClientID && candidate.UserID == grant.UserID && sameOAuthStringSet(candidate.Scopes, grant.Scopes) {
				existing = &candidate
				break
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return current, err
		}
		if existing != nil {
			authorization = *existing
		} else {
			authorization.ClientID = grant.ClientID
			authorization.UserID = grant.UserID
			authorization.Scopes = slices.Clone(grant.Scopes)
			if authorization.CreatedAt.IsZero() {
				authorization.CreatedAt = time.Now().UTC()
			}
			raw, err := json.Marshal(authorization)
			if err != nil {
				return current, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'oauthAuthorizations',?,?,?)`, grant.WorkspaceKey, authorization.ID, -authorization.CreatedAt.UnixMicro(), raw); err != nil {
				return current, err
			}
			if err := ensureOAuthMetadataShape(ctx, tx, grant.WorkspaceKey, "oauthAuthorizations", "array", lock); err != nil {
				return current, err
			}
		}
		grant.AuthorizationID = authorization.ID
		raw, err := json.Marshal(grant)
		if err != nil {
			return current, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_authorization_codes(code_hash,data,expires_at,created_at) VALUES(?,?,?,?)`, tokenHash(code), raw, formatStoredTime(grant.ExpiresAt), formatStoredTime(time.Now())); err != nil {
			return current, err
		}
		eventType := "oauth_authorization.created"
		if existing != nil {
			eventType = "oauth_authorization.reused"
		}
		event, err = oauthRecordEvent(ctx, tx, current.Workspace.ID, eventType, authorization.ID)
		if err != nil {
			return current, err
		}
		if err := oauthMetadataSelect(ctx, tx, &current, "oauthAuthorizations", []string{"ID"}, authorization.ID); err != nil {
			return current, err
		}
		if !slices.ContainsFunc(current.OAuthAuthorizations, func(item domain.OAuthAuthorization) bool { return item.ID == authorization.ID }) {
			current.OAuthAuthorizations = append([]domain.OAuthAuthorization{authorization}, current.OAuthAuthorizations...)
		}
		return current, nil
	})
	if err == nil {
		s.publishOAuthRecordEvent(grant.WorkspaceKey, event)
	}
	return grant, err
}

func oauthActiveMembership(ctx context.Context, tx *sqlTx, workspaceID, userID, lock string) error {
	var status string
	err := tx.QueryRowContext(ctx, `SELECT status FROM workspace_memberships WHERE workspace_id=? AND user_id=?`+lock, workspaceID, userID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != "active" {
		return ErrAuthForbidden
	}
	return err
}

func (s *SQLiteStore) RequestOAuthApplicationApproval(ctx context.Context, workspace, clientID string, mutate func(*domain.Bootstrap) error) error {
	var event domain.DomainEvent
	err := s.oauthMetadataTransaction(ctx, workspace, func(tx *sqlTx, lock string, current domain.Bootstrap) (domain.Bootstrap, error) {
		policy, err := oauthPolicyMetadata(ctx, tx, workspace, lock)
		if err != nil {
			return current, err
		}
		if err := mutate(&policy); err != nil {
			return current, err
		}
		raw, err := json.Marshal(policy.Settings["applicationPolicies"])
		if err != nil {
			return current, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'settings','applicationPolicies',0,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data`, workspace, raw); err != nil {
			return current, err
		}
		if err := ensureOAuthMetadataShape(ctx, tx, workspace, "settings", "map", lock); err != nil {
			return current, err
		}
		event, err = oauthRecordEvent(ctx, tx, current.Workspace.ID, "application_policy.updated", clientID)
		if err != nil {
			return current, err
		}
		current.Settings = maps.Clone(current.Settings)
		if current.Settings == nil {
			current.Settings = map[string]any{}
		}
		current.Settings["applicationPolicies"] = policy.Settings["applicationPolicies"]
		return current, nil
	})
	if err == nil {
		s.publishOAuthRecordEvent(workspace, event)
	}
	return err
}

// OAuthRevocation binds a browser request to its workspace and returns the
// authorization for audit only after the transaction commits.
type OAuthRevocation struct {
	WorkspaceID, SessionToken string
	Authorization             domain.OAuthAuthorization
}

func (s *SQLiteStore) RevokeOAuthAuthorizationRecords(ctx context.Context, workspace, id, userID string, browser ...*OAuthRevocation) error {
	var request *OAuthRevocation
	if len(browser) != 0 {
		request = browser[0]
	}
	point := request != nil && s.SmallRecordWritesEnabled()
	var event domain.DomainEvent
	var authorization domain.OAuthAuthorization
	apply := func(tx *sqlTx, lock string, current domain.Bootstrap) (domain.Bootstrap, error) {
		ctx := tx.context()
		var role string
		if request != nil {
			if current.Workspace.ID != request.WorkspaceID {
				return current, sql.ErrNoRows // The key names another workspace now.
			}
			if request.SessionToken != "" {
				deadline, err := lockSessionLifetime(ctx, tx, workspace, request.SessionToken, userID)
				if errors.Is(err, errSessionWorkspaceMissing) {
					return current, sql.ErrNoRows
				}
				if err != nil {
					return current, PreWriteDatabaseError(err)
				}
				tx.checkEditorDeadline = func() error { return checkDocumentDeadline(deadline) }
			}
			var status string
			err := tx.QueryRowContext(ctx, `SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?`+fenceLock(tx, false), current.Workspace.ID, userID).Scan(&role, &status)
			if role, err = activeMutationRole(role, status, err); err != nil {
				return current, err
			}
		}
		where := "(field='apiKeys' AND " + oauthRecordMatch(tx) + ") OR (field='oauthAuthorizations' AND record_key=?)"
		if err := lockMetadataRowsBeforeEpoch(ctx, tx, workspace, where, labelReferencePattern(id), id); err != nil {
			return current, err
		}
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='oauthAuthorizations' AND record_key=?`+lock, workspace, id).Scan(&raw); err != nil {
			return current, err
		}
		authorization = domain.OAuthAuthorization{}
		if err := json.Unmarshal(raw, &authorization); err != nil {
			return current, err
		}
		if authorization.ID != id {
			return current, sql.ErrNoRows
		}
		if authorization.UserID != userID {
			if request != nil {
				if !isWorkspaceAdminRole(role) {
					return current, sql.ErrNoRows
				}
			} else if err := activeWorkspaceAdminTx(ctx, tx, "", current.Workspace.ID, userID); err != nil {
				return current, err
			}
		}
		now := time.Now().UTC()
		authorization.RevokedAt = &now
		raw, err := json.Marshal(authorization)
		if err != nil {
			return current, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='oauthAuthorizations' AND record_key=?`, raw, workspace, id); err != nil {
			return current, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND `+oauthRecordMatch(tx)+` ORDER BY `+rowLockOrder(tx.dialect, "record_key")+lock, workspace, labelReferencePattern(id))
		if err != nil {
			return current, err
		}
		keys := map[string]domain.APIKey{}
		for rows.Next() {
			var item domain.APIKey
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return current, err
			}
			if err := json.Unmarshal(raw, &item); err != nil {
				rows.Close()
				return current, err
			}
			if item.AuthorizationID == id && item.RevokedAt == nil {
				item.RevokedAt = &now
				keys[item.ID] = item
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return current, err
		}
		for keyID, item := range keys {
			raw, err := json.Marshal(item)
			if err != nil {
				return current, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key=?`, raw, workspace, keyID); err != nil {
				return current, err
			}
		}
		// Refresh and code exchanges check the authorization row in their transaction;
		// revocation therefore blocks both without scanning historical token tables.
		event, err = oauthRecordEvent(ctx, tx, current.Workspace.ID, "oauth_authorization.revoked", id)
		if err != nil {
			return current, err
		}
		if point {
			current.OAuthAuthorizations = []domain.OAuthAuthorization{authorization}
			current.APIKeys = slices.Collect(maps.Values(keys))
			return current, nil
		}
		if err := oauthMetadataSelect(ctx, tx, &current, "oauthAuthorizations", []string{"ID"}, id); err != nil {
			return current, err
		}
		if len(keys) > 0 {
			if err := oauthMetadataSelect(ctx, tx, &current, "apiKeys", []string{"ID"}, slices.Collect(maps.Keys(keys))...); err != nil {
				return current, err
			}
		}
		current.OAuthAuthorizations = slices.Clone(current.OAuthAuthorizations)
		for i := range current.OAuthAuthorizations {
			if current.OAuthAuthorizations[i].ID == id {
				current.OAuthAuthorizations[i] = authorization
			}
		}
		if len(keys) > 0 {
			current.APIKeys = slices.Clone(current.APIKeys)
			for i := range current.APIKeys {
				if item, ok := keys[current.APIKeys[i].ID]; ok {
					current.APIKeys[i] = item
				}
			}
		}
		return current, nil
	}
	var err error
	if point {
		err = s.oauthCredentialWrite(ctx, workspace, true, apply)
	} else {
		err = s.oauthMetadataTransaction(ctx, workspace, apply)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return sql.ErrNoRows
	}
	if err == nil {
		if request != nil {
			request.Authorization = authorization
		}
		s.publishOAuthRecordEvent(workspace, event)
	}
	return err
}

// RevokeOAuthAccessToken is idempotent and only touches the credential matched
// by the secret-hash index. Recheck the hash after locking to handle rotation.
func (s *SQLiteStore) RevokeOAuthAccessToken(ctx context.Context, secretHash string) error {
	var workspace, id string
	err := s.db.QueryRowContext(ctx, `SELECT workspace_key,key_id FROM api_key_lookup WHERE secret_hash=? LIMIT 1`, secretHash).Scan(&workspace, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var event domain.DomainEvent
	err = s.oauthMetadataTransaction(ctx, workspace, func(tx *sqlTx, lock string, current domain.Bootstrap) (domain.Bootstrap, error) {
		event = domain.DomainEvent{}
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND record_key=?`+lock, workspace, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return current, nil
		}
		if err != nil {
			return current, err
		}
		var key domain.APIKey
		if err := json.Unmarshal(raw, &key); err != nil {
			return current, err
		}
		if subtle.ConstantTimeCompare([]byte(key.SecretHash), []byte(secretHash)) != 1 || key.RevokedAt != nil {
			return current, nil
		}
		now := time.Now().UTC()
		key.RevokedAt = &now
		raw, err = json.Marshal(key)
		if err != nil {
			return current, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key=?`, raw, workspace, id); err != nil {
			return current, err
		}
		event, err = oauthRecordEvent(ctx, tx, current.Workspace.ID, "oauth_token.revoked", id)
		if err != nil {
			return current, err
		}
		if err := oauthMetadataSelect(ctx, tx, &current, "apiKeys", []string{"ID"}, id); err != nil {
			return current, err
		}
		current.APIKeys = slices.Clone(current.APIKeys)
		for i := range current.APIKeys {
			if current.APIKeys[i].ID == id {
				current.APIKeys[i] = key
				break
			}
		}
		return current, nil
	})
	if err == nil && event.ID != "" {
		s.publishOAuthRecordEvent(workspace, event)
	}
	return err
}
