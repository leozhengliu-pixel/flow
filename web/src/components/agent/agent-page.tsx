import { useLocalDraftSave } from "@/hooks/use-local-draft-save";
import { createContext, Fragment, memo, useContext, useSyncExternalStore, useEffect, useMemo, useRef, useState, type ReactNode, type RefObject } from "react";
import * as Popover from "@radix-ui/react-popover";
import { AlertCircle, Box, Plus, Search, X } from "lucide-react";
import { useDepsSnapshot } from "@/hooks/use-deps-snapshot";
import { useLatestRef, useStableCallback } from "@/hooks/use-latest-ref";
import { usePhoneLayout } from "@/hooks/use-phone-layout";
import {
  fetchAgentStatus,
  getAgentSession,
  stopAgentSession,
  updateAgentSession,
} from "@/lib/api";
import { streamAgentSessionMessage, streamAgentSessionMessageEdit, streamNewAgentSession, type AgentStreamEvent } from "@/lib/agent-stream";
import { stopAgentStream } from '@/lib/agent-stream-stop'
import { createAgentStreamEventCoalescer } from "@/lib/agent-stream-coalescer";
import { agentPath, integrationSettingsPath, newAgentSkillPath } from "@/lib/app-routes";
import type { AgentMessage, AgentMessageAttachment, AgentMessagePart, AgentSession, AgentStatus, AgentToolCall, BootstrapData, PersonalAgentSkill, Project } from "@/types/flow";
import { useI18n } from "@/i18n/i18n";
import { usePropertyCommand } from "@/components/property/use-property-command";
import {
  AgentChevronDownIcon,
  AgentStopIcon,
  AgentSubmitIcon,
  AgentWatermarkIcon,
} from "./agent-icons";
import { AgentRichText } from "./agent-rich-text";
import { AgentDraftCard } from "./agent-draft-card";
import { HealthGlyph } from "@/components/project-detail/health-glyph";
import { healthColor } from "@/components/project-detail/health-color";
import { splitAgentDraft } from "./agent-draft";
import { AgentAnswerText, AgentReferencedResources, AgentSuggestionChips } from "./agent-answer";
import { AgentChangeCards } from "./agent-change-cards";
import { agentChangeEntityKeys } from "./agent-change-model";
import { parseAgentAnswer, splitAgentSuggestions } from "./agent-answer-content";
import { AgentWorkGroup } from "./agent-work-group";
import { AgentQuestionPrompt } from "./agent-approval-question";
import { formatAgentTime, shouldShowAgentTime } from "./agent-time";
import { agentPageDraftKey, clearAgentDraft, readAgentDraft, writeAgentDraft } from "./agent-drafts";
import styles from "./agent-page.module.css";
import { AgentMentionInput, type AgentMention, type AgentSkillMention } from "./agent-mention-input";
import { AttachmentRemoveButton } from '@/components/ui/attachment-remove-button'
import { agentFileAttachment } from './agent-attachments'
import { AgentMessageAttachments } from './agent-message-attachments'
import { AgentContentWithBlocks } from './agent-content-blocks'
import { splitAgentBlocks } from './agent-content-model'
import { fillAgentComposer } from './agent-composer-dom'
import { uploadAgentFile } from '@/lib/api'
import { AgentAddMenu } from './agent-add-menu'
import { applyAgentStreamEvent, markAgentSessionFailed, markAgentSessionStopped } from './agent-stream-state'
import { isBlankStoppedReply, settleStoppedAgentReply } from './agent-stopped-reply'
import { agentSessionStale } from './agent-reply-status'
import { AgentStaleLabel } from './agent-stale-reply'
import { clearLiveAgentSession, liveAgentSession, setLiveAgentSession, useLiveAgentSessionsVersion } from './agent-live-sessions'
import { AGENT_CHAT_GONE_NOTICE, agentShownParts, useAgentApprovalAnswer, useAgentReplyFollow } from './use-agent-reply-follow'
import { agentSessionDetailNotice, useAgentSessionDetail } from './use-agent-session-detail'
import { sameJsonValue } from '@/lib/same-json-value'
import { agentSessionNeedsDetail, mergeAgentSession, mergeAgentSessions } from '@/lib/agent-session-merge'
import { AgentElicitation } from './agent-elicitation';
import { AgentElicitationResponseQueue } from './agent-elicitation-response-queue';
import { summarizeElicitationQueue } from './agent-elicitation-queue-model';
import { FlowLogo } from '@/components/ui/flow-logo';
import { AgentHistoryList } from './agent-history-list';
import { AgentErrorDetail } from './agent-error-detail';
import { agentSessionUnread, formatAgentHistoryTime, groupAgentHistory, useMarkAgentSessionRead } from './agent-read-state';
import { buildChatHistory } from './agent-chat-history-model';
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { ScopedFlowTooltip as FlowTooltip } from '@/components/ui/tooltip'
import { isMacPlatform } from '@/components/project-detail/project-detail-shortcuts'
import { AgentToolbarGlyph, LoopsGlyph } from '@/components/ui/agent-glyph'
import { AgentReplyActions, AgentSessionFeedbackDialog, AgentUserMessageActions } from './agent-message-actions'
import { toast } from '@/lib/toast'
import { AgentChatMenu, AgentRenamePalette } from './agent-chat-actions'
import { deleteAgentChat, useAgentChatHotkeys } from './agent-chat-commands'
import { AGENT_PAGE_ASK_EVENT, type AgentPageAskDetail } from './agent-ask-request'
// coding sessions (track G)
import { ChatCodingSessionCards } from '@/components/coding-sessions/chat-coding-session-cards'

/** The starter examples stay under the composer for a new user; once a few chats exist the list alone remains. */
const AGENT_EXAMPLES_MAX_CHATS = 3;

