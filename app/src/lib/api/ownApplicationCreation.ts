/**
 * A new application on a person's own server, from its setup recipe to the
 * creation they approve: the recipes, the draft with the answers to its open
 * questions, the review by the server and the one approval of that review.
 */
import { fetchApi } from "./client";
import type { ApplicationLink, OwnApplicationProfile } from "./services";

/** `proven`: this homelab already ran the application this way. */
export type RecipeEvidenceState = "draft" | "reviewed" | "proven";

export interface RecipeSummary {
  key: string;
  display_name: string;
  category?: string;
  icon?: string;
  license?: string;
  evidence: { state: RecipeEvidenceState; date?: string };
}

export type RecipeFit =
  | "fits"
  | "fits_with_changes"
  | "needs_answers"
  | "does_not_fit";

/** One part of the source that the document does not carry as it is. */
export interface RecipeFinding {
  code: string;
  effect: "note" | "changed" | "refused";
  part: string;
  message: string;
}

export interface RecipeQuestion {
  id: string;
  kind: "choice" | "setting" | "secret";
  service?: string;
  key?: string;
  required: boolean;
  default?: string;
  options?: string[];
  /** Why the default is proposed, as a code, and the settings it rests on. */
  reason?: string;
  reason_keys?: string[];
  /** English; the page asks in its own words by id and kind. */
  text: string;
}

export interface RecipeSecretValue {
  name: string;
  kind: "generated" | "provided";
  sign_in?: boolean;
}

/** What one container of the document runs; one container stands at the top. */
export interface DocumentPart {
  image?: string;
  entrypoint?: string[];
  command?: string[];
  environment?: Record<string, string>;
  /** Settings with a password of the server at each `{{generated:<name>}}`. */
  secretValues?: Record<string, string>;
  volume?: { mountPath: string };
  volumes?: { name: string; mountPath: string }[];
  configFiles?: { path: string; content: string }[];
}

/** One address of the application, the main one first. */
export interface DocumentRoute {
  service: string;
  port: number;
  hostname?: string;
  signIn?: boolean;
  signInExceptions?: string[];
}

/** `homelab.own-application`; the page reads and adds only what it names. */
export interface OwnApplicationDocument extends DocumentPart {
  name: string;
  services?: (DocumentPart & { name: string })[];
  /** Only v5; an earlier document has one address and its sign-in on top. */
  routes?: DocumentRoute[];
  signIn?: boolean;
  generatedSecrets?: { name: string; signIn?: boolean }[];
  outboundInternet?: boolean;
  integrationOptions?: {
    securityObservability?: boolean;
    monitoringIntegration?: boolean;
  };
  [field: string]: unknown;
}

export interface Recipe {
  key: string;
  display_name: string;
  /** Only while the draft fits. */
  document?: OwnApplicationDocument;
  secret_values: RecipeSecretValue[];
  questions: RecipeQuestion[];
  profile: {
    display_name: string;
    summary: string;
    icon: string;
    links: ApplicationLink[];
  };
  evidence: { state: RecipeEvidenceState; date?: string };
}

export interface RecipeDraft {
  recipe: Recipe;
  fit: RecipeFit;
  findings: RecipeFinding[];
}

/** The key or name of a known application, or a Docker Compose text. */
export type RecipeSource = { app: string } | { compose: string };

export interface RecipeAnswers {
  ignore_proven?: boolean;
  name?: string;
  variables?: Record<string, string>;
  web_service?: string;
  web_port?: number;
  outbound_internet?: boolean;
}

/** One address the server opens, and what it asks for. */
export interface PlannedAddress {
  hostname: string;
  service: string;
  sign_in: boolean;
  reachable_from_outside: boolean;
  /** Paths the home network opens without the homelab's sign-in. */
  sign_in_exceptions?: string[];
}

/**
 * What the server states about the new application. The approval repeats it
 * unchanged, so a field this version does not know stays in it.
 */
export interface CreationPlan {
  name: string;
  hostname: string;
  /** Every address asks for the sign-in. */
  sign_in: boolean;
  reachable_from_outside: boolean;
  /** Every address of a v5 application, the main one first. */
  addresses?: PlannedAddress[];
  outbound_internet: boolean;
  egress_targets?: string[];
  resolved_image?: string;
  resolved_images?: Record<string, string>;
  backup_volumes: string[];
  /** Names of the passwords and keys the server makes itself. */
  generated_secrets?: string[];
  /** The optional integrations the document turns on, by its field names. */
  integration_options?: Record<string, boolean>;
  [field: string]: unknown;
}

