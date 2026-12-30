// The list reads of the Dashboard, People & devices and Services.
import { STACK, cookieValues } from "../move-look.js";
import { lookDatabaseMove } from "./database.js";
import { connectDevices, edgeDevices } from "./devices.js";
import { unfinishedLook, useCaseConfigurationView } from "./flows.js";
import {
  lostOperations,
  lostServer,
  managedDeployment,
} from "./home-restore.js";
import { identity } from "./identity.js";
import { cockpit, operations, withoutServer } from "./operations.js";
import { canonicalServer, homelabView, kitDeployment } from "./servers.js";
import {
  canonicalServices,
  registryView,
  serviceApplications,
} from "./services.js";
import { CLOUD, HOME, HOUR, RECOVERY_COOKIE, ago } from "./shared.js";
import { PASS, type LookContext } from "./context.js";

export function readRoutes(context: LookContext) {
  const {
    req,
    next,
    path,
    send,
    moved,
    failures,
    repairFailed,
    failureKind,
    home,
    copyKeyState,
  } = context;
  const database = lookDatabaseMove(req);

  if (req.method !== "GET") return next();
  // Without a journey the first-run introduction never covers the page.
  if (path.startsWith("/api/v1/onboarding/")) return send(404, {});

  if (home) {
    const running = lostServer(home);
    switch (path) {
      case "/api/v1/homelab":
        return send(200, {
          data: {
            ...homelabView(),
            kit_deployments: [managedDeployment()],
          },
        });
      case `/api/v1/stacks/${STACK}/operations`:
        return send(200, { data: lostOperations(moved, home) });
      case "/api/v1/servers":
        return send(200, { data: running });
      case "/api/v1/services":
        return send(200, {
          data: canonicalServices(moved)
            .filter((item) => running.length > 0 && item.server_id === CLOUD)
            .map((item) =>
              running[0]!.connection.state === "connected"
                ? item
                : {
                    ...item,
                    observed_state: "unknown",
                    health: {
                      state: "unknown",
                      observed_at: ago(3 * HOUR),
                    },
                  },
            ),
        });
    }
  }

  if (unfinishedLook(req)) {
    if (path === "/api/v1/stacks")
      return send(200, { data: [kitDeployment()] });
    if (path === `/api/v1/stacks/${STACK}`)
      return send(200, { data: kitDeployment() });
    if (path === `/api/v1/stacks/${STACK}/use-cases/configuration`)
      return send(200, { data: useCaseConfigurationView() });
  }

  switch (path) {
    case "/api/v1/homelab":
      return send(200, { data: homelabView() });
    case `/api/v1/stacks/${STACK}/operations`:
      return send(200, {
        data: withoutServer(operations(moved, failureKind), failures),
      });
    case `/api/v1/stacks/${STACK}/identity`:
      return send(200, {
        data: identity(
          copyKeyState && copyKeyState !== "recovery"
            ? new Set(["confirmed", copyKeyState])
            : cookieValues(req, RECOVERY_COOKIE),
        ),
      });
    case "/api/v1/wizard/runs/active":
      return send(200, { data: { run: null } });
    case "/api/v1/servers":
      return send(200, {
        data: [canonicalServer(HOME), canonicalServer(CLOUD)],
      });
    case "/api/v1/services":
      return send(200, { data: canonicalServices(moved, database) });
    case "/api/v1/service-applications":
      return send(200, {
        data: serviceApplications(moved, repairFailed, database),
      });
    case "/api/v1/registry/services":
      return send(200, { data: registryView(moved) });
    case "/api/v1/monitor/cockpit":
      return send(200, { data: cockpit(moved) });
    case "/api/v1/monitor/alerts":
      return send(200, { data: [] });
    case "/v1/connect/devices":
      return send(200, connectDevices());
    case "/v1/connect/edge-devices":
      return send(200, edgeDevices());
  }
  return PASS;
}
