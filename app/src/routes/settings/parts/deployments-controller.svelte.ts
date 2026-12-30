import { goto } from "$app/navigation";
import { parseApiError } from "#lib/api/errors.js";
import { getJob } from "#lib/api/jobs.js";
import {
  applyOrphanCleanup,
  COPIES_WARNING_VERSION,
  destroyStack,
  guardServersFromDestroyError,
  homeAddressKeptFromResult,
  isModernDeployment,
  keptAddressFromDestroyError,
  listKitDeployments,
  modernTeardownFromResult,
  offlineServersFromDestroyError,
  planOrphanCleanup,
  serverDispositionFromDestroyError,
  type KitDeployment,
  type ModernTeardownServer,
  type OfflineStackServer,
  type ServerDisposition,
} from "#lib/api/stacks.js";
import { recheckPageAccount } from "#lib/auth/account-change.svelte.js";
import { isSessionRenewalPending } from "#lib/auth/session-renewal.svelte.js";
import { tr } from "#lib/i18n.svelte.js";
import { toast } from "#lib/stores/toast.js";
import {
  admissionRefusalServers,
  formatDeleteDescription,
  isBeingRemoved,
  isRemoved,
  modernFailureMessage,
  modernReasonLabels,
  REMOVAL_FOLLOW_LIMIT_MS,
  REMOVAL_FOLLOW_MS,
  resolveServerDisposition,
  type ModernJobState,
} from "./deletion-helpers.js";

export interface StackTransferRequest {
  mode: "import" | "export";
  deploymentId?: string;
}

export class DeploymentsController {
  // Deployment deletion lives here, not on the dashboard: it is a deliberate,
  // confirmed action rather than a control the operator meets on every visit.
  // The homelab name: generated as "homelab" at creation time, so the owner
  // needs a way to set the name they actually use. It titles the dashboard.
  // The API distinguishes two states the card must not conflate: a 404 (no
  // homelab provisioned at all) and a legal `homelab: null` alongside existing
  // deployments (pre-backfill lanes, PocketBase-only self-host).

  deployments = $state<KitDeployment[]>([]);
  /** Import or export of a stack specification, opened from its settings row. */
  transfer = $state<StackTransferRequest | null>(null);
  deploymentsLoading = $state(false);
  deploymentsError = $state<string | null>(null);
  deleteCandidate = $state<KitDeployment | null>(null);
  deleteConfirmName = $state("");
  // Exact non-legacy home ID for which the owner explicitly ticked the advance
  // Home Assistant copies warning in this dialog opening. Cleared on open,
  // cancel, target switch, correction, failure, and dispatch so an earlier tick
  // is never preselected or reused.
  copiesWarningAcknowledgedForId = $state<string | null>(null);
  deletingDeployment = $state(false);
  deleteError = $state<string | null>(null);
  // Servers of the stack that stopped answering; the owner confirms them gone
  // in a second step, after the API asked for it.
  offlineServers = $state<OfflineStackServer[]>([]);
  // The owner detached every one of them: the homelab goes on there, and only
  // its entry here is deleted.
  detachedHome = $derived(
    this.offlineServers.length > 0 &&
      this.offlineServers.every((server) => server.disconnected),
  );
  // The homelab goes on at a detached server and keeps its kombify.me address,
  // unless the owner says that this server is gone as well.
  keptAddress = $state({ kept: false, releasable: false });
  releaseAddress = $state(false);
  // What the backend says the deletion does to the servers, after it refused
  // a deletion whose dialog said the opposite; null while the page's own
  // reading of the homelab stands.
  correctedDisposition = $state<ServerDisposition | null>(null);
  // A Modern Homelab is deleted by one job across its two servers; the dialog
  // follows it and shows per server what was removed and what is left.
  modernJobId = $state<string | null>(null);
  modernJobState = $state<ModernJobState>(null);
  // The deletion waits for another operation of the homelab (a deploy) to end.
  modernWaiting = $state(false);
  modernTeardown = $state<ModernTeardownServer[]>([]);
  modernAddressKept = $state(false);

