package store

import (
	"context"
	"strings"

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

func (s *SQLiteStore) admitProviderPolicy(ctx context.Context) (context.Context, func(), error) {
	const work = 2 << 20
	// A projection or pinned issue read owns a connection that other work may need
	// to finish. Let the owner unwind before retrying a busy admission.
	if owner, _ := ctx.Value(bootstrapPolicyOwnerKey{}).(*SQLiteStore); owner == s || issueRecordSQLSnapshot(ctx) {
		return s.tryAdmitSnapshotWork(ctx, work, true)
	}
	return s.admitMetadataWork(ctx, work)
}
