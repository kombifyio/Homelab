import { tr } from "#lib/i18n.svelte.js";

export function householdAppLabel(app: string): string {
  switch (app) {
    case "photos":
      return tr("builderHandoff.idea.photos");
    case "files":
      return tr("ui.standardBundle.files");
    case "media":
      return tr("builderHandoff.idea.media");
    case "smart-home":
      return tr("builderHandoff.idea.smart-home");
    default:
      // The node also reports grants configured outside the wizard.
      return app;
  }
}