export function AgentPage({
  chatSlug,
  data,
  onNavigate,
  onOpenSidebar,
  onSessionChange,
  onMessageFeedback,
}: {
  chatSlug?: string;
  data: BootstrapData;
  onNavigate: (href: string) => void;
  onOpenSidebar: () => void;
  /** Saves a chat the page changed into the workspace data (no session removes it), without reloading the workspace. */
  onSessionChange: (id: string, session?: AgentSession) => void;
  onMessageFeedback?: (next: AgentSession, messageId: string) => void;
}) {
  const { t } = useI18n();
  const [sessions, setSessions] = useState(data.agentSessions ?? []),
    [status, setStatus] = useState<AgentStatus>(),
    [draftInput, setInput] = useState(""),
    [busy, setBusy] = useState(false),
    [error, setError] = useState<string>(),
    [historyOpen, setHistoryOpen] = useState(false),
    [examplesDismissed, setExamplesDismissed] = useState(() => {
      try { return window.localStorage.getItem("flow:agent-examples-dismissed") === "1"; } catch { return false; }
    }),
    [mentions, setMentions] = useState<AgentMention[]>([]),
    // The skill chips in the composer: the message runs with these skills.
    [skills, setSkills] = useState<AgentSkillMention[]>([]),
    [renameOpen, setRenameOpen] = useState(false),
    [edits, setEdits] = useState<Record<string, { id: string; text: string } | undefined>>({}),
    [activeStreamId, setActiveStreamId] = useState<string>(),
    // The message just sent, shown with a working indicator until the server's stream catches up.
    [pending, setPending] = useState<AgentSession>(),
    [attachments, setAttachments] = useState<File[]>([]),
    [awayFromLatest, setAwayFromLatest] = useState(false),
    [scrollRequest, setScrollRequest] = useState(0),
    [sessionFeedbackOpen, setSessionFeedbackOpen] = useState(false);
  const scrollToLatestRef = useRef<(() => void) | undefined>(undefined);
  const editorRef = useRef<HTMLDivElement>(null);
  const insertFilesRef = useRef<((files: File[]) => void) | null>(null);
  const insertSkillRef = useRef<((skill: PersonalAgentSkill) => void) | null>(null);
  // Pasted images upload at once; the message waits until they are in.
  const [filesUploading, setFilesUploading] = useState(false);
  const fileInputRef = useRef<HTMLInputElement>(null);
  const streamAbortRef = useRef<AbortController | undefined>(undefined);
  const streamReplyRef = useRef<{ id: string; messageId: string } | undefined>(undefined);
  // Chats already re-read from the server since this page opened.
  const [hydratedIds, setHydratedIds] = useState<ReadonlySet<string>>(() => new Set());
  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);
  useLiveAgentSessionsVersion();
  const historyRequested = new URLSearchParams(window.location.search).get("history") === "1";
  const agentDraftKey = agentPageDraftKey(data);
  const restoredAgentDraft = useRef(readAgentDraft(agentDraftKey));
  const restoreFrame = useRef(0);
  const [seenAgentSessions, setSeenAgentSessions] = useState(data.agentSessions);
  const sessionScope = `${data.workspace.id}:${data.viewer.id}`;
  const [seenSessionScope, setSeenSessionScope] = useState(sessionScope);
  if (seenAgentSessions !== data.agentSessions || seenSessionScope !== sessionScope) {
    setSeenAgentSessions(data.agentSessions);
    if (seenSessionScope !== sessionScope) {
      // Another workspace or viewer: nothing read for the previous one carries over.
      setSeenSessionScope(sessionScope);
      setHydratedIds(new Set());
      setSessions(data.agentSessions ?? []);
    } else {
      // A refreshed list (a metadata refresh, a realtime re-read) sends long chats as summaries: chats read whole here
      // keep their messages, and one that changed on the server since is read again.
      setSessions((list) => mergeAgentSessions(list, data.agentSessions));
    }
  }
  useEffect(() => {
    if (chatSlug || !restoredAgentDraft.current?.input) return;
    const restored = restoredAgentDraft.current;
    restoredAgentDraft.current = null;
    setInput(restored.input);
    restoreFrame.current = requestAnimationFrame(() => {
      // The composer already put the draft back (skills as chips) when it had the text.
      if (!editorRef.current?.textContent) writeInputToEditor(editorRef, restored.input);
      if (document.activeElement === editorRef.current) placeCaretAtEnd(editorRef.current);
    });
  }, [chatSlug]);
  const historyRequestKey = `${chatSlug ?? ""}|${historyRequested}`;
  const [seenHistoryRequestKey, setSeenHistoryRequestKey] = useState<string>();
  if (seenHistoryRequestKey !== historyRequestKey) {
    setSeenHistoryRequestKey(historyRequestKey);
    if (historyRequested) setHistoryOpen(true);
  }
  useEffect(() => {
    let active = true;
    fetchAgentStatus()
      .then((next) => active && setStatus(next))
      .catch(() => active && setStatus({ enabled: false, model: "" }));
    return () => {
      active = false;
    };
  }, []);
  // Leaving a chat for the Agent landing (sidebar "Agent") shows the empty page, not the chat just sent from here.
  const previousChatSlugRef = useRef(chatSlug);
  useEffect(() => {
    if (previousChatSlugRef.current && !chatSlug) setActiveStreamId(undefined);
    previousChatSlugRef.current = chatSlug;
  }, [chatSlug]);
  const currentSummary = useMemo(
    () =>
      chatSlug
        ? sessions.find(
            (item) => item.slugId === chatSlug || item.id === chatSlug,
          )
        : sessions.find((item) => item.id === activeStreamId),
    [activeStreamId, chatSlug, sessions],
  );
  // A reply still streaming from an earlier visit to this page.
  const live = busy ? undefined : liveAgentSession(chatSlug ?? activeStreamId);
  // Opening a chat re-reads it from the server once, so a reply that finished while the page was away (or in another
  // tab) shows up; a summary (sent without its messages) or a copy a newer summary outdated is read again. Not while
  // this page streams the chat itself: the stream is newer than any read.
  const detailId = currentSummary && !busy && !currentSummary.id.startsWith("pending-")
    && (!hydratedIds.has(currentSummary.id) || agentSessionNeedsDetail(currentSummary)) ? currentSummary.id : undefined;
  const detail = useAgentSessionDetail({
    sessionId: detailId,
    version: detailId ? currentSummary?.updatedAt : undefined,
    onLoaded: (full) => {
      setHydratedIds((ids) => (ids.has(full.id) ? ids : new Set(ids).add(full.id)));
      // A reply streamed meanwhile (an answer sent right after opening) is newer than this read: keep it.
      setSessions((list) => list.map((item) => (item.id === full.id ? mergeAgentSession(item, full) : item)));
    },
  });
  // A chat that is gone (deleted, or no longer the viewer's) shows none of the messages held from before.
  const detailGone = detail.failure?.kind === "gone";
  const goneSummary = useMemo(() => (detailGone && currentSummary ? { ...currentSummary, messages: [] } : undefined), [currentSummary, detailGone]);
  const current = live ?? goneSummary ?? currentSummary;
  // An edit belongs to the chat that holds the message. In another chat the composer sends a new message.
  const draft = current && edits[current.id];
  const edit = draft && current?.messages.some((item) => item.id === draft.id) ? draft : undefined;
  const editingId = edit?.id, input = edit?.text ?? draftInput;
  const latestEditingId = useLatestRef(editingId);
  const endEdit = () => {
    if (current && edit) setEdits(old => old[current.id] === edit ? { ...old, [current.id]: undefined } : old);
  };
  // The reply is still running on the server while this page does not stream it (the page that asked was reloaded or
  // closed, or it was asked from another tab or chat surface): show its saved progress, approvals and questions
  // included, and follow it until it finishes.
  const follow = useAgentReplyFollow({
    session: current,
    streaming: busy || Boolean(live),
    onUpdate: (latest) => {
      setSessions((list) => list.map((item) => (item.id === latest.id ? latest : item)));
      onSessionChange(latest.id, latest);
    },
  });
  const awaitingReply = follow.following;
  const replyRunning = busy || Boolean(live) || awaitingReply;
  // The chat whose stream just dropped (the server took the message; the reply goes on there). Once this page stops
  // streaming, the chat's saved state is read and followed until it settles; the message is never sent again.
  const droppedStreamRef = useRef<string | undefined>(undefined);
  const recoverReply = follow.recover;
  useEffect(() => {
    if (busy || !droppedStreamRef.current) return;
    const id = droppedStreamRef.current;
    droppedStreamRef.current = undefined;
    void recoverReply(id);
  }, [busy, recoverReply]);
  // Seeing a chat (once its reply has settled) clears its unread dot here and in the history list.
  useMarkAgentSessionRead(current, replyRunning, (read, lastReadAt) => {
    const listed = sessions.find((item) => item.id === read.id);
    setSessions((list) => list.map((item) => (item.id === read.id ? { ...item, lastReadAt } : item)));
    onSessionChange(read.id, listed ? { ...listed, lastReadAt } : read);
  });
  // Until the reply's first part arrives the conversation ends with the user's message: keep the working indicator
  // under it while a reply is running (streaming here, or on the server after the page was reopened).
  const shown = pending ?? (replyRunning && current?.messages.at(-1)?.role === "user" ? withReplyPlaceholder(current) : current);
  const shownParts = useMemo(() => agentShownParts(shown?.messages), [shown?.messages]);
  const scheduleDraft = useLocalDraftSave();
  useEffect(() => {
    if (chatSlug || current || !input.trim()) {
      if (!chatSlug && !current && !input.trim()) clearAgentDraft(agentDraftKey);
      return scheduleDraft();
    }
    scheduleDraft(() => writeAgentDraft(agentDraftKey, { input }));
  }, [agentDraftKey, chatSlug, current, input, scheduleDraft]);
  const writeInput = (value: string) => {
    if (!value) { restoredAgentDraft.current = null; cancelAnimationFrame(restoreFrame.current); scheduleDraft(); }
    setInput(value);
    writeInputToEditor(editorRef, value);
  };
  const latestChat = useLatestRef(current);
  const streamFeedback = useRef<((session: AgentSession, id: string) => void) | null>(null);
  const mergeSessionChange = (next: AgentSession, ratedMessageId?: string) => {
    if (ratedMessageId && (!mountedRef.current || latestChat.current?.id !== next.id)) return;
    setSessions(list => list.map(item => item.id === next.id ? mergeAgentSession(item, next, ratedMessageId) : item));
    if (!ratedMessageId) return onSessionChange(next.id, next);
    streamFeedback.current?.(next, ratedMessageId);
    if (onMessageFeedback) return onMessageFeedback(next, ratedMessageId);
    const { messagesOmitted, needsDetailRefresh, ...full } = mergeAgentSession(latestChat.current, next, ratedMessageId);
    if (!messagesOmitted && !needsDetailRefresh) onSessionChange(next.id, full);
  };
  const saveSession = (next: AgentSession) => {
    setSessions((list) => [
      next,
      ...list.filter((item) => item.id !== next.id),
    ]);
    onSessionChange(next.id, next);
  };
  const commitSession = (next: AgentSession) => {
    saveSession(next);
    onNavigate(agentPath(data.workspace.urlKey, next.slugId));
  };
  // The generated title can land after the reply: re-read just this chat (never the whole workspace) until it does.
  const refreshTitle = (sent: AgentSession) => {
    let attempt = 0;
    const poll = () => void Promise.resolve().then(() => getAgentSession(sent.id)).then((latest) => {
      if (latest.title !== sent.title) {
        setSessions((list) => list.map((item) => (item.id === latest.id ? { ...item, title: latest.title } : item)));
        onSessionChange(latest.id, latest);
      } else if (++attempt < titleRetryDelays.length) window.setTimeout(poll, titleRetryDelays[attempt]);
    }).catch(() => undefined);
    window.setTimeout(poll, titleRetryDelays[0]);
  };
  /**
   * Sends `message`, or with `retryOf` runs the user message that already failed again: the server keeps that message,
   * drops the failed reply after it and answers again, so the chat never gets a second copy of the question.
   */
  const send = async (message = input, retryOf?: AgentMessage, answer?: { partId: string; value: string }) => {
    message = message.trim();
    if (!message || replyRunning || !status?.enabled || (!retryOf && !answer && filesUploading)) return;
    const retrying = Boolean(retryOf && current);
    setBusy(true);
    setScrollRequest(value => value + 1);
    setError(undefined);
    // The reference app shows the sent message and its working state at once; the stream replaces this copy when it starts.
    // Picking a question's option shows it as the chosen pill straight away, not as a message bubble.
    setPending(optimisticAgentTurn(current, message, retrying ? retryOf!.id : editingId, retrying ? retryOf!.mentions : mentions, answer, retrying ? retryOf!.attachments : attachments.length ? attachments.map(({ name, type, size }) => ({ name, contentType: type, size })) : current?.messages.find((item) => item.id === editingId)?.attachments));
    let streamed = current, started = false, failedInChat = false;
    // Deltas extend the in-memory turn. A full snapshot may predate a rating or its removal.
    const ratings = new Map<string, AgentMessage["feedback"]>();
    const recordFeedback = (session: AgentSession, id: string) => {
      if (streamed?.id !== session.id) return;
      const reply = session.messages.find(item => item.id === id);
      if (!reply) return;
      ratings.set(id, reply.feedback);
      streamed = mergeAgentSession(streamed, session, id);
      if (started) setLiveAgentSession(streamed);
      else setPending(turn => turn?.id === session.id ? mergeAgentSession(turn, session, id) : turn);
    };
    streamFeedback.current = recordFeedback;
    let coalescer: ReturnType<typeof createAgentStreamEventCoalescer> | undefined;
    try {
      // Files go with the message for the server to keep; a retry resends the text alone and the server keeps its files.
      const sentAttachments = retrying ? [] : await Promise.all(attachments.map(agentFileAttachment));
      const controller = new AbortController();
      streamAbortRef.current = controller;
      const handleEvent = (event: AgentStreamEvent) => {
          if (event.session && event.session.id === streamed?.id && ratings.size) {
            const messages = event.session.messages.map(item => {
              if (!ratings.has(item.id)) return item;
              const feedback = ratings.get(item.id);
              if (!sameJsonValue(item.feedback, feedback)) return { ...item, feedback };
              ratings.delete(item.id);
              return item;
            });
            event = { ...event, session: { ...event.session, messages } };
          }
          // The server saved the failed turn with its error; show the same row now instead of only a banner.
          if (event.type === "error" && streamed && started) {
            failedInChat = true;
            streamed = markAgentSessionFailed(streamed, event.error || t("Flow Agent is unavailable"));
          } else streamed = applyAgentStreamEvent(streamed, event);
          if (!streamed) return;
          const next = streamed;
          if (event.type === "session.completed") clearLiveAgentSession(next.id);
          else setLiveAgentSession(next);
          setPending(undefined);
          setSessions((list) => [next, ...list.filter((item) => item.id !== next.id)]);
          if (event.type === "session.started") {
            started = true;
            if (!retrying) endEdit();
            if (event.messageId) streamReplyRef.current = { id: next.id, messageId: event.messageId };
            // The stream carries the whole chat: no read is needed when it ends.
            setHydratedIds((ids) => (ids.has(next.id) ? ids : new Set(ids).add(next.id)));
            setActiveStreamId(next.id);
            if (mountedRef.current) onNavigate(agentPath(data.workspace.urlKey, next.slugId));
          }
          if (event.type === "session.completed") {
            if (streamFeedback.current === recordFeedback) streamFeedback.current = null;
            // The completion event contains the final answer. Stop the live chrome now;
            // the request can finish persisting metadata/title work in the background.
            setBusy(false);
            onSessionChange(next.id, next);
            // Don't pull someone back to the chat if they've left the page.
            if (mountedRef.current) onNavigate(agentPath(data.workspace.urlKey, next.slugId));
            if (next.messages.length <= 2) refreshTitle(next);
          }
      };
      coalescer = createAgentStreamEventCoalescer(handleEvent);
      const onEvent = coalescer.push;
      const mentioned = {
        issueIds: mentions.filter((item) => item.type === "issue").map((item) => item.id),
        projectIds: mentions.filter((item) => item.type === "project").map((item) => item.id),
        documentIds: mentions.filter((item) => item.type === "document").map((item) => item.id),
        initiativeIds: mentions.filter((item) => item.type === "initiative").map((item) => item.id),
        userIds: mentions.filter((item) => item.type === "user").map((item) => item.id),
        skillIds: skills.map((item) => item.id),
        mentions,
        ...(answer ? { answer } : {}),
        ...(sentAttachments.length ? { attachments: sentAttachments } : {}),
      };
      // The reference app clears the composer as soon as the message is sent; restore it below if sending fails.
      if (!retrying && !answer) {
        setMentions([]);
        setSkills([]);
        writeInput("");
        setAttachments([]);
      }
      if (current && retryOf) await streamAgentSessionMessageEdit(current.id, retryOf.id, message, onEvent, controller.signal);
      else if (current && editingId) await streamAgentSessionMessageEdit(current.id, editingId, message, onEvent, controller.signal, sentAttachments);
      else if (current) await streamAgentSessionMessage(current.id, message, onEvent, controller.signal, mentioned);
      else await streamNewAgentSession({ message, ...mentioned, location: "page" }, onEvent, controller.signal);
      coalescer.flush();
      if (!current) clearAgentDraft(agentDraftKey);
    } catch (reason) {
      setPending(undefined);
      // When the server reported the failure it had already saved the question and its error row (shown with Retry),
      // so putting the text back in the composer would only invite a second copy of it.
      // A stopped reply leaves the message in the chat and the composer empty; only a send that never
      // reached the server (nothing to show yet) puts the text back.
      const stopped = reason instanceof DOMException && reason.name === "AbortError";
      if (!editingId && !retrying && !answer && !failedInChat && !started) {
        if (latestEditingId.current) setInput(message);
        else writeInput(message);
      }
      if (stopped) {
        // Keep the stopped chat (the server already saved the message) in the workspace data too.
        if (started && streamed) saveSession(markAgentSessionStopped(streamed));
        return;
      }
      // The server reported the failure, or the connection dropped after it took the message (a proxy's idle timeout,
      // a network change): the reply goes on there and the chat follows it (useAgentReplyFollow). Neither puts the
      // message back or offers to send it again, which would run the whole request a second time (two documents).
      if (started && streamed) {
        if (!failedInChat) droppedStreamRef.current = streamed.id;
        saveSession(streamed);
        return;
      }
      setError(
        reason instanceof Error
          ? reason.message
          : t("Flow Agent is unavailable"),
      );
    } finally {
      coalescer?.flush();
      if (streamFeedback.current === recordFeedback) streamFeedback.current = null;
      clearLiveAgentSession(streamed?.id);
	  streamAbortRef.current = undefined;
      streamReplyRef.current = undefined;
      setBusy(false);
      requestAnimationFrame(() => {
        const active = document.activeElement;
        if (active && active !== document.body && !active.matches('[data-agent-send]')) return;
        if (!document.querySelector(openOverlaySelector)) editorRef.current?.focus();
      });
    }
  };
  // ⌘K "Ask Flow" (Tab) on this page sends the typed question in the chat shown here.
  const sendRef = useLatestRef(send);
  useEffect(() => {
    const ask = (event: Event) => {
      const prompt = (event as CustomEvent<AgentPageAskDetail>).detail?.prompt;
      if (prompt?.trim()) void sendRef.current(prompt);
    };
    window.addEventListener(AGENT_PAGE_ASK_EVENT, ask);
    return () => window.removeEventListener(AGENT_PAGE_ASK_EVENT, ask);
  }, [sendRef]);
  // The buttons stay off until the reply shows the approval resolved (streamed here, or saved when the reply runs
  // without this page), so a second click never answers it twice.
  const { approvalBusy, decideToolApproval, retryApproval } = useAgentApprovalAnswer({ sessionId: current?.id, parts: shownParts, onError: setError, onStale: follow.refresh });
  const phone = usePhoneLayout();
  const [historyInteracting, setHistoryInteracting] = useState(false);
  const historyListRef = useRef<HTMLDivElement>(null);
  const hasShown = Boolean(shown);
  const historyOptions = useMemo(
    () => [
      ...(!phone && hasShown ? [{ id: "__new__", label: t("New chat") }] : []),
      ...[...sessions]
        .sort((a, b) => Date.parse(b.updatedAt) - Date.parse(a.updatedAt))
        .map((item) => ({ id: item.id, label: item.title })),
    ],
    [sessions, t, phone, hasShown],
  );
  const {
    activeId: historyActiveId,
    choose: chooseHistory,
    filteredOptions: historyFilteredOptions,
    inputRef: historyInputRef,
    onKeyDown: onHistoryKeyDown,
    onQueryChange: onHistoryQueryChange,
    query: historyQuery,
    setActiveId: setHistoryActiveId,
  } = usePropertyCommand({
    open: historyOpen,
    options: historyOptions,
    selectedIds: current ? [current.id] : ["__new__"],
    onOpenChange: setHistoryOpen,
    onSelect: (option) => {
      if (option.id === "__new__") {
        setHistoryOpen(false);
        setActiveStreamId(undefined);
        writeInput("");
        setSkills([]);
        onNavigate(agentPath(data.workspace.urlKey));
        return;
      }
      const session = sessions.find((item) => item.id === option.id);
      if (session) onNavigate(agentPath(data.workspace.urlKey, session.slugId));
    },
  });
  const historyGroups = useMemo(
    () => {
      const filtered = historyFilteredOptions
      .filter((option) => option.id !== "__new__")
      .map((option) => sessions.find((session) => session.id === option.id))
      .filter((session): session is AgentSession => Boolean(session));
      const groups = phone
        ? (historyQuery.trim() ? [{ id: "results", label: "", count: undefined, sessions: filtered }] : buildChatHistory(filtered).sections)
          .filter((section) => section.sessions.length > 0)
          .map((section) => ({ ...section, label: section.count == null ? t(section.label) : t(section.label).replace("{count}", () => String(section.count)) }))
        : groupAgentHistory(filtered).map((group) => ({ ...group, id: group.label }));
      const headingHeight = phone && historyQuery.trim() ? 0 : 30;
      return groups.map((group, index) => {
        const top = 6 + groups.slice(0, index).reduce((offset, previous) => offset + headingHeight + previous.sessions.length * 46 + 12, 0);
        return { ...group, top, headingHeight };
      });
    },
    [historyFilteredOptions, sessions, phone, historyQuery, t],
  );
  // Desktop list like the reference: one flat run of 32px rows between 6px spacers; headings only separate several groups.
  const desktopHistoryRows = useMemo(() => {
    type Row =
      | { kind: "heading"; key: string; label: string }
      | { kind: "row"; id: string; title: string; section: string; unread: boolean; current: boolean; time: string };
    const rows: Row[] = [];
    if (phone) return rows;
    if (historyFilteredOptions.some(({ id }) => id === "__new__")) rows.push({ kind: "row", id: "__new__", title: t("New chat"), section: "new", unread: false, current: false, time: "" });
    const headed = historyGroups.length > 1;
    for (const group of historyGroups) {
      if (headed) rows.push({ kind: "heading", key: group.id, label: group.label });
      for (const item of group.sessions) rows.push({ kind: "row", id: item.id, title: item.title, section: group.id, unread: agentSessionUnread(item), current: current?.id === item.id, time: formatAgentHistoryTime(item.updatedAt, t) });
    }
    return rows;
  }, [phone, historyFilteredOptions, historyGroups, current?.id, t]);
  const historyListHeight =historyGroups.reduce((height, group) => group.top + group.headingHeight + group.sessions.length * 46 + 6, 12);
  useEffect(() => {
    if (phone && historyOpen && historyInteracting) historyListRef.current?.querySelector('[aria-selected="true"]')?.scrollIntoView?.({ block: "nearest" });
  }, [phone, historyOpen, historyInteracting, historyActiveId]);
  // Like the reference app, the empty new-chat page opens ready to type: focus lands in the composer on arrival and whenever
  // the page goes back to a new chat. It never takes focus from another text field or an open dialog/menu.
  const emptyPage = !chatSlug && !shown;
  useEffect(() => {
    if (!emptyPage) return;
    const editor = editorRef.current;
    if (!editor || document.activeElement === editor || typingElsewhere(editor) || document.querySelector(openOverlaySelector)) return;
    editor.focus({ preventScroll: true });
    placeCaretAtEnd(editor);
  }, [emptyPage]);
  const newChat = () => {
    setHistoryOpen(false);
    setActiveStreamId(undefined);
    writeInput("");
    clearAgentDraft(agentDraftKey);
    setSkills([]);
    onNavigate(agentPath(data.workspace.urlKey));
  };
  // Deleting is immediate (no confirmation); the toast's Undo restores the chat and returns to it.
  const deleteCurrent = () => {
    if (!current) return;
    const deleted = current;
    void deleteAgentChat(deleted, {
      t,
      onDeleted: () => {
        setSessions((list) => list.filter((item) => item.id !== deleted.id));
        onSessionChange(deleted.id);
        newChat();
      },
      onRestored: commitSession,
    });
  };
  useAgentChatHotkeys(Boolean(current) && !current?.id.startsWith("pending-"), () => setRenameOpen(true), deleteCurrent);
  const addMenu = useMemo(() => <AgentAddMenu className={styles.attachButton} skills={data.agentSkills}
    onFile={() => fileInputRef.current?.click()} onSkill={skill => insertSkillRef.current?.(skill)} onCreateSkill={() => onNavigate(newAgentSkillPath(data.workspace.urlKey))}
    onClosed={() => editorRef.current?.focus({ preventScroll: true })}/>, [data.agentSkills, data.workspace.urlKey, onNavigate]);
  return (
    <main className={`${styles.page}${shown ? "" : ` ${styles.emptyPage}`}`}>
      <header>
        <div className={styles.headerRow}>
        <button
          className={styles.mobileMenu}
          aria-label={t("Open navigation")}
          data-sidebar-trigger onClick={onOpenSidebar}
          type="button"
        />
        <Popover.Root open={historyOpen} onOpenChange={(open) => { setHistoryOpen(open); setHistoryInteracting(false); }}>
          <Popover.Trigger asChild>
            <button
              aria-expanded={historyOpen}
              aria-label={t("Switch agent chat")}
              data-agent-chat-switcher
              className={styles.switcher}
              type="button"
            >
              <h2 data-i18n-ignore={Boolean(shown) || undefined}>
                {shown?.title ?? t("New chat")}
              </h2>
              <AgentChevronDownIcon />
            </button>
          </Popover.Trigger>
          <Popover.Portal>
            <Popover.Content data-flow-motion="floating"
              data-phone-popover
              data-testid="agent-chat-switcher-popover"
              align="start"
              alignOffset={8}
              className={styles.historyMenu}
              side="bottom"
              sideOffset={phone ? 3 : 4}
              onOpenAutoFocus={(event) => event.preventDefault()}
              onKeyDown={(event) => { if (event.key !== "Escape") setHistoryInteracting(true); onHistoryKeyDown(event); }}
            >
              <input
                ref={historyInputRef}
                autoFocus
                aria-label={t("Chat history")}
                placeholder={phone ? t("Chat history") : undefined}
                className={styles.historySearch}
                value={historyQuery}
                onChange={(event) => { setHistoryInteracting(Boolean(event.target.value.trim())); onHistoryQueryChange(event.target.value); }}
              />
              <div role="listbox" aria-label={t("Chat history")} ref={historyListRef}>
                {phone && <div className={styles.historyListSpacer} style={{ height: historyListHeight }} />}
                {!phone && historyGroups.length > 0 && (
                  <div>
                    <ul className={styles.historyList} role="presentation" style={{ height: 12 + desktopHistoryRows.length * 32 }}>
                      <div className={styles.historySpacer} />
                      {desktopHistoryRows.map((row, index) => row.kind === "heading" ? (
                        <div key={row.key} aria-label={t(row.label)} data-history-group={row.key} className={styles.historyHeading} role="group" style={{ top: 6 + index * 32 }}>{t(row.label)}</div>
                      ) : (
                        <li
                          key={row.id}
                          aria-selected={historyInteracting && historyActiveId === row.id}
                          className={styles.historyRow}
                          data-history-section={row.section}
                          onClick={() => chooseHistory(historyFilteredOptions.find(({ id }) => id === row.id)!)}
                          onMouseMove={() => { setHistoryInteracting(true); setHistoryActiveId(row.id); }}
                          role="option"
                          style={{ top: 6 + index * 32 }}
                        >
                          <div className={styles.historyRowBg} />
                          <div className={styles.historyRowBody}>
                            <div className={styles.historyRowTitle}>
                              <span>
                                <span>
                                  <i aria-hidden="true" data-unread={row.unread || undefined}>{row.id === "__new__" && <Plus />}</i>
                                  <span data-i18n-ignore>{row.title}</span>
                                </span>
                              </span>
                            </div>
                            {(row.current || row.time) && <div className={styles.historyRowMeta}>
                              <div>
                                {row.current && <span>{t("Current")}</span>}
                                {row.time && <span>{row.time}</span>}
                              </div>
                            </div>}
                          </div>
                        </li>
                      ))}
                      <div className={styles.historySpacer} style={{ marginTop: desktopHistoryRows.length * 32 }} />
                    </ul>
                  </div>
                )}
                {phone && historyGroups.map((group, groupIndex) => (
                  <Fragment key={group.label}>
                    {(!phone || groupIndex > 0) && <div className={styles.historySeparator} role="separator" style={phone ? { top: group.top - 12 } : undefined}>
                      <span data-testid="agent-chat-switcher-divider" />
                    </div>}
                    {(!phone || group.headingHeight > 0) && <div aria-label={t(group.label)} data-history-group={group.id} className={styles.historyGroup} role="group" style={phone ? { top: group.top } : undefined}>{t(group.label)}</div>}
                    {group.sessions.map((item, rowIndex) => {
                      const option = historyFilteredOptions.find(({ id }) => id === item.id)!;
                      return <button
                        aria-selected={(!phone || historyInteracting) && historyActiveId === item.id}
                        data-history-section={group.id}
                        style={phone ? { top: group.top + group.headingHeight + rowIndex * 46 } : undefined}
                        key={item.id}
                        onMouseMove={() => { setHistoryInteracting(true); setHistoryActiveId(item.id); }}
                        onClick={() => chooseHistory(option)}
                        role="option"
                        type="button"
                      >
                        <i aria-hidden="true" data-unread={agentSessionUnread(item) || undefined} />
                        <strong data-i18n-ignore>{item.title}</strong>
                        <span>{current?.id === item.id ? t("Current") : ""}</span>
                        <time>{formatAgentHistoryTime(item.updatedAt, t, undefined, phone)}</time>
                      </button>;
                    })}
                  </Fragment>
                ))}
                {!historyGroups.length && (
                  phone ? <span className={styles.noHistory}>{t("No history")}</span> : <div className={styles.noHistory}><span>{t("No history")}</span></div>
                )}
              </div>
            </Popover.Content>
          </Popover.Portal>
        </Popover.Root>
        {!replyRunning && <AgentStaleLabel stale={agentSessionStale(current)} />}
        {current && (
          <>
            <button
              className={styles.headerIcon}
              aria-label={t(
                current.favorite ? "Remove from favorites" : "Add to favorites",
              )}
              aria-checked={current.favorite}
              role="switch"
              onClick={() =>
                void updateAgentSession(current.id, {
                  favorite: !current.favorite,
                }).then(commitSession)
              }
              type="button"
            >
              <FlowGlyph name="favorite" size={14} />
            </button>
            <AgentChatMenu
              align="end"
              className={styles.headerIcon}
              unsaved={current.id.startsWith("pending-")}
              onCopy={() =>
                void navigator.clipboard.writeText(markdown(current)).then(
                  () => toast.info(t("Copied conversation"), { description: t("Conversation copied to clipboard as Markdown") }),
                  () => toast.error(t("Could not copy to clipboard")),
                )
              }
              onDelete={deleteCurrent}
              onFeedback={() => setSessionFeedbackOpen(true)}
              onRename={() => setRenameOpen(true)}
              onMoveToToolbar={() => void updateAgentSession(current.id, { location: "toolbar" }).then(next => { saveSession(next); newChat(); })}
            />
          </>
        )}
        {!phone && <span className={styles.headerSpacer} />}
        {current && !phone && <button
          className={styles.headerIcon}
          aria-label={t("Move to toolbar")}
          onClick={() =>
            void updateAgentSession(current.id, {
              location: "toolbar",
            }).then((next) => {
              saveSession(next);
              newChat();
            })
          }
          type="button"
        >
          <AgentToolbarGlyph size={14} />
        </button>}
        </div>
      </header>
      <section className={`${styles.body}${shown ? ` ${styles.hasConversation}` : ""}`}>
        {shown ? (
          <Conversation
            busy={replyRunning}
            data={data}
            onSuggestion={status?.enabled ? (message) => void send(message) : undefined}
            onAnswer={status?.enabled ? (part, choice) => void send(choice.label, undefined, { partId: part.id, value: choice.value }) : undefined}
            draftProject={data.projects.find((project) => shown.projectIds?.includes(project.id))}
            draftContext={data.projects.find((project) => shown.projectIds?.includes(project.id))?.name ?? shown.title}
            session={shown}
            editingId={editingId}
            onRetry={(message) => void send(message.content, message)}
            onToolApproval={decideToolApproval}
            approvalBusy={approvalBusy}
            onSessionChange={mergeSessionChange}
            onLatestChange={setAwayFromLatest}
            latestRef={scrollToLatestRef}
            scrollRequest={scrollRequest}
            onEdit={(message) => {
              setEdits(old => ({ ...old, [shown.id]: { id: message.id, text: message.content } }));
              setInput("");
              requestAnimationFrame(() => editorRef.current?.focus());
            }}
          />
        ) : null}
        {/* Before a chat starts, the reference app stacks its faint mark, the composer and the recent chats in one centred column. */}
        <div className={shown ? styles.stagePassthrough : styles.emptyStage}>
        <div className={shown ? styles.stagePassthrough : styles.emptyColumn}>
        <div className={shown ? styles.stagePassthrough : styles.emptyComposerSlot}>
        {!shown && (phone ? <AgentWatermarkIcon className={styles.emptyLogo} /> : <FlowLogo className={styles.emptyLogo} variant="outline" />)}
        <div
          className={`${styles.composer}${shown ? ` ${styles.conversationComposer}` : ""}`}
          data-agent-composer=""
          data-editing={editingId ? "" : undefined}
          data-tooltip-elevated=""
          // The reference app's ⌘⇧U (Ctrl Shift U) opens the file picker from the composer.
          onKeyDown={(event) => {
            if (event.key.toLowerCase() === "u" && event.shiftKey && (isMacPlatform() ? event.metaKey : event.ctrlKey) && !event.altKey) {
              event.preventDefault();
              fileInputRef.current?.click();
            }
          }}
          // The editor is one line tall inside a taller box: a press on the box's empty space focuses it too.
          onMouseDown={(event) => {
            const editor = editorRef.current;
            const target = event.target as HTMLElement;
            if (event.button !== 0 || !editor || editor.contains(target) || target.closest(composerControlSelector)) return;
            event.preventDefault();
            editor.focus({ preventScroll: true });
            if (!replyRunning) placeCaretAtEnd(editor);
          }}
        >
          {editingId && (
            <div className={styles.editingBanner}>
              <span>
                <FlowGlyph name="edit" size={12} />
                <span>{t("Editing message")}</span>
              </span>
              <FlowTooltip label={t("Cancel editing")} sideOffset={8}>
                <button
                  aria-label={t("Cancel editing")}
                  onClick={endEdit}
                  type="button"
                >
                  <FlowGlyph name="closeChat" size={14} />
                </button>
              </FlowTooltip>
            </div>
          )}
          {shown && !editingId && awayFromLatest && (
            <button
              aria-label={t("Latest — Scroll to latest")}
              className={styles.latestButton}
              onClick={() => scrollToLatestRef.current?.()}
              type="button"
            >
              <FlowGlyph name="arrowDown" size={14} />
              <span>{t("Latest")}</span>
            </button>
          )}
          {attachments.length > 0 && (
            <div className={styles.attachments}>
              {attachments.map((file, index) => (
                <span key={`${file.name}-${file.lastModified}`}>
                  <b>{file.name}</b>
                  <AttachmentRemoveButton
                    label={`${t("Remove attachment")} ${file.name}`}
                    onClick={() =>
                      setAttachments((items) =>
                        items.filter((_, itemIndex) => itemIndex !== index),
                      )
                    }
                  />
                </span>
              ))}
            </div>
          )}
          <div className={styles.editorScroll}>
            <AgentMentionInput
              key={editingId}
              editorRef={editorRef}
              className={styles.editor}
              ariaLabel={t("Send a message to Flow AI")}
              data={data}
              disabled={replyRunning}
              placeholder={shown ? t(offersChoices(shown, replyRunning) ? "Something else…" : "Reply…") : t("Ask Flow…")}
              value={edit && busy ? "" : input}
              onChange={(value, next, chips) => {
                if (edit && current) setEdits(old => ({ ...old, [current.id]: { ...edit, text: value } }));
                else setInput(value);
                setMentions(next); setSkills(chips);
              }}
              onSubmit={() => void send()}
              onUploadFile={file => uploadAgentFile(file)}
              insertFilesRef={edit && busy ? undefined : insertFilesRef}
              insertSkillRef={edit && busy ? undefined : insertSkillRef}
              onBusyChange={setFilesUploading}
            />
          </div>
          <footer>
            <span />
            {addMenu}
            <input
              ref={fileInputRef}
              className={styles.fileInput}
              multiple
              onChange={(event) => {
                // Every file goes into the message like a pasted one.
                insertFilesRef.current?.([...(event.target.files ?? [])]);
                event.target.value = "";
              }}
              type="file"
            />
            {replyRunning ? <FlowTooltip label={t("Stop responding")} sideOffset={8}><button
              aria-label={t("Stop responding")}
              className={styles.sendButton}
              data-state="working"
              onClick={() => {
                const reply = streamReplyRef.current;
                // The reply can still stream after another chat was opened.
                stopAgentStream(streamAbortRef.current, reply && reply.id !== current?.id
                  ? () => stopAgentSession(reply.id, reply.messageId).catch(() => undefined)
                  : follow.stop);
              }}
              type="button"
            ><AgentStopIcon /></button></FlowTooltip> : <FlowTooltip label={t("Send message")} shortcut="Enter" sideOffset={8}><button
              aria-label={t("Send message")}
              className={styles.sendButton}
              data-agent-send=""
              // Empty chats keep the accent send control visible; submitting an empty draft is a no-op.
              data-state={!status?.enabled ? "unavailable" : phone && !input.trim() ? "empty" : "ready"}
              disabled={filesUploading || !status?.enabled || (phone && !input.trim())}
              onClick={() => void send()}
              type="button"
            ><AgentSubmitIcon /></button></FlowTooltip>}
          </footer>
          {error ? (
            <span className={styles.error} role="alert">
              <AgentErrorDetail error={error} onRetry={retryApproval ?? (() => void send())} />
            </span>
          ) : detail.failure && (detail.failure.kind === "gone" || currentSummary?.messagesOmitted) ? (
            // The chat could not be read: Retry reads it again (a chat that is gone has nothing to retry). A chat whose
            // messages are already here keeps showing them without a notice, like the reference app.
            <span className={styles.error} role="alert">
              <AgentErrorDetail error={agentSessionDetailNotice(detail.failure)} onRetry={detail.failure.kind === "failed" ? detail.retry : undefined} />
            </span>
          ) : follow.lost?.kind === "gone" ? (
            // The chat went away while its reply was followed (deleted, or no longer the viewer's).
            <span className={styles.error} role="alert">
              <AgentErrorDetail error={AGENT_CHAT_GONE_NOTICE} />
            </span>
          ) : null}
        </div>
        {!shown && status?.enabled && !data.integrationConnections?.some((item) => item.provider === "github") && <button
          className={styles.connectGitHub}
          onClick={() => onNavigate(integrationSettingsPath(data.workspace.urlKey, "github"))}
          type="button"
        >
          <svg aria-hidden="true" viewBox="0 0 16 16"><path d="M8 1.4a6.75 6.75 0 0 0-2.13 13.15c.34.06.46-.14.46-.32v-1.3c-1.88.41-2.28-.8-2.28-.8-.31-.78-.75-.98-.75-.98-.61-.42.05-.41.05-.41.68.05 1.03.69 1.03.69.6 1.03 1.57.73 1.95.56.06-.43.24-.73.43-.9-1.5-.17-3.08-.75-3.08-3.34 0-.74.26-1.34.69-1.81-.07-.17-.3-.86.07-1.79 0 0 .57-.18 1.86.69A6.4 6.4 0 0 1 8 4.61c.58 0 1.15.08 1.69.23 1.29-.87 1.85-.69 1.85-.69.37.93.14 1.62.07 1.79.43.47.69 1.07.69 1.81 0 2.6-1.58 3.16-3.09 3.33.24.21.46.63.46 1.27v1.88c0 .18.12.39.46.32A6.75 6.75 0 0 0 8 1.4Z" fill="currentColor"/></svg>
          <span>{t("Connect GitHub")}</span>
        </button>}
        </div>
        {!shown && sessions.length < AGENT_EXAMPLES_MAX_CHATS && status?.enabled && !examplesDismissed && <section className={styles.examples} aria-label={t("Get started with some examples")}>
          <p>{t("Get started with some examples")}</p>
          <button
            aria-label={t("Dismiss")}
            className={styles.examplesDismiss}
            onClick={() => {
              setExamplesDismissed(true);
              try { window.localStorage.setItem("flow:agent-examples-dismissed", "1"); } catch { /* storage unavailable */ }
            }}
            type="button"
          ><X size={14} /></button>
          <div className={styles.exampleGrid}>
            {([
              { Icon: Box, title: "Create a new project", description: "Turn an idea into a well-scoped project" },
              { Icon: Search, title: "Research a topic", description: "Research a topic across the issue backlog" },
              { Icon: LoopsGlyph, title: "Create automated loop", description: "Learn what loops can do and create your first one" },
            ]).map(({ Icon, title, description }) => <button className={styles.exampleCard} key={title} type="button" onClick={() => writeInput(t(title))}>
              <Icon className={styles.exampleIcon} aria-hidden="true" size={14} />
              <strong>{t(title)}</strong>
              <span>{t(description)}</span>
            </button>)}
          </div>
        </section>}
        {!shown && <AgentHistoryList
          sessions={sessions}
          hrefFor={(session) => agentPath(data.workspace.urlKey, session.slugId)}
          onOpen={(session) => onNavigate(agentPath(data.workspace.urlKey, session.slugId))}
          onOpenInToolbar={(session) => void updateAgentSession(session.id, { location: "toolbar" }).then(saveSession)}
        />}
        </div>
        </div>
      </section>
      {current && (
        <AgentSessionFeedbackDialog
          open={sessionFeedbackOpen}
          onOpenChange={setSessionFeedbackOpen}
          sessionId={current.id}
          onSessionChange={mergeSessionChange}
        />
      )}
      {current && (
        <AgentRenamePalette
          open={renameOpen}
          title={current.title}
          onOpenChange={setRenameOpen}
          onRename={(title) =>
            void updateAgentSession(current.id, { title }).then(
              (next) => {
                // The slug follows the title, so the address moves to the renamed chat's new one.
                setSessions((list) => list.map((item) => (item.id === next.id ? { ...item, title: next.title, slugId: next.slugId, updatedAt: next.updatedAt } : item)));
                onSessionChange(next.id, { ...current, title: next.title, slugId: next.slugId, updatedAt: next.updatedAt });
                onNavigate(agentPath(data.workspace.urlKey, next.slugId));
              },
              (reason) => toast.error(reason instanceof Error ? reason.message : t("Could not rename chat")),
            )
          }
        />
      )}
    </main>
  );
}

