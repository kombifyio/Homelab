import type {
  ManagedServiceLogEntry,
  ManagedServiceLogsResponse,
} from "../api/services";

export interface TrackedServiceLogs {
  loading: boolean;
  entries: ManagedServiceLogEntry[];
  nextCursor?: string;
  error?: string;
}

const cursorFormat = /^sha256:[0-9a-f]{64}$/;
const maxRows = 200;

function sameRow(
  a: ManagedServiceLogEntry,
  b: ManagedServiceLogEntry,
): boolean {
  return a.timestamp === b.timestamp && a.message === b.message;
}

/** An older page precedes the visible rows. Equal rows within a page are real
 * occurrences. An overlap with a page already displayed is an unsafe boundary. */
export function serviceLogPage(
  page: ManagedServiceLogsResponse,
  previous: TrackedServiceLogs | undefined,
  cursor: string | undefined,
): TrackedServiceLogs | undefined {
  const rows = page.entries;
  if (
    !Array.isArray(rows) ||
    rows.length > maxRows ||
    rows.some(
      (row) =>
        typeof row?.message !== "string" ||
        typeof row.timestamp !== "string" ||
        !Number.isFinite(Date.parse(row.timestamp)),
    )
  ) {
    return;
  }
  const visible = cursor ? previous?.entries : [];
  if (
    !visible ||
    (cursor && (previous?.nextCursor !== cursor || !visible.length))
  ) {
    return;
  }
  if (
    cursor &&
    (!rows.length ||
      page.next_cursor === cursor ||
      rows.length + visible.length > maxRows ||
      Date.parse(rows[rows.length - 1]!.timestamp) >
        Date.parse(visible[0]!.timestamp) ||
      rows.some((row) => visible.some((shown) => sameRow(row, shown))))
  ) {
    return { loading: false, entries: visible };
  }
  const entries = [...rows, ...visible];
  const next = page.next_cursor;
  return {
    loading: false,
    entries,
    nextCursor:
      rows.length &&
      entries.length < maxRows &&
      typeof next === "string" &&
      cursorFormat.test(next)
        ? next
        : undefined,
  };
}
