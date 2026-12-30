package stacks

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	commonedgeauth "github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/edgeauth/edgeauthtest"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/specv2"
)

func TestRequireStackAuthRejectsMissingIdentity(t *testing.T) {
	rec := httptest.NewRecorder()
	e := &httpx.Event{
		Request:  httptest.NewRequest("GET", "/api/v1/stacks", nil),
		Response: rec,
	}

	got, err := requireStackAuth(e)
	if err == nil {
		t.Fatal("requireStackAuth must return an error once it has written the refusal")
	}
	if got != "" {
		t.Fatalf("requireStackAuth returned %q, want empty user ID", got)
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("requireStackAuth status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}

type wizardRunFeatureMap map[string]bool

func (m wizardRunFeatureMap) IsEnabled(_ context.Context, key, _ string) (bool, error) {
	return m[key], nil
}

type unreadableFeatures struct{}

func (unreadableFeatures) IsEnabled(context.Context, string, string) (bool, error) {
	return false, errors.New("flag store away")
}

// A refusal of the receipt path stops the operation: the route starts what
// admitStackKitDecisionReceipt returns no error for.
func TestDecisionReceiptRefusalStartsNothing(t *testing.T) {
	signed := wizardRunFeatureMap{stackKitDecisionReceiptFeature: true}
	activate := jobs.StackKitLifecycleBackupRestoreActivate
	for name, tc := range map[string]struct {
		features managedRuntimeFeatureChecker
		input    jobs.StackKitLifecycleRequest
		status   int
		reason   string
	}{
		"the flag cannot be read": {unreadableFeatures{}, jobs.StackKitLifecycleRequest{Operation: activate, OwnerID: "owner"}, http.StatusServiceUnavailable, "stackkit_decision_flag_unavailable"},
		"a dry run":               {signed, jobs.StackKitLifecycleRequest{Operation: jobs.StackKitLifecycleAdvancedChangeSet, OwnerID: "owner", DryRun: true}, http.StatusBadRequest, ""},
		"an unknown principal":    {signed, jobs.StackKitLifecycleRequest{Operation: activate}, http.StatusForbidden, "stackkit_decision_principal_unknown"},
		"signed":                  {signed, jobs.StackKitLifecycleRequest{Operation: activate, OwnerID: "owner"}, 0, ""},
		"without the flag":        {wizardRunFeatureMap{}, jobs.StackKitLifecycleRequest{Operation: activate, OwnerID: "owner"}, 0, ""},
		"another operation":       {unreadableFeatures{}, jobs.StackKitLifecycleRequest{Operation: jobs.StackKitLifecycleBackupRun, OwnerID: "owner"}, 0, ""},
	} {
		recorder := httptest.NewRecorder()
		event := &httpx.Event{Request: httptest.NewRequest(http.MethodPost, "/", nil), Response: recorder}
		err := (crudRouteHandlers{runtimeFeatures: tc.features}).admitStackKitDecisionReceipt(event, &tc.input)
		if (err != nil) != (tc.status != 0) || tc.status != 0 && (recorder.Code != tc.status || !strings.Contains(recorder.Body.String(), tc.reason)) {
			t.Errorf("%s: %v, %d %s", name, err, recorder.Code, recorder.Body)
		}
	}
}

// Regression (kombify-StackKits-8l2z): resuming a managed wizard run must
// enforce offering-tier entitlement and server hardware fit against the
// persisted stack even when Managed is omitted or attempts to downgrade tier.
func TestWizardRunResumeEnforcesPersistedManagedEntitlement(t *testing.T) {
	t.Setenv("HOMELAB_ENV", "production")
	t.Setenv("HOMELAB_ALLOW_LOCAL_SIMULATION_GATE", "")
	t.Setenv("HOMELAB_ALLOW_LOCAL_MANAGED_RUNTIME_E2E", "")

	cloudSeed := func() map[string]any {
		seed := wizardRunTestSeed(specv2.KitSlugCloud)
		seed["routes"] = map[string]any{
			"photos": map[string]any{"exposure": "private", "serviceRef": "photos"},
		}
		return seed
	}

	newSaaSHandlers := func(store *controlplane.MemoryStore, features managedRuntimeFeatureChecker) wizardRunHandlers {
		h := newWizardRunTestHandlers(store, &wizardRunFakeValidator{})
		h.crud.deploymentMode = config.ModeSaaS
		h.cfg.DeploymentMode = config.ModeSaaS
		h.crud.runtimeFeatures = features
		h.cfg.Features = features
		h.cfg.Seeds = wizardRunFakeSeeds{seeds: map[string]map[string]any{
			specv2.KitSlugCloud: cloudSeed(),
		}}
		return h
	}

	baseIntent := func() specv2.WizardIntent {
		return specv2.WizardIntent{
			Schema:  specv2.WizardIntentSchema,
			RunKind: specv2.RunKindFirstRun,
			Name:    "my-homelab",
			Goals:   []string{"photos"},
			Server:  specv2.ServerIntent{Transport: specv2.TransportKombifyCloud, Roles: []string{"controller", "worker"}},
			KitAssignment: specv2.KitAssignment{
				Mode:    specv2.KitAssignmentFound,
				KitSlug: specv2.KitSlugCloud,
			},
		}
	}

	t.Run("omitted managed on persisted premium stack without AYN returns 403", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		features := wizardRunFeatureMap{
			monthlyruntime.FeatureHomelabManagedRuntime:         true,
			monthlyruntime.FeatureHomelabManagedRuntimeCloudKit: true,
			"server_hardware_fit":                               true,
		}
		h := newSaaSHandlers(store, features)
		key := "resume-premium-no-managed"
		stackID := deterministicStackID("tenant-1", "auth0|user-1", key)
		wizardRunSeedV2Stack(t, store, stackID, "auth0|user-1", map[string]any{
			"options": map[string]any{
				"provider_id":         "ionos",
				"runtime_offering_id": "monthly-runtime-premium",
			},
			"server_provisioning_mode": specv2.TransportKombifyCloud,
		})

		event, rec := wizardRunTestEvent(t, wizardRunRequest{Intent: baseIntent()}, key)
		_ = h.createWizardRun(event)
		_, details := decodeWizardRunError(t, rec)
		if rec.Code != http.StatusForbidden || details["reason_code"] != monthlyruntime.EntitlementReasonOfferingTierRequired {
			t.Fatalf("status=%d details=%v, want 403 %s", rec.Code, details, monthlyruntime.EntitlementReasonOfferingTierRequired)
		}
	})

	t.Run("conflicting managed offering or provider on resume returns 409", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		features := wizardRunFeatureMap{
			monthlyruntime.FeatureHomelabManagedRuntime:         true,
			monthlyruntime.FeatureHomelabManagedRuntimeCloudKit: true,
			"server_hardware_fit":                               true,
		}
		h := newSaaSHandlers(store, features)
		key := "resume-premium-downgrade"
		stackID := deterministicStackID("tenant-1", "auth0|user-1", key)
		wizardRunSeedV2Stack(t, store, stackID, "auth0|user-1", map[string]any{
			"provider_id":              "ionos",
			"runtime_offering_id":      "monthly-runtime-premium",
			"server_provisioning_mode": specv2.TransportKombifyCloud,
		})

		for _, managed := range []*wizardRunManagedParams{
			{ProviderID: "ionos", RuntimeOfferingID: "monthly-runtime-standard"},
			{ProviderID: "centron", RuntimeOfferingID: "monthly-runtime-premium"},
		} {
			event, rec := wizardRunTestEvent(t, wizardRunRequest{Intent: baseIntent(), Managed: managed}, key)
			event.Request = event.Request.WithContext(middleware.WithSignedEntitlements(
				event.Request.Context(),
				monthlyruntime.EntitlementKeyAllYouNeedCredits,
			))
			_ = h.createWizardRun(event)
			_, details := decodeWizardRunError(t, rec)
			if rec.Code != http.StatusConflict || details["reason_code"] != "wizard_resume_managed_conflict" {
				t.Fatalf("managed=%+v: status=%d details=%v, want 409 wizard_resume_managed_conflict", managed, rec.Code, details)
			}
		}
	})

	t.Run("omitted managed on persisted standard stack enforces EvaluateServerFit", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		features := wizardRunFeatureMap{
			monthlyruntime.FeatureHomelabManagedRuntime:         true,
			monthlyruntime.FeatureHomelabManagedRuntimeCloudKit: true,
			"server_hardware_fit":                               true,
			"ionos_standard_photo_memory":                       false,
		}
		h := newSaaSHandlers(store, features)
		key := "resume-standard-fit-check"
		stackID := deterministicStackID("tenant-1", "auth0|user-1", key)
		wizardRunSeedV2Stack(t, store, stackID, "auth0|user-1", map[string]any{
			"options": map[string]any{
				"provider_id":         "ionos",
				"runtime_offering_id": "monthly-runtime-standard",
			},
			"server_provisioning_mode": specv2.TransportKombifyCloud,
		})

		intent := baseIntent()
		intent.Goals = []string{"files", "photos", "media"}
		event, rec := wizardRunTestEvent(t, wizardRunRequest{Intent: intent}, key)
		_ = h.createWizardRun(event)
		_, details := decodeWizardRunError(t, rec)
		if rec.Code != http.StatusConflict || details["reason_code"] != "server_hardware_incompatible" {
			t.Fatalf("status=%d details=%v, want 409 server_hardware_incompatible", rec.Code, details)
		}
	})

	t.Run("disabled managed runtime entitlement on resume returns 403", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		features := wizardRunFeatureMap{
			monthlyruntime.FeatureHomelabManagedRuntime:         false,
			monthlyruntime.FeatureHomelabManagedRuntimeCloudKit: true,
			"server_hardware_fit":                               true,
		}
		h := newSaaSHandlers(store, features)
		key := "resume-ionos-entitlement-revoked"
		stackID := deterministicStackID("tenant-1", "auth0|user-1", key)
		wizardRunSeedV2Stack(t, store, stackID, "auth0|user-1", map[string]any{
			"provider_id":              "ionos",
			"runtime_offering_id":      "monthly-runtime-standard",
			"server_provisioning_mode": specv2.TransportKombifyCloud,
		})

		event, rec := wizardRunTestEvent(t, wizardRunRequest{Intent: baseIntent()}, key)
		_ = h.createWizardRun(event)
		_, details := decodeWizardRunError(t, rec)
		if rec.Code != http.StatusForbidden || details["reason_code"] != monthlyruntime.EntitlementReasonFeatureDisabled {
			t.Fatalf("status=%d details=%v, want 403 %s", rec.Code, details, monthlyruntime.EntitlementReasonFeatureDisabled)
		}
		if details["refusal_class"] != monthlyruntime.EntitlementRefusalClassEntitlement {
			t.Fatalf("refusal_class=%v, want %s", details["refusal_class"], monthlyruntime.EntitlementRefusalClassEntitlement)
		}
	})

	t.Run("omitted managed on persisted premium stack with AYN passes tier and fit gates", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		features := wizardRunFeatureMap{
			monthlyruntime.FeatureHomelabManagedRuntime:         true,
			monthlyruntime.FeatureHomelabManagedRuntimeCloudKit: true,
			"server_hardware_fit":                               true,
		}
		h := newSaaSHandlers(store, features)
		key := "resume-premium-entitled"
		stackID := deterministicStackID("tenant-1", "auth0|user-1", key)
		wizardRunSeedV2Stack(t, store, stackID, "auth0|user-1", map[string]any{
			"provider_id":              "ionos",
			"runtime_offering_id":      "monthly-runtime-premium",
			"server_provisioning_mode": specv2.TransportKombifyCloud,
		})

		event, rec := wizardRunTestEvent(t, wizardRunRequest{Intent: baseIntent()}, key)
		event.Request = event.Request.WithContext(middleware.WithSignedEntitlements(
			event.Request.Context(),
			monthlyruntime.EntitlementKeyAllYouNeedCredits,
		))
		_ = h.createWizardRun(event)
		// Passes 400/403/409 entitlement & fit checks and proceeds to persistence/managed admission (503 since managedLeases is nil in test fixture).
		if rec.Code == http.StatusBadRequest || rec.Code == http.StatusForbidden || rec.Code == http.StatusConflict {
			t.Fatalf("entitled resume was unexpectedly refused: status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
}

// A legacy stack keeps public administration without the owner opt-in. How it
// is reached from now on is the owner's decision alone: an agent is refused
// with the notice it can show, narrowing needs the owner's own request and
// keeping remote reach needs a fresh second factor.
func TestPrivilegedRouteDecisionIsTheOwnersAlone(t *testing.T) {
	committed := map[string]any{
		"name": "legacy",
		"access": map[string]any{
			"cloud-public-admin": map[string]any{
				"exposure": "public", "privilege": "admin", "authentication": "human+device",
				"enrolledDeviceRequired": true, "ownerStepUpRequired": true,
			},
			"cloud-public-identity": map[string]any{"exposure": "public", "privilege": "sign-in", "authentication": "human", "ownerRemoteOptIn": true},
		},
		"routes": map[string]any{
			"cloud-hub-public": map[string]any{"accessPolicyRef": "cloud-public-admin", "host": "base.example.test"},
		},
	}
	if refs := specv2.LegacyPrivilegedPolicies(committed); len(refs) != 1 || refs[0] != "cloud-public-admin" {
		t.Fatalf("legacy policies = %v", refs)
	}
	settle := func(choice string) map[string]any {
		t.Helper()
		candidate, notices, err := specv2.SettlePrivilegedRoutes(committed, map[string]string{"cloud-public-admin": choice})
		if err != nil || len(notices) != 1 || notices[0].Routes[0].Host != "base.example.test" ||
			notices[0].EndsOutsideReach != (choice == specv2.PrivilegedRouteLocalOnly) {
			t.Fatalf("settle %s: notices=%+v err=%v", choice, notices, err)
		}
		return candidate
	}
	localOnly, keepRemote := settle(specv2.PrivilegedRouteLocalOnly), settle(specv2.PrivilegedRouteKeepRemote)
	cloud := map[string]any{"kit": map[string]any{"slug": "cloud-kit"}, "access": committed["access"], "routes": committed["routes"]}
	if _, _, err := specv2.SettlePrivilegedRoutes(cloud, map[string]string{"cloud-public-admin": specv2.PrivilegedRouteLocalOnly}); err == nil {
		t.Fatal("a Cloud Kit was offered local-only administration it cannot run")
	}
	renamed := map[string]any{"name": "renamed", "access": committed["access"], "routes": committed["routes"]}
	if choices, ok := specv2.IsPrivilegedRouteSettlement(committed, keepRemote); !ok || choices["cloud-public-admin"] != specv2.PrivilegedRouteKeepRemote {
		t.Fatalf("exact settlement not recognised: %v", choices)
	}
	settledAndRenamed := map[string]any{"name": "renamed", "access": keepRemote["access"], "routes": keepRemote["routes"]}
	if _, ok := specv2.IsPrivilegedRouteSettlement(committed, settledAndRenamed); ok {
		t.Fatal("a settlement with another change passed as a settlement")
	}
	// Outside such a legacy policy nothing is a decision: neither the opt-in the
	// kit writes nor a new administration route on a policy that has it.
	identityBase := map[string]any{"access": map[string]any{"identity": map[string]any{"exposure": "public", "privilege": "sign-in", "authentication": "human"}}}
	identityOptIn := map[string]any{"access": map[string]any{"identity": map[string]any{"exposure": "public", "privilege": "sign-in", "authentication": "human", "ownerRemoteOptIn": true}}}
	if choices := specv2.ClassifyPrivilegedRouteSettlement(identityBase, identityOptIn); len(choices) != 0 {
		t.Fatalf("the kit's own opt-in asked the owner: %v", choices)
	}
	newPublicRoute := map[string]any{"access": keepRemote["access"], "routes": map[string]any{
		"cloud-hub-public":   map[string]any{"accessPolicyRef": "cloud-public-admin", "host": "base.example.test"},
		"cloud-admin-second": map[string]any{"accessPolicyRef": "cloud-public-admin", "host": "admin2.example.test", "exposure": "public"},
	}}
	if choices := specv2.ClassifyPrivilegedRouteSettlement(keepRemote, newPublicRoute); len(choices) != 0 {
		t.Fatalf("a new administration route asked the owner: %v", choices)
	}
	// Opening administration the owner keeps local-only is a decision.
	if choices := specv2.ClassifyPrivilegedRouteSettlement(localOnly, keepRemote); choices["cloud-public-admin"] != specv2.PrivilegedRouteKeepRemote {
		t.Fatalf("opening local-only administration asked nobody: %v", choices)
	}
	normalizedLocalOnly := cloneTestSpec(localOnly)
	normalizedLocalOnly["access"].(map[string]any)["cloud-public-admin"].(map[string]any)["ownerRemoteOptIn"] = false
	if _, ok := specv2.IsPrivilegedRouteSettlement(committed, normalizedLocalOnly); !ok {
		t.Fatal("a local-only settlement with the normalized opt-in false was not recognised")
	}
	person := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeUser}
	freshPerson := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeUser, ACR: middleware.ACRMultiFactor, AuthTime: time.Now().UTC()}
	agent := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeAgent, AgentID: "ainst-1"}
	for _, test := range []struct {
		name      string
		mode      config.DeploymentMode
		claims    *middleware.StepUpClaims
		candidate map[string]any
		reason    string
	}{
		{"unverified caller", config.ModeSaaS, nil, localOnly, reasonPrivilegedRoutePersonOnly},
		{"agent narrows", config.ModeSaaS, &agent, localOnly, reasonPrivilegedRoutePersonOnly},
		{"agent keeps remote", config.ModeSaaS, &agent, keepRemote, reasonPrivilegedRoutePersonOnly},
		{"owner narrows", config.ModeSaaS, &person, localOnly, ""},
		{"owner keeps remote without second factor", config.ModeSaaS, &person, keepRemote, reasonPrivilegedRouteStepUp},
		{"owner keeps remote with fresh second factor", config.ModeSaaS, &freshPerson, keepRemote, ""},
		{"agent changes nothing about access", config.ModeSaaS, &agent, renamed, ""},
		{"self-hosted owner narrows", config.ModeSelfHosted, nil, localOnly, ""},
		{"self-hosted cannot verify keeping remote", config.ModeSelfHosted, nil, keepRemote, reasonPrivilegedRouteStepUpUnavailable},
		{"agent carries the kit's own opt-in", config.ModeSaaS, &agent, identityOptIn, ""},
		{"agent settles a legacy policy with a new route", config.ModeSaaS, &agent, newPublicRoute, reasonPrivilegedRoutePersonOnly},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			if test.claims != nil {
				ctx = middleware.WithVerifiedStepUp(signedInContext(t), *test.claims)
			}
			if test.mode.IsSelfHosted() {
				ctx = authsession.WithClaims(ctx, &authsession.Claims{})
			}
			rec := httptest.NewRecorder()
			e := &httpx.Event{Request: httptest.NewRequest(http.MethodPost, "/api/v1/stacks/s/stackkit/lifecycle", nil).WithContext(ctx), Response: rec}
			err := (crudRouteHandlers{deploymentMode: test.mode}).admitPrivilegedRouteDecision(e, committed, test.candidate)
			if test.reason == "" {
				if err != nil {
					t.Fatalf("admitted decision refused: %v (%s)", err, rec.Body.String())
				}
				return
			}
			if err == nil || rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), test.reason) {
				t.Fatalf("refusal = %v status=%d body=%s, want %s", err, rec.Code, rec.Body.String(), test.reason)
			}
		})
	}
}

