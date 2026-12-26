package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/telemetry"
)

// ExchangeOAuthGrant commits replacement credentials and consumption together.
// Invalid client/PKCE requests and storage failures leave the original usable.
//
// A consumed refresh token can be replayed for OAuthRefreshReplayGrace while
// its successor is unused: the replay issues a new access token and returns
// the same successor in grant.ReplayedRefreshToken. validateCode checks the
// authorization code; for refresh tokens it is optional and receives the
// stored grant decoded as a code (client and PKCE metadata only).
func (s *SQLiteStore) ExchangeOAuthGrant(ctx context.Context, kind, token, clientID, refreshToken string, key domain.APIKey, validateCode func(domain.OAuthAuthorizationCode) bool, approved func(*domain.Bootstrap, string, []string) bool) (domain.OAuthRefreshGrant, error) {
	table, identity, consumed := "oauth_refresh_tokens", "token_hash", "revoked_at"
	if kind == "authorization_code" {
		table, identity, consumed = "oauth_authorization_codes", "code_hash", "used_at"
	} else if kind != "refresh_token" {
		return domain.OAuthRefreshGrant{}, ErrAuthForbidden
	}
	hash := tokenHash(token)
	initialGrant := domain.OAuthRefreshGrant{}
	var initial []byte
	lookup := telemetry.Begin(ctx, telemetry.OAuthGrantLookup)
	err := s.db.QueryRowContext(ctx, "SELECT data FROM "+table+" WHERE "+identity+"=?", hash).Scan(&initial)
	if errors.Is(err, sql.ErrNoRows) {
		lookup.EndKind("missing")
	} else if err != nil {
		lookup.EndKind("storage_error")
	} else {
		lookup.EndKind("found")
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.OAuthRefreshGrant{}, ErrAuthForbidden
		}
		return domain.OAuthRefreshGrant{}, PreWriteDatabaseError(err)
	}
	if err := json.Unmarshal(initial, &initialGrant); err != nil {
		return domain.OAuthRefreshGrant{}, err
	}
	workspace := initialGrant.WorkspaceKey
	grant := initialGrant
	initialKey := key
	var event domain.DomainEvent
	replayed := ""
	point := s.SmallRecordWritesEnabled()
	transact := s.oauthMetadataTransaction
	if point {
		transact = s.oauthCredentialTransaction
	}
	transaction := telemetry.Begin(ctx, telemetry.OAuthGrantExchange)
	err = transact(ctx, workspace, func(tx *sqlTx, lock string, current domain.Bootstrap) (domain.Bootstrap, error) {
		// Use the transaction's context to enforce its deadline on statements.
		ctx := tx.context()
		replayed = ""
		grant, key, event = initialGrant, initialKey, domain.DomainEvent{}
		err := func() error {
			policyLock := lock
			if point && lock != "" {
				policyLock = " FOR SHARE"
			}
			if err := oauthActiveMembership(ctx, tx, current.Workspace.ID, grant.UserID, policyLock); err != nil {
				return err
			}
			var raw []byte
			var expiration string
			var used sql.NullString
			err := tx.measureWriteLock(ctx, func() error {
				return tx.QueryRowContext(ctx, "SELECT data,expires_at,"+consumed+" FROM "+table+" WHERE "+identity+"=?"+lock, hash).Scan(&raw, &expiration, &used)
			})
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrAuthForbidden
				}
				return err
			}
			expires, err := time.Parse(time.RFC3339Nano, expiration)
			if err != nil || !time.Now().UTC().Before(expires) {
				return ErrAuthForbidden
			}
			if used.Valid {
				if kind != "refresh_token" {
					return ErrAuthForbidden
				}
				successor, ok, err := oauthRefreshReplay(ctx, tx, token, lock)
				if err != nil {
					return err
				}
				if !ok {
					return ErrAuthForbidden
				}
				replayed = successor
			}
			if err := json.Unmarshal(raw, &grant); err != nil {
				return err
			}
			if grant.ClientID == "" || grant.ClientID != clientID || grant.WorkspaceKey != workspace || grant.UserID != initialGrant.UserID {
				return ErrAuthForbidden
			}
			if kind == "authorization_code" || validateCode != nil {
				var code domain.OAuthAuthorizationCode
				if err := json.Unmarshal(raw, &code); err != nil {
					return err
				}
				if validateCode == nil || !validateCode(code) {
					return ErrAuthForbidden
				}
			}
			supersede := kind == "authorization_code" && grant.Actor == "app"
			ordered := point && lock != ""
			if ordered && !supersede {
				if err := s.selectOAuthExchangeKeys(ctx, tx, &current, workspace, grant, false, lock); err != nil {
					return err
				}
			}
			var authorization domain.OAuthAuthorization
			if ordered {
				raw, err = s.lockExchangeAuthorization(ctx, tx, workspace, grant, supersede)
				// Only a newly matching application can be missing from the lock set.
				policyLock += " NOWAIT"
			} else {
				err = tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='oauthAuthorizations' AND record_key=?`+lock, workspace, grant.AuthorizationID).Scan(&raw)
			}
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrAuthForbidden
				}
				return err
			}
			if err := json.Unmarshal(raw, &authorization); err != nil {
				return err
			}
			if authorization.RevokedAt != nil || authorization.ClientID != grant.ClientID || authorization.UserID != grant.UserID || slices.ContainsFunc(grant.Scopes, func(scope string) bool { return !slices.Contains(authorization.Scopes, scope) }) {
				return ErrAuthForbidden
			}
			// Policy reads are narrow metadata rows, never issue/discussion hydration.
			var policy domain.Bootstrap
			if point {
				clause := "(field='oauthApplications' AND " + s.jsonText("data", "clientId") + "=?)"
				policy, err = readOAuthPolicy(ctx, tx, workspace, clause, []any{grant.ClientID}, policyLock)
				if ordered && err != nil {
					return deleteLockError(err)
				}
			} else {
				policy, err = oauthPolicyMetadata(ctx, tx, workspace, lock)
			}
			if err != nil {
				return err
			}
			if approved != nil && !approved(&policy, grant.ClientID, grant.Scopes) {
				return ErrAuthForbidden
			}
			if grant.Actor == "app" {
				var raw []byte
				var installation domain.ApplicationInstallation
				if err := tx.QueryRowContext(ctx, `SELECT data FROM application_installations WHERE workspace_key=? AND user_id=?`+lock, workspace, grant.UserID).Scan(&raw); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return ErrAuthForbidden
					}
					return err
				}
				if json.Unmarshal(raw, &installation) != nil || !installation.Active || slices.ContainsFunc(grant.Scopes, func(scope string) bool { return !slices.Contains(installation.Scopes, scope) }) {
					return ErrAuthForbidden
				}
			}
			key.CreatorID = grant.UserID
			key.SubjectUserID = grant.UserID
			key.IssuedByUserID = grant.UserID
			key.Actor = "user"
			key.GrantType = kind
			key.Scopes = slices.Clone(grant.Scopes)
			key.OAuthClientID = grant.ClientID
			key.AuthorizationID = grant.AuthorizationID
			if grant.FamilyID == "" {
				// A code exchange (or a refresh token minted before families
				// existed) starts a new chain.
				grant.FamilyID = "family_" + tokenHash(hash + key.ID)[:24]
			}
			key.RefreshFamilyID = grant.FamilyID
			if grant.Actor == "app" {
				key.IssuedByUserID = grant.InstallerID
				key.Actor = "app"
				key.TeamRestriction = "application"
			}
			// Access tokens live an hour and each exchange issues a new one, so
			// drop expired OAuth token rows instead of letting them pile up. Live
			// tokens stay: one authorization can back several client sessions.
			// An app installation holds one token chain at a time:
			// redeeming a new authorization code for an actor=app grant (after
			// "Authorize", "Update access" or "Continue") revokes the access and
			// refresh tokens issued to the app user before. Client-credentials
			// tokens are separate and stay.
			if supersede {
				if _, err := tx.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET revoked_at=? WHERE revoked_at IS NULL AND `+s.jsonText("data", "clientId")+`=? AND `+s.jsonText("data", "userId")+`=?`, formatStoredTime(time.Now()), grant.ClientID, grant.UserID); err != nil {
					return err
				}
			}
			// Bounded, the copy holds no API keys: hand it every key the loop
			// below can revoke or delete. Flag off this does nothing.
			if point && (!ordered || supersede) {
				// A replacement must see tokens issued while it waited for
				// the authorization. Retry if a newly visible key is busy.
				keyLock := lock
				if ordered {
					keyLock += " NOWAIT"
				}
				if err := s.selectOAuthExchangeKeys(ctx, tx, &current, workspace, grant, supersede, keyLock); err != nil {
					return deleteLockError(err)
				}
			} else if !point {
				if err := oauthMetadataSelectWhere(ctx, tx, &current, "apiKeys", oauthExchangeKeySelection(grant, supersede, time.Now().UTC().Add(oauthExchangeExpiryMargin))); err != nil {
					return err
				}
			}
			kept := current.APIKeys[:0:0]
			for _, existing := range current.APIKeys {
				if supersede && existing.RevokedAt == nil && existing.OAuthClientID == grant.ClientID && existing.Actor == "app" && existing.SubjectID() == grant.UserID && existing.GrantType != "client_credentials" {
					revokedAt := time.Now().UTC()
					existing.RevokedAt = &revokedAt
					raw, err := json.Marshal(existing)
					if err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key=?`, raw, workspace, existing.ID); err != nil {
						return err
					}
				}
				if existing.OAuthClientID != "" && existing.ExpiresAt != nil && !time.Now().UTC().Before(*existing.ExpiresAt) {
					if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND record_key=?`, workspace, existing.ID); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `DELETE FROM api_key_lookup WHERE workspace_key=? AND key_id=?`, workspace, existing.ID); err != nil {
						return err
					}
					continue
				}
				kept = append(kept, existing)
			}
			keyRaw, err := json.Marshal(key)
			if err != nil {
				return err
			}
			order := -time.Now().UTC().UnixMicro()
			if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'apiKeys',?,?,?)`, workspace, key.ID, order, keyRaw); err != nil {
				return err
			}
			if err := upsertAPIKeyLookup(ctx, tx, workspace, key.ID, key.SecretHash); err != nil {
				return err
			}
			// Older empty workspaces can omit the array shape until the first key.
			if !point {
				if err := ensureOAuthMetadataShape(ctx, tx, workspace, "apiKeys", "array", lock); err != nil {
					return err
				}
			}
			grant.ExpiresAt = time.Now().UTC().Add(30 * 24 * time.Hour)
			now := time.Now().UTC()
			if replayed == "" {
				refreshRaw, err := json.Marshal(grant)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_refresh_tokens(token_hash,data,expires_at,created_at) VALUES(?,?,?,?)`, tokenHash(refreshToken), refreshRaw, formatStoredTime(grant.ExpiresAt), formatStoredTime(now)); err != nil {
					return err
				}
				result, err := tx.ExecContext(ctx, "UPDATE "+table+" SET "+consumed+"=? WHERE "+identity+"=? AND "+consumed+" IS NULL", formatStoredTime(now), hash)
				if err != nil {
					return err
				}
				count, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if count != 1 {
					return ErrAuthForbidden
				}
				if kind == "refresh_token" {
					if err := storeOAuthRefreshReplay(ctx, tx, token, refreshToken, now); err != nil {
						return err
					}
				}
			}
			event = domain.DomainEvent{ID: idgen.New("evt_"), Type: "oauth_token.created", AggregateID: grant.AuthorizationID, Payload: json.RawMessage(`null`), CreatedAt: now}
			if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, Payload: []byte(event.Payload), PreviousValues: []byte(nil), CreatedAt: now.Format(time.RFC3339Nano), WorkspaceID: current.Workspace.ID}); err != nil {
				return err
			}
			current.APIKeys = append([]domain.APIKey{key}, kept...)
			if point && !supersede {
				state, _ := oauthMetadataBoundedTxs.Load(tx)
				state.(*oauthMetadataBoundedTx).issuanceOnly = true
			}
			return nil
		}()
		return current, err
	})
	switch {
	case errors.Is(err, ErrAuthForbidden):
		transaction.EndKind("invalid_grant")
	case errors.Is(err, ErrDatabaseWriteBusy) || errors.Is(err, ErrDatabaseUnavailable):
		transaction.EndKind("storage_busy")
	case err != nil:
		transaction.EndKind("storage_error")
	case replayed != "":
		transaction.EndKind("replay")
	default:
		transaction.EndKind("issued")
	}
	if err != nil {
		return grant, err
	}
	grant.ReplayedRefreshToken = replayed
	if sink := s.webhook(); sink != nil {
		sink(workspace, event)
	}
	// Token rotation does not change browser workspace data. Keep its durable
	// audit/webhook event without waking every connected workspace client.
	return grant, nil
}

