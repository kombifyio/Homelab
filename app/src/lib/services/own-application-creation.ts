/**
 * What a person reads while they add an application of their own: why it does
 * not fit, what is different, what the server plans and why a step failed. The
 * texts come from structured codes only; an English server sentence is at most
 * a technical detail.
 */
import { ApiRequestError } from "../api/client";
import { homeChangeRefusalText } from "../api/errors";
import type {
  ApplicationTrial,
  CreationPlan,
  DocumentPart,
  DocumentRoute,
  OfferedUseCase,
  OwnApplicationDocument,
  PlannedAddress,
  Recipe,
  RecipeAnswers,
  RecipeDraft,
  RecipeFinding,
  RecipeQuestion,
} from "../api/ownApplicationCreation";
import type { OwnApplicationProfile } from "../api/services";
import { tr, type MessageKey } from "../i18n.svelte";
import { useCaseTitle } from "../wizard/creationGoalText";

/** Largest Compose text Homelab reads. */
export const MAX_COMPOSE_BYTES = 64 * 1024;

/** How long an approval may follow its review; the server decides again. */
export const REVIEW_LIFETIME_MS = 15 * 60 * 1000;

/** The address of the application, or a further one of it. */
const HOSTNAME = /\{\{homelab:hostname(?::([a-z0-9-]+))?\}\}/g;
const GENERATED = /\{\{generated:([a-z0-9-]+)\}\}/g;

/** What the profile of an own application holds at most. */
const MAX_PROFILE_LINKS = 12;
const MAX_LINK_LABEL = 60;

// Several codes of the recipe say the same to a person.
const FINDING_TEXT: Record<string, MessageKey> = {
  start_command_unclear: "ui.ownApp.create.block.startCommand",
  start_script: "ui.ownApp.create.block.startScript",
  missing_config_file: "ui.ownApp.create.block.configFile",
  data_file: "ui.ownApp.create.block.dataFile",
  address_unclear: "ui.ownApp.create.block.furtherAddress",
  path_route: "ui.ownApp.create.block.pathAddress",
  mixed_secret: "ui.ownApp.create.block.mixedPassword",

  docker_socket: "ui.ownApp.create.block.serverRights",
  privileged: "ui.ownApp.create.block.serverRights",
  shared_namespace: "ui.ownApp.create.block.serverRights",
  capability: "ui.ownApp.create.block.serverRights",
  security_option: "ui.ownApp.create.block.serverRights",
  kernel_setting: "ui.ownApp.create.block.serverRights",
  host_network: "ui.ownApp.create.block.network",
  device: "ui.ownApp.create.block.device",
  host_path: "ui.ownApp.create.block.serverFolder",
  host_system_path: "ui.ownApp.create.block.serverFolder",
  system_mount: "ui.ownApp.create.block.serverFolder",
  network_storage: "ui.ownApp.create.block.otherStorage",
  shared_volume: "ui.ownApp.create.block.sharedStorage",
  volumes_from: "ui.ownApp.create.block.sharedStorage",
  build: "ui.ownApp.create.block.image",
  image_reference: "ui.ownApp.create.block.image",
  includes_other_files: "ui.ownApp.create.block.otherFiles",
  environment_file: "ui.ownApp.create.block.otherFiles",
  secret_file: "ui.ownApp.create.block.otherFiles",
  secret_in_command: "ui.ownApp.create.block.passwords",
  fixed_password: "ui.ownApp.create.block.passwords",
  derived_secret: "ui.ownApp.create.block.passwords",
  one_shot_service: "ui.ownApp.create.block.oneShot",
  too_many_services: "ui.ownApp.create.block.tooMany",
  no_web_page: "ui.ownApp.create.block.noPage",
  tls_only_web_port: "ui.ownApp.create.block.noPage",

  further_address: "ui.ownApp.create.differs.addresses",
  address_without_port: "ui.ownApp.create.differs.addressLeftOut",
  extra_port: "ui.ownApp.create.differs.ports",
  storage_starts_empty: "ui.ownApp.create.differs.empty",
  existing_storage: "ui.ownApp.create.differs.empty",
  existing_network: "ui.ownApp.create.differs.network",
  server_access: "ui.ownApp.create.differs.network",
  optional_service: "ui.ownApp.create.differs.parts",
};

function findingTexts(
  draft: RecipeDraft,
  effect: RecipeFinding["effect"],
  otherwise: MessageKey,
): string[] {
  const keys = draft.findings
    .filter((finding) => finding.effect === effect)
    .map((finding) => FINDING_TEXT[finding.code] ?? otherwise);
  return [...new Set(keys)].map((key) => tr(key));
}

/** Why the application cannot be set up, one line per reason. */
export function blockingReasons(draft: RecipeDraft): string[] {
  return findingTexts(draft, "refused", "ui.ownApp.create.block.other");
}

