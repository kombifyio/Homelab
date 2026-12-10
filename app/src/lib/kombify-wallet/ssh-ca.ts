/**
 * SSH certificate authority items (Wallet plan P3.1). The grammar mirrors the
 * Gateway contract (`services/wallet-store/AGENT-ACCESS.md`, "SSH
 * certificates", and `src/ssh-certificate.ts`) so the editor refuses what the
 * Wallet Store would refuse; the store stays the authority. Signing a
 * certificate is done in the kombify Vault in Cloud.
 *
 * The CA's private key never reaches kombify Cloud: the Wallet generates it,
 * or the owner imports one through the normal browser-side capture.
 */

export const SSH_CA = "ssh_ca";

export function isSshCa(itemType: string): boolean {
  return itemType === SSH_CA;
}

export const CERTIFICATE_KINDS = ["user", "host"] as const;
export type CertificateKind = (typeof CERTIFICATE_KINDS)[number];

export const USER_EXTENSIONS = [
  "permit-X11-forwarding",
  "permit-agent-forwarding",
  "permit-port-forwarding",
  "permit-pty",
  "permit-user-rc",
] as const;
export type UserExtension = (typeof USER_EXTENSIONS)[number];

export const MIN_SECONDS = 60;
export const MAX_USER_SECONDS = 86_400;
export const MAX_HOST_SECONDS = 366 * 86_400;
export const MAX_POLICY_PRINCIPALS = 64;

/** What the editor offers when a policy is first written: user certificates, 8 hours. */
export const DEFAULT_MAX_USER_SECONDS = 8 * 3_600;
export const DEFAULT_MAX_HOST_SECONDS = 90 * 86_400;

/** The owner's upper bound on what a CA signs (`signPolicy`). */
export interface SignPolicy {
  kinds: CertificateKind[];
  principals: string[];
  maxUserSeconds: number;
  maxHostSeconds: number;
  userExtensions: UserExtension[];
  requireSourceAddress?: boolean;
}

/** A principal: no whitespace, comma or sshd pattern character. */
const NAME = /^[A-Za-z0-9_][A-Za-z0-9._-]{0,252}$/;

/** Exact name, or `*.<suffix>` where `*` is exactly one leading label. */
export function isPrincipalPattern(value: unknown): value is string {
  return (
    typeof value === "string" &&
    value.length <= 253 &&
    (NAME.test(value) || (value.startsWith("*.") && NAME.test(value.slice(2))))
  );
}

// --- durations --------------------------------------------------------------

const UNIT_SECONDS = { s: 1, m: 60, h: 3_600, d: 86_400 } as const;

/** `30m`, `8h`, `2d`, `1h30m`; seconds, or null when it is not a duration. */
export function parseDuration(text: string): number | null {
  const compact = text.replace(/\s+/g, "").toLowerCase();
  if (!/^(?:[0-9]{1,6}[smhd])+$/.test(compact)) return null;
  let total = 0;
  for (const [, amount, unit] of compact.matchAll(/([0-9]{1,6})([smhd])/g))
    total += Number(amount) * UNIT_SECONDS[unit as keyof typeof UNIT_SECONDS];
  return Number.isSafeInteger(total) ? total : null;
}

export function formatDuration(seconds: number): string {
  let rest = seconds;
  let text = "";
  for (const [unit, size] of [
    ["d", 86_400],
    ["h", 3_600],
    ["m", 60],
    ["s", 1],
  ] as const) {
    const count = Math.floor(rest / size);
    if (count > 0) {
      text += `${count}${unit}`;
      rest -= count * size;
    }
  }
  return text || "0s";
}

/** Names separated by commas or whitespace, once each, in the order given. */
export function splitList(text: string): string[] {
  return [...new Set(text.split(/[\s,]+/).filter(Boolean))];
}

// --- sign policy form -------------------------------------------------------

export interface SignPolicyDraft {
  user: boolean;
  host: boolean;
  maxUser: string;
  maxHost: string;
  principals: string;
  extensions: UserExtension[];
  requireSourceAddress: boolean;
}

/** Secure defaults: user certificates only, 8 hours, a terminal and nothing more. */
export function emptySignPolicyDraft(): SignPolicyDraft {
  return {
    user: true,
    host: false,
    maxUser: formatDuration(DEFAULT_MAX_USER_SECONDS),
    maxHost: formatDuration(DEFAULT_MAX_HOST_SECONDS),
    principals: "",
    extensions: ["permit-pty"],
    requireSourceAddress: false,
  };
}

export interface SignPolicyErrors {
  kinds?: true;
  principals?: "required" | "invalid" | "too_many";
  /** The first principal that is not valid, for the message. */
  principal?: string;
  maxUser?: true;
  maxHost?: true;
}

/** A lifetime in range; a kind that is switched off keeps a valid text or the default. */
function lifetime(
  text: string,
  maximum: number,
  enabled: boolean,
  fallback: number,
): number | null {
  const seconds = parseDuration(text);
  const valid =
    seconds !== null && seconds >= MIN_SECONDS && seconds <= maximum;
  if (valid) return seconds;
  return enabled ? null : fallback;
}