// The credential commit is independent of the installed workspace image.
// Publish an exact cache update only if the credential write was the only
// revision between the base and the committed stamp.
func (s *SQLiteStore) oauthCredentialTransaction(ctx context.Context, workspace string, mutate func(*sqlTx, string, domain.Bootstrap) (domain.Bootstrap, error)) error {
	return s.oauthCredentialWrite(ctx, workspace, false, mutate)
}

func (s *SQLiteStore) oauthCredentialWrite(ctx context.Context, workspace string, revokeGrant bool, mutate func(*sqlTx, string, domain.Bootstrap) (domain.Bootstrap, error)) error {
	ctx = context.WithValue(trackMetadataWorkDemand(metadataLogicalUnpinnedContext(ctx)), metadataWorkLeaseKey{}, nil)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		state := &oauthMetadataBoundedTx{inputs: &issueHotInputs{store: s}, before: map[metadataRecordKey][]byte{}}
		defer state.close()
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return PreWriteDatabaseError(err)
		}
		defer tx.Rollback()
		base, err := readMetadataStamp(ctx, tx, workspace)
		if errors.Is(err, sql.ErrNoRows) && !revokeGrant {
			return ErrAuthForbidden
		}
		if err != nil {
			return err
		}
		// Revoking a grant only updates existing rows.
		if !revokeGrant {
			ready, err := s.oauthAccessKeyShapeReady(ctx, tx, workspace)
			if err != nil {
				return err
			}
			if !ready {
				return ErrMetadataFieldInline
			}
		}
		lock := ""
		if s.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		oauthMetadataBoundedTxs.Store(tx, state)
		defer oauthMetadataBoundedTxs.Delete(tx)
		next, err := mutate(tx, lock, domain.Bootstrap{Workspace: domain.Workspace{ID: base.workspaceID}})
		if err != nil {
			if sqliteBusy(err) {
				return errors.Join(ErrConcurrentWrite, err)
			}
			return err
		}
		// A cache refresh may fail under memory pressure. The credential rows
		// and lookup are sufficient to authenticate the issued key either way.
		var candidate *metadataLogicalSource
		if source, readErr := s.retainMetadataLogicalSource(ctx, workspace); readErr == nil {
			state.inputs.source = source
			if source.Stamp() == base && !source.behind.Load() {
				if changed, changeErr := state.changes(ctx, next); changeErr == nil {
					candidate, _ = state.candidate(ctx, tx, workspace, domain.User{}, changed)
				}
			}
		}
		defer func() {
			if candidate != nil {
				candidate.Release()
			}
		}()
		capture := tx.captureMetadataCommitStamp(workspace)
		if err := s.commitOrMark(tx, workspace); err != nil {
			if sqliteBusy(err) {
				return errors.Join(ErrConcurrentWrite, err)
			}
			return err
		}
		if final, ready := capture.result(); ready && capture.ownAdvance > 0 && final.workspaceID == base.workspaceID {
			if candidate != nil && final.revision == base.revision+capture.ownAdvance &&
				!capture.behind && (capture.verified(s, workspace) || s.committedStampCurrent(ctx, workspace, final)) &&
				candidate.setPublicationStamp(final, final, false, capture.confirmed) == nil {
				install := telemetry.Begin(ctx, telemetry.MetadataInstall)
				s.installLogicalCandidate(workspace, candidate, state.inputs.source, nil)
				install.End()
				candidate = nil
			} else if revokeGrant {
				s.markUnpublished(workspace)
			} else if err := s.ReloadWorkspace(ctx, workspace); err != nil {
				// Authentication reads the issued key and its grant from SQL.
				// Revocations and app token replacement still require refresh.
				if state.issuanceOnly {
					s.markSaveUnpublished(workspace, final.workspaceID, false)
				} else {
					s.markUnpublished(workspace)
				}
				slog.WarnContext(ctx, "refresh workspace after credential commit", "workspace", workspace, "error", err)
			}
		}
		s.dropMetadataCache(ctx, workspace)
		return nil
	}, nil)
	if errors.Is(err, ErrConcurrentWrite) || sqliteBusy(err) || errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(ErrDatabaseWriteBusy, err)
	}
	return err
}

