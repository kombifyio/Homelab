import {
  creationPath,
  creationReadPath,
  recheckPageAccount,
} from "#lib/auth/account-change.svelte.js";
import { fetchApi } from "../client";
import type { CanonicalService } from "./canonical";
import type { ManagedServiceActionResponse } from "./managed";
import type {
  AdoptionDraft,
  ApplicationAdoptionConsent,
  ApplicationAdoptionConsentState,
  ApplicationAdoptionPlan,
  ApplicationAdoptionWithdrawal,
  OwnApplicationExecuteAction,
  OwnApplicationJob,
  OwnApplicationOperationRequest,
  OwnApplicationProfile,
  ServiceEnrichment,
  StackItPlanOverrides,
} from "./stack-it";

export async function startOwnApplicationOperation(
  service: CanonicalService,
  request: OwnApplicationOperationRequest,
  key: string,
) {
  const response = await fetchApi<ManagedServiceActionResponse>(
    `/api/v1/services/${encodeURIComponent(service.id)}/own-application/operations`,
    {
      method: "POST",
      headers: { "Idempotency-Key": key },
      body: JSON.stringify({
        ...request,
        expected_inventory_revision: service.inventory_revision,
      }),
    },
  );
  return response.data;
}

export async function readOwnApplicationOperation(
  serviceId: string,
  jobId: string,
) {
  const response = await fetchApi<OwnApplicationJob>(
    `/api/v1/services/${encodeURIComponent(serviceId)}/own-application/operations/${encodeURIComponent(jobId)}`,
  );
  return response.data;
}

export async function executeOwnApplicationOperation(
  service: CanonicalService,
  reviewJobId: string,
  action: OwnApplicationExecuteAction,
  reviewDigest: string,
  key: string,
) {
  const response = await fetchApi<ManagedServiceActionResponse>(
    `/api/v1/services/${encodeURIComponent(service.id)}/own-application/operations/${encodeURIComponent(reviewJobId)}/execute`,
    {
      method: "POST",
      headers: { "Idempotency-Key": key },
      body: JSON.stringify({
        action,
        review_digest: reviewDigest,
        owner_approved: true,
        expected_inventory_revision: service.inventory_revision,
      }),
    },
  );
  return response.data;
}

/** Replaces the profile of an own application; an empty one removes it. */
export async function setOwnApplicationProfile(
  serviceId: string,
  profile: OwnApplicationProfile,
) {
  const response = await fetchApi<{ service_id: string; name: string }>(
    `/api/v1/services/${encodeURIComponent(serviceId)}/own-application/profile`,
    { method: "PUT", body: JSON.stringify({ profile }) },
  );
  return response.data;
}

export async function prepareApplicationAdoption(
  service: CanonicalService,
  key: string,
  ...[mode, settings]:
    ["adopt_in_place", string] | ["stack_it", StackItPlanOverrides | undefined]
) {
  const payload: Record<string, unknown> = {
    mode,
    expected_inventory_revision: service.inventory_revision,
  };
  if (mode === "adopt_in_place") payload.draft_digest = settings;
  const overrides = typeof settings === "string" ? undefined : settings;
  if (mode === "stack_it" && overrides) {
    if (overrides.own_application_name?.trim()) {
      payload.own_application_name = overrides.own_application_name.trim();
    }
    if (overrides.http_port !== undefined) {
      payload.http_port = overrides.http_port;
    }
    if (overrides.no_outbound) {
      payload.no_outbound = true;
    }
    if (overrides.memory_mib !== undefined) {
      payload.memory_mib = overrides.memory_mib;
    }
    if (overrides.cpus !== undefined) {
      payload.cpus = overrides.cpus;
    }
    if (overrides.adopt_compose_project) {
      payload.adopt_compose_project = true;
    }
    if (overrides.http_service?.trim()) {
      payload.http_service = overrides.http_service.trim();
    }
    if (overrides.security_observability) {
      payload.security_observability = true;
    }
    if (overrides.monitoring_integration) {
      payload.monitoring_integration = true;
    }
  }
  await recheckPageAccount("decision");
  const response = await fetchApi<ManagedServiceActionResponse>(
    creationPath(
      `/api/v1/services/${encodeURIComponent(service.id)}/adoption-plans`,
    ),
    {
      method: "POST",
      once: true,
      headers: { "Idempotency-Key": key },
      body: JSON.stringify(payload),
    },
  );
  return response.data;
}

