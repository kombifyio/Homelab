// The throwaway self-hosted look for a populated Modern Homelab: one StackKit
// deployment with two servers, one at home and one in the cloud. The self-
// hosted edition has no such data, so the reads of the Dashboard, People &
// devices (/actors) and the Services page's Placement Board answer synthetic
// values, all consistent with the registry of the move look (same deployment,
// same servers, same applications).
//
// kombify Connect and the Gateway's edge devices are read cross-origin with an
// Auth0 token a local build never has. This plugin therefore also rewrites two
// client modules while they are served (never on disk): the token stub and the
// two Gateway URLs of connectDevices.ts and edgeDevices.ts, so the reads reach
// this server instead. A missing anchor warns; the devices then read as
// unavailable, as they do without this look.
//
// The only POSTs answered are the start of a move, the owner's recovery setup,
// the read of a server's backups, a rollout retry and — on a page opened with
// `?look=modern-unfinished` — the refusal of a new change while the last one
// is unfinished (`?look=no-plan` shows a page to an account without a kombify
// plan, as the hosted service does); the first two are remembered in a cookie of that browser, so one capture never
// changes another. The recovery envelope is sealed for real, with an invented
// key and code. Set the cookie `homelab_look_recovery` to `write`,
// `acknowledge`, `confirmed` or `step-up` for the other states. Open a page
// with `?failure=deletion` to see a managed server the provider has not deleted
// yet, with `?failure=backup-copy` to see a nightly backup whose copy to the
// other location failed, with `?failure=repair` to see an application Homelab could not repair
// and whose restart is refused by a fault on kombify's side, with
// `?failure=plan-changed` to see a restart the server refuses because the
// homelab was changed after the approval, or with
// `?failure=stopped-change` to see the dashboard of a Modern Homelab whose
// last change stopped on the home server (no rented server to retry on), with
// `?failure=server-elsewhere` or `?failure=server-unassigned` to see it while
// no server is assigned to the homelab, or the
// page that configures an app (`/stacks/look-stack/use-cases/configure`) with
// `?failure=server-busy` or `?failure=server-stayed-busy` to see its change
// wait for the server's backup, or not start because that took too long. The
// cloud server's
// page (`/stacks/look-stack/servers/look-cloud`) shows saved settings its
// release no longer accepts, as a self-hosted Homelab answers: with
// `?failure=settings` and a correction only the server itself can take, with
// `?failure=settings-choice` and one the owner can accept here for two pages,
// with `?failure=settings-running` and one the server is working on, with
// `?failure=settings-failed` and one the server did not take over, with
// `?failure=settings-not-applied` and a set-up Homelab has no applied StackSpec
// of (the stack is not running, so "Repeat the set-up" is offered), with
// `?failure=settings-unsupported` and one the release does not take,
// with `?failure=settings-unverified` and one the release could not be asked
// about, before the server sent its first recovery report, with
// `?failure=settings-reported` reported by the server alone. With
// `?failure=undone-change` it shows a rollback that kept the saved setup; its
// confirmation is answered as if another setup had been saved meanwhile.
// Open `/services/look-app-homeassistant` with `?failure=incident-` and
// `permission`, `restart`, `recovered`, `unnamed`, `server`, `unclear`, `again`, `earlier`, `resolved`
// or `unreadable` to read the problem case of a Home Assistant taken over.
// Open the Dashboard with `?home=<state>` (see homeRestore below) to see a
// homelab whose managed server is gone, on its way back or back. Open a server with
// `?copykey=` and `kombify`, `recovery`, `old`, `to-owner`, `failed`, `owner`,
// `to-kombify`, `step-up` or `step-up-file` to see who holds the key to the
// backup in another location. Open `/services/look-app-vaultwarden` with
// `?restart=running`, `starting`, `broken`, `silent`, `lost` or `lost-undone`
// (the answer got lost; the server finds out later) and restart the
// application to see it come up, keep starting, fail, or its server send no
// report after the restart. Open `/services/look-app-mealie` or
// `/services?service=look-svc-mealie` with `?dbmove=start` and switch its
// database to see the move run and succeed, with `?dbmove=failed` to see it
// return by itself, and with `?dbmove=running`, `open` or `stuck` to see a move
// that was started earlier: it still runs, waits for the owner, or did not get
// back to the old version. Without the parameter the page keeps its state, as
// after a reload. Open the Security page of the home server or the page of
// Vaultwarden (`?tab=activity`) with `?update=` and `offered`, `returned`,
// `returned-data`, `unfinished`, `unconfirmed`, `unchanged`, `job-lost` or `job-refused` to see how the
// update of the home's software is described, or `app-not-started`,
// `app-returned` and `app-returned-only` for the update of the app.
// Open `/services/look-app-homeassistant` with `?adoption=container` (or
// `review`, the same state) and take it over to read what the server found and
// decide each point, or with `?adoption=haos` to see a Home Assistant OS that
// kombify only shows.
// `?adoption=expired` shows an approval whose time ran out, `?adoption=consent`
// (settings of Home Assistant) one taken over earlier that nobody approved yet,
// `?adoption=given` one whose rights can be taken back and given again.
// Open `/services/existing` with `?adoption=container` to choose one of the
// installations found, `?adoption=resume` to come back to earlier decisions,
// `?adoption=replaced` when the container was replaced since, `?adoption=none`
// without a server.
// Serve-only; never part of a build; never proxies a write.
import type { IncomingMessage, ServerResponse } from "node:http";
import type { Plugin } from "vite";
import { adoptionRoutes } from "./homelab-look/adoption.js";
import { existingInstallationRoutes } from "./homelab-look/existing-installations.js";
import { actionRoutes } from "./homelab-look/routes-actions.js";
import { detailRoutes } from "./homelab-look/routes-detail.js";
import { pageRoutes } from "./homelab-look/routes-page.js";
import { readRoutes } from "./homelab-look/routes-reads.js";
import { restoreRoutes } from "./homelab-look/routes-restore.js";
import { PASS, type LookContext, lookContext } from "./homelab-look/context.js";
import {
  REWRITES,
  SET_STRATA_PRESET_IN_STORE,
} from "./homelab-look/rewrites.js";

