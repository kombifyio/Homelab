import { stateLabel, tr, type MessageKey } from "#lib/i18n.svelte.js";
import type { FeatureFlag } from "#lib/stores/features.js";

/**
 * The application terminal through kombify Guard. Until the flag is on, the
 * terminal facts, the owner's switch and the reason texts are not shown and
 * every terminal surface behaves as before.
 */
export const GUARD_TERMINAL_RELAY = "guard_terminal_relay";

export function terminalFactsShown(flags: Map<string, FeatureFlag>): boolean {
  return flags.get(GUARD_TERMINAL_RELAY)?.enabled === true;
}

/** The closed terminal reasons (fact, open refusal and session end) with their text. */
const REASON_TEXT: Record<string, MessageKey> = {
  turned_off: "ui.serverAccess.terminalTurnedOff",
  host_turned_off: "ui.serverAccess.terminalHostTurnedOff",
  terminal_off: "ui.serverAccess.terminalHostTurnedOff",
  guard_update_required: "ui.serverAccess.terminalGuardUpdate",
  guard_layout_legacy: "ui.serverAccess.terminalGuardLayout",
  guard_identity_upgrade_required: "ui.serverAccess.terminalIdentityUpgrade",
  repair_required: "ui.serverAccess.terminalRepair",
  engine_unsupported: "ui.serverAccess.terminalEngineUnsupported",
  managed_servers_only: "ui.serverAccess.hostTerminalManagedOnly",
  server_offline: "guard.fact.connected.offline",
  guard_not_connected: "guard.fact.connected.offline",
  // No fresh eligibility from the Guard, or no open can be signed: the
  // design has no text of its own for either.
  evidence_stale: "ui.serverAccessActions.terminalAccessIsUnavailable",
  guard_terminal_unavailable:
    "ui.serverAccessActions.terminalAccessIsUnavailable",
  host_equivalent: "ui.serviceTerminal.hostEquivalent",
  platform: "ui.serviceTerminal.platform",
  shell_unavailable: "ui.serverTerminalModal.noShell",
  container_shell_unavailable: "ui.serverTerminalModal.noShell",
  terminal_busy: "ui.serverTerminalModal.busy",
  input_overrun: "ui.serverTerminalModal.pasteTooLarge",
  input_stalled: "ui.serverTerminalModal.pasteTooLarge",
  idle_limit: "ui.serverTerminalModal.endedIdle",
  hard_limit: "ui.serverTerminalModal.endedLimit",
  control_plane_gone: "ui.serverTerminalModal.endedConnection",
  guard_disconnected: "ui.serverTerminalModal.endedConnection",
  daemon_gone: "ui.serverTerminalModal.endedConnection",
  executor_ended: "ui.serverTerminalModal.endedConnection",
  output_stalled: "ui.serverTerminalModal.endedConnection",
  open_timeout: "ui.serverTerminalModal.endedConnection",
  process_exited: "ui.serverTerminalModal.endedServer",
  engine_ended: "ui.serverTerminalModal.endedServer",
  ssh_closed: "ui.serverTerminalModal.endedServer",
};

/** Reasons that need no text: the person closed it, or no control is shown. */
const SILENT = new Set([
  "client_closed",
  "one_shot",
  "not_running",
  "not_managed",
]);

/**
 * The text of a terminal fact's reason. A reason without its own text keeps
 * the state label it showed before.
 */
export function terminalFactText(reason: string): string {
  if (!reason || SILENT.has(reason)) return "";
  const key = REASON_TEXT[reason];
  return key ? tr(key) : stateLabel(reason);
}

/**
 * The text of an open refusal or a session end in the terminal; a code
 * without its own text reads as a failed connection.
 */
export function terminalEndText(reason: string): string {
  if (!reason || SILENT.has(reason)) return "";
  const key = REASON_TEXT[reason];
  return tr(key ?? "ui.serverTerminalModal.terminalConnectionFailed");
}

/** One browser input message's data stays within the relay's 16 KiB frame bound. */
const INPUT_CHUNK_BYTES = 16 * 1024;
/** And its JSON encoding within the 64 KiB browser message bound. */
const INPUT_MESSAGE_BYTES = 60 * 1024;

/** UTF-8 length of one code point. */
function utf8Bytes(codePoint: number): number {
  if (codePoint < 0x80) return 1;
  if (codePoint < 0x800) return 2;
  return codePoint < 0x10000 ? 3 : 4;
}

/** Bytes one code point takes inside a JSON string. */
function jsonBytes(codePoint: number): number {
  if (codePoint === 0x22 || codePoint === 0x5c) return 2;
  if (codePoint < 0x20)
    return [0x08, 0x09, 0x0a, 0x0c, 0x0d].includes(codePoint) ? 2 : 6;
  return utf8Bytes(codePoint);
}

/**
 * Splits terminal input into chunks the relay takes whole (design 4.8): at
 * most 16 KiB of UTF-8 each, whose JSON message stays under 64 KiB, never
 * inside a character.
 */
export function chunkTerminalInput(data: string): string[] {
  const chunks: string[] = [];
  let start = 0;
  let index = 0;
  let bytes = 0;
  let encoded = 0;
  for (const character of data) {
    const codePoint = character.codePointAt(0) ?? 0;
    const size = utf8Bytes(codePoint);
    const escaped = jsonBytes(codePoint);
    if (
      index > start &&
      (bytes + size > INPUT_CHUNK_BYTES ||
        encoded + escaped > INPUT_MESSAGE_BYTES)
    ) {
      chunks.push(data.slice(start, index));
      start = index;
      bytes = 0;
      encoded = 0;
    }
    bytes += size;
    encoded += escaped;
    index += character.length;
  }
  if (index > start) chunks.push(data.slice(start, index));
  return chunks;
}
