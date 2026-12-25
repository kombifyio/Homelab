/**
 * The SSH key label a remote-server connection carries, or none. Hosted
 * Homelab keeps the SSH credential in the person's kombify Wallet and names
 * it by Wallet item id; its backend refuses a key label there, so no label is
 * sent in kombify mode. A self-hosted install keeps sending the label of the
 * key in its built-in Wallet.
 */
import type { WizardRemoteSSHTestRequest } from "#lib/api/wizardRemoteSSH.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import type { StackConfig } from "./types";

export function remoteSshKeyLabel(remote: {
  sshKeyLabel: string;
}): string | undefined {
  if (authStore.walletSource === "kombify") return undefined;
  return remote.sshKeyLabel.trim() || undefined;
}

/** The sign-in of the Server step: the kombify Vault item, or what was typed. */
export function remoteServerLogin(
  remote: StackConfig["serverProvisioning"]["remote"],
  useWallet: boolean,
): WizardRemoteSSHTestRequest {
  const target = {
    host: remote.host.trim(),
    port: remote.sshPort || 22,
    user: remote.sshUser.trim() || "root",
    auth_method: remote.authMethod,
  };
  if (useWallet) return { ...target, ssh_wallet_item_id: remote.sshWalletItemId };
  return remote.authMethod === "password"
    ? { ...target, password: remote.sshPassword }
    : { ...target, ssh_key_label: remote.sshKeyLabel.trim() };
}
