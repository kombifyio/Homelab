const playbooks = new Set([
  "container-stopped",
  "container-oom",
  "image-digest-drift",
  "router-stale",
  "tls-cert-expiring",
  "appsetup-degraded",
  "coolify-proxy-port-drift",
  "adguard-dns-down",
  "disk-full-floor",
  "clock-skew-exceeded",
  "custody-missing-or-corrupt",
  "circuit-breaker-tripped",
  "active-lease-held",
]);

export interface IncidentEnvelope {
  schemaVersion: "homelab.incident-envelope/v1";
  signatureId?: string;
  serverId?: string;
  playbookRef?: string;
  signatures?: string[];
  hardStopReasons?: string[];
}

const signaturePattern = /^[a-f0-9]{64}$/;
const idPattern =
  /^(?:(?:srv|server|node|job|stack|lease|rt)_[a-f0-9]{16,64}|[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12})$/;

export function incidentResourceId(value: unknown): string | undefined {
  return typeof value === "string" && idPattern.test(value) ? value : undefined;
}

function object(value: unknown): Record<string, unknown> | undefined {
  if (typeof value !== "object" || value === null || Array.isArray(value))
    return;
  return Object.fromEntries(Object.entries(value));
}

function catalogSignature(value: unknown): string | undefined {
  return typeof value === "string" && playbooks.has(value) ? value : undefined;
}

function signatureList(values: unknown): string[] | undefined {
  if (!Array.isArray(values)) return;
  const result = new Set<string>();
  for (const value of values.slice(0, playbooks.size)) {
    const id = catalogSignature(object(value)?.id ?? value);
    if (id) result.add(id);
  }
  return result.size ? [...result] : undefined;
}

export function readIncidentEnvelope(
  input: unknown,
): IncidentEnvelope | undefined {
  const fields = object(input);
  if (!fields) return;
  const embedded = object(fields.incidentEnvelope ?? fields.incident_envelope);
  const candidate = embedded ?? fields;
  const version = candidate.schemaVersion;
  const knownEnvelope =
    version === "stackkit.incident-envelope/v1" ||
    version === "homelab.incident-envelope/v1";
  const signature =
    fields.signatureId ??
    fields.signature_id ??
    (knownEnvelope ? candidate.signatureId : undefined);
  const signatureId =
    typeof signature === "string" && signaturePattern.test(signature)
      ? signature
      : catalogSignature(signature);
  const serverId = incidentResourceId(
    fields.serverId ??
      fields.server_id ??
      fields.runtime_server_id ??
      (knownEnvelope ? candidate.serverId : undefined),
  );
  const signatures = knownEnvelope
    ? signatureList(candidate.signatures)
    : undefined;
  const hardStopReasons = knownEnvelope
    ? signatureList(candidate.hardStopReasons)
    : undefined;
  const remediation =
    fields.playbookRef ??
    fields.playbook_ref ??
    fields.remediation ??
    (knownEnvelope ? candidate.playbookRef : undefined);
  const reference =
    typeof remediation === "string" && remediation.startsWith("playbooks.cue#")
      ? catalogSignature(remediation.slice("playbooks.cue#".length))
      : undefined;
  const playbook =
    reference ??
    catalogSignature(signatureId) ??
    signatures?.[0] ??
    hardStopReasons?.[0];
  if (!signatureId && !serverId && !playbook) return;
  return {
    schemaVersion: "homelab.incident-envelope/v1",
    ...(signatureId && { signatureId }),
    ...(serverId && { serverId }),
    ...(playbook && { playbookRef: `playbooks.cue#${playbook}` }),
    ...(signatures && { signatures }),
    ...(hardStopReasons && { hardStopReasons }),
  };
}
