/**
 * OwnerStepState - state and validation for the wizard "login" step (step 5).
 *
 * Holds everything that is NOT part of StackConfig: recovery passphrase
 * plaintexts (never serialized), hashing status, and the kombify Cloud link
 * status for the cloud-linked owner
 * source. StackConfig itself stays owned by the wizard; the class reaches it
 * through a getter so config reassignment in the wizard stays reactive.
 */

import {
  hashPassphrase,
  MIN_RECOVERY_PASSPHRASE_LENGTH,
  scoreStrength,
} from "#lib/wizard/argon2.js";
import {
  getCloudLinkStatus,
  startCloudLink,
  unlinkCloud,
  type CloudLinkStatus,
} from "#lib/api/cloudlink.js";
import type { OwnerConfig, StackConfig } from "./types";
import type { CreationFacts } from "#lib/creation/core/validation.js";
import {
  seedLocalOwnerFromSignedInAccount as applySignedInOwnerDefaults,
  type SignedInOwnerAccount,
} from "./session-owner";

import { tr } from "#lib/i18n.svelte.js";
const CLOUD_LINK_POLL_INTERVAL_MS = 3000;
const CLOUD_LINK_POLL_MAX_MS = 2 * 60 * 1000;

export type CloudLinkUiState =
  "idle" | "starting" | "waiting" | "linked" | "unavailable" | "error";

export class OwnerStepState {
  recoveryPassphrase = $state("");
  recoveryPassphraseConfirm = $state("");
  recoveryHashError = $state<string | null>(null);
  isHashingRecovery = $state(false);

  cloudLink = $state<CloudLinkStatus>({ linked: false });
  cloudLinkState = $state<CloudLinkUiState>("idle");
  cloudLinkError = $state<string | null>(null);
  cloudLinkGuidance = $state<string | null>(null);
  signedInAccount = $state<SignedInOwnerAccount>({ email: "" });

  #getConfig: () => StackConfig;
  #customOwnerDraft: OwnerConfig | null = null;
  #customChoiceMade = false;
  #pollTimer: ReturnType<typeof setInterval> | null = null;
  #pollStartedAt = 0;

  constructor(getConfig: () => StackConfig) {
    this.#getConfig = getConfig;
  }

  get config(): StackConfig {
    return this.#getConfig();
  }

  // -- derived validation ---------------------------------------------------

  readonly recoveryPassphrasesMatch = $derived(
    this.recoveryPassphrase.length > 0 &&
      this.recoveryPassphrase === this.recoveryPassphraseConfirm,
  );
  readonly recoveryPassphraseLongEnough = $derived(
    this.recoveryPassphrase.length >= MIN_RECOVERY_PASSPHRASE_LENGTH,
  );
  /** Optional until started. A partial entry cannot pass the final hash step. */
  readonly recoveryInputComplete = $derived(
    (!this.recoveryPassphrase && !this.recoveryPassphraseConfirm) ||
      (this.recoveryPassphraseLongEnough && this.recoveryPassphrasesMatch),
  );
  readonly hasRecoveryHash = $derived(
    this.config.owner.recoveryPassphraseHash.length > 0,
  );
  readonly recoveryStrength = $derived(scoreStrength(this.recoveryPassphrase));
  readonly bootstrapAuto = $derived(this.config.owner.bootstrapMode === "auto");
  readonly bootstrapSkipped = $derived(
    this.config.owner.bootstrapMode === "none",
  );
  readonly cloudLinkReady = $derived(
    this.cloudLink.linked && this.cloudLink.email_verified === true,
  );
  readonly signedInEmail = $derived(this.signedInAccount.email.trim());
  readonly signedInProfileReady = $derived(
    this.signedInEmail !== "" && this.signedInAccount.emailVerified === true,
  );

  /**
   * Show incomplete inputs before a later address or connection prompt.
   * The final submission still verifies the recovery hash independently.
   */
  adminIsValid(): boolean {
    const config = this.config;
    if (config.owner.bootstrapMode === "none") return true;
    if (config.owner.bootstrapMode === "auto") return this.signedInProfileReady;
    if (!config.owner.source || !this.recoveryInputComplete) return false;
    // The legacy custom "cloud" source has no implementation; it only occurs
    // in stale configs and must not pass validation.
    if (config.owner.source === "cloud") return false;
    if (config.owner.source === "cloud-linked" && !this.cloudLinkReady) {
      return false;
    }
    if (config.owner.source === "local" && !this.localOwnerEmailReady()) {
      return false;
    }

    if (
      config.auth.allowPasswordless &&
      config.owner.source === "local" &&
      !this.localOwnerEmailReady()
    )
      return false;
    return true;
  }