type ConversationProps = {
  busy: boolean;
  /** Answers the reply's pending question with one of its options. */
  onAnswer?: (part: AgentMessagePart, choice: { label: string; value: string }) => void;
  /** Whether the newest message is scrolled out of view (shows the "Latest" pill). */
  onLatestChange?: (away: boolean) => void;
  /** Receives a function that scrolls to the newest message. */
  latestRef?: RefObject<(() => void) | undefined>;
  /** Incremented when a new user message is sent, even if the reader was scrolled up. */
  scrollRequest?: number;
  /** A reply's rating changed on the server. */
  onSessionChange: (session: AgentSession, ratedMessageId?: string) => void;
  data: BootstrapData;
  /** Sends a follow-up suggestion chip as the next message. */
  onSuggestion?: (message: string) => void;
  draftContext: string;
  draftProject?: Project;
  editingId?: string;
  onEdit: (message: AgentSession["messages"][number]) => void;
  onRetry: (message: AgentMessage) => void;
  onToolApproval: (call: AgentToolCall | undefined, decision: "approve" | "reject") => void;
  approvalBusy?: string;
  session: AgentSession;
};

const ConversationDay = createContext("");
const localDay = () => new Date().toDateString();

function subscribeToMidnight(refresh: () => void) {
  let timer: number;
  function schedule() {
    const next = new Date();
    next.setHours(24, 0, 0, 0);
    timer = window.setTimeout(() => { refresh(); schedule(); }, next.getTime() - Date.now());
  }
  schedule();
  return () => window.clearTimeout(timer);
}

