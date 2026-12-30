import { tick } from "svelte";
import { parseApiError } from "#lib/api/errors.js";
import type {
  LayoutRecommendationAcceptance,
  LayoutRunTarget,
} from "#lib/api/layout.js";
import { refreshEmbeddedCloudSession } from "#lib/auth/embedded-session.js";
import type { AddUseCasesRun } from "#lib/creation/add-use-cases.svelte.js";
import type { CreationProcess } from "#lib/creation/core/index.js";
import type { HomelabJoinTarget } from "#lib/creation/homelab-servers.js";
import {
  creationScreenHref,
  forgetCreationAttempt,
  SetupReviewOpened,
  submitCreationRun,
} from "#lib/creation/submit.js";
import { tr } from "#lib/i18n.svelte.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import { authHandler } from "#lib/stores/authHandler.svelte.js";
import type { ErrorAiHandoverContext } from "#lib/support/error-handover.js";
import type { StackConfig } from "#lib/wizard/index.js";
import { classifyCreateFailure } from "./error-classification.js";
import {
  buildCreateErrorHandover,
  createErrorDetails,
} from "./error-details.js";
import {
  captureStackCreationEvent,
  stackCreationAnalyticsInput,
} from "./flow-helpers.js";

export interface CreationSubmitControllerOptions {
  addRun: AddUseCasesRun;
  navigate: (href: string) => Promise<void>;
  getProcess: () => CreationProcess;
  getTargetServerId: () => string | undefined;
  getAttemptTarget: () => { stackId?: string; existingServerId?: string };
  getChosenDeployment: () => string | undefined;
  getDeploymentNames: () => Map<string, string>;
  getJoinTarget: () => string;
  getJoinTargets: () => HomelabJoinTarget[];
}

export class CreationSubmitController {
  private readonly options: CreationSubmitControllerOptions;

  isDeploying = $state(false);
  sessionRenewalRequired = $state(false);

  // A failed creation is told in three layers: a headline and an explanation
  // in plain language, what the person can do next, and, collapsed, the raw
  // codes and diagnostics that support needs.
  deployError = $state<string | null>(null);
  deployErrorMessage = $state<string | null>(null);
  deployErrorSteps = $state<string[]>([]);
  deployErrorTechnical = $state<string | null>(null);
  deployErrorRetryable = $state(false);
  changeUnfinished = $state(false);
  deployErrorHandover = $state<ErrorAiHandoverContext | null>(null);
  conflictStackId = $state<string | null>(null);
  conflictStackName = $state<string | null>(null);
  showLoginHint = $state(false);
  validationStage = $state<string>("");

  errorRegion = $state<HTMLDivElement>();
  renewalRegion = $state<HTMLDivElement>();

  private lastAttempt: StackConfig | null = null;

  constructor(options: CreationSubmitControllerOptions) {
    this.options = options;
  }

  clearCreateError = (): void => {
    this.deployError = null;
    this.deployErrorMessage = null;
    this.deployErrorSteps = [];
    this.deployErrorTechnical = null;
    this.deployErrorRetryable = false;
    this.deployErrorHandover = null;
    this.conflictStackId = null;
    this.conflictStackName = null;
    this.showLoginHint = false;
  };

  private showCreateError(failure: {
    title: string;
    message?: string | null;
    steps?: string[];
    technical?: string[];
    retryable?: boolean;
  }): void {
    this.deployError = failure.title;
    this.deployErrorMessage = failure.message?.trim() || null;
    this.deployErrorSteps = failure.steps ?? [];
    this.deployErrorTechnical = failure.technical?.length
      ? failure.technical.join("\n")
      : null;
    this.deployErrorRetryable = failure.retryable === true;
    this.changeUnfinished = false;
  }

  // The error appears where the person pressed "Create", not at the top of
  // the page: bring it into view and hand it the focus so it is also heard.
  async revealCreateError(): Promise<void> {
    await tick();
    const region = this.errorRegion ?? this.renewalRegion;
    region?.focus({ preventScroll: true });
    region?.scrollIntoView({
      block: "center",
      behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches
        ? "auto"
        : "smooth",
    });
  }

  retryCreate = (): void => {
    if (this.lastAttempt && !this.isDeploying) {
      void this.handleCreate(this.lastAttempt);
    }
  };

  openConflictStack = (): void => {
    if (this.conflictStackId) {
      void this.options.navigate("/dashboard");
    }
  };

  onRenewed = async (): Promise<void> => {
    this.sessionRenewalRequired = false;
    if (this.lastAttempt) await this.handleCreate(this.lastAttempt);
  };

  // The Wizard run is the single creation authority: projection, pinned
  // StackKits validation, persistence, and dispatch happen server-side. A
  // blocked run may save desired decisions without dispatching a runtime.
  private async createViaWizardRun(config: StackConfig): Promise<void> {
    const process = this.options.getProcess();
    const targetServerId = this.options.getTargetServerId();
    const joinTarget = this.options.getJoinTarget();
    const joinTargets = this.options.getJoinTargets();

    this.validationStage = tr("ui.configurationFlow.validatingWithStackkits");
    const { run, request } = await submitCreationRun(process, config, {
      existingServerId: targetServerId,
      ...(joinTarget
        ? {
            stackId: joinTarget,
            stackName:
              joinTargets.find((target) => target.id === joinTarget)?.name ??
              "",
          }
        : {}),
    });
    captureStackCreationEvent(
      "homelab:stack_created",
      stackCreationAnalyticsInput(config, {
        stackId: run.kit_deployment_id,
        jobId: run.job_id,
        serverId: run.server_id,
      }),
    );

    await this.options.navigate(
      creationScreenHref(process, run, run.name || request.intent.name, {
        // The signed-in profile became the owner: the result shows it.
        ownerFromProfile:
          process.key === "stack" &&
          request.owner?.owner_bootstrap_mode === "auto",
      }),
    );
  }

