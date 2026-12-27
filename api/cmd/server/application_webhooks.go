package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
)

// Application webhooks: an OAuth application's developer configures one
// webhook URL, its resource types and a signing secret. Every workspace that
// installs the application (actor=app) or authorizes it (actor=user) gets a
// managed webhook (ManagedBy "application") that delivers those events to the
// URL, scoped to the teams the application can access. As in the reference app, an
// installation authorized before the application had a webhook gets none
// until it is authorized again (ApplicationInstallation.WithoutRealtime). Uninstalling or
// revoking the application removes the managed webhook and sends an OAuthApp
// "revoked" event; a change of team access sends a PermissionChange event;
// inbox notifications of the application's user are sent as
// AppUserNotification events.

type applicationWebhookInput = publicapi.ApplicationWebhookInput

type applicationWebhookSettings = publicapi.ApplicationWebhookSettings

func (s *server) applicationWebhookSettings(ctx context.Context, app domain.OAuthApplication) (settings applicationWebhookSettings, signingErr, countErr error) {
	_, signing, signingErr := s.store.WebhookSigningSecret(ctx, store.ApplicationWebhookSecretRef(app.ClientID))
	settings = applicationWebhookSettings{ApplicationID: app.ID, ClientID: app.ClientID, Enabled: app.WebhookEnabled, URL: app.WebhookURL, ResourceTypes: app.WebhookResourceTypes, SecretPrefix: app.WebhookSecretPrefix, SigningEnabled: signing || signingErr != nil && app.WebhookSecretPrefix != ""}
	if settings.ResourceTypes == nil {
		settings.ResourceTypes = []string{}
	}
	settings.Installations, countErr = s.store.ApplicationWebhookWorkspaceCount(ctx, app.ClientID)
	return settings, signingErr, countErr
}

func (s *server) readApplicationWebhookSettings(w http.ResponseWriter, r *http.Request) *store.ResourceRead {
	access, release, err := s.settingsReadAccess(r, requestActor(s, r).ID)
	if err != nil {
		respondMutationWithFallback(w, err, http.StatusOK, nil, "Could not read application webhook")
		return nil
	}
	defer release()
	id := r.PathValue("id")
	key, bearer := r.Context().Value(apiKeyContextKey{}).(domain.APIKey)
	if id == "" || len(id) > 191 || strings.ContainsRune(id, '\x00') || !s.authDisabled && bearer && !apiKeyHasScope(key, "admin") {
		writeError(w, http.StatusNotFound, "application not found")
		return nil
	}
	read, err := s.store.BeginApplicationWebhookSettingsRead(r.Context(), access.workspace, access.workspaceID, id)
	if err != nil {
		fallback := "Could not read application webhook"
		if errors.Is(err, store.ErrMetadataPageBudget) {
			fallback = store.ErrMetadataPageBudget.Error()
		}
		respondMutationWithFallback(w, err, http.StatusOK, nil, fallback)
		return nil
	}
	if len(read.Data.OAuthApplications) == 0 {
		read.Close()
		writeError(w, http.StatusNotFound, "application not found")
		return nil
	}
	return read
}

func (s *server) getApplicationWebhook(w http.ResponseWriter, r *http.Request) {
	read := s.readApplicationWebhookSettings(w, r)
	if read == nil {
		return
	}
	defer read.Close()
	settings, signingErr, countErr := s.applicationWebhookSettings(r.Context(), read.Data.OAuthApplications[0])
	if err := errors.Join(signingErr, countErr); err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

// updateApplicationWebhook saves the developer's webhook settings. The first
// save that enables the webhook creates the signing secret, returned once.
func (s *server) updateApplicationWebhook(w http.ResponseWriter, r *http.Request) {
	var input applicationWebhookInput
	if !decodeJSON(w, r, &input) {
		return
	}
	// Enabling the webhook creates its signing secret, stored only encrypted.
	if input.Enabled != nil && *input.Enabled && !requireSigningSecretStorage(w) {
		return
	}
	if input.URL != nil && strings.TrimSpace(*input.URL) != "" {
		target, err := s.validWebhookURL(*input.URL)
		if err != nil {
			writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), errInvalid.Error()+": "))
			return
		}
		input.URL = &target
	}
	var types []string
	if input.ResourceTypes != nil {
		ids, err := normalizeWebhookResourceTypes(*input.ResourceTypes, true)
		if err != nil {
			writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), errInvalid.Error()+": "))
			return
		}
		// Stored under the payload type names, as app manifests store them.
		types = []string{}
		for _, id := range ids {
			types = append(types, webhookTypeName(id))
		}
	}
	id := r.PathValue("id")
	var updated domain.OAuthApplication
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "oauth_application.updated", id, map[string]any{"webhook": input}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.OAuthApplications, func(app domain.OAuthApplication) bool { return app.ID == id })
		if index < 0 {
			return errNotFound
		}
		app := &data.OAuthApplications[index]
		before := *app
		if input.URL != nil {
			app.WebhookURL = strings.TrimSpace(*input.URL)
		}
		if input.ResourceTypes != nil {
			app.WebhookResourceTypes = types
		}
		if input.Enabled != nil {
			app.WebhookEnabled = *input.Enabled
		}
		if app.WebhookEnabled && app.WebhookURL == "" {
			return fmt.Errorf("%w: a webhook URL is required", errInvalid)
		}
		if unchangedEdit(before, *app) {
			updated = before
			return store.ErrNoMutation
		}
		app.UpdatedAt = time.Now().UTC()
		appendAudit(data, "webhook_updated", "oauth_application", app.ID, map[string]any{"url": app.WebhookURL, "enabled": app.WebhookEnabled})
		updated = *app
		return nil
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	settings, signingErr, countErr := s.applicationWebhookSettings(r.Context(), updated)
	if signingErr == nil && updated.WebhookEnabled && !settings.SigningEnabled {
		secret, err := s.storeApplicationWebhookSecret(r, updated, "")
		if err != nil {
			respondMutation(w, err, http.StatusOK, nil)
			return
		}
		settings.SigningEnabled, settings.SecretPrefix, settings.Secret = true, secret[:min(len(secret), 17)], secret
		s.auditAPIKeyCredential(r, "webhook_secret_issued", updated)
		w.Header().Set("Cache-Control", "no-store")
	}
	if signingErr != nil {
		w.Header().Set("Warning", `199 Flow "Settings saved. Retry to confirm webhook signing."`)
	} else if countErr != nil {
		w.Header().Set("Warning", `199 Flow "Settings saved. Retry to confirm installation count."`)
	}
	s.goBackground(s.reconcileAllApplicationWebhooks)
	writeJSON(w, http.StatusOK, settings)
}

