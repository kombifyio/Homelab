/**
 * People and devices of the homelab, for the Dashboard panel and the People &
 * devices page. Two independent sources, each with its own honest state, so
 * one outage never renders as "nobody is here":
 *   - people: owner activation and the household list from the homelab's
 *     Pocket ID / TinyAuth, read through the Guard
 *     (`GET /api/v1/stacks/{id}/identity`)
 *   - devices: the caller's kombify clients from kombify Connect
 *     (`GET /v1/connect/devices`) and edge devices (kombify Box, kombify
 *     Watch, `GET /v1/connect/edge-devices`), both on the Gateway
 * Everything is read, never copied; roles and access are what the sources say.
 */
import {
  getHomelabIdentity,
  type HomelabIdentityStatus,
} from "#lib/api/homelabIdentity.js";
import { asOf } from "#lib/api/current-answer.js";
import {
  connectAppLabel,
  listConnectDevices,
  type ConnectDevice,
  type ConnectDeviceListResult,
} from "#lib/api/connectDevices.js";

import type { HomelabIdentityAuthority } from "#lib/api/homelab.js";

import {
  getLocale,
  stateLabel,
  tr,
  trn,
} from "#lib/i18n.svelte.js";
import { householdAppLabel } from "#lib/components/wizard/owner/household-app-label.js";
import { Box, Laptop, Monitor, Smartphone, Watch } from "@lucide/svelte";
import { listEdgeDevices, type EdgeDevice } from "#lib/api/edgeDevices.js";
export type Audience = "owner" | "household";

export type SectionState<T> =
  | { state: "loading" }
  | {
      state: "ready";
      items: T[];
      notices?: string[];
      noticeTone?: "neutral" | "warning";
      refreshNeeded?: boolean;
    }
  | { state: "unavailable"; message: string }
  | { state: "error"; message: string };

export interface PersonEntry {
  id: string;
  kind: "person";
  audience: Audience;
  name: string;
  detail: string;
  status: string;
  /** What the person can use, as the identity source reports it; empty when it says nothing. */
  access: string;
  online: boolean | null;
  /** Where the owner finishes a sign-in that is still pending. */
  setupHref?: string;
}

export interface DeviceEntry {
  id: string;
  kind: "device";
  audience: Audience;
  name: string;
  detail: string;
  platform: string;
  clients: string[];
  /** The person the device belongs to, when the source says so. */
  owner?: string;
  lastSeen?: string;
  online: boolean | null;
  source: ConnectDevice | EdgeDevice;
  edge?: EdgeDevice;
}

export type PeopleEntry = PersonEntry | DeviceEntry;

/** The glyph a device shows when it has no picture: what kind of thing it is. */
export function deviceGlyph(entry: DeviceEntry) {
  if (entry.edge) return entry.edge.kind === "kombify-watch" ? Watch : Box;
  if (entry.platform === "android" || entry.platform === "ios") return Smartphone;
  if (entry.platform === "windows" || entry.platform === "linux") return Monitor;
  return Laptop;
}

/** The quiet second line of a device row: what the device is and runs. */
export function deviceSummary(entry: DeviceEntry): string {
  if (entry.edge) {
    const firmware = entry.edge.firmware_version;
    return [
      entry.edge.board,
      firmware && (/^v/i.test(firmware) ? firmware : `v${firmware}`),
    ]
      .filter(Boolean)
      .join(" · ");
  }
  return [platformLabel(entry.platform), entry.clients.join(", ")]
    .filter(Boolean)
    .join(" · ");
}

/** Devices that answered recently first, then the most recently seen, then by name. */
export function sortDevices(entries: readonly DeviceEntry[]): DeviceEntry[] {
  const seenAt = (entry: DeviceEntry) =>
    entry.lastSeen ? Date.parse(entry.lastSeen) || 0 : 0;
  return [...entries].sort(
    (left, right) =>
      Number(right.online === true) - Number(left.online === true) ||
      seenAt(right) - seenAt(left) ||
      left.name.localeCompare(right.name),
  );
}