  listedDeployments = $derived(
    this.deployments.filter((deployment) => !isRemoved(deployment)),
  );
  copiesWarningAcknowledged = $derived(
    this.deleteCandidate !== null &&
      !this.deleteCandidate.legacy &&
      this.copiesWarningAcknowledgedForId === this.deleteCandidate.id,
  );
  deleteConfirmed = $derived(
    this.deleteCandidate !== null &&
      this.deleteConfirmName.trim() ===
        (this.deleteCandidate?.name ?? "").trim() &&
      (this.deleteCandidate.legacy || this.copiesWarningAcknowledged),
  );

  setCopiesWarningAcknowledged = (checked: boolean): void => {
    const candidate = this.deleteCandidate;
    if (!candidate || candidate.legacy || this.deletingDeployment) {
      this.copiesWarningAcknowledgedForId = null;
      return;
    }
    this.copiesWarningAcknowledgedForId = checked ? candidate.id : null;
  };

  private modernPoll: ReturnType<typeof setTimeout> | null = null;
  private removalWatch = new Map<string, string>();
  private removalPoll: ReturnType<typeof setTimeout> | null = null;
  private removalFollowSince = 0;
  private removalStopped = false;

  serverDisposition = (deployment: KitDeployment): ServerDisposition =>
    resolveServerDisposition(deployment, this.correctedDisposition);

  deleteDescription = (deployment: KitDeployment): string =>
    formatDeleteDescription(deployment, {
      detachedHome: this.detachedHome,
      offlineServers: this.offlineServers,
      correctedDisposition: this.correctedDisposition,
    });

  openTransfer = (next: StackTransferRequest): void => {
    this.transfer = next;
  };

  closeTransfer = (): void => {
    this.transfer = null;
  };

  completeTransfer = (result: {
    jobId: string;
    kitDeploymentId: string;
  }): void => {
    this.transfer = null;
    void goto(
      `/stacks/creating?job_id=${encodeURIComponent(result.jobId)}&stack_id=${encodeURIComponent(result.kitDeploymentId)}`,
    );
  };

  loadDeployments = async (): Promise<void> => {
    this.deploymentsLoading = true;
    this.deploymentsError = null;
    try {
      this.deployments = await listKitDeployments();
    } catch (err) {
      this.deploymentsError =
        parseApiError(err).message || tr("ui.settings.failedToLoadDeployments");
      this.deployments = [];
    } finally {
      this.deploymentsLoading = false;
    }
    this.followRemovals();
  };

  private followRemovals(): void {
    if (this.removalStopped) return;
    for (const deployment of this.deployments) {
      if (isBeingRemoved(deployment)) {
        this.removalWatch.set(deployment.id, deployment.name);
      }
    }
    let removedAny = false;
    for (const [id, name] of Array.from(this.removalWatch)) {
      const current = this.deployments.find(
        (deployment) => deployment.id === id,
      );
      if (!current || isRemoved(current)) {
        this.removalWatch.delete(id);
        removedAny = true;
        toast.success(tr("settings.homelabRemoved", { name }));
      } else if (!isBeingRemoved(current)) {
        // Back to a state of its own (a failed removal): the row says so.
        this.removalWatch.delete(id);
      }
    }
    if (removedAny && this.listedDeployments.length === 0) {
      // The last home is gone: lead on to where a new one starts.
      void goto("/");
      return;
    }
    if (this.removalPoll) clearTimeout(this.removalPoll);
    this.removalPoll = null;
    if (this.removalWatch.size === 0) {
      this.removalFollowSince = 0;
      return;
    }
    this.removalFollowSince ||= Date.now();
    if (Date.now() - this.removalFollowSince > REMOVAL_FOLLOW_LIMIT_MS) return;
    this.removalPoll = setTimeout(async () => {
      this.removalPoll = null;
      if (this.removalStopped) return;
      try {
        const next = await listKitDeployments();
        if (this.removalStopped) return;
        this.deployments = next;
      } catch {
        // A failed read keeps what is shown; the next read shows the state.
      }
      if (!this.removalStopped) this.followRemovals();
    }, REMOVAL_FOLLOW_MS);
  }