func (s *server) rotateApplicationWebhookSecret(w http.ResponseWriter, r *http.Request) {
	if !requireSigningSecretStorage(w) {
		return
	}
	data := s.workspaceData(r)
	index := slices.IndexFunc(data.OAuthApplications, func(app domain.OAuthApplication) bool { return app.ID == r.PathValue("id") })
	if index < 0 {
		writeError(w, http.StatusNotFound, "application not found")
		return
	}
	secret, err := s.storeApplicationWebhookSecret(r, data.OAuthApplications[index], "")
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	app := data.OAuthApplications[index]
	app.WebhookSecretPrefix = secret[:min(len(secret), 17)]
	settings, _, _ := s.applicationWebhookSettings(r.Context(), app)
	settings.SigningEnabled, settings.Secret = true, secret
	s.auditAPIKeyCredential(r, "webhook_secret_rotated", app)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, settings)
}

// storeApplicationWebhookSecret stores a signing secret for the application
// (the given one, which the settings form generated and showed, or a new
// one) and records its prefix.
func (s *server) storeApplicationWebhookSecret(r *http.Request, app domain.OAuthApplication, secret string) (string, error) {
	if !webhookSecretPattern.MatchString(secret) {
		var err error
		if secret, err = randomWebhookSecret(); err != nil {
			return "", err
		}
	}
	if err := s.store.SetWebhookSigningSecret(r.Context(), store.ApplicationWebhookSecretRef(app.ClientID), workspaceKey(r), secret); err != nil {
		return "", err
	}
	prefix := secret[:min(len(secret), 17)]
	err := s.store.MutateWorkspace(store.WithMetadataFields(r.Context(), "oauthApplications"), workspaceKey(r), "oauth_application.updated", app.ID, map[string]any{"webhookSecretRotated": true}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.OAuthApplications, func(item domain.OAuthApplication) bool { return item.ID == app.ID })
		if index < 0 {
			return errNotFound
		}
		data.OAuthApplications[index].WebhookSecretPrefix = prefix
		return nil
	})
	return secret, err
}

// applicationWebhookLifecycleEvent reports events that can change which
// applications a workspace has installed or the teams they reach. members marks
// those that come in large numbers when a directory is synchronized.
func applicationWebhookLifecycleEvent(eventType string) (changes, members bool) {
	if slices.Contains([]string{"workspace_member.suspended", "workspace_member.resumed", "workspace_member.removed", "workspace_member.joined", "workspace_member.updated", "workspace_member.erased",
		"team_member.updated", "scim.audited"}, eventType) {
		return true, true
	}
	return strings.HasPrefix(eventType, "application.") || strings.HasPrefix(eventType, "oauth_authorization.") ||
		slices.Contains([]string{"team.created", "team.updated", "team.archived", "team.unarchived", "team.deleted", "team.settings_updated", "oauth_application.deleted"}, eventType), false
}

// applicationMemberPause is the least time between two reconciles that member
// changes of one workspace start.
var applicationMemberPause = 5 * time.Second

var applicationReconcileQueue sync.Mutex

type applicationReconcileKey struct {
	workspace string
	members   bool
}

type applicationReconcile struct {
	mu      sync.Mutex
	changed bool // A fresh change arrived while waiting.
	waiting atomic.Bool
	stopped atomic.Bool
	// started is written and read by the holder of waiting only.
	started time.Time
}

func applicationWebhookErrorKind(err error) string {
	var stamp *time.ParseError
	switch {
	case errors.As(err, &stamp):
		return "invalid_timestamp"
	case errors.Is(err, store.ErrMetadataWorkBudget):
		return store.ErrMetadataWorkBudget.Error()
	case errors.Is(err, errNotFound):
		return "workspace_missing"
	}
	return requestErrorCode(err)
}

// The membership was committed before the audit. If its event could not be
// recorded, the same delayed pass can still read the current membership.
func (s *server) memberWebhookAuditFailed(workspace, operation string, err error) {
	if errors.Is(err, store.ErrBoundedMetadataCoverage) && s.skipUncoveredWorkspace("Application webhooks", workspace, store.ErrBoundedMetadataCoverage) {
		return
	}
	log.Printf("%s workspace=%s: %s (application webhooks deferred)", operation, workspace, applicationWebhookErrorKind(err))
	s.scheduleApplicationWebhooks([]string{workspace}, true, true)
}