/** What runs differently from the source the recipe was read from. */
export function differences(draft: RecipeDraft): string[] {
  return findingTexts(draft, "changed", "ui.ownApp.create.differs.other");
}

/**
 * The passwords and keys only a person can enter. Homelab cannot hand one to
 * the server yet and refuses a document that names one
 * (`own_application_secrets_unsupported`); those the server makes itself never
 * hold an application back.
 */
export function missingSecrets(recipe: Recipe): string[] {
  return recipe.secret_values
    .filter((secret) => secret.kind === "provided")
    .map((secret) => secret.name);
}

export function draftBlocked(draft: RecipeDraft): boolean {
  return (
    draft.fit === "does_not_fit" || missingSecrets(draft.recipe).length > 0
  );
}

/** What a person answers and chooses before the server plans. */
export interface CreationAnswers {
  displayName: string;
  /** The name in the address; empty while it follows the shown name. */
  shortName: string;
  outboundInternet: boolean;
  /** The addresses without the homelab sign-in, by `signInAddresses` id. */
  openAddresses: string[];
  securityCheck: boolean;
  monitoring: boolean;
  /** Answers by question id. */
  values: Record<string, string>;
}

/** The questions with a control of their own instead of a field. */
const OWN_CONTROL = ["outbound_internet", "sign_in"];

/** The open questions a person answers in a field, without the secrets. */
export function fieldQuestions(recipe: Recipe): RecipeQuestion[] {
  return recipe.questions.filter(
    (question) =>
      question.kind !== "secret" && !OWN_CONTROL.includes(question.id),
  );
}

function internetQuestion(recipe: Recipe): RecipeQuestion | undefined {
  return recipe.questions.find(({ id }) => id === "outbound_internet");
}

/**
 * A recipe this homelab proved without Internet access keeps it that way; only
 * the public template can be set up with it.
 */
export function asksForInternet(recipe: Recipe): boolean {
  return internetQuestion(recipe) !== undefined;
}

const INTERNET_REASON: Record<string, MessageKey> = {
  asks_model_providers: "ui.ownApp.create.internet.reason.asks_model_providers",
  asks_search_engines: "ui.ownApp.create.internet.reason.asks_search_engines",
  checks_websites: "ui.ownApp.create.internet.reason.checks_websites",
  connects_services: "ui.ownApp.create.internet.reason.connects_services",
  connects_whatsapp: "ui.ownApp.create.internet.reason.connects_whatsapp",
  copies_repositories: "ui.ownApp.create.internet.reason.copies_repositories",
  downloads_media: "ui.ownApp.create.internet.reason.downloads_media",
  imports_recipes: "ui.ownApp.create.internet.reason.imports_recipes",
  installs_apps: "ui.ownApp.create.internet.reason.installs_apps",
  loads_integrations: "ui.ownApp.create.internet.reason.loads_integrations",
  loads_language_models:
    "ui.ownApp.create.internet.reason.loads_language_models",
  loads_photo_models: "ui.ownApp.create.internet.reason.loads_photo_models",
  loads_prices: "ui.ownApp.create.internet.reason.loads_prices",
  looks_up_media: "ui.ownApp.create.internet.reason.looks_up_media",
  nothing_known: "ui.ownApp.create.internet.reason.nothing_known",
  opens_websites: "ui.ownApp.create.internet.reason.opens_websites",
  outside_service_possible:
    "ui.ownApp.create.internet.reason.outside_service_possible",
  outside_service_set: "ui.ownApp.create.internet.reason.outside_service_set",
  proven_with_internet: "ui.ownApp.create.internet.reason.proven_with_internet",
  reads_feeds: "ui.ownApp.create.internet.reason.reads_feeds",
  saves_pages: "ui.ownApp.create.internet.reason.saves_pages",
  sends_notifications: "ui.ownApp.create.internet.reason.sends_notifications",
  serves_connection: "ui.ownApp.create.internet.reason.serves_connection",
  shows_other_website: "ui.ownApp.create.internet.reason.shows_other_website",
};

/** Why the recipe proposes or does without the Internet, and what a No means. */
export function internetReason(recipe: Recipe): string[] {
  const { reason = "", reason_keys: keys = [] } =
    internetQuestion(recipe) ?? {};
  const settings =
    keys.slice(0, 4).map(isolated).join(", ") + (keys.length > 4 ? " …" : "");
  return [
    tr(INTERNET_REASON[reason] ?? "ui.ownApp.create.internet.hint", {
      settings,
    }),
    tr("ui.ownApp.create.internet.without"),
  ];
}

export function initialAnswers(recipe: Recipe): CreationAnswers {
  return {
    displayName: recipe.profile.display_name || recipe.display_name,
    shortName: "",
    outboundInternet: internetQuestion(recipe)?.default === "true",
    openAddresses: [],
    securityCheck: false,
    monitoring: false,
    values: {},
  };
}

