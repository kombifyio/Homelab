/**
 * The account's navigation record in this browser: read it, change it, take a
 * change back. No framework in here; the page subscribes to `snapshot()`.
 *
 * - The last arrangement this browser saw paints first, so a reload never
 *   shows the default navigation for a moment.
 * - An edit shows at once and is sent with the revision it was made on. When
 *   another device or the Companion changed the record meanwhile, the record
 *   is read again and the same edit is applied to it.
 * - Without a kombify account behind the page the arrangement stays in this
 *   browser, behind the same calls.
 */
import {
  mergeNavigation,
  navigationPatch,
  readNavigation,
  type Navigation,
  type NavigationPatch,
} from "./arrangement.js";

export interface NavigationRecord {
  navigation: Navigation | null;
  revision: number;
  /** The last change can be taken back, and it was one of the navigation. */
  canUndo: boolean;
}

/**
 * One edit, computed from the record as it is now, so it can be applied again
 * to a newer record. It returns the given record when nothing changes.
 */
export type NavigationEdit = (
  navigation: Navigation | null,
) => Navigation | null;

export type NavigationAnswer =
  | { state: "ok"; record: NavigationRecord }
  /** Somebody else wrote first. */
  | { state: "conflict" }
  | { state: "nothing_to_undo" }
  /** There is no kombify account behind this page, and there will be none. */
  | { state: "no_account" }
  | { state: "failed" };

export interface NavigationBackend {
  read(): Promise<NavigationAnswer>;
  /** `patch` null: back to every product's own navigation. */
  write(
    patch: NavigationPatch | null,
    revision: number,
  ): Promise<NavigationAnswer>;
  undo(revision: number): Promise<NavigationAnswer>;
}

/** The record's address at the Gateway; every product reaches it as the person. */
export const NAVIGATION_RECORD_PATH = "/v1/cloud/overview-preferences";

/**
 * One request as the signed-in person: the status and the JSON answer, `null`
 * only where the page never has a kombify account. A sign-in or a network that
 * is missing right now throws: the edit must not end up in this browser alone.
 */
export type AccountRequest = (
  method: "GET" | "PUT" | "POST",
  path: string,
  init: { ifMatch?: string; body?: unknown },
) => Promise<{ status: number; body: unknown } | null>;

function readRecord(value: unknown): NavigationRecord | null {
  if (value === null || typeof value !== "object") return null;
  const raw = value as Record<string, unknown>;
  if (typeof raw.revision !== "number") return null;
  const undo = raw.undo as
    | { available?: unknown; changes?: unknown }
    | null
    | undefined;
  return {
    navigation: readNavigation(raw.navigation),
    revision: raw.revision,
    // The same record keeps favorites and areas: an undo offered beside the
    // navigation must take back a change of the navigation.
    canUndo:
      undo?.available === true &&
      Array.isArray(undo.changes) &&
      undo.changes.includes("navigation"),
  };
}

/** The record of the kombify account. */
export function accountBackend(request: AccountRequest): NavigationBackend {
  async function call(
    method: "GET" | "PUT" | "POST",
    path: string,
    init: { ifMatch?: string; body?: unknown } = {},
  ): Promise<NavigationAnswer> {
    let answer: Awaited<ReturnType<AccountRequest>>;
    try {
      answer = await request(method, path, init);
    } catch {
      return { state: "failed" };
    }
    if (answer === null) return { state: "no_account" };
    if (answer.status === 412) return { state: "conflict" };
    if (answer.status === 409) return { state: "nothing_to_undo" };
    if (answer.status < 200 || answer.status > 299) return { state: "failed" };
    const record = readRecord(answer.body);
    return record ? { state: "ok", record } : { state: "failed" };
  }
  return {
    read: () => call("GET", NAVIGATION_RECORD_PATH),
    write: (navigation, revision) =>
      call("PUT", NAVIGATION_RECORD_PATH, {
        ifMatch: `"${revision}"`,
        body: { navigation },
      }),
    undo: (revision) =>
      call("POST", `${NAVIGATION_RECORD_PATH}/undo`, {
        ifMatch: `"${revision}"`,
        body: {},
      }),
  };
}

const UNDO_STEPS = 20;

