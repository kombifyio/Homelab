import { untrack } from "svelte";
import { fromStore } from "svelte/store";
import { replaceState } from "$app/navigation";
import { page } from "$app/state";
import { parseApiError } from "#lib/api/errors.js";
import { listCanonicalServers } from "#lib/api/registry.js";
import { listKitDeployments } from "#lib/api/stacks.js";
import { listStackKits, type StackKitInfo } from "#lib/api/unifier.js";
import { recheckPageAccount } from "#lib/auth/account-change.svelte.js";
import {
  homelabJoinTargets,
  homelabServerChoices,
  refusedState,
  type HomelabJoinTarget,
  type HomelabServerChoice,
  type HomelabServerSelection,
} from "#lib/creation/homelab-servers.js";
import { tr } from "#lib/i18n.svelte.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import { homeChangesRefused, loadFeatures } from "#lib/stores/features.js";
import { TARGET_PREFIX } from "./flow-helpers.js";

export interface ServerSelectionOptions {
  chooseServer: boolean;
  getPreferredServerId: () => string;
}

// -- the person's existing servers, chosen on the Server step ---------------
// The choice is part of the address (`?target=server:<id>`, or
// `?target=new` for a new server), so a reload keeps it; it is replaced, not
// pushed, since the step owns the history.
export class ServerSelectionController {
  private readonly homeChangesRefusedStore = fromStore(homeChangesRefused);
  private homelabRequested = false;

  readonly homelab: HomelabServerSelection | undefined;

  enrolledServers = $state<HomelabServerChoice[]>([]);
  runningDeployments = $state(new Set<string>());
  deploymentNames = $state(new Map<string, string>());
  deploymentGoals = $state(new Map<string, string[]>());
  homelabLoading = $state(false);
  homelabFailed = $state(false);
  homelabNotice = $state("");
  selectedServerId = $state("");
  newServerChosen = $state(false);
  // A chosen server without a StackKit may join one of the running
  // deployments instead (`?join=<deployment>`); the address keeps the choice.
  joinTargets = $state<HomelabJoinTarget[]>([]);
  joinDeploymentId = $state("");

  constructor(private readonly options: ServerSelectionOptions) {
    this.homelabLoading = options.chooseServer;
    this.newServerChosen = untrack(
      () => page.url.searchParams.get("target") === "new",
    );
    this.selectedServerId = untrack(() => {
      const target = page.url.searchParams.get("target") ?? "";
      return target.startsWith(TARGET_PREFIX)
        ? target.slice(TARGET_PREFIX.length).trim()
        : "";
    });
    this.joinDeploymentId = untrack(
      () => page.url.searchParams.get("join") ?? "",
    );

    this.homelab = options.chooseServer
      ? createHomelabSelectionAdapter(this)
      : undefined;
  }

  readonly currentUrl = $derived(page.shallow?.url ?? page.url);

  // Without a plan a running homelab takes nothing more; its server stays
  // visible with the reason, and a new or an empty server stays free.
  readonly changeRefused = $derived(
    refusedState(this.homeChangesRefusedStore.current),
  );

  readonly homelabServers = $derived(
    this.enrolledServers.map((server) =>
      this.changeRefused &&
      server.state === "ready" &&
      server.deploymentId &&
      this.runningDeployments.has(server.deploymentId)
        ? { ...server, state: this.changeRefused }
        : server,
    ),
  );

  readonly homeRefused = $derived(
    this.changeRefused !== undefined &&
      this.homelabServers.some((server) => server.state === this.changeRefused),
  );

  // Explicit server target from `?target=server:<id>` or `?server=<id>` while
  // the person has not explicitly chosen a new server.
  get requestedServerId(): string {
    return this.newServerChosen
      ? ""
      : this.selectedServerId || this.options.getPreferredServerId().trim();
  }

  readonly chosenServer = $derived(
    this.selectedServerId
      ? this.homelabServers.find(
          (server) =>
            server.id === this.selectedServerId && server.state === "ready",
        )
      : undefined,
  );

  // An explicit server target that cannot be used must not silently rebind to
  // another server or fall through to a new server.
  get selectionRequired(): boolean {
    return Boolean(
      this.options.chooseServer &&
        !this.homelabLoading &&
        !this.newServerChosen &&
        this.requestedServerId &&
        !this.chosenServer,
    );
  }

  readonly chosenDeployment = $derived(this.chosenServer?.deploymentId);

  readonly joinTarget = $derived(
    this.chosenServer &&
      this.chosenServer.state === "ready" &&
      !this.chosenDeployment &&
      !this.changeRefused &&
      this.joinTargets.some((target) => target.id === this.joinDeploymentId)
      ? this.joinDeploymentId
      : "",
  );

  // Adding use cases goes through the deployment the chosen server runs or
  // joins, and the last button names that. A chosen server without a
  // deployment founds its first homelab instead — also after a homelab was
  // deleted and its enrolled server stayed behind — so it keeps the
  // "Create homelab" button.
  readonly addsToHomelab = $derived(
    Boolean(this.chosenDeployment) || Boolean(this.joinTarget),
  );

  selectJoin(id: string): void {
    this.joinDeploymentId = id;
    const url = new URL(this.currentUrl.href);
    if (id) url.searchParams.set("join", id);
    else url.searchParams.delete("join");
    if (url.href !== this.currentUrl.href) {
      void replaceState(`${url.pathname}${url.search}${url.hash}`, page.state);
    }
  }