/** The names StackKits admits (`ownapplication.ValidName` and its reserved ones). */
export function validShortName(name: string): boolean {
  return (
    name.length <= 40 &&
    /^[a-z][a-z0-9]*(-[a-z0-9]+)*$/.test(name) &&
    !/^(kombify|stackkit)/.test(name)
  );
}

/** The name in the address: the typed one, else the shown name in plain letters. */
export function shortNameOf(answers: CreationAnswers, recipe: Recipe): string {
  const typed = answers.shortName.trim();
  if (typed) return typed;
  const usual = recipe.document?.name || recipe.key;
  const shown = answers.displayName.trim();
  if (shown === (recipe.profile.display_name || recipe.display_name)) {
    return usual;
  }
  const plain = shown
    .normalize("NFKD")
    .replace(/\p{M}/gu, "")
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .slice(0, 40)
    .replace(/^[^a-z]+|-+$/g, "");
  return validShortName(plain) ? plain : usual;
}

/** Left-to-right text that stays readable in a right-to-left sentence. */
function isolated(text: string): string {
  return `\u2068${text}\u2069`;
}

/** How its address begins. */
export function addressStart(answers: CreationAnswers, recipe: Recipe): string {
  return isolated(`own-${shortNameOf(answers, recipe)}`);
}

/** Tells the addresses of a document apart, whatever the application is named. */
function addressId(
  document: OwnApplicationDocument,
  { hostname = "" }: DocumentRoute,
): string {
  const start = `own-${document.name}-`;
  return hostname.startsWith(start) ? hostname.slice(start.length) : hostname;
}

/** Every address that can go without the sign-in, by how it begins. */
export function signInAddresses(
  answers: CreationAnswers,
  recipe: Recipe,
): { id: string; start: string }[] {
  const { document } = recipe;
  const start = `own-${shortNameOf(answers, recipe)}`;
  return document?.routes
    ? document.routes.map((route) => {
        const id = addressId(document, route);
        return { id, start: id ? `${start}-${id}` : start };
      })
    : [{ id: "", start }];
}

/** The answers as the recipe draft takes them; an empty field is no answer. */
export function draftAnswers(
  answers: CreationAnswers,
  recipe: Recipe,
  questions: readonly RecipeQuestion[],
): RecipeAnswers {
  const out: RecipeAnswers = { name: shortNameOf(answers, recipe) };
  if (asksForInternet(recipe)) {
    out.outbound_internet = answers.outboundInternet;
  }
  for (const question of questions) {
    const value = answers.values[question.id]?.trim();
    if (!value) continue;
    if (question.id === "web_service") out.web_service = value;
    else if (question.id === "web_port") out.web_port = Number(value);
    else (out.variables ??= {})[question.id] = value;
  }
  return out;
}

/** The document of the draft with the choices that need no new draft. */
export function creationDocument(
  drafted: OwnApplicationDocument,
  answers: CreationAnswers,
): OwnApplicationDocument {
  const document = { ...drafted };
  const open = (id: string) => answers.openAddresses.includes(id);
  if (document.routes) {
    // Without the sign-in there is nothing left to except a path from.
    document.routes = document.routes.map((route) =>
      open(addressId(drafted, route))
        ? { ...route, signIn: false, signInExceptions: undefined }
        : route,
    );
  } else if (open("")) document.signIn = false;
  if (answers.securityCheck || answers.monitoring) {
    document.integrationOptions = {
      ...(answers.securityCheck ? { securityObservability: true } : {}),
      ...(answers.monitoring ? { monitoringIntegration: true } : {}),
    };
  }
  return document;
}

/** Name, icon and links the application is shown with; editable afterwards. */
export function creationProfile(
  recipe: Recipe,
  answers: CreationAnswers,
): OwnApplicationProfile {
  const { summary, icon, links } = recipe.profile;
  const name = answers.displayName.trim();
  return {
    ...(name ? { display_name: name } : {}),
    ...(summary ? { summary } : {}),
    ...(icon ? { icon } : {}),
    ...(links.length > 0
      ? {
          links: links.slice(0, MAX_PROFILE_LINKS).map((link) => ({
            ...link,
            label: link.label.slice(0, MAX_LINK_LABEL),
          })),
        }
      : {}),
  };
}

/** A default as a person reads it: the open address is the application's own. */
export function questionHint(question: RecipeQuestion): string {
  const own = question.default?.replaceAll(HOSTNAME, "…");
  if (own === "…") return tr("ui.ownApp.create.question.ownAddress");
  if (own) return tr("ui.ownApp.create.question.default", { value: own });
  return tr(
    question.required
      ? "ui.ownApp.create.question.required"
      : "ui.ownApp.create.question.optional",
  );
}

