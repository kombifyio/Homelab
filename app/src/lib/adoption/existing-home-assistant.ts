/**
 * Where a person stands with a Home Assistant they already run: the
 * installation they chose and the points they decided, kept by Homelab for
 * their account and household so sign-in, creation or another device continues
 * it. It is a memory, never a permission: a decision counts only for the draft
 * it was made on, and taking over still needs the person's approval.
 */
import { creationReadPath } from "#lib/auth/account-change.svelte.js";
import { isSessionRenewalPending } from "#lib/auth/session-renewal.svelte.js";
import { draftSession } from "#lib/wizard/draft-session.js";
import { fetchApi } from "#lib/api/client.js";
import { parseApiError } from "#lib/api/errors.js";
import {
  discardCreationDraft,
  getCreationDraft,
  putCreationDraft,
} from "#lib/api/creationDrafts.js";
import type {
  DetectedAppSource,
  DetectedExistingApp,
} from "#lib/api/unifier.js";
import type { HomeAssistantMove } from "#lib/adoption/home-assistant-move.js";
import { configureUseCasesHref } from "#lib/server-links.js";

export interface ExistingInstallation extends DetectedExistingApp {
  server_name: string;
  kit_deployment_id?: string;
  /** What the person can do next; none of them promises an adoption. */
  next_step: "review" | "finish_homelab" | "create_homelab";
}

export interface ExistingInstallations {
  items: ExistingInstallation[];
  servers: number;
  connected_servers: number;
  /** Own servers whose search is evidence: current and complete. */
  searched_servers: number;
  /** "unavailable" says nothing about whether a move exists. */
  moves_state?: "read" | "unavailable";
  moves?: HomeAssistantMove[];
}

export type ExistingSearchState =
  "no_server" | "found" | "none" | "not_connected" | "unfinished";

/** Only a complete search of every own server says that there is none. */
export function searchComplete(list: ExistingInstallations): boolean {
  return list.searched_servers === list.servers;
}

export function existingSearchState(
  list: ExistingInstallations,
): ExistingSearchState {
  if (list.servers === 0) return "no_server";
  if (list.items.length > 0) return "found";
  if (searchComplete(list)) return "none";
  return list.connected_servers === 0 ? "not_connected" : "unfinished";
}

export async function listExistingHomeAssistant(): Promise<ExistingInstallations> {
  return (
    await fetchApi<ExistingInstallations>(
      await creationReadPath("/api/v1/existing-home-assistant"),
    )
  ).data;
}

type MarkableInstallation = DetectedExistingApp & { server_name?: string };

const SAFE_HEX_ID = /^[0-9a-f]{12,}$/i;
const SAFE_SERVER_ID = /^[a-z0-9][a-z0-9._-]*$/i;

function safeContainerPart(
  entry: DetectedExistingApp,
  mode: "short" | "medium" | "ends",
): string {
  const id = (entry.container_id ?? "").trim();
  if (!SAFE_HEX_ID.test(id)) return "";
  if (mode === "short") return id.slice(0, 12);
  if (mode === "medium") return id.slice(0, 16);
  return id.length > 16 ? `${id.slice(0, 8)}…${id.slice(-6)}` : id.slice(0, 16);
}

function safeServerSuffix(entry: DetectedExistingApp, length: number): string {
  const id = (entry.source.server_id ?? "").trim();
  if (!SAFE_SERVER_ID.test(id)) return "";
  return id.slice(Math.max(0, id.length - length));
}

function formatPorts(entry: DetectedExistingApp): string {
  return entry.ports?.length
    ? [...entry.ports]
        .sort((a, b) => a - b)
        .map((port) => `:${port}`)
        .join(", ")
    : "";
}

/**
 * What tells an installation from the others with the same visible server name
 * (or on the same server): progressively adds safe, bounded parts (name, short
 * server suffix when server IDs differ, compose project, runtime, version,
 * ports, bounded container id, and finally a positional suffix) until unique.
 * Never exposes raw `source.ref`, post-adoption evidence, or full 64-char IDs.
 * Null when already unique.
 */