export const connectUnavailableMessage = () =>
  tr("ui.people.connectedClientsAppearHereOnce");
export const connectErrorMessage = () => tr("ui.people.deviceListUnavailable");
export const householdUnavailableMessage = () =>
  tr("ui.people.liveStatusNotReporting");
export const identityNotReadyMessage = () => tr("ui.people.liveStatusPending");
export const noHomelabPeopleMessage = () => tr("actors.noHomelab");
export const edgeLoadErrorMessage = () => tr("box.loadError");

/**
 * A member's or installation's state in plain words, through message ids. A
 * value the product does not know says "Not known yet", never the raw word.
 */
export function accountStateLabel(status: string | undefined): string {
  switch (status?.trim().toLowerCase()) {
    case "active":
      return tr("actors.state.active");
    case "pending":
    case "invited":
      return tr("actors.state.invited");
    case "suspended":
      return tr("actors.state.suspended");
    case "disabled":
      return tr("actors.state.disabled");
    case "inactive":
      return tr("actors.state.inactive");
    case "locked":
      return tr("actors.state.locked");
    case "expired":
      return tr("actors.state.expired");
    case "revoked":
    case "removed":
    case "deleted":
      return tr("actors.state.revoked");
    default:
      // A status this list does not know is still the reported one.
      return status?.trim() ? stateLabel(status) : tr("actors.state.unknown");
  }
}

/** The apps a household member may use, as the homelab's sign-in reports them. */
function memberAccess(member: {
  apps: string[] | null;
  all_apps?: boolean;
}): string {
  if (member.all_apps) return tr("actors.access.allApps");
  if (!member.apps) return "";
  if (member.apps.length === 0) return tr("actors.access.none");
  return new Intl.ListFormat(getLocale()).format(
    member.apps.map(householdAppLabel),
  );
}

/** A device counts as online when it reported within this window. */
const ONLINE_WINDOW_MS = 10 * 60 * 1000;
// Edge devices check in every 5 minutes (settings polls refresh it once Gateway touches them).
const EDGE_ONLINE_WINDOW_MS = 7 * 60 * 1000;

function onlineFrom(
  lastSeen: string | undefined,
  now: number,
  windowMs = ONLINE_WINDOW_MS,
): boolean | null {
  if (!lastSeen) return null;
  const at = Date.parse(lastSeen);
  if (Number.isNaN(at)) return null;
  return now - at <= windowMs;
}

const PLATFORM_LABELS: Record<string, string> = {
  windows: "Windows",
  macos: "macOS",
  linux: "Linux",
  android: "Android",
  ios: "iOS",
  "kombify-box": "kombify Box",
  "kombify-watch": "kombify Watch",
};

export function platformLabel(platform: string): string {
  return PLATFORM_LABELS[platform] ?? platform;
}

function normalizedDeviceName(device: ConnectDevice): string {
  return `${device.display_name.trim().toLowerCase().replace(/\s+/g, " ")}|${device.platform.trim().toLowerCase()}`;
}

function newestTimestamp(
  values: Array<string | undefined>,
): string | undefined {
  let newest: string | undefined;
  let newestAt = -Infinity;
  for (const value of values) {
    const at = value ? Date.parse(value) : NaN;
    if (!Number.isNaN(at) && at > newestAt) {
      newest = value;
      newestAt = at;
    }
  }
  return newest;
}

/**
 * One row per physical device. Connect groups installations by `device_ref`;
 * an installation registered without one (Workbench dev builds) comes back as
 * its own `grouping: "installation"` device, so the same machine appears once
 * per install. Those fold by display name and platform, into the single
 * `device_ref` device of that name when exactly one exists. Two `device_ref`
 * devices are always two machines, even with the same name.
 */
