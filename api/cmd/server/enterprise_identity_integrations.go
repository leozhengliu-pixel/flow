package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

func (s *server) listIdentityProviders(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.workspaceData(r).IdentityProviders)
}

func validateIdentityProvider(input domain.IdentityProvider) error {
	input.Type = strings.ToLower(strings.TrimSpace(input.Type))
	if !slices.Contains([]string{"oidc", "saml"}, input.Type) || strings.TrimSpace(input.Name) == "" {
		return errInvalid
	}
	u, err := url.Parse(strings.TrimSpace(input.Issuer))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errInvalid
	}
	if input.Type == "oidc" && strings.TrimSpace(input.ClientID) == "" {
		return errInvalid
	}
	if input.ClientSecretEnv != "" && !strings.HasPrefix(input.ClientSecretEnv, "FLOW_IDP_") {
		return errInvalid
	}
	for _, domainName := range input.Domains {
		if strings.Contains(domainName, "@") || strings.ContainsAny(domainName, "/: ") || !strings.Contains(domainName, ".") {
			return errInvalid
		}
	}
	if input.DefaultRole != "" && !identityRoleValid(input.DefaultRole) {
		return errInvalid
	}
	for _, mapped := range input.RoleMapping {
		if !identityRoleValid(mapped) {
			return errInvalid
		}
	}
	return nil
}

func (s *server) createIdentityProvider(w http.ResponseWriter, r *http.Request) {
	var input domain.IdentityProvider
	if !decodeJSON(w, r, &input) {
		return
	}
	if validateIdentityProvider(input) != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid identity provider")
		return
	}
	now := time.Now().UTC()
	input.ID = idgen.New("idp_")
	input.WorkspaceID = s.workspaceData(r).Workspace.ID
	input.CreatedAt = now
	input.UpdatedAt = now
	input.DiscoveryStatus = "unverified"
	if input.Scopes == nil {
		input.Scopes = []string{"openid", "profile", "email"}
	}
	if input.DefaultRole == "" {
		input.DefaultRole = "member"
	}
	if input.RoleMapping == nil {
		input.RoleMapping = map[string]string{}
	}
	input.Domains = uniqueLower(input.Domains)
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "identity_provider.created", input.ID, nil, func(data *domain.Bootstrap) error {
		data.IdentityProviders = append(data.IdentityProviders, input)
		return nil
	})
	respondMutation(w, err, http.StatusCreated, input)
}

