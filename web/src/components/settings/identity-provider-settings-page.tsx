import { useLatestRef } from '@/hooks/use-latest-ref'
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { useEffect, useState } from "react";
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { KeyRound, Plus, ShieldCheck } from "lucide-react";
import { toast } from "@/lib/toast";

import {
  createSCIMToken,
  deleteIdentityProvider,
  listSCIMTokens,
  rotateSCIMToken,
  revokeSCIMToken,
  updateIdentityProvider,
  updateWorkspacePreferences,
  verifyIdentityProvider,
} from "@/lib/api";
import type {
  BootstrapData,
  SCIMToken,
  WorkspaceSettings,
} from "@/types/flow";

import {
  SettingsPageTitle as PageTitle,
  SettingsRow as Row,
  SettingsSection as Section,
  SettingsSelect as Select,
  SettingsToggle as Toggle,
} from "./settings-primitives";
import "./identity-provider-settings-page.css";

function ActionButton({
  children,
  onClick,
  primary,
  danger,
  disabled,
}: {
  children: React.ReactNode;
  onClick?: () => void;
  primary?: boolean;
  danger?: boolean;
  disabled?: boolean;
}) {
  return (
    <button
      type="button"
      className={`settings-action${primary ? " primary" : ""}${danger ? " danger" : ""}`}
      disabled={disabled}
      onClick={onClick}
    >
      {children}
    </button>
  );
}

