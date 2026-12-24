import type {
  PlatformOption,
  PlatformService,
} from "#lib/api/useCaseCatalog.js";
import type { StackConfig } from "./types.js";
import { normalizeRunKitSlug } from "./wizardRunRequest.js";

/** `managedAddress`: this Homelab can register a kombify.me address itself. */
export function platformOptionAvailable(
  config: StackConfig,
  option: PlatformOption,
  managedAddress: boolean,
) {
  if (option.realization !== "install") return false;
  if (option.activation !== "reach") return true;
  if (config.network.accessMode !== "anywhere") return false;
  const domain =
    config.network.domainBase?.trim().toLowerCase().replace(/\.$/, "") ?? "";
  if (option.id === "kombify-me") {
    return domain
      ? managedAddress && /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.kombify\.me$/.test(domain)
      : managedAddress &&
          normalizeRunKitSlug(config) === "basement-kit" &&
          config.serverProvisioning.mode !== "kombify-cloud";
  }
  return (
    option.id === "cloudflare-tunnel" &&
    domain !== "" &&
    !/(^|\.)(localhost|local|internal|arpa|test|invalid|example|home|lan|kombify\.me)$/.test(
      domain,
    )
  );
}

// Changing servers or access can invalidate a choice even if the user
// jumps over the platform page. Never substitute a different provider.
export function prunePlatformServices(
  config: StackConfig,
  services: PlatformService[],
  managedAddress: boolean,
) {
  const kit = normalizeRunKitSlug(config);
  for (const [id, value] of Object.entries(config.platformServices ?? {})) {
    const service = services.find(
      (entry) => entry.id === id && entry.kits.includes(kit),
    );
    if (
      !service ||
      ![service.default, ...service.alternatives].some(
        (option) =>
          option.id === value &&
          platformOptionAvailable(config, option, managedAddress),
      )
    ) {
      delete config.platformServices?.[id];
    }
  }
}