func (s *server) updateIdentityProvider(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Type            *string            `json:"type"`
		Name            *string            `json:"name"`
		Issuer          *string            `json:"issuer"`
		ClientID        *string            `json:"clientId"`
		ClientSecretEnv *string            `json:"clientSecretEnv"`
		Scopes          *[]string          `json:"scopes"`
		Domains         *[]string          `json:"domains"`
		Enabled         *bool              `json:"enabled"`
		Enforced        *bool              `json:"enforced"`
		RoleClaim       *string            `json:"roleClaim"`
		RoleMapping     *map[string]string `json:"roleMapping"`
		DefaultRole     *string            `json:"defaultRole"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	var result domain.IdentityProvider
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "identity_provider.updated", r.PathValue("id"), nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "identityProviders", ID: r.PathValue("id")}}}, func(data *domain.Bootstrap) error {
		i := slices.IndexFunc(data.IdentityProviders, func(v domain.IdentityProvider) bool { return v.ID == r.PathValue("id") })
		if i < 0 {
			return errNotFound
		}
		current := data.IdentityProviders[i]
		if input.Name != nil {
			current.Name = strings.TrimSpace(*input.Name)
		}
		if input.Issuer != nil {
			current.Issuer = strings.TrimSpace(*input.Issuer)
		}
		if input.ClientID != nil {
			current.ClientID = strings.TrimSpace(*input.ClientID)
		}
		if input.ClientSecretEnv != nil {
			current.ClientSecretEnv = strings.TrimSpace(*input.ClientSecretEnv)
		}
		if input.Type != nil {
			current.Type = strings.ToLower(strings.TrimSpace(*input.Type))
		}
		if input.Scopes != nil {
			current.Scopes = uniqueLower(*input.Scopes)
		}
		if input.Domains != nil {
			current.Domains = uniqueLower(*input.Domains)
		}
		if input.Enabled != nil {
			current.Enabled = *input.Enabled
		}
		if input.Enforced != nil {
			current.Enforced = *input.Enforced
		}
		if input.RoleClaim != nil {
			current.RoleClaim = strings.TrimSpace(*input.RoleClaim)
		}
		if input.RoleMapping != nil {
			current.RoleMapping = map[string]string{}
			for key, value := range *input.RoleMapping {
				mapped := strings.ToLower(strings.TrimSpace(value))
				if identityRoleValid(mapped) {
					current.RoleMapping[strings.ToLower(strings.TrimSpace(key))] = mapped
				}
			}
		}
		if input.DefaultRole != nil {
			role := strings.ToLower(strings.TrimSpace(*input.DefaultRole))
			if !identityRoleValid(role) {
				return errInvalid
			}
			current.DefaultRole = role
		}
		if validateIdentityProvider(current) != nil {
			return errInvalid
		}
		if unchangedEdit(data.IdentityProviders[i], current) {
			result = data.IdentityProviders[i]
			return store.ErrNoMutation
		}
		current.UpdatedAt = time.Now().UTC()
		data.IdentityProviders[i] = current
		result = current
		return nil
	})
	respondMutation(w, err, http.StatusOK, result)
}

func (s *server) deleteIdentityProvider(w http.ResponseWriter, r *http.Request) {
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "identity_provider.deleted", r.PathValue("id"), nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "identityProviders", ID: r.PathValue("id")}}}, func(data *domain.Bootstrap) error {
		before := len(data.IdentityProviders)
		data.IdentityProviders = slices.DeleteFunc(data.IdentityProviders, func(v domain.IdentityProvider) bool { return v.ID == r.PathValue("id") })
		if before == len(data.IdentityProviders) {
			return errNotFound
		}
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) verifyIdentityProvider(w http.ResponseWriter, r *http.Request) {
	scope := store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "identityProviders", ID: r.PathValue("id")}}}
	if s.store.BoundedMetadataEnabled() {
		if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok && !apiKeyHasScope(key, "admin") {
			// Invisible providers must not disclose their size through a budget error.
			scope.Read = nil
		}
	}
	data, ok := s.workspaceDataScoped(w, r, scope)
	if !ok {
		return
	}
	index := slices.IndexFunc(data.IdentityProviders, func(v domain.IdentityProvider) bool { return v.ID == r.PathValue("id") })
	if index < 0 {
		writeError(w, http.StatusNotFound, "identity provider not found")
		return
	}
	snapshot := data.IdentityProviders[index]
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	client := secureOutboundClient(5*time.Second, outboundTrustedPrivate)
	if err := outboundEndpointError(ctx, snapshot.Issuer, outboundTrustedPrivate); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "identity provider URL is not reachable: "+err.Error())
		return
	}
	if snapshot.Type == "oidc" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(snapshot.Issuer, "/")+"/.well-known/openid-configuration", nil)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid identity provider URL")
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			writeError(w, http.StatusBadGateway, "identity provider verification failed")
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			writeError(w, http.StatusBadGateway, "identity provider metadata was unavailable")
			return
		}
		var metadata struct {
			Issuer                string `json:"issuer"`
			AuthorizationEndpoint string `json:"authorization_endpoint"`
			TokenEndpoint         string `json:"token_endpoint"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&metadata) != nil || strings.TrimRight(metadata.Issuer, "/") != strings.TrimRight(snapshot.Issuer, "/") || !safeOutboundHTTPS(ctx, metadata.AuthorizationEndpoint, outboundTrustedPrivate) || !safeOutboundHTTPS(ctx, metadata.TokenEndpoint, outboundTrustedPrivate) {
			writeError(w, http.StatusUnprocessableEntity, "identity provider metadata is invalid")
			return
		}
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, snapshot.Issuer, nil)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid metadata URL")
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			writeError(w, http.StatusBadGateway, "identity provider verification failed")
			return
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			writeError(w, http.StatusBadGateway, "identity provider metadata was unavailable")
			return
		}
	}
	var result domain.IdentityProvider
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "identity_provider.verified", r.PathValue("id"), nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "identityProviders", ID: r.PathValue("id")}}}, func(data *domain.Bootstrap) error {
		i := slices.IndexFunc(data.IdentityProviders, func(v domain.IdentityProvider) bool { return v.ID == snapshot.ID })
		if i < 0 {
			return errNotFound
		}
		p := &data.IdentityProviders[i]
		if p.UpdatedAt != snapshot.UpdatedAt || p.Issuer != snapshot.Issuer {
			return errors.New("identity provider changed while verification was in progress")
		}
		now := time.Now().UTC()
		p.LastVerifiedAt = &now
		p.DiscoveryStatus = "verified"
		p.UpdatedAt = now
		result = *p
		return nil
	})
	respondMutation(w, err, http.StatusOK, result)
}

