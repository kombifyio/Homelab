/**
 * What stands in the way on a step. Each issue says what to do, as a message
 * key; a frame translates it. Answers arrive as plain facts, so this holds for
 * every frame and needs no app state.
 */
import type { MessageKey } from "#lib/i18n.js";
import type { CreationStepKey } from "./steps";

const setupFields = [
  "files-office",
  "files-app",
  "dev-app",
  "dev-runner",
  "dev-ai",
  "ai-chat",
  "ai-documents",
  "smart-home-matter",
  "smart-home-openhab",
  "mail-role",
  "photos-extras",
] as const;
export type SetupConflict = (typeof setupFields)[number];

export type PendingSavedSetup = {
  goal: "files" | "mail" | "dev";
  reserved: boolean;
  fromDraft?: boolean;
};
/** Whether Home Assistant is already there is still open. */
export const ORIGIN_FIELD = "smart-home-origin";
type SavedSetupField = `${PendingSavedSetup["goal"]}-saved`;

export function isSetupConflict(
  field: CreationIssueField,
): field is SetupConflict | SavedSetupField | typeof ORIGIN_FIELD {
  return (
    field === ORIGIN_FIELD ||
    field === "files-saved" ||
    field === "mail-saved" ||
    field === "dev-saved" ||
    setupFields.some((value) => value === field)
  );
}

export type CreationIssueField =
  | "catalog"
  | "goals"
  | SetupConflict
  | SavedSetupField
  | typeof ORIGIN_FIELD
  | "server-home-assistant"
  | "server-home"
  | "server-cloud"
  | "server-selection"
  | "managed-provider"
  | "managed-offering"
  | "server-host"
  | "server-wallet"
  | "hypervisor-guest"
  | "access-mode"
  | "audience"
  | "public-access"
  | "owner-profile"
  | "owner-email"
  | "owner-recovery"
  | "owner-confirm";

export interface CreationIssue {
  field: CreationIssueField;
  /** A blocker stops the step; a hint is only shown. */
  blocking: boolean;
  /** Message key, or `text` where the message is already written. */
  messageKey?: MessageKey;
  text?: string;
}

export interface CreationFacts {
  readonly requireGoal: boolean;
  readonly hasSelectedGoal: boolean;
  readonly pendingSavedSetups?: readonly PendingSavedSetup[];
  readonly setupConflicts?: readonly SetupConflict[];
  readonly smartHomeOriginOpen?: boolean;
  /** What the server knew when it refused the open answer. */
  readonly smartHomeRefusal?: MessageKey;
  /** Existing Home Assistant was detected on the chosen server, and "new" was not confirmed for it. */
  readonly serverHomeAssistantConflict?: boolean;
  /** The Server step is inactive in this process, so Goals carries the conflict. */
  readonly serverStepInactive?: boolean;
  readonly catalogState: "loading" | "ready" | "error";
  readonly serverSelectionReady: boolean;
  /** An explicit server target cannot be used (or is still loading); the person must pick a server or a new one. */
  readonly serverChoiceRequired?: boolean;
  /** One of the person's existing servers is chosen; nothing new is set up. */
  readonly existingServer?: boolean;
  /** Founding `modern-homelab` needs an existing server at home and a second enrolled Cloud server; a new server never qualifies. */
  readonly modernNeedsCloudServer?: boolean;
  readonly modernHomeServerValid?: boolean;
  readonly modernCloudServerValid?: boolean;
  readonly serverMode: string;
  readonly managedSelectionIssue?: "offering" | "provider";
  readonly hypervisorGuestValid: boolean;
  readonly remoteHost: string;
  /** Hosted Homelab reaches a server with a Wallet item instead of a typed credential. */
  readonly usesWallet: boolean;
  readonly walletItemChosen: boolean;
  readonly accessMode: string | undefined;
  readonly publicAccess: boolean;
  readonly inheritsAccess: boolean;
  readonly hasUsers: boolean;
  readonly ownerValid: boolean;
  readonly ownerIssues: readonly { field: CreationIssueField; text: string }[];
}

/** A card and its final summary must name the same corrective action. */
export function setupConflictMessage(field: SetupConflict): MessageKey {
  if (field === "files-office") return "wizard.goals.files.resolveOffice";
  if (field === "photos-extras") return "wizard.goals.photos.resolveExtras";
  if (field === "ai-chat") return "wizard.goals.ai.resolveChat";
  if (field === "ai-documents") return "wizard.goals.ai.resolveDocuments";
  if (field === "dev-runner") return "wizard.goals.dev.resolveRunner";
  if (field === "dev-ai") return "wizard.goals.dev.resolveAi";
  if (field === "smart-home-matter")
    return "wizard.goals.smartHome.resolveMatter";
  if (field === "smart-home-openhab")
    return "wizard.goals.smartHome.resolveOpenhab";
  if (field === "mail-role") return "wizard.goals.mail.resolveRole";
  return "wizard.goals.files.resolveApp";
}

