import type { EntityDownload, EntityLink } from "@kombiverselabs/ui/entity";
import type {
  ApplicationLink,
  CanonicalService,
  ServiceCatalogRef,
  ServiceClient,
} from "#lib/api/services.js";
import { serviceAccessUrl } from "#lib/dashboard/homelab-model.js";
import { tr } from "#lib/i18n.svelte.js";

const CONTAINER_NAME_PATTERN = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/;

const PLATFORM_NAMES: Record<
  NonNullable<ApplicationLink["platform"]>,
  string
> = {
  web: "Web",
  android: "Android",
  ios: "iOS",
  windows: "Windows",
  macos: "macOS",
  linux: "Linux",
};

export interface ConnectDeviceHint {
  id: string;
  label: string;
  description?: string;
  value?: string;
}

export interface ConnectDevicesConfig {
  url: string;
  apiBase?: string;
  routerKey?: boolean;
  showHomeAssistantHint?: boolean;
  clientHints?: ConnectDeviceHint[];
}

/** The visitor's platform, so the matching download comes first. */
export function currentClientPlatform(): ServiceClient["platform"] | undefined {
  if (typeof navigator === "undefined") return undefined;
  const ua = navigator.userAgent;
  if (/android/i.test(ua)) return "android";
  if (/iphone|ipad|ipod/i.test(ua)) return "ios";
  if (/windows/i.test(ua)) return "windows";
  if (/mac os/i.test(ua)) return "macos";
  if (/linux/i.test(ua)) return "linux";
  return undefined;
}

export function platformDisplayName(
  platform: NonNullable<ApplicationLink["platform"]>,
): string {
  return PLATFORM_NAMES[platform];
}

function downloadLabel(client: ServiceClient): string {
  if (client.kind === "store" && client.platform === "android") {
    return "Google Play";
  }
  if (client.kind === "store" && client.platform === "ios") {
    return "App Store";
  }
  return tr("ui.appSheet.downloadFor", {
    platform: PLATFORM_NAMES[client.platform],
  });
}

/** Client downloads from the catalog or an own application's profile, ordered with the visitor's platform first. */
export function catalogDownloads(
  catalog?: ServiceCatalogRef | null,
): EntityDownload[] {
  const own = currentClientPlatform();
  const clients = [
    ...(catalog?.clients ?? []).map((client) => ({
      platform: client.platform,
      label: downloadLabel(client),
      href: client.url,
    })),
    ...(catalog?.links ?? []).flatMap((link) =>
      link.platform
        ? [{ platform: link.platform, label: link.label, href: link.url }]
        : [],
    ),
  ].sort((a, b) => Number(b.platform === own) - Number(a.platform === own));
  return clients.map(({ platform, label, href }) => ({
    label,
    href,
    meta: PLATFORM_NAMES[platform],
  }));
}

const OWN_LINK_KINDS = {
  guide: "docs",
  source: "source",
  support: "support",
} as const;

/** Key documentation, vendor, homepage, and support links from the catalog or an own application's profile. */
export function catalogLinks(
  catalog?: ServiceCatalogRef | null,
  appName?: string,
): EntityLink[] {
  const out: EntityLink[] = [];
  if (catalog?.guide_url) {
    out.push({
      kind: "docs",
      href: catalog.guide_url,
      label: tr("ui.appSheet.guide", {
        app: catalog.display_name || appName || catalog.id,
      }),
    });
  }
  const vendor = catalog?.vendor;
  if (vendor?.website) {
    out.push({ kind: "vendor", href: vendor.website, label: vendor.name });
  } else if (catalog?.homepage_url) {
    out.push({
      kind: "vendor",
      href: catalog.homepage_url,
      label: catalog.display_name || appName,
    });
  }
  if (vendor?.docs) {
    out.push({ kind: "docs", href: vendor.docs });
  }
  for (const support of vendor?.support ?? []) {
    out.push({
      kind: "support",
      href: support.url,
      label: tr(`ui.appSheet.${support.kind}`),
    });
  }
  for (const link of catalog?.links ?? []) {
    if (link.kind === "client") continue;
    out.push({
      kind: OWN_LINK_KINDS[link.kind],
      href: link.url,
      label: link.label,
    });
  }
  return out;
}

