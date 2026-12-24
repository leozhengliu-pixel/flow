import { ApiError, jsonRequest, request } from "@/lib/api-client";
import type {
  BotChatsPage,
  ChatBindingInput,
  ChatInitiativeBinding,
  ChatInitiativeBindingInput,
  ChatInitiativeBindings,
  ChatIntegrationCredentials,
  ChatIntegrationProvider,
  ChatIntegrationSettings,
  ChatProjectGroups,
} from "@/types/chat-integrations";

const chatPath = (provider: ChatIntegrationProvider) => `/api/integrations/${provider}/chat`;

export function fetchChatIntegration(provider: ChatIntegrationProvider): Promise<ChatIntegrationSettings> {
  return request(chatPath(provider));
}

export function saveChatIntegration(provider: ChatIntegrationProvider, input: ChatIntegrationCredentials): Promise<unknown> {
  return request(chatPath(provider), jsonRequest("PUT", input));
}

export function disconnectChatIntegration(provider: ChatIntegrationProvider): Promise<void> {
  return request(chatPath(provider), { method: "DELETE" });
}

export function testChatIntegration(provider: ChatIntegrationProvider): Promise<unknown> {
  return request(`${chatPath(provider)}/test`, { method: "POST" });
}

/** The bot's groups; initiativeId lets that initiative's owner list them. */
export function fetchChatIntegrationChats(provider: ChatIntegrationProvider, cursor?: string, initiativeId?: string): Promise<BotChatsPage> {
  const params = new URLSearchParams();
  if (cursor) params.set("cursor", cursor);
  if (initiativeId) params.set("initiativeId", initiativeId);
  const query = params.size ? `?${params}` : "";
  return request(`${chatPath(provider)}/chats${query}`);
}

export function fetchChatInitiativeBindings(provider: ChatIntegrationProvider, initiativeId: string): Promise<ChatInitiativeBindings> {
  return request(`${chatPath(provider)}/initiatives/${encodeURIComponent(initiativeId)}/bindings`);
}

/** The groups a project is connected to, for anyone who can see the project. */
export function fetchChatProjectGroups(provider: ChatIntegrationProvider, projectId: string): Promise<ChatProjectGroups> {
  return request(`${chatPath(provider)}/projects/${encodeURIComponent(projectId)}/groups`);
}

export function saveChatInitiativeBinding(provider: ChatIntegrationProvider, input: ChatInitiativeBindingInput): Promise<ChatInitiativeBinding> {
  return request(`${chatPath(provider)}/initiative-bindings`, jsonRequest("POST", input));
}

/** Revokes an initiative's group binding: it stops delivering and stays listed as a record. */
export function revokeChatInitiativeBinding(provider: ChatIntegrationProvider, id: string): Promise<ChatInitiativeBinding> {
  return request(`${chatPath(provider)}/initiative-bindings/${encodeURIComponent(id)}/revoke`, { method: "POST" });
}

export function removeChatInitiativeBinding(provider: ChatIntegrationProvider, id: string): Promise<void> {
  return request(`${chatPath(provider)}/initiative-bindings/${encodeURIComponent(id)}`, { method: "DELETE" });
}

export function saveChatBinding(provider: ChatIntegrationProvider, input: ChatBindingInput): Promise<unknown> {
  return request(`${chatPath(provider)}/bindings`, jsonRequest("POST", input));
}

export function removeChatBinding(provider: ChatIntegrationProvider, id: string): Promise<void> {
  return request(`${chatPath(provider)}/bindings/${encodeURIComponent(id)}`, { method: "DELETE" });
}

/** Revokes a binding: it stops delivering and accepting group actions, and stays listed as a record. */
export function revokeChatBinding(provider: ChatIntegrationProvider, id: string): Promise<unknown> {
  return request(`${chatPath(provider)}/bindings/${encodeURIComponent(id)}/revoke`, { method: "POST" });
}

export function startChatIdentityBinding(provider: ChatIntegrationProvider): Promise<{ authorizeUrl: string }> {
  return request(`${chatPath(provider)}/identity/start`, { method: "POST" });
}

export function removeChatIdentity(provider: ChatIntegrationProvider): Promise<void> {
  return request(`${chatPath(provider)}/identity`, { method: "DELETE" });
}

export function chatIdentityAuthorizationURL(provider: ChatIntegrationProvider, value: string): string {
  const url = new URL(value);
  const host = provider === "feishu" ? "accounts.feishu.cn" : "accounts.larksuite.com";
  if (url.protocol !== "https:" || url.hostname !== host || url.port || url.username || url.password) {
    throw new Error("Invalid authorization address");
  }
  return url.href;
}

/**
 * Chat endpoints, the identity OAuth redirect (chat_auth_error) and the
 * connection's last error carry a stable code. Each maps to an English source
 * string that t() translates.
 */
