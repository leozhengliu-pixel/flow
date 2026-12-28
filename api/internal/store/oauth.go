package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

func (s *SQLiteStore) RegisterOAuthClient(ctx context.Context, client domain.OAuthClient) error {
	raw, err := json.Marshal(client)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO oauth_clients(client_id,data,created_at) VALUES(?,?,?)`, client.ClientID, raw, formatStoredTime(client.CreatedAt))
	return err
}

// FindOAuthClientByMetadata reuses dynamic public clients such as Codex MCP.
// Identity is client_name plus redirect host and path. Loopback ports are
// ignored because CLI callbacks bind an ephemeral local listener each time.
// ClientURI, LogoURI, and grant metadata are not part of identity: MCP
// clients omit or vary those fields across registrations.
func (s *SQLiteStore) FindOAuthClientByMetadata(ctx context.Context, client domain.OAuthClient) (domain.OAuthClient, bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM oauth_clients ORDER BY created_at DESC`)
	if err != nil {
		return domain.OAuthClient{}, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return domain.OAuthClient{}, false, err
		}
		var current domain.OAuthClient
		if json.Unmarshal(raw, &current) != nil {
			continue
		}
		if current.ClientName != client.ClientName || current.TokenEndpointAuthMethod != client.TokenEndpointAuthMethod || !oauthReusableClientName(client.ClientName) {
			continue
		}
		if !sameOAuthRedirects(current.RedirectURIs, client.RedirectURIs) {
			continue
		}
		return current, true, nil
	}
	return domain.OAuthClient{}, false, rows.Err()
}

func oauthReusableClientName(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && !strings.EqualFold(name, "MCP client")
}

func sameOAuthStringSet(left, right []string) bool {
	left = slices.Clone(left)
	right = slices.Clone(right)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(slices.Compact(left), slices.Compact(right))
}

// CLI loopback listener ports change across logins. Nothing else in a redirect
// URI is interchangeable: trusting only a public client name would allow an
// unrelated registration to append its own callback to an existing client.
func sameOAuthRedirects(left, right []string) bool {
	l, lok := oauthRedirectIdentities(left)
	r, rok := oauthRedirectIdentities(right)
	return lok && rok && len(l) > 0 && sameOAuthStringSet(l, r)
}

func oauthRedirectIdentities(values []string) ([]string, bool) {
	result := make([]string, 0, len(values))
	for _, value := range values {
		identity, ok := oauthRedirectIdentity(value)
		if !ok {
			return nil, false
		}
		result = append(result, identity)
	}
	return result, true
}

func oauthRedirectIdentity(raw string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", false
	}
	host := strings.ToLower(parsed.Hostname())
	if parsed.Scheme == "http" && oauthLoopbackHost(host) {
		if strings.Contains(host, ":") {
			parsed.Host = "[" + host + "]"
		} else {
			parsed.Host = host
		}
	}
	return parsed.String(), true
}

func oauthLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// OAuthRedirectURIAllowed reports whether candidate may be used with a registered
// public client. Loopback ports are ignored so an ephemeral CLI listener does
// not need a new registration.
func OAuthRedirectURIAllowed(registered []string, candidate string) bool {
	identity, ok := oauthRedirectIdentity(candidate)
	if !ok {
		return false
	}
	for _, value := range registered {
		current, currentOK := oauthRedirectIdentity(value)
		if currentOK && current == identity {
			return true
		}
	}
	return false
}

