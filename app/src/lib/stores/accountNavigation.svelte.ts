/**
 * How the signed-in person arranged this rail, for the components: the
 * account's record behind `createNavigationStore`, plus whether the rail is
 * being edited. The shell opens it per person (`shell-lifecycle.svelte.ts`).
 */
import { cloudNavigationRequest } from "#lib/api/cloudNavigation.js";
import {
  accountBackend,
  createNavigationStore,
  deviceBackend,
  refreshOnReturn,
} from "#lib/rail/store.js";
import { NAVIGATION_COPY_KEY } from "#lib/rail/places.js";
import { authStore } from "#lib/stores/auth.svelte.js";

/** The person the arrangement belongs to; a self-hosted owner is `local`. */
export const navigationOwner = (): string =>
  authStore.cloudUser?.sub?.trim() || authStore.userEmail || "local";

const store = createNavigationStore({
  account: accountBackend(cloudNavigationRequest),
  device: deviceBackend(() => `homelab-navigation:${navigationOwner()}`),
  cacheKey: NAVIGATION_COPY_KEY,
});

class AccountNavigation {
  #snapshot = $state.raw(store.snapshot());
  #editing = $state(false);

  constructor() {
    store.subscribe(() => {
      this.#snapshot = store.snapshot();
    });
  }

  get current() {
    return this.#snapshot;
  }

  /** The rail shows its edit mode. */
  get editing(): boolean {
    return this.#editing;
  }
  set editing(next: boolean) {
    this.#editing = next;
    if (next) void store.refresh();
    else store.dismissProblem();
  }

  open = store.open;
  refresh = store.refresh;
  edit = store.edit;
  undo = store.undo;
  watch = () => refreshOnReturn(store);

  close = () => {
    this.#editing = false;
    store.close();
  };
}

export const accountNavigation = new AccountNavigation();
