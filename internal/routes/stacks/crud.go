// Package stacks provides CRUD handlers for stack management.
package stacks

import (
	"github.com/kombifyio/homelab/internal/routes/auth"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

func RegisterCRUDRuntimeRoutes(r *httpx.Router, runtime auth.RuntimeStore, orch *orchestrator.Orchestrator, mode config.DeploymentMode, featureChecker managedRuntimeFeatureChecker, managedLeases jobs.ManagedLeaseManager, notificationOutbox productnotifications.ProductEventEnqueuer) {
	stores := currentControlPlaneStores()
	h := crudRouteHandlers{
		authRuntime:        runtime,
		orch:               orch,
		deploymentMode:     mode,
		stackStore:         stores.Stacks,
		homelabStore:       stores.Homelabs,
		jobStore:           stores.Jobs,
		walletStore:        stores.Wallet,
		activityStore:      stores.Activity,
		serverStore:        stores.Servers,
		serviceStore:       stores.Services,
		routingStore:       stores.Routing,
		runtimeFeatures:    featureChecker,
		managedLeases:      managedLeases,
		notificationOutbox: notificationOutbox,
		kombifyWallet:      currentKombifyWallet(),
	}

	// GET /api/v1/stacks - List stacks owned by the authenticated user.
	r.GET("/api/v1/stacks", h.listStacks)

	// GET /api/v1/homelab - Resolve the caller's homelab umbrella (ADR-0036)
	// with its kit deployments.
	r.GET("/api/v1/homelab", h.getHomelab)

	// PATCH /api/v1/homelab - Rename the caller's homelab. The generated
	// starting name is a placeholder, not a product name.
	r.PATCH("/api/v1/homelab", h.renameHomelab)

	// POST /api/v1/homelab/kit-deployments/{id}/identity-join - Join one kit
	// deployment of the homelab to the homelab's identity Authority (P2).
	r.POST("/api/v1/homelab/kit-deployments/{id}/identity-join", h.startHomelabIdentityJoin)

	// The homelab name is the Stack Identity name: these routes read and write
	// the same homelab row, and /sync applies one kombify Cloud sync step
	// (STACKKITS-PRODUCT-BOUNDARY-STANDARD.md §10.8).
	r.GET("/api/v1/auth/stack-identity", h.getStackIdentity)
	r.PUT("/api/v1/auth/stack-identity", h.updateStackIdentity)
	r.PUT("/api/v1/auth/stack-identity/conditional", h.updateStackIdentityConditional)
	r.POST("/api/v1/auth/stack-identity/sync", h.syncStackIdentity)

	// GET /api/v1/stacks/{id} - Read one stack owned by the authenticated user.
	r.GET("/api/v1/stacks/{id}", h.getStack)

	// POST /api/v1/stacks - Create a stack and immediately start the Unifier/provision job.
	// IMPORTANT: This endpoint stores the raw user config even if it is invalid.
	// Validation and mapping happen asynchronously in the job (shown on /stacks/creating).
	r.POST("/api/v1/stacks", h.createStack)

	// GET /api/v1/stacks/{id}/owner-spec - StackKit bootstrap-only owner/recovery handoff.
	r.GET("/api/v1/stacks/{id}/owner-spec", h.ownerSpec)

	// POST /api/v1/stacks/{id}/provision - Start provisioning a stack
	r.POST("/api/v1/stacks/{id}/provision", h.provisionStack)

	// POST /api/v1/stacks/{id}/deploy - Rollout Homelab (final unify + IaC + tofu apply)
	r.POST("/api/v1/stacks/{id}/deploy", h.deployStack)

	// POST /api/v1/stacks/{id}/jobs/{jobId}/withdraw-first-setup - The owner
	// takes the approval of a first setup back before anything reached the server.
	r.POST("/api/v1/stacks/{id}/jobs/{jobId}/withdraw-first-setup", h.withdrawFirstSetup)

	// POST /api/v1/stacks/{id}/saved-setup/confirm - The owner confirms the
	// setup a rollback kept, so that rollouts apply it again.
	r.POST("/api/v1/stacks/{id}/saved-setup/confirm", h.confirmSavedSetup)

	// POST /api/v1/stacks/{id}/stackkit/operations - Dispatch one closed,
	// typed StackKits lifecycle operation to an enrolled mTLS agent.
	r.POST("/api/v1/stacks/{id}/stackkit/operations", h.startStackKitLifecycle)
	h.registerWorkloadRelocationRoutes(r)

	// POST /internal/mcp/server-destination-evidence - The Gateway's read of
	// which SSH destinations the person entered themselves (platform-pjs4av).
	r.POST(serverDestinationEvidencePath, h.serverDestinationEvidence)

	// POST /api/v1/stacks/{id}/resume-enrollment - Resume one overdue
	// provider, Guard, or enrollment wait on its already-created exact managed VM.
	r.POST("/api/v1/stacks/{id}/resume-enrollment", h.resumeStackEnrollment)

	// POST /api/v1/stacks/{id}/retry-rollout - Retry only the failed rollout
	// on its exact already-active managed runtime target.
	r.POST("/api/v1/stacks/{id}/retry-rollout", h.retryStackRollout)

	// POST /api/v1/stacks/{id}/repair - Repair one degraded component of a
	// completed rollout on the stack's existing server.
	r.POST("/api/v1/stacks/{id}/repair", h.repairStackComponent)

	// POST /api/v1/stacks/{id}/jobs/{jobId}/abandon - Retire one rollout that
	// is still marked running but has stopped reporting, so the stack becomes
	// retryable again instead of holding its execution claim forever.
	r.POST("/api/v1/stacks/{id}/jobs/{jobId}/abandon", h.abandonStaleStackJob)

	// Revisioned desired routing for an exact stack/server target. Managed
	// targets additionally bind the exact provider lease.
	r.GET("/api/v1/stacks/{id}/routing", h.getStackRouting)
	r.PUT("/api/v1/stacks/{id}/routing", h.putStackRouting)
	r.DELETE("/api/v1/stacks/{id}/routing/additional-domains/{domain}", h.deleteStackRoutingAdditionalDomain)
	r.GET("/api/v1/stacks/{id}/routing/targets", h.listStackRoutingTargets)

	// POST /api/v1/stacks/{id}/destroy - Destroy a stack
	r.POST("/api/v1/stacks/{id}/destroy", h.destroyStack)

	// POST /api/internal/stacks/domain-attach - Attach a managed/purchased domain to the
	// caller's stack (kombify-Cloud handover). Service-JWT authenticated (NOT user auth);
	// delegates an exact stack/server/lease tuple to revisioned routing desired state.
	r.POST("/api/internal/stacks/domain-attach", h.attachDomainToStack)
	// POST /api/internal/stacks/domain-detach - Detach a lapsed, deleted or
	// disconnected additional custom domain from stack_routing_desired (platform-xm4nlw).
	r.POST("/api/internal/stacks/domain-detach", h.detachDomainFromStack)

	// GET /api/internal/stacks/domain-target - the owner's home for one domain, with
	// the exact tuple domain-attach requires and its address (service-JWT auth).
	r.GET("/api/internal/stacks/domain-target", h.stackDomainTarget)

	// GET /api/v1/jobs/stats - Get job queue statistics
	r.GET("/api/v1/jobs/stats", h.jobStats)
}