export function mergeConnectDevices(
  devices: readonly ConnectDevice[],
): ConnectDevice[] {
  const groups = new Map<string, ConnectDevice[]>();
  const refByName = new Map<string, string | null>();
  const push = (key: string, device: ConnectDevice) => {
    const list = groups.get(key);
    if (list) list.push(device);
    else groups.set(key, [device]);
  };
  for (const device of devices) {
    if (device.grouping !== "device_ref") continue;
    const key = `ref:${device.device_id}`;
    push(key, device);
    const name = normalizedDeviceName(device);
    refByName.set(name, refByName.has(name) ? null : key);
  }
  for (const device of devices) {
    if (device.grouping === "device_ref") continue;
    const name = normalizedDeviceName(device);
    push(refByName.get(name) ?? `name:${name}`, device);
  }
  return [...groups.values()].map((group) => {
    const [first] = group as [ConnectDevice, ...ConnectDevice[]];
    const primary =
      group.find((device) => device.grouping === "device_ref") ?? first;
    const installations = group.flatMap((device) => device.installations);
    return {
      ...primary,
      last_seen_at: newestTimestamp([
        ...group.map((device) => device.last_seen_at),
        ...installations.map((item) => item.last_seen_at),
      ]),
      installations,
    };
  });
}

/**
 * The kombify apps on one device, one entry per app with a count for repeated
 * installs ("Workbench ×2"). Revoked installations do not count; active ones
 * sort before pending ones.
 */
export function deviceApps(device: ConnectDevice): string[] {
  const counts = new Map<string, { count: number; active: boolean }>();
  for (const installation of device.installations) {
    if (installation.status === "revoked") continue;
    const label = connectAppLabel(installation.app_id);
    const entry = counts.get(label) ?? { count: 0, active: false };
    entry.count += 1;
    entry.active ||= installation.status === "active";
    counts.set(label, entry);
  }
  return [...counts.entries()]
    .sort(([, left], [, right]) => Number(right.active) - Number(left.active))
    .map(([label, entry]) =>
      entry.count > 1 ? `${label} ×${entry.count}` : label,
    );
}

export function devicesFromConnect(
  result: ConnectDeviceListResult,
  now = Date.now(),
  ownerName?: string,
): SectionState<DeviceEntry> {
  if (result.state === "unavailable") {
    return { state: "unavailable", message: connectUnavailableMessage() };
  }
  if (result.state === "error") {
    return { state: "error", message: connectErrorMessage() };
  }
  return {
    state: "ready",
    items: mergeConnectDevices(result.devices).map((device) => {
      const clients = deviceApps(device);
      const appCount = trn("ui.people.appCount", clients.length);
      // Connect lists the caller's own devices (scope "subject"); a device
      // holding only grantee environments still belongs to this owner.
      return {
        id: `device:${device.device_id}`,
        kind: "device",
        audience: "owner",
        name: device.display_name,
        detail: [
          platformLabel(device.platform),
          clients.join(" · "),
          clients.length > 1 ? appCount : "",
        ]
          .filter(Boolean)
          .join(" · "),
        platform: device.platform,
        clients,
        owner: ownerName || undefined,
        lastSeen: device.last_seen_at,
        online: onlineFrom(device.last_seen_at, now),
        source: device,
      };
    }),
  };
}

function hostOf(origin: string | undefined): string {
  if (!origin) return "";
  try {
    return new URL(origin).host;
  } catch {
    return "";
  }
}

const OWNER_STATUS: Record<string, string> = {
  get "not-bound"() {
    return tr("ui.people.ownerNotBound");
  },
  get "reenrollment-required"() {
    return tr("ui.people.ownerReenrollmentRequired");
  },
  get active() {
    return tr("ui.people.signedInToTheHomelab");
  },
  get pending() {
    return tr("ui.people.activationPending");
  },
  get expired() {
    return tr("ui.people.activationExpired");
  },
  get failed() {
    return tr("ui.people.identityStatusUnavailable");
  },
  get unavailable() {
    return tr("ui.people.identityProviderNotReady");
  },
};

/** An identity answer this recent is shown without its time. */
const RECENT_IDENTITY_MS = 2 * 60_000;

