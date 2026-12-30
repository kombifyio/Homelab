<script lang="ts">
  import { ListChecks, PlugZap, Terminal } from "@lucide/svelte";
  import HypervisorSelection from "../HypervisorSelection.svelte";
  import RemoteServerConnection from "../RemoteServerConnection.svelte";
  import InfoTip from "../InfoTip.svelte";
  import { NODE_GUIDES } from "#lib/docs-links.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { NEW_SERVER_CREATION_HREF } from "#lib/server-links.js";
  import type { StackConfig } from "#lib/wizard/index.js";
  import type { OwnSystemKind } from "./provisioning-helpers.js";

  let {
    config = $bindable(),
    selectedEntry,
    systemDetailsOpen,
    reviewMode,
    joinSurface,
    deploymentId,
    onSelectSystem,
  }: {
    config: StackConfig;
    selectedEntry: string;
    systemDetailsOpen: boolean;
    reviewMode: boolean;
    joinSurface: boolean;
    deploymentId: string | undefined;
    onSelectSystem: (system: OwnSystemKind) => void;
  } = $props();
</script>

{#if systemDetailsOpen}
  <div class="system-workspace" id="node-system-settings">
    <fieldset>
      <legend>{tr("wizard.server.system.title")}</legend>
      <p>{tr("wizard.server.system.hint")}</p>
      <div class="system-options">
        <div class="system-option">
          <label
            ><input
              type="radio"
              name="node-system"
              checked={config.serverProvisioning.mode !== "hypervisor"}
              onchange={() => onSelectSystem("ubuntu")}
            /><span
              ><strong>{tr("wizard.server.system.ubuntu")}</strong><small
                >{tr("wizard.server.system.ubuntuBody")}</small
              ></span
            ></label
          ><InfoTip
            topic={tr("wizard.server.system.ubuntu")}
            text={tr("wizard.tip.systemUbuntu")}
            docs={NODE_GUIDES.system}
          />
        </div>
        <div class="system-option">
          <label
            ><input
              type="radio"
              name="node-system"
              checked={config.serverProvisioning.mode === "hypervisor"}
              onchange={() => onSelectSystem("proxmox")}
              data-testid="server-mode-hypervisor"
            /><span
              ><strong>{tr("wizard.server.system.proxmox")}</strong><small
                >{tr("wizard.server.system.proxmoxBody")}</small
              ></span
            ></label
          ><InfoTip
            topic={tr("wizard.server.system.proxmox")}
            text={tr("wizard.tip.systemProxmox")}
            docs={NODE_GUIDES.system}
          />
        </div>
      </div>
    </fieldset>
  </div>
{/if}
{#if config.serverProvisioning.mode === "hypervisor"}
  <p class="path-intro">{tr("wizard.server.system.proxmoxSequence")}</p>
  {#if reviewMode}<a class="text-action" href={NEW_SERVER_CREATION_HREF}
      >{tr("wizard.preview.back")}</a
    >{:else}<HypervisorSelection bind:config {deploymentId} />{/if}
{:else if selectedEntry === "install-command"}
  <p class="path-intro">{tr("wizard.server.oneliner.info")}</p>
  <ul class="command-journey">
    <li>
      <span><ListChecks size={22} aria-hidden="true" /></span>
      <div>
        <strong
          >{tr(
            joinSurface
              ? "wizard.server.command.join.review"
              : "wizard.server.command.review",
          )}</strong
        >
        <p>
          {tr(
            joinSurface
              ? "wizard.server.command.join.reviewBody"
              : "wizard.server.command.reviewBody",
          )}
        </p>
      </div>
    </li>
    <li>
      <span><Terminal size={22} aria-hidden="true" /></span>
      <div>
        <strong>{tr("wizard.server.command.run")}</strong>
        <p>{tr("wizard.server.command.runBody")}</p>
      </div>
    </li>
    <li>
      <span><PlugZap size={22} aria-hidden="true" /></span>
      <div>
        <strong>{tr("wizard.server.command.connected")}</strong>
        <p>{tr("wizard.server.command.connectedBody")}</p>
      </div>
    </li>
  </ul>
{:else}<RemoteServerConnection bind:config {reviewMode} />{/if}

<style>
  .system-option {
    display: flex;
    align-items: flex-start;
    gap: 2px;
  }
  .text-action {
    display: inline-flex;
    align-items: center;
    gap: 9px;
    font-size: 12px;
    cursor: pointer;
    color: var(--primary);
  }
  .system-workspace {
    margin-bottom: 24px;
    animation: choices-in 180ms ease-out;
  }
  legend {
    font-size: 13px;
    font-weight: 550;
  }
  fieldset > p,
  .path-intro {
    color: var(--muted-foreground);
    font-size: 13px;
    line-height: 1.7;
    max-width: 76ch;
    margin-top: 8px;
  }
  .system-options {
    display: flex;
    flex-wrap: wrap;
    gap: 24px 40px;
    padding-block: 18px;
  }
  .system-options label {
    display: flex;
    align-items: flex-start;
    gap: 10px;
    cursor: pointer;
    max-width: 340px;
  }
  .system-options input {
    accent-color: var(--primary);
    margin-top: 3px;
  }
  .system-options strong {
    display: block;
    font-size: 13px;
    font-weight: 500;
  }
  .system-options small {
    display: block;
    color: var(--muted-foreground);
    font-size: 12px;
    line-height: 1.6;
    margin-top: 4px;
  }
  .command-journey {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 30px;
    padding-block: 22px 4px;
    list-style: none;
  }
  .command-journey li {
    display: flex;
    align-items: flex-start;
    gap: 15px;
  }
  .command-journey li > span {
    color: color-mix(in oklch, var(--primary) 60%, var(--muted-foreground));
    flex-shrink: 0;
  }
  .command-journey strong {
    font-size: 13px;
    font-weight: 550;
  }
  .command-journey p {
    font-size: 12px;
    line-height: 1.7;
    color: var(--muted-foreground);
    margin-top: 7px;
    max-width: 38ch;
  }
  a:focus-visible,
  input:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 5px;
  }
  @keyframes choices-in {
    from {
      opacity: 0;
      transform: translateY(5px);
    }
    to {
      opacity: 1;
      transform: none;
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .system-workspace {
      animation: none;
    }
  }
  @container node-sources (max-width: 700px) {
    .command-journey {
      grid-template-columns: 1fr;
      gap: 20px;
    }
  }
</style>