/** Kept in this browser: a page without a kombify account. */
export function deviceBackend(key: () => string): NavigationBackend {
  interface Stored {
    record: NavigationRecord;
    history: (Navigation | null)[];
  }
  function load(): Stored {
    try {
      const raw = JSON.parse(localStorage.getItem(key()) ?? "null") as {
        revision?: unknown;
        navigation?: unknown;
        history?: unknown;
      } | null;
      if (raw && typeof raw.revision === "number") {
        const history = Array.isArray(raw.history)
          ? raw.history.map(readNavigation)
          : [];
        return {
          record: {
            navigation: readNavigation(raw.navigation),
            revision: raw.revision,
            canUndo: history.length > 0,
          },
          history,
        };
      }
    } catch {
      // Unreadable or refused storage: nobody changed anything yet.
    }
    return {
      record: { navigation: null, revision: 0, canUndo: false },
      history: [],
    };
  }
  function save(
    navigation: Navigation | null,
    revision: number,
    history: (Navigation | null)[],
  ): NavigationAnswer {
    try {
      localStorage.setItem(
        key(),
        JSON.stringify({ navigation, revision, history }),
      );
    } catch {
      return { state: "failed" };
    }
    return {
      state: "ok",
      record: { navigation, revision, canUndo: history.length > 0 },
    };
  }
  return {
    read: async () => ({ state: "ok", record: load().record }),
    write: async (patch, revision) => {
      const { record, history } = load();
      if (record.revision !== revision) return { state: "conflict" };
      const merged = mergeNavigation(record.navigation, patch);
      if ("reason" in merged) return { state: "failed" };
      return save(
        merged.navigation,
        revision + 1,
        [...history, record.navigation].slice(-UNDO_STEPS),
      );
    },
    undo: async (revision) => {
      const { record, history } = load();
      if (record.revision !== revision) return { state: "conflict" };
      if (history.length === 0) return { state: "nothing_to_undo" };
      return save(
        history[history.length - 1] ?? null,
        revision + 1,
        history.slice(0, -1),
      );
    },
  };
}

export type NavigationProblem =
  /** The last change is not stored; the page shows the stored state again. */
  | "save"
  /** The record changed elsewhere before "undo": look again first. */
  | "changed";

export interface NavigationSnapshot {
  navigation: Navigation | null;
  /** The record was read since the page opened (before: this browser's copy). */
  loaded: boolean;
  /** Where the arrangement lives: the account, or this browser only. */
  place: "account" | "device";
  canUndo: boolean;
  saving: boolean;
  problem: NavigationProblem | null;
}

export interface NavigationStore {
  snapshot(): NavigationSnapshot;
  subscribe(listener: () => void): () => void;
  /**
   * The signed-in person: paints their copy and reads the record. An empty
   * name means the page does not know who it is; then no copy is kept.
   */
  open(owner: string): Promise<void>;
  /** Nobody is signed in. This browser's copy waits for the same person. */
  close(): void;
  /** Signed out by hand: the copy goes too, it holds the person's own words. */
  forget(): void;
  refresh(): Promise<void>;
  edit(edit: NavigationEdit): Promise<void>;
  undo(): Promise<void>;
  dismissProblem(): void;
}

const EMPTY: NavigationRecord = {
  navigation: null,
  revision: 0,
  canUndo: false,
};
const ATTEMPTS = 4;

