// The service, registry and application lists.
import type {
  CanonicalService,
  ServiceApplication,
} from "../../src/lib/api/services.js";
import type { StackOperationService } from "../../src/lib/api/stacks.js";
import { SERVERS, STACK, buildRegistry } from "../move-look.js";
import { APPLICATIONS, shownApplications } from "./applications.js";
import {
  DATABASE_SERVICE,
  mealieDatabase,
  openedDatabaseMove,
} from "./database.js";
import { managedService } from "./managed-service.js";
import { hostUnits, observedServices } from "./observed.js";
import { HOME, MINUTE, ago } from "./shared.js";

export function canonicalServices(
  moved: Set<string>,
  database = openedDatabaseMove("start"),
): CanonicalService[] {
  return [
    ...Object.keys(APPLICATIONS).map((key) => managedService(key, moved)),
    mealieDatabase(database, moved),
    ...observedServices(),
    ...hostUnits(),
  ];
}

/**
 * The registry lists every row of a home: the applications, the database that
 * belongs to one of them, and the units of the operating system.
 */
export function registryView(moved: Set<string>) {
  const registry = buildRegistry(shownApplications(moved), new Set());
  const mealie = registry.services.find(
    (item) => item.id === "look-svc-mealie",
  );
  return {
    ...registry,
    services: [
      ...registry.services,
      ...(mealie
        ? [
            {
              ...mealie,
              id: DATABASE_SERVICE,
              name: "mealie-postgres",
              display_name: "Mealie",
              url: undefined,
              port: undefined,
            },
          ]
        : []),
      ...hostUnits().map((unit) => ({
        id: unit.id,
        name: unit.name,
        display_name: unit.name,
        application_key: unit.application_key,
        type: "system",
        status: unit.observed_state,
        management_state: unit.management_state,
        kit_deployment_id: STACK,
        stack_name: "Home",
        server_id: HOME,
        server_name: SERVERS[HOME].name,
      })),
    ],
  };
}

/** Home Assistant and its database after every automatic repair failed. */
function unrepaired(component: CanonicalService): CanonicalService[] {
  const failed: CanonicalService = {
    ...component,
    health: { ...component.health, repair_refusal: "failed" },
  };
  return [
    failed,
    {
      ...failed,
      id: `${component.id}-db`,
      name: `${component.name}-db`,
      service_key: `${component.service_key}-db`,
      role: "database",
    },
  ];
}

export function serviceApplications(
  moved: Set<string>,
  repairFailed = false,
  database = openedDatabaseMove("start"),
): ServiceApplication[] {
  return Object.keys(APPLICATIONS).map((key) => {
    const component = managedService(key, moved);
    const application = APPLICATIONS[key]!;
    return {
      application_id: `look-app-${key}`,
      kit_deployment_id: STACK,
      server_id: application.server,
      application_key: key,
      display_name: application.name,
      status: component.observed_state,
      access: {
        kind: "public",
        address: application.url,
        open_url: application.url,
      },
      components:
        repairFailed && key === "homeassistant"
          ? unrepaired(component)
          : key === "mealie"
            ? [component, mealieDatabase(database, moved)]
            : [component],
      observed_at: ago(MINUTE),
      system: false,
      provenance: {},
      allowed_actions: component.allowed_actions,
      catalog: component.catalog,
      version: component.version,
      placement_class: component.placement_class,
    };
  });
}

export function operationServices(moved: Set<string>): StackOperationService[] {
  return Object.entries(APPLICATIONS).map(([key, application]) => ({
    id: `look-svc-${key}`,
    name: key,
    display_name: application.name,
    type: "application",
    status: moved.has(key) ? "stopped" : "running",
    url: application.url,
    port: application.port,
    target_server: SERVERS[application.server].name,
    target_server_id: application.server,
    desired_state: "running",
    observed_state: moved.has(key) ? "stopped" : "running",
    allowed_actions: ["stop", "restart"],
  }));
}