export function installationMark(
  item: MarkableInstallation,
  all: readonly MarkableInstallation[],
): string | null {
  const { ref, server_id } = item.source;
  const serverKey = (entry: MarkableInstallation) =>
    (entry.server_name ?? "").trim().toLowerCase();
  const myServerKey = serverKey(item);
  const sameEntry = (other: MarkableInstallation) =>
    other === item ||
    (other.source.server_id === server_id &&
      other.service_id === item.service_id &&
      other.source.ref === ref &&
      (other.compose_project ?? "") === (item.compose_project ?? "") &&
      (other.container_id ?? "") === (item.container_id ?? ""));
  const peers = all.filter(
    (other) =>
      other.app_id === item.app_id &&
      (other.source.server_id === server_id ||
        serverKey(other) === myServerKey),
  );
  const others = peers.filter((other) => !sameEntry(other));
  if (others.length === 0) return null;

  type Step = {
    family: string;
    read: (entry: MarkableInstallation) => string;
  };
  const steps: Step[] = [
    { family: "name", read: (entry) => (entry.source.name ?? "").trim() },
  ];
  if (others.some((other) => other.source.server_id !== server_id)) {
    steps.push(
      { family: "server", read: (entry) => safeServerSuffix(entry, 6) },
      { family: "server", read: (entry) => safeServerSuffix(entry, 10) },
    );
  }
  steps.push(
    { family: "project", read: (entry) => (entry.compose_project ?? "").trim() },
    { family: "platform", read: (entry) => (entry.source.platform ?? "").trim() },
    { family: "version", read: (entry) => (entry.source.version ?? "").trim() },
    { family: "ports", read: formatPorts },
    { family: "container", read: (entry) => safeContainerPart(entry, "short") },
    { family: "container", read: (entry) => safeContainerPart(entry, "medium") },
    { family: "container", read: (entry) => safeContainerPart(entry, "ends") },
  );

  const selected: Step[] = [];
  const labelOf = (entry: MarkableInstallation) => {
    const parts: string[] = [];
    for (const step of selected) {
      const value = step.read(entry);
      if (value && !parts.includes(value)) parts.push(value);
    }
    return parts.join(" · ");
  };
  const colliding = () => {
    const mine = labelOf(item);
    return others.filter((other) => !mine || labelOf(other) === mine);
  };

  for (let i = 0; i < steps.length; i++) {
    const same = colliding();
    if (same.length === 0) break;
    const step = steps[i];
    if (!step) continue;
    const mine = step.read(item);
    const separates = same.some((other) => step.read(other) !== mine);
    if (i === 0 ? Boolean(mine) : separates || (!labelOf(item) && Boolean(mine))) {
      const existing = selected.findIndex((entry) => entry.family === step.family);
      if (existing >= 0) selected[existing] = step;
      else selected.push(step);
    }
  }

  const label = labelOf(item);
  if (colliding().length > 0) {
    const group = peers.filter((entry) => labelOf(entry) === label);
    const position = group.findIndex((entry) => sameEntry(entry)) + 1;
    if (group.length > 1 && position > 0) {
      return label ? `${label} · #${position}` : `#${position}`;
    }
  }
  return label || null;
}

/** Where the person came from, so the page leads back to exactly there. */
export type ExistingHomeAssistantContext =
  | { from: "creation"; at?: string }
  /** Adding use cases to a running homelab; its draft keeps the answers. */
  | { from: "add"; stack: string; at?: string }
  | { from: "configure"; stack: string; workload?: string };

const CREATION_PATH = "/stacks/new";
/** Every page that creates or extends a homelab; each keeps its own draft. */
const CREATION_PAGES =
  /^\/(?:stacks\/new|use-cases\/new|stacks\/[^/]+\/(?:use-cases|servers)\/new)$/;
/** The query parameter the open page keeps the answer or the search in. */
export const ANSWER_PARAM = "home-assistant";
/** What tells one creation from another in its address, with the open step. */
const CREATION_PARAMS = [
  "server",
  "target",
  "join",
  "step",
  "use-case",
  "goals",
  "managed_goals",
  "builder-plan",
  "builder-session",
  "blueprint-handoff",
  "blueprint-name",
  ANSWER_PARAM,
];

interface PageAddress {
  readonly pathname: string;
  readonly searchParams: Pick<URLSearchParams, "get">;
}