  /** Stable targets keep validation in the right place across locale changes. */
  ownerValidationErrors(): CreationFacts["ownerIssues"] {
    const { owner } = this.config;
    const issues: Array<CreationFacts["ownerIssues"][number]> = [];
    if (owner.bootstrapMode === "auto" && !this.signedInProfileReady) {
      return [
        { field: "owner-profile", text: tr("wizard.login.profile.unverified") },
      ];
    }
    if (owner.bootstrapMode !== "custom") return issues;

    if (!owner.source || owner.source === "cloud") {
      issues.push({
        field: "owner-profile",
        text: tr("ui.ownerState.theSelectedOwnerSourceIs"),
      });
    } else if (owner.source === "cloud-linked" && !this.cloudLinkReady) {
      issues.push({
        field: "owner-profile",
        text: tr("ui.ownerState.connectYourKombifyCloudProfile"),
      });
    } else if (owner.source === "local" && !this.localOwnerEmailReady()) {
      issues.push({
        field: "owner-email",
        text: tr("wizard.login.profile.emailRequired"),
      });
    }
    if (this.recoveryPassphrase || this.recoveryPassphraseConfirm) {
      if (!this.recoveryPassphraseLongEnough) {
        issues.push({
          field: "owner-recovery",
          text: tr("ui.ownerState.recoveryPassphraseMustBeAt", {
            MIN_RECOVERY_PASSPHRASE_LENGTH,
          }),
        });
      } else if (!this.recoveryPassphrasesMatch) {
        issues.push({
          field: "owner-confirm",
          text: this.recoveryPassphraseConfirm
            ? tr("ui.ownerState.recoveryPassphrasesDoNotMatch")
            : tr("wizard.validation.confirmRecovery"),
        });
      } else if (this.recoveryHashError) {
        issues.push({
          field: "owner-recovery",
          text: tr("ui.ownerState.couldNotHashTheRecovery"),
        });
      }
    }
    return issues;
  }

  // -- owner source actions --------------------------------------------------

