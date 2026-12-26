package domain

import (
	"encoding/json"
	"time"
)

// ChatIntegrationRecord contains public application routing information only.
// Credentials are stored separately using the encrypted connector secret store.
type ChatIntegrationRecord struct {
	WorkspaceKey string `json:"workspaceKey"`
	Provider     string `json:"provider"`
	ConnectionID string `json:"connectionId"`
	AppID        string `json:"appId"`
	TenantKey    string `json:"tenantKey"`
	// TenantName is the tenant's name as the platform's tenant information
	// names it, for display.
	TenantName string `json:"tenantName,omitempty"`
	// TenantKeySource says where TenantKey came from: "platform" (the
	// tenant information read with the app's tenant token on a connection
	// check) or "observed" (first seen in the bot's internal groups or a
	// linked account, while the app lacks the tenant information
	// permission). Empty for keys recorded before the source was kept.
	TenantKeySource string `json:"tenantKeySource,omitempty" enum:"platform,observed"`
	BotOpenID       string `json:"botOpenId"`
	Name            string `json:"name"`
	// Connected means the enterprise tenant authorization is current: the
	// application's credentials last obtained a tenant token and read the
	// bot's info (the tenant administrator approved and published the app).
	Connected bool      `json:"connected"`
	UpdatedAt time.Time `json:"updatedAt"`
	// TenantAuthorization records the automatic tenant authorization.
	// Records stored while tenant authorization was a sign-in step carry
	// older fields, which are ignored; their next successful check rewrites
	// it.
	TenantAuthorization *ChatTenantAuthorization `json:"tenantAuthorization,omitempty"`
	// TenantCheck is the latest automatic tenant check.
	TenantCheck *ChatTenantCheck `json:"tenantCheck,omitempty"`
}

// ChatTenantAuthorization: the tenant was authorized automatically when the
// application's credentials obtained a tenant token and read the bot's info.
type ChatTenantAuthorization struct {
	// TenantKey is empty until the platform names the tenant (its tenant
	// information, or while that is not readable the bot's internal groups
	// or a member's linked account).
	TenantKey    string    `json:"tenantKey,omitempty"`
	AuthorizedAt time.Time `json:"authorizedAt"`
	// ConfiguredBy is the workspace administrator who configured or last
	// tested the connection, for the record.
	ConfiguredBy string `json:"configuredBy,omitempty"`
}

// ChatTenantCheck is the outcome of the latest automatic tenant check.
type ChatTenantCheck struct {
	CheckedAt time.Time `json:"checkedAt"`
	// ErrorCode is the stable code of a failed check, such as
	// chat_tenant_not_approved or chat_tenant_mismatch.
	ErrorCode string `json:"errorCode,omitempty"`
	// TenantInfoErrorCode is set when a successful check could not read the
	// tenant's information: chat_tenant_info_permission_missing (the app
	// lacks the tenant information permission) or
	// chat_tenant_info_unavailable.
	TenantInfoErrorCode string `json:"tenantInfoErrorCode,omitempty"`
	// ReportedTenantKey is, on chat_tenant_mismatch, the tenant key the
	// platform reported instead of the recorded one.
	ReportedTenantKey string `json:"reportedTenantKey,omitempty"`
	// MissingScopes are the message permissions the tenant has not granted
	// the app, as the platform's grant list reports them on a successful
	// check: im:message.group_at_msg:readonly (group mentions),
	// im:message.group_msg (thread replies without a mention) and
	// im:message.p2p_msg:readonly (direct messages). ScopesUnchecked is set
	// when that list could not be read.
	MissingScopes   []string `json:"missingScopes,omitempty"`
	ScopesUnchecked bool     `json:"scopesUnchecked,omitempty"`
}

const (
	ChatBindingRoleWorkspaceAdmin = "workspace_admin"
	ChatBindingRoleTeamOwner      = "team_owner"
)

// ChatBindingAuthorization is set by the server: who authorized sharing the
// team with the group, in which capacity, and whether the team is private.
type ChatBindingAuthorization struct {
	UserID       string    `json:"userId"`
	Role         string    `json:"role" enum:"workspace_admin,team_owner"`
	AuthorizedAt time.Time `json:"authorizedAt"`
	// PrivateTeam is true when the team was private at authorization. A
	// private team binding delivers only while its authorizer can still
	// administer the team.
	PrivateTeam bool `json:"privateTeam"`
}

type ChatBinding struct {
	ID           string `json:"id"`
	ConnectionID string `json:"connectionId"`
	ChatID       string `json:"chatId"`
	ChatName     string `json:"chatName"`
	TeamID       string `json:"teamId"`
	// ProjectID is the binding's project when it covers exactly one; kept
	// for readers of the single-project form. ProjectIDs is the scope.
	ProjectID string `json:"projectId,omitempty"`
	// ProjectIDs limits the binding to these projects of the team; empty
	// covers all of the team's issues and projects.
	ProjectIDs  []string `json:"projectIds,omitempty"`
	TemplateID  string   `json:"templateId,omitempty"`
	Events      []string `json:"events"`
	Enabled     bool     `json:"enabled"`
	AllowCreate bool     `json:"allowCreate"`
	AllowUpdate bool     `json:"allowUpdate"`
	// Requests lets the group's members turn messages into requests in the
	// team's triage; absent or disabled turns request intake off.
	Requests *ChatBindingRequests `json:"requests,omitempty"`
	// Language is the language of the cards and messages Flow posts in the
	// group; empty uses the platform's default (Feishu Chinese, Lark
	// English).
	Language  string    `json:"language,omitempty" enum:"en-US,zh-CN"`
	CreatedAt time.Time `json:"createdAt"`
	// Authorization is recorded by the server whenever the binding is
	// created or its scope changes.
	Authorization *ChatBindingAuthorization `json:"authorization,omitempty"`
	// RevokedAt marks a revoked binding. It stays listed as a record and
	// never delivers or accepts group actions again.
	RevokedAt *time.Time `json:"revokedAt,omitempty"`
	RevokedBy string     `json:"revokedBy,omitempty"`
	// LastSkipped is set by the server: the latest event for the binding's
	// team that it did not deliver because a sharing rule blocked it. A
	// save clears it.
	LastSkipped *ChatBindingSkip `json:"lastSkipped,omitempty"`
}

