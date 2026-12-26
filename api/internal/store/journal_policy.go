package store

import (
	"slices"
	"strings"
)

type journalPolicyField struct {
	field string
	paths []string
}

// Only fields used by access policy belong here. Journal versions still
// capture the full record, including presentation fields and activity.
var journalPolicyFields = []journalPolicyField{
	{"teams", []string{"id", "private", "archivedAt", "retiredAt", "externalSource"}},
	{"teamSettings", []string{"teamId", "access", "membershipRestriction", "parentTeamId", "settingsPermission", "labelPermission", "templatePermission", "agentSkillPermission", "loopPermission", "memberPermission", "pinnedViewPermission", "issueSharingEnabled", "issueSharingPermission"}},
	{"documents", []string{"id", "creator.id", "teamIds", "inheritedTeamIds", "issueTeamId", "issueId", "projectIds", "restricted", "permissions", "archivedAt", "deletedAt"}},
	{"projects", []string{"id", "teamIds"}},
	{"cycles", []string{"id", "teamId"}},
	{"initiatives", []string{"id", "leadTeamId", "contributingTeamIds", "projectIds"}},
	{"users", []string{"id", "active", "deleted", "app", "appTeamIds", "appAllPublicTeams", "appScopes", "oauthClientId"}},
	{"apiKeys", []string{"id", "secretHash", "creatorId", "subjectUserId", "actor", "grantType", "clientSecretHash", "scopes", "teamIds", "teamRestriction", "revokedAt", "expiresAt", "oauthClientId", "authorizationId", "refreshFamilyId"}},
	{"oauthApplications", []string{"id", "clientId", "clientSecret", "redirectUris", "scopes", "supportsClientCredentials", "credentialsAuthorizedBy", "publicEnabled", "creatorId"}},
	{"oauthAuthorizations", []string{"id", "clientId", "userId", "actor", "installerId", "scopes", "revokedAt"}},
	{"identityProviders", []string{"id", "type", "issuer", "clientId", "clientSecretEnv", "scopes", "domains", "enabled", "enforced", "roleClaim", "roleMapping", "defaultRole"}},
}

var journalWorkspacePolicyKeys = []string{
	"guestsAllowed", "requireTwoFactor", "sessionDurationDays", "allowedDomains", "allowedAuthServices", "googleAuthEnabled", "emailAuthEnabled", "inviteLinksEnabled", "invitePermission", "teamCreatePermission", "labelPermission", "templatePermission", "apiKeyPermission", "disableAdminBypass", "initiativePermission", "loopPermission", "importPermission", "pinnedViewPermission", "agentGuidancePermission", "preventGuestAgents", "agentWebAccess", "mcpConnectors", "reviewThirdPartyApplications", "allowedMcpConnectors", "restrictFileUploads", "allowedFileExtensions", "hipaaCompliance", "trustedSourcesMode", "trustedSourcesAllowlist",
}

func journalPolicyMetadataKey(field, key string) bool {
	switch field {
	case "settings":
		return key == "applicationPolicies"
	case "workspaceSettings":
		return slices.Contains(journalWorkspacePolicyKeys, key)
	}
	for _, policy := range journalPolicyFields {
		if policy.field == field {
			return true
		}
	}
	return false
}

func journalPolicyCollectionsSQL(field string, includeMaps bool) string {
	names := make([]string, len(journalPolicyFields))
	for i, policy := range journalPolicyFields {
		names[i] = policy.field
	}
	if includeMaps {
		names = append(names, "settings", "workspaceSettings")
	}
	return field + " IN ('" + strings.Join(names, "','") + "')"
}

func journalPolicyMapRowSQL(field, key string) string {
	return "(" + field + "='settings' AND " + key + "='applicationPolicies') OR (" + field + "='workspaceSettings' AND " + key + " IN ('" + strings.Join(journalWorkspacePolicyKeys, "','") + "'))"
}

func journalMetadataPolicyRowSQL(field, key string) string {
	return "(" + journalPolicyCollectionsSQL(field, false) + " OR " + journalPolicyMapRowSQL(field, key) + ")"
}

