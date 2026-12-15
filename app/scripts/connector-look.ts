// The throwaway self-hosted look has an owner but no installed hardware.
// Only these synthetic device IDs have data here. Never proxy their writes.
import type { Plugin } from "vite";

export function connectorLook(): Plugin {
  return {
    name: "homelab-owner-connector-look",
    apply: "serve",
    configureServer(server) {
      const pattern =
        /^\/api\/v1\/(service-applications|services|jobs)\/(look-home-(off|on|check|stale|preview|replaced|change|locked|lost|lost-on|pending|recent|job-\d+))(\/connector)?$/;
      let enrolled = false;
      let revision = 1;
      server.middlewares.use(async (req, res, next) => {
        const [path = ""] = (req.url ?? "").split("?", 1);
        const match = pattern.exec(path);
        if (!match) return next();
        const [, resource, id, scenario, suffix] = match;
        const send = (data: unknown, code = 200) => {
          res.writeHead(code, {
            "Content-Type": "application/json",
            "Cache-Control": "no-store",
          });
          res.end(JSON.stringify({ data }));
        };
        if (!resource || !id || !scenario) return send(null, 404);
        const jobId = () => `look-home-job-${revision}`;
        const active =
          scenario === "change"
            ? enrolled
            : [
                "on",
                "stale",
                "check",
                "replaced",
                "recent",
                "lost-on",
              ].includes(scenario);
        const change = {
          action: active ? "revoke" : "ensure",
          expected_inventory_revision: revision,
          review_digest: revision.toString(16).padStart(64, "0"),
          enable_assist_if_missing: active ? undefined : true,
        };
        if (resource === "services" && suffix) {
          if (req.method === "GET") {
            return send({
              service_id: id,
              source_preview: scenario === "preview",
              reason_code:
                scenario === "preview"
                  ? "application_connector_source_preview"
                  : scenario === "locked"
                    ? "service_locked"
                    : scenario === "pending"
                      ? "application_connector_operation_pending"
                      : "",
              dispatchable:
                active && !["stale", "replaced", "recent"].includes(scenario),
              pending: scenario === "pending",
              change: ["preview", "locked", "pending"].includes(scenario)
                ? null
                : change,
              connector:
                active || (scenario === "change" && revision > 1)
                  ? {
                      operation_id: jobId(),
                      status:
                        scenario === "replaced"
                          ? "withdrawal_required"
                          : active
                            ? "active"
                            : "revoked",
                      last_handover_at:
                        scenario === "recent"
                          ? new Date(Date.now() - 15 * 60_000).toISOString()
                          : undefined,
                      mcp_setup:
                        scenario === "check"
                          ? "setup_required"
                          : active && scenario !== "replaced"
                            ? "created"
                            : undefined,
                    }
                  : null,
            });
          }
          if (
            req.method === "POST" &&
            scenario === "change" &&
            req.headers["idempotency-key"]
          ) {
            let raw = "";
            for await (const chunk of req) {
              raw += chunk;
              if (raw.length > 1024) return send(null, 400);
            }
            try {
              const body = JSON.parse(raw);
              if (
                body.owner_approved !== true ||
                Object.entries(change).some(
                  ([key, value]) => body[key] !== value,
                )
              )
                return send(null, 409);
            } catch {
              return send(null, 400);
            }
            enrolled = !enrolled;
            revision++;
            return send(
              {
                job_id: jobId(),
                service_id: id,
                action: "application_connector",
                status: "queued",
              },
              202,
            );
          }
          if (["lost", "lost-on"].includes(scenario) && req.method === "POST")
            return send(null, 502);
          return send(null, 403);
        }
        if (req.method !== "GET" || suffix) return send(null, 404);
        if (resource === "jobs" && id === jobId())
          return send({ id, state: "completed", type: "stackkit_lifecycle" });
        if (resource !== "service-applications") return send(null, 404);
        const name = "Home Assistant · Demo";
        const installed = {
          kit_deployment_id: "look-stack",
          server_id: "look-server",
          application_key: "smart-home",
        };
        return send({
          ...installed,
          application_id: id,
          display_name: name,
          status: "running",
          system: false,
          access: { kind: "internal" },
          provenance: {},
          components: [
            {
              ...installed,
              id,
              name,
              service_key: "home-assistant",
              service_instance: "default",
              source: "stackkits-inventory",
              target_kind: "server",
              placement: { target_kind: "server" },
              desired_state: "running",
              observed_state: "running",
              health: { state: "healthy" },
              access: {},
              mutation_lock:
                scenario === "locked" ? { state: "locked" } : undefined,
              allowed_actions:
                scenario === "locked" ? ["unfreeze"] : ["freeze"],
              inventory_revision: revision,
              management_state: "managed",
              runtime_identity: {
                adapter: "application-compose",
                kind: "docker_compose_service",
                service: "home-assistant",
                container_name: "look-home",
              },
            },
          ],
        });
      });
    },
  };
}
