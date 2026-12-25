/**
 * Reads that run once although several places need them: equal reads that are
 * on their way at the same moment share one request, and the reads that decide
 * who is signed in start in app.html before the app's code has arrived.
 *
 * Neither is a cache. A finished answer is never handed to a later reader, and
 * a write ends both: what was read before it is not given to anybody who asks
 * after it.
 */

/** How long an early read may wait for the app that uses it. */
const EARLY_READ_MAX_AGE_MS = 30_000;

interface EarlyReads {
  startedAt: number;
  reads: Record<string, Promise<Response> | undefined>;
}

declare global {
  /** Set by the script in app.html. */
  var __homelabEarlyReads: EarlyReads | undefined;
}

interface SharedRead {
  answer: Promise<Response>;
  copies: Response[];
  joiners: number;
}

let settledWrites = 0;
const running = new Map<string, SharedRead>();

/**
 * Sends one read. `identity` is everything that decides its answer (address
 * and bearer): an equal read that is still on its way is joined, and only
 * those who join get a copy of the response.
 */
export function shareRead(
  identity: string,
  send: () => Promise<Response>,
): Promise<Response> {
  const key = `${settledWrites}\n${identity}`;
  const known = running.get(key);
  if (known) {
    const place = known.joiners++;
    return known.answer.then(() => known.copies[place]!);
  }
  const read: SharedRead = { answer: send(), copies: [], joiners: 0 };
  // The copies are made before anybody can read the body of the original.
  read.answer = read.answer.then(
    (response) => {
      running.delete(key);
      for (let place = 0; place < read.joiners; place += 1) {
        read.copies.push(response.clone());
      }
      return response;
    },
    (error: unknown) => {
      running.delete(key);
      throw error;
    },
  );
  running.set(key, read);
  return read.answer;
}

/**
 * Sends one request that may change something. Every write of this app goes
 * through here, also one that does not use fetchApi.
 */
export async function countedWrite<T>(send: () => Promise<T>): Promise<T> {
  try {
    return await send();
  } finally {
    noteWrite();
  }
}

/** A request that may have changed something has ended, whatever its outcome. */
export function noteWrite(): void {
  settledWrites += 1;
  globalThis.__homelabEarlyReads = undefined;
}

/**
 * The answer app.html already asked for, once. An early read that failed or
 * waited too long is no answer: the caller asks again.
 */
export async function earlyReadOr(
  path: string,
  send: () => Promise<Response>,
): Promise<Response> {
  const early = globalThis.__homelabEarlyReads;
  const read = early?.reads[path];
  if (!early || !read) return send();
  early.reads[path] = undefined;
  if (Date.now() - early.startedAt > EARLY_READ_MAX_AGE_MS) return send();
  try {
    return await read;
  } catch {
    return send();
  }
}
