/**
 * What a home server said earlier is answered at once while it is asked again.
 * This is the one way a page tells such an answer from the current one, and the
 * one way it waits for the current one.
 */
import { formatDateTime, tr } from "#lib/i18n.svelte.js";

export interface DatedAnswer {
  /** When the home server reported this. */
  observed_at?: string;
  /** The home server is being asked again: another read brings a newer state. */
  refreshing?: boolean;
}

/** The home server did not answer in time; `earlier` is what it said before. */
export class NoCurrentAnswerError<T = unknown> extends Error {
  constructor(readonly earlier: T) {
    super("The home server did not answer in time");
    this.name = "NoCurrentAnswerError";
  }
}

/**
 * Reads until the answer is the current one. `onEarlier` gets every answer from
 * before. Rejects with NoCurrentAnswerError after the last read, and gives
 * undefined once nobody wants the answer any more.
 */
export async function readUntilCurrent<T extends DatedAnswer>(
  read: () => Promise<T>,
  options: {
    everyMs: number;
    rereads: number;
    wanted?: () => boolean;
    onEarlier?: (earlier: T) => void;
  },
): Promise<T | undefined> {
  const wanted = options.wanted ?? (() => true);
  for (let rereads = 0; ; rereads += 1) {
    const answer = await read();
    if (!wanted()) return undefined;
    if (!answer.refreshing) return answer;
    options.onEarlier?.(answer);
    if (rereads >= options.rereads) throw new NoCurrentAnswerError(answer);
    await new Promise((resolve) => setTimeout(resolve, options.everyMs));
    if (!wanted()) return undefined;
  }
}

/**
 * The time of a shown answer, or "" when it is the current one. `confirmed` is
 * false while the home server is asked again and after it did not answer.
 */
export function asOf(
  answer: DatedAnswer | null | undefined,
  confirmed: boolean,
): string {
  const at = answer?.observed_at;
  if (!at || Number.isNaN(Date.parse(at))) return "";
  if (confirmed && !answer.refreshing) return "";
  return tr("homeRestore.asOf", { when: formatDateTime(at) });
}