function MessageTime({ value }: { value: string }) {
  const { t } = useI18n();
  const today = useContext(ConversationDay);
  return <time className={styles.messageTime} dateTime={value}>{formatAgentTime(value, t("Today"), today)}</time>;
}

function Conversation({
  session, onLatestChange, latestRef, scrollRequest, onSuggestion, onAnswer, onSessionChange, onEdit, onRetry,
  data, busy, approvalBusy, editingId, draftContext, draftProject, onToolApproval,
}: ConversationProps) {
  // Only event handlers need the current draft. A text delta replaces just its own message.
  const suggest = useStableCallback((text: string) => onSuggestion?.(text));
  const answer = useStableCallback((part: AgentMessagePart, choice: { label: string; value: string }) => onAnswer?.(part, choice));
  const update = useStableCallback(onSessionChange), edit = useStableCallback(onEdit), retry = useStableCallback(onRetry);
  const { t } = useI18n();
  const scrollRef = useRef<HTMLDivElement>(null);
  const followLatestRef = useRef(true);
  const previous = useRef({ id: session.id, scrollRequest });
  useEffect(() => {
    const viewport = scrollRef.current;
    if (!viewport) return;
    // Assigning the first server ID acknowledges a send in the same conversation.
    const opened = previous.current.id !== session.id && !previous.current.id.startsWith("pending-");
    if (opened || previous.current.scrollRequest !== scrollRequest) followLatestRef.current = true;
    previous.current = { id: session.id, scrollRequest };
    if (!followLatestRef.current) return;
    const frame = requestAnimationFrame(() => {
      if (!followLatestRef.current) return;
      // Phones keep the top of a conversation in view when its overflow is only the transcript's bottom padding,
      // like the reference app; a longer transcript still opens at the newest message.
      if (window.matchMedia?.("(max-width: 767px)").matches && viewport.scrollHeight - viewport.clientHeight <= 48) return;
      if (typeof viewport.scrollTo === "function") viewport.scrollTo({ top: viewport.scrollHeight });
      else viewport.scrollTop = viewport.scrollHeight;
    });
    return () => cancelAnimationFrame(frame);
  }, [session.id, session.messages, session.updatedAt, scrollRequest]);
  // The reference app's "Latest" pill shows once the newest message is out of view.
  useEffect(() => {
    const viewport = scrollRef.current;
    if (!viewport) return;
    const update = () => onLatestChange?.(viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight > 48);
    const trackFollow = () => { followLatestRef.current = viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight <= 48; };
    // The reference app follows the newest message while a phone transcript grows (an expanded step list),
    // unless the reader had scrolled away from the bottom.
    const grow = () => {
      if (!window.matchMedia?.("(max-width: 767px)").matches || !followLatestRef.current) return;
      if (viewport.scrollHeight - viewport.clientHeight <= 48) return;
      viewport.scrollTop = viewport.scrollHeight;
    };
    update();
    viewport.addEventListener("scroll", update, { passive: true });
    viewport.addEventListener("scroll", trackFollow, { passive: true });
    const observer = typeof ResizeObserver === "function" ? new ResizeObserver(() => { update(); grow(); }) : undefined;
    observer?.observe(viewport);
    if (viewport.firstElementChild) observer?.observe(viewport.firstElementChild);
    return () => {
      viewport.removeEventListener("scroll", update);
      viewport.removeEventListener("scroll", trackFollow);
      observer?.disconnect();
      onLatestChange?.(false);
    };
  }, [onLatestChange]);
  useEffect(() => {
    if (!latestRef) return;
    latestRef.current = () => {
      const viewport = scrollRef.current;
      if (viewport && typeof viewport.scrollTo === "function") viewport.scrollTo({ top: viewport.scrollHeight, behavior: "smooth" });
      else if (viewport) viewport.scrollTop = viewport.scrollHeight;
    };
    return () => { latestRef.current = undefined; };
  }, [latestRef]);
  const today = useSyncExternalStore(subscribeToMidnight, localDay);
  const latestAssistantIndex = session.messages.findLastIndex((message) => message.role === "assistant");
  // Saving a chat replaces the session list. Links, hovers and cards read the rest of the workspace.
  const entityDeps = useMemo(() => Object.entries(data).filter(([key]) => key !== "agentSessions").flat(), [data]);
  const entityData = useDepsSnapshot(entityDeps, () => data);
  // The files a reply's read_file / transcribe_media rows name, collected once per conversation update.
  const files = useMemo(() => session.messages.flatMap((item) => item.attachments ?? []), [session.messages]);
  const [sessionAttachments, setSessionAttachments] = useState(files);
  if (files.length !== sessionAttachments.length || files.some((file, i) => file !== sessionAttachments[i])) setSessionAttachments(files);
  return (
    <div
      ref={scrollRef}
      aria-label={t("Agent conversation")}
      className={styles.conversation}
      role="group"
    >
      <ConversationDay.Provider value={today}><div className={styles.conversationInner}>
        {visibleAgentMessages(session.messages, editingId).map((savedMessage, index) => {
          const last = index === session.messages.length - 1, latest = index === latestAssistantIndex;
          const { content, parts } = savedMessage;
          const draft = content.includes("```update") || parts?.some(part => part.text?.includes("`"));
          return <ConversationMessage key={savedMessage.id} savedMessage={savedMessage}
            data={usesAgentEntities(savedMessage) ? entityData : undefined}
            busy={busy && (last || latest || !!parts?.some(part => part.type === "question" && part.status === "pending"))}
            onToolApproval={onToolApproval} approvalBusy={approvalBusy && parts?.some(part => part.toolCall?.approvalId === approvalBusy) ? approvalBusy : undefined}
            draftContext={draft ? draftContext : ""} draftProject={draft ? draftProject : undefined}
            onSuggestion={latest && onSuggestion ? suggest : undefined} onAnswer={latest && onAnswer ? answer : undefined}
            onSessionChange={update} onEdit={edit} onRetry={retry}
            sessionId={session.id.startsWith("pending-") ? undefined : session.id} createdAt={session.createdAt}
            last={last} latest={latest} showTime={shouldShowAgentTime(session.messages, index)}
            sessionAttachments={parts?.some(part => part.toolCall) ? sessionAttachments : undefined}
            retryTarget={last ? lastUserMessage(session.messages, index) : undefined}/>;
        })}
      </div></ConversationDay.Provider>
    </div>
  );
}