func (s *server) discoverWorkspaceSSO(w http.ResponseWriter, r *http.Request) {
	email := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("email")))
	at := strings.LastIndex(email, "@")
	if at < 1 || at == len(email)-1 {
		writeError(w, http.StatusBadRequest, "valid email is required")
		return
	}
	domainName := email[at+1:]
	items := []map[string]string{}
	// Workspaces are deliberately scanned without returning issuer or client identifiers.
	for _, key := range s.store.WorkspaceKeys() {
		data, ok := s.store.WorkspaceMetadata(key)
		if !ok {
			continue
		}
		for _, p := range data.IdentityProviders {
			if p.Enabled && p.DiscoveryStatus == "verified" && slices.Contains(p.Domains, domainName) {
				items = append(items, map[string]string{"id": p.ID, "name": p.Name, "type": p.Type, "workspace": data.Workspace.URLKey, "startUrl": "/api/auth/enterprise/" + url.PathEscape(p.ID) + "/start?workspace=" + url.QueryEscape(data.Workspace.URLKey)})
				if len(items) >= 10 {
					writeJSON(w, http.StatusOK, items)
					return
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, items)
}

func enterpriseProviderKey(workspaceKey, providerID string) string {
	return "enterprise~" + workspaceKey + "~" + providerID
}
func parseEnterpriseProviderKey(value string) (string, string, bool) {
	parts := strings.Split(value, "~")
	return func() (string, string, bool) {
		if len(parts) != 3 || parts[0] != "enterprise" {
			return "", "", false
		}
		return parts[1], parts[2], true
	}()
}

func (s *server) enterpriseOIDCClient(ctx context.Context, workspaceKey, providerID string) (*oidcClient, domain.IdentityProvider, error) {
	data, ok, err := s.store.WorkspaceMetadataScoped(ctx, workspaceKey, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "identityProviders", ID: providerID}}})
	if err != nil {
		return nil, domain.IdentityProvider{}, err
	}
	if !ok {
		return nil, domain.IdentityProvider{}, errNotFound
	}
	i := slices.IndexFunc(data.IdentityProviders, func(v domain.IdentityProvider) bool {
		return v.ID == providerID && v.Type == "oidc" && v.Enabled && v.DiscoveryStatus == "verified"
	})
	if i < 0 {
		return nil, domain.IdentityProvider{}, errNotFound
	}
	p := data.IdentityProviders[i]
	if !safeOutboundHTTPS(ctx, p.Issuer, outboundTrustedPrivate) {
		return nil, p, errors.New("unsafe identity provider issuer")
	}
	secret := ""
	if strings.HasPrefix(p.ClientSecretEnv, "FLOW_IDP_") {
		secret = os.Getenv(p.ClientSecretEnv)
	}
	if p.ClientSecretEnv != "" && secret == "" {
		return nil, p, errors.New("identity provider client secret is not configured")
	}
	redirect := strings.TrimRight(s.allowedOrigin, "/") + "/api/auth/enterprise/" + url.PathEscape(p.ID) + "/callback?workspace=" + url.QueryEscape(workspaceKey)
	ctx = oidc.ClientContext(ctx, secureOutboundClient(10*time.Second, outboundTrustedPrivate))
	client, err := discoverOIDC(ctx, p.Name, p.Issuer, p.ClientID, secret, redirect, p.Scopes)
	if err != nil {
		return nil, p, err
	}
	// The discovery document is remote data: its endpoints get the same
	// check as the issuer before the client secret is ever sent to them.
	if !safeOutboundHTTPS(ctx, client.oauth.Endpoint.AuthURL, outboundTrustedPrivate) || !safeOutboundHTTPS(ctx, client.oauth.Endpoint.TokenURL, outboundTrustedPrivate) {
		return nil, p, errors.New("unsafe identity provider endpoint")
	}
	return client, p, nil
}

// enterpriseOIDCContext carries the outbound-policy HTTP client for the token
// exchange and token verification (oauth2 and go-oidc read it from the
// context; without it they would use http.DefaultClient).
func enterpriseOIDCContext(ctx context.Context) context.Context {
	return oidc.ClientContext(ctx, secureOutboundClient(10*time.Second, outboundTrustedPrivate))
}

func (s *server) startEnterpriseOIDC(w http.ResponseWriter, r *http.Request) {
	s.beginEnterpriseOIDC(w, r, false)
}

// startEnterpriseOIDCLink starts the round trip for a signed-in account that
// links a workspace identity provider from its settings.
func (s *server) startEnterpriseOIDCLink(w http.ResponseWriter, r *http.Request) {
	s.beginEnterpriseOIDC(w, r, true)
}

func (s *server) beginEnterpriseOIDC(w http.ResponseWriter, r *http.Request, link bool) {
	workspaceKey := strings.TrimSpace(r.URL.Query().Get("workspace"))
	providerID := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	client, _, err := s.enterpriseOIDCClient(ctx, workspaceKey, providerID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "identity provider is unavailable")
		return
	}
	state, nonce, verifier := randomURLToken(32), randomURLToken(32), randomURLToken(48)
	external := externalAuthState{State: state, Nonce: nonce, Verifier: verifier, Provider: enterpriseProviderKey(workspaceKey, providerID)}
	if link {
		if authUser(r).ID == "" {
			writeError(w, http.StatusUnauthorized, "Sign in required")
			return
		}
		external.Link, external.LinkWorkspace = true, workspaceKey
	}
	encoded := encodeExternalState(external)
	http.SetCookie(w, &http.Cookie{Name: externalAuthCookie, Value: encoded, Path: "/api/auth/", HttpOnly: true, Secure: secureCookie(r), SameSite: http.SameSiteLaxMode, MaxAge: 600})
	challenge := sha256.Sum256([]byte(verifier))
	redirect := client.oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.SetAuthURLParam("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:])), oauth2.SetAuthURLParam("code_challenge_method", "S256"))
	http.Redirect(w, r, redirect, http.StatusFound)
}

