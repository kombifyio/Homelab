// Connect an existing local-only node, read its live health and disconnect.
// Verify revocation on the node and absence in Cloud before releasing the guest.
import { expect } from "@playwright/test";

type Json = Record<string, any>;

export const CONNECTED_FREE_SCHEMA = "homelab.connected-free/v1";
export const CONNECTED_FREE_STEPS = [
  "existing-runtime-connect",
  "cloud-enrollment",
  "monitoring-read",
  "disconnect-rollback",
] as const;

/** pkg/runtimehealth FreshHeartbeatWindow. */
export const FRESH_HEARTBEAT_SECONDS = 90;
const POLL_MS = 2_000;

/** The workspace the public installer and the Guard's access manifest share. */
const HOMELAB_DIR = "/root/my-homelab";
const INSTALL_UNIT = "connected-free-local-install";
const INSTALL_BUDGET_MS = 7 * 60_000;
const NODE_PATH =
  "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/root/.local/bin";

export interface ConnectedFreeDeps {
  forwardDeadline: number;
  /** Runs a command on the server as root and returns its stdout. */
  root: (command: string, timeout?: number) => Promise<string>;
  /** The Free owner's email: the node's local Owner, never written to evidence. */
  ownerEmail: string;
  /** Exact adopted StackKits release tag (vX.Y.Z) from scripts/os-compat/depot-matrix.json. */
  stackkitReleaseVersion: string;
  /** Creates the install-command run, enrolls the server with it and waits for Connected. */
  connect: () => Promise<{
    stackId: string;
    serverId: string;
    workerId: string;
  }>;
  /** GET /api/v1/servers/{id}; null when the product answers 404. */
  readServer: (serverId: string) => Promise<Json | null>;
  /** GET /api/v1/servers, every server of the owner. */
  listServers: () => Promise<Json[]>;
  /** GET on the owner API, returning its data. */
  get: (apiPath: string) => Promise<Json>;
  /** POST /api/v1/servers/{id}/detach; returns its receipt. */
  detach: (serverId: string) => Promise<Json>;
  /** Removes the Cloud stack record and waits until the owner no longer lists it. */
  destroyStack: (stackId: string) => Promise<void>;
  shellQuote: (value: string) => string;
  delay: (ms: number) => Promise<unknown>;
}

interface NodeFacts {
  stackkitPath: string;
  stackkitSha256: string;
  stackkitVersion: string;
  machineIdSha256: string;
  bootId: string;
}

const STACKKIT_RELEASE_TAG_RE = /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/;
const STACKKIT_CLI_VERSION_LINE_RE =
  /^stackkit version (v?(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*))$/;

/**
 * Normalizes the first line of `stackkit version` (`stackkit version v?X.Y.Z`)
 * to the canonical `vX.Y.Z` release tag and fails closed on any other output.
 */
export function normalizeStackKitCliVersion(output: string): string {
  const firstLine = String(output ?? "").split(/\r?\n/, 1)[0]?.trim() ?? "";
  const match = STACKKIT_CLI_VERSION_LINE_RE.exec(firstLine);
  if (!match?.[1]) {
    throw new Error(
      `Unexpected stackkit version output (expected "stackkit version v?X.Y.Z"): ${JSON.stringify(firstLine)}`,
    );
  }
  return match[1].startsWith("v") ? match[1] : `v${match[1]}`;
}

const seconds = (value: unknown) => Date.parse(String(value ?? "")) / 1000;