export function IdentityProviderSettingsPage({
  data,
  providerId,
  onReload,
  onBack,
}: {
  data: BootstrapData;
  providerId: string;
  onReload: () => Promise<void>;
  onBack: () => void;
}) {
  const provider = data.identityProviders.find((item) => item.id === providerId);
  const [settings, setSettings] = useState(data.workspaceSettings);
  const [tokens, setTokens] = useState<SCIMToken[]>([]);
  const [roleGroups, setRoleGroups] = useState<Record<string, string>>({
    admin: data.workspaceSettings.scimRoleGroups?.admin ?? "",
    member: data.workspaceSettings.scimRoleGroups?.member ?? "",
    guest: data.workspaceSettings.scimRoleGroups?.guest ?? "",
  });
  const [teamGroups, setTeamGroups] = useState<Record<string, string>>(
    data.workspaceSettings.scimTeamGroupMapping ?? {},
  );
  const [busy, setBusy] = useState("");
  const [revealedSecret, setRevealedSecret] = useState("");

  const scope = JSON.stringify([data.workspace.id, data.viewer.id, provider?.id])
  type Groups = Record<string, string>
  type Mapping = 'scimRoleGroups' | 'scimTeamGroupMapping'
  type Pending = Record<string, { value: string }>
  const [sent, setSent] = useState<Partial<Record<Mapping, Pending>>>({})
  const latest = useLatestRef(sent)
  useResetOnChange([scope, data.workspaceSettings], () => setSettings(data.workspaceSettings))
  const [previous, setPrevious] = useState({ scope, settings })
  useResetOnChange([scope, settings, data.teams], () => {
    const remaining: Record<Mapping, Pending> = { scimRoleGroups: {}, scimTeamGroupMapping: {} }
    const merge = (field: Mapping, keys: string[], draft: Groups) =>
      Object.fromEntries(keys.map(key => {
        const old = previous.settings[field]?.[key], fresh = settings[field]?.[key]
        const submitted = sent[field]?.[key]
        const acknowledged = submitted?.value.trim() === (fresh ?? '')
        const removed = old !== undefined && fresh === undefined
        if (submitted && !acknowledged && !removed) remaining[field][key] = submitted
        const keep = acknowledged ? draft[key] !== submitted.value : !removed && draft[key] !== (old ?? '')
        return [key, previous.scope === scope && keep && key in draft ? draft[key] : fresh ?? '']
      }))
    setRoleGroups(merge('scimRoleGroups', Object.keys(roleGroups), roleGroups))
    setTeamGroups(merge('scimTeamGroupMapping', data.teams.map(team => team.id), teamGroups))
    setSent(previous.scope === scope ? remaining : {})
    setPrevious({ scope, settings })
  })

  useEffect(() => {
    void listSCIMTokens()
      .then(setTokens)
      .catch((error) =>
        toast.error(
          error instanceof Error ? error.message : "Could not load SCIM tokens",
        ),
      );
  }, [providerId]);

  if (!provider) {
    return (
      <>
        <PageTitle description="SAML authentication and SCIM provisioning">
          Identity provider
        </PageTitle>
        <div className="settings-empty">
          <ShieldCheck size={28} />
          <h3>Identity provider not found</h3>
          <ActionButton onClick={onBack}>Back to Security</ActionButton>
        </div>
      </>
    );
  }

  const activeTokens = tokens.filter((token) => !token.revokedAt);
  const scimBaseURL = `${window.location.origin}/scim/v2/${encodeURIComponent(data.workspace.urlKey)}`;

  const runChange = async <T,>(action: () => Promise<T>, message: string, fallback = 'Could not save settings') => {
    try {
      const saved = await action()
      refreshAfterConfirmedWrite(onReload)
      toast.success(message)
      return saved
    } catch (error) {
      toast.error(error instanceof Error ? error.message : fallback)
    }
  }
  const saveSettings = async (next: Partial<WorkspaceSettings>, message: string) => {
    setSettings({ ...settings, ...next })
    if (!await runChange(() => updateWorkspacePreferences(next), message)) setSettings(data.workspaceSettings)
  }
  const saveGroups = async (field: Mapping, draft: Groups, message: string) => {
    const edits = Object.entries(draft).filter(([key, value]) => value !== (sent[field]?.[key]?.value ?? settings[field]?.[key] ?? ''))
    if (!edits.length) return
    const submitted = Object.fromEntries(edits.map(([key, value]) => [key, { value }]))
    setSent(current => ({ ...current, [field]: { ...current[field], ...submitted } }))
    const changes = Object.fromEntries(edits.map(([key, value]) => [key, value.trim()]))
    const saved = await runChange(() => updateWorkspacePreferences({ [field]: changes }), message)
    const pending = edits.filter(([key]) => latest.current[field]?.[key] === submitted[key])
    if (!pending.length) return
    if (!saved) return setSent(current => {
      const remaining = { ...current[field] }
      for (const [key] of pending) if (remaining[key] === submitted[key]) delete remaining[key]
      return { ...current, [field]: remaining }
    })
    const patch = Object.fromEntries(pending.map(([key]) => [key, saved[field]?.[key]]))
    setSettings(current => ({ ...current, [field]: { ...current[field], ...patch } }))
  }

  const mutateProvider = async (action: () => Promise<unknown>, message: string) => {
    setBusy(provider.id)
    await runChange(action, message, 'Identity provider operation failed')
    setBusy('')
  }

  return (
    <div className="identity-provider-page">
      <PageTitle
        description={`${provider.type.toUpperCase()} · ${provider.domains.join(", ") || "No discovery domains"}`}
      >
        {provider.name}
      </PageTitle>
      <div className="identity-provider-toolbar">
        <ActionButton onClick={onBack}>Back</ActionButton>
        <ActionButton
          disabled={busy === provider.id}
          onClick={() =>
            void mutateProvider(
              () => verifyIdentityProvider(provider.id),
              "SSO connection verified",
            )
          }
        >
          Test SSO connection
        </ActionButton>
        <ActionButton
          danger
          onClick={() =>
            void mutateProvider(async () => {
              await deleteIdentityProvider(provider.id);
              onBack();
            }, "Provider removed")
          }
        >
          Remove
        </ActionButton>
      </div>

      <Section title="SAML authentication">
        <Row title="Enabled" description="Allow members to sign in with this provider.">
          <Toggle
            label={`${provider.name} enabled`}
            checked={provider.enabled}
            onChange={(enabled) =>
              void mutateProvider(
                () => updateIdentityProvider(provider.id, { enabled }),
                "Identity provider updated",
              )
            }
          />
        </Row>
        <Row
          title="Require this provider"
          description="Members must authenticate with this identity provider."
        >
          <Toggle
            label="Require this provider"
            checked={provider.enforced}
            onChange={(enforced) =>
              void mutateProvider(
                () => updateIdentityProvider(provider.id, { enforced }),
                "Identity provider updated",
              )
            }
          />
        </Row>
        <Row title="Issuer / metadata" description={provider.issuer} />
        <Row
          title="Discovery status"
          description={
            provider.lastVerifiedAt
              ? `${provider.discoveryStatus} · verified ${new Date(provider.lastVerifiedAt).toLocaleString()}`
              : provider.discoveryStatus
          }
        />
        {provider.type === "oidc" ? (
          <Row title="Client ID" description={provider.clientId || "—"} />
        ) : null}
      </Section>

      <Section title="SCIM provisioning">
        <Row
          title="Enable SCIM"
          description="Allow directory sync using SCIM tokens for this workspace."
        >
          <Toggle
            label="Enable SCIM"
            checked={Boolean(settings.scimEnabled)}
            onChange={(scimEnabled) =>
              void saveSettings({ scimEnabled }, "SCIM updated")
            }
          />
        </Row>
        <Row
          title="SCIM base URL"
          description="Enter this as the SCIM connector base URL (tenant URL) in your identity provider, with a SCIM token as the bearer token."
        >
          <div className="settings-inline-actions identity-provider-base-url">
            <input
              className="settings-input"
              data-i18n-ignore
              aria-label="SCIM base URL"
              readOnly
              value={scimBaseURL}
              onFocus={(event) => event.currentTarget.select()}
            />
            <ActionButton
              onClick={() => {
                void navigator.clipboard.writeText(scimBaseURL);
                toast.success("Copied");
              }}
            >
              Copy URL
            </ActionButton>
          </div>
        </Row>
        <p className="identity-provider-help">
          Use the work email as userName. While SCIM is on, the role, name,
          email and status of provisioned members are managed in your identity
          provider; turn SCIM off or revoke every token to manage them in Flow.
        </p>
        <Row
          title="When a user is deprovisioned"
          description={
            (settings.scimDeprovisionAction ?? "suspend") === "remove"
              ? "Removed from the workspace and its teams. Their account and work stay; provisioning them again adds them back."
              : "Suspended in the workspace. Their work stays and provisioning them again restores them."
          }
        >
          <Select
            label="When a user is deprovisioned"
            value={settings.scimDeprovisionAction ?? "suspend"}
            options={[
              { value: "suspend", label: "Suspend" },
              { value: "remove", label: "Remove from workspace" },
            ]}
            onChange={(value) =>
              void saveSettings(
                {
                  scimDeprovisionAction: value as "suspend" | "remove",
                },
                "Deprovisioning setting saved",
              )
            }
          />
        </Row>
        {activeTokens.map((token) => (
          <Row
            key={token.id}
            title={token.name}
            description={
              token.lastUsedAt
                ? `Created ${new Date(token.createdAt).toLocaleString()} · Last used ${new Date(token.lastUsedAt).toLocaleString()}`
                : `Created ${new Date(token.createdAt).toLocaleString()} · Never used`
            }
          >
            <div className="settings-inline-actions">
              <ActionButton
                onClick={() =>
                  void rotateSCIMToken(token.id)
                    .then(({ secret, ...rotated }) => {
                      setRevealedSecret(secret ?? "");
                      setTokens(current => [rotated, ...current.filter(item => item.id !== token.id && item.id !== rotated.id)]);
                      toast.success("SCIM token rotated");
                    })
                    .catch((error) =>
                      toast.error(
                        error instanceof Error
                          ? error.message
                          : "Could not rotate token",
                      ),
                    )
                }
              >
                Rotate
              </ActionButton>
              <ActionButton
                danger
                onClick={() =>
                  void revokeSCIMToken(token.id)
                    .then(() => {
                      setRevealedSecret("");
                      setTokens(current => current.filter(item => item.id !== token.id));
                      toast.success("SCIM token revoked");
                    })
                    .catch((error) =>
                      toast.error(
                        error instanceof Error
                          ? error.message
                          : "Could not revoke token",
                      ),
                    )
                }
              >
                Revoke
              </ActionButton>
            </div>
          </Row>
        ))}
        {!activeTokens.length ? (
          <div className="settings-empty compact">
            <KeyRound size={22} />
            <h3>No SCIM tokens</h3>
            <p>Create a token to connect your identity provider directory.</p>
          </div>
        ) : null}
        <div className="settings-section-action">
          <ActionButton
            onClick={() =>
              void createSCIMToken({ name: `${provider.name} SCIM` })
                .then(({ secret, ...created }) => {
                  setRevealedSecret(secret ?? "");
                  setTokens(current => [created, ...current.filter(item => item.id !== created.id)]);
                  toast.success("SCIM token created");
                })
                .catch((error) =>
                  toast.error(
                    error instanceof Error
                      ? error.message
                      : "Could not create SCIM token",
                  ),
                )
            }
          >
            <Plus size={14} />
            New SCIM token
          </ActionButton>
        </div>
        {revealedSecret ? (
          <div className="identity-provider-secret">
            <p>Copy this SCIM token now. It won’t be shown again.</p>
            <input
              className="settings-input"
              readOnly
              value={revealedSecret}
              onFocus={(event) => event.currentTarget.select()}
            />
            <ActionButton
              onClick={() => {
                void navigator.clipboard.writeText(revealedSecret);
                toast.success("Copied");
              }}
            >
              Copy token
            </ActionButton>
          </div>
        ) : null}
      </Section>

      <Section title="Role groups">
        <p className="identity-provider-help">
          Map IdP group display names to workspace roles. Latest matching group
          push wins when a user belongs to multiple groups.
        </p>
        {(["admin", "member", "guest"] as const).map((role) => (
          <label key={role} className="identity-provider-role-row">
            <span>{role}</span>
            <input
              className="settings-input"
              data-i18n-ignore
              value={roleGroups[role]}
              placeholder={`${role}-group`}
              onChange={(event) =>
                setRoleGroups((current) => ({
                  ...current,
                  [role]: event.target.value,
                }))
              }
            />
          </label>
        ))}
        <div className="settings-section-action">
          <ActionButton
            primary
            onClick={() => void saveGroups("scimRoleGroups", roleGroups, "Role groups saved")}
          >
            Save role groups
          </ActionButton>
        </div>
        <Row title="Default SCIM role">
          <Select
            label="Default SCIM role"
            value={settings.scimDefaultRole || "member"}
            options={["member", "guest", "admin"]}
            onChange={(value) =>
              void saveSettings(
                { scimDefaultRole: value },
                "Default SCIM role saved",
              )
            }
          />
        </Row>
      </Section>

      <Section title="Team groups">
        <p className="identity-provider-help">
          Map an IdP group display name to a team. Members of the group are
          added to the team and removed when they leave the group; members
          added in Flow are kept.
        </p>
        {data.teams.map((team) => (
          <label key={team.id} className="identity-provider-role-row">
            <span data-i18n-ignore>{team.name}</span>
            <input
              className="settings-input"
              data-i18n-ignore
              aria-label={`IdP group for ${team.name}`}
              value={teamGroups[team.id] ?? ""}
              placeholder={`${team.key.toLowerCase()}-group`}
              onChange={(event) =>
                setTeamGroups((current) => ({
                  ...current,
                  [team.id]: event.target.value,
                }))
              }
            />
          </label>
        ))}
        <div className="settings-section-action">
          <ActionButton
            primary
            onClick={() => void saveGroups("scimTeamGroupMapping", teamGroups, "Team groups saved")}
          >
            Save team groups
          </ActionButton>
        </div>
      </Section>
    </div>
  );
}