// Return SQL NULL for rows outside the policy. Invalid stored JSON uses its
// original bytes as a conservative change detector on engines with JSON_VALID.
func journalMetadataPolicySQL(dialect, field, key, data string) string {
	var sql strings.Builder
	sql.WriteString("CASE")
	for _, policy := range journalPolicyFields {
		sql.WriteString(" WHEN " + field + "='" + policy.field + "' THEN " + journalPolicyJSON(dialect, data, policy.paths...))
	}
	sql.WriteString(" WHEN " + journalPolicyMapRowSQL(field, key) + " THEN " + journalPolicyRaw(dialect, data) + " END")
	return sql.String()
}

func journalPolicyJSON(dialect, data string, paths ...string) string {
	values := make([]string, len(paths))
	for i, path := range paths {
		values[i] = journalPolicyExtract(dialect, data, path)
	}
	return journalPolicyCompareJSON(dialect, data, values)
}

func journalPolicyCompareJSON(dialect, data string, values []string) string {
	array := journalPolicyArray(dialect, values)
	switch dialect {
	case "mysql":
		return "CASE WHEN JSON_VALID(CONVERT(" + data + " USING utf8mb4)) THEN CAST(" + array + " AS BINARY) ELSE " + data + " END"
	case "postgres":
		return array
	default:
		return "CASE WHEN json_valid(CAST(" + data + " AS TEXT)) THEN " + array + " ELSE CAST(" + data + " AS TEXT) END"
	}
}

func journalPolicyArray(dialect string, values []string) string {
	name := "json_array"
	if dialect == "postgres" {
		name = "jsonb_build_array"
	}
	return name + "(" + strings.Join(values, ",") + ")"
}

func journalPolicyExtract(dialect, data, path string) string {
	switch dialect {
	case "mysql":
		return "JSON_EXTRACT(CONVERT(" + data + " USING utf8mb4),'$." + path + "')"
	case "postgres":
		return journalPostgresPolicyExtract("flow_utf8("+data+")::jsonb", path)
	default:
		return "json_extract(CAST(" + data + " AS TEXT),'$." + path + "')"
	}
}

func journalPostgresPolicyExtract(document, path string) string {
	return "(" + document + " #> '{" + strings.ReplaceAll(path, ".", ",") + "}')"
}

func journalPolicyRaw(dialect, data string) string {
	switch dialect {
	case "postgres":
		return "flow_utf8(" + data + ")::jsonb"
	case "sqlite":
		return "CAST(" + data + " AS TEXT)"
	default:
		return data
	}
}

func journalPolicyDistinct(dialect, left, right string) string {
	switch dialect {
	case "mysql":
		return "NOT (" + left + " <=> " + right + ")"
	case "postgres":
		return left + " IS DISTINCT FROM " + right
	default:
		return left + " IS NOT " + right
	}
}

// A legacy inline collection can contain a document without its own version.
func journalNoInlineDocumentsSQL(dialect, data string) string {
	return journalNoInlineArraySQL(dialect, data, "documents")
}

func journalNoInlineArraySQL(dialect, data, field string) string {
	collection := journalPolicyExtract(dialect, data, field)
	switch dialect {
	case "mysql":
		return "CASE WHEN JSON_VALID(CONVERT(" + data + " USING utf8mb4)) THEN COALESCE(CAST(" + collection + " AS CHAR),'null') IN ('null','[]') ELSE FALSE END"
	case "postgres":
		return "COALESCE(CAST(" + collection + " AS TEXT),'null') IN ('null','[]')"
	default:
		root := "CAST(" + data + " AS TEXT)"
		return "CASE WHEN json_valid(" + root + ") THEN COALESCE(" + root + "->'$." + field + "','null') IN ('null','[]') ELSE FALSE END"
	}
}

func journalRootPolicySQL(dialect, data string) string {
	extract := func(path string) string { return journalPolicyExtract(dialect, data, path) }
	if dialect == "postgres" {
		extract = func(path string) string { return journalPostgresPolicyExtract("policy_root.document", path) }
	}
	paths := []string{"workspace.id", "workspace.urlKey", "workspace.deletionRequestedAt", "settings.applicationPolicies"}
	for _, key := range journalWorkspacePolicyKeys {
		paths = append(paths, "workspaceSettings."+key)
	}
	if dialect != "sqlite" {
		paths = append(paths, "_flowCollections.settings", "_flowCollections.workspaceSettings")
		for _, policy := range journalPolicyFields {
			paths = append(paths, "_flowCollections."+policy.field)
		}
	}
	values := make([]string, 0, len(paths)+len(journalPolicyFields))
	for _, path := range paths {
		values = append(values, extract(path))
	}
	for _, policy := range journalPolicyFields {
		values = append(values, journalInlinePolicySQL(dialect, data, extract(policy.field), policy))
	}
	if dialect == "postgres" {
		// Parse a historical inline root once. Repeating the bytea conversion
		// for each policy field can exhaust database memory on large roots.
		return "(WITH policy_root AS MATERIALIZED (SELECT flow_utf8(" + data + ")::jsonb AS document) SELECT " +
			journalPolicyArray(dialect, values) + " FROM policy_root)"
	}
	return journalPolicyCompareJSON(dialect, data, values)
}

