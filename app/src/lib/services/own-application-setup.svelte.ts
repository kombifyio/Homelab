/**
 * The way of one application of a person's own, from the search to its page:
 * the draft and its open questions, the server's review, the one approval and
 * the creation. The dialog shows the state; every step that talks to the
 * server is here. Closing the dialog never stops what the server already does.
 */
import {
  getCanonicalServer,
  isCurrentCanonicalServer,
  listCanonicalServers,
  type CanonicalServer,
} from "../api/registry";
import {
  approveCreation,
  draftRecipe,
  readCreation,
  reviewCreation,
  tryCreation,
  type ApplicationTrial,
  type CreationOperation,
  type CreationPlan,
  type OwnApplicationDocument,
  type RecipeDraft,
  type RecipeQuestion,
  type RecipeSource,
} from "../api/ownApplicationCreation";
import {
  listServiceApplications,
  type OwnApplicationProfile,
} from "../api/services";
import { homeChangeRefusalText } from "../api/errors";
import { tr } from "../i18n.svelte";
import {
  blockingReasons,
  changedRows,
  creationDocument,
  creationProfile,
  creationReason,
  draftAnswers,
  draftBlocked,
  fieldQuestions,
  initialAnswers,
  isApplicationProblem,
  isNameProblem,
  needsNewReview,
  noTrialReason,
  reasonCodeOf,
  requestProblem,
  REVIEW_LIFETIME_MS,
  shortNameOf,
  technicalDetail,
  validShortName,
  type CreationAnswers,
} from "./own-application-creation";

export type SetupStage =
  | "find"
  /** Not possible here, with the reasons. */
  | "blocked"
  | "answers"
  | "checking"
  | "plan"
  /** The server starts the application once in isolation. */
  | "trying"
  | "creating"
  /** Approved and refused or failed; the way on is a new review. */
  | "failed"
  | "done";

interface Reviewed {
  jobId: string;
  digest: string;
  plan: CreationPlan;
  profile?: OwnApplicationProfile;
  /** The server can try the application before the person confirms. */
  triable: boolean;
  /** When this page received it: the server's own time decides at the approval. */
  at: number;
}

/** How a trial ended: with what the server saw, or why there is nothing. */
export type TrialEnd = { found: ApplicationTrial } | { missing: string };

const POLL_MS = 1500;
const PAGE_POLL_MS = 4000;
/** The application reaches the inventory with the server's next report. */
const PAGE_WAIT_MS = 3 * 60 * 1000;
/** The server ends a trial before this; then the page stops waiting too. */
const TRIAL_WAIT_MS = 16 * 60 * 1000;
const TRIAL_SERVER_LOOK_MS = 15 * 1000;

const pause = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

/** Servers with a homelab on them that an application can go to. */
function runsHomelab(server: CanonicalServer): boolean {
  return isCurrentCanonicalServer(server) && Boolean(server.kit_deployment_id);
}

export function serverReachable(server: CanonicalServer): boolean {
  return server.mutations_allowed;
}

export class OwnApplicationSetup {
  stage = $state<SetupStage>("find");
  busy = $state(false);
  /** What went wrong in the shown step, in the person's words. */
  problem = $state("");
  detail = $state<string | null>(null);
  /** The name is the problem, so its field is the way on. */
  nameProblem = $state(false);
  /** The application itself is the problem, so the wish is a way on. */
  wishHelps = $state(false);

  servers = $state<CanonicalServer[] | null>(null);
  serversFailed = $state(false);
  serverId = $state("");

  draft = $state.raw<RecipeDraft | null>(null);
  answers = $state<CreationAnswers | null>(null);
  /** Every question asked so far: an answered one leaves the next draft. */
  questions = $state.raw<RecipeQuestion[]>([]);

  document = $state.raw<OwnApplicationDocument | null>(null);
  reviewed = $state.raw<Reviewed | null>(null);
  /** The lines that differ from the plan shown before. */
  changed = $state.raw<string[]>([]);
  /** Why there is a plan to look at again. */
  notice = $state("");
  expired = $state(false);
  /** What the trial of the shown plan found; a changed application has none. */
  trial = $state.raw<TrialEnd | null>(null);
  /** The server that tries the application is not connected right now. */
  trialOffline = $state(false);
  connectionLost = $state(false);
  /** The page of the created application, once the server reported it. */
  pageHref = $state("");

  #source: RecipeSource | null = null;
  #ignoreProven = false;
  #expiry: ReturnType<typeof setTimeout> | undefined;
  /** Raised by everything that makes an earlier answer meaningless. */
  #turn = 0;
  #watched: { serverId: string; jobId: string } | null = null;
  /** A trial that has not ended for all this page knows. */
  #trialJob = "";