/** How often and how long a page reads people again that are not final yet. */
export const PEOPLE_REREAD_MS = 5_000;
export const PEOPLE_REREADS = 10;
/** The sign-in part of the settings of the very homelab that waits for it. */
function signInSetupHref(
  results: PromiseSettledResult<HomelabIdentityStatus>[],
  owner: HomelabIdentityStatus["owner"],
  deploymentIds: readonly string[],
): string {
  const params = new URLSearchParams({ tab: "homelab", step: "login" });
  const index = results.findIndex(
    (result) => result.status === "fulfilled" && result.value.owner === owner,
  );
  const deploymentId = deploymentIds[index];
  if (deploymentId) params.set("kit_deployment_id", deploymentId);
  return `/settings?${params.toString()}`;
}

/** Keep known people visible while the authority's live reads recover. */
export function peopleFromIdentity(
  results: PromiseSettledResult<HomelabIdentityStatus>[],
  ownerName: string,
  deploymentIds: readonly string[] = [],
): SectionState<PersonEntry> {
  const answered = results.flatMap((result) =>
    result.status === "fulfilled" ? [result.value] : [],
  );
  const configured = answered.filter(
    (status) => status.owner.reason_code !== "identity_not_configured",
  );
  const offline = configured.some(
    (status) => status.owner.reason_code === "identity_server_offline",
  );
  const failed =
    results.some((result) => result.status === "rejected") ||
    configured.some(
      (status) =>
        status.owner.reason_code !== "identity_status_pending" &&
        (status.owner.status === "failed" ||
          status.household.members_incomplete),
    );
  const pending = configured.some(
    (status) => status.owner.reason_code === "identity_status_pending",
  );
  const notReady = configured.some(
    (status) => status.owner.status === "unavailable",
  );
  // The home server is being asked again. What it said a moment ago is as good
  // as now; what it said earlier carries its time.
  const refreshing = configured.some((status) => status.refreshing);
  const observed = configured
    .filter((status) => status.refreshing)
    .map((status) => Date.parse(status.observed_at ?? ""))
    .filter((at) => Date.now() - at > RECENT_IDENTITY_MS);
  const earlierNotice = observed.length
    ? asOf(
        { observed_at: new Date(Math.min(...observed)).toISOString() },
        false,
      )
    : "";
  const notices = offline
    ? [tr("ui.people.signInServerOffline")]
    : failed
      ? [householdUnavailableMessage()]
      : pending
        ? [tr("ui.people.signInStatusPending")]
        : notReady
          ? [identityNotReadyMessage()]
          : earlierNotice
            ? [earlierNotice]
            : [];
  const owner: HomelabIdentityStatus["owner"] = configured.find(
    (status) => status.owner.status === "active",
  )?.owner ??
    configured[0]?.owner ??
    answered[0]?.owner ?? { status: "failed" };
  const people: PersonEntry[] = [
    {
      id: "person:owner",
      kind: "person",
      audience: "owner",
      name: ownerName || tr("ui.homelabDashboardPage.you"),
      detail: hostOf(owner.origin) || tr("ui.people.homelabOwner"),
      status:
        owner.reason_code === "identity_not_configured"
          ? tr("ui.people.homelabOwner")
          : (OWNER_STATUS[owner.status] ?? accountStateLabel(owner.status)),
      access: tr("ui.peoplePanel.canManageTheHomelab"),
      online: null,
      ...(owner.status === "pending" || owner.status === "expired"
        ? { setupHref: signInSetupHref(results, owner, deploymentIds) }
        : {}),
    },
  ];
  const members = new Map<string, PersonEntry>();
  for (const status of configured) {
    for (const member of status.household.members ?? []) {
      const key = member.username.trim().toLowerCase();
      if (!key || members.has(key)) continue;
      members.set(key, {
        id: `person:${key}`,
        kind: "person",
        audience: "household",
        name: member.display_name?.trim() || member.username,
        detail: member.email?.trim() || member.username,
        status: accountStateLabel(member.status),
        access: memberAccess(member),
        online: null,
      });
    }
  }
  // Without a live member list an invitation cannot be ruled out, so a
  // planned person is not called "not invited yet".
  const plannedStatus = configured.some(
    (status) =>
      !status.household.members_incomplete &&
      status.owner.reason_code !== "identity_status_pending" &&
      status.owner.status !== "unavailable",
  )
    ? tr("ui.people.notInvitedYet")
    : tr("ui.people.plannedMember");
  for (const status of answered) {
    for (const planned of status.household.planned_people ?? []) {
      const key = `planned:${planned.client_ref}`;
      const invited = [...members.values()].some(
        (entry) =>
          planned.email &&
          entry.detail.toLowerCase() === planned.email.toLowerCase(),
      );
      if (invited || members.has(key)) continue;
      members.set(key, {
        id: `person:${key}`,
        kind: "person",
        audience: "household",
        name:
          planned.name?.trim() ||
          planned.email?.trim() ||
          tr("ui.people.plannedMember"),
        detail: planned.email?.trim() || tr("ui.people.plannedInTheWizard"),
        status: plannedStatus,
        access: "",
        online: null,
      });
    }
  }
  return {
    state: "ready",
    items: [...people, ...members.values()],
    notices,
    noticeTone: offline || failed ? "warning" : "neutral",
    refreshNeeded: notices.length > 0 || refreshing,
  };
}