  private isUsable(id: string): boolean {
    return this.homelabServers.some(
      (server) => server.id === id && server.state === "ready",
    );
  }

  selectServer(id: string): void {
    if (id && !this.isUsable(id)) return;
    // A join chosen for one server never carries over to another.
    if (id !== this.selectedServerId) this.joinDeploymentId = "";
    this.selectedServerId = id;
    this.newServerChosen = id === "";
    this.homelabNotice = "";
    const url = new URL(this.currentUrl.href);
    url.searchParams.set("target", id ? `${TARGET_PREFIX}${id}` : "new");
    if (!this.joinDeploymentId) url.searchParams.delete("join");
    if (url.href !== this.currentUrl.href) {
      void replaceState(`${url.pathname}${url.search}${url.hash}`, page.state);
    }
  }

  async loadHomelabServers(): Promise<void> {
    this.homelabLoading = true;
    this.homelabFailed = false;
    this.homelabNotice = "";
    try {
      const [deployments, servers, kits] = await Promise.all([
        listKitDeployments(),
        listCanonicalServers(),
        // Without the catalog no join is offered; the rest still works.
        listStackKits().catch((): StackKitInfo[] => []),
        // What this account may change decides which server comes first.
        loadFeatures(),
      ]);
      await recheckPageAccount();
      this.runningDeployments = new Set(
        deployments
          .filter(
            (deployment) =>
              (deployment.status ?? deployment.state) === "running",
          )
          .map((deployment) => deployment.id),
      );
      this.joinTargets = homelabJoinTargets(deployments, kits);
      const stackkits = new Map(
        deployments.map((deployment) => [
          deployment.id,
          deployment.stackkit_id ?? "",
        ]),
      );
      this.deploymentNames = new Map(
        deployments.map((deployment) => [deployment.id, deployment.name]),
      );
      this.deploymentGoals = new Map(
        deployments.map((deployment) => [
          deployment.id,
          [
            ...new Set([
              ...(deployment.desired_workloads ?? []).map((w) => w.id),
              ...(deployment.services ?? []),
            ]),
          ],
        ]),
      );
      this.enrolledServers = homelabServerChoices(
        servers,
        (id) => stackkits.get(id) || undefined,
      );
      // The server the person started from (via ?target=server:<id> or
      // ?server=<id>) and cannot be used is named, not silently replaced.
      const requestedServerId = this.requestedServerId;
      const requested = this.homelabServers.find(
        (server) => server.id === requestedServerId,
      );
      this.homelabNotice =
        !requestedServerId ||
        this.isUsable(requestedServerId) ||
        (requested && requested.state === this.changeRefused)
          ? ""
          : requested
            ? tr("wizard.server.homelab.preferredUnavailable", {
                name: requested.name,
              })
            : tr("wizard.server.homelab.preferredMissing");
      // Explicit server targets stay pinned to what was asked for: bind it
      // only when ready, otherwise leave the URL intact and require an
      // informed manual selection. Unspecified new work keeps the first ready
      // server (or a new server when none is ready) as default.
      if (requestedServerId) {
        if (
          this.isUsable(requestedServerId) &&
          this.selectedServerId !== requestedServerId
        ) {
          this.selectServer(requestedServerId);
        }
      } else if (!this.newServerChosen) {
        this.selectServer(
          this.homelabServers.find((server) => server.state === "ready")?.id ??
            "",
        );
      }
    } catch (cause) {
      // A new server stays possible while the servers cannot be read, unless
      // an explicit server target was requested and must not be overwritten.
      this.enrolledServers = [];
      this.homelabFailed = true;
      const problem = parseApiError(cause);
      if (problem.isForbidden || problem.isNotFound) {
        await recheckPageAccount().catch(() => {});
      }
    } finally {
      this.homelabLoading = false;
    }
  }

  syncOnAuthReady(): void {
    if (!this.options.chooseServer || this.homelabRequested) return;
    if (authStore.loading || !authStore.modeDetected) return;
    this.homelabRequested = true;
    if (!authStore.isAuthenticated) {
      this.homelabLoading = false;
      if (this.requestedServerId) {
        this.homelabNotice = tr("wizard.server.homelab.preferredMissing");
      }
      return;
    }
    void this.loadHomelabServers();
  }
}

function createHomelabSelectionAdapter(
  controller: ServerSelectionController,
): HomelabServerSelection {
  return {
    get servers() {
      return controller.homelabServers;
    },
    get loading() {
      return controller.homelabLoading;
    },
    get failed() {
      return controller.homelabFailed;
    },
    get notice() {
      return controller.homelabNotice;
    },
    get selectionRequired() {
      return controller.selectionRequired;
    },
    get selected() {
      return controller.chosenServer ? controller.chosenServer.id : "";
    },
    select: (id: string) => controller.selectServer(id),
    retry: () => void controller.loadHomelabServers(),
    get joinTargets() {
      return controller.joinTargets;
    },
    get joinRefused() {
      return controller.changeRefused;
    },
    get joinTarget() {
      return controller.joinTarget;
    },
    selectJoin: (id: string) => controller.selectJoin(id),
  };
}

export function createServerSelectionController(
  options: ServerSelectionOptions,
): ServerSelectionController {
  return new ServerSelectionController(options);
}