func (s *SQLiteStore) UpdateOAuthClient(ctx context.Context, client domain.OAuthClient) error {
	raw, err := json.Marshal(client)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE oauth_clients SET data=? WHERE client_id=?`, raw, client.ClientID)
	return err
}

func MergeOAuthRedirectURIs(existing, incoming []string) []string {
	result := append([]string(nil), existing...)
	for _, candidate := range incoming {
		found := false
		for _, value := range result {
			if strings.TrimSpace(value) == strings.TrimSpace(candidate) {
				found = true
				break
			}
		}
		if !found {
			result = append(result, candidate)
		}
	}
	return result
}

func (s *SQLiteStore) OAuthClient(ctx context.Context, clientID string) (domain.OAuthClient, error) {
	var raw []byte
	if err := s.db.QueryRowContext(ctx, `SELECT data FROM oauth_clients WHERE client_id=?`, clientID).Scan(&raw); err != nil {
		return domain.OAuthClient{}, err
	}
	var client domain.OAuthClient
	if err := json.Unmarshal(raw, &client); err != nil {
		return domain.OAuthClient{}, err
	}
	return client, nil
}

func (s *SQLiteStore) OAuthApplicationClient(clientID string) (domain.OAuthClient, bool) {
	if s.BoundedMetadataEnabled() {
		return s.boundedOAuthApplicationClient(clientID)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for workspace, data := range s.workspaces {
		for _, app := range data.OAuthApplications {
			if app.ClientID == clientID {
				grants := []string{"authorization_code", "refresh_token"}
				if app.SupportsClientCredentials {
					grants = append(grants, "client_credentials")
				}
				// Registered applications hold a client secret: they are
				// confidential clients (PKCE optional, secret verified).
				method := "none"
				if app.ClientSecret != "" {
					method = "client_secret_basic"
				}
				return domain.OAuthClient{ClientID: app.ClientID, ClientName: app.Name, ClientURI: app.DeveloperURL, LogoURI: app.LogoURL, AllowedScopes: slices.Clone(app.Scopes), HomeWorkspaceKey: workspace, PublicEnabled: app.PublicEnabled, Realtime: app.WebhookEnabled && app.WebhookURL != "", RedirectURIs: app.RedirectURIs, GrantTypes: grants, ResponseTypes: []string{"code"}, TokenEndpointAuthMethod: method, CreatedAt: app.CreatedAt}, true
			}
		}
	}
	return domain.OAuthClient{}, false
}

func (s *SQLiteStore) boundedOAuthApplicationClient(clientID string) (domain.OAuthClient, bool) {
	if strings.ContainsRune(clientID, '\x00') {
		return domain.OAuthClient{}, false
	}
	stringColumn := func(field string) string {
		if s.dialect == "mysql" {
			column := "JSON_EXTRACT(CONVERT(data USING utf8mb4),'$." + field + "')"
			return "CASE WHEN JSON_TYPE(" + column + ")='STRING' THEN JSON_UNQUOTE(" + column + ") ELSE '' END"
		}
		return "COALESCE(" + s.jsonText("data", field) + ",'')"
	}
	boolColumn := func(field string) string {
		cast := "TEXT"
		if s.dialect == "mysql" {
			cast = "CHAR"
		}
		return "CASE WHEN CAST(" + s.jsonText("data", field) + " AS " + cast + ") IN ('true','1') THEN 1 ELSE 0 END"
	}
	columns := []string{
		stringColumn("clientId"), stringColumn("name"), stringColumn("developerUrl"), stringColumn("logoUrl"),
		s.jsonText("data", "scopes"), s.jsonText("data", "redirectUris"), stringColumn("createdAt"),
	}
	lengths := []string{"1024"}
	for _, column := range columns {
		length := "OCTET_LENGTH(" + column + ")"
		if s.dialect == "sqlite" {
			length = "LENGTH(CAST(" + column + " AS BLOB))"
		}
		lengths = append(lengths, "COALESCE("+length+",0)")
	}
	// Charge string headers and slice growth before transferring dense arrays.
	lengths = append(lengths, "24*("+s.jsonArrayLength("data", "scopes")+"+"+s.jsonArrayLength("data", "redirectUris")+")")
	sizeSQL := "(" + strings.Join(lengths, "+") + ")"
	query := "SELECT workspace_key,record_key,collection_order," + sizeSQL
	for _, column := range columns {
		query += ",CASE WHEN " + sizeSQL + "<=? THEN " + column + " ELSE NULL END"
	}
	query += "," + boolColumn("supportsClientCredentials") + "," + boolColumn("publicEnabled") +
		",CASE WHEN " + boolColumn("webhookEnabled") + "=1 AND " + stringColumn("webhookUrl") + "<>'' THEN 1 ELSE 0 END" +
		",CASE WHEN " + stringColumn("clientSecret") + "<>'' THEN 1 ELSE 0 END" +
		" FROM workspace_metadata_records WHERE field='oauthApplications' AND " + s.metadataRecordKeyEquals("("+stringColumn("clientId")+")", "?")
	lastWorkspace, lastID, cursor := "", "", false
	var lastOrder int64
	for {
		limit, advanced := MetadataRecordPageMaxBytes, false
		for attempt := 0; attempt < 3; attempt++ {
			if limit > (metadataWorkBytes()-(1<<20))/3 {
				return domain.OAuthClient{}, false
			}
			ctx, release, err := s.admitMetadataWork(context.Background(), max(2<<20, 3*limit+(1<<20)))
			if err != nil {
				return domain.OAuthClient{}, false
			}
			values := make([]sql.NullString, len(columns))
			var workspace, id string
			var order int64
			var size, credentials, public, realtime, confidential int
			scan := []any{&workspace, &id, &order, &size}
			args := []any{}
			for index := range values {
				scan = append(scan, &values[index])
				args = append(args, limit)
			}
			scan = append(scan, &credentials, &public, &realtime, &confidential)
			args = append(args, clientID)
			candidateQuery := query
			if cursor {
				candidateQuery += ` AND (workspace_key>? OR (workspace_key=? AND (collection_order>? OR (collection_order=? AND record_key>?))))`
				args = append(args, lastWorkspace, lastWorkspace, lastOrder, lastOrder, lastID)
			}
			candidateQuery += " ORDER BY workspace_key,collection_order,record_key LIMIT 1"
			err = s.db.QueryRowContext(ctx, candidateQuery, args...).Scan(scan...)
			if err != nil {
				release()
				return domain.OAuthClient{}, false
			}
			if !s.HasWorkspace(workspace) {
				release()
				lastWorkspace, lastID, lastOrder, cursor = workspace, id, order, true
				advanced = true
				break
			}
			if size > limit {
				release()
				limit = size
				continue
			}
			client := domain.OAuthClient{
				ClientID: values[0].String, ClientName: values[1].String, ClientURI: values[2].String, LogoURI: values[3].String,
				HomeWorkspaceKey: workspace, PublicEnabled: public == 1, Realtime: realtime == 1, GrantTypes: []string{"authorization_code", "refresh_token"},
				ResponseTypes: []string{"code"}, TokenEndpointAuthMethod: "none",
			}
			if credentials == 1 {
				client.GrantTypes = append(client.GrantTypes, "client_credentials")
			}
			if confidential == 1 {
				client.TokenEndpointAuthMethod = "client_secret_basic"
			}
			if values[4].Valid {
				err = json.Unmarshal([]byte(values[4].String), &client.AllowedScopes)
			}
			if err == nil && values[5].Valid {
				err = json.Unmarshal([]byte(values[5].String), &client.RedirectURIs)
			}
			if err == nil && values[6].String != "" {
				client.CreatedAt, err = time.Parse(time.RFC3339Nano, values[6].String)
			}
			release()
			if err != nil {
				return domain.OAuthClient{}, false
			}
			return client, true
		}
		if !advanced {
			return domain.OAuthClient{}, false
		}
	}
}

// OAuthApplicationLogoRef is an OAuth application whose logo is a given URL,
// with the workspace that registered it.
type OAuthApplicationLogoRef struct {
	WorkspaceKey string
	Application  domain.OAuthApplication
}

// OAuthApplicationsWithLogo lists the registered applications whose logo is
// logoURL (an uploaded application icon is shared by no other record).
func (s *SQLiteStore) OAuthApplicationsWithLogo(logoURL string) []OAuthApplicationLogoRef {
	s.mu.RLock()
	defer s.mu.RUnlock()
	refs := []OAuthApplicationLogoRef{}
	for workspace, data := range s.workspaces {
		for _, app := range data.OAuthApplications {
			if app.LogoURL == logoURL {
				app.ClientSecret = ""
				refs = append(refs, OAuthApplicationLogoRef{WorkspaceKey: workspace, Application: app})
			}
		}
	}
	return refs
}

func (s *SQLiteStore) CreateOAuthAuthorizationCode(ctx context.Context, code string, grant domain.OAuthAuthorizationCode) error {
	raw, err := json.Marshal(grant)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `INSERT INTO oauth_authorization_codes(code_hash,data,expires_at,created_at) VALUES(?,?,?,?)`, tokenHash(code), raw, formatStoredTime(grant.ExpiresAt), formatStoredTime(now))
	return err
}

func (s *SQLiteStore) ConsumeOAuthAuthorizationCode(ctx context.Context, code string) (domain.OAuthAuthorizationCode, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.OAuthAuthorizationCode{}, err
	}
	defer tx.Rollback()
	var raw []byte
	var expiresRaw string
	var used sql.NullString
	hash := tokenHash(code)
	if err := tx.QueryRowContext(ctx, `SELECT data,expires_at,used_at FROM oauth_authorization_codes WHERE code_hash=?`, hash).Scan(&raw, &expiresRaw, &used); err != nil {
		return domain.OAuthAuthorizationCode{}, err
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, expiresRaw)
	if err != nil || used.Valid || time.Now().UTC().After(expiresAt) {
		return domain.OAuthAuthorizationCode{}, ErrAuthForbidden
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_authorization_codes SET used_at=? WHERE code_hash=? AND used_at IS NULL`, formatStoredTime(time.Now()), hash); err != nil {
		return domain.OAuthAuthorizationCode{}, err
	}
	var grant domain.OAuthAuthorizationCode
	if err := json.Unmarshal(raw, &grant); err != nil {
		return grant, err
	}
	if err := tx.Commit(); err != nil {
		return grant, err
	}
	return grant, nil
}