func (s *server) finishEnterpriseOIDC(w http.ResponseWriter, r *http.Request) {
	state, err := readExternalState(r)
	workspaceKey, providerID, ok := parseEnterpriseProviderKey(state.Provider)
	if err != nil || !ok || providerID != r.PathValue("id") || workspaceKey != r.URL.Query().Get("workspace") || state.State != r.URL.Query().Get("state") {
		writeError(w, http.StatusBadRequest, "invalid authentication state")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	client, provider, err := s.enterpriseOIDCClient(ctx, workspaceKey, providerID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "identity provider is unavailable")
		return
	}
	ctx = enterpriseOIDCContext(ctx)
	token, err := client.oauth.Exchange(ctx, r.URL.Query().Get("code"), oauth2.SetAuthURLParam("code_verifier", state.Verifier))
	if err != nil {
		writeError(w, http.StatusBadGateway, "identity provider token exchange failed")
		return
	}
	raw, _ := token.Extra("id_token").(string)
	idToken, err := client.verifier.Verify(ctx, raw)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid identity token")
		return
	}
	claims := map[string]any{}
	if idToken.Claims(&claims) != nil || stringClaim(claims, "nonce") != state.Nonce {
		writeError(w, http.StatusUnauthorized, "invalid identity token claims")
		return
	}
	subject, email, name, picture := stringClaim(claims, "sub"), stringClaim(claims, "email"), stringClaim(claims, "name"), stringClaim(claims, "picture")
	if subject == "" {
		writeError(w, http.StatusForbidden, "identity subject is required")
		return
	}
	// The workspace admin controls the issuer and the domain list, so neither
	// proves who owns an email. The email picks an existing account only when
	// the provider states email_verified: true, the domain is in the
	// provider's domain list, and the account is already an active member of
	// this workspace; otherwise the person links the provider from settings.
	domainListed := false
	if email != "" && len(provider.Domains) > 0 {
		at := strings.LastIndex(email, "@")
		if at < 0 || !slices.Contains(provider.Domains, strings.ToLower(email[at+1:])) {
			writeError(w, http.StatusForbidden, "identity domain is not allowed")
			return
		}
		domainListed = true
	}
	emailVerified := oidcEmailVerified(claims)
	emailTrusted := domainListed && emailVerified
	if name == "" {
		name = stringClaim(claims, "preferred_username")
	}
	claimsJSON, _ := json.Marshal(claims)
	workspaceID, err := s.store.WorkspaceIDForKey(ctx, workspaceKey)
	if err != nil {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	appURL := strings.TrimRight(s.allowedOrigin, "/")
	if state.Link {
		user, ok := s.linkSessionUser(r)
		if !ok {
			redirectAuthError(w, r, appURL, "Sign in to your account to link this provider.")
			return
		}
		if err := s.store.LinkExternalIdentity(ctx, user.ID, "enterprise:"+provider.ID, provider.Issuer, subject, stringClaim(claims, "preferred_username"), string(claimsJSON)); err != nil {
			s.recordAccountAudit(r, user, workspaceKey, "external_identity_linked", store.AuditResultFailure, map[string]any{"provider": "enterprise:" + provider.ID, "issuer": provider.Issuer, "reason": signInFailureReason(err)})
			message := "could not link this identity"
			if errors.Is(err, store.ErrIdentityConflict) {
				message = "This identity is already linked to another account."
			}
			redirectAuthError(w, r, appURL, message)
			return
		}
		s.recordAccountAudit(r, user, workspaceKey, "external_identity_linked", store.AuditResultSuccess, map[string]any{"provider": "enterprise:" + provider.ID, "issuer": provider.Issuer})
		clearExternalState(w, r)
		http.Redirect(w, r, linkSettingsRedirect(appURL, state.LinkWorkspace), http.StatusFound)
		return
	}
	autoProvision := s.externalAuth != nil && s.externalAuth.config.AutoProvision
	policy := store.ExternalLinkPolicy{TrustedEmail: emailTrusted && email != "", UnverifiedEmail: !emailVerified, MembershipWorkspaceID: workspaceID}
	session, sessionToken, err := s.store.LoginExternalIdentityWithPolicy(ctx, "enterprise:"+provider.ID, provider.Issuer, subject, stringClaim(claims, "preferred_username"), email, name, picture, string(claimsJSON), autoProvision, policy)
	if err != nil {
		if errors.Is(err, store.ErrIdentityConflict) {
			redirectAuthError(w, r, appURL, identityConflictMessage)
			return
		}
		writeError(w, http.StatusForbidden, "could not create Flow session")
		return
	}
	if err := s.store.SetSessionAuthentication(ctx, sessionToken, "enterprise:"+provider.ID, provider.Issuer, verifiedMFAClaim(claims)); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save authentication context")
		return
	}
	if autoProvision {
		if err = s.store.EnsureWorkspaceMembership(ctx, workspaceID, session.User.ID); err != nil {
			writeError(w, http.StatusInternalServerError, "could not grant workspace access")
			return
		}
	} else {
		if _, status, membershipErr := s.store.WorkspaceRole(ctx, workspaceID, session.User.ID); membershipErr != nil || status != "active" {
			writeError(w, http.StatusForbidden, "workspace invitation required")
			return
		}
	}
	// SCIM provisioning owns the role of the members it manages.
	if role := identityRole(provider, claims); role != "" && !s.scimManagesMember(ctx, workspaceID, session.User.ID) {
		if err := s.store.UpdateMemberRole(ctx, workspaceID, session.User.ID, role); err != nil {
			writeError(w, http.StatusInternalServerError, "could not apply identity role")
			return
		}
	}
	clearExternalState(w, r)
	setSessionCookie(w, r, sessionToken, session.ExpiresAt)
	s.afterSignIn(w, r, session)
	http.Redirect(w, r, strings.TrimRight(s.allowedOrigin, "/")+"/"+workspaceKey, http.StatusFound)
}

func uniqueLower(values []string) []string {
	result := []string{}
	for _, v := range values {
		v = strings.ToLower(strings.TrimSpace(v))
		if v != "" && !slices.Contains(result, v) {
			result = append(result, v)
		}
	}
	return result
}

