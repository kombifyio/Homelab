import {
  connectedServerId,
  connectTarget,
} from "#lib/wizard/connected-server.js";
import type { WizardDeploymentLane } from "#lib/wizard/types.js";
import type { StackConfig } from "#lib/wizard/index.js";
import {
  managedCloudAddress,
  normalizeRunKitSlug,
} from "#lib/wizard/wizardRunRequest.js";
import type { CreationProcess } from "../core/index";

/**
 * A base domain the founding run can use: a lowercase host name with a dot
 * and no reserved `.invalid` suffix (pkg/specv2 `ApplySeedDeploymentDomain`).
 */
export function usableBaseDomain(value: string): string | null {
  const domain = value.trim().toLowerCase().replace(/\.$/, "");
  if (domain.length > 253 || domain.endsWith(".invalid")) return null;
  return /^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,62}$/.test(
    domain,
  )
    ? domain
    : null;
}

export interface AddressHost {
  readonly config: StackConfig;
  readonly process: CreationProcess;
  readonly context: {
    readonly auth: {
      readonly lane: WizardDeploymentLane;
      readonly signedInAccount: { readonly email: string };
    };
  };
  readonly options: { readonly targetServerId?: string };
}

/** The kits whose home registers a kombify.me address of its own. */
export function hasServerAtHomeValue(config: StackConfig): boolean {
  const kit = normalizeRunKitSlug(config);
  return kit === "basement-kit" || kit === "modern-homelab";
}

/** The person's server that is connected already, or "". */
export function connectedServerValue(host: AddressHost): string {
  return host.options.targetServerId || connectedServerId(host.config);
}

/**
 * True when Create connects the person's server itself, over SSH or with the
 * command, before the run: the server registers the home's address, and on a
 * connected server the set-up starts without asking again. kombify Cloud has
 * its own way for both.
 */
export function connectsServerFirstValue(host: AddressHost): boolean {
  return (
    host.process.run === "found" &&
    host.context.auth.lane !== "saas" &&
    normalizeRunKitSlug(host.config) === "basement-kit" &&
    connectedServerValue(host) === "" &&
    connectTarget(host.config) !== ""
  );
}

/**
 * A kombify.me address needs nothing but the person: kombify Cloud registers
 * it, and without kombify Cloud the home does, confirmed with one mail.
 */
export function managedAddressAvailableValue(host: AddressHost): boolean {
  return host.context.auth.lane === "saas" || hasServerAtHomeValue(host.config);
}

/**
 * The server whose home gets its own kombify.me address before it is created,
 * or "" when this creation needs none (kombify Cloud, an own domain, only at
 * home).
 */
export function homeAddressServerValue(host: AddressHost): string {
  const { network } = host.config;
  if (
    host.process.run !== "found" ||
    host.context.auth.lane === "saas" ||
    !hasServerAtHomeValue(host.config) ||
    managedCloudAddress(host.config) ||
    network.accessMode === "home" ||
    usableBaseDomain(network.domainBase ?? "")
  )
    return "";
  return connectedServerValue(host);
}

/**
 * Where the confirmation mail goes: the address the person chose on the mail
 * page, the one entered for the sign-in, or the account's own. The placeholder of a computer without an account is
 * nobody's; without an address the mail page asks for one.
 */
export function homeAddressEmailValue(host: AddressHost): string {
  const chosen = host.config.network.homeAddressEmail?.trim();
  if (chosen) return chosen;
  const entered = host.config.owner.email.trim();
  if (entered) return entered;
  const account = host.context.auth.signedInAccount.email.trim();
  return account.toLowerCase().endsWith(".invalid") ? "" : account;
}

/** Only a Basement Kit can stay at home without a domain of its own. */
export function homeAccessOnlyAvailableValue(config: StackConfig): boolean {
  return normalizeRunKitSlug(config) === "basement-kit";
}

/**
 * The backend refuses a founding run without a domain unless a Cloud Kit on
 * a kombify VPS gets its managed address, a Basement Kit stays at home, or
 * kombify Cloud gives a homelab with a server at home a kombify.me address
 * (pkg/specv2 `projectFoundDomain` and `RequiresInstallZone`,
 * internal/routes/stacks/wizard_install_zone.go). Without kombify Cloud the
 * person's connected server registers one itself, so such a homelab needs its
 * server first. Since access on the go is the standard, Create asks first
 * instead of sending a run that is refused.
 */
export function remoteAccessNeedsAddressValue(host: AddressHost): boolean {
  const { network } = host.config;
  if (host.process.run !== "found") return false;
  if (managedCloudAddress(host.config)) return false;
  if (usableBaseDomain(network.domainBase ?? "")) return false;
  return !(
    hasServerAtHomeValue(host.config) &&
    ((network.accessMode === "home" &&
      homeAccessOnlyAvailableValue(host.config)) ||
      host.context.auth.lane === "saas" ||
      connectedServerValue(host) !== "" ||
      (host.config.serverProvisioning.mode === "hypervisor" &&
        normalizeRunKitSlug(host.config) === "basement-kit"))
  );
}