func (s *SQLiteStore) CreateOAuthRefreshToken(ctx context.Context, token string, grant domain.OAuthRefreshGrant) error {
	raw, err := json.Marshal(grant)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO oauth_refresh_tokens(token_hash,data,expires_at,created_at) VALUES(?,?,?,?)`, tokenHash(token), raw, formatStoredTime(grant.ExpiresAt), formatStoredTime(time.Now()))
	return err
}

func (s *SQLiteStore) ConsumeOAuthRefreshToken(ctx context.Context, token string) (domain.OAuthRefreshGrant, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.OAuthRefreshGrant{}, err
	}
	defer tx.Rollback()
	var raw []byte
	var expiresRaw string
	var revoked sql.NullString
	hash := tokenHash(token)
	if err := tx.QueryRowContext(ctx, `SELECT data,expires_at,revoked_at FROM oauth_refresh_tokens WHERE token_hash=?`, hash).Scan(&raw, &expiresRaw, &revoked); err != nil {
		return domain.OAuthRefreshGrant{}, err
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, expiresRaw)
	if err != nil || revoked.Valid || time.Now().UTC().After(expiresAt) {
		return domain.OAuthRefreshGrant{}, ErrAuthForbidden
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET revoked_at=? WHERE token_hash=? AND revoked_at IS NULL`, formatStoredTime(time.Now()), hash); err != nil {
		return domain.OAuthRefreshGrant{}, err
	}
	var grant domain.OAuthRefreshGrant
	if err := json.Unmarshal(raw, &grant); err != nil {
		return grant, err
	}
	if err := tx.Commit(); err != nil {
		return grant, err
	}
	return grant, nil
}

