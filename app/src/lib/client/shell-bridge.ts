// What the Windows client's shell offers this page (`ClientWindow.Shell.cs`): the update state with its
// "Restart to update" and the manual "check for updates" (check-update.v1), and kombify's own Homelab sign-in in the system browser for "With my kombify
// account" on the first start. Every message is fixed and typed and carries the document revision and
// token the shell issued for this document, as the device-context read does. A browser and the hosted
// web app have no bridge: nothing is shown there and the calls report `false`.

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

const PREFIX = "kombify.homelab.shell.";
const RESULT = `${PREFIX}result.v1`;
const READY_EVENT = "kombify-homelab-device-context-ready";

/** "ready": a verified update waits for a restart. "updated": this start applied one (said once). */
export type ClientUpdateState =
  | { state: "none" }
  | { state: "ready" | "updated"; version: string };

function shellWindow(): ShellWindow | null {
  if (typeof window === "undefined") return null;
  const host = window as ShellWindow;
  return host.chrome?.webview ? host : null;
}

function currentBinding(host: ShellWindow): DocumentBinding | null {
  const current = host.__kombifyHomelabDocument;
  if (
    !current ||
    !Number.isSafeInteger(current.document_revision) ||
    typeof current.document_token !== "string"
  )
    return null;
  return {
    document_revision: current.document_revision,
    document_token: current.document_token,
  };
}

function post(
  host: ShellWindow,
  action: string,
  binding: DocumentBinding,
  requestId: string,
  fields: Record<string, string> = {},
): boolean {
  try {
    host.chrome!.webview!.postMessage({
      type: `${PREFIX}${action}.v1`,
      request_id: requestId,
      document_revision: binding.document_revision,
      document_token: binding.document_token,
      ...fields,
    });
    return true;
  } catch {
    return false;
  }
}

/**
 * Asks the shell once per document for the update state; the shell answers at once and again under
 * the same request id when an update becomes ready. Returns the stop function.
 */
export function watchClientUpdate(
  changed: (update: ClientUpdateState) => void,
): () => void {
  const host = shellWindow();
  if (!host) return () => {};
  const bridge = host.chrome!.webview!;
  const requestId = crypto.randomUUID();
  let binding: DocumentBinding | null = null;
  const receive = (event: MessageEvent) => {
    const data = event.data as {
      type?: unknown;
      request_id?: unknown;
      document_revision?: unknown;
      operation?: unknown;
      status?: unknown;
      state?: unknown;
      version?: unknown;
    } | null;
    if (
      !data ||
      data.type !== RESULT ||
      data.request_id !== requestId ||
      data.document_revision !== binding?.document_revision ||
      data.operation !== "update" ||
      data.status !== "ok" ||
      typeof data.version !== "string"
    )
      return;
    if (data.state === "none") changed({ state: "none" });
    else if (data.state === "ready" || data.state === "updated")
      changed({ state: data.state, version: data.version });
  };
  const send = () => {
    if (binding) return;
    const current = currentBinding(host);
    if (!current) return;
    binding = current;
    post(host, "update", binding, requestId);
  };
  bridge.addEventListener("message", receive);
  host.addEventListener(READY_EVENT, send);
  send();
  return () => {
    bridge.removeEventListener("message", receive);
    host.removeEventListener(READY_EVENT, send);
  };
}

/** Closes the client and starts it again with the staged update. */
export function restartToUpdate(): boolean {
  const host = shellWindow();
  const binding = host && currentBinding(host);
  return host && binding
    ? post(host, "restart", binding, crypto.randomUUID())
    : false;
}

/** Opens kombify's own Homelab sign-in in the system browser; false where there is no shell. */
export function openAccountSignIn(): boolean {
  const host = shellWindow();
  const binding = host && currentBinding(host);
  return host && binding
    ? post(host, "open-account", binding, crypto.randomUUID())
    : false;
}