export const CHAT_ERROR_MESSAGES: Record<string, string> = {
  chat_busy: "Chat settings are being changed elsewhere. Try again shortly.",
  chat_unsupported_provider: "This chat application is not supported.",
  chat_workspace_access_required: "You don't have access to this workspace.",
  chat_interactive_sign_in_required: "Sign in to Flow in this browser to continue.",
  chat_policy_unavailable: "The workspace authentication policy is unavailable. Try again shortly.",
  chat_session_unverified: "Your sign-in could not be verified. Try again shortly.",
  chat_session_policy: "Your sign-in does not meet the workspace authentication policy. Sign in again with an allowed method.",
  chat_admin_required: "Only workspace administrators can change this integration.",
  chat_workspace_permission_required: "Only workspace administrators can change this integration.",
  chat_team_binding_permission_required: "Only the team's owners and workspace administrators can manage this team's group bindings.",
  chat_binding_authorization_required: "Approve sharing this team with the group to save the binding.",
  chat_binding_revoked: "This binding was revoked. Add the group again to create a new binding.",
  chat_tenant_not_approved: "The app isn't approved or published in your organization yet, or its credentials are wrong. Ask your chat platform admin to approve the app version in the admin console.",
  chat_tenant_mismatch: "The chat platform reports a different tenant than the one this connection recorded. Disconnect the application and connect it again.",
  chat_tenant_info_permission_missing: "Grant the app the 「获取企业信息」 permission (tenant:tenant:readonly) and publish a new version so Flow can show the tenant.",
  chat_tenant_info_unavailable: "The chat platform didn't return the app's tenant. Flow reads it again on the next check.",
  chat_platform_unreachable: "The chat platform couldn't be reached. Try again shortly.",
  chat_app_unavailable_to_user: "This app isn't available to your chat account. Ask your chat platform admin to add you to the app's availability range.",
  chat_group_external: "Only internal groups of your organization can be bound.",
  chat_group_other_tenant: "This group belongs to another organization.",
  chat_bot_not_in_group: "Add the bot to this group, then try again.",
  chat_group_unverified: "The group could not be checked on the chat platform. Check the bot's permissions and try again.",
  chat_read_failed: "Could not load integration",
  chat_bindings_read_failed: "Could not load group bindings.",
  chat_secret_key_missing: "The server needs FLOW_CONNECTOR_SECRET_KEY before chat applications can connect.",
  chat_invalid_configuration: "Check the application settings and try again.",
  chat_credentials_unreadable: "Saved application credentials can't be read. Restore the server encryption key or reconnect the application.",
  chat_app_id_locked: "To use another application, disconnect this integration first.",
  chat_save_failed: "Could not save changes. Try again.",
  chat_credentials_required: "App Secret, Encrypt Key and Verification Token are required.",
  chat_check_failed: "The application check failed. Verify the app credentials and that the bot is published.",
  chat_bot_unpublished: "Enable and publish the application's bot, then try again.",
  chat_app_in_use: "This application is already connected to another workspace.",
  chat_not_configured: "The application isn't configured yet.",
  chat_tenant_unverified: "The app isn't approved or published in your organization yet, or its credentials are wrong. Ask your chat platform admin to approve the app version in the admin console.",
  chat_invalid_cursor: "The group list could not be continued. Refresh and try again.",
  chat_platform_failed: "The chat platform request failed. Check the bot's permissions and try again.",
  chat_invalid_binding: "Check the group binding and try again.",
  chat_binding_not_found: "This group binding no longer exists. Refresh and try again.",
  chat_binding_scope: "Choose an active team, and a project and template that can be shared with the group.",
  chat_binding_conflict: "This group is already bound.",
  chat_authorization_failed: "Could not start account linking. Try again.",
  chat_authorization_expired: "The authorization expired or was already used. Start linking again.",
  chat_authorization_other_session: "Finish linking in the browser where you're signed in to Flow.",
  chat_mfa_required: "This workspace requires two-factor authentication. Verify a second factor, then link again.",
  chat_authorization_declined: "Authorization was declined.",
  chat_platform_authorization_failed: "The platform could not verify your account. Check the application's OAuth settings.",
  chat_code_exchange_failed: "The platform could not exchange the authorization code. Start linking again. If it fails again, ask your workspace administrator to check the OAuth configuration.",
  chat_identity_read_failed: "Authorization completed, but the platform could not return your account identity. Try linking again.",
  chat_oauth_permission_required: "The platform refused the requested account permissions. Ask your chat platform admin to check the app's user permissions and publish the changes.",
  chat_other_tenant: "This account belongs to another organization.",
  chat_admin_authorization_required: "The app isn't approved or published in your organization yet, or its credentials are wrong. Ask your chat platform admin to approve the app version in the admin console.",
  chat_identity_in_use: "This chat account is already linked to another Flow account.",
  chat_setup_incomplete: "Application setup is incomplete. Disconnect and configure it again.",
  chat_delivery_unconfirmed: "Message delivery is unconfirmed. Check whether the message arrived before retrying.",
  chat_delivery_failed: "Messages could not be delivered. Check the bot's permissions, group access and application credentials.",
  chat_processing_failed: "A member's chat request failed inside Flow and was not retried. The server log has the details.",
  chat_identity_expired: "Your linked chat account has expired. Reconnect it in Settings > Connected accounts.",
  chat_error: "The connection reported an error. Test the connection for details.",
  chat_initiative_binding_permission_required: "Only the initiative's owner and workspace administrators can connect it to groups.",
  chat_initiative_binding_authorization_required: "Approve sharing this initiative's updates with the group to save the binding.",
  chat_initiative_binding_scope: "Initiatives led by a private team can't be connected to a group.",
  chat_initiative_not_found: "This initiative no longer exists.",
};

const CHAT_CLIENT_ERRORS = new Set(["Invalid authorization address"]);

/** Translated message for a stable chat error code, if the code is known. */
export function chatErrorCodeMessage(code: string | null | undefined, t: (source: string) => string): string | undefined {
  const source = code ? CHAT_ERROR_MESSAGES[code] : undefined;
  return source ? t(source) : undefined;
}

/** Translated reason for a failed chat request; unknown errors use the translated fallback. */
export function chatErrorMessage(error: unknown, t: (source: string) => string, fallback: string): string {
  const known = chatErrorCodeMessage(error instanceof ApiError ? error.code : undefined, t);
  if (known) return known;
  if (error instanceof Error && CHAT_CLIENT_ERRORS.has(error.message)) return t(error.message);
  return t(fallback);
}
