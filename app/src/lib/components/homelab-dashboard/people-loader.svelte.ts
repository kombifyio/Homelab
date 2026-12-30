import type { HomelabView } from "#lib/api/homelab.js";
import {
  loadDevices,
  loadPeople,
  PEOPLE_REREADS,
  PEOPLE_REREAD_MS,
  type DeviceEntry,
  type PersonEntry,
  type SectionState,
} from "#lib/dashboard/people.js";
import { tr } from "#lib/i18n.svelte.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import { onDestroy } from "svelte";
import type { StackDashboardItem } from "./types.js";

/**
 * People and devices load beside the fleet, never in front of it: each
 * source settles into its own honest state.
 */
export class DashboardPeopleLoader {
  peopleState = $state<SectionState<PersonEntry>>({ state: "loading" });
  devicesState = $state<SectionState<DeviceEntry>>({ state: "loading" });

  // The owner cannot open an application before the passkey exists.
  readonly passkeySetupHref = $derived(
    this.peopleState.state === "ready"
      ? this.peopleState.items.find((person) => person.setupHref)?.setupHref
      : undefined,
  );

  private peopleLoadKey = "";
  private peopleTimer: ReturnType<typeof setTimeout> | undefined;
  private peopleRereads = 0;
  private peopleRead = 0;

  constructor() {
    onDestroy(() => {
      this.peopleRead += 1;
      clearTimeout(this.peopleTimer);
    });
  }

  /** People come from the home server; its newer answer is collected behind. */
  private async loadDashboardPeople(
    ids: string[],
    ownerName: string,
    getIdentityAuthority: () =>
      | NonNullable<HomelabView["homelab"]>["identity_authority"]
      | undefined,
  ) {
    clearTimeout(this.peopleTimer);
    const read = ++this.peopleRead;
    const people = await loadPeople(ids, ownerName, getIdentityAuthority());
    if (read !== this.peopleRead) return;
    this.peopleState = people;
    if (
      people.state === "ready" &&
      people.refreshNeeded &&
      this.peopleRereads < PEOPLE_REREADS
    ) {
      this.peopleRereads += 1;
      this.peopleTimer = setTimeout(
        () =>
          void this.loadDashboardPeople(ids, ownerName, getIdentityAuthority),
        PEOPLE_REREAD_MS,
      );
    }
  }

  async load(
    deployments: readonly StackDashboardItem[],
    getIdentityAuthority: () =>
      | NonNullable<HomelabView["homelab"]>["identity_authority"]
      | undefined,
  ) {
    const ids = deployments.map((deployment) => deployment.id);
    const key = ids.slice().sort().join("\u0000");
    const ownerName =
      authStore.cloudUser?.name ||
      authStore.cloudUser?.email ||
      tr("ui.homelabDashboardPage.you");
    if (key !== this.peopleLoadKey) {
      this.peopleLoadKey = key;
      this.peopleState = { state: "loading" };
      this.devicesState = { state: "loading" };
    }
    this.peopleRereads = 0;
    void this.loadDashboardPeople(ids, ownerName, getIdentityAuthority);
    const devices = await loadDevices(ownerName);
    if (key === this.peopleLoadKey) this.devicesState = devices;
  }
}