// Possible issue IDs, mentions, links and shortcodes. Check individual markers even across text part boundaries.
function usesAgentEntities(message: AgentMessage) {
  const marker = /[@[/-]/;
  return message.role === "assistant" && (marker.test(message.content) ||
    message.parts?.some(part => part.toolCall || part.question || (part.type === "text" && marker.test(part.text ?? ""))));
}

type MessageProps = Omit<ConversationProps, "data" | "editingId" | "session" | "onLatestChange" | "latestRef" | "scrollRequest"> & {
  savedMessage: AgentMessage; sessionId?: string; createdAt: string; last: boolean; latest: boolean;
  data?: BootstrapData; showTime: boolean; sessionAttachments?: AgentMessageAttachment[]; retryTarget?: AgentMessage;
};

const ConversationMessage = memo(function ConversationMessage({
  savedMessage, sessionId, createdAt, last, latest, showTime, sessionAttachments, retryTarget, busy, data,
  onSuggestion, draftContext, draftProject, onEdit, onRetry, onToolApproval, approvalBusy, onAnswer, onSessionChange,
}: MessageProps) {
  const { t } = useI18n();
  const message = settleStoppedAgentReply(savedMessage);
  const waiting = busy && last && message.role === "assistant" && !message.content && !message.parts?.length;
  const answer: AnswerProps = message.role === "assistant" ? { assistant: true, data, onSuggestion: busy ? undefined : onSuggestion, streaming: busy && last } : {};
  if (message.role === "user" ? message.answerTo : isBlankStoppedReply(savedMessage)) return null;
  return <>
    {showTime && <MessageTime value={message.createdAt || createdAt}/>}
    <article data-message-id={message.id} className={message.role === "user" ? styles.user : styles.assistant}>
      <div className={styles.messageContent}>
        {waiting
          ? <div aria-live="polite" className={styles.thinkingPlaceholder}><span className={styles.workShimmer}>{t("Thinking…")}</span></div>
          : message.parts?.length
            ? <AgentMessageParts {...answer} attachments={sessionAttachments} changes={{ sessionId, onSessionChange }} onAnswer={onAnswer} answerDisabled={busy} draftContext={draftContext} draftProject={draftProject} message={message} onRetry={retryTarget && !busy && last ? () => onRetry(retryTarget) : undefined} onToolApproval={onToolApproval} approvalBusy={approvalBusy}/>
            : message.role === "user"
              ? <AgentContentWithBlocks content={message.content} renderText={(text) => <AgentMessageText {...answer} autoLinkEmails={false} content={text} draftContext={draftContext} draftProject={draftProject}/>}/>
              : <AgentMessageText {...answer} content={message.content} draftContext={draftContext} draftProject={draftProject}/>}
        {message.role === "user" && <AgentMessageAttachments attachments={message.attachments?.filter((item) => !item.url || !message.content.includes(`](${item.url})`))}/>}
      </div>
      {message.role === "user"
        ? <AgentUserMessageActions className={styles.messageActions} content={message.content} onEdit={message.id.startsWith("pending-") ? undefined : () => onEdit(message)} />
        : !waiting && !(busy && last) && !message.parts?.some(part => part.type === "question" && part.question) && (message.content.trim() || message.parts?.some(part => part.type === "text" && part.text?.trim())) && (
          <AgentReplyActions
            className={`${styles.replyActions}${latest ? ` ${styles.latestReplyActions}` : ""}`}
            content={splitAgentSuggestions(message.parts?.filter(part => part.type === "text").map(part => part.text ?? "").join("") || message.content).prose}
            message={message} onSessionChange={onSessionChange} sessionId={sessionId}/>
        )}
    </article>
  </>;
});

/** Answer chrome for an assistant reply: entity chips need `data`; suggestion chips show only when `onSuggestion` is set. */
type AnswerProps = { assistant?: boolean; data?: BootstrapData; onSuggestion?: (message: string) => void; streaming?: boolean };

function AgentMessageParts({ attachments, changes, draftContext, draftProject, message, onRetry, onToolApproval, approvalBusy, onAnswer, answerDisabled, ...answer }: AnswerProps & { attachments?: AgentMessageAttachment[]; changes?: { sessionId?: string; onSessionChange?: (session: AgentSession) => void }; draftContext: string; draftProject?: Project; message: AgentMessage; onRetry?: () => void; onToolApproval: (call: AgentToolCall | undefined, decision: "approve" | "reject") => void; approvalBusy?: string; onAnswer?: (part: AgentMessagePart, choice: { label: string; value: string }) => void; answerDisabled?: boolean }) {
  const { t } = useI18n();
  const question = message.parts?.find(part => part.type === "question" && part.question);
  // A reply that stopped on a question keeps its text in the text part; its content also ends with the question.
  const text = message.parts?.filter(part => part.type === "text").map(part => part.text ?? "").join("") || (question ? "" : message.content);
  const work = message.parts?.filter(part => part.type === "reasoning" || part.type === "step" || part.type === "toolCall") ?? [];
  const other = message.parts?.filter(part => !["text", "reasoning", "step", "toolCall", "change", "question"].includes(part.type)) ?? [];
  const queue = summarizeElicitationQueue(other);
  const submitting = other.some(part => part.type === "elicitation" && part.status === "running");
  // The reference app's result cards for what the reply did ("Created DEV-50", "Updated project" with Undo).
  const changeCards = <AgentChangeCards data={answer.data} message={message} onSessionChange={changes?.onSessionChange} sessionId={changes?.sessionId}/>;
  const changedKeys = useMemo(() => agentChangeEntityKeys(message), [message]);
  return <div className={styles.messageParts}>
    {/* Like the reference app, the work folds to "Worked for N seconds ▸" once the answer starts. */}
    {work.length > 0 && <AgentWorkGroup attachments={attachments} message={message} parts={work} onToolApproval={onToolApproval} approvalBusy={approvalBusy} running={Boolean(answer.streaming) && !text} collapseWhenDone/>}
    <AgentElicitationResponseQueue answeredCount={queue.answeredCount} elicitationCount={queue.elicitationCount} isSubmitting={submitting} />
    {other.map(part => part.type === "elicitation" ? <AgentElicitation key={part.id} part={part}/> : part.type === "error"
      ? <div className={styles.partError} key={part.id} role="alert"><AlertCircle/><AgentErrorDetail className={styles.partErrorBody} error={part.text ?? ""}/>{onRetry && <button onClick={onRetry} type="button">{t("Retry")}</button>}</div>
      : <div className={styles.eventPart} key={part.id}><span>{part.text}</span></div>)}
    {text ? <AgentMessageText {...answer} changeCards={changeCards} changedKeys={changedKeys} onSuggestion={question ? undefined : answer.onSuggestion} content={text} draftContext={draftContext} draftProject={draftProject}/> : changeCards}
    {/* coding sessions (track G) */}
    <ChatCodingSessionCards message={message} data={answer.data}/>
    {question?.question && <div className={styles.question}>
      <AgentQuestionPrompt className={`${styles.messageDocument} agent-chat-document`} data={answer.data} disabled={Boolean(answerDisabled) || question.status !== "pending"} onSelect={choice => onAnswer?.(question, choice)} part={question}/>
    </div>}
  </div>;
}

/**
 * Message text with any ```update block shown as the reference app's "Created draft" card instead of raw code. Assistant replies
 * also get the reference app's answer chrome: inline entity chips, referenced issues and follow-up suggestions.
 */
function AgentMessageText({ assistant, autoLinkEmails = true, changeCards, changedKeys, content, data, draftContext, draftProject, onSuggestion, streaming = false }: AnswerProps & { autoLinkEmails?: boolean; changeCards?: ReactNode; changedKeys?: string[]; content: string; draftContext: string; draftProject?: Project }) {
  const { prose, draft } = splitAgentDraft(content, "update");
  const answer = useMemo(() => assistant ? parseAgentAnswer(prose, data) : undefined, [assistant, data, prose]);
  const draftCard = draft && <AgentDraftCard context={draftContext} draft={draft} icon={draftProject ? <span style={{ color: healthColor(draftProject.health), display: "inline-flex" }}><HealthGlyph health={draftProject.health}/></span> : undefined} title="Update draft"/>;
  if (!answer) return <>
    {prose && <AgentRichText autoLinkEmails={autoLinkEmails} className={`${styles.messageDocument} agent-chat-document`} content={prose}/>}
    {changeCards}
    {draftCard}
  </>;
  return <>
    {answer.markdown && <AgentAnswerText alreadyLinked className={`${styles.messageDocument} agent-chat-document`} data={data} markdown={answer.markdown}/>}
    {!streaming && <AgentReferencedResources data={data} exclude={changedKeys} references={answer.references}/>}
    {changeCards}
    {draftCard}
    {onSuggestion && <AgentSuggestionChips onSelect={onSuggestion} suggestions={answer.suggestions}/>}
  </>;
}

/** Retry schedule (ms) for picking up a chat title generated after the reply. */
const titleRetryDelays = [1500, 5000, 12000, 25000];

/**
 * The conversation as it looks the moment a message is sent: the user's message (replacing the edited one and
 * everything after it) followed by an empty assistant reply, which renders as the working indicator.
 */
function optimisticAgentTurn(session: AgentSession | undefined, message: string, editingId?: string, mentions: AgentMention[] = [], answer?: { partId: string; value: string }, attachments?: AgentMessageAttachment[]): AgentSession {
  const now = new Date().toISOString();
  const earlier = (session?.messages ?? []).map((item) => answer && item.parts?.some((part) => part.id === answer.partId)
    ? { ...item, parts: item.parts.map((part) => part.id === answer.partId && part.question ? { ...part, status: "completed" as const, question: { ...part.question, selected: answer.value } } : part) }
    : item);
  const kept = editingId && earlier.some((item) => item.id === editingId) ? earlier.slice(0, earlier.findIndex((item) => item.id === editingId)) : earlier;
  const stamp = Date.now();
  const messages: AgentMessage[] = [
    ...kept,
    { id: `pending-user-${stamp}`, role: "user", content: message, mentions: mentions.length ? mentions.map(({ type, id, label }) => ({ type, id, label })) : undefined, answerTo: answer?.partId, attachments: attachments?.length ? attachments : undefined, createdAt: now },
    { id: `pending-reply-${stamp}`, role: "assistant", content: "", parts: [], createdAt: now },
  ];
  if (session) return { ...session, messages, updatedAt: now };
  return { id: `pending-${stamp}`, slugId: "", userId: "", title: (message.replace(/!\[[^\]\n]*\]\([^)\s]+\)/g, "").trim() || "Image").split("\n")[0].slice(0, 80), favorite: false, location: "page", issueIds: [], skillIds: [], messages, createdAt: now, updatedAt: now };
}

