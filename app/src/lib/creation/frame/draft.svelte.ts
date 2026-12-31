import { untrack } from "svelte";
import {
  applyPasskeyFirstOwnerLogin,
  applyWizardDeploymentLane,
  createDefaultConfig,
  selectedCanonicalUseCasesFromGoals,
  type CanonicalUseCaseGoalKey,
  type StackConfig,
} from "#lib/wizard/index.js";
import {
  clearWizardDraft,
  draftReadFailure,
  type DraftReadFailure,
  loadWizardDraft,
  mergeOverDefaults,
  saveWizardDraft,
  type WizardDraft,
} from "#lib/wizard/draft-storage.js";
import { draftSession } from "#lib/wizard/draft-session.js";
import { restoredCreationProfiles } from "#lib/wizard/creationTemplates.js";
import type { CreationContext } from "../context";
import {
  creationStepOrder,
  type CreationProcess,
  type CreationSession,
  type CreationSessionState,
  type CreationStepKey,
} from "../core/index";
import type { CreationFrameOptions } from "./options";

export interface DraftWrite {
  readonly key: string;
  readonly process: CreationProcess["key"];
  readonly session: AbortSignal | undefined;
  readonly revision: number;
  readonly result: Promise<boolean>;
}

interface DraftIdentity {
  readonly key: string;
  readonly process: CreationProcess["key"];
  readonly session: AbortSignal;
}

export interface DraftState {
  startStep: CreationStepKey;
  autoOpenedStep: CreationStepKey | null;
  keeping: boolean;
  pendingSave: ReturnType<typeof setTimeout> | undefined;
  forgotten: boolean;
  /** The sign-in these answers belong to; none before the person signed in. */
  session: AbortSignal | undefined;
  /** Advances on every queued edit, write attempt (including early exits), or forget. */
  revision: number;
  /** The last write of this frame and the identity and revision it belongs to. */
  written: DraftWrite | undefined;
  /** The restored server draft until this frame writes or forgets it. */
  restored: DraftIdentity | undefined;
  writtenStep: CreationStepKey | undefined;
  initialApplied: boolean;
  laneApplied: boolean;
}

export function createDraftState(): DraftState {
  return {
    startStep: "goals",
    autoOpenedStep: null,
    keeping: false,
    pendingSave: undefined,
    forgotten: false,
    session: undefined,
    revision: 0,
    written: undefined,
    restored: undefined,
    writtenStep: undefined,
    initialApplied: false,
    laneApplied: false,
  };
}

export interface DraftHost {
  readonly context: CreationContext;
  readonly options: CreationFrameOptions;
  readonly session: CreationSession;
  readonly config: StackConfig;
  setConfig(config: StackConfig): void;
  readonly nav: CreationSessionState;
  readonly process: CreationProcess;
  readonly userEdited: boolean;
  readonly interacted?: boolean;
  readonly draftLoading: boolean;
  setDraftLoading(value: boolean): void;
  setDraftReadError(value: DraftReadFailure | null): void;
  setDraftRestored(value: boolean): void;
  readonly draft: DraftState;
  initialConfig(restored?: StackConfig, stored?: StackConfig): StackConfig;
  writeDraft(config?: StackConfig): Promise<boolean>;
  forgetDraft(): void;
  getAvailableGoals(): readonly CanonicalUseCaseGoalKey[];
}

export function cloneConfig(value?: StackConfig): StackConfig | null {
  if (!value) return null;
  return JSON.parse(JSON.stringify(value)) as StackConfig;
}

export function initialConfigValue(
  restored?: StackConfig,
  stored?: StackConfig,
): StackConfig {
  if (restored) {
    const value = mergeOverDefaults(createDefaultConfig(), restored);
    value.creationProfiles = restoredCreationProfiles(value.creationProfiles);
    applyPasskeyFirstOwnerLogin(value);
    return value;
  }
  const copy = cloneConfig(stored);
  if (copy) {
    applyPasskeyFirstOwnerLogin(copy);
    return copy;
  }
  const value = createDefaultConfig();
  if (value.goals) value.goals.files = true;
  return value;
}

/**
 * Ends the draft together with a save still pending from the last change:
 * the wizard stays on screen while the next page loads, and that save would
 * otherwise write the answers back for the next creation in this tab.
 */
export function forgetDraftValue(host: DraftHost): void {
  const session = draftOwner(host);
  host.draft.forgotten = true;
  host.draft.revision += 1;
  host.draft.written = undefined;
  host.draft.restored = undefined;
  clearTimeout(host.draft.pendingSave);
  host.draft.pendingSave = undefined;
  const key = host.options.draftKey;
  if (key && session) void clearWizardDraft(key, session);
}

