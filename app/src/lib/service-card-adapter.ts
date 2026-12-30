import type { ServiceLabels } from "@kombiverselabs/ui/service";
import type { ServiceCatalogRef } from "#lib/api/services.js";
import {
  type HomelabServiceCardSource,
  serviceCardName,
  serviceCardMeta,
  serviceCardPlacement,
  serviceHasActiveMigration,
  serviceCardStatus,
  serviceCardStatusMessage,
  serviceHealthLabel,
} from "./service-card-adapter/service-state";
import {
  brandDomainForTool,
  pickAppLogo,
  type LogoTheme,
} from "#lib/brand-logo.js";
import {
  appLogoKey,
  getAppLogoOverride,
} from "#lib/app-logo-overrides.svelte.js";
import { homeNames } from "#lib/stores/home-names.svelte.js";
import { logoTheme } from "#lib/stores/logo-theme.svelte.js";
import { formatNumber, tr } from "#lib/i18n.svelte.js";

export {
  serviceCardName,
  serviceCardMeta,
  serviceCardPlacement,
  serviceHasActiveMigration,
  serviceCardStatus,
  serviceCardStatusMessage,
  serviceHealthLabel,
};
export {
  type GovernedServiceAction,
  serviceCardActions,
  serviceIsLocked,
  serviceLockReason,
} from "./service-card-adapter/actions";
export {
  serviceCardVersion,
  serviceCardUpdate,
  serviceCardUpdateClass,
  faultFromUpdate,
  updatesItself,
  updatingTo,
  latestVersionUnknownText,
  homeUpdateFirstText,
  updatePathText,
  versionSourceText,
  recommendationText,
  serviceCardUpdateDetail,
  serviceCardVersionNotice,
  advisorySeverityLabel,
} from "./service-card-adapter/versions";

/**
 * Localized overrides of the shared card labels: statuses, actions,
 * placement stations and the update strip.
 */
export function serviceCardLabels(): Partial<ServiceLabels> {
  const statuses = [
    "running",
    "degraded",
    "stopped",
    "pending",
    "unknown",
    "migrating",
    "update",
    "frozen",
    "error",
  ] as const;
  const actions = [
    "open",
    "logs",
    "start",
    "stop",
    "restart",
    "freeze",
    "unfreeze",
    "update",
    "backup",
    "restore",
    "adopt",
    "terminal",
    "move",
    "remove",
    "details",
  ] as const;
  return {
    statuses: Object.fromEntries(
      statuses.map((s) => [s, tr(`ui.serviceCards.status.${s}`)]),
    ) as ServiceLabels["statuses"],
    actions: Object.fromEntries(
      actions.map((a) => [a, tr(`ui.serviceCards.action.${a}`)]),
    ) as ServiceLabels["actions"],
    placements: {
      local: tr("ui.serviceCards.placement.local"),
      cloud: tr("ui.serviceCards.placement.cloud"),
      managed: tr("ui.serviceCards.placement.managed"),
      unknown: tr("ui.serviceCards.placement.unknown"),
    },
    serviceError: tr("ui.serviceCardAdapter.serviceReportedAnError"),
    serviceDegraded: tr("ui.serviceCards.status.degraded"),
    // serviceCardUpdate words the whole line, a running update included.
    updateAvailable: (from: string, to: string, message?: string) =>
      message ?? tr("ui.serviceCards.update.stripPlain", { from, to }),
    updateTo: (to) => tr("ui.serviceCards.updateTo", { version: to }),
    viewDetailsFor: (name) => tr("ui.serviceCards.viewDetailsFor", { name }),
    placementOf: (place) => tr("ui.serviceCards.placementOf", { place }),
    migratingPath: (from, to, percent) =>
      tr("ui.serviceCards.migratingPath", {
        from,
        to,
        percent: formatNumber(percent / 100, { style: "percent" }),
      }),
    desiredObserved: (desired, observed) =>
      tr("ui.serviceCards.desiredObserved", { desired, observed }),
    desiredObservedAria: (desired, observed) =>
      tr("ui.serviceCards.desiredObserved", { desired, observed }),
    adoptHint: tr("ui.serviceCards.adoptHint"),
    askAi: tr("ui.appSheet.trouble.ask"),
    noAddress: tr("ui.serviceCards.noAddress"),
    locked: tr("ui.appSheet.locked"),
    lockedMessage: tr("ui.serviceCards.lockedMessage"),
    lockedWhileMigrating: tr("ui.serviceCards.lockedWhileMigrating"),
    actionStates: {
      needsApproval: tr("ui.appSheet.stateApproval"),
      executing: tr("ui.appSheet.stateWorking"),
      verifying: tr("ui.appSheet.stateChecking"),
    },
  };
}