// queueApplicationWebhookReconcile reconciles after a committed change of
// access. Changes that arrive before it starts share it; one that arrives
// later, when it may have read already, starts another. A reconcile lost in a
// restart is caught up by the delivery scheduler, which reconciles every
// workspace at its first tick and each minute.
func (s *server) queueApplicationWebhookReconcile(workspace string, members bool) {
	s.scheduleApplicationWebhooks([]string{workspace}, members, false)
}

// A retry uses one worker and one fresh index for the failed batch. Changes
// during its delay share a subsequent pass with their own retry allowance.
func (s *server) scheduleApplicationWebhooks(keys []string, members, retry bool) {
	var pending []*applicationReconcile
	workspaces := make([]string, 0, len(keys))
	// Keep lookup and claiming waiting together with respect to idle cleanup.
	s.deliverySchedulerMu.Lock()
	for _, workspace := range keys {
		value, _ := s.webhookReconciles.LoadOrStore(applicationReconcileKey{workspace, members}, &applicationReconcile{})
		next := value.(*applicationReconcile)
		next.mu.Lock()
		if !next.waiting.Swap(true) {
			pending = append(pending, next)
			workspaces = append(workspaces, workspace)
		} else if !retry {
			next.changed = true
		}
		next.mu.Unlock()
	}
	s.deliverySchedulerMu.Unlock()
	if len(pending) == 0 {
		return
	}
	finish := func(started time.Time) {
		for i, next := range pending {
			if started.IsZero() && !retry && !next.stopped.Swap(true) {
				log.Printf("Application webhooks workspace=%s: deferred to startup: %v", workspaces[i], errServerShutdown)
			}
			next.mu.Lock()
			again := retry && next.changed && !started.IsZero()
			next.changed = false
			next.started = started
			next.waiting.Store(false)
			next.mu.Unlock()
			if again {
				s.queueApplicationWebhookReconcile(workspaces[i], true)
			}
		}
	}
	if !s.goBackground(func(ctx context.Context) {
		if members {
			delay := applicationMemberPause
			if !retry {
				delay = time.Until(pending[0].started.Add(applicationMemberPause))
			}
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				finish(time.Time{})
				return
			}
		}
		applicationReconcileQueue.Lock()
		defer applicationReconcileQueue.Unlock()
		if ctx.Err() != nil {
			finish(time.Time{})
			return
		}
		finish(time.Now())
		if retry {
			s.reconcileApplicationWebhookBatch(ctx, workspaces, true, false)
		} else {
			s.reconcileApplicationWebhooks(ctx, workspaces[0])
		}
	}) {
		finish(time.Time{})
	}
}

// setMemberRole changes a member's role, and with it the teams that
// applications authorized by the member read. A role is no metadata event.
func (s *server) setMemberRole(ctx context.Context, workspaceID, workspace, userID, role string) error {
	changed, err := s.store.UpdateMemberRoleWithChange(ctx, workspaceID, userID, role)
	if changed || store.MayHaveCommitted(err) {
		s.queueApplicationWebhookReconcile(workspace, true)
	}
	return err
}

// oauthApplicationsByClient indexes every workspace's OAuth applications.
func (s *server) oauthApplicationsByClient() (map[string]domain.OAuthApplication, bool) {
	partial := false
	result := map[string]domain.OAuthApplication{}
	for _, key := range s.store.WorkspaceKeys() {
		data, ok := s.store.WorkspaceMetadataFields(key, "oauthApplications")
		if !ok {
			partial = true
			continue
		}
		for _, app := range data.OAuthApplications {
			result[app.ClientID] = app
		}
	}
	return result, partial
}

type applicationWebhookRegistry struct {
	apps       map[string]domain.OAuthApplication
	configured bool
	partial    bool
	close      func()
}

func applicationWebhookConfigured(app domain.OAuthApplication) bool {
	return app.WebhookEnabled && app.WebhookURL != ""
}

// applicationWebhookClients holds the per-pass client index. A refused
// admission skips the reconcile, while coverage gaps preserve the old
// per-workspace installation resolver's decisions.
func (s *server) applicationWebhookClients(ctx context.Context) (*applicationWebhookRegistry, error) {
	registry := &applicationWebhookRegistry{close: func() {}}
	if !s.store.BoundedMetadataEnabled() {
		registry.apps, registry.partial = s.oauthApplicationsByClient()
	} else {
		read, err := s.store.BeginApplicationWebhookClientsRead(ctx)
		if err != nil {
			return nil, fmt.Errorf("application index: %w", err)
		}
		uncovered := map[string]bool{}
		for _, workspace := range read.Uncovered {
			uncovered[workspace] = true
			s.skipUncoveredWorkspace("Application webhooks", workspace, store.ErrBoundedMetadataCoverage)
		}
		for _, workspace := range s.store.WorkspaceKeys() {
			if !uncovered[workspace] {
				s.coveredWorkspacePassed("Application webhooks", workspace)
			}
		}
		registry.apps, registry.close, registry.partial = read.Apps, read.Close, read.Missing || len(read.Uncovered) != 0
	}
	for _, app := range registry.apps {
		if applicationWebhookConfigured(app) {
			registry.configured = true
			break
		}
	}
	return registry, nil
}

