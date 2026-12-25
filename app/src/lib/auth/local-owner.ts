import { fetchApi } from "#lib/api/client.js";

import { tr } from "#lib/i18n.svelte.js";

// The first write on a slow disk takes longer than an ordinary request. The
// server ends the setup after 90 s (localSetupTimeout in
// internal/routes/auth/setup.go), so its answer arrives before this limit.
const LOCAL_SETUP_TIMEOUT_MS = 120_000;

interface CreateLocalOwnerAccountInput {
  email: string;
  password: string;
  passwordConfirm: string;
  currentPassword: string;
  isFirstRun: boolean;
}

function deriveLocalOwnerName(email: string): string {
  return email.split("@")[0]?.trim() || email;
}

export async function createLocalOwnerAccount({
  email,
  password,
  passwordConfirm,
  currentPassword,
  isFirstRun,
}: CreateLocalOwnerAccountInput): Promise<string> {
  const normalizedEmail = email.trim();
  const derivedOwnerName = deriveLocalOwnerName(normalizedEmail);

  if (isFirstRun) {
    await fetchApi("/api/v1/auth/setup", {
      method: "POST",
      timeoutMs: LOCAL_SETUP_TIMEOUT_MS,
      body: JSON.stringify({
        mode: "local",
        name: derivedOwnerName,
        email: normalizedEmail,
        password,
        current_password: currentPassword,
      }),
    });

    return normalizedEmail;
  }

  void password;
  void passwordConfirm;
  void derivedOwnerName;
  throw Object.assign(new Error(tr("ui.localOwner.localOwnerCreationIsOnly")), {
    status: 409,
  });
}