export function questionLabel(question: RecipeQuestion): string {
  if (question.id === "web_port") return tr("ui.ownApp.create.question.port");
  if (question.id === "web_service") {
    return tr("ui.ownApp.create.question.page");
  }
  return question.key || question.id;
}

/** `technical` text is a name, not a sentence. */
interface PlanText {
  text: string;
  technical?: boolean;
}

/** One line of the plan, each of its values with what belongs to it. */
export interface PlanRow {
  id: string;
  label: string;
  values: (PlanText & { notes?: PlanText[] })[];
}

/** Every field of a plan this page puts into words of its own. */
const WORDED = new Set([
  "name",
  "hostname",
  "sign_in",
  "reachable_from_outside",
  "addresses",
  "outbound_internet",
  "egress_targets",
  "resolved_image",
  "resolved_images",
  "backup_volumes",
  "generated_secrets",
  "integration_options",
]);

function words(key: MessageKey): PlanText {
  return { text: tr(key) };
}

function names(texts: readonly string[]): PlanText[] {
  return texts.map((text) => ({ text, technical: true }));
}

type Part = DocumentPart & { name: string };

/** The containers of the document; the only one of an early version has no name. */
function documentParts(document: OwnApplicationDocument): Part[] {
  return document.services ?? [{ ...document, name: "" }];
}

function folders(part: DocumentPart): string[] {
  return [...(part.volume ? [part.volume] : []), ...(part.volumes ?? [])].map(
    ({ mountPath }) => mountPath,
  );
}

function startCommand(part: DocumentPart): string {
  return [...(part.entrypoint ?? []), ...(part.command ?? [])]
    .map((word) =>
      /^[\w@%+=:,./-]+$/.test(word)
        ? word
        : `'${word.replaceAll("'", "'\\''")}'`,
    )
    .join(" ");
}

function plain(value: unknown): string[] {
  if (value === null || value === undefined) return [];
  if (Array.isArray(value)) return value.flatMap(plain);
  if (typeof value === "object") {
    return Object.entries(value).map(
      ([key, part]) =>
        `${key}: ${typeof part === "object" ? JSON.stringify(part) : String(part)}`,
    );
  }
  return [String(value)];
}

/** Every address of the plan; an early version states its only one on top. */
function plannedAddresses(plan: CreationPlan): PlannedAddress[] {
  return plan.addresses?.length ? plan.addresses : [{ ...plan, service: "" }];
}

/** An address open to people outside the household without any sign-in. */
export function openToEveryone(plan: CreationPlan): boolean {
  return plannedAddresses(plan).some(
    (address) => !address.sign_in && address.reachable_from_outside,
  );
}

function whoOpens(address: PlannedAddress): PlanText {
  return words(
    address.sign_in
      ? "ui.ownApp.create.plan.who.household"
      : "ui.ownApp.create.plan.who.everyone",
  );
}

function fromWhere(address: PlannedAddress): PlanText {
  return words(
    address.reachable_from_outside
      ? "wizard.access.anywhere.label"
      : "layout.addUseCases.access.reach.local",
  );
}

/** One address in three lines, several each with its own answers. */
function addressRows(plan: CreationPlan): PlanRow[] {
  const addresses = plannedAddresses(plan);
  const [main] = addresses;
  if (addresses.length > 1 || !main) {
    return [
      {
        id: "addresses",
        label: tr("homeRestore.item.addresses"),
        values: addresses.map((address) => ({
          text: `https://${address.hostname}`,
          technical: true,
          notes: [
            whoOpens(address),
            fromWhere(address),
            ...(address.sign_in_exceptions?.length
              ? [
                  words("ui.ownApp.create.plan.open.hint"),
                  ...names(address.sign_in_exceptions),
                ]
              : []),
          ],
        })),
      },
    ];
  }
  const rows: PlanRow[] = [
    {
      id: "hostname",
      label: tr("ui.appSheet.addressTitle"),
      values: names([`https://${main.hostname}`]),
    },
    {
      id: "sign_in",
      label: tr("ui.ownApp.create.plan.who"),
      values: [whoOpens(main)],
    },
    {
      id: "reachable_from_outside",
      label: tr("ui.ownApp.create.plan.from"),
      values: [fromWhere(main)],
    },
  ];
  if (main.sign_in_exceptions?.length) {
    rows.push({
      id: "addresses",
      label: tr("ui.ownApp.create.plan.open"),
      values: [
        {
          ...words("ui.ownApp.create.plan.open.hint"),
          notes: names(main.sign_in_exceptions),
        },
      ],
    });
  }
  return rows;
}