  readonly server = $derived(
    this.servers?.find((server) => server.id === this.serverId),
  );
  readonly appName = $derived(
    this.answers?.displayName.trim() ||
      this.draft?.recipe.profile.display_name ||
      this.draft?.recipe.display_name ||
      "",
  );
  /** The server works on something the person waits for. */
  readonly working = $derived(
    this.stage === "checking" ||
      this.stage === "trying" ||
      this.stage === "creating",
  );
  /** The dialog was closed while a step was running. */
  #left = $state(false);
  /** There is something to come back to: a running step or the plan it led to. */
  readonly kept = $derived(
    this.working || (this.#left && this.stage === "plan"),
  );

  /** The dialog closes; a running step goes on and its plan waits. */
  leave(): void {
    this.#left = this.working;
  }

  /** Opens the search again unless there is something to come back to. */
  begin(): void {
    if (!this.kept) this.search();
    this.#left = false;
    void this.loadServers();
  }

  search(): void {
    this.#reset();
    this.stage = "find";
    this.draft = null;
    this.answers = null;
  }

  dispose(): void {
    this.#turn += 1;
    clearTimeout(this.#expiry);
  }

  async loadServers(): Promise<void> {
    this.serversFailed = false;
    try {
      const servers = (await listCanonicalServers()).filter(runsHomelab);
      this.servers = servers;
      if (!servers.some((server) => server.id === this.serverId)) {
        this.serverId = (servers.find(serverReachable) ?? servers[0])?.id ?? "";
      }
    } catch {
      this.serversFailed = !this.servers;
    }
  }

  /** Reads what one application or one Compose text needs. */
  async choose(source: RecipeSource, ignoreProven = false): Promise<void> {
    if (this.busy) return;
    this.#reset();
    this.#source = source;
    this.#ignoreProven = ignoreProven;
    const turn = this.#turn;
    this.busy = true;
    try {
      const draft = await draftRecipe(
        source,
        ignoreProven ? { ignore_proven: true } : {},
      );
      if (turn !== this.#turn) return;
      this.draft = draft;
      this.answers = initialAnswers(draft.recipe);
      this.questions = fieldQuestions(draft.recipe);
      this.stage = draftBlocked(draft) ? "blocked" : "answers";
    } catch (error) {
      if (turn !== this.#turn) return;
      this.problem =
        "compose" in source &&
        reasonCodeOf(error) === "app_recipe_source_refused"
          ? tr("ui.ownApp.create.compose.refused")
          : requestProblem(error, false);
      this.detail = "compose" in source ? technicalDetail(error) : null;
    } finally {
      if (turn === this.#turn) this.busy = false;
    }
  }

  /** Leaves the setup that ran here before for the published one. */
  usePublicTemplate(): Promise<void> {
    return this.#source ? this.choose(this.#source, true) : Promise.resolve();
  }

  /** Drafts the document from the answers and lets the server plan it. */
  async plan(): Promise<void> {
    if (this.busy || !this.answers || !this.draft || !this.#source) return;
    const { answers } = this;
    if (!validShortName(shortNameOf(answers, this.draft.recipe))) {
      this.#clearProblem();
      this.nameProblem = true;
      this.problem = tr("ui.ownApp.create.shortName.invalid");
      return;
    }
    this.#reset();
    const turn = this.#turn;
    this.busy = true;
    try {
      const draft = await draftRecipe(this.#source, {
        ...draftAnswers(answers, this.draft.recipe, this.questions),
        ...(this.#ignoreProven ? { ignore_proven: true } : {}),
      });
      if (turn !== this.#turn) return;
      const asked = new Set(this.questions.map((question) => question.id));
      const open = fieldQuestions(draft.recipe).filter(
        (question) => !asked.has(question.id),
      );
      this.questions = [...this.questions, ...open];
      if (!draft.recipe.document || draftBlocked(draft)) {
        // The answers led here, so the person can still change them.
        this.problem =
          draft.fit === "needs_answers"
            ? tr("ui.ownApp.create.missingAnswers")
            : blockingReasons(draft).join(" ") ||
              tr("ui.ownApp.create.reason.secrets");
        this.wishHelps = draft.fit !== "needs_answers";
        return;
      }
      this.draft = {
        ...draft,
        // The questions of the first draft decide which choices are offered.
        recipe: { ...draft.recipe, questions: this.draft.recipe.questions },
      };
      this.document = creationDocument(draft.recipe.document, answers);
      this.busy = false;
      await this.#review();
    } catch (error) {
      if (turn !== this.#turn) return;
      this.problem =
        reasonCodeOf(error) === "app_recipe_source_refused"
          ? tr("ui.ownApp.create.answerRefused")
          : requestProblem(error, false);
      this.detail = technicalDetail(error);
    } finally {
      if (turn === this.#turn) this.busy = false;
    }
  }

  /** Back to the answers; the shown plan is given up. */
  change(): void {
    this.#reset();
    this.stage = "answers";
  }

  /** Asks the server for a new plan of the same application. */
  recheck(): Promise<void> {
    return this.#review(this.reviewed?.plan);
  }

  /**
   * Lets the server start the planned application once in isolation. It ends
   * at the plan again, with what the server saw or why there is no result.
   */
  async tryFirst(): Promise<void> {
    const { document, reviewed } = this;
    if (!document || !reviewed?.triable || this.busy) return;
    this.#clearProblem();
    this.notice = "";
    this.changed = [];
    this.trial = null;
    this.trialOffline = false;
    const turn = ++this.#turn;
    this.stage = "trying";
    try {
      if (!this.#trialJob) {
        const key = crypto.randomUUID();
        const started = await this.#atCurrentRevision((revision) =>
          tryCreation(this.serverId, revision, document, key),
        );
        if (turn !== this.#turn) return;
        this.#trialJob = started.job_id;
      }
      await this.#watchTrial(turn);
    } catch (error) {
      if (turn !== this.#turn) return;
      this.#endTrial({
        missing:
          homeChangeRefusalText(error) ?? noTrialReason(reasonCodeOf(error)),
      });
    }
  }

  /** Back to the plan without waiting; the server ends the trial by itself. */
  leaveTrial(): void {
    if (this.stage !== "trying") return;
    this.#turn += 1;
    this.connectionLost = false;
    this.stage = "plan";
  }

  /** The person confirms exactly the plan they see. */
  async approve(): Promise<void> {
    const { reviewed } = this;
    if (!reviewed || this.busy || this.expired) return;
    this.#clearProblem();
    this.notice = "";
    const turn = ++this.#turn;
    clearTimeout(this.#expiry);
    this.stage = "creating";
    try {
      const started = await this.#atCurrentRevision((revision) =>
        approveCreation(
          this.serverId,
          revision,
          reviewed.jobId,
          reviewed.digest,
          reviewed.plan,
        ),
      );
      if (turn !== this.#turn) return;
      await this.#watchCreation(started.job_id, turn);
    } catch (error) {
      if (turn !== this.#turn) return;
      if (needsNewReview(reasonCodeOf(error))) {
        await this.#review(reviewed.plan);
        return;
      }
      // The plan still stands; approving it twice starts it once.
      this.stage = "plan";
      this.#watchExpiry(reviewed.at);
      this.problem = requestProblem(error, true);
      this.detail = technicalDetail(error);
    }
  }

  /** Looks again at a trial or creation the page lost sight of. */
  async watchAgain(): Promise<void> {
    if (!this.connectionLost) return;
    if (this.stage === "trying") {
      await this.#watchTrial(++this.#turn);
    } else if (this.#watched) {
      await this.#watchCreation(this.#watched.jobId, ++this.#turn);
    }
  }

  async #watchTrial(turn: number): Promise<void> {
    this.connectionLost = false;
    const watching = setInterval(() => {
      void getCanonicalServer(this.serverId).then(
        (server) => {
          if (turn === this.#turn) {
            this.trialOffline = !serverReachable(server);
          }
        },
        // The wait itself notices a lost connection.
        () => {},
      );
    }, TRIAL_SERVER_LOOK_MS);
    const until = Date.now() + TRIAL_WAIT_MS;
    const done = await this.#settled(this.#trialJob, turn, until);
    clearInterval(watching);
    if (turn !== this.#turn) return;
    if (!done && Date.now() < until) {
      this.connectionLost = true;
      return;
    }
    this.#trialJob = "";
    const found = done?.status === "completed" ? done.result?.trial : undefined;
    this.#endTrial(
      found
        ? { found }
        : {
            missing: noTrialReason(
              done?.result?.reason_code || done?.error || "",
            ),
          },
    );
  }

  #endTrial(trial: TrialEnd): void {
    this.trial = trial;
    this.trialOffline = false;
    this.stage = "plan";
  }

  async #review(before?: CreationPlan): Promise<void> {
    const { document, answers, draft } = this;
    if (!document || !answers || !draft) return;
    this.#clearProblem();
    clearTimeout(this.#expiry);
    const turn = ++this.#turn;
    this.busy = false;
    this.notice = "";
    this.changed = [];
    this.stage = "checking";
    let code = "";
    try {
      const key = crypto.randomUUID();
      const started = await this.#atCurrentRevision((revision) =>
        reviewCreation(
          this.serverId,
          revision,
          document,
          creationProfile(draft.recipe, answers),
          key,
        ),
      );
      const done = await this.#settled(started.job_id, turn);
      if (turn !== this.#turn) return;
      const answer = done?.result;
      if (
        done?.status === "completed" &&
        answer?.outcome === "reviewed" &&
        answer.review_digest &&
        answer.creation
      ) {
        this.reviewed = {
          jobId: done.job_id,
          digest: answer.review_digest,
          plan: answer.creation,
          profile: done.profile,
          triable: done.trial_available === true,
          at: Date.now(),
        };
        this.#watchExpiry(this.reviewed.at);
        if (before) {
          this.changed = changedRows(before, answer.creation);
          this.notice = tr(
            this.changed.length > 0
              ? "ui.ownApp.create.plan.changed"
              : "ui.ownApp.create.plan.same",
          );
        }
        this.stage = "plan";
        return;
      }
      code = done ? answer?.reason_code || done.error || "" : "";
      this.problem = creationReason(code, false);
    } catch (error) {
      if (turn !== this.#turn) return;
      code = reasonCodeOf(error);
      this.problem = requestProblem(error, false);
      this.detail = technicalDetail(error);
    }
    this.nameProblem = isNameProblem(code);
    this.wishHelps = isApplicationProblem(code);
    this.stage = "answers";
  }

  async #watchCreation(jobId: string, turn: number): Promise<void> {
    this.#watched = { serverId: this.serverId, jobId };
    this.connectionLost = false;
    this.stage = "creating";
    const done = await this.#settled(jobId, turn);
    if (turn !== this.#turn) return;
    if (!done) {
      this.connectionLost = true;
      return;
    }
    if (done.status === "completed" && done.result?.outcome === "created") {
      this.stage = "done";
      await this.#findPage(done, turn);
      return;
    }
    const code = done.result?.reason_code || done.error || "";
    this.nameProblem = isNameProblem(code);
    this.wishHelps = isApplicationProblem(code);
    this.problem = creationReason(code, true);
    this.stage = "failed";
  }

  /** Waits for the server's next report to name the page of the application. */
  async #findPage(created: CreationOperation, turn: number): Promise<void> {
    const until = Date.now() + PAGE_WAIT_MS;
    while (turn === this.#turn && Date.now() < until) {
      try {
        const page = (await listServiceApplications()).find(
          (application) =>
            application.server_id === created.server_id &&
            application.components.some(
              (component) => component.own_application?.name === created.name,
            ),
        );
        if (page && turn === this.#turn) {
          this.pageHref = `/services/${encodeURIComponent(page.application_id)}`;
          return;
        }
      } catch {
        // The next look tries again; the application runs either way.
      }
      await pause(PAGE_POLL_MS);
    }
  }

  /**
   * The finished step, or null when the page can no longer reach Homelab or has
   * waited long enough.
   */
  async #settled(
    jobId: string,
    turn: number,
    until = Infinity,
  ): Promise<CreationOperation | null> {
    let missed = 0;
    while (turn === this.#turn && Date.now() < until) {
      try {
        const operation = await readCreation(this.serverId, jobId);
        if (!["queued", "running"].includes(operation.status)) return operation;
        missed = 0;
      } catch {
        if (++missed > 8) return null;
      }
      await pause(POLL_MS);
    }
    return null;
  }

  /**
   * The server refuses a request that names an older state of it. The state
   * changes with every report, so it is read just before; one report in
   * between is answered once.
   */
  async #atCurrentRevision<T>(
    request: (revision: number) => Promise<T>,
  ): Promise<T> {
    const read = async () =>
      (await getCanonicalServer(this.serverId)).inventory_revision;
    try {
      return await request(await read());
    } catch (error) {
      if (reasonCodeOf(error) !== "inventory_revision_stale") throw error;
      return request(await read());
    }
  }

  #watchExpiry(since: number): void {
    clearTimeout(this.#expiry);
    this.expired = false;
    this.#expiry = setTimeout(
      () => (this.expired = true),
      Math.max(0, since + REVIEW_LIFETIME_MS - Date.now()),
    );
  }

  #clearProblem(): void {
    this.problem = "";
    this.detail = null;
    this.nameProblem = false;
    this.wishHelps = false;
  }

  #reset(): void {
    this.#turn += 1;
    clearTimeout(this.#expiry);
    this.#clearProblem();
    this.busy = false;
    this.document = null;
    this.reviewed = null;
    this.changed = [];
    this.notice = "";
    this.expired = false;
    this.trial = null;
    this.trialOffline = false;
    this.#trialJob = "";
    this.connectionLost = false;
    this.pageHref = "";
    this.#watched = null;
  }
}