async function nodeFacts(deps: ConnectedFreeDeps): Promise<NodeFacts> {
  // One key=value line per fact, so a fact that prints nothing shifts no other.
  const out = await deps.root(
    `export ${NODE_PATH}; bin="$(command -v stackkit)"; echo "path=$bin"; ` +
      `echo "sha256=$(sha256sum "$bin" | cut -d' ' -f1)"; echo "version=$(stackkit version 2>&1 | head -n 1)"; ` +
      `echo "machine=$(sha256sum /etc/machine-id | cut -d' ' -f1)"; echo "boot=$(cat /proc/sys/kernel/random/boot_id)"`,
  );
  const fact = (key: string) =>
    (out.split("\n").find((line) => line.startsWith(`${key}=`)) ?? "")
      .slice(key.length + 1)
      .trim();
  const facts = {
    stackkitPath: fact("path"),
    stackkitSha256: fact("sha256"),
    stackkitVersion: fact("version"),
    machineIdSha256: fact("machine"),
    bootId: fact("boot"),
  };
  expect(
    facts.stackkitPath,
    "the node has the StackKits CLI installed",
  ).not.toBe("");
  expect(facts.stackkitSha256).toMatch(/^[a-f0-9]{64}$/);
  expect(
    normalizeStackKitCliVersion(facts.stackkitVersion),
    `the installed stackkit CLI version matches the adopted release lock (${deps.stackkitReleaseVersion})`,
  ).toBe(deps.stackkitReleaseVersion);
  return facts;
}

/** Every StackKits Compose container (including stopped/extra): name, id, status, start time and restart count. */
async function workload(deps: ConnectedFreeDeps): Promise<Map<string, string>> {
  const out = await deps.root(
    "docker ps -aq --filter label=com.docker.compose.project | xargs -r docker inspect " +
      "-f '{{.Name}} {{.Id}} {{.State.Status}} {{.State.StartedAt}} {{.RestartCount}}'",
  );
  return new Map(
    out
      .split("\n")
      .filter(Boolean)
      .map((line) => [line.split(" ")[0] ?? "", line] as [string, string]),
  );
}

function expectWorkloadUnchanged(
  before: Map<string, string>,
  after: Map<string, string>,
  when: string,
) {
  const beforeNames = [...before.keys()].sort();
  const afterNames = [...after.keys()].sort();
  expect(
    afterNames,
    `${when}: Compose container set is identical (no missing or extra containers)`,
  ).toEqual(beforeNames);
  for (const name of beforeNames) {
    expect(
      after.get(name),
      `${when}: container ${name} keeps its id, status, start time and restart count`,
    ).toBe(before.get(name));
  }
}

async function localVerify(deps: ConnectedFreeDeps, when: string) {
  await deps
    .root(
      `export ${NODE_PATH}; cd ${HOMELAB_DIR} && stackkit verify --json >/dev/null`,
      300_000,
    )
    .catch((error) => {
      throw new Error(
        `${when}: the node's own stackkit verify failed: ${String(error).slice(0, 1200)}`,
      );
    });
}

async function guardService(deps: ConnectedFreeDeps) {
  return (
    await deps.root("systemctl is-active homelab-agent.service || true")
  ).trim();
}

interface GuardEnrollmentFacts {
  etcSize: number;
  stateCopySize: number;
  state: string;
  reason: string;
}

/** Reads only non-secret size/state metadata for local Guard enrollment custody. */
async function guardEnrollmentFacts(
  deps: ConnectedFreeDeps,
): Promise<GuardEnrollmentFacts> {
  const script = [
    'for pair in "etc:/etc/homelab/agent-enrollment.json" "state_copy:/var/lib/homelab/guard/agent-enrollment.json"; do',
    '  key="${pair%%:*}"; p="${pair#*:}"',
    '  if [ -L "$p" ]; then exit 1; elif [ -e "$p" ]; then [ -f "$p" ] && sz="$(stat -c %s "$p" 2>/dev/null)" || exit 1; else sz="-1"; fi',
    '  echo "${key}_size=${sz}"',
    "done",
    'if [ -f /var/lib/homelab/guard/enrollment-state.json ]; then',
    `  python3 -c 'import json; d=json.load(open("/var/lib/homelab/guard/enrollment-state.json")); print("enrollment_state=" + str(d.get("state",""))); print("enrollment_reason=" + str(d.get("reason","")))' 2>/dev/null || { echo "enrollment_state=unreadable"; echo "enrollment_reason="; }`,
    "else",
    '  echo "enrollment_state=absent"; echo "enrollment_reason="',
    "fi",
  ].join("\n");
  const out = await deps.root(script, 30_000);
  const val = (key: string) =>
    (out.split("\n").find((line) => line.startsWith(`${key}=`)) ?? "")
      .slice(key.length + 1)
      .trim();
  return {
    etcSize: Number.parseInt(val("etc_size"), 10),
    stateCopySize: Number.parseInt(val("state_copy_size"), 10),
    state: val("enrollment_state"),
    reason: val("enrollment_reason"),
  };
}

