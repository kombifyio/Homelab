/** Transport for the first-party creation sheet. Companion owns authentication
 * and authorizes each operation. The document never receives a bearer. */
type Port = { postMessage(message: string): void };
type SheetWindow = Window & {
  kombifyCreation?: Port;
  webkit?: { messageHandlers?: { kombifyCreation?: Port } };
  kombifyCreationReply?: (id: number, status: number, body: unknown) => void;
  kombifyRequestClose?: () => void;
};

function sheetPort(): Port | undefined {
  if (typeof window === "undefined" || window.parent !== window) return;
  const host = window as SheetWindow;
  if (
    host.location.pathname !== "/embed/creation" ||
    new URLSearchParams(host.location.search).get("host") !== "companion"
  )
    return;
  return host.kombifyCreation ?? host.webkit?.messageHandlers?.kombifyCreation;
}

export const companion = sheetPort();
let sequence = 0;
const pending = new Map<number, (response: Response) => void>();

export function bindCompanionClose(close: () => void): void {
  if (companion) (window as SheetWindow).kombifyRequestClose = close;
}

export function companionRequest(
  endpoint: string,
  options: RequestInit = {},
  timeout = 20_000,
): Promise<Response> {
  const port = companion;
  if (!port) throw new Error("Missing Companion host");
  const host = window as SheetWindow;
  host.kombifyCreationReply ??= (id, status, body) => {
    pending.get(id)?.(
      new Response(JSON.stringify(body), {
        status,
        headers: { "Content-Type": "application/json" },
      }),
    );
  };
  const id = ++sequence;
  const packet = JSON.stringify({
    id,
    endpoint,
    method: options.method ?? "GET",
    key: new Headers(options.headers).get("X-Idempotency-Key"),
    body:
      typeof options.body === "string" ? JSON.parse(options.body) : undefined,
  });
  return new Promise((resolve, reject) => {
    const abort = () => {
      clear();
      reject(new DOMException("Creation request interrupted", "AbortError"));
    };
    const timer = setTimeout(abort, timeout);
    function clear() {
      pending.delete(id);
      clearTimeout(timer);
      options.signal?.removeEventListener("abort", abort);
    }
    if (options.signal?.aborted) return abort();
    options.signal?.addEventListener("abort", abort, { once: true });
    pending.set(id, (response) => {
      clear();
      resolve(response);
    });
    try {
      port.postMessage(packet);
    } catch (error) {
      clear();
      reject(error);
    }
  });
}
