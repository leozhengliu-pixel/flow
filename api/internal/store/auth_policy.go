package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// AuthenticationProviderPolicy reads only the two decisions needed by the
// trusted authentication-policy caller. Both aggregates share one SQL snapshot;
// provider bodies and collection size never enter the application working set.
// A missing workspace returns sql.ErrNoRows.
func (s *SQLiteStore) AuthenticationProviderPolicy(ctx context.Context, workspace string, auth SessionAuthentication) (enforced, matched bool, err error) {
	// Every signed-in request runs this check: a two-integer aggregate. It
	// is admitted from the write reserve and runs on the session pool, so a
	// budget full of metadata reads does not hold every request at sign-in
	// (critical_reads.go).
	ctx = s.db.withCriticalReads(withCriticalAdmission(ctx))
	ctx, release, err := s.admitProviderPolicy(ctx)
	if err != nil {
		return false, false, err
	}
	defer release()
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	enabled := s.jsonText("r.data", "enabled") + ` IN ('1','true')`
	required := s.jsonText("r.data", "enforced") + ` IN ('1','true')`
	if s.dialect == "sqlite" {
		enabled = s.jsonText("r.data", "enabled") + `=1`
		required = s.jsonText("r.data", "enforced") + `=1`
	}
	issuer := "COALESCE(" + s.jsonText("r.data", "issuer") + ",'')"
	if s.dialect == "mysql" {
		issuer = "TRIM(TRAILING '/' FROM " + issuer + ")"
	} else {
		issuer = "RTRIM(" + issuer + ",'/')"
	}
	providerID := "COALESCE(" + s.jsonText("r.data", "id") + ",'')"
	match := "(?=1 AND " + s.metadataRecordKeyEquals(providerID, "?") + ") OR (?=1 AND " + s.metadataRecordKeyEquals(issuer, "?") + ")"
	policy := "(" + enabled + " AND " + required + ")"
	var anyEnforced, anyMatched int
	var count int64
	trimmedProvider := strings.TrimSpace(strings.TrimPrefix(auth.Provider, "enterprise:"))
	trimmedIssuer := strings.TrimRight(strings.TrimSpace(auth.Issuer), "/")
	query := `SELECT COALESCE(MAX(CASE WHEN ` + policy + ` THEN 1 ELSE 0 END),0),COALESCE(MAX(CASE WHEN ` + policy + ` AND (` + match + `) THEN 1 ELSE 0 END),0),COUNT(r.record_key)
		FROM workspace_states w LEFT JOIN workspace_metadata_records r ON r.workspace_key=w.workspace_key AND r.field='identityProviders'
		WHERE w.workspace_key=? GROUP BY w.workspace_key`
	args := []any{boolInt(strings.HasPrefix(auth.Provider, "enterprise:") && trimmedProvider != ""), trimmedProvider,
		boolInt((auth.Provider == "oidc" || auth.Provider == "saml") && trimmedIssuer != ""), trimmedIssuer, workspace}
	err = s.db.scanAuthorizationRowCount(ctx, s.db, telemetry.AuthorizationProviders, telemetry.SQL, query, args, &count, &anyEnforced, &anyMatched, &count)
	return anyEnforced != 0, anyMatched != 0, err
}

// AuthenticationPolicySettings reads the sign-in settings of a workspace from
// SQL. Requests that name no workspace need them: nothing has compared the
// installed copy of the workspaces they reach with SQL. Settings older than
// these fields get the defaults a load gives them. Other settings are not
// read. Settings are always rows: every key is a short field name, and a load
// refuses a workspace whose root document holds them (unsplit field). A
// missing workspace returns sql.ErrNoRows.
func (s *SQLiteStore) AuthenticationPolicySettings(ctx context.Context, workspace string) (domain.WorkspaceSettings, error) {
	_, settings, err := s.WorkspaceAuthenticationSettings(ctx, workspace)
	return settings, err
}

// WorkspaceAuthenticationSettings reads the workspace ID and its sign-in
// settings together so socket checks need only one workspace lookup.
func (s *SQLiteStore) WorkspaceAuthenticationSettings(ctx context.Context, workspace string) (string, domain.WorkspaceSettings, error) {
	var workspaceID string
	var none domain.WorkspaceSettings
	clause, args := bindList("r.record_key", []string{"requireTwoFactor", "disableAdminBypass", "emailAuthEnabled", "googleAuthEnabled", "sessionDurationDays"})
	ctx = s.db.withCriticalReads(withCriticalAdmission(ctx))
	rows, err := s.db.QueryContext(ctx, `SELECT w.workspace_id,r.record_key,r.data FROM workspace_states w
		LEFT JOIN workspace_metadata_records r ON r.workspace_key=w.workspace_key AND r.field='workspaceSettings' AND `+clause+`
		WHERE `+s.metadataRecordKeyEquals("w.workspace_key", "?"), append(args, workspace)...)
	if err != nil {
		return "", none, err
	}
	defer rows.Close()
	found := false
	values := map[string]json.RawMessage{}
	for rows.Next() {
		found = true
		var key sql.NullString
		var value []byte
		if err := rows.Scan(&workspaceID, &key, &value); err != nil {
			return "", none, err
		}
		if key.Valid {
			values[key.String] = value
		}
	}
	if err := rows.Err(); err != nil {
		return "", none, err
	}
	if !found {
		return "", none, sql.ErrNoRows
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", none, err
	}
	var data domain.Bootstrap
	if err := json.Unmarshal(encoded, &data.WorkspaceSettings); err != nil {
		return "", none, err
	}
	normalizeStoredMetadata(&data)
	return workspaceID, data.WorkspaceSettings, nil
}

func (s *SQLiteStore) admitProviderPolicy(ctx context.Context) (context.Context, func(), error) {
	const work = 2 << 20
	// A projection or pinned issue read owns a connection that other work may need
	// to finish. Let the owner unwind before retrying a busy admission.
	if owner, _ := ctx.Value(bootstrapPolicyOwnerKey{}).(*SQLiteStore); owner == s || issueRecordSQLSnapshot(ctx) {
		return s.tryAdmitSnapshotWork(ctx, work, true)
	}
	return s.admitMetadataWork(ctx, work)
}

// LocalSessionPolicyCurrent checks the exact settings used for sign-in
// under the same locks that publish the policy and logical source.
func (s *SQLiteStore) LocalSessionPolicyCurrent(workspace string, settings domain.WorkspaceSettings) bool {
	r := s.metadataResidency
	if r == nil || workspace == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	source := r.logical[workspace]
	if !s.localCopyCurrentLocked(workspace, source) || r.stamps[workspace] != source.Stamp() {
		return false
	}
	data, found := s.workspaces[workspace]
	current := data.WorkspaceSettings
	return found && data.Workspace.ID == source.Stamp().workspaceID &&
		settings.RequireTwoFactor == current.RequireTwoFactor &&
		settings.DisableAdminBypass == current.DisableAdminBypass &&
		settings.EmailAuthEnabled == current.EmailAuthEnabled &&
		settings.GoogleAuthEnabled == current.GoogleAuthEnabled &&
		settings.SessionDurationDays == current.SessionDurationDays
}