function safeDiagToken(value: string): string {
  const cleaned = String(value ?? "").trim();
  return /^[a-zA-Z0-9._-]{1,64}$/.test(cleaned) ? cleaned : "unknown";
}

async function installerFailureDiagnostics(
  deps: ConnectedFreeDeps,
): Promise<string> {
  // Allowlist fixed non-secret diagnostic fields only; never emit raw installer journal output.
  const script = [
    `for prop in ActiveState SubState Result ExecMainStatus ExecMainCode; do`,
    `  val="$(systemctl show -p "$prop" --value ${INSTALL_UNIT} 2>/dev/null || echo unknown)"`,
    `  echo "$prop=$val"`,
    `done`,
    `command -v stackkit >/dev/null 2>&1 && echo "stackkit_present=yes" || echo "stackkit_present=no"`,
    `test -d ${HOMELAB_DIR} && echo "homelab_dir_present=yes" || echo "homelab_dir_present=no"`,
    `command -v docker >/dev/null 2>&1 && echo "docker_present=yes" || echo "docker_present=no"`,
    `echo "root_free_mib=$(df -Pm / | awk 'NR==2 {print $4}')"`,
  ].join("\n");
  const out = await deps.root(script, 30_000).catch(() => "");
  const fields = [
    "ActiveState",
    "SubState",
    "Result",
    "ExecMainStatus",
    "ExecMainCode",
    "stackkit_present",
    "homelab_dir_present",
    "docker_present",
    "root_free_mib",
  ];
  const val = (key: string) =>
    (out.split("\n").find((line) => line.startsWith(`${key}=`)) ?? "")
      .slice(key.length + 1)
      .trim();
  return fields.map((key) => `${key}=${safeDiagToken(val(key))}`).join(" ");
}

/**
 * The node runs the public Basement one-line installer (Standard Mode, core
 * only) detached from the SSH session: its Apply reloads sshd and the firewall.
 */
async function installLocalOnlyNode(deps: ConnectedFreeDeps) {
  expect(
    deps.stackkitReleaseVersion,
    "the adopted StackKits release tag is resolved from scripts/os-compat/depot-matrix.json",
  ).toMatch(STACKKIT_RELEASE_TAG_RE);
  // Genuine private-NAT guest: never set a network environment override.
  const env = [
    "HOME=/root",
    "STACKKIT_INSTALL_MODE=auto",
    `STACKKIT_RELEASE_VERSION=${deps.stackkitReleaseVersion}`,
    "STACKKIT_LOCAL_ONLY=1",
    `HOMELAB_DIR=${HOMELAB_DIR}`,
    `STACKKIT_ADMIN_EMAIL=${deps.ownerEmail}`,
    "STACKKIT_USE_CASES=",
  ].map((pair) => `--setenv=${deps.shellQuote(pair)}`);
  // --no-block: a oneshot start job otherwise lasts the whole install. The
  // owner email is on this command line, so a failure names it redacted.
  await deps
    .root(
      [
        "systemd-run",
        "--no-block",
        `--unit=${INSTALL_UNIT}`,
        "--property=Type=oneshot",
        "--property=RemainAfterExit=yes",
        "--working-directory=/root",
        ...env,
        "sh -c 'curl -fsSL https://base.stackkit.cc | sh'",
      ].join(" "),
    )
    .catch((error) => {
      throw new Error(
        `The Basement installer unit did not start: ${String(error).split(deps.ownerEmail).join("<owner>").slice(0, 1200)}`,
      );
    });
  const deadline = Math.min(deps.forwardDeadline - 120_000, Date.now() + INSTALL_BUDGET_MS);
  let state = "";
  while (Date.now() < deadline) {
    // A connection refused while sshd reloads is retried like any poll.
    state = await deps
      .root(`systemctl show -p ActiveState --value ${INSTALL_UNIT}`, 30_000)
      .then((out) => out.trim())
      .catch(() => "unreachable");
    if (state === "active" || state === "failed") break;
    await deps.delay(Math.min(5_000, Math.max(0, deadline - Date.now())));
  }
  if (state !== "active") {
    // Allowlist fixed diagnostic fields only: never emit raw installer journal lines (may contain activation links).
    const diagnostics = await installerFailureDiagnostics(deps);
    throw new Error(
      `The Basement one-line installer did not complete (unit ${safeDiagToken(state || "unknown")}): ${diagnostics}`,
    );
  }
}

