// Containers outside the homelab and units of the operating system.
import type { CanonicalService } from "../../src/lib/api/services.js";
import { AT, STACK } from "../move-look.js";
import { catalogOf } from "./managed-service.js";
import { CLOUD, HOME, MINUTE, ago, type ServerId } from "./shared.js";

/**
 * Containers outside the homelab ("Add to my homelab"): the first can be added,
 * the second names why it cannot yet.
 */
export function observedServices(): CanonicalService[] {
  const observed = (
    key: string,
    name: string,
    server: ServerId,
    adoptable: boolean,
  ): CanonicalService => ({
    id: `look-svc-${key}`,
    kit_deployment_id: STACK,
    server_id: server,
    target_kind: "server",
    placement: {
      observed_at: ago(MINUTE),
      freshness: { state: "recorded", age_seconds: 60 },
    },
    service_key: key,
    service_instance: key,
    name: key,
    application_key: key,
    application_display_name: name,
    role: "application",
    management_state: "observed",
    desired_state: "running",
    observed_state: "running",
    health: { state: "healthy", observed_at: ago(MINUTE) },
    catalog: catalogOf(key, name, "network"),
    placement_class: server === HOME ? "local" : "cloud",
    access: {},
    allowed_actions: adoptable ? ["adopt"] : [],
    adoption: adoptable
      ? {
          preview_available: true,
          execution_available: true,
          release_available: false,
          stack_it: {
            available: true,
            restore_available: false,
            release_original_available: false,
          },
        }
      : {
          preview_available: false,
          execution_available: false,
          release_available: false,
          reason_code: "profile_not_supported",
        },
    inventory_revision: 1,
    source: "discovery",
    provenance: {},
    created_at: AT,
    updated_at: AT,
  });
  return [
    observed("pihole", "Pi-hole", HOME, true),
    observed("uptime-kuma", "Uptime Kuma", CLOUD, false),
  ];
}

/** Units of the home server's operating system; one of them failed. */
export function hostUnits(): CanonicalService[] {
  return [
    "containerd",
    "cron",
    "docker",
    "fail2ban",
    "homelab-agent",
    "networkd-dispatcher",
    "ssh",
    "systemd-journald",
    "systemd-networkd",
    "systemd-resolved",
    "systemd-timesyncd",
    "unattended-upgrades",
  ].map((unit) => {
    const failed = unit === "fail2ban";
    return {
      ...observedServices()[0]!,
      id: `look-unit-${unit}`,
      service_key: `systemd/${unit}`,
      service_instance: "default",
      name: unit,
      application_key: "system",
      application_display_name: "System Services",
      role: "component",
      observed_state: failed ? "error" : "running",
      health: { state: "unknown", observed_at: ago(MINUTE) },
      catalog: undefined,
      allowed_actions: [],
      adoption: undefined,
    };
  });
}
