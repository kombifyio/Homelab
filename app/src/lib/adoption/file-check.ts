/**
 * Compares a file the person chose with what the server recorded about a copy.
 * The file is read piece by piece on this device and sent nowhere.
 */
import { sha256 } from "@noble/hashes/sha2.js";
import { bytesToHex } from "@noble/hashes/utils.js";

const PIECE = 4 * 1024 * 1024;

/** `crypto.subtle` would need the whole file in memory, and copies reach 32 GiB. */
export async function fileSha256(
  file: Blob,
  onRead: (bytes: number) => void,
): Promise<string> {
  const hash = sha256.create();
  for (let start = 0; start < file.size; start += PIECE) {
    const piece = await file.slice(start, start + PIECE).arrayBuffer();
    hash.update(new Uint8Array(piece));
    onRead(start + piece.byteLength);
  }
  return bytesToHex(hash.digest());
}

/** What the worker reports. */
export type FileCheckMessage =
  | { read: number }
  | { sha256: string }
  | { failed: true };

/**
 * True only for the complete, unchanged copy. Rejects when the file cannot be
 * read or `signal` ends, which also ends the reading at once.
 */
export function matchesCopy(
  file: File,
  copy: { size_bytes: number; sha256: string },
  signal: AbortSignal,
  onRead: (bytes: number) => void,
): Promise<boolean> {
  if (file.size !== copy.size_bytes) return Promise.resolve(false);
  return new Promise((resolve, reject) => {
    signal.throwIfAborted();
    const worker = new Worker(
      new URL("./file-check.worker.ts", import.meta.url),
      { type: "module" },
    );
    const end = (settle: () => void) => {
      worker.terminate();
      signal.removeEventListener("abort", stop);
      settle();
    };
    const stop = () => end(() => reject(signal.reason));
    const fail = () => end(() => reject(new Error("the file was not read")));
    signal.addEventListener("abort", stop);
    worker.onerror = fail;
    worker.onmessage = ({ data }: MessageEvent<FileCheckMessage>) => {
      if ("read" in data) onRead(data.read);
      else if ("failed" in data) fail();
      else end(() => resolve(data.sha256 === copy.sha256));
    };
    worker.postMessage(file);
  });
}