/**
 * The reference app's composer reads "Something else…" while the newest reply offers choices (a pending question's options or
 * follow-up suggestions), since typing then answers instead of picking.
 */
function offersChoices(session: AgentSession, busy: boolean) {
  const last = session.messages.at(-1);
  if (busy || last?.role !== "assistant") return false;
  if (last.parts?.some((part) => part.type === "question" && part.status === "pending")) return true;
  return splitAgentSuggestions(last.content).suggestions.length > 0;
}

/** While a message is being edited the reference app hides it and everything after it (the composer holds its text). */
function visibleAgentMessages(messages: AgentMessage[], editingId?: string) {
  const index = editingId ? messages.findIndex((message) => message.id === editingId) : -1;
  return index < 0 ? messages : messages.slice(0, index);
}

/** The saved user message a reply answers (never a not-yet-saved local copy). */
function lastUserMessage(messages: AgentMessage[], before: number) {
  for (let index = before; index >= 0; index--) {
    const message = messages[index];
    if (message.role !== "user") continue;
    return message.content.trim() && !message.id.startsWith("pending-") ? message : undefined;
  }
  return undefined;
}

function markdown(session: AgentSession) {
  return session.messages
    .map(
      (message) =>
        `**${message.role === "user" ? "You" : "Flow Agent"}**\n\n${message.role === "user" ? message.content : splitAgentSuggestions(message.content).prose}`,
    )
    .join("\n\n");
}