  selectOwnerSource(source: "local" | "cloud-linked") {
    this.#customChoiceMade = true;
    if (this.config.owner.source === source && !this.bootstrapAuto) return;
    this.rememberCustomOwner();
    this.config.owner.source = source;
    this.config.owner.bootstrapMode = "custom";
    if (source === "cloud-linked") {
      // Identity derives server-side from the verified link; local fields
      // must not ride along in the payload.
      this.config.owner.username = "";
      this.config.owner.email = "";
      this.config.owner.displayName = "";
      return;
    }
    Object.assign(
      this.config.owner,
      this.#customOwnerDraft ?? {
        username: "",
        email: "",
        displayName: "",
        recoveryPassphraseHash: "",
      },
    );
    this.config.owner.bootstrapMode = "custom";
    this.config.owner.source = "local";
  }

  useAutoOwnerBootstrap() {
    this.rememberCustomOwner();
    const config = this.config;
    config.owner.bootstrapMode = "auto";
    config.owner.source = "cloud";
    config.owner.username = "";
    config.owner.email = "";
    config.owner.displayName = "";
    config.owner.recoveryMaterialRef ||= "homelab://recovery/stacks/homelab";
    this.resetRecoveryHash();
    config.auth.requirePassword = false;
    config.auth.requireMfa = false;
    config.auth.allowPasswordless = false;
  }

  useCustomOwnerBootstrap() {
    this.selectOwnerSource("local");
  }

  // A cleared field is an edit too. Only seed an untouched form.
  editLocalOwner = (field: "email" | "displayName", value: string) => {
    if (field === "email") this.#customChoiceMade = true;
    this.config.owner[field] = value;
  };

  private rememberCustomOwner() {
    if (
      this.config.owner.bootstrapMode === "custom" &&
      this.config.owner.source === "local"
    ) {
      this.#customOwnerDraft = { ...this.config.owner };
    }
  }

  setSignedInAccount(account: SignedInOwnerAccount) {
    const next = {
      email: account.email.trim(),
      displayName: account.displayName?.trim() ?? "",
      emailVerified: account.emailVerified === true,
    };
    // The wizard calls this from a reactive effect. Preserve identity when
    // the account is unchanged, otherwise seeding reads the state just
    // replaced here and continuously retriggers the effect.
    if (
      this.signedInAccount.email !== next.email ||
      this.signedInAccount.displayName !== next.displayName ||
      this.signedInAccount.emailVerified !== next.emailVerified
    ) {
      this.signedInAccount = next;
    }
    this.seedLocalOwnerFromSignedInAccount();
  }

  localOwnerEmailReady(): boolean {
    return /^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(this.config.owner.email.trim());
  }

  seedLocalOwnerFromSignedInAccount() {
    if (!this.#customChoiceMade)
      applySignedInOwnerDefaults(this.config.owner, this.signedInAccount);
  }

  // -- recovery passphrase ---------------------------------------------------

  resetRecoveryHash = () => {
    this.config.owner.recoveryPassphraseHash = "";
    this.recoveryHashError = null;
  };

  syncRecoveryHash = async (): Promise<boolean> => {
    const config = this.config;
    if (
      config.owner.bootstrapMode === "auto" ||
      config.owner.bootstrapMode === "none"
    ) {
      this.resetRecoveryHash();
      return true;
    }
    if (!this.recoveryPassphrase && !this.recoveryPassphraseConfirm) {
      this.resetRecoveryHash();
      return true;
    }
    if (!this.recoveryInputComplete) {
      this.resetRecoveryHash();
      return false;
    }
    if (config.owner.recoveryPassphraseHash) {
      return true;
    }

    this.isHashingRecovery = true;
    this.recoveryHashError = null;
    try {
      config.owner.recoveryPassphraseHash = await hashPassphrase(
        this.recoveryPassphrase,
      );
      return true;
    } catch (error) {
      config.owner.recoveryPassphraseHash = "";
      this.recoveryHashError =
        error instanceof Error
          ? error.message
          : tr("ui.ownerState.couldNotHashTheRecovery");
      return false;
    } finally {
      this.isHashingRecovery = false;
    }
  };

  // -- cloud link flow --------------------------------------------------------

  refreshCloudLink = async (): Promise<void> => {
    try {
      this.cloudLink = await getCloudLinkStatus();
      if (this.cloudLink.linked) {
        this.cloudLinkState = "linked";
        // A linked profile carries no link error any more.
        this.cloudLinkError = null;
        this.stopCloudLinkPolling();
      } else if (this.cloudLinkState === "linked") {
        this.cloudLinkState = "idle";
      }
    } catch {
      // Status polling is best-effort; connect errors are surfaced separately.
    }
  };

  /**
   * Starts the PKCE flow and opens the hosted login. Returns the popup handle
   * (null when blocked); the card offers a new-tab fallback so the wizard tab
   * — and with it the in-memory wizard state — always stays alive.
   */
  connectCloudLink = async (): Promise<{
    authorizationUrl: string;
    popup: Window | null;
  } | null> => {
    this.cloudLinkError = null;
    this.cloudLinkGuidance = null;
    this.cloudLinkState = "starting";
    try {
      const { authorization_url } = await startCloudLink();
      const popup = window.open(
        authorization_url,
        "kombify-cloud-link",
        "popup,width=480,height=720",
      );
      this.cloudLinkState = "waiting";
      this.startCloudLinkPolling();
      return { authorizationUrl: authorization_url, popup };
    } catch (error) {
      const failure = cloudLinkFailure(error);
      const reasonText = cloudLinkReasonText(failure.reasonCode);
      if (isCloudLinkUnavailableReason(failure.reasonCode)) {
        // This instance can never link a cloud profile: say so instead of
        // offering a retry that cannot succeed.
        this.cloudLinkState = "unavailable";
        this.cloudLinkGuidance =
          reasonText ??
          failure.guidance ??
          tr("ui.ownerState.thisInstanceHasNoKombify");
      } else {
        this.cloudLinkState = "error";
        this.cloudLinkError =
          reasonText ??
          failure.message ??
          tr("ui.ownerState.couldNotStartTheKombify");
      }
      return null;
    }
  };

  /** Handles the completion message posted by /auth/cloud-link-complete. */
  handleCloudLinkMessage = (event: MessageEvent) => {
    // Defense in depth: only the same-origin completion page may drive the
    // card state (the handler is harmless either way - it only re-reads
    // server truth - but a foreign frame should not toggle UI states).
    if (event.origin !== window.location.origin) return;
    const data = event.data as {
      type?: string;
      status?: string;
      reason?: string;
    };
    if (!data || data.type !== "kombify:cloud-link") return;
    if (data.status === "ok") {
      void this.refreshCloudLink();
    } else {
      this.cloudLinkState = "error";
      this.cloudLinkError = cloudLinkReasonMessage(data.reason);
      this.stopCloudLinkPolling();
    }
  };

  disconnectCloudLink = async (): Promise<void> => {
    this.cloudLinkError = null;
    try {
      await unlinkCloud();
    } catch (error) {
      // The server refused the removal, so the link may still exist. Keep the
      // current link state and name the reason instead of pretending the
      // profile was detached.
      const failure = cloudLinkFailure(error);
      // The profile is still linked; the state stays "linked" and the card
      // shows the reason under the linked profile.
      this.cloudLinkError =
        cloudLinkReasonText(failure.reasonCode) ??
        failure.message ??
        tr("ui.ownerState.theCloudLinkCouldNotBeRemoved");
      return;
    }
    this.cloudLink = { linked: false };
    this.cloudLinkState = "idle";
    if (this.config.owner.source === "cloud-linked") {
      this.useCustomOwnerBootstrap();
    }
  };

  startCloudLinkPolling() {
    this.stopCloudLinkPolling();
    this.#pollStartedAt = Date.now();
    this.#pollTimer = setInterval(() => {
      if (Date.now() - this.#pollStartedAt > CLOUD_LINK_POLL_MAX_MS) {
        this.stopCloudLinkPolling();
        if (this.cloudLinkState === "waiting") {
          this.cloudLinkState = "idle";
        }
        return;
      }
      void this.refreshCloudLink();
    }, CLOUD_LINK_POLL_INTERVAL_MS);
  }

  stopCloudLinkPolling() {
    if (this.#pollTimer) {
      clearInterval(this.#pollTimer);
      this.#pollTimer = null;
    }
  }

  dispose() {
    this.stopCloudLinkPolling();
  }
}

