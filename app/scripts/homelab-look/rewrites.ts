// The client modules rewritten while served.

// ---------------------------------------------------------------------------
// The two client modules that read the Gateway
// ---------------------------------------------------------------------------

const TOKEN_IMPORT =
  'import { getGatewayToken } from "#lib/auth/gateway-auth.js";';
const TOKEN_STUB = 'const getGatewayToken = async () => "look-token";';

/**
 * A dashboard page opened with `?look=strata` shows the Strata view. The
 * preset store keys the owner's choice by the signed-in owner, which sign-in
 * resolves after the first moments, so the choice repeats while the look runs.
 */
export const SET_STRATA_PRESET_IN_STORE = `
try {
  const setStrataPreset = () => {
    try {
      if (
        location.pathname.startsWith("/dashboard") &&
        /[?&]look=strata(?:&|$)/.test(location.search)
      )
        dashboardPreset.set("strata");
    } catch {}
  };
  setStrataPreset();
  const timer = setInterval(setStrataPreset, 250);
  setTimeout(() => clearInterval(timer), 120_000);
} catch {}
`;

export const REWRITES: Record<string, Array<[string, string]>> = {
  "/src/lib/api/connectDevices.ts": [
    [TOKEN_IMPORT, TOKEN_STUB],
    ["`${connectGatewayOrigin()}/v1/connect/devices`", '"/v1/connect/devices"'],
  ],
  "/src/lib/api/edgeDevices.ts": [
    [TOKEN_IMPORT, TOKEN_STUB],
    [
      "`${connectGatewayOrigin()}/v1/connect/edge-devices${path}`",
      "`/v1/connect/edge-devices${path}`",
    ],
  ],
};