func (s *SQLiteStore) selectOAuthExchangeKeys(ctx context.Context, tx *sqlTx, current *domain.Bootstrap, workspace string, grant domain.OAuthRefreshGrant, supersede bool, lock string) error {
	where, args := s.exchangeKeyPredicate(grant, supersede)
	return selectOAuthCredentialKeys(ctx, tx, current, workspace, lock, where, args...)
}

func (s *SQLiteStore) exchangeKeyPredicate(grant domain.OAuthRefreshGrant, supersede bool) (string, []any) {
	client := s.jsonText("data", "oauthClientId")
	expires := s.jsonText("data", "expiresAt")
	// Include the entire current second despite the variable width of JSON
	// timestamp fractions. The exchange checks exact expiry before deleting.
	cutoff := time.Now().UTC().Truncate(time.Second).Add(time.Second).Format(time.RFC3339)
	where := `(` + client + ` <> '' AND ` + expires + ` <= ?)`
	args := []any{cutoff}
	if supersede {
		actor := s.jsonText("data", "actor")
		subject := `COALESCE(NULLIF(` + s.jsonText("data", "subjectUserId") + `,''),` + s.jsonText("data", "creatorId") + `)`
		revoked := s.jsonText("data", "revokedAt")
		grantType := `COALESCE(` + s.jsonText("data", "grantType") + `,'')`
		where += ` OR (` + client + `=? AND ` + actor + `='app' AND ` + subject + `=? AND ` + revoked + ` IS NULL AND ` + grantType + `<>'client_credentials')`
		args = append(args, grant.ClientID, grant.UserID)
	}
	return where, args
}