const addressOf = (path: string, query: URLSearchParams) =>
  query.size > 0 ? `${path}?${query}` : path;

/** The creation page and what names its draft; null on any other page. */
function creationPlace(url: PageAddress) {
  if (!CREATION_PAGES.test(url.pathname)) return null;
  const query = new URLSearchParams();
  for (const key of CREATION_PARAMS) {
    const value = url.searchParams.get(key);
    if (value) query.set(key, value);
  }
  return { path: url.pathname, query };
}

/** Creation as the origin; `at` is its page, so the same draft opens again. */
export function creationOrigin(
  stack: string | undefined,
  url: PageAddress,
): ExistingHomeAssistantContext {
  const place = creationPlace(url);
  return {
    ...(stack ? { from: "add", stack } : { from: "creation" }),
    ...(place ? { at: addressOf(place.path, place.query) } : {}),
  };
}

/** The answer to "Do you already run Home Assistant?"; "" until one is given. */
export type ExistingHomeAssistantAnswer = "new" | "existing" | "search" | "";

export function parseExistingAnswer(
  value: string | null,
): ExistingHomeAssistantAnswer {
  return value === "new" || value === "existing" || value === "search"
    ? value
    : "";
}

/** The entry both later configuration and creation link to. */
export function existingHomeAssistantHref(
  options: {
    installation?: string;
    /** Disambiguates installations that carry the same ref on different servers. */
    server?: string;
    from?: ExistingHomeAssistantContext["from"];
    stack?: string;
    workload?: string;
    at?: string;
    /** "search" while the person is still looking on their servers. */
    answer?: ExistingHomeAssistantAnswer;
  } = {},
): string {
  const query = new URLSearchParams();
  let at = options.at;
  if (
    at &&
    options.answer &&
    (options.from === "creation" || options.from === "add")
  ) {
    const place = placeOf(at);
    if (place) {
      if (options.answer === "search" || options.answer === "existing")
        place.query.set(ANSWER_PARAM, options.answer);
      else place.query.delete(ANSWER_PARAM);
      at = addressOf(place.path, place.query);
    }
  }
  const values = { ...options, at };
  for (const key of [
    "installation",
    "server",
    "from",
    "stack",
    "workload",
    "at",
  ] as const) {
    const value = values[key];
    if (value) query.set(key, value);
  }
  if (options.answer === "search" && options.from === "configure")
    query.set(ANSWER_PARAM, "search");
  else if (
    !at &&
    (options.from === "creation" || options.from === "add") &&
    (options.answer === "search" || options.answer === "existing")
  )
    query.set(ANSWER_PARAM, options.answer);
  const search = query.toString();
  return `/services/existing${search ? `?${search}` : ""}`;
}

export const SMART_HOME = "smart-home";

/** Adding Smart Home to a running homelab; a kept draft with it continues. */
export function addSmartHomeHref(stack: string): string {
  return `/stacks/${encodeURIComponent(stack)}/use-cases/new?goals=${SMART_HOME}`;
}

/** The homelab a review is for; "" when the address names none. */
export function existingHomeAssistantStack(
  query: Pick<URLSearchParams, "get">,
): string {
  const from = query.get("from");
  return from === "configure" || from === "add"
    ? (query.get("stack") ?? "").trim()
    : "";
}

/** Stands for this app while an address from a link is read. */
const APP_ORIGIN = "https://homelab.invalid";

/** One creation page of this app, or null for anything else. */
function placeOf(at: string) {
  // The URL parser drops tabs and line breaks, so "/<tab>/host" would name
  // another host: an address with any control character is none of this app.
  if (
    !/^\/(?![/\\])/.test(at) ||
    [...at].some((char) => char < " " || char === "\u007f")
  )
    return null;
  try {
    const url = new URL(at, APP_ORIGIN);
    return url.origin === APP_ORIGIN ? creationPlace(url) : null;
  } catch {
    return null;
  }
}

/** The creation the address names; null without one of this app. */
function keptPlace(query: Pick<URLSearchParams, "get">) {
  const from = query.get("from");
  if (from !== "creation" && from !== "add") return null;
  return placeOf(query.get("at") ?? "");
}

/**
 * Creating a homelab on the installation's server, in the same creation. A
 * page that belongs to one homelab cannot found another.
 */
