// The kombify API token from the Windows client's shell (`ClientWindow.GatewayToken.cs`, platform-1fttu5).
// Inside the Connected client the SPA's own Auth0 login cannot complete: the client hands every Auth0
// navigation to the system browser, so the token would land there. The shell mints the token from this
// device's sign-in instead and answers this document only, bound to the revision and token it issued for it
// (as the device-context read). A browser and the hosted web app have no bridge: `null`, and the SPA keeps
// its own Auth0 path.

interface DocumentBinding {
  document_revision: number;
  document_token: string;
}

interface ShellWindow extends Window {
  __kombifyHomelabDocument?: DocumentBinding;
  chrome?: {
    webview?: {
      postMessage(message: unknown): void;
      addEventListener(
        type: "message",
        listener: (event: MessageEvent) => void,
      ): void;
      removeEventListener(
        type: "message",
        listener: (event: MessageEvent) => void,
      ): void;
    };
  };
}

const READ = "kombify.homelab.gateway-token.read.v1";
const STATUS = "kombify.homelab.gateway-token.status.v1";
const RESULT = "kombify.homelab.gateway-token.result.v1";
const READY_EVENT = "kombify-homelab-device-context-ready";
// The shell injects the document binding when the page finished loading; a WebView2 host that is not this
// client never does.
const BINDING_WAIT_MS = 8_000;
// The shell's own mint is bounded at 60 s (device sign-in retry rules), after up to 32 s for the Gateway's
// window between two exchanges.
const ANSWER_WAIT_MS = 100_000;

export type ShellGatewayTokenAnswer =
  | { status: "ok"; accessToken: string; expiresAt: number }
  | { status: "unavailable" };

/** True where a WebView2 host bridge exists (the Windows client); false in every browser. */
export function hasShellBridge(): boolean {
  if (typeof window === "undefined") return false;
  return Boolean((window as ShellWindow).chrome?.webview);
}

/**
 * Asks the shell for the token. Resolves `null` when no shell of this client answered (no bridge, no
 * document binding, no answer), so the caller keeps its own path; otherwise the shell's answer.
 */
export function readShellGatewayToken(
  fresh: boolean,
): Promise<ShellGatewayTokenAnswer | null> {
  return askShell(READ, fresh);
}

/**
 * Whether this page runs in the Windows client whose shell supplies the token, without minting one:
 * "ok" (Cloud mode: the shell supplies it), "unavailable" (another mode of the client) or `null` (no
 * shell of this client answered).
 */
export async function readShellGatewayStatus(): Promise<
  "ok" | "unavailable" | null
> {
  const answer = await askShell(STATUS, false);
  return answer === null ? null : answer.status;
}

function askShell(
  type: typeof READ | typeof STATUS,
  fresh: boolean,
): Promise<ShellGatewayTokenAnswer | null> {
  if (!hasShellBridge()) return Promise.resolve(null);
  const host = window as ShellWindow;
  const bridge = host.chrome!.webview!;
  const requestId = crypto.randomUUID();
  return new Promise((resolve) => {
    let requested: DocumentBinding | undefined;
    let timeout = setTimeout(() => finish(null), BINDING_WAIT_MS);
    const finish = (answer: ShellGatewayTokenAnswer | null) => {
      clearTimeout(timeout);
      bridge.removeEventListener("message", receive);
      host.removeEventListener(READY_EVENT, send);
      host.removeEventListener("pagehide", cancel);
      resolve(answer);
    };
    const cancel = () => finish(null);
    const receive = (event: MessageEvent) => {
      const data = event.data as {
        type?: unknown;
        request_id?: unknown;
        document_revision?: unknown;
        status?: unknown;
        access_token?: unknown;
        expires_at?: unknown;
      } | null;
      if (
        !data ||
        data.type !== RESULT ||
        data.request_id !== requestId ||
        data.document_revision !== requested?.document_revision
      )
        return;
      if (type === STATUS) {
        finish(
          data.status === "ok" && data.access_token === undefined
            ? { status: "ok", accessToken: "", expiresAt: 0 }
            : { status: "unavailable" },
        );
        return;
      }
      if (
        data.status === "ok" &&
        typeof data.access_token === "string" &&
        data.access_token.length > 0 &&
        typeof data.expires_at === "number" &&
        Number.isFinite(data.expires_at)
      ) {
        finish({
          status: "ok",
          accessToken: data.access_token,
          expiresAt: data.expires_at * 1000,
        });
        return;
      }
      finish({ status: "unavailable" });
    };
    const send = () => {
      const binding = host.__kombifyHomelabDocument;
      if (
        requested ||
        !binding ||
        !Number.isSafeInteger(binding.document_revision) ||
        typeof binding.document_token !== "string"
      )
        return;
      requested = {
        document_revision: binding.document_revision,
        document_token: binding.document_token,
      };
      clearTimeout(timeout);
      timeout = setTimeout(() => finish(null), ANSWER_WAIT_MS);
      try {
        bridge.postMessage({
          type,
          request_id: requestId,
          ...requested,
          fresh,
        });
      } catch {
        finish(null);
      }
    };
    bridge.addEventListener("message", receive);
    host.addEventListener(READY_EVENT, send);
    host.addEventListener("pagehide", cancel);
    send();
  });
}