func (s *SQLiteStore) RevokeOAuthRefreshToken(ctx context.Context, token string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET revoked_at=? WHERE token_hash=? AND revoked_at IS NULL`, formatStoredTime(time.Now()), tokenHash(token)); err != nil {
		return err
	}
	// A revoked token must not be replayable inside the rotation grace window.
	if err := s.deleteOAuthRefreshReplay(ctx, token); err != nil {
		return err
	}
	// RFC 7009 §2.1: revoking a refresh token also invalidates the access
	// tokens issued from the same refresh-token chain.
	state, found, err := s.OAuthRefreshToken(ctx, token)
	if err != nil || !found || state.Grant.FamilyID == "" {
		return err
	}
	// The rest of the chain (a successor already issued from this token)
	// belongs to the same grant and is revoked too.
	if _, err := s.db.ExecContext(ctx, `UPDATE oauth_refresh_tokens SET revoked_at=? WHERE revoked_at IS NULL AND `+s.jsonText("data", "familyId")+`=?`, formatStoredTime(time.Now()), state.Grant.FamilyID); err != nil {
		return err
	}
	return s.revokeOAuthAccessFamily(ctx, state.Grant.WorkspaceKey, state.Grant.FamilyID)
}

func (s *SQLiteStore) FindAPIKey(secretHash string) (string, domain.APIKey, bool) {
	if s.BoundedMetadataEnabled() {
		workspace, key, found, _ := s.LookupAPIKey(context.Background(), secretHash)
		return workspace, key, found
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for workspaceKey, data := range s.workspaces {
		for _, key := range data.APIKeys {
			if key.SecretHash == secretHash && key.RevokedAt == nil && (key.ExpiresAt == nil || time.Now().UTC().Before(*key.ExpiresAt)) {
				return workspaceKey, key, true
			}
		}
	}
	return "", domain.APIKey{}, false
}

// LookupAPIKey reads the active key and preserves database failures.
// Revocation and introspection check ownership of the token separately.
func (s *SQLiteStore) LookupAPIKey(ctx context.Context, secretHash string) (string, domain.APIKey, bool, error) {
	if !s.BoundedMetadataEnabled() {
		if err := s.CheckDatabaseConnection(ctx); err != nil {
			return "", domain.APIKey{}, false, err
		}
		workspace, key, found := s.FindAPIKey(secretHash)
		return workspace, key, found, nil
	}
	from := `api_key_lookup locator JOIN workspace_metadata_records record
		ON record.workspace_key=locator.workspace_key AND ` + s.metadataRecordKeyEquals("record.record_key", "locator.key_id")
	predicate := "locator.secret_hash=?"
	if secretHash == "" {
		// Empty legacy hashes are intentionally absent from api_key_lookup.
		from = "workspace_metadata_records record"
		column := "COALESCE(" + s.jsonText("record.data", "secretHash") + ",'')"
		if s.dialect == "mysql" {
			value := "JSON_EXTRACT(CONVERT(record.data USING utf8mb4),'$.secretHash')"
			column = "CASE WHEN JSON_TYPE(" + value + ")='STRING' THEN JSON_UNQUOTE(" + value + ") ELSE '' END"
		}
		predicate = "(" + column + ")=?"
	}
	lastWorkspace, lastID, cursor := "", "", false
	var lastOrder int64
	workSize := "(LENGTH(record.data)+24*(" + s.jsonArrayLength("record.data", "scopes") + "+" + s.jsonArrayLength("record.data", "teamIds") + "))"
	for {
		limit, advanced := MetadataRecordPageMaxBytes, false
		for attempt := 0; attempt < 3; attempt++ {
			if limit > (metadataWorkBytes()-(1<<20))/3 {
				return "", domain.APIKey{}, false, ErrMetadataPageBudget
			}
			ctx, release, err := s.admitMetadataWork(ctx, max(2<<20, 3*limit+(1<<20)))
			if err != nil {
				return "", domain.APIKey{}, false, err
			}
			query := `SELECT record.workspace_key,record.record_key,record.collection_order,LENGTH(record.data),` + workSize + `,CASE WHEN ` + workSize + `<=? AND LENGTH(record.data)<=? THEN record.data ELSE NULL END
				FROM ` + from + ` WHERE record.field='apiKeys' AND ` + predicate
			args := []any{limit, s.maxStateBytes, secretHash}
			if cursor {
				query += ` AND (record.workspace_key>? OR (record.workspace_key=? AND (record.collection_order>? OR (record.collection_order=? AND record.record_key>?))))`
				args = append(args, lastWorkspace, lastWorkspace, lastOrder, lastOrder, lastID)
			}
			query += ` ORDER BY record.workspace_key,record.collection_order,record.record_key LIMIT 1`
			var workspace, id string
			var order int64
			var size, encodedSize int
			var raw []byte
			err = s.db.QueryRowContext(ctx, query, args...).Scan(&workspace, &id, &order, &encodedSize, &size, &raw)
			if err != nil {
				release()
				if errors.Is(err, sql.ErrNoRows) {
					err = nil
				}
				return "", domain.APIKey{}, false, err
			}
			if raw == nil {
				release()
				if size <= limit || encodedSize > s.maxStateBytes {
					return "", domain.APIKey{}, false, ErrMetadataPageBudget
				}
				limit = size
				continue
			}
			var key domain.APIKey
			err = json.Unmarshal(raw, &key)
			release()
			if err != nil {
				return "", domain.APIKey{}, false, err
			}
			if s.HasWorkspace(workspace) && key.SecretHash == secretHash && key.RevokedAt == nil && (key.ExpiresAt == nil || time.Now().UTC().Before(*key.ExpiresAt)) {
				return workspace, key, true, nil
			}
			lastWorkspace, lastID, lastOrder, cursor = workspace, id, order, true
			advanced = true
			break
		}
		if !advanced {
			return "", domain.APIKey{}, false, ErrMetadataPageBudget
		}
	}
}

func (s *SQLiteStore) jsonArrayLength(column, field string) string {
	switch s.dialect {
	case "mysql":
		return "COALESCE(JSON_LENGTH(JSON_EXTRACT(CONVERT(" + column + " USING utf8mb4),'$." + field + "')),0)"
	case "postgres":
		value := "(flow_utf8(" + column + ")::jsonb -> '" + field + "')"
		return "CASE WHEN jsonb_typeof(" + value + ")='array' THEN jsonb_array_length(" + value + ") ELSE 0 END"
	default:
		return "COALESCE(json_array_length(" + column + ",'$." + field + "'),0)"
	}
}

func (s *SQLiteStore) UserByID(ctx context.Context, id string) (domain.User, error) {
	return s.authUserByID(ctx, id)
}

func IsOAuthNotFound(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