// A legacy root can still hold unsplit records. Project the same fields as
// split capture and keep each entry's original collection key.
func journalInlinePolicySQL(dialect, data, collection string, policy journalPolicyField) string {
	object := policy.field == "teamSettings"
	row := "p.value"
	if dialect == "mysql" && object {
		row = "JSON_EXTRACT(" + collection + ",CONCAT('$.',p.entry_key))"
	}
	item := make([]string, len(policy.paths))
	for i, path := range policy.paths {
		if dialect == "postgres" {
			item[i] = journalPostgresPolicyExtract(row, path)
		} else {
			item[i] = journalPolicyExtract(dialect, row, path)
		}
	}
	value := journalPolicyArray(dialect, item)
	switch dialect {
	case "mysql":
		if object {
			// Inline keys are JSON member names, not bounded SQL record keys.
			return "CASE WHEN JSON_TYPE(" + collection + ")='OBJECT' THEN (SELECT JSON_OBJECTAGG(JSON_UNQUOTE(p.entry_key)," + value + ")" +
				" FROM JSON_TABLE(JSON_KEYS(" + collection + "),'$[*]' COLUMNS(entry_key JSON PATH '$')) AS p) ELSE " + collection + " END"
		}
		return "CASE WHEN JSON_TYPE(" + collection + ")='ARRAY' THEN (SELECT JSON_OBJECTAGG(p.entry_no," + value + ")" +
			" FROM JSON_TABLE(" + collection + ",'$[*]' COLUMNS(entry_no FOR ORDINALITY,value JSON PATH '$')) AS p) ELSE " + collection + " END"
	case "postgres":
		if object {
			return "CASE WHEN jsonb_typeof(" + collection + ")='object' THEN (SELECT jsonb_object_agg(p.key," + value + ") FROM jsonb_each(" + collection + ") AS p) ELSE " + collection + " END"
		}
		return "CASE WHEN jsonb_typeof(" + collection + ")='array' THEN (SELECT jsonb_agg(" + value + " ORDER BY p.entry_no) FROM jsonb_array_elements(" + collection + ") WITH ORDINALITY AS p(value,entry_no)) ELSE " + collection + " END"
	default:
		return "CASE WHEN json_type(CAST(" + data + " AS TEXT),'$." + policy.field + "') IN ('array','object') THEN (SELECT json_group_object(p.key," + value + ")" +
			" FROM json_each(" + collection + ") AS p) ELSE " + collection + " END"
	}
}

var journalApplicationPolicyPaths = []string{"active", "scopes", "teamIds", "allPublicTeams", "allTeams"}

var journalAuthorizationColumns = map[string][]string{
	"workspace_memberships":     {"workspace_id", "user_id", "role", "status"},
	"team_memberships":          {"workspace_id", "team_id", "user_id", "role", "origin"},
	"auth_users":                {"id", "active", "deleted_at", "email", "email_verified_at"},
	"auth_sessions":             {"token_hash", "user_id", "created_at", "expires_at"},
	"auth_session_security":     {"token_hash", "provider", "issuer", "mfa_verified_at"},
	"issue_records":             {"workspace_key", "id", "team_id", "parent_id", "creator_id"},
	"issue_permission_records":  {"workspace_key", "issue_id", "subject_type", "subject_id", "role"},
	"application_installations": {"id", "workspace_key", "client_id", "user_id"},
}

func journalColumnsChanged(dialect string, columns ...string) string {
	conditions := make([]string, len(columns))
	for i, column := range columns {
		left, right := "NEW."+column, "OLD."+column
		if dialect == "mysql" {
			left, right = "CAST("+left+" AS BINARY)", "CAST("+right+" AS BINARY)"
		}
		conditions[i] = journalPolicyDistinct(dialect, left, right)
	}
	return strings.Join(conditions, " OR ")
}
