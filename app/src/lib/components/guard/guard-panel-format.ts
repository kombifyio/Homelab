import { formatDateTime } from "#lib/i18n.svelte.js";

export const formatTime = (iso: string) =>
  formatDateTime(iso, { dateStyle: "medium", timeStyle: "short" });