  openDeleteConfirm = (deployment: KitDeployment): void => {
    if (deployment.demo_anchor) return;
    this.deleteCandidate = deployment;
    this.deleteConfirmName = "";
    this.copiesWarningAcknowledgedForId = null;
    this.deleteError = null;
    this.offlineServers = [];
    this.keptAddress = { kept: false, releasable: false };
    this.releaseAddress = false;
    this.correctedDisposition = null;
  };

  cancelDelete = (): void => {
    if (this.deletingDeployment) return;
    // Closing while a Modern deletion runs only stops following it here; the
    // job continues on the servers.
    const followed = this.modernJobId !== null;
    this.stopModernPoll();
    this.deleteCandidate = null;
    this.deleteConfirmName = "";
    this.copiesWarningAcknowledgedForId = null;
    this.deleteError = null;
    this.offlineServers = [];
    if (followed) void this.loadDeployments();
  };

  private stopModernPoll(): void {
    if (this.modernPoll) clearTimeout(this.modernPoll);
    this.modernPoll = null;
    this.modernJobId = null;
    this.modernJobState = null;
    this.modernWaiting = false;
    this.modernTeardown = [];
    this.modernAddressKept = false;
  }

  private async followModernDeletion(
    jobId: string,
    name: string,
  ): Promise<void> {
    this.modernPoll = null;
    try {
      const job = await getJob(jobId);
      if (this.modernJobId !== jobId) return;
      this.modernTeardown = modernTeardownFromResult(job.result);
      this.modernAddressKept = homeAddressKeptFromResult(job.result);
      this.modernWaiting = job.wait_reason === "waiting_stack_execution";
      const state = (job.state ?? "").trim().toLowerCase();
      if (state === "completed") {
        this.modernJobState = "completed";
        toast.success(tr("settings.homelabRemoved", { name }));
        void this.loadDeployments();
        return;
      }
      if (["failed", "error", "cancelled", "canceled"].includes(state)) {
        this.modernJobState = "failed";
        this.modernWaiting = false;
        this.copiesWarningAcknowledgedForId = null;
        this.deleteError = modernFailureMessage(
          this.modernTeardown,
          job.reason_code,
          admissionRefusalServers(job.result),
        );
        return;
      }
    } catch {
      // A failed read leaves the deletion running; the next read shows it.
      if (this.modernJobId !== jobId) return;
    }
    this.modernPoll = setTimeout(
      () => void this.followModernDeletion(jobId, name),
      2500,
    );
  }