/**
 * Another sign-in on the same page never writes or ends this frame's draft,
 * and without one nobody does.
 */
function draftOwner(host: DraftHost): AbortSignal | undefined {
  if (!host.context.auth.isAuthenticated) return undefined;
  const active = draftSession();
  host.draft.session ??= active;
  if (host.draft.session.aborted || host.draft.session !== active)
    return undefined;
  return host.draft.session;
}

function currentDraftIdentity(host: DraftHost): DraftIdentity | undefined {
  const { draftKey, isDeploying } = host.options;
  if (!draftKey || isDeploying || host.draft.forgotten) return undefined;
  const session = draftOwner(host);
  if (!session) return undefined;
  return {
    key: draftKey,
    process: host.process.key,
    session,
  };
}

function matchesCurrentDraft(host: DraftHost, write: DraftWrite): boolean {
  const identity = currentDraftIdentity(host);
  return (
    identity !== undefined &&
    host.draft.pendingSave === undefined &&
    host.draft.written === write &&
    write.revision === host.draft.revision &&
    write.key === identity.key &&
    write.process === identity.process &&
    write.session === identity.session
  );
}

async function awaitWriteForCurrentDraft(
  host: DraftHost,
  write: DraftWrite,
): Promise<boolean> {
  if (!matchesCurrentDraft(host, write)) return false;
  return (await write.result) && matchesCurrentDraft(host, write);
}

async function writeCurrentDraft(host: DraftHost): Promise<boolean> {
  if (host.draft.pendingSave !== undefined) {
    clearTimeout(host.draft.pendingSave);
    host.draft.pendingSave = undefined;
  }
  const previous = host.draft.written;
  const previousRevision = host.draft.revision;
  const result = host.writeDraft();
  const write = host.draft.written;
  const ok = await result;
  if (!ok) return false;
  if (write && (write !== previous || write.revision !== previousRevision)) {
    return matchesCurrentDraft(host, write);
  }
  return (
    currentDraftIdentity(host) !== undefined &&
    host.draft.pendingSave === undefined &&
    host.draft.revision === previousRevision
  );
}

/** Flush a pending change before leaving. A draft read from this
 * account is already stored. Opening it does not count as an edit. */
export async function flushDraftValue(host: DraftHost): Promise<boolean> {
  const { written, restored, pendingSave } = host.draft;
  if (pendingSave === undefined) {
    if (written) {
      if (await awaitWriteForCurrentDraft(host, written)) return true;
    } else {
      const current = currentDraftIdentity(host);
      if (
        !restored ||
        !current ||
        host.draftLoading ||
        restored.key !== current.key ||
        restored.session !== current.session
      )
        return false;
      if (
        !host.userEdited &&
        (!host.draft.keeping ||
          host.nav.current === host.draft.writtenStep ||
          host.nav.current === host.draft.autoOpenedStep)
      )
        return restored.process === current.process;
    }
  }
  if (!currentDraftIdentity(host) || host.draftLoading) return false;
  if (await writeCurrentDraft(host)) return true;
  // A failed previous write has now had its one retry.
  if (written && pendingSave === undefined) return false;
  if (!currentDraftIdentity(host) || host.draftLoading) return false;
  return writeCurrentDraft(host);
}

export function writeDraftValue(
  host: DraftHost,
  config?: StackConfig,
): Promise<boolean> {
  const revision = ++host.draft.revision;
  host.draft.restored = undefined;
  const identity = currentDraftIdentity(host);
  if (!identity) {
    const result = Promise.resolve(false);
    host.draft.written = {
      key: host.options.draftKey ?? "",
      process: host.process.key,
      session: undefined,
      revision,
      result,
    };
    return result;
  }
  const snapshot = config ?? ($state.snapshot(host.config) as StackConfig);
  const draft: WizardDraft = {
    step: host.nav.current,
    furthest: host.nav.furthest,
    config: snapshot,
  };
  host.draft.writtenStep = draft.step;
  const result = saveWizardDraft(
    identity.key,
    identity.process,
    draft,
    creationStepOrder(host.process),
    identity.session,
  );
  host.draft.written = {
    key: identity.key,
    process: identity.process,
    session: identity.session,
    revision,
    result,
  };
  return result;
}

/**
 * Reads the draft another frame or device left for this process. It applies
 * only while the person has not started here; otherwise their own answers
 * win and overwrite it with the next change. A link that asks for a use case
 * the draft does not hold starts over: it names a new creation, not this one.
 */
