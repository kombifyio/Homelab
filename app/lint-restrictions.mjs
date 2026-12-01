// Import boundaries the Homelab app enforces, shared by both lint lanes
// (DEVELOPMENT-ENVIRONMENT-STANDARD.md §3, tracked exemption `oxlint-svelte-bridge`):
//   - `.ts`     -> oxlint through the `lint` block of vite.config.ts (`vp check`).
//   - `.svelte` -> the ESLint bridge in eslint.config.js (oxlint does not parse Svelte yet).
// One definition keeps both lanes on the same patterns and messages.

/** The flow core is plain TypeScript, so a frame can mount it anywhere. */
export const creationCoreRestrictedImports = {
  patterns: [
    {
      group: ["svelte", "svelte/*", "$app/*", "#lib/stores/*", "#lib/i18n*"],
      message: "The creation core takes what it needs as data.",
    },
  ],
};

/** A step gets its surroundings from the creation context of its frame. */
export const wizardStepExemptFiles = [
  "src/lib/components/wizard/CreationPageFrame.svelte",
  "src/lib/components/wizard/CreationWizardPreview.svelte",
];

export const wizardStepRestrictedImports = {
  patterns: [
    {
      group: ["$app/*", "#lib/stores/*", "#lib/api/workers*"],
      message: "Use useCreationContext(): the frame provides this.",
    },
  ],
};
