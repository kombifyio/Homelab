<script lang="ts">
  import { localAnswer } from "#lib/ai/local-answer.svelte.js";
  import FirstSetupApprovalDialog from "#lib/components/FirstSetupApprovalDialog.svelte";
  import HomeNamesHost from "#lib/components/HomeNamesHost.svelte";
  import HomelabAnalytics from "#lib/components/HomelabAnalytics.svelte";
  import InAppDialogHost from "#lib/components/InAppDialogHost.svelte";
  import KeyboardShortcuts from "#lib/components/KeyboardShortcuts.svelte";
  import Toast from "#lib/components/Toast.svelte";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { companionPanel } from "#lib/stores/companionPanel.svelte.js";
  import type { ShellChunks } from "./shell-chunks.svelte.js";

  interface Props {
    chunks: ShellChunks;
    isMobileViewport: boolean;
    sidebarOpen: boolean;
  }

  let { chunks, isMobileViewport, sidebarOpen }: Props = $props();
</script>

<InAppDialogHost />
<FirstSetupApprovalDialog />
{#if authStore.isAuthenticated}<HomeNamesHost />{/if}
{#if chunks.walletPromptWanted}
  {#await chunks.loadChunk("walletPrompt", chunks.loadWalletPrompt, chunks.chunkRetry) then { default: WalletPromptHost }}
    <WalletPromptHost />
  {:catch}
    <!-- Chunk unavailable: the request is dropped above, the next refusal asks again. -->
  {/await}
{/if}

<!--
  Standalone owns Companion. Inside Cloud the portal already mounts one;
  a second in-iframe launcher is the duplicate the Workbench embed already
  retired (owner report 2026-08-26). `ready.chrome.companion: host`.
  The person's own switch for this panel (the Companion control in the rail
  head) decides whether it shows; the PC Companion's switch does not affect it,
  so both may run together. It mounts the first time the switch is on; switched
  off afterwards it stays mounted but minimised, hidden and inert, and takes no
  question from a screen, so switching it on again finds the conversation and
  the draft as they were. A sign-out unmounts it; another owner gets a fresh
  mount. When the person chose a local answer
  (local-ai-runtimes.v1 rule 9, flag `local_ai_providers`), the local Companion answers instead.
-->
{#if chunks.panelMounted}
  {#key chunks.panelOwner}
    <!-- The panels carry the Companion embed and AI SDK: their own chunks,
         fetched the first time a panel mounts, not part of the app shell. -->
    {#if localAnswer.active}
      {#await chunks.loadChunk("localCompanion", chunks.loadLocalCompanion, chunks.chunkRetry) then { default: LocalCompanionHost }}
        <LocalCompanionHost
          enabled={companionPanel.enabled && !(isMobileViewport && sidebarOpen)}
        />
      {:catch}
        <!-- Chunk unavailable (stale build handled by the client hooks): no panel until a retry. -->
      {/await}
    {:else}
      {#await chunks.loadChunk("companion", chunks.loadHostedCompanion, chunks.chunkRetry) then { default: CompanionHost }}
        <CompanionHost
          enabled={companionPanel.enabled && !(isMobileViewport && sidebarOpen)}
        />
      {:catch}
        <!-- Chunk unavailable (stale build handled by the client hooks): no panel until a retry. -->
      {/await}
    {/if}
  {/key}
{/if}

<!-- Product analytics: no replay, no persistent anonymous identity -->
<HomelabAnalytics />

<!-- Global Toast Notifications -->
<Toast />

<!-- Global Keyboard Shortcuts Handler -->
<KeyboardShortcuts />