func (s *server) reconcileAllApplicationWebhooks(ctx context.Context) {
	s.reconcileApplicationWebhookBatch(ctx, s.store.WorkspaceKeys(), false, false)
}

func (s *server) reconcileApplicationWebhooks(ctx context.Context, workspace string) {
	s.reconcileApplicationWebhookBatch(ctx, []string{workspace}, false, false)
}

func (s *server) reconcileApplicationWebhookBatch(ctx context.Context, keys []string, retry, periodic bool) {
	partial := false
	if periodic && keys == nil {
		partial = s.store.LoadMissingWorkspaces(ctx) != nil
		keys = s.store.WorkspaceKeys()
	}
	if ctx.Err() != nil || len(keys) == 0 {
		return
	}
	registry, err := s.applicationWebhookClients(ctx)
	if err != nil {
		if !retry && ctx.Err() == nil {
			if len(keys) == 1 {
				log.Printf("Application webhooks workspace=%s: %s", keys[0], applicationWebhookErrorKind(err))
			} else {
				log.Printf("Application webhooks workspaces=%d: %s", len(keys), applicationWebhookErrorKind(err))
			}
			if !periodic {
				s.scheduleApplicationWebhooks(keys, true, true)
			}
		}
		return
	}
	defer registry.close()
	registry.partial = registry.partial || partial
	var failed []string
	for _, key := range keys {
		if ctx.Err() != nil {
			return
		}
		err := s.reconcileApplicationWebhooksWith(ctx, key, registry)
		if err == nil || retry || ctx.Err() != nil {
			continue
		}
		if errors.Is(err, store.ErrBoundedMetadataCoverage) {
			s.skipUncoveredWorkspace("Application webhooks", key, store.ErrBoundedMetadataCoverage)
			continue
		}
		log.Printf("Application webhooks workspace=%s: %s", key, applicationWebhookErrorKind(err))
		failed = append(failed, key)
	}
	if !periodic && len(failed) != 0 {
		s.scheduleApplicationWebhooks(failed, true, true)
	}
}

var applicationWebhookReconcile sync.Mutex

type desiredApplicationWebhook struct {
	app       domain.OAuthApplication
	teamIDs   []string
	appUserID string
	installer string
	// withoutRealtime: the installation was authorized before the
	// application had a webhook and must be authorized again to get one.
	withoutRealtime bool
}

func managedWebhookID(workspace, clientID string) string {
	sum := sha256.Sum256([]byte(workspace + "\x00" + clientID))
	return "webhook_app_" + hex.EncodeToString(sum[:12])
}