function backupRow(
  plan: CreationPlan,
  document: OwnApplicationDocument,
): PlanRow {
  const kept = documentParts(document).flatMap(folders).length;
  const saved = plan.backup_volumes;
  return {
    id: "backup_volumes",
    label: tr("ui.ownApp.create.plan.backup"),
    values: [
      saved.length === 0
        ? words(
            kept === 0
              ? "ui.ownApp.create.plan.backup.none"
              : "ui.ownApp.create.plan.backup.missing",
          )
        : saved.length < kept
          ? {
              ...words("ui.ownApp.create.plan.backup.partly"),
              notes: names(saved),
            }
          : words("ui.ownApp.create.plan.backup.all"),
    ],
  };
}

/** The passwords the server makes, and how a person gets the one they need. */
function secretsRow(
  plan: CreationPlan,
  document: OwnApplicationDocument,
): PlanRow {
  const made = plan.generated_secrets ?? [];
  const typed = new Set(
    document.generatedSecrets
      ?.filter((secret) => secret.signIn)
      .map((secret) => secret.name),
  );
  const slots = documentParts(document).flatMap((part) =>
    Object.entries(part.secretValues ?? {}).map(([key, text]) => ({
      slot: `${part.name}.${key}`,
      text,
    })),
  );
  const slotOf = (name: string) => {
    const marker = `{{generated:${name}}}`;
    // The setting that holds nothing else shows the password itself.
    const found =
      slots.find(({ text }) => text === marker) ??
      slots.find(({ text }) => text.includes(marker));
    return found?.slot ?? "";
  };
  return {
    id: "generated_secrets",
    label: tr("ui.ownApp.create.plan.secrets"),
    values: [
      words("ui.ownApp.create.plan.secrets.made"),
      ...made.map((name) => {
        const slot = typed.has(name) ? slotOf(name) : "";
        return {
          text: name,
          technical: true,
          notes: slot
            ? [
                words("ui.ownApp.create.plan.secrets.signIn"),
                ...names([
                  `stackkit secrets reveal --workload own-${plan.name} --slot ${slot}`,
                ]),
              ]
            : [],
        };
      }),
    ],
  };
}

/** What the document brings besides images; the details hold it word for word. */
function broughtAlong(document: OwnApplicationDocument): PlanRow["values"] {
  const parts = documentParts(document);
  const starting = parts.filter((part) => startCommand(part));
  const files = parts.flatMap((part) => part.configFiles ?? []);
  return [
    ...(starting.length > 0
      ? [
          {
            ...words("ui.ownApp.create.plan.brings.command"),
            // The name of the only container says nothing.
            notes:
              parts.length > 1 ? names(starting.map((part) => part.name)) : [],
          },
        ]
      : []),
    ...(files.length > 0
      ? [
          {
            ...words("ui.ownApp.create.plan.brings.files"),
            notes: names(files.map((file) => file.path)),
          },
        ]
      : []),
  ];
}

/** The exact image of every container by its name. */
function plannedImages(plan: CreationPlan): Record<string, string> {
  return {
    ...(plan.resolved_image ? { "": plan.resolved_image } : {}),
    ...plan.resolved_images,
  };
}

/** The addresses and passwords of a text as the server fills them in. */
function filledIn(text: string, plan: CreationPlan): string {
  const hostOf = (id?: string) =>
    id
      ? plan.addresses?.find(({ hostname }) =>
          hostname.startsWith(`own-${plan.name}-${id}.`),
        )?.hostname
      : plan.hostname;
  return text
    .replaceAll(HOSTNAME, (marker, id?: string) => hostOf(id) ?? marker)
    .replaceAll(GENERATED, "‹$1›");
}

/** One technical fact of a container, word for word. */
interface PlanFact {
  label: string;
  /** The label is a name itself, such as the path of a file. */
  technical?: boolean;
  text: string;
}

function partFacts(part: DocumentPart, image: string): PlanFact[] {
  const settings = Object.entries({
    ...part.environment,
    ...part.secretValues,
  });
  return [
    { label: tr("ui.ownApp.image"), text: image },
    { label: tr("ui.ownApp.create.plan.command"), text: startCommand(part) },
    {
      label: tr("ui.ownApp.create.plan.folders"),
      text: folders(part).join("\n"),
    },
    {
      label: tr("homeRestore.item.settings"),
      text: settings.map(([key, value]) => `${key}=${value}`).join("\n"),
    },
    ...(part.configFiles ?? []).map((file) => ({
      label: file.path,
      technical: true,
      text: file.content,
    })),
  ];
}

