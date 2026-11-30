<script lang="ts">
  /**
   * The owner preview of a kombify profile: initial, name, email and whether
   * the email is verified. The Login step shows it for the signed-in profile,
   * and the creation result shows it once that profile became the owner.
   */
  import { BadgeCheck } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";

  let {
    name = "",
    email = "",
    verified = false,
  }: { name?: string; email?: string; verified?: boolean } = $props();
</script>

<div class="profile-summary" data-testid="owner-bootstrap-summary">
  <span class="avatar" aria-hidden="true"
    >{(name || email || "?").slice(0, 1).toUpperCase()}</span
  >
  <div class="profile-name">
    <strong>{name || tr("wizard.login.profile.current")}</strong><span
      >{email}</span
    >
  </div>
  {#if verified}<span class="verified"
      ><BadgeCheck size={14} aria-hidden="true" />{tr(
        "wizard.login.profile.verified",
      )}</span
    >{/if}
</div>

<style>
  .profile-summary {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 15px;
  }
  .avatar {
    display: grid;
    place-items: center;
    width: 42px;
    height: 42px;
    border-radius: 50%;
    background: var(--muted);
    color: var(--foreground);
    font-size: 17px;
    font-weight: 600;
  }
  .profile-name {
    display: grid;
    gap: 3px;
  }
  .profile-name strong {
    font-size: 14px;
  }
  .profile-name > span {
    font-size: 13px;
    color: var(--muted-foreground);
  }
  .verified {
    margin-inline-start: auto;
    display: inline-flex;
    align-items: center;
    gap: 6px;
    color: var(--muted-foreground);
    font-size: 11px;
  }
</style>
