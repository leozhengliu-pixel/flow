import { useCallback, useEffect, useState } from "react";
import { useResetOnChange } from "@/hooks/use-reset-on-change";
import { useNavigate, useParams } from "react-router-dom";

import {
  fetchInviteLinkPreview,
  joinOrganization,
  logoutAccount,
} from "@/lib/api";
import type { AuthSession, InviteLinkPreview, WorkspaceMembership } from "@/types/flow";
import { refreshAfterConfirmedWrite } from "@/lib/confirmed-write";
import { LanguageSelect, useI18n } from "@/i18n/i18n";
import { toast } from "@/lib/toast";
import { workspaceInitials } from "@/lib/workspace-initials";
import { workspaceAvatarColor } from "@/lib/avatar-color";

import "./auth-page.css";
import "./invite-link-accept.css";
import { FlowLogo } from '@/components/ui/flow-logo'
import { GridLoader } from '@/components/ui/grid-loader'

type Props = {
  session: AuthSession | null;
  onSignedOut?: () => void;
  onJoined: (workspaceKey: string, membership?: WorkspaceMembership) => void | Promise<void>;
};

export function InviteLinkAccept({ session, onJoined, onSignedOut }: Props) {
  const { t } = useI18n();
  const { token = "" } = useParams();
  const navigate = useNavigate();
  const [preview, setPreview] = useState<InviteLinkPreview | null>(null);
  const [fetching, setPending] = useState(true);
  const [fetchError, setError] = useState("");
  // A link without a token never loads: it is invalid from the start.
  const error = token ? fetchError : "This invite link is invalid or has expired";
  const pending = token ? fetching : false;
  const [joining, setJoining] = useState(false);

  const handleJoined = useCallback(
    async (workspaceKey: string) => {
      await onJoined(workspaceKey);
    },
    [onJoined],
  );

  useResetOnChange([token], () => setPending(true));
  useEffect(() => {
    if (!token) return;
    let cancelled = false;
    fetchInviteLinkPreview(token)
      .then(async (details) => {
        if (cancelled) return;
        setPreview(details);
        if (details.alreadyMember) {
          await handleJoined(details.workspace.urlKey);
        }
      })
      .catch((reason) => {
        if (cancelled) return;
        setError(
          reason instanceof Error
            ? reason.message
            : "This invite link is invalid or has expired",
        );
      })
      .finally(() => {
        if (!cancelled) setPending(false);
      });
    return () => {
      cancelled = true;
    };
  }, [token, handleJoined]);

  const join = async () => {
    if (!preview) return;
    setJoining(true);
    setError("");
    try {
      const membership = await joinOrganization(preview.token);
      refreshAfterConfirmedWrite(() => onJoined(membership.workspace.urlKey, membership));
    } catch (reason) {
      setError(
        reason instanceof Error ? reason.message : "Could not join workspace",
      );
    } finally {
      setJoining(false);
    }
  };

  return (
    <main className="auth-page invite-link-accept">
      <LanguageSelect className="auth-language" />
      <div className="auth-brand">
        <FlowLogo className="auth-brand-mark" />
        Flow
      </div>
      <section className="auth-panel">
        <div className="auth-invite-mark" aria-hidden style={preview && !preview.workspace.logoUrl ? { background: workspaceAvatarColor(preview.workspace) } : undefined}>
          {preview?.workspace.logoUrl ? (
            <img src={preview.workspace.logoUrl} alt="" />
          ) : (
            preview ? workspaceInitials(preview.workspace.name) : "F"
          )}
        </div>
        <h1>
          {preview
            ? `You’ve been invited to join the ${preview.workspace.name} workspace`
            : "Workspace invite"}
        </h1>
        {pending && !preview ? (
          <GridLoader className="auth-spinner" label="Loading" />
        ) : null}
        {preview && !preview.alreadyMember ? (
          <>
            <p className="invite-link-accept-copy">
              Join to collaborate with your team in Flow.
            </p>
            {session ? (
              <button
                className="auth-primary"
                disabled={joining}
                onClick={() => void join()}
              >
                {joining ? (
                  <GridLoader className="auth-spinner" />
                ) : (
                  "Join workspace"
                )}
              </button>
            ) : (
              <div className="auth-invite-actions">
                <button
                  className="auth-primary"
                  onClick={() =>
                    navigate(
                      `/signup?returnTo=${encodeURIComponent(`/join/${token}`)}`,
                    )
                  }
                >
                  Create account
                </button>
                <button
                  className="auth-secondary"
                  onClick={() =>
                    navigate(
                      `/login?inviteLink=${encodeURIComponent(token)}&returnTo=${encodeURIComponent(`/join/${token}`)}`,
                    )
                  }
                >
                  Log in
                </button>
              </div>
            )}
            {session ? (
              <button
                className="auth-text-button"
                onClick={() =>
                  void logoutAccount().then(result => {
                    if (result === false) return;
                    onSignedOut?.();
                    navigate(`/join/${token}`, { replace: true });
                  }, () => toast.error(t("Could not log out")))
                }
              >
                Sign out
              </button>
            ) : null}
          </>
        ) : null}
        {error ? (
          <div className="auth-error" role="alert">
            {error}
          </div>
        ) : null}
      </section>
    </main>
  );
}