export async function getServiceEnrichment(
  serviceId: string,
): Promise<ServiceEnrichment> {
  const response = await fetchApi<ServiceEnrichment>(
    `/api/v1/services/${encodeURIComponent(serviceId)}/enrichment`,
  );
  return response.data;
}
/** What the server inventory already proves; asks the server for nothing. */
export async function readAdoptionDraft(serviceId: string) {
  const response = await fetchApi<AdoptionDraft>(
    await creationReadPath(
      `/api/v1/services/${encodeURIComponent(serviceId)}/adoption-draft`,
    ),
  );
  return response.data;
}
export async function readApplicationAdoption(
  serviceId: string,
  planId: string,
) {
  const response = await fetchApi<ApplicationAdoptionPlan>(
    await creationReadPath(
      `/api/v1/services/${encodeURIComponent(serviceId)}/adoption-plans/${encodeURIComponent(planId)}`,
    ),
  );
  return response.data;
}
export async function executeApplicationAdoption(
  service: CanonicalService,
  plan: ApplicationAdoptionPlan,
  key: string,
  decisions?: Record<string, string>,
) {
  await recheckPageAccount("decision");
  const response = await fetchApi<ManagedServiceActionResponse>(
    creationPath(
      `/api/v1/services/${encodeURIComponent(service.id)}/adoption-plans/${encodeURIComponent(plan.plan_id)}/execute`,
    ),
    {
      method: "POST",
      once: true,
      headers: { "Idempotency-Key": key },
      body: JSON.stringify({
        mode: plan.mode ?? "adopt_in_place",
        plan_digest:
          plan.mode === "stack_it"
            ? plan.stack_plan?.planDigest
            : plan.assessment?.planDigest,
        draft_digest: plan.draft?.digest,
        consent_digest: plan.consent?.digest,
        decisions,
        expected_inventory_revision: service.inventory_revision,
        owner_approved: true,
      }),
    },
  );
  return response.data;
}
/** Takes an approval back; confirmed only while the server got nothing. */
export async function withdrawApplicationAdoption(
  serviceId: string,
  planId: string,
) {
  const response = await fetchApi<ApplicationAdoptionWithdrawal>(
    creationPath(
      `/api/v1/services/${encodeURIComponent(serviceId)}/adoption-plans/${encodeURIComponent(planId)}/withdraw`,
      true,
    ),
    { method: "POST" },
  );
  return response.data;
}
export async function readAdoptionConsent(
  serviceId: string,
  signal?: AbortSignal,
) {
  const response = await fetchApi<ApplicationAdoptionConsentState>(
    await creationReadPath(
      `/api/v1/services/${encodeURIComponent(serviceId)}/adoption-consent`,
    ),
    // A signal of its own replaces the time limit of fetchApi.
    signal && {
      signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]),
    },
  );
  signal?.throwIfAborted();
  await recheckPageAccount();
  signal?.throwIfAborted();
  return response.data;
}
/** Approves exactly the offered document; the server is asked for nothing. */
export async function approveAdoptionConsent(
  serviceId: string,
  offered: ApplicationAdoptionConsent,
) {
  await recheckPageAccount("decision");
  const response = await fetchApi<ApplicationAdoptionConsentState>(
    creationPath(
      `/api/v1/services/${encodeURIComponent(serviceId)}/adoption-consent`,
    ),
    {
      method: "POST",
      once: true,
      body: JSON.stringify({
        consent_digest: offered.digest,
        approve_by: offered.approve_by,
      }),
    },
  );
  return response.data;
}
/** Takes rights back at once; `keep` is what kombify may still do. */
export async function narrowAdoptionConsent(serviceId: string, keep: string[]) {
  const response = await fetchApi<ApplicationAdoptionConsentState>(
    creationPath(
      `/api/v1/services/${encodeURIComponent(serviceId)}/adoption-consent/narrow`,
      true,
    ),
    { method: "POST", body: JSON.stringify({ rights: keep }) },
  );
  return response.data;
}
export async function releaseApplicationAdoption(
  service: CanonicalService,
  key: string,
) {
  const expectedAdoptionId = service.adoption?.adoption_id?.trim() ?? "";
  if (!expectedAdoptionId) {
    throw new Error("Missing expected adoption identity");
  }
  await recheckPageAccount("decision");
  const response = await fetchApi<ManagedServiceActionResponse>(
    creationPath(`/api/v1/services/${encodeURIComponent(service.id)}/release`),
    {
      method: "POST",
      once: true,
      headers: { "Idempotency-Key": key },
      body: JSON.stringify({
        expected_inventory_revision: service.inventory_revision,
        expected_adoption_id: expectedAdoptionId,
        owner_approved: true,
      }),
    },
  );
  return response.data;
}

/** Restore or remove the original container a Stack it kept. */
export async function resolveStackedOriginal(
  service: CanonicalService,
  mode: "restore_original" | "release_original",
  key: string,
) {
  await recheckPageAccount("decision");
  const response = await fetchApi<ManagedServiceActionResponse>(
    creationPath(
      `/api/v1/services/${encodeURIComponent(service.id)}/stack-it/original`,
    ),
    {
      method: "POST",
      once: true,
      headers: { "Idempotency-Key": key },
      body: JSON.stringify({
        mode,
        expected_inventory_revision: service.inventory_revision,
        owner_approved: true,
      }),
    },
  );
  return response.data;
}