/** What runs exactly, container by container, and what the backup holds. */
export function planDetails(
  plan: CreationPlan,
  document: OwnApplicationDocument,
): { of: string; facts: PlanFact[] }[] {
  const images = plannedImages(plan);
  const parts: Record<string, DocumentPart> = Object.fromEntries(
    documentParts(document).map((part) => [part.name, part]),
  );
  const containers = [
    ...new Set([...Object.keys(parts), ...Object.keys(images)]),
  ].map((of, _, all) => {
    const part = parts[of] ?? {};
    return {
      of: all.length > 1 ? of : "",
      facts: partFacts(part, images[of] ?? part.image ?? "")
        .filter(({ text }) => text)
        .map((fact) => ({ ...fact, text: filledIn(fact.text, plan) })),
    };
  });
  const backup = {
    of: "",
    facts: [
      {
        label: tr("ui.ownApp.create.plan.backup"),
        text: plan.backup_volumes.join("\n"),
      },
    ],
  };
  return plan.backup_volumes.length > 0 ? [...containers, backup] : containers;
}

const EXTRA_TEXT: Record<string, MessageKey> = {
  securityObservability: "ui.ownApp.securityObservability",
  monitoringIntegration: "ui.ownApp.monitoringIntegration",
};

/**
 * The plan line by line. Every line can hold several values, and a field this
 * version does not know is listed by its name: nobody approves what they were
 * not shown.
 */
export function planRows(
  plan: CreationPlan,
  document: OwnApplicationDocument,
): PlanRow[] {
  const targets = plan.egress_targets ?? [];
  const extras = Object.entries(plan.integration_options ?? {})
    .filter(([, on]) => on)
    .map(([option]) => {
      const key = EXTRA_TEXT[option];
      return key ? words(key) : { text: option };
    });
  const brings = broughtAlong(document);
  const rows: PlanRow[] = [
    ...addressRows(plan),
    {
      id: "outbound_internet",
      label: tr("ui.ownApp.create.plan.internet"),
      values: [
        words(
          plan.outbound_internet
            ? "ui.ownApp.create.plan.internet.on"
            : targets.length > 0
              ? "ui.ownApp.create.plan.internet.only"
              : "ui.ownApp.create.plan.internet.off",
        ),
      ],
    },
  ];
  if (targets.length > 0) {
    rows.push({
      id: "egress_targets",
      label: tr("ui.ownApp.create.plan.targets"),
      values: names(targets),
    });
  }
  if (plan.generated_secrets?.length) rows.push(secretsRow(plan, document));
  rows.push(backupRow(plan, document), {
    id: "images",
    label: tr("ui.ownApp.image"),
    // The exact images stand in the details; here their names are enough.
    values: names([
      ...new Set(
        Object.values(plannedImages(plan)).map(
          (image) => image.split("@", 1)[0]!,
        ),
      ),
    ]),
  });
  if (brings.length > 0) {
    rows.push({
      id: "brings",
      label: tr("ui.ownApp.create.plan.brings"),
      values: brings,
    });
  }
  if (extras.length > 0) {
    rows.push({
      id: "integration_options",
      label: tr("ui.ownApp.create.plan.extras"),
      values: extras,
    });
  }
  for (const [field, value] of Object.entries(plan)) {
    if (WORDED.has(field)) continue;
    const values = names(plain(value));
    if (values.length > 0) rows.push({ id: field, label: field, values });
  }
  return rows;
}

/** The fields in which two plans differ, by the line that shows them. */
export function changedRows(
  before: CreationPlan,
  after: CreationPlan,
): string[] {
  const several = plannedAddresses(after).length > 1;
  const line = (field: string) => {
    if (field === "resolved_image" || field === "resolved_images")
      return "images";
    // Several addresses stand in one line, the only one in lines of its own.
    return several &&
      ["hostname", "sign_in", "reachable_from_outside"].includes(field)
      ? "addresses"
      : field;
  };
  const exceptions = (plan: CreationPlan) =>
    plannedAddresses(plan).map((address) => address.sign_in_exceptions ?? []);
  const differs = (one: unknown, other: unknown) =>
    JSON.stringify(one) !== JSON.stringify(other);
  const differing = [
    ...new Set([...Object.keys(before), ...Object.keys(after)]),
  ].filter((field) =>
    field === "addresses" && !several
      ? differs(exceptions(before), exceptions(after))
      : differs(before[field], after[field]),
  );
  return [...new Set(differing.map(line))];
}

/** Use cases whose own name or one of whose applications matches the search. */
export function matchingOffers(
  useCases: readonly OfferedUseCase[],
  query: string,
): { id: string; useCase: string; application: string }[] {
  const wanted = query.trim().toLowerCase();
  if (!wanted) return [];
  const offers = useCases
    .filter((useCase) => useCase.deliverable !== false)
    .flatMap((useCase) => {
      const title = useCaseTitle(useCase.id);
      const known = title === useCase.id ? useCase.title : title;
      const byTitle = known.toLowerCase().includes(wanted);
      return useCase.applications
        .filter(
          (application) =>
            application.name.toLowerCase().includes(wanted) ||
            application.id.includes(wanted) ||
            (byTitle && application.recommended),
        )
        .map((application) => ({
          id: useCase.id,
          useCase: known,
          application: application.name,
        }));
    });
  const later = (name: string) => !name.toLowerCase().startsWith(wanted);
  return offers.sort(
    (a, b) => Number(later(a.application)) - Number(later(b.application)),
  );
}