/** Vendor domain for the logo: the backend catalog first, then the name map. */
export function serviceCardLogoDomain(
  catalog: ServiceCatalogRef | null | undefined,
  ...names: Array<string | undefined | null>
): string {
  return (
    catalog?.brand_domain?.trim() || brandDomainForTool(catalog?.id, ...names)
  );
}

/**
 * The logo to draw, or undefined for the monogram or glyph: this viewer's
 * override of the application first, then the recognition's own logo (the
 * light or dark variant of the theme), then the mirrored icon of the vendor
 * domain. Every URL points at our own asset host. `theme` defaults to the
 * current UI theme; pass "light" for a plate that stays light in every theme.
 */
export function serviceCardLogoSrc(
  domain: string,
  source: {
    catalog?: ServiceCatalogRef | null;
    applicationKey?: string | null;
    theme?: LogoTheme;
  } = {},
): string | undefined {
  return pickAppLogo({
    override: getAppLogoOverride(appLogoKey(source.applicationKey)),
    logo: source.catalog?.logo,
    removed: source.catalog?.logo_removed,
    domain,
    theme: source.theme ?? logoTheme(),
  });
}

/**
 * Domain and logo of one application with this viewer's override applied. A
 * hidden logo also empties the domain, so the logo scope draws no mirrored
 * icon behind it either. `names` are the identity candidates of the domain
 * lookup, as for `serviceCardLogoDomain`.
 */
export function serviceCardLogo(
  catalog: ServiceCatalogRef | null | undefined,
  applicationKey: string | null | undefined,
  names: Array<string | undefined | null>,
  theme?: LogoTheme,
): { domain: string; src: string | undefined } {
  const override = getAppLogoOverride(appLogoKey(applicationKey));
  const hidden =
    override?.mode === "hidden" ||
    (catalog?.logo_removed === true && override?.mode !== "icon");
  const domain = hidden ? "" : serviceCardLogoDomain(catalog, ...names);
  return {
    domain,
    src: serviceCardLogoSrc(domain, { catalog, applicationKey, theme }),
  };
}

export function openServiceUrl(service: HomelabServiceCardSource): void {
  if (!service.url) return;
  try {
    const url = new URL(service.url);
    if (url.protocol !== "http:" && url.protocol !== "https:") return;
    if (homeNames.hold(service.url)) return;
    window.open(service.url, "_blank", "noopener,noreferrer");
  } catch {
    // An invalid or relative target is display-only; never navigate it.
  }
}

/**
 * Ports that conventionally speak plain HTTP. Mirrors the agent's
 * `webContainerPorts` (pkg/agent/httpguard/discovery_ports.go; keep both in
 * step). The agent emits an explicit scheme whenever it proves a web UI, so a
 * schemeless internal `host:port` is opened only when its port is one of these;
 * a DNS, MQTT, database or TLS port without a proven scheme gets no Open link.
 * The address carries the host port, the agent's list is keyed by container
 * port: an unusual mapping can still land on either side of this check.
 */
const CONVENTIONAL_HTTP_PORTS: ReadonlySet<number> = new Set([
  80, 3000, 3001, 3456, 4533, 5000, 5055, 6767, 7878, 8000, 8080, 8081, 8096,
  8123, 8181, 8384, 8686, 8787, 8888, 8989, 9000, 9090, 9696, 13378,
]);

/**
 * The address "Open" navigates to, or undefined. Only http(s) URLs are ever
 * opened. A schemeless internal `host:port` address is lifted to http only when
 * its port is a conventional HTTP port (see `CONVENTIONAL_HTTP_PORTS`); any
 * other schemeless address stays text, never a guessed, broken link.
 */
export function serviceOpenUrl(access?: {
  kind?: string;
  open_url?: string;
  address?: string;
}): string | undefined {
  if (!access) return undefined;
  const isHttp = (value: string | undefined): boolean => {
    if (!value) return false;
    try {
      const url = new URL(value);
      return url.protocol === "http:" || url.protocol === "https:";
    } catch {
      return false;
    }
  };
  if (access.open_url && isHttp(access.open_url)) return access.open_url;
  if (access.address && isHttp(access.address)) return access.address;
  const address = access.address?.trim();
  if (access.kind !== "internal" || !address) return undefined;
  const match = /^[A-Za-z0-9.-]+:(\d{1,5})(\/[^\s]*)?$/.exec(address);
  if (match && CONVENTIONAL_HTTP_PORTS.has(Number(match[1]))) {
    return `http://${address}`;
  }
  return undefined;
}
