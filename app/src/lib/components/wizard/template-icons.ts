import { Briefcase, FileText, FolderOpen, House, Rocket } from "@lucide/svelte";
import type { CreationTemplateIcon } from "#lib/wizard/creationTemplates.js";

// Templates name their icon in data, so a new template needs no change in
// the components that draw it (the template row and the marks on its cards).
export const TEMPLATE_ICONS = {
  house: House,
  folder: FolderOpen,
  briefcase: Briefcase,
  "file-text": FileText,
  rocket: Rocket,
} satisfies Record<CreationTemplateIcon, unknown>;