const LINK_TEXT: Record<string, MessageKey> = {
  guide: "ui.ownApp.profile.kind.guide",
  source: "ui.ownApp.profile.kind.source",
  support: "ui.ownApp.profile.kind.support",
};

/** A known link in the person's language; a device keeps its own name. */
export function linkText(link: { kind: string; label: string }): string {
  const text = LINK_TEXT[link.kind];
  return text && link.label !== "Website" ? tr(text) : link.label;
}

const squash = (value: string) => value.toLowerCase().replace(/[^a-z0-9]/g, "");

/** The names kombify already offers, to leave them out of the recipes. */
export function offeredNames(useCases: readonly OfferedUseCase[]): Set<string> {
  return new Set(
    useCases
      .filter((useCase) => useCase.deliverable !== false)
      .flatMap((useCase) =>
        useCase.applications.flatMap(({ id, name }) => [
          squash(id),
          squash(name),
        ]),
      ),
  );
}

export function isOffered(
  offered: ReadonlySet<string>,
  recipe: { key: string; display_name: string },
): boolean {
  return (
    offered.has(squash(recipe.key)) || offered.has(squash(recipe.display_name))
  );
}

const REASON_TEXT: Record<string, MessageKey> = {
  own_application_creation_disabled: "ui.ownApp.create.reason.off",
  own_application_server_without_homelab: "ui.ownApp.create.reason.server",
  own_application_node_unsupported: "ui.ownApp.create.reason.server",
  own_application_unavailable: "ui.ownApp.create.reason.unavailable",
  own_application_instance_unavailable: "ui.ownApp.create.reason.unavailable",
  own_application_capability_unavailable: "ui.ownApp.create.reason.unavailable",
  own_application_release_unavailable: "ui.ownApp.create.reason.unavailable",
  installation_unavailable: "ui.ownApp.create.reason.unavailable",
  custody_unavailable: "ui.ownApp.create.reason.unavailable",
  service_server_offline: "ui.ownApp.create.reason.offline",
  maintenance_active: "ui.ownApp.create.reason.busy",
  service_action_active: "ui.ownApp.create.reason.busy",
  service_action_unresolved: "ui.ownApp.create.reason.busy",
  operation_pending: "ui.ownApp.create.reason.busy",
  own_application_trial_running: "ui.ownApp.create.trial.none.running",
  own_application_name_in_use: "ui.ownApp.create.reason.name",
  name_collision: "ui.ownApp.create.reason.name",
  own_application_secrets_unsupported: "ui.ownApp.create.reason.secrets",
  own_application_credential_in_environment: "ui.ownApp.create.reason.secrets",
  secret_input_invalid: "ui.ownApp.create.reason.secrets",
  own_application_document_invalid: "ui.ownApp.create.reason.document",
  own_application_document_adopted: "ui.ownApp.create.reason.document",
  own_application_local_build_unsupported: "ui.ownApp.create.reason.document",
  own_application_profile_invalid: "ui.ownApp.profile.invalid",
  document_invalid: "ui.ownApp.create.reason.document",
  image_import_failed: "ui.ownApp.create.reason.imageLoad",
  image_unsupported: "ui.ownApp.create.reason.imageUnsupported",
  disk_insufficient: "ui.ownApp.create.reason.disk",
  host_protection_unavailable: "ui.ownApp.create.reason.hostProtection",
  backup_coverage_missing: "ui.ownApp.create.reason.backup",
  application_operate_denied: "ui.ownApp.create.reason.denied",
  capability_denied: "ui.ownApp.create.reason.denied",
  node_outcome_unknown: "ui.ownApp.create.reason.unknown",
  node_result_invalid: "ui.ownApp.create.reason.unknown",
  inventory_revision_stale: "ui.ownApp.create.reason.stale",
};

/** The reasons after which only another name helps. */
export function isNameProblem(code: string): boolean {
  return code === "own_application_name_in_use" || code === "name_collision";
}

/** The application itself does not run here, whatever the person changes. */
export function isApplicationProblem(code: string): boolean {
  return (
    code === "action_refused" ||
    code === "backup_coverage_missing" ||
    code === "image_import_failed" ||
    code === "image_unsupported" ||
    REASON_TEXT[code] === "ui.ownApp.create.reason.secrets" ||
    REASON_TEXT[code] === "ui.ownApp.create.reason.document"
  );
}

/** The approval came too late or meant another plan: the server checks again. */
export function needsNewReview(code: string): boolean {
  return (
    code === "own_application_review_expired" ||
    code === "own_application_review_mismatch"
  );
}