// reconcileApplicationWebhooksWith brings the workspace's managed webhooks in
// line with the installed applications, sending revoked and permission
// change events for the differences.
func (s *server) reconcileApplicationWebhooksWith(ctx context.Context, workspace string, registry *applicationWebhookRegistry) error {
	applicationWebhookReconcile.Lock()
	defer applicationWebhookReconcile.Unlock()
	bounded := s.store.BoundedMetadataEnabled()
	var data domain.Bootstrap
	var ok bool
	if bounded {
		// The managed hooks whole and live grant headers: all the reconcile
		// reads of these fields.
		read, found, err := s.store.BeginApplicationWebhookReconcileRead(ctx, workspace, registry.configured)
		if err != nil {
			return fmt.Errorf("read hooks: %w", err)
		}
		if !found {
			return fmt.Errorf("read workspace: %w", errNotFound)
		}
		defer read.Close()
		data, ok = read.Data, true
	} else {
		data, ok = s.store.WorkspaceMetadataFields(workspace, "webhooks", "oauthAuthorizations")
	}
	if !ok {
		return fmt.Errorf("read workspace: %w", errNotFound)
	}
	existing := map[string]domain.Webhook{}
	for _, hook := range data.Webhooks {
		if hook.ManagedBy == "application" {
			if _, known := registry.apps[hook.ApplicationClientID]; !known && !registry.partial {
				if err := s.store.ConfirmWebhookClientRemoval(ctx, hook.ApplicationClientID); err != nil {
					return err
				}
			}
			existing[hook.ApplicationClientID] = hook
		}
	}
	if !registry.configured && len(existing) == 0 {
		return nil
	}
	apps := registry.apps
	var installations []domain.ApplicationInstallation
	var err error
	if registry.partial {
		listCtx, close := applicationOutputContext(ctx)
		defer close()
		installations, err = s.store.ListApplications(listCtx, workspace)
	} else {
		read, readErr := s.store.BeginApplicationWebhookInstallationsRead(ctx, workspace, func(clientID string) bool {
			app, registered := apps[clientID]
			if applicationWebhookConfigured(app) {
				return true
			}
			// An existing hook may need a revocation event instead of quiet
			// removal. An installation of a deleted Flow OAuth app is inactive.
			_, hadHook := existing[clientID]
			return hadHook && (registered || !strings.HasPrefix(clientID, "flow_client_"))
		})
		if readErr != nil {
			return fmt.Errorf("read installations: %w", readErr)
		}
		defer read.Close()
		installations = read.Applications
	}
	if err != nil {
		return fmt.Errorf("read installations: %w", err)
	}
	authorized := map[string]desiredApplicationWebhook{}
	for _, installation := range installations {
		if installation.Builtin || !installation.Active {
			continue
		}
		teams := slices.Clone(installation.AccessTeamIDs())
		sort.Strings(teams)
		authorized[installation.ClientID] = desiredApplicationWebhook{teamIDs: teams, appUserID: installation.UserID, installer: installation.InstalledBy, withoutRealtime: installation.WithoutRealtime}
	}
	// A person's own authorization reaches the public teams that person may
	// read. Several people's add up. One who left no longer counts.
	var grants []domain.OAuthAuthorization
	var people []string
	for _, grant := range data.OAuthAuthorizations {
		_, installed := authorized[grant.ClientID]
		_, hadHook := existing[grant.ClientID]
		if grant.RevokedAt != nil || grant.ClientID == "" || installed || !hadHook && !applicationWebhookConfigured(apps[grant.ClientID]) {
			continue
		}
		grants, people = append(grants, grant), append(people, grant.UserID)
	}
	slices.Sort(people)
	readable, err := s.store.ApplicationGrantTeams(ctx, workspace, slices.Compact(people), s.authDisabled)
	if err != nil {
		return fmt.Errorf("read grants: %w", err)
	}
	for _, grant := range grants {
		teams, active := readable[grant.UserID]
		if !active {
			continue
		}
		item, shared := authorized[grant.ClientID]
		if !shared {
			item.installer, item.teamIDs = grant.UserID, []string{}
		}
		item.teamIDs = append(slices.Clone(item.teamIDs), teams...)
		slices.Sort(item.teamIDs)
		item.teamIDs = slices.Compact(item.teamIDs)
		authorized[grant.ClientID] = item
	}
	desired := map[string]desiredApplicationWebhook{}
	for clientID, item := range authorized {
		app := apps[clientID]
		if !applicationWebhookConfigured(app) || item.withoutRealtime {
			continue
		}
		app.WebhookResourceTypes = applicationWebhookResourceIDs(app.WebhookResourceTypes)
		item.app = app
		desired[clientID] = item
	}
	changed := len(desired) != len(existing)
	for clientID, item := range desired {
		hook, ok := existing[clientID]
		if !ok || hook.URL != item.app.WebhookURL || hook.Name != item.app.Name || !slices.Equal(hook.ResourceTypes, item.app.WebhookResourceTypes) || !slices.Equal(hook.TeamIDs, item.teamIDs) {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	type permissionChange struct {
		hook           domain.Webhook
		added, removed []string
		appUserID      string
	}
	organizationID := data.Workspace.ID
	ctx, plan := store.WithPostCommitPlan(ctx, "webhook.updated")
	var permissions []permissionChange
	var moved bool
	change := func(next *domain.Bootstrap) error {
		moved = next.Workspace.ID != data.Workspace.ID
		if moved {
			return store.ErrNoMutation
		}
		plan.Revocations, permissions = nil, nil
		now := time.Now().UTC()
		mutated := false
		kept := next.Webhooks[:0:0]
		for _, hook := range next.Webhooks {
			if _, known := apps[hook.ApplicationClientID]; hook.ManagedBy != "application" || registry.partial && !known {
				kept = append(kept, hook)
				continue
			}
			item, ok := desired[hook.ApplicationClientID]
			if !ok {
				// A refreshed attempt must still match the installation we read.
				if seen, found := existing[hook.ApplicationClientID]; !found || seen.ID != hook.ID || !seen.CreatedAt.Equal(hook.CreatedAt) {
					return store.ErrResourceAccessChanged
				}
				mutated = true
				if _, stillAuthorized := authorized[hook.ApplicationClientID]; !stillAuthorized {
					body, _ := json.Marshal(map[string]any{
						"action": "revoked", "type": "OAuthApp", "createdAt": now.Format("2006-01-02T15:04:05.000Z07:00"),
						"oauthClientId": hook.ApplicationClientID, "organizationId": organizationID, "webhookId": hook.ID,
						"data": map[string]any{"oauthClientId": hook.ApplicationClientID, "organizationId": organizationID},
					})
					plan.Revocations = append(plan.Revocations, domain.WebhookDelivery{
						ID: webhookDeliveryID(hook.ID, "revoked:"+hook.CreatedAt.String()), Kind: domain.WebhookDeliveryKindLifecycle, EventID: "revoked:" + hook.ID,
						EventType: "OAuthApp", Action: "revoked", Payload: body, WebhookID: hook.ID, WorkspaceKey: workspace,
						URL: firstNonEmpty(apps[hook.ApplicationClientID].WebhookURL, hook.URL), SecretRef: webhookSecretRef(hook), MaxAttempts: webhookMaxAttempts(),
						CreatedAt: now, UpdatedAt: now, Status: domain.WebhookDeliveryPending,
					})
				}
				continue
			}
			if hook.URL != item.app.WebhookURL || hook.Name != item.app.Name || !slices.Equal(hook.ResourceTypes, item.app.WebhookResourceTypes) || !slices.Equal(hook.TeamIDs, item.teamIDs) {
				added, removed := diffStrings(hook.TeamIDs, item.teamIDs)
				hook.URL, hook.Name, hook.ResourceTypes, hook.TeamIDs, hook.UpdatedAt = item.app.WebhookURL, item.app.Name, slices.Clone(item.app.WebhookResourceTypes), item.teamIDs, now
				if len(added)+len(removed) > 0 {
					permissions = append(permissions, permissionChange{hook: hook, added: added, removed: removed, appUserID: item.appUserID})
				}
				mutated = true
			}
			kept = append(kept, hook)
		}
		// New hooks are appended in client ID order, not map order, so the
		// stored order is the same on every run.
		clientIDs := make([]string, 0, len(desired))
		for clientID := range desired {
			clientIDs = append(clientIDs, clientID)
		}
		sort.Strings(clientIDs)
		for _, clientID := range clientIDs {
			item := desired[clientID]
			if slices.ContainsFunc(kept, func(hook domain.Webhook) bool {
				return hook.ManagedBy == "application" && hook.ApplicationClientID == clientID
			}) {
				continue
			}
			kept = append(kept, domain.Webhook{
				ID: managedWebhookID(workspace, clientID), Name: item.app.Name, URL: item.app.WebhookURL, ApplicationID: item.app.ID, ApplicationClientID: clientID,
				ManagedBy: "application", ResourceTypes: slices.Clone(item.app.WebhookResourceTypes), TeamIDs: item.teamIDs, TeamRestriction: "selected",
				Enabled: true, CreatorID: item.installer, PayloadVersion: domain.WebhookPayloadVersion, SigningEnabled: true, CreatedAt: now, UpdatedAt: now,
			})
			mutated = true
		}
		if !mutated {
			return store.ErrNoMutation
		}
		slices.SortFunc(plan.Revocations, func(a, b domain.WebhookDelivery) int { return strings.Compare(a.ID, b.ID) })
		next.Webhooks = kept
		return nil
	}
	if bounded {
		// The callback rewrites the webhooks field (only managed hooks change).
		err = s.store.MutateWorkspaceScoped(store.WithMetadataFields(ctx, "webhooks"), workspace, "webhook.updated", "application_webhooks", map[string]any{"managed": true}, store.MetadataRecordScope{Fields: []string{"webhooks"}}, change)
	} else {
		err = s.store.MutateWorkspace(store.WithMetadataFields(ctx, "webhooks"), workspace, "webhook.updated", "application_webhooks", map[string]any{"managed": true}, change)
	}
	if err != nil {
		return fmt.Errorf("save hooks: %w", err)
	}
	if moved {
		// Resolve the original workspace after releasing the write lock.
		key, err := s.store.WorkspaceKeyForID(ctx, data.Workspace.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("find moved workspace: %w", err)
		}
		s.queueApplicationWebhookReconcile(key, false)
		return nil
	}
	ctx = store.WithDeliveryWorkspace(ctx, organizationID)
	for _, delivery := range plan.Revocations {
		s.kickWebhookDelivery(delivery.ID)
	}
	for _, change := range permissions {
		if !change.hook.Enabled || !slices.Contains(change.hook.ResourceTypes, "permission_changes") {
			continue
		}
		eventKey := fmt.Sprintf("permission:%s:%s", strings.Join(change.hook.TeamIDs, ","), idgen.Stamp())
		body, _ := json.Marshal(map[string]any{
			"action": "teamAccessChanged", "type": "PermissionChange", "createdAt": time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00"),
			"oauthClientId": change.hook.ApplicationClientID, "appUserId": change.appUserID, "organizationId": organizationID, "webhookId": change.hook.ID,
			"addedTeamIds": change.added, "removedTeamIds": change.removed, "canAccessAllPublicTeams": false,
			"data": map[string]any{"teamIds": change.hook.TeamIDs, "addedTeamIds": change.added, "removedTeamIds": change.removed},
		})
		s.queueWebhookDelivery(ctx, workspace, change.hook, domain.WebhookDelivery{
			ID: webhookDeliveryID(change.hook.ID, eventKey), Kind: domain.WebhookDeliveryKindEvent, EventID: eventKey,
			EventType: "PermissionChange", Action: "teamAccessChanged", Payload: body, PublicTeamIDs: []string{},
		})
	}
	return nil
}

// applicationWebhookResourceIDs maps an application's stored resource types
// (payload type names from the settings page or a manifest, or Flow ids) to
// Flow ids, dropping types Flow does not deliver.
func applicationWebhookResourceIDs(values []string) []string {
	ids := []string{}
	for _, value := range values {
		if id, ok := canonicalWebhookResourceType(value); ok && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func diffStrings(before, after []string) (added, removed []string) {
	added, removed = []string{}, []string{}
	for _, value := range after {
		if !slices.Contains(before, value) {
			added = append(added, value)
		}
	}
	for _, value := range before {
		if !slices.Contains(after, value) {
			removed = append(removed, value)
		}
	}
	return added, removed
}

// appUserNotificationAction maps a Flow inbox notification to the action of
// an AppUserNotification event.
func appUserNotificationAction(notification domain.Notification) string {
	switch {
	case notification.Category == "mentions" && notification.CommentID != "":
		return "issueCommentMention"
	case notification.Category == "mentions":
		return "issueMention"
	case notification.Category == "reactions" && notification.CommentID != "":
		return "issueCommentReaction"
	case notification.Category == "reactions":
		return "issueEmojiReaction"
	case notification.Category == "comments" || notification.Type == "comment":
		return "issueNewComment"
	case notification.Category == "statusChanges":
		return "issueStatusChanged"
	case notification.Category == "assignments":
		return "issueAssignedToYou"
	}
	return ""
}

type notificationRetry struct{ owner, hook, user, id string }

// sweepAppUserNotifications sends the recent inbox notifications of each
// installed application's user to its webhook. Delivery ids are derived from
// the notification and its update time, so each change is sent once.
func (s *server) sweepAppUserNotifications(ctx context.Context, workspace string, now time.Time) {
	maps.DeleteFunc(s.notificationRetries, func(_ notificationRetry, until time.Time) bool { return !now.Before(until) })
	read, found, err := s.store.BeginApplicationWebhookSweepRead(ctx, workspace, "app_user_notifications")
	if err != nil || !found {
		return
	}
	defer read.Close()
	hooks := read.Data
	ctx = store.WithDeliveryWorkspace(ctx, hooks.Workspace.ID)
	if len(hooks.Webhooks) == 0 {
		return
	}
	if s.store.BoundedMetadataEnabled() {
		var close func()
		ctx, close = applicationOutputContext(ctx)
		defer close()
	}
	installations, err := s.store.ListApplications(ctx, workspace)
	if err != nil {
		return
	}
	for _, hook := range hooks.Webhooks {
		index := slices.IndexFunc(installations, func(item domain.ApplicationInstallation) bool {
			return item.ClientID == hook.ApplicationClientID && item.Active
		})
		if index < 0 {
			continue
		}
		appUserID := installations[index].UserID
		page, err := s.store.QueryNotifications(ctx, store.NotificationQuery{Workspace: workspace, UserID: appUserID, IncludeArchived: true, IncludeSnoozed: true, Limit: 50, SkipUnreadCount: true})
		if err != nil {
			page.Notifications = nil
		}
		for key := range s.notificationRetries {
			if key.owner == hooks.Workspace.ID && key.hook == hook.ID && key.user == appUserID && !slices.ContainsFunc(page.Notifications, func(n domain.Notification) bool { return n.ID == key.id }) {
				n, err := s.store.NotificationRecord(ctx, workspace, appUserID, key.id)
				if err == nil && n.DeletedAt == nil {
					page.Notifications = append(page.Notifications, n)
				} else if !replayLookupUnavailable(err) {
					delete(s.notificationRetries, key)
				}
			}
		}
		for _, notification := range page.Notifications {
			key := notificationRetry{hooks.Workspace.ID, hook.ID, appUserID, notification.ID}
			_, retry := s.notificationRetries[key]
			if !retry && now.Sub(notification.UpdatedAt) > 15*time.Minute || notification.Category == "assignments" {
				continue
			}
			action := appUserNotificationAction(notification)
			if action == "" {
				continue
			}
			pass := &webhookPass{}
			s.queueAppUserNotification(context.WithValue(ctx, webhookPassKey{}, pass), workspace, hooks.Workspace.ID, hook, installations[index], action, notification.ID+":"+notification.UpdatedAt.UTC().Format(time.RFC3339Nano), map[string]any{
				"id": notification.ID, "type": action, "issueId": notification.IssueID, "commentId": notification.CommentID,
				"actorId": notification.Actor.ID, "createdAt": notification.CreatedAt, "updatedAt": notification.UpdatedAt,
			}, notification.IssueID, notification.CommentID)
			if len(pass.retry) == 0 {
				delete(s.notificationRetries, key)
			} else if !retry && len(s.notificationRetries) < maxWaitingEvents {
				if s.notificationRetries == nil {
					s.notificationRetries = make(map[notificationRetry]time.Time)
				}
				s.notificationRetries[key] = now.Add(15 * time.Minute)
			}
		}
	}
}

func (s *server) queueAppUserNotification(ctx context.Context, workspace, organizationID string, hook domain.Webhook, installation domain.ApplicationInstallation, action, eventKey string, notification map[string]any, issueID, commentID string) {
	teams := []string{}
	if issueID != "" {
		// The installation's list also names the public teams it may read. The
		// managed webhook has the teams of the last reconcile.
		if issue, err := s.store.IssueRecord(ctx, workspace, issueID); err != nil {
			if replayLookupUnavailable(err) {
				retryWebhookDelivery(ctx, webhookDeliveryID(hook.ID, "notification:"+eventKey))
				return
			} else if !errors.Is(err, sql.ErrNoRows) {
				return
			}
			// Without the issue's content; each attempt looks for its team.
			teams = nil
		} else {
			if !slices.Contains(installation.AccessTeamIDs(), issue.Team.ID) {
				return
			}
			teams = append(teams, issue.Team.ID)
			notification["issue"] = map[string]any{"id": issue.ID, "identifier": issue.Identifier, "title": issue.Title, "teamId": issue.Team.ID, "url": s.appBaseURL() + "/" + url.PathEscape(workspace) + "/issue/" + url.PathEscape(issue.Identifier)}
		}
	}
	if commentID != "" && len(teams) > 0 {
		if comment, err := s.store.ResourceComment(ctx, workspace, issueID, commentID); err == nil {
			notification["comment"] = map[string]any{"id": comment.ID, "body": comment.Body, "userId": comment.User.ID, "parentId": comment.ParentID}
		} else if replayLookupUnavailable(err) {
			retryWebhookDelivery(ctx, webhookDeliveryID(hook.ID, "notification:"+eventKey))
			return
		} else if !errors.Is(err, sql.ErrNoRows) {
			return
		}
	}
	body, _ := json.Marshal(map[string]any{
		"action": action, "type": "AppUserNotification", "createdAt": time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		"oauthClientId": hook.ApplicationClientID, "appUserId": installation.UserID, "organizationId": organizationID, "webhookId": hook.ID,
		"notification": notification,
	})
	s.queueWebhookDelivery(ctx, workspace, hook, domain.WebhookDelivery{
		ID: webhookDeliveryID(hook.ID, "notification:"+eventKey), Kind: domain.WebhookDeliveryKindEvent, EventID: "notification:" + eventKey,
		EventType: "AppUserNotification", Action: action, Payload: body, PublicTeamIDs: teams,
	})
}

// dispatchAppAssignmentNotifications sends issueAssignedToYou and
// issueUnassignedFromYou when an issue's assignee or delegate changes to or
// from an installed application's user. A delivery is stored once per change,
// so the event can come again after an error.
func (s *server) dispatchAppAssignmentNotifications(ctx context.Context, workspace string, event domain.DomainEvent, issue map[string]any) error {
	if !strings.HasPrefix(event.Type, "issue.") || len(event.PreviousValues) == 0 {
		return nil
	}
	var previous map[string]json.RawMessage
	if json.Unmarshal(event.PreviousValues, &previous) != nil || previous["assignee"] == nil && previous["delegate"] == nil {
		return nil
	}
	read, found, err := s.store.BeginApplicationWebhookSweepRead(ctx, workspace, "app_user_notifications")
	if err != nil || !found {
		return err
	}
	defer read.Close()
	hooks := read.Data
	if len(hooks.Webhooks) == 0 {
		return nil
	}
	if s.store.BoundedMetadataEnabled() {
		var close func()
		ctx, close = applicationOutputContext(ctx)
		defer close()
	}
	installations, err := s.store.ListApplications(ctx, workspace)
	if err != nil {
		return err
	}
	userID := func(raw json.RawMessage) string {
		var value struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &value)
		return value.ID
	}
	current := func(key string) string {
		if value, ok := issue[key].(map[string]any); ok {
			id, _ := value["id"].(string)
			return id
		}
		return ""
	}
	for _, field := range []string{"assignee", "delegate"} {
		raw, changed := previous[field]
		if !changed {
			continue
		}
		before, after := userID(raw), current(field)
		if before == after {
			continue
		}
		for _, change := range []struct{ user, action string }{{after, "issueAssignedToYou"}, {before, "issueUnassignedFromYou"}} {
			if change.user == "" {
				continue
			}
			index := slices.IndexFunc(installations, func(item domain.ApplicationInstallation) bool { return item.UserID == change.user && item.Active })
			if index < 0 {
				continue
			}
			for _, hook := range hooks.Webhooks {
				if hook.ApplicationClientID != installations[index].ClientID {
					continue
				}
				s.queueAppUserNotification(ctx, workspace, hooks.Workspace.ID, hook, installations[index], change.action, event.ID+":"+field+":"+change.action, map[string]any{
					"id": event.ID + ":" + field, "type": change.action, "issueId": event.AggregateID, "actorId": event.ActorID, "createdAt": event.CreatedAt, "field": field,
				}, event.AggregateID, "")
			}
		}
	}
	return nil
}

// sweepIssueSLAWebhooks sends IssueSLA events (set, highRisk, breached) for
// SLA changes of the last 15 minutes to webhooks subscribed to issue_sla.
func (s *server) sweepIssueSLAWebhooks(ctx context.Context, workspace string, now time.Time) {
	hookRead, found, err := s.store.BeginApplicationWebhookSweepRead(ctx, workspace, "issue_sla")
	if err != nil || !found {
		return
	}
	defer hookRead.Close()
	hooks := hookRead.Data
	ctx = store.WithDeliveryWorkspace(ctx, hooks.Workspace.ID)
	if len(hooks.Webhooks) == 0 {
		return
	}
	eventRead, found, err := s.store.BeginApplicationSLAEventRead(ctx, workspace, now)
	if err != nil || !found {
		return
	}
	defer eventRead.Close()
	root := s.appBaseURL() + "/" + url.PathEscape(workspace)
	for _, event := range eventRead.Events {
		issue, err := s.store.IssueRecord(ctx, workspace, event.IssueID)
		if err != nil {
			continue
		}
		issueURL := ""
		if s.appBaseURL() != "" {
			issueURL = root + "/issue/" + url.PathEscape(issue.Identifier) + "/" + url.PathEscape(routeSlug(issue.Title))
		}
		for _, hook := range hooks.Webhooks {
			if hook.TeamScoped() && !slices.Contains(hook.TeamIDs, issue.Team.ID) {
				continue
			}
			body, _ := json.Marshal(map[string]any{
				"action": event.Action, "type": "IssueSLA", "createdAt": event.At.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
				"issueData": issue, "url": issueURL, "organizationId": hooks.Workspace.ID, "webhookId": hook.ID, "eventId": event.Key,
				"data":  map[string]any{"id": event.SLA.ID, "issueId": issue.ID, "ruleId": event.SLA.RuleID, "startedAt": event.SLA.StartedAt, "dueAt": event.SLA.DueAt, "breachedAt": event.SLA.BreachedAt, "status": event.SLA.Status},
				"actor": nil,
			})
			s.queueWebhookDelivery(ctx, workspace, hook, domain.WebhookDelivery{
				ID: webhookDeliveryID(hook.ID, "sla:"+event.Key), Kind: domain.WebhookDeliveryKindEvent, EventID: "sla:" + event.Key,
				EventType: "IssueSLA", Action: event.Action, Payload: body, PublicTeamIDs: []string{issue.Team.ID},
			})
		}
	}
}
