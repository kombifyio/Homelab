<script lang="ts">
  // Default off (platform-d298i3): nothing renders and nothing is requested
  // until the flag `homelab.security.advisories` is on.
  import FeatureGate from "#lib/components/FeatureGate.svelte";
  import SecurityOverview from "#lib/components/security/SecurityOverview.svelte";
  import { SECURITY_ADVISORIES_FLAG } from "#lib/stores/features.js";
</script>

<FeatureGate feature={SECURITY_ADVISORIES_FLAG} showDisabledHint={false}>
  <SecurityOverview />
</FeatureGate>