export function installationCreationHref(
  query: Pick<URLSearchParams, "get">,
  serverId: string,
): string {
  const kept = keptPlace(query);
  const place =
    kept && (kept.path === CREATION_PATH || kept.path === "/use-cases/new")
      ? kept
      : { path: CREATION_PATH, query: new URLSearchParams() };
  if (place.path === "/use-cases/new" && place.query.has("server")) {
    if (serverId) place.query.set("server", serverId);
    else place.query.delete("server");
  } else {
    place.query.delete("server");
  }
  place.query.set("target", `server:${serverId}`);
  place.query.delete("join");
  // The person found the one they were looking for.
  place.query.delete(ANSWER_PARAM);
  return addressOf(place.path, place.query);
}

/** One creation, whichever step or answer is open in it. */
function draftAddress(place: ReturnType<typeof creationPlace>): string | null {
  if (!place) return null;
  const query = new URLSearchParams(place.query);
  query.delete("step");
  query.delete(ANSWER_PARAM);
  return addressOf(place.path, query);
}

/**
 * Whether a link only looks at an installation and leads back to the creation
 * that is open now. The link has to name that creation itself: the general way
 * back would open another draft on the same page.
 */
export function returnsToPage(link: URL, current: PageAddress): boolean {
  if (link.pathname !== "/services/existing") return false;
  const kept = draftAddress(keptPlace(link.searchParams));
  return kept !== null && kept === draftAddress(creationPlace(current));
}

/** The way back; anything the address does not name exactly leads to the services. */
export function existingHomeAssistantReturnHref(
  query: Pick<URLSearchParams, "get">,
): string {
  const from = query.get("from");
  const answer = parseExistingAnswer(query.get(ANSWER_PARAM));
  const returnAnswer =
    answer === "search" || answer === "existing" ? answer : "";
  const place = keptPlace(query);
  if (place) {
    if (returnAnswer) place.query.set(ANSWER_PARAM, returnAnswer);
    return addressOf(place.path, place.query);
  }
  if (from === "creation")
    return returnAnswer
      ? `${CREATION_PATH}?${ANSWER_PARAM}=${returnAnswer}`
      : CREATION_PATH;
  const stack = query.get("stack")?.trim();
  if (!stack) return "/services";
  if (from === "add") {
    const target = addSmartHomeHref(stack);
    return returnAnswer ? `${target}&${ANSWER_PARAM}=${returnAnswer}` : target;
  }
  if (from !== "configure") return "/services";
  const back = new URLSearchParams();
  const workload = query.get("workload");
  if (workload) back.set("workload", workload);
  // Looking around is no answer: the way back leads to the same search.
  back.set(ANSWER_PARAM, returnAnswer === "search" ? "search" : "existing");
  return `${configureUseCasesHref(stack)}?${back}`;
}

export interface KeptInstallation {
  ref: string;
  server_id: string;
  binding: string;
  /** The entry its decisions are kept under, also once it is no longer found. */
  service_id: string;
}

/** Decisions on one read configuration; `digest` names the draft they hold for. */
export interface KeptReview {
  service_id: string;
  plan_id: string;
  digest: string;
  choices: Record<string, string>;
}

export interface KeptAdoption {
  installation: KeptInstallation | null;
  reviews: KeptReview[];
}

const KEY = "adopt-existing";
const MAX_REVIEWS = 20;

const record = (value: unknown): Record<string, unknown> =>
  value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {};
const text = (value: unknown) => (typeof value === "string" ? value : "");

/** Reads what is kept; anything malformed counts as not kept. */
export function parseKeptAdoption(answers: unknown): KeptAdoption {
  const kept = record(answers);
  const chosen = record(kept.installation);
  const reviews = Array.isArray(kept.reviews) ? kept.reviews : [];
  return {
    installation:
      text(chosen.ref) && text(chosen.server_id)
        ? {
            ref: text(chosen.ref),
            server_id: text(chosen.server_id),
            binding: text(chosen.binding),
            service_id: text(chosen.service_id),
          }
        : null,
    reviews: reviews.map(record).flatMap((review) =>
      text(review.service_id) && text(review.plan_id)
        ? [
            {
              service_id: text(review.service_id),
              plan_id: text(review.plan_id),
              digest: text(review.digest),
              choices: Object.fromEntries(
                Object.entries(record(review.choices)).filter(
                  (entry): entry is [string, string] =>
                    typeof entry[1] === "string",
                ),
              ),
            },
          ]
        : [],
    ),
  };
}