func identityRole(provider domain.IdentityProvider, claims map[string]any) string {
	role := ""
	if provider.RoleClaim != "" {
		role = roleClaimValue(claims, provider.RoleClaim)
	}
	if role == "" {
		role = provider.DefaultRole
	}
	if mapped := provider.RoleMapping[strings.ToLower(strings.TrimSpace(role))]; mapped != "" {
		role = mapped
	}
	role = strings.ToLower(strings.TrimSpace(role))
	if !identityRoleValid(role) {
		role = strings.ToLower(strings.TrimSpace(provider.DefaultRole))
	}
	if !identityRoleValid(role) {
		return ""
	}
	return role
}

func roleClaimValue(claims map[string]any, claim string) string {
	value, ok := claims[strings.TrimSpace(claim)]
	if !ok {
		return ""
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	if values, ok := value.([]any); ok {
		for _, item := range values {
			if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
				return strings.TrimSpace(text)
			}
		}
	}
	return ""
}

func identityRoleValid(role string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	return role == "owner" || role == "admin" || role == "member" || role == "guest"
}
func uniqueTrimmed(values []string) []string {
	result := []string{}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" && !slices.Contains(result, v) {
			result = append(result, v)
		}
	}
	return result
}

func redactIntegrationConnection(item domain.IntegrationConnection) domain.IntegrationConnection {
	if item.Status == "configured" && item.OAuthAuthorized && item.OAuthCompletedAt != nil && item.LastError == "" {
		item.Status = "connected"
	}
	// The tokens are not on the connection (they are in encrypted storage);
	// the single-use OAuth state is.
	item.OAuthState = ""
	config := map[string]string{}
	for key, value := range item.Config {
		lower := strings.ToLower(key)
		if strings.Contains(lower, "secret") || strings.Contains(lower, "token") || strings.Contains(lower, "password") || strings.Contains(lower, "privatekey") {
			if strings.HasSuffix(lower, "env") || lower == "tokenhint" {
				config[key] = value
			}
			continue
		}
		config[key] = value
	}
	item.Config = config
	return item
}