/** Controls inside the composer that keep their own press behaviour. */
const composerControlSelector = 'button, a, input, select, textarea, label, [role="button"], [role="menuitem"], [contenteditable="true"]';
/** Overlays that own the keyboard while open (same notion as the global shortcut guard). */
const openOverlaySelector = '[role="dialog"], [role="alertdialog"], [role="menu"][data-state="open"], [data-radix-popper-content-wrapper] > :not([data-flow-motion="tooltip"])';

function typingElsewhere(editor: HTMLElement) {
  const active = document.activeElement;
  if (!(active instanceof HTMLElement) || active === document.body || active === editor) return false;
  return active instanceof HTMLInputElement || active instanceof HTMLTextAreaElement || active.isContentEditable || active.getAttribute("contenteditable") === "true";
}

function placeCaretAtEnd(editor: HTMLElement | null) {
  const selection = window.getSelection();
  if (!editor || !selection) return;
  const range = document.createRange();
  range.selectNodeContents(editor);
  range.collapse(false);
  selection.removeAllRanges();
  selection.addRange(range);
}

function writeInputToEditor(editorRef: RefObject<HTMLDivElement | null>, value: string) {
  const editor = editorRef.current;
  if (!editor) return;
  // A message with pasted files comes back with its blocks (editing it, restoring a draft).
  if (splitAgentBlocks(value).some((part) => part.type !== "text")) fillAgentComposer(editor, value);
  else if (editor.textContent !== value) editor.textContent = value;
}

/** Shows the working indicator under a message whose reply is still on its way. */
function withReplyPlaceholder(session: AgentSession): AgentSession {
  const last = session.messages.at(-1);
  return { ...session, messages: [...session.messages, { id: `awaiting-reply-${last?.id ?? session.id}`, role: "assistant", content: "", parts: [], createdAt: last?.createdAt ?? session.updatedAt }] };
}