export async function loadKeptAdoption(): Promise<KeptAdoption> {
  await writes.catch(() => undefined);
  return parseKeptAdoption((await getCreationDraft(KEY))?.answers);
}

// A different review must be read again before showing any decision.
export class ReviewChanged extends Error {}

export function reviewChanged(cause: unknown): boolean {
  if (cause instanceof ReviewChanged) return true;
  const { status, details } = parseApiError(cause);
  return (
    status === 409 &&
    (details as { reason_code?: unknown } | null)?.reason_code ===
      "creation_draft_changed"
  );
}

// The selected installation itself changed or was discarded; this dialog's
// `selected` prop is stale and must resolve back to a refreshed list.
export class InstallationChanged extends ReviewChanged {}

const uncertainWrites = new WeakSet<object>();

/** True when a write attempt itself failed ambiguously (timeout, network drop,
 * or 5xx) and may have committed on the server before returning an error. */
export function isUncertainWrite(cause: unknown): boolean {
  return (
    typeof cause === "object" && cause !== null && uncertainWrites.has(cause)
  );
}

// One write after the other, each on what is stored then: a decision about one
// installation never drops what was decided about another.
let writes: Promise<unknown> = Promise.resolve();
type Change = (kept: KeptAdoption) => KeptAdoption;

function change(next: Change, recheckReview = false): Promise<void> {
  const session = draftSession();
  const work = writes
    .catch(() => undefined)
    .then(async () => {
      for (let attempt = 0; ; attempt++) {
        session.throwIfAborted();
        const stored = await getCreationDraft(KEY);
        session.throwIfAborted();
        const current = parseKeptAdoption(stored?.answers);
        const kept = next(current);
        if (kept === current) return;
        // An intervening discard must never be undone by an automatic retry.
        if (attempt && !stored)
          throw new ReviewChanged("The shared draft was discarded");
        try {
          const signal = AbortSignal.any([
            session,
            AbortSignal.timeout(10_000),
          ]);
          if (kept.installation || kept.reviews.length > 0)
            await putCreationDraft(
              KEY,
              {
                expected_updated_at: stored?.updated_at ?? "",
                process: "add-use-case",
                step: "server",
                furthest: "server",
                answers: { ...kept },
              },
              signal,
            );
          else if (stored)
            await discardCreationDraft(KEY, signal, stored.updated_at);
          return;
        } catch (cause) {
          const { status, details } = parseApiError(cause);
          // Only changes to a specific plan can be checked again against the
          // new document. Never replay a switch of the chosen installation.
          if (
            recheckReview &&
            attempt < 2 &&
            status === 409 &&
            (details as { reason_code?: unknown } | null)?.reason_code ===
              "creation_draft_changed"
          )
            continue;
          if (
            typeof cause === "object" &&
            cause !== null &&
            !isSessionRenewalPending(cause) &&
            (status === 0 || status >= 500)
          )
            uncertainWrites.add(cause);
          throw cause;
        }
      }
    });
  writes = work;
  return work;
}

/** A choice belongs to the exact installation the page displayed. */
export function checkInstallation(
  current: KeptInstallation | null,
  expected: KeptInstallation | null,
): void {
  if (
    current?.ref !== expected?.ref ||
    current?.server_id !== expected?.server_id ||
    current?.service_id !== expected?.service_id ||
    current?.binding !== expected?.binding
  )
    throw new InstallationChanged("The selected installation changed");
}

export async function keepInstallation(
  service_id: string,
  source: DetectedAppSource,
  previous: KeptInstallation | null,
): Promise<KeptInstallation> {
  const installation = {
    ref: source.ref,
    server_id: source.server_id,
    binding: source.binding ?? "",
    service_id,
  };
  await change((kept) => {
    checkInstallation(kept.installation, previous);
    return { ...kept, installation };
  });
  return installation;
}