/**
 * Builds the Connect Devices guide config for ANY application with an access
 * URL: always includes the QR code & copyable service address, plus optional
 * OpenAI-compatible API endpoints or app-specific mobile/client endpoint hints.
 */
export function buildConnectDevicesConfig(options: {
  url?: string;
  catalog?: ServiceCatalogRef | null;
  members?: readonly CanonicalService[];
  applicationKey?: string;
}): ConnectDevicesConfig | undefined {
  const rawUrl = options.url?.trim();
  if (!rawUrl) return undefined;
  const base = rawUrl.replace(/\/+$/, "");
  const members = options.members ?? [];
  const catalogIds = new Set<string>();
  if (options.catalog?.id) catalogIds.add(options.catalog.id.toLowerCase());
  if (options.applicationKey) {
    catalogIds.add(options.applicationKey.toLowerCase());
  }
  for (const member of members) {
    if (member.catalog?.id) catalogIds.add(member.catalog.id.toLowerCase());
    if (member.service_key) catalogIds.add(member.service_key.toLowerCase());
  }

  // AI chat / model router endpoints
  if (catalogIds.has("open-webui")) {
    const router = members.find((member) => member.catalog?.id === "litellm");
    const routerUrl = router ? serviceAccessUrl(router) : undefined;
    return routerUrl
      ? {
          url: base,
          apiBase: `${routerUrl.replace(/\/+$/, "")}/v1`,
          routerKey: true,
          showHomeAssistantHint: true,
        }
      : {
          url: base,
          apiBase: `${base}/api`,
          routerKey: false,
          showHomeAssistantHint: true,
        };
  }
  if (catalogIds.has("litellm")) {
    return {
      url: base,
      apiBase: `${base}/v1`,
      routerKey: true,
      showHomeAssistantHint: true,
    };
  }
  if (catalogIds.has("ollama")) {
    return {
      url: base,
      apiBase: `${base}/v1`,
      routerKey: false,
      showHomeAssistantHint: true,
    };
  }

  const clientHints: ConnectDeviceHint[] = [];
  if (catalogIds.has("immich")) {
    clientHints.push({
      id: "immich-api",
      label: tr("ui.connectDevices.clientApiEndpoint"),
      description: tr("ui.connectDevices.immichHint"),
      value: `${base}/api`,
    });
  } else if (catalogIds.has("nextcloud")) {
    clientHints.push({
      id: "nextcloud-webdav",
      label: tr("ui.connectDevices.webdavEndpoint"),
      description: tr("ui.connectDevices.nextcloudHint"),
      value: `${base}/remote.php/dav`,
    });
  } else if (catalogIds.has("vaultwarden")) {
    clientHints.push({
      id: "vaultwarden-server",
      label: tr("ui.connectDevices.clientServerUrl"),
      description: tr("ui.connectDevices.vaultwardenHint"),
    });
  } else if (catalogIds.has("home-assistant")) {
    clientHints.push({
      id: "ha-companion",
      label: tr("ui.connectDevices.clientServerUrl"),
      description: tr("ui.connectDevices.homeAssistantClientHint"),
      value: base,
    });
  } else if (
    catalogIds.has("jellyfin") ||
    catalogIds.has("navidrome") ||
    catalogIds.has("audiobookshelf") ||
    catalogIds.has("paperless-ngx") ||
    catalogIds.has("paperless") ||
    (options.catalog?.clients?.length ?? 0) > 0 ||
    options.catalog?.links?.some((link) => link.kind === "client")
  ) {
    clientHints.push({
      id: "client-server-url",
      label: tr("ui.connectDevices.clientServerUrl"),
      description: tr("ui.connectDevices.clientServerHint"),
      value: base,
    });
  }

  return {
    url: base,
    clientHints: clientHints.length > 0 ? clientHints : undefined,
  };
}

/**
 * The container a terminal can open into: a running service StackKits
 * manages, with its measured container name. The server admits only the
 * owner and only a managed container of that server.
 */
export function containerTerminalTarget(
  runtime: CanonicalService,
): { serverId: string; container: string } | null {
  const container = (runtime.runtime_identity?.container_name ?? "").replace(
    /^\//,
    "",
  );
  if (
    runtime.management_state !== "managed" ||
    runtime.observed_state !== "running" ||
    !runtime.server_id ||
    !CONTAINER_NAME_PATTERN.test(container)
  ) {
    return null;
  }
  return { serverId: runtime.server_id, container };
}
