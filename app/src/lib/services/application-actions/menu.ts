import type { Component } from "svelte";
import {
  Archive,
  ArchiveRestore,
  ArrowRightLeft,
  CircleArrowUp,
  Copy,
  ExternalLink,
  Layers,
  Lock,
  LockOpen,
  LogOut,
  Play,
  RotateCw,
  ScrollText,
  Square,
  SquareTerminal,
  Trash2,
} from "@lucide/svelte";
import type { CanonicalService } from "../../api/services";
import { tr } from "../../i18n.svelte";
import {
  serviceIsLocked,
  serviceLockReason,
  updatingTo,
} from "../../service-card-adapter";
import {
  applicationEntryUrl,
  applicationOpenUrl,
} from "../../dashboard/homelab-model";
import { containerTerminalTarget } from "../application-access";
import { terminalFactText } from "../../components/server-access/terminal-facts";
import {
  componentGrants,
  primaryComponent,
  isDatabaseUpdate,
  logsTarget,
} from "../application-card";
import {
  commandChannelUnsupported,
  serviceActionFailureText,
} from "../service-action-failure";
import type { ServiceActionTracker } from "../service-action-tracker.svelte";
import { runMembersAction, type MemberRun } from "./execution";
import {
  actionLabel,
  adoptionDeniedReason,
  applicationActionTargets,
  applicationRunning,
  runningAction,
  type AppAction,
  type AppActionHandlers,
  type AppActionId,
  type ApplicationAction,
  type ApplicationFacts,
} from "./state";

/** Deep link to the Services page, which hosts the dialogs of some actions. */
export function servicesHref(serviceId: string, extra = ""): string {
  return `/services?service=${encodeURIComponent(serviceId)}${extra}`;
}

