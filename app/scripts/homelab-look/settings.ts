// Saved settings the current release refuses.
import type {
  PrivilegedRouteDecision,
  SavedSetupDecision,
} from "../../src/lib/api/stacks.js";

// Saved settings the current release refuses, and their correction, for the
// cloud server.
const storedSpec = {
  apiVersion: "stackkit/v2alpha2",
  kind: "StackSpec",
  metadata: { name: "look" },
  kit: { slug: "cloud-kit" },
  access: {
    "cloud-public-admin": {
      authentication: "human+device",
      enrolledDeviceRequired: true,
      exposure: "public",
      ownerStepUpRequired: true,
      privilege: "admin",
    },
  },
  routes: {
    "cloud-hub-public": {
      accessPolicyRef: "cloud-public-admin",
      host: "base.example.com",
    },
  },
};

// The same with a choice, as a server at home has it.
const storedChoiceSpec = {
  ...storedSpec,
  kit: { slug: "basement-kit" },
  access: {
    ...storedSpec.access,
    "public-vault": {
      ...storedSpec.access["cloud-public-admin"],
      privilege: "vault",
    },
  },
  routes: {
    ...storedSpec.routes,
    vault: { accessPolicyRef: "public-vault", host: "vault.example.com" },
  },
};

function choiceOption(
  choice: "local-only" | "keep-remote",
): PrivilegedRouteDecision["options"][number] {
  const { access, routes } = storedChoiceSpec;
  const settled =
    choice === "local-only"
      ? { exposure: "local-only" }
      : { ownerRemoteOptIn: true };
  return {
    choice,
    candidate_spec: {
      ...storedChoiceSpec,
      access: Object.fromEntries(
        Object.entries(access).map(([ref, policy]) => [
          ref,
          { ...policy, ...settled },
        ]),
      ),
    },
    notices: Object.keys(access).map((ref) => ({
      access_policy_ref: ref,
      choice,
      routes: Object.entries(routes)
        .filter(([, route]) => route.accessPolicyRef === ref)
        .map(([route_ref, route]) => ({ route_ref, host: route.host })),
      ends_outside_reach: choice === "local-only",
      summary: "",
    })),
    fresh_second_factor: choice === "keep-remote",
    changes: [],
    correction: choice === "keep-remote" ? "on_server" : "ready",
  };
}

export function refusedSettings(failure: Set<string>) {
  if (failure.has("undone-change")) {
    return {
      saved_setup_decision: {
        reason_code: "setup_changed_meanwhile",
        message: "",
        spec_sha256: "sha256:look",
      } satisfies SavedSetupDecision,
    };
  }
  if (failure.has("settings-reported")) return { stack_spec: storedSpec };
  const attempt = failure.has("settings-running")
    ? "running"
    : failure.has("settings-failed")
      ? "failed"
      : undefined;
  if (attempt || failure.has("settings-choice")) {
    return {
      privileged_route_decision: {
        access_policy_refs: Object.keys(storedChoiceSpec.access),
        refused_fields: Object.keys(storedChoiceSpec.access).map(
          (ref) => `access.${ref}.exposure`,
        ),
        options: [choiceOption("local-only"), choiceOption("keep-remote")],
        ...(attempt ? { attempt } : {}),
      } satisfies PrivilegedRouteDecision,
      stack_spec: storedChoiceSpec,
    };
  }
  const correction = failure.has("settings")
    ? "on_server"
    : failure.has("settings-not-applied")
      ? "not_applied"
      : failure.has("settings-unsupported")
        ? "not_supported"
        : failure.has("settings-unverified")
          ? "unverified"
          : undefined;
  if (!correction) return {};
  const admin = storedSpec.access["cloud-public-admin"];
  const decision: PrivilegedRouteDecision = {
    access_policy_refs: ["cloud-public-admin"],
    refused_fields: ["access.cloud-public-admin.exposure"],
    options: [
      {
        choice: "keep-remote",
        candidate_spec: {
          ...storedSpec,
          access: {
            "cloud-public-admin": { ...admin, ownerRemoteOptIn: true },
          },
        },
        notices: [
          {
            access_policy_ref: "cloud-public-admin",
            choice: "keep-remote",
            routes: [
              { route_ref: "cloud-hub-public", host: "base.example.com" },
            ],
            ends_outside_reach: false,
            summary: "",
          },
        ],
        fresh_second_factor: true,
        changes: [
          {
            field: "access.cloud-public-admin.ownerRemoteOptIn",
            proposed: true,
          },
        ],
        correction,
      },
    ],
  };
  if (failure.has("settings-unsupported")) {
    decision.refused_fields?.push(
      "install.platform.setupPolicy.applicationDefault",
    );
    decision.options[0]?.changes?.push(
      { field: "install.bootstrapLevel", proposed: "identity" },
      {
        field: "install.platform.setupPolicy.applicationDefault",
        stored: "on-demand",
      },
    );
  }
  return { privileged_route_decision: decision, stack_spec: storedSpec };
}