  handleCreate = async (
    config: StackConfig,
    extras?: {
      layoutRecommendation?: LayoutRecommendationAcceptance;
      layoutTarget?: LayoutRunTarget;
    },
  ): Promise<void> => {
    const chosenDeployment = this.options.getChosenDeployment();
    if (chosenDeployment) {
      const deploymentNames = this.options.getDeploymentNames();
      this.clearCreateError();
      const target = extras?.layoutTarget;
      await this.options.addRun.submit(
        {
          stackId: chosenDeployment,
          stackName: deploymentNames.get(chosenDeployment) ?? "",
        },
        config,
        extras?.layoutRecommendation,
        target && {
          ...target,
          stackName:
            target.stackName || (deploymentNames.get(target.stackId) ?? ""),
        },
      );
      return;
    }

    this.isDeploying = true;
    this.sessionRenewalRequired = false;
    this.clearCreateError();
    this.lastAttempt = config;
    this.validationStage = tr("ui.configurationFlow.validatingConfiguration");
    const attemptedStackName = config.name;

    try {
      captureStackCreationEvent(
        "homelab:stack_create_started",
        stackCreationAnalyticsInput(config),
      );

      // Check authentication FIRST
      if (!authStore.isAuthenticated) {
        const refreshed = await refreshEmbeddedCloudSession();
        if (!refreshed) {
          this.showLoginHint = true;
          throw new Error(tr("ui.configurationFlow.youMustBeLoggedIn"));
        }
      }

      await this.createViaWizardRun(config);
    } catch (error) {
      if (error instanceof SetupReviewOpened) {
        this.isDeploying = false;
        return;
      }
      console.error("StackKit deployment creation failed:", error);

      // Normalize the shared API error envelope for structured feedback.
      const parsed = parseApiError(error);
      const parsedDetails = createErrorDetails(parsed.details);
      const rawStatus =
        error && typeof error === "object" && "status" in error
          ? (error as { status?: unknown }).status
          : undefined;
      captureStackCreationEvent(
        "homelab:stack_create_failed",
        stackCreationAnalyticsInput(config, {
          errorStatus: parsed.status,
          requestId: parsedDetails.requestId,
          reasonCode: parsedDetails.reasonCode,
          errorCode:
            parsedDetails.errorCode ??
            (parsed.isAuthError
              ? "auth_error"
              : parsed.isForbidden
                ? "forbidden"
                : parsed.isValidationError
                  ? "validation_error"
                  : undefined),
          retryable: parsedDetails.retryable,
          conflict: parsed.status === 409 || rawStatus === 409,
        }),
      );

      // Log detailed error info for debugging
      console.error("Parsed stack creation failure:", {
        status: parsed.status,
        code: parsedDetails.errorCode,
        reasonCode: parsedDetails.reasonCode,
        requestId: parsedDetails.requestId,
        isAuthError: parsed.isAuthError,
        isForbidden: parsed.isForbidden,
        isValidationError: parsed.isValidationError,
      });

      if (parsed.isAuthError) {
        // The session needs renewal: renew in place and create again. The
        // in-memory wizard config stays; nothing was created yet.
        this.isDeploying = false;
        const outcome = await authHandler.handleUnauthorized(
          async () => {
            await this.handleCreate(config);
          },
          undefined,
          error,
          { allowAutoRedirect: false },
        );
        if (outcome === "reauth_required") {
          this.sessionRenewalRequired = true;
          void this.revealCreateError();
        }
        return; // Don't show error UI, auth handler manages the flow
      }

      const failure = classifyCreateFailure({
        error,
        parsed,
        isAuthenticated: authStore.isAuthenticated,
        attemptedStackName,
      });

      if (failure.forgetAttempt) {
        forgetCreationAttempt(
          this.options.getProcess(),
          this.options.getAttemptTarget(),
        );
      }
      if (failure.showLoginHint) {
        this.showLoginHint = true;
      }
      if (failure.conflictStackId !== undefined) {
        this.conflictStackId = failure.conflictStackId;
      }
      if (failure.conflictStackName !== undefined) {
        this.conflictStackName = failure.conflictStackName;
      }
      this.showCreateError(failure);
      if (failure.changeUnfinished) {
        this.changeUnfinished = true;
      }

      this.deployErrorHandover = buildCreateErrorHandover(
        parsed,
        attemptedStackName,
        {
          deployError: this.deployError,
          deployErrorMessage: this.deployErrorMessage,
          deployErrorTechnical: this.deployErrorTechnical,
          showLoginHint: this.showLoginHint,
          conflictStackId: this.conflictStackId,
          conflictStackName: this.conflictStackName,
        },
      );
      this.isDeploying = false;
      void this.revealCreateError();
    }
  };
}

export function createCreationSubmitController(
  options: CreationSubmitControllerOptions,
): CreationSubmitController {
  return new CreationSubmitController(options);
}