func (s *server) listAccountIdentities(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListAuthIdentities(r.Context(), authUser(r).ID)
	respondMutation(w, err, http.StatusOK, items)
}
func (s *server) unlinkAccountIdentity(w http.ResponseWriter, r *http.Request) {
	err := s.store.UnlinkAuthIdentity(r.Context(), authUser(r).ID, r.PathValue("id"))
	respondMutation(w, err, http.StatusNoContent, nil)
}
func (s *server) revokeAccountSession(w http.ResponseWriter, r *http.Request) {
	cookie, _ := r.Cookie(sessionCookieName)
	err := s.store.RevokeSession(r.Context(), authUser(r).ID, r.PathValue("id"), cookie.Value)
	if err == nil {
		s.recordAccountAudit(r, authUser(r), "", "session_revoked", store.AuditResultSuccess, map[string]any{"sessionId": r.PathValue("id")})
	}
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) upsertGitAutomation(w http.ResponseWriter, r *http.Request) {
	var input domain.GitAutomationState
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.TeamID == "" || input.Repository == "" || input.Event == "" || input.WorkflowStateID == "" {
		writeError(w, http.StatusUnprocessableEntity, "team, repository, event, and workflow state are required")
		return
	}
	var result domain.GitAutomationState
	role, teamRoles, ok := s.requestWorkspaceRole(w, r)
	if !ok {
		return
	}
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "git_automation.upserted", input.ID, input, func(data *domain.Bootstrap) error {
		if !teamSettingsWriteAllowed(data, input.TeamID, teamRoles, role) {
			return store.ErrAuthForbidden
		}
		if existing := slices.IndexFunc(data.GitAutomationStates, func(v domain.GitAutomationState) bool { return v.ID == input.ID && input.ID != "" }); existing >= 0 && !teamSettingsWriteAllowed(data, data.GitAutomationStates[existing].TeamID, teamRoles, role) {
			return store.ErrAuthForbidden
		}
		if !slices.ContainsFunc(data.Teams, func(v domain.Team) bool { return v.ID == input.TeamID }) || !slices.ContainsFunc(data.States, func(v domain.WorkflowState) bool {
			return v.ID == input.WorkflowStateID && (v.TeamID == input.TeamID || v.TeamID == "")
		}) {
			return errInvalid
		}
		now := time.Now().UTC()
		i := slices.IndexFunc(data.GitAutomationStates, func(v domain.GitAutomationState) bool { return v.ID == input.ID && input.ID != "" })
		created := i < 0
		if created {
			input.ID = idgen.New("git_automation_")
			input.CreatedAt = now
			data.GitAutomationStates = append(data.GitAutomationStates, input)
			i = len(data.GitAutomationStates) - 1
		}
		input.CreatedAt = data.GitAutomationStates[i].CreatedAt
		if !created && unchangedEdit(data.GitAutomationStates[i], input) {
			result = data.GitAutomationStates[i]
			return store.ErrNoMutation
		}
		input.UpdatedAt = now
		data.GitAutomationStates[i] = input
		result = input
		return nil
	})
	respondMutation(w, err, http.StatusOK, result)
}
func (s *server) deleteGitAutomation(w http.ResponseWriter, r *http.Request) {
	role, teamRoles, ok := s.requestWorkspaceRole(w, r)
	if !ok {
		return
	}
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "git_automation.deleted", r.PathValue("id"), nil, func(data *domain.Bootstrap) error {
		if existing := slices.IndexFunc(data.GitAutomationStates, func(v domain.GitAutomationState) bool { return v.ID == r.PathValue("id") }); existing >= 0 && !teamSettingsWriteAllowed(data, data.GitAutomationStates[existing].TeamID, teamRoles, role) {
			return store.ErrAuthForbidden
		}
		before := len(data.GitAutomationStates)
		data.GitAutomationStates = slices.DeleteFunc(data.GitAutomationStates, func(v domain.GitAutomationState) bool { return v.ID == r.PathValue("id") })
		if before == len(data.GitAutomationStates) {
			return errNotFound
		}
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}
func (s *server) upsertTargetBranch(w http.ResponseWriter, r *http.Request) {
	var input domain.TargetBranch
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.TeamID == "" || input.Repository == "" || input.Branch == "" {
		writeError(w, http.StatusUnprocessableEntity, "team, repository, and branch are required")
		return
	}
	var result domain.TargetBranch
	role, teamRoles, ok := s.requestWorkspaceRole(w, r)
	if !ok {
		return
	}
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "target_branch.upserted", input.ID, input, func(data *domain.Bootstrap) error {
		if !teamSettingsWriteAllowed(data, input.TeamID, teamRoles, role) {
			return store.ErrAuthForbidden
		}
		if existing := slices.IndexFunc(data.TargetBranches, func(v domain.TargetBranch) bool { return v.ID == input.ID && input.ID != "" }); existing >= 0 && !teamSettingsWriteAllowed(data, data.TargetBranches[existing].TeamID, teamRoles, role) {
			return store.ErrAuthForbidden
		}
		for event, stateID := range input.AutomationStates {
			if !slices.Contains([]string{"draft", "opened", "reviewActivity", "ready", "merged"}, event) || (stateID != "" && stateForTeam(data, input.TeamID, stateID) == nil) {
				return errInvalid
			}
		}
		if !slices.ContainsFunc(data.Teams, func(v domain.Team) bool { return v.ID == input.TeamID }) {
			return errInvalid
		}
		now := time.Now().UTC()
		before := jsonSnapshot(data.TargetBranches)
		if input.Default {
			for i := range data.TargetBranches {
				if data.TargetBranches[i].TeamID == input.TeamID && data.TargetBranches[i].Repository == input.Repository {
					data.TargetBranches[i].Default = false
				}
			}
		}
		i := slices.IndexFunc(data.TargetBranches, func(v domain.TargetBranch) bool { return v.ID == input.ID && input.ID != "" })
		created := i < 0
		if created {
			input.ID = idgen.New("target_branch_")
			input.CreatedAt = now
			data.TargetBranches = append(data.TargetBranches, input)
			i = len(data.TargetBranches) - 1
		}
		input.CreatedAt = data.TargetBranches[i].CreatedAt
		if !created {
			// The same branch settings again, with no other default to clear,
			// write nothing.
			input.UpdatedAt = data.TargetBranches[i].UpdatedAt
			data.TargetBranches[i] = input
			if unchangedJSON(before, data.TargetBranches) {
				result = input
				return store.ErrNoMutation
			}
		}
		input.UpdatedAt = now
		data.TargetBranches[i] = input
		result = input
		return nil
	})
	respondMutation(w, err, http.StatusOK, result)
}
func (s *server) deleteTargetBranch(w http.ResponseWriter, r *http.Request) {
	role, teamRoles, ok := s.requestWorkspaceRole(w, r)
	if !ok {
		return
	}
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "target_branch.deleted", r.PathValue("id"), nil, func(data *domain.Bootstrap) error {
		if existing := slices.IndexFunc(data.TargetBranches, func(v domain.TargetBranch) bool { return v.ID == r.PathValue("id") }); existing >= 0 && !teamSettingsWriteAllowed(data, data.TargetBranches[existing].TeamID, teamRoles, role) {
			return store.ErrAuthForbidden
		}
		before := len(data.TargetBranches)
		data.TargetBranches = slices.DeleteFunc(data.TargetBranches, func(v domain.TargetBranch) bool { return v.ID == r.PathValue("id") })
		if before == len(data.TargetBranches) {
			return errNotFound
		}
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) findAttachmentsByURL(w http.ResponseWriter, r *http.Request) {
	needle := strings.TrimSpace(r.URL.Query().Get("url"))
	if needle == "" || len(needle) > 2048 {
		writeError(w, http.StatusBadRequest, "url is required")
		return
	}
	items := []domain.Attachment{}
	for _, issue := range s.workspaceData(r).Issues {
		for _, a := range issue.Attachments {
			if a.URL == needle || a.ProviderURL == needle || a.LinkbackURL == needle {
				items = append(items, a)
				if len(items) >= 100 {
					writeJSON(w, http.StatusOK, items)
					return
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *server) createIntegrationDelivery(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ConnectionID   string          `json:"connectionId"`
		EventType      string          `json:"eventType"`
		ResourceID     string          `json:"resourceId"`
		Channel        string          `json:"channel"`
		Payload        json.RawMessage `json:"payload"`
		PreviousValues json.RawMessage `json:"previousValues"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.ConnectionID == "" || input.EventType == "" || len(input.Payload) == 0 || !json.Valid(input.Payload) || len(input.PreviousValues) > 0 && !json.Valid(input.PreviousValues) {
		writeError(w, http.StatusUnprocessableEntity, "connection, event type, and JSON payload are required")
		return
	}
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(idempotencyKey) > 128 {
		writeError(w, http.StatusBadRequest, "idempotency key is too long")
		return
	}
	if idempotencyKey == "" {
		sum := sha256.Sum256([]byte(input.ConnectionID + "\x00" + input.EventType + "\x00" + input.ResourceID + "\x00" + input.Channel + "\x00" + string(input.Payload) + "\x00" + string(input.PreviousValues)))
		idempotencyKey = fmt.Sprintf("%x", sum[:])
	}
	var result domain.IntegrationDelivery
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "integration_delivery.queued", input.ResourceID, nil, func(data *domain.Bootstrap) error {
		if existing := slices.IndexFunc(data.IntegrationDeliveries, func(v domain.IntegrationDelivery) bool { return v.IdempotencyKey == idempotencyKey }); existing >= 0 {
			result = data.IntegrationDeliveries[existing]
			return nil
		}
		i := slices.IndexFunc(data.IntegrationConnections, func(v domain.IntegrationConnection) bool {
			return v.ID == input.ConnectionID && slices.Contains([]string{"configured", "connected"}, v.Status)
		})
		if i < 0 {
			return errNotFound
		}
		connection := data.IntegrationConnections[i]
		if input.Channel != "" && len(connection.Channels) > 0 && !slices.Contains(connection.Channels, input.Channel) {
			return errInvalid
		}
		if len(connection.Scopes) > 0 && !slices.Contains(connection.Scopes, input.EventType) && !slices.Contains(connection.Scopes, "events:write") {
			return errInvalid
		}
		if len(data.IntegrationDeliveries) >= 10000 {
			data.IntegrationDeliveries = slices.DeleteFunc(data.IntegrationDeliveries, func(v domain.IntegrationDelivery) bool {
				return v.Status == "delivered" && time.Since(v.UpdatedAt) > 7*24*time.Hour
			})
			if len(data.IntegrationDeliveries) >= 10000 {
				return errors.New("integration delivery queue is full")
			}
		}
		now := time.Now().UTC()
		result = domain.IntegrationDelivery{ID: idgen.New("integration_delivery_"), IdempotencyKey: idempotencyKey, ConnectionID: input.ConnectionID, EventType: input.EventType, ResourceID: input.ResourceID, Channel: input.Channel, Payload: append(json.RawMessage(nil), input.Payload...), PreviousValues: append(json.RawMessage(nil), input.PreviousValues...), Status: "pending", CreatedAt: now, UpdatedAt: now}
		data.IntegrationDeliveries = append(data.IntegrationDeliveries, result)
		return nil
	})
	respondMutation(w, err, http.StatusAccepted, result)
}

func (s *server) retryIntegrationDelivery(w http.ResponseWriter, r *http.Request) {
	result, err := s.processIntegrationDelivery(r.Context(), workspaceKey(r), r.PathValue("id"))
	if errors.Is(err, errConflict) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, errInvalid) {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	respondMutation(w, err, http.StatusOK, result)
}

func (s *server) processIntegrationDelivery(ctx context.Context, workspace, id string) (domain.IntegrationDelivery, error) {
	if s.store.BoundedMetadataEnabled() {
		return s.processBoundedIntegrationDelivery(ctx, workspace, id)
	}
	read, found, err := s.store.BeginIntegrationDeliveryRead(ctx, workspace, id)
	if err != nil {
		return domain.IntegrationDelivery{}, err
	}
	if !found {
		return domain.IntegrationDelivery{}, errNotFound
	}
	defer read.Close()
	if read.HIPAA {
		return domain.IntegrationDelivery{}, fmt.Errorf("%w: external processing is disabled by workspace policy", errConflict)
	}
	if !read.DeliveryFound {
		return domain.IntegrationDelivery{}, errNotFound
	}
	snapshot := read.Delivery
	if snapshot.Status != "pending" && snapshot.Status != "failed" {
		return domain.IntegrationDelivery{}, fmt.Errorf("%w: delivery is not retryable", errConflict)
	}
	if snapshot.Attempts >= 8 {
		return domain.IntegrationDelivery{}, fmt.Errorf("%w: delivery retry limit reached", errConflict)
	}
	if !read.ConnectionFound {
		return domain.IntegrationDelivery{}, errNotFound
	}
	connectionSnapshot := read.Connection
	endpoint := strings.TrimSpace(connectionSnapshot.Config["deliveryURL"])
	if err := integrationEndpointError(ctx, endpoint, s.authDisabled, outboundTrustedPrivate); err != nil {
		return domain.IntegrationDelivery{}, fmt.Errorf("%w: delivery URL is not allowed: %s", errInvalid, err.Error())
	}
	claimErr := s.store.MutateWorkspace(ctx, workspace, "integration_delivery.claimed", id, nil, func(current *domain.Bootstrap) error {
		i := slices.IndexFunc(current.IntegrationDeliveries, func(v domain.IntegrationDelivery) bool { return v.ID == id })
		if i < 0 {
			return errNotFound
		}
		if current.IntegrationDeliveries[i].Attempts >= 8 {
			return errConflict
		}
		if current.IntegrationDeliveries[i].Status == "delivering" {
			return errConflict
		}
		snapshot = current.IntegrationDeliveries[i]
		connectionIndex := slices.IndexFunc(current.IntegrationConnections, func(v domain.IntegrationConnection) bool { return v.ID == snapshot.ConnectionID })
		if connectionIndex < 0 {
			return errNotFound
		}
		current.IntegrationDeliveries[i].Status = "delivering"
		current.IntegrationDeliveries[i].UpdatedAt = time.Now().UTC()
		return nil
	})
	if claimErr != nil {
		return domain.IntegrationDelivery{}, claimErr
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	payload := integrationDeliveryPayload(snapshot)
	req, requestErr := http.NewRequestWithContext(callCtx, http.MethodPost, endpoint, strings.NewReader(string(payload)))
	if requestErr != nil {
		return domain.IntegrationDelivery{}, fmt.Errorf("%w: invalid delivery request", errInvalid)
	}
	req.Header.Set("Content-Type", "application/json")
	// Sign outbound deliveries when a deployment secret is configured. The
	// timestamp and delivery id are part of the signed envelope so receivers
	// can reject replays while retaining idempotent retries.
	deliverySecret := strings.TrimSpace(connectionSnapshot.Config["deliverySecret"])
	if envName := strings.TrimSpace(connectionSnapshot.Config["deliverySecretEnv"]); strings.HasPrefix(envName, "FLOW_INTEGRATION_") {
		deliverySecret = strings.TrimSpace(os.Getenv(envName))
	}
	if deliverySecret == "" {
		for _, suffix := range []string{"DELIVERY_SECRET", "WEBHOOK_SECRET"} {
			if value := strings.TrimSpace(os.Getenv("FLOW_INTEGRATION_" + strings.ToUpper(connectionSnapshot.Provider) + "_" + suffix)); value != "" {
				deliverySecret = value
				break
			}
		}
	}
	if deliverySecret != "" {
		timestamp := fmt.Sprint(time.Now().UTC().Unix())
		envelope := timestamp + "." + string(payload)
		mac := hmac.New(sha256.New, []byte(deliverySecret))
		_, _ = mac.Write([]byte(envelope))
		req.Header.Set("X-Flow-Timestamp", timestamp)
		req.Header.Set("X-Flow-Delivery", snapshot.ID)
		req.Header.Set("X-Flow-Event", snapshot.EventType)
		req.Header.Set("X-Flow-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	if envName := connectionSnapshot.Config["deliveryTokenEnv"]; strings.HasPrefix(envName, "FLOW_INTEGRATION_") {
		if token := os.Getenv(envName); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	client := secureOutboundClient(10*time.Second, outboundTrustedPrivate)
	if s.authDisabled && safeLocalDevelopmentURL(endpoint) {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, callErr := client.Do(req)
	status, lastError := "delivered", ""
	if callErr != nil {
		status, lastError = "failed", truncateSecurityError(callErr.Error())
	} else {
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			status, lastError = "failed", fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
	}
	var result domain.IntegrationDelivery
	persistCtx, persistCancel := context.WithTimeout(context.Background(), integrationDeliveryPersistTimeout())
	defer persistCancel()
	err = s.store.MutateWorkspace(persistCtx, workspace, "integration_delivery.retry", id, nil, func(data *domain.Bootstrap) error {
		i := slices.IndexFunc(data.IntegrationDeliveries, func(v domain.IntegrationDelivery) bool { return v.ID == id })
		if i < 0 {
			return errNotFound
		}
		d := &data.IntegrationDeliveries[i]
		if d.Attempts != snapshot.Attempts || d.Status != "delivering" {
			return errors.New("delivery changed while retrying")
		}
		connectionIndex := slices.IndexFunc(data.IntegrationConnections, func(v domain.IntegrationConnection) bool { return v.ID == d.ConnectionID })
		if connectionIndex < 0 {
			return errNotFound
		}
		connection := &data.IntegrationConnections[connectionIndex]
		d.Attempts++
		now := time.Now().UTC()
		d.UpdatedAt = now
		connection.DeliveryAttempts++
		connection.LastDeliveryAt = &now
		d.Status, d.LastError = status, lastError
		if d.Status == "failed" {
			next := now.Add(time.Duration(1<<min(d.Attempts, 6)) * time.Minute)
			d.NextAttemptAt = &next
			connection.LastError = d.LastError
		} else {
			d.NextAttemptAt = nil
			connection.LastError = ""
		}
		result = *d
		return nil
	})
	return result, err
}

func integrationDeliveryPayload(delivery domain.IntegrationDelivery) []byte {
	if len(delivery.PreviousValues) == 0 {
		return append([]byte(nil), delivery.Payload...)
	}
	var envelope map[string]any
	if json.Unmarshal(delivery.Payload, &envelope) != nil || envelope == nil {
		return append([]byte(nil), delivery.Payload...)
	}
	var previous any
	if json.Unmarshal(delivery.PreviousValues, &previous) != nil {
		return append([]byte(nil), delivery.Payload...)
	}
	envelope["previousValues"] = previous
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return append([]byte(nil), delivery.Payload...)
	}
	return encoded
}

func truncateSecurityError(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 512 {
		return value[:512]
	}
	return value
}

func safeLocalDevelopmentURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if strings.EqualFold(u.Hostname(), "localhost") {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback()
}
