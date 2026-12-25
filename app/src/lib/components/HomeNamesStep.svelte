<script lang="ts">
  /**
   * What this device needs once before it opens a home that is used only at
   * home. In the Windows client the program does it; elsewhere the home's own
   * page shows the steps for the device.
   */
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { inClientShell } from "#lib/client/shell-bridge.js";
  import {
    certificateCode,
    deviceSetupUrl,
    homeNames,
    type HomeNames,
  } from "#lib/stores/home-names.svelte.js";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";

  let { home }: { home: HomeNames } = $props();

  const program = inClientShell();
  let busy = $state<"" | "setup" | "check">("");
  let problem = $state<MessageKey | "">("");

  async function setUp(): Promise<void> {
    busy = "setup";
    problem = "";
    const result = await homeNames.setUpComputer(home);
    if (result === "declined") problem = "homeNames.declined";
    else if (result === "silent") problem = "homeNames.silent";
    else if (result === "error") problem = "homeNames.failed";
    busy = "";
  }

  async function tryAgain(): Promise<void> {
    busy = "check";
    problem = "";
    await homeNames.check();
    if (homeNames.isClosed(home)) problem = "homeNames.stillClosed";
    busy = "";
  }
</script>

<div class="step" data-testid="home-names-step">
  <p>
    {tr("homeNames.body")}
    {tr(program ? "homeNames.windowsAsks" : "homeNames.deviceSteps")}
  </p>
  {#if problem}<p role="alert">{tr(problem)}</p>{/if}
  {#if busy}
    <LoadingNote
      label={tr(busy === "setup" ? "homeNames.settingUp" : "homeNames.checking")}
    />
  {:else}
    <div class="actions">
      {#if program}
        <button
          type="button"
          data-kx="control"
          data-variant="primary"
          class="act"
          onclick={() => void setUp()}
          data-testid="home-names-computer">{tr("homeNames.setUpComputer")}</button
        >
      {:else}
        <a
          href={deviceSetupUrl(home)}
          target="_blank"
          rel="noopener noreferrer"
          data-kx="control"
          data-variant="primary"
          class="act">{tr("homeNames.setUpDevice")}</a
        >
      {/if}
      <button type="button" class="act quiet" onclick={() => void tryAgain()}
        >{tr("drives.checkAgain")}</button
      >
    </div>
  {/if}
  {#if !program || problem}
    <details>
      <summary>{tr("homeNames.byHand")}</summary>
      <p>
        {tr("homeNames.byHandSteps")}
        <a href={deviceSetupUrl(home)} target="_blank" rel="noopener noreferrer" dir="ltr"
          >{deviceSetupUrl(home)}</a
        >
      </p>
      <p>{tr("homeNames.code")} <code dir="ltr">{certificateCode(home)}</code></p>
    </details>
  {/if}
</div>

<style>
  .step {
    display: grid;
    gap: 12px;
    justify-items: start;
  }
  p {
    max-width: 65ch;
    color: var(--muted-foreground);
    font-size: 14px;
    line-height: 1.65;
  }
  p[role="alert"] {
    color: var(--foreground);
  }
  .actions {
    display: flex;
    flex-wrap: wrap;
    gap: 12px;
  }
  .act {
    display: inline-flex;
    align-items: center;
    min-height: 40px;
    padding: 8px 14px;
    border-radius: 9px;
    font-size: 14px;
    font-weight: 500;
  }
  .quiet,
  p a,
  summary {
    color: var(--primary);
  }
  p a {
    text-decoration: underline;
    text-underline-offset: 3px;
  }
  summary {
    cursor: pointer;
    font-size: 14px;
  }
  code,
  p a {
    overflow-wrap: anywhere;
  }
  code {
    font-size: 12px;
  }
</style>