/** Reason codes that mean this instance can never link a cloud profile. */
const CLOUD_LINK_UNAVAILABLE_REASONS = new Set([
  "cloud_oidc_not_configured",
  "saas_managed_identity",
]);

interface CloudLinkFailure {
  reasonCode?: string;
  guidance?: string;
  message?: string;
}

/**
 * Reads the structured error envelope the backend answers cloud-link failures
 * with: the named reason code, the operator guidance and the plain message.
 */
function cloudLinkFailure(error: unknown): CloudLinkFailure {
  const detail = error as {
    message?: string;
    details?: { reason_code?: string; user_guidance?: { body?: string } };
  };
  return {
    reasonCode: detail?.details?.reason_code,
    guidance: detail?.details?.user_guidance?.body,
    message: detail?.message,
  };
}

/** True when the reason says a retry cannot succeed on this instance. */
function isCloudLinkUnavailableReason(reason?: string): boolean {
  return reason !== undefined && CLOUD_LINK_UNAVAILABLE_REASONS.has(reason);
}

/**
 * Localized message for a backend reason code, or undefined for an unknown
 * code. Every reason the backend emits for the link flow is named here, so the
 * wizard can explain the cause instead of showing one generic failure.
 */
export function cloudLinkReasonText(reason?: string): string | undefined {
  switch (reason) {
    case "email_unverified":
      return tr("ui.ownerState.theKombifyCloudEmailIs");
    case "email_missing":
      return tr("ui.ownerState.theKombifyCloudProfileHas");
    case "state_expired":
      return tr("ui.ownerState.theLinkRequestExpiredStart");
    case "browser_mismatch":
      return tr("ui.ownerState.finishTheConnectionInThe");
    case "provider_error":
      return tr("ui.ownerState.kombifyCloudLoginWasCancelled");
    case "missing_code_or_state":
      return tr("ui.ownerState.theLinkRequestIsMissingStart");
    case "token_exchange_failed":
      return tr("ui.ownerState.theCloudTokenExchangeFailed");
    case "userinfo_failed":
      return tr("ui.ownerState.theCloudProfileCouldNotBeRead");
    case "link_persist_failed":
      return tr("ui.ownerState.theCloudLinkCouldNotBeSaved");
    case "cloud_oidc_not_configured":
      return tr("ui.ownerState.thisInstanceHasNoKombify");
    case "cloud_link_unavailable":
    case "saas_managed_identity":
      return tr("ui.ownerState.theKombifyCloudAccountIsAlready");
    case "cloud_link_state_prepare_failed":
      return tr("ui.ownerState.theCloudLinkCouldNotBeStarted");
    case "cloud_link_authority_unavailable":
      return tr("ui.ownerState.theCloudLinkIsTemporarilyUnavailable");
    case "cloud_link_readback_unavailable":
      return tr("ui.ownerState.theCloudLinkStatusCouldNotBeRead");
    case "cloud_link_remove_failed":
      return tr("ui.ownerState.theCloudLinkCouldNotBeRemoved");
    default:
      return undefined;
  }
}

export function cloudLinkReasonMessage(reason?: string): string {
  return (
    cloudLinkReasonText(reason) ??
    tr("ui.ownerState.linkingTheKombifyCloudProfile")
  );
}