export function restoreDraft(host: DraftHost): void {
  let started = false;
  $effect(() => {
    const key = host.options.draftKey;
    if (started) return;
    if (!key) {
      if (host.options.homelab?.loading) return;
      started = true;
      startOnFirstStep(host);
      openManagedReturnStep(host);
      host.setDraftLoading(false);
      return;
    }
    const { isAuthenticated, modeDetected } = host.context.auth;
    if (!isAuthenticated) {
      // Without a session there is no owner to keep a draft for.
      if (modeDetected) host.setDraftLoading(false);
      return;
    }
    // The server choice decides the process and so which kept steps exist:
    // the draft waits until the person's servers were read and one chosen.
    if (host.options.homelab?.loading) return;
    started = true;
    const session = untrack(() => draftOwner(host));
    startOnFirstStep(host);
    const read = () => {
      host.setDraftReadError(null);
      host.setDraftLoading(true);
      const current = () =>
        session &&
        !session.aborted &&
        session === draftSession() &&
        key === host.options.draftKey &&
        host.context.auth.isAuthenticated;
      void loadWizardDraft(key, creationStepOrder(host.process)).then(
        (draft) => {
          if (!current()) return;
          if (
            draft &&
            session &&
            !host.userEdited &&
            host.nav.current === host.draft.startStep &&
            linkFitsDraftValue(host, draft)
          )
            applyDraft(host, draft, key, session);
          else openManagedReturnStep(host);
          host.setDraftLoading(false);
        },
        (cause) => {
          // Keep navigation and autosave paused. Only a fresh read may resume them.
          if (current()) host.setDraftReadError(draftReadFailure(cause, read));
        },
      );
    };
    read();
  });
}

/**
 * Until the person's servers were read, the process is the first setup, which
 * starts on Goals. One use case for a server of the homelab starts on the
 * Server step instead. A person who began before signing in keeps their step.
 */
export function startOnFirstStep(host: DraftHost): void {
  untrack(() => {
    host.session.setProcess(host.process);
    const first = host.session.activeSteps()[0];
    if (!first || first === host.draft.startStep || host.userEdited) return;
    const { current } = host.nav;
    if (current !== host.draft.startStep && current !== first) return;
    host.draft.startStep = first;
    host.session.restart();
  });
}

export function openManagedReturnStep(host: DraftHost): void {
  if (
    !host.context.managedPlan?.returned ||
    host.userEdited ||
    host.nav.current !== host.draft.startStep
  )
    return;
  const active = host.session.activeSteps();
  if (active.includes("server")) {
    host.draft.autoOpenedStep = "server";
    host.session.open("server");
  }
}

function linkFitsDraftValue(host: DraftHost, draft: WizardDraft): boolean {
  const kept = new Set(selectedCanonicalUseCasesFromGoals(draft.config.goals));
  const linked = untrack(() => host.options.initialConfig)?.goals;
  const requested = selectedCanonicalUseCasesFromGoals(linked);
  // A previous draft must not add unrelated services to a paid return.
  if (host.context.managedPlan?.returned && requested.length !== kept.size)
    return false;
  return requested.every((goal) => kept.has(goal));
}

function applyDraft(
  host: DraftHost,
  draft: WizardDraft,
  key: string,
  session: AbortSignal,
): void {
  host.setConfig(host.initialConfig(draft.config));
  host.draft.initialApplied = true;
  host.draft.laneApplied = true;
  const active = host.session.activeSteps();
  // A frame without the kept step (one step alone) only writes once the
  // person changes something, so opening it never moves the draft back.
  const hasStep = active.includes(draft.step);
  host.draft.keeping = hasStep;
  if (active.includes(draft.furthest)) host.session.open(draft.furthest);
  if (host.context.managedPlan?.returned) {
    if (active.includes("server")) {
      host.draft.autoOpenedStep = "server";
      host.session.open("server");
    }
  } else if (hasStep) host.session.open(draft.step);
  host.draft.writtenStep = hasStep ? draft.step : undefined;
  host.draft.restored = { key, process: host.process.key, session };
  host.setDraftRestored(true);
}