export function pendingSetupMessage(reserved: boolean): MessageKey {
  return reserved ? "wizard.goals.saved.reserved" : "wizard.goals.saved.unavailable";
}

export function creationStepIssues(
  key: CreationStepKey,
  facts: CreationFacts,
): CreationIssue[] {
  const issues: CreationIssue[] = [];
  const blocker = (field: CreationIssueField, messageKey: MessageKey) =>
    issues.push({ field, blocking: true, messageKey });
  const hint = (field: CreationIssueField, messageKey: MessageKey) =>
    issues.push({ field, blocking: false, messageKey });

  switch (key) {
    case "goals":
      if (facts.requireGoal && !facts.hasSelectedGoal)
        blocker("goals", "wizard.validation.goalsRequired");
      // A failed or unfinished catalog read must not read as "nothing to install".
      if (facts.catalogState === "loading")
        blocker("catalog", "wizard.catalog.blockedLoading");
      else if (facts.catalogState === "error")
        blocker("catalog", "wizard.catalog.blockedError");
      else {
        const pending = facts.pendingSavedSetups ?? [];
        for (const { goal, reserved } of pending)
          blocker(`${goal}-saved`, pendingSetupMessage(reserved));
        for (const field of facts.setupConflicts ?? []) {
          if (pending.some(({ goal }) => field.startsWith(goal + "-"))) continue;
          blocker(field, setupConflictMessage(field));
        }
        if (facts.smartHomeOriginOpen)
          blocker(
            ORIGIN_FIELD,
            facts.smartHomeRefusal ?? "wizard.goals.smartHome.originOpen",
          );
        else if (facts.serverHomeAssistantConflict && facts.serverStepInactive)
          blocker(ORIGIN_FIELD, "wizard.goals.smartHome.serverHasOne");
      }
      break;
    case "server":
      if (facts.serverChoiceRequired) {
        blocker("server-home", "wizard.validation.serverSelection");
        break;
      }
      if (facts.serverHomeAssistantConflict)
        blocker(
          "server-home-assistant",
          "wizard.goals.smartHome.serverHasOne",
        );
      if (facts.modernNeedsCloudServer && !facts.modernHomeServerValid)
        blocker("server-home", "wizard.validation.modernHomeServerRequired");
      else if (facts.modernNeedsCloudServer && !facts.modernCloudServerValid)
        blocker("server-cloud", "wizard.validation.modernCloudServerRequired");
      if (facts.existingServer) break;
      if (facts.managedSelectionIssue === "offering")
        blocker("managed-offering", "wizard.validation.inheritedOffering");
      else if (!facts.serverSelectionReady)
        blocker("server-selection", "wizard.validation.serverSelection");
      else if (facts.managedSelectionIssue === "provider")
        blocker("managed-provider", "ui.managedCreationFlow.selectProviderExplicitly");
      if (facts.serverMode === "hypervisor" && !facts.hypervisorGuestValid)
        blocker("hypervisor-guest", "wizard.validation.hypervisorGuest");
      if (facts.serverMode === "connect-remote") {
        if (!facts.remoteHost.trim())
          blocker("server-host", "ui.easyWizard.serverHostOrIpIs");
        // A run without the item would only be refused (`wallet_item_required`).
        if (facts.usesWallet && !facts.walletItemChosen)
          blocker("server-wallet", "kwallet.wizard.item_required");
      }
      break;
    case "access":
      if (!facts.accessMode)
        hint("access-mode", "ui.easyWizard.pleaseSelectAnAccessMode");
      if (
        !facts.existingServer &&
        facts.serverMode === "kombify-cloud" &&
        facts.accessMode === "home"
      )
        blocker("access-mode", "wizard.access.home.managedReason");
      if (facts.modernNeedsCloudServer && facts.accessMode === "home")
        blocker("access-mode", "wizard.modern.localOnlyUnavailable");
      break;
    case "users":
      if (!facts.inheritsAccess && facts.publicAccess)
        blocker("public-access", "wizard.validation.publicUsers");
      if (!facts.hasUsers)
        hint("audience", "ui.easyWizard.pleaseSelectWhoWillUse");
      break;
    case "login":
      for (const issue of facts.ownerIssues)
        issues.push({
          field: issue.field,
          blocking: !facts.ownerValid,
          text: issue.text,
        });
      break;
  }

  return [
    ...issues.filter((issue) => issue.blocking),
    ...issues.filter((issue) => !issue.blocking),
  ];
}

/** Whether the person can continue past a step. */
export function isCreationStepComplete(
  key: CreationStepKey,
  facts: CreationFacts,
): boolean {
  if (key === "login") return facts.ownerValid;
  return !creationStepIssues(key, facts).some((issue) => issue.blocking);
}