// Lock the application and grant in primary key order. For a replacement
// include the existing access keys in that pass, before either policy row.
func (s *SQLiteStore) lockExchangeAuthorization(ctx context.Context, tx *sqlTx, workspace string, grant domain.OAuthRefreshGrant, supersede bool) ([]byte, error) {
	table, order := metadataFieldsLockOrder(tx.dialect)
	where := "(field='oauthApplications' AND " + s.jsonText("data", "clientId") + "=?) OR (field='oauthAuthorizations' AND record_key=?)"
	args := []any{workspace, grant.ClientID, grant.AuthorizationID}
	if supersede {
		match, values := s.exchangeKeyPredicate(grant, true)
		where += " OR (field='apiKeys' AND (" + match + "))"
		args = append(args, values...)
	}
	rows, err := tx.QueryContext(ctx, "SELECT field,CASE WHEN field='oauthAuthorizations' THEN data END FROM "+table+" WHERE workspace_key=? AND ("+where+") ORDER BY "+order+" FOR UPDATE", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var raw []byte
	for rows.Next() {
		var field string
		var data []byte
		if err := rows.Scan(&field, &data); err != nil {
			return nil, err
		}
		if field == "oauthAuthorizations" {
			raw = data
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, sql.ErrNoRows
	}
	return raw, nil
}

func selectOAuthCredentialKeys(ctx context.Context, tx *sqlTx, current *domain.Bootstrap, workspace, lock, where string, args ...any) error {
	state, _ := oauthMetadataBoundedTxs.Load(tx)
	writer := state.(*oauthMetadataBoundedTx)
	rows, err := tx.QueryContext(ctx, `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND (`+where+`) ORDER BY `+rowLockOrder(tx.dialect, "record_key"), append([]any{workspace}, args...)...)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if err := writer.inputs.reserve(ctx, uint64(len(id))+128); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	const row = ` FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND record_key=?`
	for _, id := range ids {
		var size uint64
		if err := tx.QueryRowContext(ctx, `SELECT `+metadataByteLength(tx.dialect, "data")+row+lock, workspace, id).Scan(&size); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		if err := writer.inputs.reserve(ctx, size*8+512); err != nil {
			return err
		}
		var raw []byte
		var key domain.APIKey
		if err := tx.QueryRowContext(ctx, `SELECT data`+row, workspace, id).Scan(&raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &key); err != nil {
			return err
		}
		if key.ID != id {
			return fmt.Errorf("%w: OAuth access token record key", ErrMetadataRecordQuery)
		}
		writer.before[metadataRecordKey{"apiKeys", id}] = raw
		current.APIKeys = append(current.APIKeys, key)
	}
	return nil
}
