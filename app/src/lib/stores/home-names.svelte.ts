/**
 * Whether this device opens a home that is used only at home. Only the DNS
 * server of such a home knows its names and only its own root certificate
 * vouches for them, so every device needs both once. Homelab checks it with the
 * names themselves before it calls the home ready or opens one of its links.
 */
import { listCanonicalServers, type CanonicalServer } from "../api/registry";
import { prepareComputer, type ComputerSetup } from "../client/shell-bridge";

export interface HomeNames {
  domain: string;
  address: string;
  ca_sha256: string;
  sign_in_host?: string;
}

let homes = $state.raw<readonly HomeNames[]>([]);
/** The home of each deployment. */
let deployments = $state.raw<ReadonlyMap<string, HomeNames>>(new Map());
/** Domains of the homes this device did not open when it last tried. */
let closed = $state.raw<readonly string[]>([]);
/** A page asks about a home that has not reported its names yet. */
let waiting = $state(false);
/** The link the person wanted while this device could not open it. */
let wanted = $state("");
let check = 0;

/** The names of the home on a server, once they need a set-up device. */
export function homeNamesOf(server: CanonicalServer): HomeNames | undefined {
  const names = server.capabilities?.home_names;
  return names?.address && names.ca_sha256
    ? { ...names, address: names.address, ca_sha256: names.ca_sha256 }
    : undefined;
}

/** The page of the home that says what one more device needs; plain HTTP, by address. */
export function deviceSetupUrl(home: HomeNames): string {
  const host = home.address.includes(":") ? `[${home.address}]` : home.address;
  return `http://${host}/device/setup`;
}

/** The fingerprint as the home and the certificate dialogs write it. */
export function certificateCode(home: HomeNames): string {
  return (home.ca_sha256.toUpperCase().match(/../g) ?? []).join(":");
}

function under(host: string, domain: string): boolean {
  return host === domain || host.endsWith(`.${domain}`);
}

async function answers(host: string, path: string): Promise<boolean> {
  try {
    // Any answer proves the name and the certificate; its content stays closed.
    await fetch(`https://${host}${path}`, {
      mode: "no-cors",
      cache: "no-store",
      credentials: "omit",
      signal: AbortSignal.timeout(6_000),
    });
    return true;
  } catch {
    return false;
  }
}

/** A browser that forbids pages the home network proves nothing with a failure. */
async function homeNetworkForbidden(): Promise<boolean> {
  try {
    const permission = await navigator.permissions.query({
      name: "local-network-access" as PermissionName,
    });
    return permission.state === "denied";
  } catch {
    return false;
  }
}

async function opens(home: HomeNames): Promise<boolean> {
  const found = await Promise.all([
    answers(`base.${home.domain}`, "/device/icon-192.png"),
    home.sign_in_host
      ? answers(home.sign_in_host, "/api/application-images/logo")
      : true,
  ]);
  return found.every(Boolean) || homeNetworkForbidden();
}

export const homeNames = {
  /** The first home this device does not open. */
  get closed(): HomeNames | undefined {
    return homes.find((home) => closed.includes(home.domain));
  },
  /** The home a deployment belongs to. */
  homeOf(deploymentId: string): HomeNames | undefined {
    return deployments.get(deploymentId);
  },
  /** The home of a deployment, while this device does not open it. */
  closedFor(deploymentId: string): HomeNames | undefined {
    const home = this.homeOf(deploymentId);
    return home && this.isClosed(home) ? home : undefined;
  },
  isClosed(home: HomeNames): boolean {
    return closed.includes(home.domain);
  },
  get waiting(): boolean {
    return waiting;
  },
  set waiting(value: boolean) {
    waiting = value;
  },
  get wanted(): string {
    return wanted;
  },
  dismiss(): void {
    wanted = "";
  },

  /** Reads the homes from the servers and tries each of them on this device. */
  async load(servers?: readonly CanonicalServer[]): Promise<void> {
    try {
      const found = (servers ?? (await listCanonicalServers())).flatMap((server) => {
        const names = homeNamesOf(server);
        return names ? [{ deployment: server.kit_deployment_id, names }] : [];
      });
      // The DNS server of a home answers for its further servers as well.
      homes = found
        .map(({ names }) => names)
        .filter(
          (home, index, all) =>
            !all.some((other, at) =>
              other.domain === home.domain
                ? at < index
                : under(home.domain, other.domain),
            ),
        );
      deployments = new Map(
        found.flatMap(({ deployment, names }) => {
          const home = homes.find(({ domain }) => under(names.domain, domain));
          return deployment && home ? [[deployment, home] as const] : [];
        }),
      );
    } catch {
      return; // Nothing is known, so no link is held back.
    }
    await this.check();
  },

  /** Tries every home again on this device. */
  async check(): Promise<void> {
    const mine = ++check;
    const tried = homes;
    const found = await Promise.all(tried.map(opens));
    if (mine === check)
      closed = tried.filter((_, at) => !found[at]).map((home) => home.domain);
  },

  /** Lets the Windows client set this computer up, then tries until it opens. */
  async setUpComputer(home: HomeNames): Promise<ComputerSetup | "silent"> {
    const result = await prepareComputer(home);
    if (result !== "ok") return result;
    // Windows and the browser take the new name server over within seconds.
    for (let left = 5; left > 0; left -= 1) {
      await this.check();
      if (!this.isClosed(home)) return "ok";
      await new Promise((resolve) => setTimeout(resolve, 2_000));
    }
    return "silent";
  },

  /** Holds a link this device cannot open and shows what to do instead. */
  hold(link: string): boolean {
    let host: string;
    try {
      host = new URL(link).hostname;
    } catch {
      return false;
    }
    const home = homes.find(
      ({ domain, sign_in_host }) => under(host, domain) || host === sign_in_host,
    );
    if (!home || !this.isClosed(home)) return false;
    wanted = link;
    return true;
  },
};