/** True inside the Windows client's shell; a browser and the hosted web app have no bridge. */
export function inClientShell(): boolean {
  return shellWindow() !== null;
}

/** The answer to one manual check: the newest ready version, nothing newer, or why no check ran. */
export type ClientUpdateCheck =
  | { result: "ready"; version: string }
  | { result: "none" | "busy" | "error" };

/**
 * Asks the shell to check the update feed once now. The newest version found replaces any older
 * offer; nothing is installed. Resolves "error" where there is no shell or no answer arrives.
 */
export function checkClientUpdate(): Promise<ClientUpdateCheck> {
  const host = shellWindow();
  const binding = host && currentBinding(host);
  if (!host || !binding) return Promise.resolve({ result: "error" });
  const bridge = host.chrome!.webview!;
  const requestId = crypto.randomUUID();
  return new Promise((resolve) => {
    const finish = (answer: ClientUpdateCheck) => {
      bridge.removeEventListener("message", receive);
      clearTimeout(timer);
      resolve(answer);
    };
    const receive = (event: MessageEvent) => {
      const data = event.data as {
        type?: unknown;
        request_id?: unknown;
        document_revision?: unknown;
        operation?: unknown;
        status?: unknown;
        state?: unknown;
        version?: unknown;
      } | null;
      if (
        !data ||
        data.type !== RESULT ||
        data.request_id !== requestId ||
        data.document_revision !== binding.document_revision ||
        data.operation !== "check-update"
      )
        return;
      if (data.status === "busy") finish({ result: "busy" });
      else if (data.status !== "ok") finish({ result: "error" });
      else if (data.state === "ready" && typeof data.version === "string")
        finish({ result: "ready", version: data.version });
      else finish({ result: "none" });
    };
    // The shell's own check can take up to its 15 minute budget.
    const timer = setTimeout(() => finish({ result: "error" }), 16 * 60_000);
    bridge.addEventListener("message", receive);
    if (!post(host, "check-update", binding, requestId))
      finish({ result: "error" });
  });
}

/** What became of setting this computer up: "declined" when Windows was refused the permission. */
export type ComputerSetup = "ok" | "declined" | "error";

/**
 * Asks the shell to teach this Windows computer the names of a home that is
 * used only at home, and to trust the home's own root certificate. The shell
 * reads the certificate from the home itself and compares it with the
 * fingerprint; Windows asks the person for permission.
 */
export function prepareComputer(home: {
  domain: string;
  address: string;
  ca_sha256: string;
  sign_in_host?: string;
}): Promise<ComputerSetup> {
  const host = shellWindow();
  const binding = host && currentBinding(host);
  if (!host || !binding) return Promise.resolve("error");
  const bridge = host.chrome!.webview!;
  const requestId = crypto.randomUUID();
  return new Promise((resolve) => {
    const finish = (answer: ComputerSetup) => {
      bridge.removeEventListener("message", receive);
      clearTimeout(timer);
      resolve(answer);
    };
    const receive = (event: MessageEvent) => {
      const data = event.data as {
        type?: unknown;
        request_id?: unknown;
        document_revision?: unknown;
        operation?: unknown;
        status?: unknown;
      } | null;
      if (
        !data ||
        data.type !== RESULT ||
        data.request_id !== requestId ||
        data.document_revision !== binding.document_revision ||
        data.operation !== "open-home"
      )
        return;
      finish(
        data.status === "ok" || data.status === "declined"
          ? data.status
          : "error",
      );
    };
    // Windows waits for the person; a client before this one never answers.
    const timer = setTimeout(() => finish("error"), 3 * 60_000);
    bridge.addEventListener("message", receive);
    if (
      !post(host, "open-home", binding, requestId, {
        domain: home.domain,
        address: home.address,
        sign_in_host: home.sign_in_host ?? "",
        ca_sha256: home.ca_sha256,
      })
    )
      finish("error");
  });
}