/** Start one review without overwriting a plan another tab has opened.
 * Repeating an earlier response must also retain choices saved since then. */
export async function keepPreparedReview(
  serviceId: string,
  planId: string,
  previousId: string,
  selected?: KeptInstallation,
): Promise<KeptReview> {
  let saved: KeptReview = {
    service_id: serviceId,
    plan_id: planId,
    digest: "",
    choices: {},
  };
  await change((kept) => {
    if (selected) checkInstallation(kept.installation, selected);
    const current = kept.reviews.find((item) => item.service_id === serviceId);
    if (current?.plan_id === planId) {
      saved = current;
      return kept;
    }
    if ((current?.plan_id ?? "") !== previousId)
      throw new ReviewChanged("The saved Home Assistant review changed");
    return {
      ...kept,
      reviews: [
        ...kept.reviews.filter((item) => item.service_id !== serviceId),
        saved,
      ].slice(-MAX_REVIEWS),
    };
  }, true);
  return saved;
}

/**
 * Pins a prepared review to its current draft digest and clears choices made
 * on an earlier draft revision of the same plan. If another tab already moved
 * this plan to `nextDigest`, its saved choices are returned untouched.
 */
export async function syncReviewDraft(
  serviceId: string,
  planId: string,
  previousDigest: string,
  nextDigest: string,
  selected?: KeptInstallation,
): Promise<KeptReview> {
  let saved: KeptReview = {
    service_id: serviceId,
    plan_id: planId,
    digest: nextDigest,
    choices: {},
  };
  await change((kept) => {
    if (selected) checkInstallation(kept.installation, selected);
    const current = kept.reviews.find((item) => item.service_id === serviceId);
    if (!current || current.plan_id !== planId)
      throw new ReviewChanged("The saved Home Assistant review changed");
    if (current.digest === nextDigest) {
      saved = current;
      return kept;
    }
    if (current.digest !== previousDigest)
      throw new ReviewChanged("The saved Home Assistant review changed");
    saved = {
      ...current,
      digest: nextDigest,
      choices: {},
    };
    return {
      ...kept,
      reviews: kept.reviews.map((item) => (item === current ? saved : item)),
    };
  }, true);
  return saved;
}

/** Only an explicit choice writes decisions, one point at a time. */
export const keepReviewChoice = (
  serviceId: string,
  planId: string,
  digest: string,
  id: string,
  choice: string,
  previous: string | undefined | readonly (string | undefined)[],
  selected?: KeptInstallation,
): Promise<void> =>
  change((kept) => {
    if (selected) checkInstallation(kept.installation, selected);
    const current = kept.reviews.find((item) => item.service_id === serviceId);
    if (
      !current ||
      current.plan_id !== planId ||
      (current.digest && current.digest !== digest)
    )
      throw new ReviewChanged("The saved Home Assistant review changed");
    // Independent decisions can merge. A different answer to this
    // question must be shown before it can be replaced.
    if (
      current.choices[id] === choice &&
      (!digest || current.digest === digest)
    )
      return kept;
    const expected = Array.isArray(previous)
      ? previous.includes(current.choices[id])
      : current.choices[id] === previous;
    if (!expected) throw new ReviewChanged("The saved answer changed");
    return {
      ...kept,
      reviews: kept.reviews.map((item) =>
        item !== current
          ? item
          : {
              ...item,
              digest,
              choices: { ...item.choices, [id]: choice },
            },
      ),
    };
  }, true);

export const forgetReview = (
  serviceId: string,
  planId: string,
): Promise<void> =>
  change((kept) => {
    const reviews = kept.reviews.filter(
      (review) => review.service_id !== serviceId || review.plan_id !== planId,
    );
    return reviews.length === kept.reviews.length ? kept : { ...kept, reviews };
  }, true);

/** A missing installation can be explicitly discarded. After adoption the
 * executed plan has already been removed. Keep any later review intact. */
export const forgetInstallation = (
  selected: KeptInstallation,
  discard: boolean,
): Promise<void> =>
  change((kept) => {
    checkInstallation(kept.installation, selected);
    return {
      installation: null,
      reviews: discard
        ? kept.reviews.filter(
            (review) => review.service_id !== selected.service_id,
          )
        : kept.reviews,
    };
  });
