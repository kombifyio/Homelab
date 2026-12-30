/** Reads the chosen file beside the page, so the page stays usable. */
import { fileSha256, type FileCheckMessage } from "./file-check.js";

const answer = (message: FileCheckMessage) => self.postMessage(message);

self.onmessage = async ({ data }: MessageEvent<File>) => {
  try {
    answer({ sha256: await fileSha256(data, (read) => answer({ read })) });
  } catch {
    answer({ failed: true });
  }
};
