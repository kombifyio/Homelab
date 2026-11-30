<script lang="ts">
  /**
   * The AI notice of the first-run setup: the three notes as Companion Studio
   * merged them (`AiUseNotice.tsx`, strings `wb.aiUse.*`), each a row with an
   * icon and a title that names AI, and the acknowledgement the person ticks
   * before "Confirm and continue" records it. Content and behaviour are
   * Studio's; the look is the Homelab wizard step's. A change to what the
   * notes mean is a change to what people confirm (`AI_USE_NOTICE_VERSION`).
   */
  import { Bot, Clock, SlidersHorizontal } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import "../wizard/substep-rail.css";

  /** Read the notice again, and the privacy policy, at kombify.io. */
  const AI_NOTES_URL = "https://kombify.io/ai-notes";
  const PRIVACY_URL = "https://kombify.io/privacy";

  interface Props {
    /** The place of this page in the setup, for the sub-step markers. */
    position: number;
    acknowledged: boolean;
    onAcknowledgedChange: (checked: boolean) => void;
    /** While the record is being written. */
    saving?: boolean;
  }

  let {
    position,
    acknowledged,
    onAcknowledgedChange,
    saving = false,
  }: Props = $props();

  const notes = $derived([
    {
      icon: Bot,
      title: tr("setup.ai.acts.title"),
      body: tr("setup.ai.acts.body"),
    },
    {
      icon: Clock,
      title: tr("setup.ai.away.title"),
      body: tr("setup.ai.away.body"),
    },
    {
      icon: SlidersHorizontal,
      title: tr("setup.ai.control.title"),
      body: tr("setup.ai.control.body"),
    },
  ]);
</script>

<div
  class="step substep-flow"
  style:--substep-prefix={`"${position}."`}
  data-testid="setup-ai-notice"
>
  <header class="heading">
    <p class="eyebrow">{tr("setup.ai.eyebrow")}</p>
    <h1>{tr("setup.ai.title")}</h1>
  </header>

  <ul class="notes" data-substep data-testid="ai-use-points">
    {#each notes as note (note.title)}
      <li>
        <span class="note-icon" aria-hidden="true"><note.icon size={20} /></span
        >
        <span class="note-copy"
          ><strong>{note.title}</strong><span>{note.body}</span></span
        >
      </li>
    {/each}
  </ul>

  <div class="ack-block" data-substep>
    <label class="ack" class:selected={acknowledged}>
      <input
        type="checkbox"
        checked={acknowledged}
        disabled={saving}
        data-testid="ai-use-ack"
        onchange={(event) => onAcknowledgedChange(event.currentTarget.checked)}
      />
      <span>{tr("setup.ai.ack")}</span>
    </label>
    <p class="links">
      <a href={AI_NOTES_URL} target="_blank" rel="noopener noreferrer"
        >{tr("setup.ai.readMore")}</a
      >
      <span aria-hidden="true">·</span>
      <a href={PRIVACY_URL} target="_blank" rel="noopener noreferrer"
        >{tr("setup.ai.privacy")}</a
      >
    </p>
  </div>
</div>

<style>
  .step {
    display: grid;
    gap: 32px;
  }
  .heading {
    padding-block: 14px 2px;
  }
  .eyebrow {
    margin-bottom: 9px;
    color: var(--primary);
    font-size: 10px;
    font-weight: 650;
    letter-spacing: 0.12em;
    text-transform: uppercase;
  }
  h1 {
    font-size: clamp(27px, 3vw, 36px);
    font-weight: 600;
    letter-spacing: -0.035em;
    line-height: 1.15;
    text-wrap: balance;
  }
  .notes {
    display: grid;
    gap: 0;
    padding: 0;
    margin: 0;
    list-style: none;
    overflow: hidden;
    border: 1px solid var(--border);
    border-radius: 14px;
    background: var(--card);
  }
  .notes li {
    display: grid;
    grid-template-columns: 36px minmax(0, 1fr);
    gap: 14px;
    align-items: start;
    padding: 16px 18px;
    border-bottom: 1px solid var(--border);
  }
  .notes li:last-child {
    border-bottom: 0;
  }
  .note-icon {
    display: grid;
    place-items: center;
    width: 36px;
    height: 36px;
    border-radius: 999px;
    color: var(--primary);
    background: color-mix(in oklch, var(--primary) 9%, transparent);
  }
  .note-copy strong,
  .note-copy span {
    display: block;
  }
  .note-copy strong {
    font-size: 14px;
    font-weight: 620;
  }
  .note-copy span {
    margin-top: 4px;
    max-width: 68ch;
    color: var(--muted-foreground);
    font-size: 13px;
    line-height: 1.7;
  }
  .ack {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 14px 18px;
    border: 1px solid var(--border);
    border-radius: 14px;
    background: var(--card);
    font-size: 14px;
    cursor: pointer;
    transition: background 150ms ease;
  }
  .ack.selected {
    background: color-mix(in oklch, var(--primary) 6%, var(--card));
  }
  .ack:focus-within {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
  .ack input {
    flex: none;
    width: 18px;
    height: 18px;
    accent-color: var(--primary);
  }
  .links {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    margin-top: 12px;
    color: var(--muted-foreground);
    font-size: 12px;
  }
  .links a {
    color: var(--primary);
    text-decoration: underline;
    text-underline-offset: 2px;
  }
</style>
