/**
 * The creation processes as data: one flow and five steps, and each process
 * names what it cannot change and which run it ends in. A frame mounts a
 * process; it never decides which steps exist.
 */
import type { MessageKey } from "#lib/i18n.js";
import { CREATION_STEP_KEYS, type CreationStepKey } from "./steps";

export type CreationRunKind = "found" | "join" | "extend" | "none";

/** What the Creation Screen follows after the run was accepted. */
export type CreationOperation = "stack" | "add-server" | "add-use-case";

export type CreationLayoutFlow = "add-server" | "add-use-case";

export interface CreationProcess {
  key:
    | "stack"
    | "place-on-server"
    | "add-server"
    | "add-server-found"
    | "join-on-server"
    | "add-use-case"
    | "homelab-settings";
  /** Steps stay visible but cannot be opened; the value is the reason's message key. */
  inactive: Partial<Record<CreationStepKey, MessageKey>>;
  run: CreationRunKind;
  operation: CreationOperation | null;
  /** The run needs at least one selected use case. */
  requireGoal: boolean;
  /** Access and users come from the deployment the run joins. */
  inheritsAccess: boolean;
  /** The owner already exists; nothing about the sign-in is asked or sent. */
  reusesOwner: boolean;
  /** A first run adopts the defaults of its deployment lane (hosted, self-hosted). */
  appliesLaneDefaults: boolean;
  /** The Server step asks which role the server takes in the deployment. */
  asksServerRole: boolean;
  /**
   * The Goals step asks the stack default of the setup depth (the creator's
   * setup autonomy, which Homelab writes into the new stack's bootstrap level).
   */
  asksSetupDepth: boolean;
  /** Separate platform selection follows Access once the kit and domain are known. */
  asksPlatformServices?: boolean;
  /** The Goals step asks where the homelab is managed (the dashboard surface). */
  asksDashboardSurface: boolean;
  /** Asks for the recommended distribution when a deployment is known. */
  layoutFlow?: CreationLayoutFlow;
  /** The steps in another order than the five steps' own. */
  order?: readonly CreationStepKey[];
  /**
   * The use case the person opened the creation from: the Goals step shows
   * only it, and the steps this process cannot change are left out instead
   * of shown as inactive.
   */
  focusGoal?: string;
}

const INHERITED = "wizard.step.inherited";
const EXISTING_OWNER = "wizard.step.existingOwner";
export const PROFILE_OWNER = "wizard.step.profileOwner";

const base = {
  inactive: {},
  operation: null,
  requireGoal: false,
  inheritsAccess: false,
  reusesOwner: false,
  appliesLaneDefaults: true,
  asksServerRole: false,
  asksSetupDepth: false,
  asksDashboardSurface: false,
} satisfies Partial<CreationProcess>;

export const CREATION_PROCESSES: Record<
  CreationProcess["key"],
  CreationProcess
> = {
  /** A new deployment on a new server. */
  stack: {
    ...base,
    key: "stack",
    run: "found",
    operation: "stack",
    asksSetupDepth: true,
    asksPlatformServices: true,
    asksDashboardSurface: true,
  },
  /** A new deployment on a server that is already enrolled. */
  "place-on-server": {
    ...base,
    key: "place-on-server",
    run: "found",
    operation: "stack",
    inactive: {
      server: INHERITED,
      access: INHERITED,
      users: INHERITED,
      login: EXISTING_OWNER,
    },
    inheritsAccess: true,
    reusesOwner: true,
    asksDashboardSurface: true,
  },
  /** One more server for an existing deployment. */
  "add-server": {
    ...base,
    key: "add-server",
    run: "join",
    operation: "add-server",
    inactive: {
      access: INHERITED,
      users: INHERITED,
      login: EXISTING_OWNER,
    },
    inheritsAccess: true,
    reusesOwner: true,
    appliesLaneDefaults: false,
    asksServerRole: true,
    layoutFlow: "add-server",
  },
  /** A new deployment started from the add-server page, same owner. */
  "add-server-found": {
    ...base,
    key: "add-server-found",
    run: "found",
    operation: "stack",
    inactive: { login: EXISTING_OWNER },
    asksPlatformServices: true,
    reusesOwner: true,
    appliesLaneDefaults: false,
    asksServerRole: true,
    asksDashboardSurface: true,
    layoutFlow: "add-server",
  },
  /**
   * A server that is already enrolled and connected joins an existing
   * deployment as a new node; the deployment then rolls the selection out.
   */
  "join-on-server": {
    ...base,
    key: "join-on-server",
    run: "join",
    operation: "add-use-case",
    inactive: {
      access: INHERITED,
      users: INHERITED,
      login: EXISTING_OWNER,
    },
    inheritsAccess: true,
    reusesOwner: true,
    appliesLaneDefaults: false,
  },
  /** More use cases on the servers of an existing deployment. */
  "add-use-case": {
    ...base,
    key: "add-use-case",
    run: "extend",
    operation: "add-use-case",
    inactive: {
      server: INHERITED,
      access: INHERITED,
      users: INHERITED,
      login: EXISTING_OWNER,
    },
    requireGoal: true,
    inheritsAccess: true,
    reusesOwner: true,
    appliesLaneDefaults: false,
    asksDashboardSurface: true,
    layoutFlow: "add-use-case",
  },
  /** Users and sign-in of a running homelab, through its identity runtime. */
  "homelab-settings": {
    ...base,
    key: "homelab-settings",
    run: "none",
    inactive: {
      goals: "wizard.settings.goalsElsewhere",
      server: "wizard.settings.serverElsewhere",
      access: "wizard.settings.accessUnsupported",
    },
    inheritsAccess: true,
    reusesOwner: true,
    appliesLaneDefaults: false,
  },
};