export function createNavigationStore(options: {
  account: NavigationBackend;
  device: NavigationBackend;
  /** localStorage key of this browser's copy of the record. */
  cacheKey: string;
}): NavigationStore {
  const listeners = new Set<() => void>();
  let owner: string | null = null;
  let base = EMPTY;
  let place: "account" | "device" = "account";
  let loaded = false;
  let problem: NavigationProblem | null = null;
  let pending: NavigationEdit[] = [];
  let saving = false;
  let reading: Promise<void> | null = null;
  let queue: Promise<void> = Promise.resolve();
  let current = build();

  function build(): NavigationSnapshot {
    let navigation = base.navigation;
    for (const edit of pending) navigation = edit(navigation);
    return {
      navigation,
      loaded,
      place,
      canUndo: base.canUndo || pending.length > 0,
      saving,
      problem,
    };
  }

  function publish(): void {
    current = build();
    for (const listener of listeners) listener();
  }

  function backend(): NavigationBackend {
    return place === "account" ? options.account : options.device;
  }

  function adopt(record: NavigationRecord): void {
    base = record;
    if (!owner || place === "device") return;
    try {
      localStorage.setItem(
        options.cacheKey,
        JSON.stringify({ owner, ...record }),
      );
    } catch {
      // A browser without storage starts from the default next time.
    }
  }

  function readCopy(person: string): NavigationRecord {
    try {
      const raw = JSON.parse(
        localStorage.getItem(options.cacheKey) ?? "null",
      ) as { owner?: unknown; canUndo?: unknown } | null;
      const record = person && raw?.owner === person ? readRecord(raw) : null;
      if (record) return { ...record, canUndo: raw?.canUndo === true };
    } catch {
      // No copy: the default until the record arrives.
    }
    return EMPTY;
  }

  /** Reads the record; false while it cannot be read. */
  async function pull(): Promise<boolean> {
    const person = owner;
    let answer = await options.account.read();
    let from: "account" | "device" = "account";
    if (answer.state === "no_account") {
      from = "device";
      answer = await options.device.read();
    }
    if (person !== owner || answer.state !== "ok") return false;
    place = from;
    loaded = true;
    adopt(answer.record);
    return true;
  }

  function refresh(): Promise<void> {
    if (owner === null || pending.length > 0 || saving)
      return Promise.resolve();
    reading ??= pull()
      .then((done) => {
        if (done) publish();
      })
      .finally(() => {
        reading = null;
      });
    return reading;
  }

  function fail(reason: NavigationProblem): void {
    pending = [];
    problem = reason;
  }

  /** Sends one waiting edit; the ones behind it wait for its answer. */
  async function send(): Promise<void> {
    const person = owner;
    const edit = pending[0];
    if (person === null || !edit) return;
    saving = true;
    publish();
    for (let attempt = 0; attempt < ATTEMPTS; attempt += 1) {
      const change = navigationPatch(base.navigation, edit(base.navigation));
      if (!change) break;
      const answer = await backend().write(change.navigation, base.revision);
      if (person !== owner) return;
      if (answer.state === "ok") {
        adopt(answer.record);
        break;
      }
      const again =
        (answer.state === "conflict" || answer.state === "no_account") &&
        attempt < ATTEMPTS - 1 &&
        (await pull());
      if (person !== owner) return;
      if (!again) {
        fail("save");
        break;
      }
    }
    if (pending[0] === edit) pending = pending.slice(1);
    saving = false;
    publish();
  }

  function enqueue(job: () => Promise<void>): Promise<void> {
    queue = queue.then(job, job);
    return queue;
  }

  function close(): void {
    owner = null;
    base = EMPTY;
    loaded = false;
    problem = null;
    pending = [];
    saving = false;
    publish();
  }

  return {
    snapshot: () => current,
    subscribe(listener) {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    async open(person) {
      if (owner !== person) {
        owner = person;
        base = readCopy(person);
        place = "account";
        loaded = false;
        problem = null;
        pending = [];
        saving = false;
        publish();
      }
      await refresh();
    },
    close,
    forget() {
      close();
      try {
        localStorage.removeItem(options.cacheKey);
      } catch {
        // Nothing was stored either.
      }
    },
    refresh,
    edit(edit) {
      const { navigation } = current;
      if (owner === null || edit(navigation) === navigation)
        return Promise.resolve();
      problem = null;
      pending = [...pending, edit];
      publish();
      return enqueue(send);
    },
    undo() {
      if (owner === null) return Promise.resolve();
      problem = null;
      publish();
      return enqueue(async () => {
        const person = owner;
        if (person === null) return;
        saving = true;
        publish();
        const answer = await backend().undo(base.revision);
        if (person !== owner) return;
        if (answer.state === "ok") adopt(answer.record);
        else {
          // Never undo a change the person has not seen: show it first.
          const read = await pull();
          if (person !== owner) return;
          if (answer.state === "conflict" && read) problem = "changed";
          else if (answer.state !== "nothing_to_undo") problem = "save";
        }
        saving = false;
        publish();
      });
    },
    dismissProblem() {
      if (problem === null) return;
      problem = null;
      publish();
    },
  };
}

const REFRESH_PAUSE_MS = 4_000;

/**
 * Reads the record again whenever the person comes back to the page, so a
 * change made on another device or by the Companion shows without a reload.
 */
export function refreshOnReturn(store: NavigationStore): () => void {
  let last = Date.now();
  const back = () => {
    if (document.visibilityState !== "visible") return;
    if (Date.now() - last < REFRESH_PAUSE_MS) return;
    last = Date.now();
    void store.refresh();
  };
  window.addEventListener("focus", back);
  window.addEventListener("online", back);
  document.addEventListener("visibilitychange", back);
  return () => {
    window.removeEventListener("focus", back);
    window.removeEventListener("online", back);
    document.removeEventListener("visibilitychange", back);
  };
}
