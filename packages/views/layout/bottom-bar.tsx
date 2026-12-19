"use client";

import { AnimatePresence, motion, useIsPresent } from "motion/react";
import { TriangleAlert } from "@multica/ui/icons";
import { useReducedMotion } from "@multica/core/appearance";
import { UI_EASE_IN, UI_EASE_OUT, UI_MOTION_DURATION } from "@multica/ui/lib/motion";
import { useChatStore } from "@multica/core/chat";
import { useCurrentWorkspace, useWorkspacePaths } from "@multica/core/paths";
import { useIsGuest } from "@multica/core/permissions";
import { useIsMobile } from "@multica/ui/hooks/use-mobile";
import { TrialStatus } from "../billing/trial-status";
import { ChatBar } from "../chat/components/chat-bar";
import { isFloatingChatRouteSuppressed } from "../chat/floating-chat-visibility";
import { useT } from "../i18n";
import { AppLink, useNavigation } from "../navigation";
import { RuntimeQuotaStatus } from "../runtimes/components/bottom-bar-quota";
import { useAppShell } from "./app-shell-context";
import { useTeamAgentStatus } from "./panels/team-status";
import { VoiceAgentButton } from "../voice-agent/voice-agent-button";

function StuckTasksPill({
  href,
  label,
  reduceMotion,
}: {
  href: string;
  label: string;
  reduceMotion: boolean;
}) {
  const isPresent = useIsPresent();
  return (
    <motion.div
      inert={!isPresent}
      initial={reduceMotion ? false : { opacity: 0, y: 4, scale: 0.96 }}
      animate={{
        opacity: 1,
        y: 0,
        scale: 1,
        transition: { duration: reduceMotion ? 0 : UI_MOTION_DURATION.fast, ease: UI_EASE_OUT },
      }}
      exit={{
        opacity: 0,
        y: reduceMotion ? 0 : 4,
        scale: reduceMotion ? 1 : 0.96,
        transition: { duration: reduceMotion ? 0 : UI_MOTION_DURATION.micro, ease: UI_EASE_IN },
      }}
      className="flex min-w-0"
    >
      <AppLink
        href={href}
        className="inline-flex h-[22px] min-w-0 items-center gap-1.5 rounded-md bg-page-canvas pr-2 pl-1.5 text-caption font-medium text-foreground ring-1 ring-surface-border outline-none transition-colors hover:bg-surface-hover focus-visible:outline-2 focus-visible:outline-solid focus-visible:outline-ring"
      >
        <TriangleAlert aria-hidden className="size-3.5 shrink-0 text-warning" />
        <span className="truncate">{label}</span>
      </AppLink>
    </motion.div>
  );
}

/**
 * Work that cannot start because its runtime is offline. Links to Team,
 * which names the agents. Keeps its slot occupied when there is no alert so
 * quick chat stays on the right.
 */
function TeamStatus({ wsId }: { wsId: string }) {
  const { t } = useT("layout");
  const reduceMotion = useReducedMotion();
  const p = useWorkspacePaths();
  const shell = useAppShell();
  const { stuck, byAgent } = useTeamAgentStatus(wsId);
  const teamHref = shell?.spaceHref("team", p.agents()) ?? p.agents();
  const waitingTasks = stuck.reduce(
    (total, agent) => total + (byAgent.get(agent.id)?.queuedCount ?? 0),
    0,
  );

  return (
    <div className="flex min-w-0 items-center gap-1">
      <AnimatePresence initial={false}>
        {waitingTasks > 0 && (
          <StuckTasksPill
            key="stuck-tasks-pill"
            href={teamHref}
            label={t(($) => $.panels.team.stuck, { count: waitingTasks })}
            reduceMotion={reduceMotion}
          />
        )}
      </AnimatePresence>
    </div>
  );
}

/**
 * The bar under the content card: the voice agent and workspace status (the
 * plan trial, then stuck work) on the left, quick chat on the right. It sits on
 * the app shell, in the strip the card's bottom margin used to take. Below `md`
 * there is no bar: quick chat is the floating launcher in the bottom-right
 * corner and the voice agent floats in the bottom-left one.
 */
export function AppBottomBar() {
  const { t } = useT("layout");
  const wsId = useCurrentWorkspace()?.id;
  const isMobile = useIsMobile();
  const floatingChatEnabled = useChatStore((s) => s.floatingChatEnabled);
  const chatOpen = useChatStore((s) => s.isOpen);
  const { pathname } = useNavigation();
  const chatPath = useWorkspacePaths().chat();
  // Chat and team status are about agents, and the trial about billing, none
  // of which a guest (MUL-9420) has access to.
  const guest = useIsGuest(wsId);

  if (!wsId) return null;
  const onChatTab = isFloatingChatRouteSuppressed(pathname, chatPath);
  if (isMobile) {
    // Below `md` there is no bar; the voice agent floats in the bottom-left
    // corner. The open chat window and the Chat tab both span the phone's
    // width with their composer along the bottom edge, so the button (and its
    // caption) would cover the composer's left end: hide it there. Hidden, not
    // unmounted, so a conversation in progress carries on; the button is back
    // when chat closes.
    const chatCoversCorner = onChatTab || (floatingChatEnabled && chatOpen);
    // A guest gets no voice agent, as on the bar below.
    if (guest) return null;
    return <VoiceAgentButton variant="floating" hidden={chatCoversCorner} />;
  }
  // Same gates as the floating window: the Settings preference, and the Chat
  // tab, which already shows the conversation full-page.
  const showChat = floatingChatEnabled && !onChatTab;

  return (
    <footer
      aria-label={t(($) => $.bottom_bar.label)}
      data-slot="app-bottom-bar"
      data-mc="bottom-bar"
      // pr: the card's mr-2 plus a gutter that puts the last icon on the same
      // column as the page header's trailing action.
      className="hidden h-8 shrink-0 items-center justify-between gap-4 pr-[18px] pl-3 md:flex"
    >
      <div className="flex min-w-0 items-center gap-2">
        {!guest && <VoiceAgentButton variant="bar" />}
        {!guest && <TrialStatus wsId={wsId} />}
        {!guest && <TeamStatus wsId={wsId} />}
        {!guest && <RuntimeQuotaStatus wsId={wsId} />}
      </div>
      {/* Not wrapped: ChatBar sizes its chips from the footer's width. */}
      {!guest && showChat && <ChatBar />}
    </footer>
  );
}
