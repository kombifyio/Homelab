// kombify Connect and edge devices.
import type { ConnectDevice } from "../../src/lib/api/connectDevices.js";
import type { EdgeDevice } from "../../src/lib/api/edgeDevices.js";
import { DAY, MINUTE, ago } from "./shared.js";

export function connectDevices(): { devices: ConnectDevice[] } {
  const installation = (
    id: string,
    app: string,
    platform: string,
    name: string,
    version: string,
    seenAgo: number,
  ) => ({
    installation_id: id,
    app_id: app,
    platform,
    display_name: name,
    app_version: version,
    status: "active",
    created_at: ago(40 * DAY),
    last_seen_at: ago(seenAgo),
    environments: [
      {
        environment_id: "look-environment",
        label: "Home",
        role: "owner" as const,
        status: "linked" as const,
      },
    ],
  });
  return {
    devices: [
      {
        device_id: "look-phone",
        grouping: "device_ref",
        display_name: "Alex's phone",
        platform: "android",
        last_seen_at: ago(2 * MINUTE),
        installations: [
          installation(
            "inst-phone-workbench",
            "workbench-mobile",
            "android",
            "Alex's phone",
            "0.8.2",
            2 * MINUTE,
          ),
          installation(
            "inst-phone-companion",
            "companion",
            "android",
            "Alex's phone",
            "0.5.0",
            5 * MINUTE,
          ),
        ],
      },
      {
        device_id: "look-laptop",
        grouping: "device_ref",
        display_name: "Work laptop",
        platform: "windows",
        last_seen_at: ago(4 * MINUTE),
        installations: [
          installation(
            "inst-laptop-homelab",
            "homelab-windows",
            "windows",
            "Work laptop",
            "0.3.12",
            4 * MINUTE,
          ),
          installation(
            "inst-laptop-workbench",
            "workbench-desktop",
            "windows",
            "Work laptop",
            "0.3.12",
            4 * MINUTE,
          ),
        ],
      },
      {
        device_id: "look-macbook",
        grouping: "device_ref",
        display_name: "Sam's MacBook",
        platform: "macos",
        last_seen_at: ago(3 * DAY),
        installations: [
          installation(
            "inst-macbook-workbench",
            "workbench-desktop",
            "macos",
            "Sam's MacBook",
            "0.3.10",
            3 * DAY,
          ),
        ],
      },
    ],
  };
}

const BOX_SETTINGS = { schema: "speechkit.box_settings.v1" as const };

export function edgeDevices(): {
  scope: "subject";
  edge_devices: EdgeDevice[];
} {
  return {
    scope: "subject",
    edge_devices: [
      {
        device_id: "dev_lookbox0001",
        kind: "kombify-box",
        board: "ESP32-S3 AMOLED",
        firmware_version: "1.4.2",
        display_name: "Kitchen Box",
        local_ip: "192.168.178.41",
        created_at: ago(60 * DAY),
        last_seen_at: ago(MINUTE),
        reported: {},
        settings: { ...BOX_SETTINGS, revision: 3 },
        sync: { applied_revision: 3 },
        firmware_update: { state: "current", version: "1.4.2" },
      },
      {
        device_id: "dev_lookwatch001",
        kind: "kombify-watch",
        board: "Watch S3",
        firmware_version: "0.6.1",
        display_name: "Sam's Watch",
        created_at: ago(20 * DAY),
        last_seen_at: ago(2 * DAY),
        reported: {},
        settings: { ...BOX_SETTINGS, revision: 1 },
        sync: { applied_revision: 1 },
        firmware_update: { state: "idle" },
      },
    ],
  };
}