  confirmDelete = async (): Promise<void> => {
    const target = this.deleteCandidate;
    if (!target || this.deletingDeployment || !this.deleteConfirmed) return;
    this.deletingDeployment = true;
    this.deleteError = null;
    let jobAccepted = false;
    try {
      if (target.legacy) {
        const plan = await planOrphanCleanup(target.id);
        if (plan.candidates.length === 0) {
          throw new Error(
            plan.warnings?.[0] || tr("ui.settings.thisEntryIsNotVerified"),
          );
        }
        await applyOrphanCleanup(plan.digest, target.id);
      } else {
        // Confirm the browser session still belongs to the account that opened
        // this page before dispatching a personal acknowledgement.
        try {
          await recheckPageAccount("decision");
        } catch (cause) {
          this.copiesWarningAcknowledgedForId = null;
          this.deleteError = tr(
            isSessionRenewalPending(cause)
              ? "ui.homeAssistantMove.notTaken"
              : "ui.homeAssistantMove.accountUnverified",
          );
          return;
        }
        if (
          this.removalStopped ||
          this.deleteCandidate?.id !== target.id ||
          this.deleteCandidate.legacy ||
          this.copiesWarningAcknowledgedForId !== target.id ||
          this.deleteConfirmName.trim() !== target.name.trim()
        ) {
          this.copiesWarningAcknowledgedForId = null;
          return;
        }
        const accepted = await destroyStack(target.id, {
          confirmServerIds: this.offlineServers.map((server) => server.id),
          releaseAddress: this.keptAddress.releasable && this.releaseAddress,
          serverDisposition: this.serverDisposition(target),
          copiesWarningVersion: COPIES_WARNING_VERSION,
        });
        jobAccepted = Boolean(accepted?.job_id);
        if (isModernDeployment(target) && accepted?.job_id) {
          if (this.modernPoll) clearTimeout(this.modernPoll);
          this.offlineServers = [];
          this.copiesWarningAcknowledgedForId = null;
          this.modernJobId = accepted.job_id;
          this.modernJobState = "running";
          void this.followModernDeletion(accepted.job_id, target.name);
          return;
        }
      }
      const removedName = target.name;
      this.deleteCandidate = null;
      this.deleteConfirmName = "";
      this.copiesWarningAcknowledgedForId = null;
      this.offlineServers = [];
      // An accepted job has only started: nothing is removed yet.
      toast.success(
        tr(
          jobAccepted
            ? "ui.settings.modernDelete.runningTitle"
            : "settings.homelabRemoved",
          {
            name: removedName,
          },
        ),
      );
      await this.loadDeployments();
    } catch (err) {
      // Any refused or failed destroy response invalidates the prior warning
      // tick so a subsequent attempt requires fresh explicit acknowledgement.
      this.copiesWarningAcknowledgedForId = null;
      const parsed = parseApiError(err);
      const gone = offlineServersFromDestroyError(parsed.details);
      const outdated = guardServersFromDestroyError(parsed.details);
      const actual = serverDispositionFromDestroyError(parsed.details);
      if (actual) {
        // Nothing was changed: the dialog said the opposite of what the
        // deletion does to the servers. Show the right text and ask again.
        this.stopModernPoll();
        this.correctedDisposition = actual;
        this.offlineServers = [];
        this.deleteConfirmName = "";
        this.deleteError = tr("ui.settings.deleteBody.corrected");
      } else if (outdated.length > 0) {
        // Nothing was changed: an older Guard cannot remove the link.
        this.offlineServers = [];
        this.deleteError = tr("stack.link.failed.guard", {
          server: outdated.map((server) => server.name).join(", "),
        });
      } else if (gone.length > 0) {
        // Nothing was removed: show the offline servers (again, when one more
        // went silent after the first confirmation) and let the owner say they
        // are gone.
        this.offlineServers = gone;
        this.keptAddress = keptAddressFromDestroyError(parsed.details);
        this.deleteError = null;
      } else {
        // A confirmed server that reported again is no longer offline: the
        // stack is removed through its node, so the first step starts over.
        // A Modern refusal (home server not connected, the cloud's last
        // Apply unreported, StackKits too old) says why in the person's
        // language.
        this.offlineServers = [];
        const reason = (parsed.details as { reason_code?: unknown } | undefined)
          ?.reason_code;
        this.deleteError =
          (typeof reason === "string"
            ? modernReasonLabels[reason]?.()
            : undefined) ||
          parsed.message ||
          tr("ui.settings.deletionFailed");
      }
    } finally {
      this.deletingDeployment = false;
    }
  };

  destroy = (): void => {
    this.removalStopped = true;
    this.copiesWarningAcknowledgedForId = null;
    if (this.modernPoll) clearTimeout(this.modernPoll);
    if (this.removalPoll) clearTimeout(this.removalPoll);
  };
}

export function createDeploymentsController(): DeploymentsController {
  return new DeploymentsController();
}
