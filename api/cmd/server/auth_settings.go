package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func verifiedMFAClaim(claims map[string]any) bool {
	values, _ := claims["amr"].([]any)
	for _, value := range values {
		if value == "mfa" {
			return true
		}
	}
	return false
}

func allowedAuthenticationMethod(data domain.Bootstrap, role string, auth store.SessionAuthentication) bool {
	if workspaceAdminRole(role) && !data.WorkspaceSettings.DisableAdminBypass {
		return true
	}
	if auth.Provider == "legacy" && (!data.WorkspaceSettings.EmailAuthEnabled || !data.WorkspaceSettings.GoogleAuthEnabled) {
		return false
	}
	if auth.Provider == "password" && !data.WorkspaceSettings.EmailAuthEnabled {
		return false
	}
	if auth.Provider == "google" && !data.WorkspaceSettings.GoogleAuthEnabled {
		return false
	}
	enforced := false
	authIssuer := strings.TrimRight(strings.TrimSpace(auth.Issuer), "/")
	for _, provider := range data.IdentityProviders {
		if !provider.Enabled || !provider.Enforced {
			continue
		}
		enforced = true
		providerID := strings.TrimSpace(provider.ID)
		providerIssuer := strings.TrimRight(strings.TrimSpace(provider.Issuer), "/")
		if (providerID != "" && auth.Provider == "enterprise:"+providerID) ||
			((auth.Provider == "oidc" || auth.Provider == "saml") && providerIssuer != "" && authIssuer == providerIssuer) {
			return true
		}
	}
	return !enforced
}

func allowedAuthenticationMethodPolicy(data domain.Bootstrap, role string, auth store.SessionAuthentication, enforced, matched bool) bool {
	if workspaceAdminRole(role) && !data.WorkspaceSettings.DisableAdminBypass {
		return true
	}
	if auth.Provider == "legacy" && (!data.WorkspaceSettings.EmailAuthEnabled || !data.WorkspaceSettings.GoogleAuthEnabled) {
		return false
	}
	if auth.Provider == "password" && !data.WorkspaceSettings.EmailAuthEnabled {
		return false
	}
	if auth.Provider == "google" && !data.WorkspaceSettings.GoogleAuthEnabled {
		return false
	}
	return !enforced || matched
}

// authPolicyFailure is a refused authentication-policy check. A zero status
// refuses without writing a response (the request carried no session).
type authPolicyFailure struct {
	status int
	body   map[string]string
	cause  error
}

func (f *authPolicyFailure) write(w http.ResponseWriter) {
	if f.status != 0 && !writeStoreReadUnavailable(w, f.cause) {
		writeJSON(w, f.status, f.body)
	}
}

// policyPrincipal resolves the Flow authentication of a request once: the
// verified chat identity, or the browser session cookie. found is false for a
// request with neither (API keys are filtered out by the callers).
type policyPrincipal struct {
	auth  store.SessionAuthentication
	chat  bool
	found bool
	err   error
}

func (s *server) policyPrincipalFor(ctx context.Context, r *http.Request) policyPrincipal {
	if auth, chat := chatIdentityAuthentication(r); chat {
		return policyPrincipal{auth: auth, chat: true, found: true}
	}
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		return policyPrincipal{}
	}
	auth, err := s.store.SessionAuthentication(ctx, cookie.Value)
	return policyPrincipal{auth: auth, found: err == nil, err: err}
}

// credentialPrincipalFor is policyPrincipalFor for a request that may be an
// in-process tool's: it carries the verified session without a cookie.
func (s *server) credentialPrincipalFor(ctx context.Context, r *http.Request, sessionToken string) policyPrincipal {
	principal := s.policyPrincipalFor(ctx, r)
	if !principal.found && principal.err == nil {
		principal.auth, principal.err = s.store.SessionAuthentication(ctx, sessionToken)
		principal.found = principal.err == nil
	}
	return principal
}

// workspaceAuthenticationFailure checks a principal against one workspace's
// sign-in methods and second-factor requirement. The workspace's identity
// providers are always read here: the metadata handed in by the request path
// carries settings only.
func (s *server) workspaceAuthenticationFailure(ctx context.Context, workspace string, data domain.Bootstrap, role string, principal policyPrincipal, mfaExempt bool) *authPolicyFailure {
	if principal.err != nil {
		return &authPolicyFailure{status: http.StatusServiceUnavailable, body: map[string]string{"error": "could not validate authentication policy"}, cause: principal.err}
	}
	if !principal.found {
		return &authPolicyFailure{}
	}
	auth := principal.auth
	enforced, matched := false, false
	bounded := s.store.BoundedMetadataEnabled()
	if bounded {
		var err error
		enforced, matched, err = s.store.AuthenticationProviderPolicy(ctx, workspace, auth)
		if errors.Is(err, sql.ErrNoRows) {
			return &authPolicyFailure{status: http.StatusForbidden, body: map[string]string{"error": "Workspace authentication policy is unavailable"}}
		}
		if err != nil {
			return &authPolicyFailure{status: http.StatusServiceUnavailable, body: map[string]string{"error": "could not validate authentication policy"}, cause: err}
		}
	} else {
		policy, ok := s.store.WorkspaceMetadataFields(workspace, "identityProviders")
		if !ok {
			return &authPolicyFailure{status: http.StatusForbidden, body: map[string]string{"error": "Workspace authentication policy is unavailable"}}
		}
		data.IdentityProviders = policy.IdentityProviders
	}
	if principal.chat && auth.MFAVerifiedAt != nil && !time.Now().Before(auth.MFAVerifiedAt.Add(workspaceSessionDuration(data.WorkspaceSettings))) {
		// Second-factor evidence ages out with the session it came from.
		auth.MFAVerifiedAt = nil
	}
	allowed := false
	if bounded {
		allowed = allowedAuthenticationMethodPolicy(data, role, auth, enforced, matched)
	} else {
		allowed = allowedAuthenticationMethod(data, role, auth)
	}
	return signInPolicyFailure(data, auth, allowed, mfaExempt)
}

