/** Keeps what is shown of removed homelabs to what is offered now. */
import type { RetainedCopies } from "#lib/adoption/own-copies.js";

/** Longer waits overflow the browser's timer. */
const LONGEST_WAIT_MS = 2 ** 31 - 1;
/** The server decides the end; its clock may be a little behind this one. */
const AGAIN_MS = 60_000;

/** What is left without a new answer from the server. */
export const notEnded = (retained: RetainedCopies[]) =>
  retained.filter((item) => Date.parse(item.copies_until) > Date.now());

/**
 * Reads again when the person returns to the page, where another account can
 * have signed in meanwhile, and when the first of the entries ends. Call it
 * while the component is set up.
 */
export function readAgain(
  retained: () => { copies_until?: string }[],
  read: () => void,
) {
  $effect(() => {
    const returned = () => {
      if (document.visibilityState === "visible") read();
    };
    document.addEventListener("visibilitychange", returned);
    return () => document.removeEventListener("visibilitychange", returned);
  });
  $effect(() => {
    const end = Math.min(
      ...retained().map((item) =>
        item.copies_until === undefined
          ? Infinity
          : Date.parse(item.copies_until),
      ),
    );
    if (end === Infinity) return;
    let timer: ReturnType<typeof setTimeout>;
    // The same answer sets nothing anew, so the next reading is planned here.
    const plan = () => {
      const left = end - Date.now();
      timer = setTimeout(
        () => {
          plan();
          read();
        },
        left > 0 ? Math.min(left, LONGEST_WAIT_MS) : AGAIN_MS,
      );
    };
    plan();
    return () => clearTimeout(timer);
  });
}