export function keepDraft(host: DraftHost, onEdit: () => void): void {
  // Manual navigation away from the automatically opened managed-return step
  // ends automatic-step suppression so returning there later counts as work.
  $effect(() => {
    const step = host.nav.current;
    if (
      host.draft.autoOpenedStep !== null &&
      step !== host.draft.autoOpenedStep
    ) {
      host.draft.autoOpenedStep = null;
    }
  });

  // Keep the non-secret answers while the person works. Nothing is written
  // before the kept draft was read, so opening a frame never replaces it.
  $effect(() => {
    const { draftKey, isDeploying } = host.options;
    if (!draftKey || isDeploying || host.draftLoading) return;
    const answers = $state.snapshot(host.config) as StackConfig;
    onEdit();
    const step = host.nav.current;
    if (
      !host.userEdited &&
      (step === host.draft.startStep || step === host.draft.autoOpenedStep) &&
      !host.draft.keeping
    )
      return;
    if (
      !host.userEdited &&
      !host.interacted &&
      host.draft.restored !== undefined &&
      (step === host.draft.writtenStep || step === host.draft.autoOpenedStep)
    )
      return;
    host.draft.keeping = true;
    untrack(() => {
      // A step change is kept at once, so another frame or a reload right
      // after it opens the same step; typed answers follow after a pause.
      if (step !== host.draft.writtenStep) {
        host.draft.pendingSave = undefined;
        void host.writeDraft(answers);
        return;
      }
      host.draft.revision += 1;
      const timer = setTimeout(() => {
        host.draft.pendingSave = undefined;
        void host.writeDraft(answers);
      }, 600);
      host.draft.pendingSave = timer;
    });
    return () => clearTimeout(host.draft.pendingSave);
  });

  // Leaving the frame keeps a change still waiting for its pause.
  $effect(() => () => {
    if (host.draft.pendingSave !== undefined) void host.writeDraft();
  });

  // An accepted submission ends the draft; a failed one keeps it.
  $effect(() => () => {
    if (untrack(() => host.options.isDeploying)) host.forgetDraft();
  });
}

export function adoptLateInitialConfig(host: DraftHost): void {
  $effect(() => {
    const initial = host.options.initialConfig;
    if (!initial || host.draft.initialApplied) return;
    host.draft.initialApplied = true;
    host.setConfig(cloneConfig(initial) ?? createDefaultConfig());
    applyPasskeyFirstOwnerLogin(host.config);
  });
}

export function applyLaneDefaults(host: DraftHost): void {
  $effect(() => {
    if (
      host.draft.laneApplied ||
      !host.process.appliesLaneDefaults ||
      !host.context.auth.modeDetected
    )
      return;
    applyWizardDeploymentLane(host.config, host.context.auth.lane);
    host.draft.laneApplied = true;
  });
}

export function followEverythingGoal(host: DraftHost): void {
  $effect(() => {
    const goals = host.config.goals;
    if (!goals) return;
    // Catalog loading or a temporarily unavailable release must not erase
    // saved wishes. Runtime admission still validates every submitted goal.
    const available = host.getAvailableGoals();
    const allSelected =
      available.length > 0 && available.every((goal) => goals[goal]);
    if (goals.everything !== allSelected) goals.everything = allSelected;
  });
}

export interface DraftFrameLike {
  readonly context: CreationContext;
  readonly options: CreationFrameOptions;
  readonly session: CreationSession;
  config: StackConfig;
  readonly nav: CreationSessionState;
  readonly process: CreationProcess;
  readonly userEdited: boolean;
  readonly interacted?: boolean;
  draftLoading: boolean;
  draftReadError: DraftReadFailure | null;
  draftRestored: boolean;
  forgetDraft(): void;
}

export function createDraftHost(
  frame: DraftFrameLike,
  draft: DraftState,
  writeDraft: (config?: StackConfig) => Promise<boolean>,
  getAvailableGoals: () => readonly CanonicalUseCaseGoalKey[],
): DraftHost {
  return {
    context: frame.context,
    options: frame.options,
    session: frame.session,
    get config() {
      return frame.config;
    },
    setConfig: (config) => {
      frame.config = config;
    },
    get nav() {
      return frame.nav;
    },
    get process() {
      return frame.process;
    },
    get userEdited() {
      return frame.userEdited;
    },
    get interacted() {
      return frame.interacted ?? false;
    },
    get draftLoading() {
      return frame.draftLoading;
    },
    setDraftLoading: (value) => {
      frame.draftLoading = value;
    },
    setDraftReadError: (value) => {
      frame.draftReadError = value;
    },
    setDraftRestored: (value) => {
      frame.draftRestored = value;
    },
    draft,
    initialConfig: (restored, stored) => initialConfigValue(restored, stored),
    writeDraft,
    forgetDraft: () => frame.forgetDraft(),
    getAvailableGoals,
  };
}