/** One line for a refused or failed step; `creating` once the plan was approved. */
export function creationReason(code: string, creating: boolean): string {
  const known = REASON_TEXT[code];
  if (known) return tr(known);
  if (code.startsWith("advanced_capability_")) {
    return tr("ui.ownApp.create.reason.unavailable");
  }
  if (code === "action_refused" || code === "resolved_images_invalid") {
    return tr(
      creating
        ? "ui.ownApp.create.reason.start"
        : "ui.ownApp.create.reason.check",
    );
  }
  return tr("ui.appWishes.failed");
}

/** Why a trial has no result, where a review or creation says it differently. */
const NO_TRIAL_TEXT: Record<string, MessageKey> = {
  own_application_trial_unavailable: "ui.ownApp.create.trial.none.unavailable",
  guard_update_required: "ui.ownApp.create.trial.none.unavailable",
  trial_unavailable: "ui.ownApp.create.trial.none.unavailable",
  trial_isolation_unverified: "ui.ownApp.create.trial.none.unavailable",
  trial_engine_failed: "ui.ownApp.create.trial.none.unavailable",
  installation_unavailable: "ui.ownApp.create.trial.none.unavailable",
  server_busy: "ui.ownApp.create.reason.busy",
  memory_insufficient: "ui.ownApp.create.trial.none.memory",
  disk_insufficient: "ui.ownApp.create.trial.none.disk",
  trial_time_limit: "ui.ownApp.create.trial.none.time",
  trial_interrupted: "ui.ownApp.create.trial.none.interrupted",
  trial_removal_incomplete: "ui.ownApp.create.trial.none.interrupted",
  node_outcome_unknown: "ui.ownApp.create.trial.none.interrupted",
  node_result_invalid: "ui.ownApp.create.trial.none",
};

/** One line for a trial without a result; it never blocks the setup. */
export function noTrialReason(code: string): string {
  return tr(
    NO_TRIAL_TEXT[code] ?? REASON_TEXT[code] ?? "ui.ownApp.create.trial.none",
  );
}

const TRIAL_FINDING_TEXT: Record<string, MessageKey> = {
  out_of_memory: "ui.ownApp.create.trial.reason.memory",
  unknown_host: "ui.ownApp.create.trial.reason.unknownHost",
  needs_internet: "ui.ownApp.create.trial.reason.internet",
  permission_denied: "ui.ownApp.create.trial.reason.permission",
  placeholder_secret: "ui.ownApp.create.trial.reason.secret",
  start_failed: "ui.ownApp.create.trial.reason.start",
  process_exited: "ui.ownApp.create.trial.reason.stopped",
  not_ready_in_time: "ui.ownApp.create.trial.reason.slow",
  port_not_listening: "ui.ownApp.create.trial.reason.port",
  port_loopback_only: "ui.ownApp.create.trial.reason.loopback",
  port_not_http: "ui.ownApp.create.trial.reason.notPage",
  http_status_refused: "ui.ownApp.create.trial.reason.pageError",
  unhealthy: "ui.ownApp.create.trial.reason.unhealthy",
};

/** What a trial found, each once, with the part it is about if there are several. */
export function trialFindings(
  trial: ApplicationTrial,
): { service: string; text: string }[] {
  const several = trial.services.length > 1;
  const seen = new Set<string>();
  return trial.reasons.flatMap(({ code, service }) => {
    const finding = {
      service: several ? service : "",
      text: tr(
        TRIAL_FINDING_TEXT[code] ?? "ui.ownApp.create.trial.reason.other",
      ),
    };
    const id = `${finding.service}/${finding.text}`;
    if (seen.has(id)) return [];
    seen.add(id);
    return [finding];
  });
}

/** The words of the server and the image about it, for the technical details. */
export function trialDetails(trial: ApplicationTrial): string {
  const messages = trial.reasons.map(
    ({ code, service, message }) => `${service}: ${message || code}`,
  );
  const logs = trial.services.flatMap(({ name, log_tail }) =>
    log_tail ? [`[${name}]\n${log_tail}`] : [],
  );
  return [messages.join("\n"), ...logs].filter(Boolean).join("\n\n");
}

export function reasonCodeOf(error: unknown): string {
  if (!(error instanceof ApiRequestError)) return "";
  const details = error.details as { reason_code?: unknown } | undefined;
  return typeof details?.reason_code === "string" ? details.reason_code : "";
}

/** One line for a request the server did not take. */
export function requestProblem(error: unknown, creating: boolean): string {
  return (
    homeChangeRefusalText(error) ??
    creationReason(reasonCodeOf(error), creating)
  );
}

/** The server's own English sentence, for the technical details of an error. */
export function technicalDetail(error: unknown): string | null {
  return error instanceof ApiRequestError
    ? (error.serverMessage ?? error.message)
    : null;
}