/**
 * What the server saw when it tried the application once in isolation. Codes
 * and names are data; every message, state and log line is text of an unknown
 * image and only ever shown as plain text.
 */
export interface ApplicationTrial {
  verdict: "works" | "fails" | "inconclusive";
  /** A cause before its symptom; empty only when it works. */
  reasons: { code: string; service: string; message?: string }[];
  services: { name: string; log_tail?: string }[];
}

export interface CreationOperation {
  job_id: string;
  server_id: string;
  name: string;
  status: "queued" | "running" | "completed" | "failed" | "cancelled";
  profile?: OwnApplicationProfile;
  /** On a review: the server can also try this application first. */
  trial_available?: boolean;
  result?: {
    outcome?: string;
    reason_code?: string;
    review_digest?: string;
    creation?: CreationPlan;
    trial?: ApplicationTrial;
  };
  /** A reason or outcome code, never a sentence. */
  error?: string;
}

/** A use case in short: what kombify offers itself. */
export interface OfferedUseCase {
  id: string;
  title: string;
  applications: { id: string; name: string; recommended: boolean }[];
  /** False while the running release does not install it. */
  deliverable?: boolean;
}

const RECIPES = "/api/v1/own-applications/recipes";

function operations(serverId: string): string {
  return `/api/v1/servers/${encodeURIComponent(serverId)}/own-applications`;
}

export async function listOfferedUseCases(): Promise<OfferedUseCase[]> {
  return (
    await fetchApi<{ use_cases: OfferedUseCase[] }>(
      "/api/v1/stackkits/use-cases/summary",
    )
  ).data.use_cases;
}

export async function listRecipes(
  query: string,
  limit: number,
): Promise<{ recipes: RecipeSummary[]; total: number }> {
  const search = new URLSearchParams({ limit: String(limit) });
  if (query) search.set("q", query);
  return (
    await fetchApi<{ recipes: RecipeSummary[]; total: number }>(
      `${RECIPES}?${search}`,
    )
  ).data;
}

/** Only calculates: stores nothing and changes no server. */
export async function draftRecipe(
  source: RecipeSource,
  answers: RecipeAnswers = {},
): Promise<RecipeDraft> {
  return (
    await fetchApi<RecipeDraft>("/api/v1/own-applications/recipe-drafts", {
      method: "POST",
      body: JSON.stringify({ ...source, ...answers }),
    })
  ).data;
}

/** Starts the dry run of the creation; it changes nothing on the server. */
export async function reviewCreation(
  serverId: string,
  inventoryRevision: number,
  document: OwnApplicationDocument,
  profile: OwnApplicationProfile | undefined,
  key: string,
): Promise<CreationOperation> {
  return (
    await fetchApi<CreationOperation>(`${operations(serverId)}/reviews`, {
      method: "POST",
      headers: { "Idempotency-Key": key },
      body: JSON.stringify({
        document,
        profile,
        expected_inventory_revision: inventoryRevision,
      }),
    })
  ).data;
}

/** Lets the server start the document once in isolation; nothing of it stays. */
export async function tryCreation(
  serverId: string,
  inventoryRevision: number,
  document: OwnApplicationDocument,
  key: string,
): Promise<CreationOperation> {
  return (
    await fetchApi<CreationOperation>(`${operations(serverId)}/trials`, {
      method: "POST",
      headers: { "Idempotency-Key": key },
      body: JSON.stringify({
        document,
        expected_inventory_revision: inventoryRevision,
      }),
    })
  ).data;
}

export async function readCreation(
  serverId: string,
  jobId: string,
): Promise<CreationOperation> {
  return (
    await fetchApi<CreationOperation>(
      `${operations(serverId)}/operations/${encodeURIComponent(jobId)}`,
    )
  ).data;
}

/** Approves exactly the reviewed plan. A review is used once: asking again answers with the same creation. */
export async function approveCreation(
  serverId: string,
  inventoryRevision: number,
  reviewJobId: string,
  reviewDigest: string,
  plan: CreationPlan,
): Promise<CreationOperation> {
  return (
    await fetchApi<CreationOperation>(
      `${operations(serverId)}/operations/${encodeURIComponent(reviewJobId)}/execute`,
      {
        method: "POST",
        headers: { "Idempotency-Key": `approve-${reviewJobId}` },
        body: JSON.stringify({
          review_digest: reviewDigest,
          creation: plan,
          owner_approved: true,
          expected_inventory_revision: inventoryRevision,
        }),
      },
    )
  ).data;
}