// signInPolicyFailure refuses a sign-in whose method is not allowed or that
// lacks the second factor the workspace asks for.
func signInPolicyFailure(data domain.Bootstrap, auth store.SessionAuthentication, allowed, mfaExempt bool) *authPolicyFailure {
	if !allowed {
		return &authPolicyFailure{status: http.StatusForbidden, body: map[string]string{"error": "Sign in using an authentication method allowed by this workspace", "code": "authentication_method_required"}}
	}
	if !mfaExempt && data.WorkspaceSettings.RequireTwoFactor && auth.MFAVerifiedAt == nil {
		return &authPolicyFailure{status: http.StatusForbidden, body: map[string]string{"error": "Verify a second authentication factor to access this workspace", "code": "mfa_required"}}
	}
	return nil
}

func (s *server) authorizeAuthenticationPolicy(w http.ResponseWriter, r *http.Request, data domain.Bootstrap, role string) bool {
	return s.authorizeSignIn(w, r, data, role, nil)
}

func (s *server) authorizeSignIn(w http.ResponseWriter, r *http.Request, data domain.Bootstrap, role string, evidence *store.SessionAuthentication) bool {
	if s.authDisabled {
		return true
	}
	if _, apiKey := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); apiKey {
		return true
	}
	mfaExempt := strings.HasPrefix(r.URL.Path, "/api/account/mfa") || (r.Method == http.MethodGet && r.URL.Path == "/api/account/passkeys")
	if !mfaExempt && strings.HasPrefix(r.URL.Path, "/api/account/passkeys/register/") {
		// A first enrolment is how a locked-out account gets its second factor.
		passkeys, err := s.accountPasskeys(r.Context(), authUser(r).ID)
		if len(passkeys) == 0 && err != nil {
			writePasskeysUnavailable(w, err)
			return false
		}
		mfaExempt = len(passkeys) == 0
	}
	workspace := strings.TrimSpace(data.Workspace.URLKey)
	if workspace == "" {
		workspace = workspaceKey(r)
	}
	var principal policyPrincipal
	if evidence == nil {
		principal = s.policyPrincipalFor(r.Context(), r)
	} else {
		principal = policyPrincipal{auth: *evidence, found: true}
	}
	failure := s.workspaceAuthenticationFailure(r.Context(), workspace, data, role, principal, mfaExempt)
	if failure != nil {
		failure.write(w)
		return false
	}
	return true
}

// sessionPolicyChecker answers, for one browser request, whether its sign-in
// satisfies a workspace's authentication policy. Browser-session reads that
// are not scoped to one workspace (uploads, signed URLs, sockets) apply it
// to every workspace they would otherwise reach. API keys and OAuth bearer
// tokens carry their own authorization and pass, as on the workspace routes.
type sessionPolicyChecker func(ctx context.Context, workspace, role string) bool

type sessionPolicyKey struct{}

func (s *server) sessionPolicyChecker(r *http.Request) sessionPolicyChecker {
	if s.authDisabled {
		return func(context.Context, string, string) bool { return true }
	}
	if _, apiKey := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); apiKey {
		return func(context.Context, string, string) bool { return true }
	}
	var once sync.Once
	var principal policyPrincipal
	return func(ctx context.Context, workspace, role string) bool {
		once.Do(func() { principal = s.policyPrincipalFor(ctx, r) })
		data, ok := s.store.WorkspaceSettingsMetadata(workspace)
		if !ok {
			return false
		}
		if s.store.BoundedMetadataEnabled() && (s.coordinator != nil || !s.store.LocalSessionPolicyCurrent(workspace, data.WorkspaceSettings)) {
			// Unscoped reads have no workspace freshness gate.
			settings, err := s.store.AuthenticationPolicySettings(ctx, workspace)
			if err != nil {
				recordUploadVisibilityRefusal(ctx, err)
				return false
			}
			data.WorkspaceSettings = settings
		}
		failure := s.workspaceAuthenticationFailure(ctx, workspace, data, role, principal, false)
		if failure != nil {
			recordUploadVisibilityRefusal(ctx, failure.cause)
		}
		return failure == nil
	}
}

// sessionSatisfiesWorkspacePolicy reports whether the request's sign-in method
// and second factor satisfy the named workspace's policy for a member of role.
func (s *server) sessionSatisfiesWorkspacePolicy(r *http.Request, workspace, role string) bool {
	return s.sessionPolicyChecker(r)(r.Context(), workspace, role)
}

// withSessionPolicy lets the membership loops of the file reads skip the
// workspaces this request may not enter.
func (s *server) withSessionPolicy(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), sessionPolicyKey{}, s.sessionPolicyChecker(r)))
}

// workspacePolicyAllows is the ctx form of the check. A context without a
// checker belongs to a caller that is not a browser request.
func workspacePolicyAllows(ctx context.Context, workspace, role string) bool {
	check, ok := ctx.Value(sessionPolicyKey{}).(sessionPolicyChecker)
	return !ok || check(ctx, workspace, role)
}