// signedInContext is the context of a request the Gateway signed for an Auth0
// sign-in, which only a person's own session gets.
func signedInContext(t *testing.T) context.Context {
	t.Helper()
	const secret = "0123456789abcdef0123456789abcdef" // #nosec G101 -- test fixture
	req := httptest.NewRequest(http.MethodPost, "/api/v1/stacks/s/retry-rollout", nil)
	req.Header.Set("X-Kombify-Edge-Auth", "auth0-jwt")
	req.Header.Set("X-Kombify-Edge-Service", "homelab")
	req.Header.Set("X-Kombify-Public-Prefix", "/v1/homelab")
	req.Header.Set("X-Forwarded-Host", "api.kombify.io")
	req.Header.Set("X-User-ID", "owner-1")
	req.Header.Set(commonedgeauth.HeaderRequestID, "req-privileged-route")
	req.Header.Set(commonedgeauth.HeaderOrgID, "tenant-1")
	req.Header.Set(commonedgeauth.HeaderPrincipalType, middleware.PrincipalTypeUser)
	edgeauthtest.Sign(t, req, edgeauthtest.Config{Version: commonedgeauth.EdgeSignatureVersionV9, Secret: secret, KeyID: "primary",
		At: time.Now(), Nonce: rand.Text(), SignedPath: req.URL.RequestURI()})
	e := &httpx.Event{Request: req, Response: httptest.NewRecorder()}
	edge := middleware.EdgeIdentityConfig{Mode: config.ModeSaaS, EdgeAuthSecret: secret}
	if err := middleware.EdgeIdentityMiddlewareWithConfig(edge)(e); err != nil {
		t.Fatalf("signed sign-in refused: %v", err)
	}
	if middleware.VerifiedEdgeEnvelopeFromContext(e.Request.Context()) == nil {
		t.Fatal("signed sign-in carries no verified envelope")
	}
	return e.Request.Context()
}