/**
 * The same process with its Server step open: the person chose one of their
 * existing servers on that step and may still change the choice there.
 */
export function withServerChoice(process: CreationProcess): CreationProcess {
  if (!process.inactive.server) return process;
  const { server: _server, ...inactive } = process.inactive;
  return { ...process, inactive };
}

const SERVER_FIRST: readonly CreationStepKey[] = [
  "server",
  "goals",
  "access",
  "users",
  "login",
];

/**
 * The same process for one use case opened from elsewhere (a use case on the
 * dashboard): where it runs comes first, then that use case alone. On a server
 * of the homelab it is a change of the homelab, so nothing else is asked.
 * A first stack keeps the full Goals selection and its normal step order.
 */
export function focusedOnUseCase(
  process: CreationProcess,
  goal: string,
): CreationProcess {
  if (process.key === "stack") return process;
  return { ...process, order: SERVER_FIRST, focusGoal: goal };
}

/** The steps of a process in its order, inactive ones included. */
export function creationStepOrder(
  process: Pick<CreationProcess, "order">,
): readonly CreationStepKey[] {
  return process.order ?? CREATION_STEP_KEYS;
}

/** The steps the stepper shows and numbers. */
export function creationShownSteps(
  process: Pick<CreationProcess, "order" | "inactive" | "focusGoal">,
): readonly CreationStepKey[] {
  const order = creationStepOrder(process);
  return process.focusGoal
    ? order.filter((key) => !process.inactive[key])
    : order;
}

/** What the first founding run already knows before its steps are asked. */
export interface FoundingAnswers {
  /**
   * The owner is bootstrapped from the signed-in, verified kombify profile:
   * the run still sends the owner options, nothing is asked for them.
   */
  profileOwner: boolean;
}

/**
 * Live founding sessions that have already opened the Login step: choosing
 * "Start with my kombify profile" while on Login keeps Login active so the
 * person stays on step 5 and can finish cleanly instead of jumping back to 4.
 */
const foundingLoginOpenSessions = new Set<symbol>();

export function setFoundingLoginOpen(token: symbol, open: boolean): void {
  if (open) foundingLoginOpenSessions.add(token);
  else foundingLoginOpenSessions.delete(token);
}

/**
 * The first founding run (process `stack`) without the steps it already has
 * an answer for: Login when the signed-in profile becomes the owner, visible
 * with its reason. Access is always asked here, never before (the first-run
 * setup does not ask it). Every other process, a founding session that already
 * opened Login, and a process that would be left without a step are unchanged.
 */
export function withFoundingAnswers(
  process: CreationProcess,
  answers: FoundingAnswers,
): CreationProcess {
  if (process.key !== "stack") return process;
  if (
    !answers.profileOwner ||
    process.inactive.login ||
    foundingLoginOpenSessions.size > 0
  )
    return process;
  const inactive = { ...process.inactive };
  inactive.login = PROFILE_OWNER;
  const next = { ...process, inactive };
  return creationStepOrder(next).some((key) => !inactive[key]) ? next : process;
}