// ChatBindingSkip records an event a binding did not deliver and why.
// Reason is one of the ChatBindingBlocked codes.
type ChatBindingSkip struct {
	Reason    string    `json:"reason"`
	EventID   string    `json:"eventId"`
	EventType string    `json:"eventType"`
	At        time.Time `json:"at"`
}

// Why a group binding does not deliver: its blocked reason (now) and the
// reason of its last skipped event.
const (
	// ChatBindingBlockedHIPAA: the workspace has HIPAA compliance on.
	ChatBindingBlockedHIPAA = "hipaa"
	// ChatBindingBlockedRevoked: the binding was revoked.
	ChatBindingBlockedRevoked = "revoked"
	// ChatBindingBlockedTeamInactive: the team, or a parent team, is
	// archived, retired or missing.
	ChatBindingBlockedTeamInactive = "team_inactive"
	// ChatBindingBlockedTeamPrivate: the team (or a parent team) is private
	// and the binding has no private-team authorization.
	ChatBindingBlockedTeamPrivate = "team_private_needs_authorization"
	// ChatBindingBlockedTeamMembersOnly: the team is public but limited to
	// its members or owners (on it or a parent), so non-members cannot see
	// it, and the binding has no private-team authorization.
	ChatBindingBlockedTeamMembersOnly = "team_members_only_needs_authorization"
	// ChatBindingBlockedAuthorizer: the person who authorized a private
	// team binding can no longer administer the team.
	ChatBindingBlockedAuthorizer = "authorizer_lost_access"
	// ChatBindingBlockedProjects: a project of the binding is archived,
	// left the team or is shared with a team the group may not see.
	ChatBindingBlockedProjects = "project_out_of_scope"
	// ChatBindingBlockedTemplate: the binding's template is missing or no
	// longer fits its team and projects.
	ChatBindingBlockedTemplate = "template_not_permitted"
	// ChatBindingBlockedIssueRestricted: the issue has its own access
	// restrictions (last skipped only).
	ChatBindingBlockedIssueRestricted = "issue_restricted"
	// ChatBindingBlockedInitiative: an initiative's contributing team may
	// not be shared with the group (last skipped only).
	ChatBindingBlockedInitiative = "initiative_out_of_scope"
)

type ChatIdentity struct {
	UserID    string `json:"userId"`
	OpenID    string `json:"openId"`
	TenantKey string `json:"tenantKey"`
	Name      string `json:"name,omitempty"`
	// PersonalDelivery is "unavailable" after the platform refused a
	// personal notification because the app is not available to this
	// account (its availability range); a later successful one clears it.
	PersonalDelivery string     `json:"personalDelivery,omitempty" enum:"unavailable"`
	AuthProvider     string     `json:"-"`
	AuthIssuer       string     `json:"-"`
	MFAVerifiedAt    *time.Time `json:"-"`
	// AuthenticatedAt is when the member consented from a signed-in session.
	// The workspace session duration is measured from it.
	AuthenticatedAt time.Time `json:"-"`
	StoredPayload   string    `json:"-"` // Original bytes for conditional delivery updates.
}

type ChatAction struct {
	ID           string          `json:"id"`
	WorkspaceKey string          `json:"workspaceKey"`
	ConnectionID string          `json:"connectionId"`
	UserID       string          `json:"userId"`
	Payload      json.RawMessage `json:"payload"`
	ExpiresAt    time.Time       `json:"expiresAt"`
}

type ChatMessage struct {
	ID              string    `json:"id"`
	WorkspaceKey    string    `json:"workspaceKey"`
	ConnectionID    string    `json:"connectionId"`
	ChatID          string    `json:"chatId"`
	MessageID       string    `json:"messageId"`
	IssueID         string    `json:"issueId"`
	SourceMessageID string    `json:"sourceMessageId,omitempty"`
	Version         string    `json:"version,omitempty"`
	UpdatedAt       time.Time `json:"updatedAt"`
	CreatedAt       time.Time `json:"createdAt"`
}

// ChatJob is a durable inbox or outbox entry. LeaseUntil is also the claim
// token: an expired worker cannot finish a job claimed by another instance.
type ChatJob struct {
	ID           string          `json:"id"`
	WorkspaceKey string          `json:"workspaceKey"`
	ConnectionID string          `json:"connectionId"`
	Kind         string          `json:"kind"`
	DedupKey     string          `json:"dedupKey"`
	Payload      json.RawMessage `json:"payload"`
	Status       string          `json:"status"`
	Attempts     int             `json:"attempts"`
	RunAt        time.Time       `json:"runAt"`
	LeaseUntil   time.Time       `json:"leaseUntil"`
	LastError    string          `json:"lastError,omitempty"`
}