export function applicationActions(input: {
  members: readonly CanonicalService[];
  tracker: ServiceActionTracker;
  handlers?: AppActionHandlers;
}): AppAction[] {
  const { members, tracker } = input;
  const handlers = input.handlers ?? {};
  const lead = members[0];
  if (!lead) return [];
  const name =
    lead.application_display_name?.trim() || lead.name || lead.service_key;
  const facts: ApplicationFacts = {
    display_name: name,
    components: [...members],
    version: primaryComponent({ components: [...members], version: null })
      ?.version,
  };
  const stacked = members.some((member) => member.management_state === "managed");
  const locked = members.some((member) => serviceIsLocked(member.mutation_lock));
  const lockedMember = members.find((member) =>
    serviceIsLocked(member.mutation_lock),
  );
  const running = runningAction(members, tracker);
  const isRunning = applicationRunning(members);
  const url = applicationEntryUrl(members, applicationOpenUrl(members));
  const unavailable: string = locked
    ? (serviceLockReason(lockedMember?.mutation_lock) ??
      tr("ui.appSheet.reason.unavailable"))
    : !stacked
      ? tr("ui.appSheet.reason.addFirst")
      : tr("ui.appSheet.reason.unavailable");

  // Lock first: only an unlocked application lacks actions for this reason.
  const channelReason =
    !locked && stacked && members.some(commandChannelUnsupported)
      ? serviceActionFailureText("channelUnsupported")
      : undefined;

  function governed(
    id: AppActionId,
    granted: boolean,
    reason: string,
    jobAction: string = id,
  ): Pick<AppAction, "state" | "disabledReason" | "busy"> {
    if (!granted) return { state: "disabled", disabledReason: reason };
    if (running) {
      if (running.action === jobAction) {
        return {
          state: running.converging ? "verifying" : "executing",
          busy: true,
        };
      }
      return {
        state: "disabled",
        disabledReason: tr("ui.serviceCardAdapter.anotherGovernedActionIsRunning"),
      };
    }
    return { state: "needs_approval" };
  }

  const run = (action: MemberRun) => async () => {
    handlers.onResult?.(await runMembersAction(tracker, name, members, action));
  };
  const fanoutGranted = (action: ApplicationAction) =>
    applicationActionTargets(facts, action).length > 0;
  const hasUpdateFact = members.some(
    (member) =>
      (member.version?.update_available && !isDatabaseUpdate(member.version)) ||
      member.own_application?.actions.includes("update"),
  );

  const hasStackUpdate = members.some(
    ({ version }) =>
      version?.update_available && version.update_mode === "stackkit_upgrade",
  );

  const actions: AppAction[] = [];
  const push = (action: AppAction) => actions.push(action);

  push(
    url
      ? { id: "open", label: tr("ui.services.open"), icon: ExternalLink, state: "ready", href: url, external: true }
      : { id: "open", label: tr("ui.services.open"), icon: ExternalLink, state: "disabled", disabledReason: tr("ui.appSheet.reason.noAddress") },
  );

  const power = (
    id: "restart" | "start" | "stop",
    icon: Component,
    reason: string,
    direct: boolean,
  ) => {
    const granted = fanoutGranted(id);
    const next = governed(id, granted, reason);
    push({
      id,
      label: actionLabel(id),
      icon,
      ...next,
      managed: stacked,
      direct: direct && stacked && next.state !== "disabled",
      onSelect: granted ? run(id) : undefined,
    });
  };
  power("restart", RotateCw, channelReason ?? unavailable, true);
  power("start", Play, channelReason ?? (isRunning && !locked && stacked ? tr("ui.appSheet.reason.alreadyRunning") : unavailable), false);
  power("stop", Square, channelReason ?? (!isRunning && !locked && stacked ? tr("ui.appSheet.reason.alreadyStopped") : unavailable), false);

  const updateGranted = fanoutGranted("update");
  const updating = members
    .map((member) => updatingTo(member.version))
    .find(Boolean);
  push({
    id: "update",
    label: tr("ui.nodeRow.update"),
    icon: CircleArrowUp,
    ...governed(
      "update",
      updateGranted && !updating,
      updating
        ? tr("ui.serviceCards.update.updating", { to: updating })
        : hasStackUpdate && channelReason
          ? channelReason
          : hasUpdateFact || locked
            ? unavailable
            : tr("ui.appSheet.reason.noUpdate"),
    ),
    managed: stacked,
    onSelect: updateGranted && !updating ? run("update") : undefined,
  });

  // Terminal: the host knows the server's access; without it a link to the
  // Services page, which checks it before it opens.
  const terminalMember = members.find((member) => containerTerminalTarget(member));
  const fact = terminalMember?.terminal;
  const terminalReason =
    handlers.terminal?.reason ??
    (!terminalMember
      ? stacked
        ? tr("ui.appSheet.reason.notRunning")
        : tr("ui.appSheet.reason.addFirst")
      : fact && !fact.available
        ? terminalFactText(fact.reason) ||
          tr("ui.serverAccessActions.terminalAccessIsUnavailable")
        : undefined);
  push({
    id: "terminal",
    label: tr("ui.serverAccessActions.openTerminal"),
    icon: SquareTerminal,
    state: terminalReason ? "disabled" : "ready",
    disabledReason: terminalReason,
    onSelect: terminalReason ? undefined : handlers.terminal?.onSelect,
    href:
      terminalReason || handlers.terminal?.onSelect || !terminalMember
        ? undefined
        : servicesHref(terminalMember.id, "&terminal=1"),
  });

  const logsMember = logsTarget(facts);
  push({
    id: "logs",
    label: tr("ui.nodeRow.appLogs", { app: name }),
    icon: ScrollText,
    state: logsMember ? "ready" : "disabled",
    disabledReason: logsMember ? undefined : tr("ui.appSheet.reason.noLogs"),
    href: logsMember ? servicesHref(logsMember.id, "&sheet=logs") : undefined,
  });

  const recovery = (id: "backup" | "restore", icon: Component, reason: string) => {
    const granted = members.some((member) => componentGrants(member, id));
    push({
      id,
      label: id === "backup" ? tr("ui.nodeRow.backupNow") : tr("ui.appSheet.restore"),
      icon,
      ...governed(id, granted, locked ? unavailable : reason),
      managed: stacked,
      direct: id === "backup" && stacked && granted && !running,
      onSelect: granted ? run(id) : undefined,
    });
  };
  recovery("backup", Archive, channelReason ?? tr("ui.appSheet.reason.backup"));
  recovery("restore", ArchiveRestore, tr("ui.appSheet.reason.restore"));

  const unlockGranted = members.some((member) => componentGrants(member, "unfreeze"));
  const lockGranted = members.some((member) => componentGrants(member, "freeze"));
  const lockId = locked ? "unlock" : "lock";
  push({
    id: lockId,
    label: locked ? tr("ui.appSheet.unlock") : tr("ui.appSheet.lock"),
    icon: locked ? LockOpen : Lock,
    ...governed(
      lockId,
      locked ? unlockGranted : lockGranted,
      stacked ? tr("ui.appSheet.reason.unavailable") : tr("ui.appSheet.reason.addFirst"),
      locked ? "unfreeze" : "freeze",
    ),
    onSelect: (locked ? unlockGranted : lockGranted) ? run(lockId) : undefined,
  });

  push({
    id: "move",
    label: tr("ui.services.moveTo"),
    icon: ArrowRightLeft,
    state: !stacked || handlers.move?.reason ? "disabled" : "ready",
    disabledReason: !stacked ? tr("ui.appSheet.reason.addFirst") : handlers.move?.reason,
    onSelect: handlers.move?.onSelect,
    href: handlers.move?.onSelect ? undefined : servicesHref(lead.id, "&move=1"),
  });

  const adoptable = members.find(
    (member) =>
      member.management_state === "observed" && componentGrants(member, "adopt"),
  );
  const observed = members.find((member) => member.management_state === "observed");
  push({
    id: "add",
    label: tr("ui.services.stackIt"),
    icon: Layers,
    state: adoptable ? "ready" : "disabled",
    disabledReason: adoptable
      ? undefined
      : observed
        ? (adoptionDeniedReason(observed) ?? tr("ui.appSheet.reason.unavailable"))
        : tr("ui.appSheet.reason.alreadyAdded"),
    direct: Boolean(adoptable) || (Boolean(observed) && !stacked),
    onSelect: adoptable ? handlers.add?.onSelect : undefined,
    href: adoptable && !handlers.add?.onSelect ? servicesHref(adoptable.id, "&adopt=1") : undefined,
  });

  const releasable = members.find(
    (member) =>
      member.management_state === "managed" && member.adoption?.release_available,
  );
  push({
    id: "takeout",
    label: tr("ui.services.releaseBinding"),
    icon: LogOut,
    state: releasable ? "ready" : "disabled",
    disabledReason: releasable
      ? undefined
      : stacked
        ? tr("ui.appSheet.reason.takeOut")
        : tr("ui.appSheet.reason.notAdded"),
    onSelect: releasable ? handlers.takeOut?.onSelect : undefined,
    href: releasable && !handlers.takeOut?.onSelect ? servicesHref(releasable.id, "&release=1") : undefined,
  });

  if (url) {
    push({
      id: "copy",
      label: tr("ui.nodeRow.copyAddress", { app: name }),
      icon: Copy,
      state: "ready",
      onSelect: async () => {
        try {
          await navigator.clipboard.writeText(url);
        } catch {
          handlers.onCopyFailed?.();
        }
      },
    });
  }

  const removeReason = !stacked
    ? tr("ui.appSheet.reason.addFirst")
    : handlers.remove?.reason;
  push({
    id: "remove",
    label: tr("ui.services.remove"),
    icon: Trash2,
    state: removeReason ? "disabled" : "ready",
    disabledReason: removeReason,
    destructive: true,
    onSelect: removeReason ? undefined : handlers.remove?.onSelect,
    href:
      removeReason || handlers.remove?.onSelect
        ? undefined
        : (handlers.remove?.href ?? servicesHref(lead.id, "&remove=1")),
  });

  return actions;
}