func cloneTestSpec(value map[string]any) map[string]any {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(err)
	}
	return out
}

func TestWizardInvitationRequiresScopedOwnerApproval(t *testing.T) {
	store := controlplane.NewMemoryStore()
	_, err := store.CreateHomelab(t.Context(), controlplane.CreateHomelabRequest{
		ID: "home", Name: "Household", TenantID: "tenant", OwnerSubjectID: "owner",
		Intent: map[string]any{"wizard": map[string]any{"household": map[string]any{
			"profile": "shared", "planned_people": []any{map[string]any{"client_ref": "alex", "email": "alex@example.test"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateStack(t.Context(), controlplane.CreateStackRequest{ID: "stack", HomelabID: "home", TenantID: "tenant", OwnerSubjectID: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, apps, receipt string
		want                int
		dispatch            bool
	}{
		{"missing", "", "", 400, false},
		{"empty", "[]", "", 400, false},
		{"null", "null", "", 400, false},
		{"duplicate", `["photos","photos"]`, "", 400, false},
		{"unsupported", `["files","ai"]`, "", 400, false},
		{"owner only", `["vault"]`, "", 400, false},
		{"unapproved", `["photos","files"]`, "", 400, false},
		{"inactive", `["photos","files"]`, "", 409, false},
		{"other person", `["photos","files"]`, "", 409, false},
		{"no confirmation", `["photos","files"]`, "null", 409, true},
		{"open", `["photos","files"]`, `"all"`, 409, true},
		{"different", `["photos","files"]`, `["files","media"]`, 409, true},
		{"exact", `["photos","files"]`, `["files","photos"]`, 201, true},
		{"agent through MCP", `["photos","files"]`, `["files","photos"]`, 403, false},
		{"signed agent", `["photos","files"]`, `["files","photos"]`, 403, false},
		{"on behalf of the owner", `["photos","files"]`, `["files","photos"]`, 403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newWizardRunTestHandlers(store, &wizardRunFakeValidator{})
			h.identitySnapshots = newIdentitySnapshotCoalescer()
			dispatched := false
			h.cfg.IdentityRuntime = orchestratorWizardIdentityRuntime{orch: identitySnapshotCommandRunner(func(_ context.Context, req orchestrator.StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error) {
				switch req.Operation {
				case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_STATUS:
					status := "active"
					if tc.name == "inactive" {
						status = "pending"
					}
					return &agentpb.StackKitResult{CommandResultJson: []byte(fmt.Sprintf(`{"data":{"status":%q}}`, status))}, nil
				case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_LIST:
					return &agentpb.StackKitResult{CommandResultJson: []byte(`{"data":{"users":[]}}`)}, nil
				case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_INVITE:
					dispatched = true
					if !req.OwnerApproved || !req.HouseholdAppsSet || !slices.Equal(req.HouseholdApps, []string{"photos", "files"}) {
						t.Error("dispatched without exact grants")
					}
					return &agentpb.StackKitResult{SensitiveResultJson: []byte(fmt.Sprintf(`{"data":{"username":"alex","email":"alex@example.test","apps":%s,"status":"pending","setupURL":"https://id.example.test/setup"}}`, tc.receipt))}, nil
				default:
					return nil, errors.New("unexpected operation")
				}
			})}
			body := map[string]any{"owner_approved": tc.name != "unapproved", "client_ref": "alex", "username": "alex", "email": "alex@example.test"}
			if tc.apps != "" {
				body["apps"] = json.RawMessage(tc.apps)
			}
			if tc.name == "other person" {
				body["email"] = "other@example.test"
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			event, rec := stackStoreRequestEvent("owner", "tenant")
			event.Request.SetPathValue("id", "stack")
			event.Request.Body = io.NopCloser(bytes.NewReader(raw))
			switch tc.name {
			case "agent through MCP":
				event.Request = event.Request.WithContext(preenrollment.MarkAgentCall(event.Request.Context()))
			case "signed agent":
				event.Request = event.Request.WithContext(middleware.WithVerifiedStepUp(event.Request.Context(), middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeAgent, AgentID: "agent-1"}))
			case "on behalf of the owner":
				event.Request = event.Request.WithContext(middleware.WithVerifiedStepUp(event.Request.Context(), middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeDelegatedUser, AgentID: "agent-1"}))
			}
			if err := h.createHouseholdInvitation(event); err != nil {
				t.Fatal(err)
			}
			if dispatched != tc.dispatch || rec.Code != tc.want {
				t.Fatalf("status %d, dispatched %t, want %d/%t", rec.Code, dispatched, tc.want, tc.dispatch)
			}
			if tc.want == 403 && (!strings.Contains(rec.Body.String(), householdInvitationPersonOnly) || !strings.Contains(rec.Body.String(), "/settings?tab=homelab")) {
				t.Fatalf("the refusal names no reason or no route for the person: %s", rec.Body.String())
			}
			if rec.Code != 201 && strings.Contains(rec.Body.String(), "https://id.example.test/setup") {
				t.Fatal("unconfirmed link disclosed")
			}
			if rec.Code == 201 {
				var reply struct {
					Data struct{ Invitation struct{ Apps []string } }
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || !slices.Equal(reply.Data.Invitation.Apps, []string{"files", "photos"}) {
					t.Fatal("missing confirmed scope")
				}
			}
		})
	}
}

// Every answer that carries the owner-spec access gives the bootstrap token to
// the person's own call; an agent reads that the rollout holds it.
func TestOwnerSpecBootstrapTokenIsAnsweredOnlyToThePerson(t *testing.T) {
	access := ownerSpecBootstrapAccess{Token: "bootstrap-token-value", Endpoint: ownerSpecEndpoint("stack-1"), ExpiresAt: time.Now().Add(time.Minute)}
	answers := map[string]func(*testing.T, *httpx.Event) error{
		"create": func(_ *testing.T, e *httpx.Event) error {
			return crudRouteHandlers{jobStore: controlplane.NewMemoryStore()}.dispatchCreateStack(e, createStackDispatch{tenantID: "tenant", stackID: "stack-1", name: "Home", ownerSpecAccess: access})
		},
		"deploy": func(_ *testing.T, e *httpx.Event) error { return deployAccepted(e, "job-1", access) },
		"resume and retry": func(_ *testing.T, e *httpx.Event) error {
			return writeRecoveryAccepted(e, recoveryAcceptedResponse{StackID: "stack-1", JobID: "job-1"}, access)
		},
		"wizard run": func(t *testing.T, e *httpx.Event) error {
			store := controlplane.NewMemoryStore()
			h := newWizardRunTestHandlers(store, &wizardRunFakeValidator{})
			run := &wizardRunState{tenantID: "tenant", ownerID: "owner", runID: "run-1", key: "key-1", requestHash: strings.Repeat("a", 64), effectiveKind: specv2.RunKindFirstRun, homelab: &controlplane.Homelab{ID: "home"}}
			run.request.Intent.Server.Transport = specv2.TransportKombifyCloud
			run.request.Intent.RunKind = specv2.RunKindFirstRun
			err := h.finishWizardFound(e, run, wizardFoundOutcome{stack: &persistedStack{Id: "stack-1", Name: "Home"}, name: "Home", projection: &specv2.Projection{}, ownerSpecAccess: access})
			// A replay answers from the ledger, so the token must not be in it.
			stored, readErr := store.GetWizardRunByKey(t.Context(), "tenant", "owner", run.key)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if raw, _ := json.Marshal(stored); strings.Contains(string(raw), access.Token) {
				t.Fatal("the run ledger stores the bootstrap token")
			}
			return err
		},
	}
	for caller, origin := range map[string]func(context.Context) context.Context{
		"person": func(ctx context.Context) context.Context { return ctx },
		"MCP":    preenrollment.MarkAgentCall,
		"signed agent": func(ctx context.Context) context.Context {
			return middleware.WithVerifiedStepUp(ctx, middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeAgent, AgentID: "agent-1"})
		},
	} {
		for name, answer := range answers {
			t.Run(name+"/"+caller, func(t *testing.T) {
				event, rec := stackStoreRequestEvent("owner", "tenant")
				event.Request = event.Request.WithContext(origin(event.Request.Context()))
				if err := answer(t, event); err != nil {
					t.Fatal(err)
				}
				body, person := rec.Body.String(), caller == "person"
				if rec.Code != http.StatusAccepted || strings.Contains(body, access.Token) != person || strings.Contains(body, `"guidance"`) == person {
					t.Fatalf("status %d: %s", rec.Code, body)
				}
			})
		}
	}
}

type identitySnapshotCommandRunner func(context.Context, orchestrator.StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error)

func (run identitySnapshotCommandRunner) RunStackKitIdentityCommand(ctx context.Context, request orchestrator.StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error) {
	return run(ctx, request)
}

// unfencedStackKitSender is a command channel without the execution fence or
// durable command records, like the mTLS gRPC server.
type unfencedStackKitSender struct{ sent int }

func (s *unfencedStackKitSender) SendStackKitCommand(context.Context, string, *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	s.sent++
	return nil, errors.New("unexpected send")
}

// fencedStackKitSender is a command channel with the execution fence and
// durable command reads, like the HTTPS Hub; it records sends.
type fencedStackKitSender struct{ unfencedStackKitSender }

func (s *fencedStackKitSender) EnforcesExecutionFence() bool { return true }

func (s *fencedStackKitSender) InspectStackKitCommandForTenant(context.Context, string, string) (agentcontrol.CommandInspection, error) {
	return agentcontrol.CommandInspection{}, errors.New("unexpected read")
}

func (s *fencedStackKitSender) WithdrawQueuedStackKitCommandForTenant(context.Context, string, string) (agentcontrol.CommandWithdrawal, error) {
	return agentcontrol.CommandWithdrawal{}, errors.New("unexpected withdrawal")
}

func (s *fencedStackKitSender) ListUnresolvedOutcomes(context.Context, string, string) ([]agentcontrol.UnresolvedOutcome, error) {
	return nil, errors.New("unexpected read")
}

// recoveryMemoryStore gives the memory store the recovery read of the
// Postgres store (the move with its payload).
type recoveryMemoryStore struct{ *controlplane.MemoryStore }

func (s recoveryMemoryStore) GetJobForRecovery(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error) {
	return s.GetJob(ctx, tenantID, jobID)
}

// seedUnwindRouteMove stores a native move of owner on source-stack.
func seedUnwindRouteMove(t *testing.T, store *controlplane.MemoryStore, id, tenant, owner, jobState string, outcome map[string]any) {
	t.Helper()
	request := map[string]any{"tenant_id": tenant, "owner_id": owner, "engine": "native", "use_case": "photos",
		"source": map[string]any{"stack_id": "source-stack", "agent_id": "source-agent", "node_ref": "node-src"}, "destination": map[string]any{"stack_id": "destination-stack", "agent_id": "destination-agent"}}
	payload := map[string]any{"tenant_id": tenant, "owner_id": owner, "agent_id": "source-agent", "workload_relocation": request,
		"execution_targets": []any{map[string]any{"stack_id": "source-stack", "agent_id": "source-agent"}, map[string]any{"stack_id": "destination-stack", "agent_id": "destination-agent"}}}
	result := map[string]any{}
	if outcome != nil {
		result["workload_relocation"] = outcome
	}
	if _, err := store.CreateJob(t.Context(), controlplane.UpsertJobRequest{ID: id, TenantID: tenant, StackID: "source-stack", Type: "workload_relocation",
		State: jobState, Payload: payload, Result: result}); err != nil {
		t.Fatal(err)
	}
}

// APPLICATION-MOVE-UNWIND.md section 10, route: the owner's unwind claims and
// enqueues exactly one attempt; every refusal answers its code and claims,
// creates and sends nothing.
func TestUnwindRouteAdmitsOnlyTheOwnersInterruptedMove(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	for _, stack := range []string{"source-stack", "destination-stack"} {
		if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: stack, TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: stack, Status: "running"}); err != nil {
			t.Fatal(err)
		}
	}
	interrupted := func(state string) map[string]any {
		return map[string]any{"state": state, "unwind_protocol": 1, "transport": "direct", "transferring_at": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)}
	}
	seedUnwindRouteMove(t, store, "move-ok", "tenant-1", "owner-1", "failed", interrupted("transferring"))
	seedUnwindRouteMove(t, store, "move-running", "tenant-1", "owner-1", "pending", nil)
	seedUnwindRouteMove(t, store, "move-completed", "tenant-1", "owner-1", "completed", interrupted("moved"))
	seedUnwindRouteMove(t, store, "move-exporting", "tenant-1", "owner-1", "failed", interrupted("exporting"))
	seedUnwindRouteMove(t, store, "move-predesign", "tenant-1", "owner-1", "failed", map[string]any{"state": "transferring"})
	seedUnwindRouteMove(t, store, "move-other-owner", "tenant-1", "owner-2", "failed", interrupted("transferring"))

	sender := &fencedStackKitSender{}
	orch := orchestrator.New(&orchestrator.Config{Workers: 1, WorkDir: t.TempDir(), StackStore: store, JobStore: recoveryMemoryStore{store}}, nil)
	t.Cleanup(orch.Stop)
	orch.ConfigureStackKitCommander(sender)
	h := crudRouteHandlers{orch: orch, stackStore: store, jobStore: store, serviceStore: store, serverStore: store}

	type answer struct {
		Data  map[string]any `json:"data"`
		Error struct {
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	call := func(h crudRouteHandlers, stack, move, body string, who *identity.Identity) (int, answer) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/stacks/"+stack+"/relocations/"+move+"/unwind", strings.NewReader(body))
		req.SetPathValue("id", stack)
		req.SetPathValue("jobId", move)
		if who != nil {
			req = req.WithContext(identity.NewContext(ctx, who))
		}
		rec := httptest.NewRecorder()
		_ = h.unwindWorkloadRelocation(&httpx.Event{Request: req, Response: rec})
		var got answer
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		return rec.Code, got
	}
	owner := &identity.Identity{UserID: "owner-1", OrgID: "tenant-1"}
	jobCount := func() int {
		listed, err := store.ListJobsByTenant(ctx, "tenant-1", 100)
		if err != nil {
			t.Fatal(err)
		}
		return len(listed)
	}
	before := jobCount()
	for _, tc := range []struct {
		name, stack, move, body string
		who                     *identity.Identity
		status                  int
		reason                  string
	}{
		{"no identity", "source-stack", "move-ok", "", nil, http.StatusUnauthorized, ""},
		{"another owner's move", "source-stack", "move-other-owner", "", owner, http.StatusNotFound, ""},
		{"another owner calling", "source-stack", "move-ok", "", &identity.Identity{UserID: "owner-2", OrgID: "tenant-1"}, http.StatusNotFound, ""},
		{"another tenant", "source-stack", "move-ok", "", &identity.Identity{UserID: "owner-1", OrgID: "tenant-2"}, http.StatusNotFound, ""},
		{"another stack", "destination-stack", "move-ok", "", owner, http.StatusNotFound, ""},
		{"no such move", "source-stack", "move-missing", "", owner, http.StatusNotFound, ""},
		{"a body", "source-stack", "move-ok", "{}", owner, http.StatusBadRequest, ""},
		{"move running", "source-stack", "move-running", "", owner, http.StatusConflict, "move_running"},
		{"move completed", "source-stack", "move-completed", "", owner, http.StatusConflict, "move_not_unwindable"},
		{"move exporting", "source-stack", "move-exporting", "", owner, http.StatusConflict, "move_not_unwindable"},
		{"move before the protocol", "source-stack", "move-predesign", "", owner, http.StatusConflict, "move_not_unwindable"},
	} {
		code, got := call(h, tc.stack, tc.move, tc.body, tc.who)
		if code != tc.status || (tc.reason != "" && got.Error.Details["reason_code"] != tc.reason) {
			t.Fatalf("%s: %d %+v, want %d %s", tc.name, code, got, tc.status, tc.reason)
		}
		if tc.reason == "move_not_unwindable" && got.Error.Details["detail"] == "" {
			t.Fatalf("%s: no detail: %+v", tc.name, got)
		}
	}
	if after := jobCount(); after != before || sender.sent != 0 {
		t.Fatalf("refusals created %d jobs and sent %d commands", after-before, sender.sent)
	}
	if move, _ := store.GetJob(ctx, "tenant-1", "move-ok"); move.Result["workload_relocation"].(map[string]any)["unwind"] != nil {
		t.Fatalf("a refusal wrote the move: %v", move.Result)
	}

	// The command channel without the fence refuses before the claim.
	unfenced := orchestrator.New(&orchestrator.Config{Workers: 1, WorkDir: t.TempDir(), StackStore: store, JobStore: recoveryMemoryStore{store}}, nil)
	t.Cleanup(unfenced.Stop)
	plain := &unfencedStackKitSender{}
	unfenced.ConfigureStackKitCommander(plain)
	code, got := call(crudRouteHandlers{orch: unfenced, stackStore: store, jobStore: store}, "source-stack", "move-ok", "", owner)
	if code != http.StatusServiceUnavailable || got.Error.Details["reason_code"] != jobs.NativeMoveCommandChannelReasonCode || jobCount() != before || plain.sent != 0 {
		t.Fatalf("unfenced channel: %d %+v, jobs %d", code, got, jobCount()-before)
	}
	// A store that cannot read the move with its payload cannot run the
	// attempt and refuses before the claim.
	noRecovery := orchestrator.New(&orchestrator.Config{Workers: 1, WorkDir: t.TempDir(), StackStore: store, JobStore: store}, nil)
	t.Cleanup(noRecovery.Stop)
	noRecovery.ConfigureStackKitCommander(&fencedStackKitSender{})
	if code, got = call(crudRouteHandlers{orch: noRecovery, stackStore: store, jobStore: store}, "source-stack", "move-ok", "", owner); code != http.StatusServiceUnavailable || jobCount() != before {
		t.Fatalf("store without the recovery read: %d %+v", code, got)
	}

	// A process that does not run unwind jobs (review of part 7, D3) refuses
	// before the claim.
	notOwning := orchestrator.New(&orchestrator.Config{Workers: 1, WorkDir: t.TempDir(), StackStore: store, JobStore: recoveryMemoryStore{store},
		JobTypeFilter: func(kind jobs.JobType) bool { return kind != jobs.JobTypeWorkloadRelocationUnwind }}, nil)
	t.Cleanup(notOwning.Stop)
	notOwning.ConfigureStackKitCommander(&fencedStackKitSender{})
	if code, got = call(crudRouteHandlers{orch: notOwning, stackStore: store, jobStore: store}, "source-stack", "move-ok", "", owner); code != http.StatusServiceUnavailable || jobCount() != before {
		t.Fatalf("a process without unwind jobs: %d %+v, jobs %d", code, got, jobCount()-before)
	}
	if move, _ := store.GetJob(ctx, "tenant-1", "move-ok"); move.Result["workload_relocation"].(map[string]any)["unwind"] != nil {
		t.Fatalf("a process without unwind jobs claimed: %v", move.Result)
	}

	// The owner's eligible move: 202, one pending attempt, then unwind_running.
	code, got = call(h, "source-stack", "move-ok", "", owner)
	if code != http.StatusAccepted || got.Data["unwind_job_id"] != "move-ok-unwind-1" || got.Data["epoch"] != float64(1) {
		t.Fatalf("eligible move: %d %+v", code, got)
	}
	unwindJob, err := store.GetJob(ctx, "tenant-1", "move-ok-unwind-1")
	if err != nil || unwindJob.Type != "workload_relocation_unwind" || unwindJob.StackID != "source-stack" || unwindJob.Payload["relocation_job_id"] != "move-ok" {
		t.Fatalf("unwind job %+v %v", unwindJob, err)
	}
	if queued, ok := orch.Queue().Get("move-ok-unwind-1"); !ok || queued.Snapshot().Type != jobs.JobTypeWorkloadRelocationUnwind {
		t.Fatalf("the claimed attempt was not enqueued")
	}
	if code, got = call(h, "source-stack", "move-ok", "", owner); code != http.StatusConflict || got.Error.Details["reason_code"] != "unwind_running" {
		t.Fatalf("second click: %d %+v", code, got)
	}
	if jobCount() != before+1 || sender.sent != 0 {
		t.Fatalf("jobs %d, sent %d", jobCount()-before, sender.sent)
	}
}

// Regression (WS3/4 Wave 4.3-A, CONSTITUTION.md rule 21): an unentitled
// free/starter caller hitting POST /api/v1/stacks or POST /api/v1/stacks/import
// for a managed runtime must receive a fail-closed 403 structured entitlement
// denial BEFORE body/provider_id validation can answer 400.
func TestCreateAndImportStackEnforceManagedRuntimeEntitlementBeforeInputValidation(t *testing.T) {
	t.Setenv("HOMELAB_ENV", "production")
	t.Setenv("HOMELAB_ALLOW_LOCAL_SIMULATION_GATE", "")
	t.Setenv("HOMELAB_ALLOW_LOCAL_MANAGED_RUNTIME_E2E", "")

	newAuthedEvent := func(method, path, body string) (*httpx.Event, *httptest.ResponseRecorder) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(identity.NewContext(req.Context(), &identity.Identity{
			UserID: "auth0|free-user",
			OrgID:  "tenant-free",
		}))
		rec := httptest.NewRecorder()
		return &httpx.Event{Request: req, Response: rec}, rec
	}

	decodeErrorEnvelope := func(t *testing.T, rec *httptest.ResponseRecorder) (string, map[string]any) {
		t.Helper()
		var body struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
		}
		return body.Error.Code, body.Error.Details
	}

	// Exact shape sent by workspace scripts/public-beta-identity-matrix.mjs write-deny probe:
	// omits provider_id, sets provider="centron" and options.server_provisioning_mode="kombify-cloud".
	const matrixProbeBody = `{"name":"public-beta-deny-probe","provider":"centron","services":["uptime-kuma"],"options":{"server_provisioning_mode":"kombify-cloud"},"dry_run":true}`
	const minimalManagedBody = `{"options":{"server_provisioning_mode":"kombify-cloud"}}`

	t.Run("unentitled createStack with missing provider_id returns 403 entitlement envelope", func(t *testing.T) {
		h := crudRouteHandlers{
			deploymentMode:  config.ModeSaaS,
			runtimeFeatures: wizardRunFeatureMap{},
		}
		for _, payload := range []string{matrixProbeBody, minimalManagedBody} {
			e, rec := newAuthedEvent(http.MethodPost, "/api/v1/stacks", payload)
			_ = h.createStack(e)
			code, details := decodeErrorEnvelope(t, rec)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("payload=%s: status=%d body=%s, want 403", payload, rec.Code, rec.Body.String())
			}
			if code != "FORBIDDEN" ||
				details["error_code"] != monthlyruntime.ManagedRuntimeEntitlementErrorCode ||
				details["reason_code"] != monthlyruntime.EntitlementReasonFeatureDisabled ||
				details["refusal_class"] != monthlyruntime.EntitlementRefusalClassEntitlement ||
				details["user_guidance"] == nil {
				t.Fatalf("payload=%s: unexpected denial envelope code=%q details=%+v", payload, code, details)
			}
		}
	})

	t.Run("unentitled importStack with missing provider_id returns 403 entitlement envelope", func(t *testing.T) {
		h := importExportRouteHandlers{
			create: crudRouteHandlers{
				deploymentMode:  config.ModeSaaS,
				runtimeFeatures: wizardRunFeatureMap{},
			},
		}
		e, rec := newAuthedEvent(http.MethodPost, "/api/v1/stacks/import", matrixProbeBody)
		_ = h.importStack(e)
		code, details := decodeErrorEnvelope(t, rec)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status=%d body=%s, want 403", rec.Code, rec.Body.String())
		}
		if code != "FORBIDDEN" ||
			details["error_code"] != monthlyruntime.ManagedRuntimeEntitlementErrorCode ||
			details["reason_code"] != monthlyruntime.EntitlementReasonFeatureDisabled {
			t.Fatalf("unexpected import denial envelope code=%q details=%+v", code, details)
		}
	})

	t.Run("missing feature checker on SaaS fails closed with 403 before validation", func(t *testing.T) {
		h := crudRouteHandlers{deploymentMode: config.ModeSaaS}
		e, rec := newAuthedEvent(http.MethodPost, "/api/v1/stacks", matrixProbeBody)
		_ = h.createStack(e)
		_, details := decodeErrorEnvelope(t, rec)
		if rec.Code != http.StatusForbidden || details["reason_code"] != monthlyruntime.EntitlementReasonCheckerUnavailable {
			t.Fatalf("status=%d details=%+v, want 403 %s", rec.Code, details, monthlyruntime.EntitlementReasonCheckerUnavailable)
		}
	})

	t.Run("entitled caller with missing provider_id still receives 400 validation error", func(t *testing.T) {
		h := crudRouteHandlers{
			deploymentMode: config.ModeSaaS,
			runtimeFeatures: wizardRunFeatureMap{
				monthlyruntime.FeatureHomelabManagedRuntime:         true,
				monthlyruntime.FeatureHomelabManagedRuntimeCloudKit: true,
			},
		}
		e, rec := newAuthedEvent(http.MethodPost, "/api/v1/stacks", matrixProbeBody)
		_ = h.createStack(e)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "provider_id is required") {
			t.Fatalf("entitled caller status=%d body=%s, want 400 provider_id is required", rec.Code, rec.Body.String())
		}
	})

	t.Run("unentitled caller creating user-owned stack is not blocked by managed entitlement", func(t *testing.T) {
		h := crudRouteHandlers{
			deploymentMode:  config.ModeSaaS,
			runtimeFeatures: wizardRunFeatureMap{},
		}
		e, rec := newAuthedEvent(http.MethodPost, "/api/v1/stacks", `{"name":"my-home","mode":"invalid-mode","options":{"server_provisioning_mode":"install-command"}}`)
		_ = h.createStack(e)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid mode") {
			t.Fatalf("user-owned create status=%d body=%s, want 400 Invalid mode", rec.Code, rec.Body.String())
		}
	})

	t.Run("self-hosted deployment mode keeps 400 validation behavior", func(t *testing.T) {
		h := crudRouteHandlers{deploymentMode: config.ModeSelfHosted}
		e, rec := newAuthedEvent(http.MethodPost, "/api/v1/stacks", matrixProbeBody)
		_ = h.createStack(e)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("self-hosted status=%d body=%s, want 400", rec.Code, rec.Body.String())
		}
	})
}