/** Polls the server until accept holds, bounded by its heartbeat silence on the control plane. */
async function waitForServer(
  deps: ConnectedFreeDeps,
  serverId: string,
  accept: (server: Json) => boolean,
  what: string,
  limitSeconds: number,
): Promise<Json> {
  const runnerCap = Math.min(deps.forwardDeadline, Date.now() + limitSeconds * 1000);
  let last: Json | null = null;
  while (Date.now() < runnerCap) {
    last = await deps.readServer(serverId);
    if (last && accept(last)) return last;
    await deps.delay(POLL_MS);
  }
  throw new Error(
    `The server did not show ${what} within ${limitSeconds}s; last=${JSON.stringify(last?.connection ?? null)}`,
  );
}

export async function runConnectedFreeJourney(
  deps: ConnectedFreeDeps,
): Promise<Json> {
  const checks: Json[] = [];

  // Precondition: a local-only StackKits node with a running workload and no Guard.
  await installLocalOnlyNode(deps);
  const factsBefore = await nodeFacts(deps);
  const workloadBefore = await workload(deps);
  expect(
    workloadBefore.size,
    "the local-only node runs its StackKits workload",
  ).toBeGreaterThan(0);
  await localVerify(deps, "before connect");
  const enrollmentBefore = await guardEnrollmentFacts(deps);
  expect(
    enrollmentBefore.etcSize <= 0 && enrollmentBefore.stateCopySize <= 0,
    "the node has no populated Guard enrollment before it connects",
  ).toBe(true);

  // existing-runtime-connect
  if (deps.forwardDeadline - Date.now() < 90_000) throw new Error("Too little time left to connect and verify the node");
  const { stackId, serverId, workerId } = await deps.connect();
  expect(workerId, "the connected server names its Guard").not.toBe("");
  const factsConnected = await nodeFacts(deps);
  expect(
    factsConnected,
    "connecting neither reinstalled StackKits nor rebooted the node",
  ).toEqual(factsBefore);
  expectWorkloadUnchanged(
    workloadBefore,
    await workload(deps),
    "after connect",
  );
  await localVerify(deps, "after connect");
  checks.push({
    id: "existing-runtime-connect",
    status: "passed",
    stack_id: stackId,
    server_id: serverId,
    worker_id: workerId,
    stackkit_version: factsBefore.stackkitVersion,
    stackkit_sha256: factsBefore.stackkitSha256,
    workload_containers: workloadBefore.size,
    workload_unchanged: true,
    reinstalled: false,
    rebooted: false,
  });

  // cloud-enrollment
  const enrolled = await waitForServer(
    deps,
    serverId,
    (server) => server.connection?.state === "connected",
    "connected",
    FRESH_HEARTBEAT_SECONDS,
  );
  expect(
    String(enrolled.worker_id ?? ""),
    "the server is bound to the enrolled Guard",
  ).toBe(workerId);
  const listed = (await deps.listServers()).filter(
    (server) => server.kit_deployment_id === stackId,
  );
  expect(
    listed.map((server) => String(server.id)),
    "Cloud lists exactly this server for the stack",
  ).toEqual([serverId]);
  const capabilities = enrolled.capabilities ?? {};
  expect(
    typeof capabilities.identity_binding,
    "the Guard's identity binding is persisted",
  ).toBe("string");
  expect(
    Number(capabilities.credential_generation),
    "the Guard's enrollment generation is persisted",
  ).toBeGreaterThanOrEqual(0);
  const guardConnected = await guardService(deps);
  expect(guardConnected, "the Guard service runs on the node").toBe("active");
  const enrollmentConnected = await guardEnrollmentFacts(deps);
  const enrollmentPreviouslyPopulated =
    enrollmentConnected.etcSize > 0 || enrollmentConnected.stateCopySize > 0;
  expect(
    enrollmentPreviouslyPopulated,
    "a local Guard enrollment file is populated on the node while connected",
  ).toBe(true);
  expect(
    enrollmentConnected.state,
    "the local Guard enrollment state is bound while connected",
  ).toBe("bound");
  checks.push({
    id: "cloud-enrollment",
    status: "passed",
    server_listed: true,
    connection: "connected",
    lifecycle: String(enrolled.lifecycle?.state ?? ""),
    identity_binding: String(capabilities.identity_binding),
    generation: Number(capabilities.credential_generation),
    guard_service: guardConnected,
    enrollment_populated: true,
    guard_enrollment_state: enrollmentConnected.state,
  });

  // Monitoring requires a real fresh heartbeat and the matching cockpit row.
  const fresh = (server: Json) =>
    server.connection?.state === "connected" &&
    server.connection.staleness_seconds != null &&
    Number(server.connection.staleness_seconds) >= 0 &&
    Number.isFinite(Number(server.connection?.staleness_seconds)) &&
    Number(server.connection.staleness_seconds) <= FRESH_HEARTBEAT_SECONDS;
  const first = await waitForServer(
    deps,
    serverId,
    fresh,
    "a fresh heartbeat",
    FRESH_HEARTBEAT_SECONDS,
  );
  const firstBeat = seconds(first.connection.last_heartbeat_at);
  expect(Number.isFinite(firstBeat), "Cloud reports the last heartbeat").toBe(
    true,
  );
  const stalenessSeconds = Number(first.connection.staleness_seconds);
  expect(
    String(first.health?.state ?? ""),
    "Cloud reports the server's health",
  ).not.toBe("");
  expect(
    Number.isFinite(seconds(first.health?.observed_at)),
    "the health is an observation",
  ).toBe(true);
  const cockpit = await deps.get(
    `/api/v1/monitor/cockpit?kit_deployment_id=${encodeURIComponent(stackId)}`,
  );
  const row = (Array.isArray(cockpit.servers) ? cockpit.servers : []).find(
    (server: Json) =>
      String(server.server_id || server.id) === serverId ||
      String(server.agent_id) === workerId,
  );
  expect(row, "the monitor cockpit lists the connected server").toBeTruthy();
  expect(
    String(row.health?.state ?? ""),
    "the cockpit reports its health",
  ).not.toBe("");
  expect(
    String(row.last_seen ?? ""),
    "the cockpit reports its last Guard report",
  ).not.toBe("");
  checks.push({
    id: "monitoring-read",
    status: "passed",
    connection: "connected",
    staleness_seconds: stalenessSeconds,
    health: String(first.health.state),
    inventory_revision: Number(first.inventory_revision ?? 0),
    cockpit_listed: true,
    cockpit_health: String(row.health.state),
    cockpit_health_source: String(row.health.source ?? ""),
    cpu_status: String(row.health.cpu_percent?.status ?? "absent"),
    memory_status: String(row.health.memory_percent?.status ?? "absent"),
    disk_status: String(row.health.disk_percent?.status ?? "absent"),
    guard_posture_reported: Boolean(capabilities.guard_posture),
  });

  // disconnect-rollback
  const detached = await deps.detach(serverId);
  expect(String(detached.server_id ?? ""), "the detach names the server").toBe(
    serverId,
  );
  expect(
    String(detached.agent_id ?? ""),
    "the detach revokes the enrolled Guard",
  ).toBe(workerId);
  const removed = (server: Json | null) =>
    server === null ||
    (server.lifecycle?.state === "decommissioned" &&
      server.lifecycle?.desired_state === "absent" &&
      server.connection?.state !== "connected");
  const afterDetach = await deps.readServer(serverId);
  expect(
    removed(afterDetach),
    `Cloud reads the server back as removed: ${JSON.stringify(afterDetach?.lifecycle ?? null)}`,
  ).toBe(true);
  expect(
    (await deps.listServers()).some((server) => String(server.id) === serverId),
    "Cloud no longer lists the server",
  ).toBe(false);
  // Disconnect rollback requires previously populated enrollment to be removed
  // or truncated (0 bytes) and local Guard decommission to succeed; the Guard
  // systemd unit may remain active in idle revoked state.
  let enrollmentAfterDetach = await guardEnrollmentFacts(deps);
  const decommissionDeadline = Math.min(deps.forwardDeadline + 60_000, Date.now() + 90_000);
  const isDecommissioned = (facts: GuardEnrollmentFacts) =>
    facts.etcSize <= 0 &&
    facts.stateCopySize <= 0 &&
    facts.state === "revoked" &&
    facts.reason === "decommissioned";
  while (!isDecommissioned(enrollmentAfterDetach) && Date.now() < decommissionDeadline) {
    await deps.delay(5_000);
    enrollmentAfterDetach = await guardEnrollmentFacts(deps);
  }
  expect(
    enrollmentPreviouslyPopulated,
    "disconnect rollback observed a previously populated Guard enrollment before detach",
  ).toBe(true);
  expect(
    enrollmentAfterDetach.etcSize <= 0 && enrollmentAfterDetach.stateCopySize <= 0,
    `enrollment files are removed or truncated after detach (etc=${enrollmentAfterDetach.etcSize}, state_copy=${enrollmentAfterDetach.stateCopySize})`,
  ).toBe(true);
  expect(
    enrollmentAfterDetach.state,
    "the local Guard records revoked enrollment state after detach",
  ).toBe("revoked");
  expect(
    enrollmentAfterDetach.reason,
    "the local Guard records decommissioned reason after detach",
  ).toBe("decommissioned");
  const finalServer = await deps.readServer(serverId);
  expect(removed(finalServer), "Cloud confirms removal after local revocation").toBe(true);
  await deps.destroyStack(stackId);
  const factsAfter = await nodeFacts(deps);
  expect(
    factsAfter,
    "the node keeps its StackKits install, unrebooted",
  ).toEqual(factsBefore);
  expectWorkloadUnchanged(
    workloadBefore,
    await workload(deps),
    "after disconnect",
  );
  await localVerify(deps, "after disconnect");
  const guardAfterDetach = await guardService(deps);
  checks.push({
    id: "disconnect-rollback",
    status: "passed",
    lifecycle: String(finalServer?.lifecycle?.state ?? "absent"),
    desired_state: String(finalServer?.lifecycle?.desired_state ?? "absent"),
    connection: String(finalServer?.connection?.state ?? "absent"),
    server_listed: false,
    enrollment_previously_populated: true,
    enrollment_cleared: true,
    guard_enrollment_state: enrollmentAfterDetach.state,
    guard_decommission_reason: enrollmentAfterDetach.reason,
    stack_removed: true,
    workload_unchanged: true,
    local_verify: "passed",
    guard_service: guardAfterDetach,
  });

  return {
    schemaVersion: CONNECTED_FREE_SCHEMA,
    identity: "free",
    // The shared Free test identity, by its custody names (TEST_FREE_USER_*).
    identityCustody: "TEST_FREE_USER",
    stackId,
    serverId,
    workerId,
    node: {
      stackkitVersion: factsBefore.stackkitVersion,
      workloadContainers: workloadBefore.size,
      local: "basement one-line installer, Standard Mode, core only",
    },
    bounds: {
      freshHeartbeatSeconds: FRESH_HEARTBEAT_SECONDS,
    },
    measured: {
      stalenessSeconds,
    },
    workloadUnchanged: true,
    reinstalled: false,
    checks,
    status: "passed",
  };
}