export function composeSignPolicy(
  draft: SignPolicyDraft,
): { ok: true; policy: SignPolicy } | { ok: false; errors: SignPolicyErrors } {
  const errors: SignPolicyErrors = {};
  const kinds = CERTIFICATE_KINDS.filter((kind) => draft[kind]);
  if (kinds.length === 0) errors.kinds = true;
  const maxUserSeconds = lifetime(
    draft.maxUser,
    MAX_USER_SECONDS,
    draft.user,
    DEFAULT_MAX_USER_SECONDS,
  );
  if (maxUserSeconds === null) errors.maxUser = true;
  const maxHostSeconds = lifetime(
    draft.maxHost,
    MAX_HOST_SECONDS,
    draft.host,
    DEFAULT_MAX_HOST_SECONDS,
  );
  if (maxHostSeconds === null) errors.maxHost = true;
  const principals = splitList(draft.principals);
  if (principals.length === 0) errors.principals = "required";
  else if (principals.length > MAX_POLICY_PRINCIPALS)
    errors.principals = "too_many";
  else {
    const bad = principals.find((name) => !isPrincipalPattern(name));
    if (bad !== undefined) {
      errors.principals = "invalid";
      errors.principal = bad;
    }
  }
  if (Object.keys(errors).length > 0 || !maxUserSeconds || !maxHostSeconds)
    return { ok: false, errors };
  return {
    ok: true,
    policy: {
      kinds: [...kinds],
      principals,
      maxUserSeconds,
      maxHostSeconds,
      userExtensions: draft.user
        ? USER_EXTENSIONS.filter((name) => draft.extensions.includes(name))
        : [],
      ...(draft.user && draft.requireSourceAddress
        ? { requireSourceAddress: true }
        : {}),
    },
  };
}

// --- OpenSSH wire helpers ---------------------------------------------------

const encoder = new TextEncoder();
const decoder = new TextDecoder();

function decodeBase64(text: string): Uint8Array | null {
  if (!/^[A-Za-z0-9+/]+={0,2}$/.test(text) || text.length % 4 !== 0)
    return null;
  try {
    return Uint8Array.from(atob(text), (char) => char.charCodeAt(0));
  } catch {
    return null;
  }
}

/** Reads uint32 and length-prefixed strings; every read is bounded or throws. */
class WireReader {
  #offset = 0;
  constructor(private readonly bytes: Uint8Array) {}
  get remaining(): number {
    return this.bytes.length - this.#offset;
  }
  take(length: number): Uint8Array {
    if (length < 0 || length > this.remaining) throw new Error("short");
    const value = this.bytes.subarray(this.#offset, this.#offset + length);
    this.#offset += length;
    return value;
  }
  u32(): number {
    const [a = 0, b = 0, c = 0, d = 0] = this.take(4);
    return a * 0x1000000 + (b << 16) + (c << 8) + d;
  }
  string(): Uint8Array {
    return this.take(this.u32());
  }
  text(): string {
    return decoder.decode(this.string());
  }
}

const sameBytes = (left: Uint8Array, right: Uint8Array) =>
  left.length === right.length && left.every((byte, i) => byte === right[i]);

// --- importing an existing CA key ------------------------------------------

export type CaKeyError = "required" | "invalid" | "encrypted";

const MAGIC = encoder.encode("openssh-key-v1\0");
const CA_PEM =
  /^-----BEGIN OPENSSH PRIVATE KEY-----\n([\s\S]*?)\n?-----END OPENSSH PRIVATE KEY-----$/;

/**
 * An unencrypted OpenSSH Ed25519 private key as the Wallet takes it, with its
 * lines rewrapped. This only gives early, specific advice; the store checks
 * the key again when it opens the capture.
 */
export function normalizeCaPrivateKey(
  text: string,
): { privateKey: string } | { error: CaKeyError } {
  const trimmed = text.replace(/\r\n?/g, "\n").trim();
  if (!trimmed) return { error: "required" };
  const pem = CA_PEM.exec(trimmed);
  if (!pem) return { error: "invalid" };
  const body = (pem[1] ?? "").replace(/\s+/g, "");
  const bytes = decodeBase64(body);
  if (!bytes) return { error: "invalid" };
  try {
    const reader = new WireReader(bytes);
    if (!sameBytes(reader.take(MAGIC.length), MAGIC))
      return { error: "invalid" };
    if (reader.text() !== "none") return { error: "encrypted" };
    reader.string();
    reader.string();
    if (reader.u32() !== 1) return { error: "invalid" };
    const publicKey = new WireReader(reader.string());
    if (publicKey.text() !== "ssh-ed25519") return { error: "invalid" };
  } catch {
    return { error: "invalid" };
  }
  return {
    privateKey: `-----BEGIN OPENSSH PRIVATE KEY-----\n${body.match(/.{1,70}/g)!.join("\n")}\n-----END OPENSSH PRIVATE KEY-----\n`,
  };
}

/** The value the Wallet captures for an imported CA. */
export function caValue(privateKey: string): string {
  return JSON.stringify({ algorithm: "ssh-ed25519", privateKey });
}