/** `read` is getCurrentHomelabIdentity where a choice rests on the list. */
export async function loadPeople(
  deploymentIds: readonly string[],
  ownerName: string,
  identityAuthority?: HomelabIdentityAuthority | null,
  read: (id: string) => Promise<HomelabIdentityStatus> = getHomelabIdentity,
): Promise<SectionState<PersonEntry>> {
  const ids = identityAuthority?.kit_deployment_id
    ? [identityAuthority.kit_deployment_id]
    : deploymentIds;
  if (ids.length === 0) {
    return { state: "unavailable", message: noHomelabPeopleMessage() };
  }
  const results = await Promise.allSettled(
    ids.map((id) => read(id)),
  );
  return peopleFromIdentity(results, ownerName, ids);
}

/**
 * `ownerName` names the signed-in person on their Connect devices: Connect
 * lists only the caller's own devices. Edge devices carry no owner.
 */
export async function loadDevices(
  ownerName?: string,
): Promise<SectionState<DeviceEntry>> {
  const [clients, edges] = await Promise.all([
    listConnectDevices(),
    listEdgeDevices(),
  ]);
  const clientState = devicesFromConnect(clients, Date.now(), ownerName);
  const edgeMessage = edges.state === "error" ? edgeLoadErrorMessage() : "";
  if (clientState.state !== "ready" && edges.state !== "ready") {
    return {
      state:
        clientState.state === "error" || edges.state === "error"
          ? "error"
          : "unavailable",
      message: [
        "message" in clientState ? clientState.message : "",
        edgeMessage,
      ]
        .filter(Boolean)
        .join(" "),
    };
  }
  const now = Date.now();
  return {
    state: "ready",
    items: [
      ...(clientState.state === "ready" ? clientState.items : []),
      ...(edges.state === "ready"
        ? edges.value.map((edge): DeviceEntry => ({
            id: `edge:${edge.device_id}`,
            kind: "device",
            audience: "owner",
            name: edge.display_name,
            detail: [edge.board, edge.firmware_version, edge.local_ip]
              .filter(Boolean)
              .join(" · "),
            platform: edge.kind,
            clients: [],
            lastSeen: edge.last_seen_at,
            online: onlineFrom(edge.last_seen_at, now, EDGE_ONLINE_WINDOW_MS),
            source: edge,
            edge,
          }))
        : []),
    ],
    notices: [
      ...(clientState.state !== "ready" && "message" in clientState
        ? [clientState.message]
        : []),
      ...(edges.state === "error" ? [edgeMessage] : []),
    ],
  };
}
