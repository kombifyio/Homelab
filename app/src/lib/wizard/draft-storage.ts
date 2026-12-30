/**
 * Wizard draft: the answers a person has entered and where they stand, kept by
 * Homelab per owner and creation process, so a creation started in one frame
 * (the Cloud popup, a sheet, one step alone) continues on the Homelab page
 * or on another device, on the same step with the same answers.
 *
 * The draft never holds a secret: passwords and values derived from a typed
 * secret are blanked before anything is written, the recovery passphrase
 * itself is not part of the config at all, and the server refuses any field
 * that still carries one. It ends when the creation is accepted, the person
 * chooses to leave, or it expires.
 */
import { isCreationAccountChanged } from "#lib/api/errors.js";
import {
  discardCreationDraft,
  getCreationDraft,
  putCreationDraft,
} from "#lib/api/creationDrafts.js";
import {
  CREATION_STEP_KEYS,
  type CreationStepKey,
} from "#lib/creation/core/steps.js";
import { draftSession } from "./draft-session.js";
import type { StackConfig } from "./types";

export interface WizardDraft {
  step: CreationStepKey;
  /** The furthest step reached; every step up to it opens directly. */
  furthest: CreationStepKey;
  config: StackConfig;
}

// The names Homelab refuses to keep with a value (pkg/controlplane
// creation_draft.go): the SSH password, the recovery passphrase hash and any
// use-case setting named like a secret.
const SECRET_NAME =
  /(password|passwd|passphrase|passphrasehash|secret|token|privatekey|apikey|authkey|preauthkey|credentials?|recoverymaterial|recoverycodes?|totp)$/;

function blankSecrets(value: unknown): void {
  if (Array.isArray(value)) {
    value.forEach(blankSecrets);
    return;
  }
  if (!isRecord(value)) return;
  for (const [name, child] of Object.entries(value)) {
    if (!SECRET_NAME.test(name.toLowerCase().replace(/[_.-]/g, ""))) {
      blankSecrets(child);
      continue;
    }
    // Flags and numbers carry no secret (requirePassword); anything else is
    // blanked the way Homelab would otherwise refuse it.
    if (typeof child === "string") value[name] = "";
    else if (typeof child === "object" && child !== null) value[name] = null;
  }
}

/** A deep copy of the config without anything that is or derives from a secret. */
export function withoutSecrets(config: StackConfig): StackConfig {
  const copy = JSON.parse(JSON.stringify(config)) as StackConfig;
  blankSecrets(copy);
  return copy;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/**
 * Lay a stored object over the current defaults so a field added after the
 * draft was written still has its default. Arrays and scalars of the draft win.
 */
export function mergeOverDefaults<T>(defaults: T, stored: unknown): T {
  if (!isRecord(defaults) || !isRecord(stored))
    return (stored ?? defaults) as T;
  const merged: Record<string, unknown> = { ...defaults };
  for (const [key, value] of Object.entries(stored)) {
    merged[key] =
      key in defaults ? mergeOverDefaults(defaults[key], value) : value;
  }
  return merged as T;
}

const stepOf = (value: unknown): CreationStepKey | undefined =>
  CREATION_STEP_KEYS.find((key) => key === value);
// The order is the process's own; a process may put another step first.
const position = (
  key: CreationStepKey,
  order: readonly CreationStepKey[] = CREATION_STEP_KEYS,
) => order.indexOf(key);

// One queue per draft: a write never overtakes an earlier one, and a discard
// waits for the writes before it, so nothing written earlier brings it back.
const queues = new Map<string, Promise<boolean>>();
const WRITE_TIMEOUT_MS = 15_000;

/**
 * Runs `work` after the writes before it and says whether it arrived. Nothing
 * is sent, or sent again after a renewed sign-in, once `session` has ended.
 */
function enqueue(
  key: string,
  session: AbortSignal,
  work: (signal: AbortSignal) => Promise<unknown>,
): Promise<boolean> {
  const next = (queues.get(key) ?? Promise.resolve(true)).then(async () => {
    if (session.aborted) return false;
    const request = new AbortController();
    const stop = () => request.abort();
    const timeout = setTimeout(stop, WRITE_TIMEOUT_MS);
    session.addEventListener("abort", stop);
    try {
      await work(request.signal);
      return !session.aborted && !request.signal.aborted;
    } catch {
      return false;
    } finally {
      clearTimeout(timeout);
      session.removeEventListener("abort", stop);
    }
  });
  queues.set(key, next);
  void next.then(() => {
    if (queues.get(key) === next) queues.delete(key);
  });
  return next;
}

/**
 * Keeps the draft and says whether Homelab has it. A failed write is not
 * shown: the wizard keeps working without a draft, and the next change writes
 * it again.
 */
export function saveWizardDraft(
  key: string,
  process: string,
  draft: WizardDraft,
  order?: readonly CreationStepKey[],
  session: AbortSignal = draftSession(),
): Promise<boolean> {
  const furthest =
    position(draft.furthest, order) > position(draft.step, order)
      ? draft.furthest
      : draft.step;
  const answers = withoutSecrets(draft.config) as unknown as Record<
    string,
    unknown
  >;
  return enqueue(key, session, (signal) =>
    putCreationDraft(
      key,
      { process, step: draft.step, furthest, answers },
      signal,
    ),
  );
}

export function draftReadFailure(cause: unknown, retry: () => void) {
  return {
    message: isCreationAccountChanged(cause)
      ? ("ui.homeAssistantMove.accountUnverified" as const)
      : ("wizard.goals.saved.unavailable" as const),
    retry,
  };
}

export type DraftReadFailure = ReturnType<typeof draftReadFailure>;

/** Only an explicitly empty slot permits starting a new draft. */
export async function loadWizardDraft(
  key: string,
  order?: readonly CreationStepKey[],
): Promise<WizardDraft | null> {
  await wizardDraftWritten(key);
  const stored = await getCreationDraft(key);
  if (stored === null) return null;
  if (!isRecord(stored.answers)) throw new Error("creation_draft_unreadable");
  const step = stepOf(stored.step) ?? "goals";
  const furthest = stepOf(stored.furthest);
  return {
    step,
    furthest:
      furthest && position(furthest, order) >= position(step, order)
        ? furthest
        : step,
    config: stored.answers as unknown as StackConfig,
  };
}

/** Resolves once every write already started for this draft is done. */
export async function wizardDraftWritten(key: string): Promise<void> {
  await queues.get(key);
}

/** Ends the draft once the writes before it are done. */
export async function clearWizardDraft(
  key: string,
  session: AbortSignal = draftSession(),
): Promise<void> {
  await enqueue(key, session, (signal) => discardCreationDraft(key, signal));
}
