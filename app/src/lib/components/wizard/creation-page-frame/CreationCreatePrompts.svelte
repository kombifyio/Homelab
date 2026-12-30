<!--
  CreationCreatePrompts: inline pre-create prompts rendered on the final step
  when Create requires connecting a server, confirming a kombify.me home
  address, or choosing a remote access domain.
-->
<script lang="ts">
  import type { CreationFrame } from "#lib/creation/frame.svelte.js";
  import { connectTarget } from "#lib/wizard/connected-server.js";
  import ConnectServerFirst from "../ConnectServerFirst.svelte";
  import HomeAddressConfirm from "../HomeAddressConfirm.svelte";
  import RemoteAddressPrompt from "../RemoteAddressPrompt.svelte";
  import type { CreateSubmissionController } from "./create-submission.svelte.js";

  interface Props {
    frame: CreationFrame;
    hosted: boolean;
    isDeploying: boolean;
    submission: CreateSubmissionController;
    addressPrompt?: HTMLDivElement;
  }

  let {
    frame,
    hosted,
    isDeploying,
    submission,
    addressPrompt = $bindable<HTMLDivElement | undefined>(),
  }: Props = $props();
</script>

{#if submission.showsConnect}
  <div
    bind:this={addressPrompt}
    tabindex="-1"
    class="mx-auto w-full min-w-0 max-w-4xl scroll-mt-6 outline-none {hosted
      ? 'mt-3 shrink-0'
      : 'mt-8'}"
  >
    {#key connectTarget(frame.config)}
      <ConnectServerFirst
        config={frame.config}
        getsAddress={frame.remoteAccessNeedsAddress}
        disabled={isDeploying}
        onConnected={submission.handleServerConnected}
        onServerStep={submission.handleConnectServerStep}
        onHomeOnly={submission.useOnlyAtHome}
        onOwnDomain={submission.askOwnDomain}
      />
    {/key}
  </div>
{/if}
{#if submission.showsHomeAddress}
  <div
    bind:this={addressPrompt}
    tabindex="-1"
    class="mx-auto w-full min-w-0 scroll-mt-6 outline-none {hosted
      ? 'mt-3 shrink-0'
      : 'mt-8'} {frame.current === 'goals' || frame.current === 'server'
      ? ''
      : 'max-w-4xl'}"
  >
    {#key frame.homeAddressServer}
      <HomeAddressConfirm
        serverId={frame.homeAddressServer}
        homelabName={frame.config.name}
        email={frame.homeAddressEmail}
        disabled={isDeploying}
        onConfirmed={submission.handleHomeAddressConfirmed}
        onEmail={frame.useOwnerEmail}
        onHomeOnly={frame.homeAccessOnlyAvailable
          ? submission.useOnlyAtHome
          : undefined}
        onOwnDomain={submission.askOwnDomain}
      />
    {/key}
  </div>
{/if}
{#if submission.showsAddressPrompt}
  <div
    bind:this={addressPrompt}
    tabindex="-1"
    class="mx-auto w-full min-w-0 scroll-mt-6 outline-none {hosted
      ? 'mt-3 shrink-0'
      : 'mt-8'} {frame.current === 'goals' || frame.current === 'server'
      ? ''
      : 'max-w-4xl'}"
  >
    <RemoteAddressPrompt
      domain={frame.config.network.domainBase ?? ""}
      disabled={isDeploying}
      homeOnly={frame.homeAccessOnlyAvailable}
      chosen={submission.ownDomainAsked}
      onDomain={submission.handleRemoteDomain}
      onHomeOnly={submission.handleRemoteHomeOnly}
    />
  </div>
{/if}
