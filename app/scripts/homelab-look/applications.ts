// The applications of the two servers.
import { type Application } from "../move-look.js";
import { CLOUD, HOME } from "./shared.js";

export type Look = Application & { category: string; version: string };

export const APPLICATIONS: Record<string, Look> = {
  immich: {
    name: "Immich",
    server: HOME,
    port: 2283,
    url: "https://photos.home.example.com",
    category: "media",
    version: "v1.131.0",
  },
  jellyfin: {
    name: "Jellyfin",
    server: HOME,
    port: 8096,
    url: "https://media.home.example.com",
    category: "media",
    version: "10.10.7",
  },
  homeassistant: {
    name: "Home Assistant",
    server: HOME,
    port: 8123,
    url: "https://home.home.example.com",
    category: "home-automation",
    version: "2026.12.1",
  },
  vaultwarden: {
    name: "Vaultwarden",
    server: HOME,
    port: 8080,
    url: "https://vault.home.example.com",
    category: "security",
    version: "1.33.2",
  },
  nextcloud: {
    name: "Nextcloud",
    server: CLOUD,
    port: 8081,
    url: "https://files.cloud.example.com",
    category: "productivity",
    version: "31.0.4",
  },
  mealie: {
    name: "Mealie",
    server: CLOUD,
    port: 9925,
    url: "https://recipes.cloud.example.com",
    category: "productivity",
    version: "2.4.1",
  },
  gitea: {
    name: "Gitea",
    server: CLOUD,
    port: 3000,
    url: "https://git.cloud.example.com",
    category: "development",
    version: "1.23.3",
  },
};

/** The applications as the registry shows them: a started move is running. */
export function shownApplications(
  moved: Set<string>,
): Record<string, Application> {
  return Object.fromEntries(
    Object.entries(APPLICATIONS).map(([key, application]) => [
      key,
      moved.has(key)
        ? {
            ...application,
            move: {
              job_id: `relocation-${key}`,
              job_state: "running",
              unwind_protocol: 1,
              can_unwind: false,
            },
          }
        : application,
    ]),
  );
}