export { identity, recoveryPost } from "./homelab-look/identity.js";
export { RECOVERY_COOKIE } from "./homelab-look/shared.js";

// The order is the routing: the first stage that answers wins.
const STAGES: ReadonlyArray<(context: LookContext) => typeof PASS | void> = [
  pageRoutes,
  adoptionRoutes,
  existingInstallationRoutes,
  restoreRoutes,
  actionRoutes,
  readRoutes,
  detailRoutes,
];

export function homelabLook(backend: string): Plugin {
  return {
    name: "homelab-populated-look",
    apply: "serve",
    enforce: "pre",
    transform(code, id) {
      const file = id.split("?", 1)[0]!.replace(/\\/g, "/");
      if (file.endsWith("/src/lib/stores/dashboardPreset.svelte.ts"))
        return { code: code + SET_STRATA_PRESET_IN_STORE, map: null };
      const key = Object.keys(REWRITES).find((suffix) => file.endsWith(suffix));
      if (!key) return null;
      let result = code;
      for (const [from, to] of REWRITES[key]!) {
        if (!result.includes(from)) {
          this.warn(
            `homelab look: anchor not found in ${key}; devices read as unavailable`,
          );
          return null;
        }
        result = result.replace(from, to);
      }
      return { code: result, map: null };
    },
    configureServer(server) {
      server.middlewares.use(
        (req: IncomingMessage, res: ServerResponse, next) => {
          const context = lookContext(backend, req, res, next);
          for (const stage of STAGES) {
            if (stage(context) !== PASS) return;
          }
        },
      );
    },
  };
}
