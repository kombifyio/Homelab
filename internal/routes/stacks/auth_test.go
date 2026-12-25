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
	"github.com/golang-jwt/jwt/v5"
	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/readcoalesce"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

func TestRequireStackAuthAcceptsSignedEdgeIdentity(t *testing.T) {
	req := httptest.NewRequest("GET", "/api/v1/stacks", nil)
	req = req.WithContext(identity.NewContext(context.Background(), &identity.Identity{UserID: "api-key:homelab"}))
	e := &httpx.Event{
		Request:  req,
		Response: httptest.NewRecorder(),
	}

	got, err := requireStackAuth(e)
	if err != nil {
		t.Fatalf("requireStackAuth returned error: %v", err)
	}
	if got != "api-key:homelab" {
		t.Fatalf("requireStackAuth returned %q, want edge identity user ID", got)
	}
}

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

func TestJobStatsRequiresAuthentication(t *testing.T) {
	rec := httptest.NewRecorder()
	e := &httpx.Event{
		Request:  httptest.NewRequest(http.MethodGet, "/api/v1/jobs/stats", nil),
		Response: rec,
	}

	if err := (crudRouteHandlers{}).jobStats(e); err == nil {
		t.Fatal("jobStats returned nil after rejecting an unauthenticated request")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("jobStats status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}

	authedRequest := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/stats", nil)
	authedRequest = authedRequest.WithContext(identity.NewContext(authedRequest.Context(), &identity.Identity{UserID: "owner-1"}))
	authedRecorder := httptest.NewRecorder()
	if err := (crudRouteHandlers{}).jobStats(&httpx.Event{Request: authedRequest, Response: authedRecorder}); err != nil {
		t.Fatalf("authenticated jobStats: %v", err)
	}
	if authedRecorder.Code != http.StatusOK {
		t.Fatalf("authenticated jobStats status = %d, want %d", authedRecorder.Code, http.StatusOK)
	}
}

// Regression (kombify-Techstack-7kf0): an operator who signed in directly
// through Auth0 has no projected kombify Cloud profile yet. The automatic cloud
// owner bootstrap must accept the email the Gateway signed as verified, and
// must still fail closed when the signed identity does not assert it.
func TestAutomaticCloudOwnerBootstrapUsesEdgeVerifiedEmail(t *testing.T) {
	autoCloudRequest := func() normalizedCreateStackRequest {
		return normalizedCreateStackRequest{
			Name:       "Direct Login Owner",
			Mode:       "easy",
			UserConfig: map[string]interface{}{"name": "direct-login-owner"},
			Options: map[string]interface{}{
				"owner_bootstrap_mode": ownerBootstrapModeAuto,
				"owner_source":         ownerSourceCloud,
			},
		}
	}
	eventWith := func(id *identity.Identity) *httpx.Event {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/stacks", nil)
		req = req.WithContext(identity.NewContext(context.Background(), id))
		return &httpx.Event{Request: req, Response: httptest.NewRecorder()}
	}

	verified := ownerBootstrapContextFromRequest(eventWith(&identity.Identity{
		UserID: "auth0|direct", Email: "Direct.Owner@example.com", EmailVerified: true,
	}))
	resolved, denial := resolveCreateOwnerBootstrap(autoCloudRequest(), verified)
	if denial != nil {
		t.Fatalf("verified edge email denied: %s (%s)", denial.Message, denial.ReasonCode)
	}
	bootstrap, ok := ownerBootstrapFromRequest(resolved)
	if !ok || bootstrap.Source != ownerSourceCloud || bootstrap.Email != "Direct.Owner@example.com" || bootstrap.Username != "direct-owner" {
		t.Fatalf("unexpected resolved bootstrap: %+v", bootstrap)
	}

	unverified := ownerBootstrapContextFromRequest(eventWith(&identity.Identity{
		UserID: "auth0|direct", Email: "Direct.Owner@example.com",
	}))
	if unverified.EdgeVerifiedEmail != "" {
		t.Fatalf("unverified identity produced edge verified email %q", unverified.EdgeVerifiedEmail)
	}
	if _, denial := resolveCreateOwnerBootstrap(autoCloudRequest(), unverified); denial == nil || denial.ReasonCode != reasonCloudProfileEmailMissing {
		t.Fatalf("unverified edge email: denial = %+v, want %s", denial, reasonCloudProfileEmailMissing)
	}

	// A projected Cloud profile keeps precedence over the edge identity.
	verified.CurrentProfile = &cloudLinkIdentity{Email: "profile@example.com", EmailVerified: true, DisplayName: "Profile"}
	resolved, denial = resolveCreateOwnerBootstrap(autoCloudRequest(), verified)
	if denial != nil {
		t.Fatalf("verified profile denied: %s", denial.Message)
	}
	if bootstrap, _ := ownerBootstrapFromRequest(resolved); bootstrap.Email != "profile@example.com" {
		t.Fatalf("profile email not preferred: %+v", bootstrap)
	}
}

type wizardRunFeatureMap map[string]bool

func (m wizardRunFeatureMap) IsEnabled(_ context.Context, key, _ string) (bool, error) {
	return m[key], nil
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

// The prepared decision is what the owner's server page submits through
// retry-rollout: every option, after the JSON round trip to the client and
// back, is still the exact settlement of the committed StackSpec; a Cloud Kit
// offers only keep-remote, which asks for a fresh second factor; an agent that
// submits a prepared option is refused with the notice; and a settled stack
// needs no decision any more.
func TestPreparedPrivilegedRouteDecisionIsTheExactSettlement(t *testing.T) {
	access := map[string]any{"cloud-public-admin": map[string]any{"exposure": "public", "privilege": "admin", "authentication": "human"}}
	routes := map[string]any{"cloud-hub-public": map[string]any{"accessPolicyRef": "cloud-public-admin", "host": "base.example.test"}}
	agent := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeAgent, AgentID: "ainst-1"}
	for _, test := range []struct {
		kit     string
		choices []string
	}{
		{"cloud-kit", []string{specv2.PrivilegedRouteKeepRemote}},
		{"basement-kit", []string{specv2.PrivilegedRouteLocalOnly, specv2.PrivilegedRouteKeepRemote}},
	} {
		t.Run(test.kit, func(t *testing.T) {
			committed := cloneTestSpec(map[string]any{"kit": map[string]any{"slug": test.kit}, "access": access, "routes": routes})
			decision := specv2.PreparePrivilegedRouteDecision(committed)
			if decision == nil || len(decision.AccessPolicyRefs) != 1 || decision.AccessPolicyRefs[0] != "cloud-public-admin" || len(decision.Options) != len(test.choices) {
				t.Fatalf("decision = %+v, want choices %v", decision, test.choices)
			}
			for index, option := range decision.Options {
				if option.Choice != test.choices[index] || option.FreshSecondFactor != (option.Choice == specv2.PrivilegedRouteKeepRemote) ||
					len(option.Notices) != 1 || option.Notices[0].Routes[0].Host != "base.example.test" {
					t.Fatalf("option %d = %+v", index, option)
				}
				submitted := cloneTestSpec(option.CandidateSpec)
				choices, exact := specv2.IsPrivilegedRouteSettlement(committed, submitted)
				if !exact || choices["cloud-public-admin"] != option.Choice {
					t.Fatalf("submitted %s is not the exact settlement: %v", option.Choice, choices)
				}
				rec := httptest.NewRecorder()
				ctx := middleware.WithVerifiedStepUp(context.Background(), agent)
				e := &httpx.Event{Request: httptest.NewRequest(http.MethodPost, "/api/v1/stacks/s/retry-rollout", nil).WithContext(ctx), Response: rec}
				err := (crudRouteHandlers{deploymentMode: config.ModeSaaS}).admitPrivilegedRouteDecision(e, committed, submitted)
				if err == nil || rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), reasonPrivilegedRoutePersonOnly) ||
					!strings.Contains(rec.Body.String(), "base.example.test") {
					t.Fatalf("agent submission = %v status=%d body=%s", err, rec.Code, rec.Body.String())
				}
				if again := specv2.PreparePrivilegedRouteDecision(submitted); again != nil {
					t.Fatalf("a settled stack still asks for a decision: %+v", again)
				}
			}
		})
	}
}

// While an approved settlement waits for the server, the stored StackSpec stays
// the refused one and takes no other change. Repeating the settlement is still
// the owner's decision: an agent is refused, and keeping remote reach needs the
// fresh second factor again.
func TestApprovedPrivilegedRouteSettlementReplayIsTheOwnersAlone(t *testing.T) {
	committed := cloneTestSpec(map[string]any{
		"kit":    map[string]any{"slug": "cloud-kit"},
		"access": map[string]any{"cloud-public-admin": map[string]any{"exposure": "public", "privilege": "admin", "authentication": "human"}},
		"routes": map[string]any{"cloud-hub-public": map[string]any{"accessPolicyRef": "cloud-public-admin", "host": "base.example.test"}},
	})
	decision := specv2.PreparePrivilegedRouteDecision(committed)
	if decision == nil || len(decision.Options) != 1 {
		t.Fatalf("decision = %+v", decision)
	}
	settled := cloneTestSpec(decision.Options[0].CandidateSpec)
	store := controlplane.NewMemoryStore()
	stack, err := store.CreateStack(t.Context(), controlplane.CreateStackRequest{
		ID: "s", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Config: map[string]any{"stack_spec_v2": committed},
	})
	if err != nil {
		t.Fatal(err)
	}
	stack, err = store.CompareAndSwapStackConfig(t.Context(), controlplane.StackConfigCAS{TenantID: "tenant-1", StackID: "s",
		ExpectedUpdatedAt: stack.UpdatedAt, Config: stack.Config, SubmitSettlement: &controlplane.PendingSettlement{JobID: "job-1", Candidate: settled}})
	if err != nil {
		t.Fatal(err)
	}
	if len(specv2.LegacyPrivilegedPolicies(StoredStackSpec(stack))) != 1 {
		t.Fatal("the settlement replaced the stored StackSpec before the server applied it")
	}
	_, err = store.CompareAndSwapStackConfig(t.Context(), controlplane.StackConfigCAS{TenantID: "tenant-1", StackID: "s",
		ExpectedUpdatedAt: stack.UpdatedAt, Config: map[string]any{"stack_spec_v2": settled}})
	if refusal := tenantguard.ExecutionRefusal(err); refusal == nil {
		t.Fatalf("another change of a waiting stack = %v", err)
	}
	person := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeUser}
	freshPerson := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeUser, ACR: middleware.ACRMultiFactor, AuthTime: time.Now().UTC()}
	agent := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeAgent, AgentID: "ainst-1"}
	signedIn := signedInContext(t)
	for _, test := range []struct {
		name   string
		claims middleware.StepUpClaims
		reason string
	}{
		{"agent replays", agent, reasonPrivilegedRoutePersonOnly},
		{"owner replays without second factor", person, reasonPrivilegedRouteStepUp},
		{"owner replays with fresh second factor", freshPerson, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ctx := middleware.WithVerifiedStepUp(signedIn, test.claims)
			e := &httpx.Event{Request: httptest.NewRequest(http.MethodPost, "/api/v1/stacks/s/retry-rollout", nil).WithContext(ctx), Response: rec}
			err := (crudRouteHandlers{deploymentMode: config.ModeSaaS}).admitPrivilegedRouteDecision(e, StoredStackSpec(stack), settled)
			if test.reason == "" {
				if err != nil {
					t.Fatalf("owner replay refused: %v (%s)", err, rec.Body.String())
				}
				return
			}
			if err == nil || rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), test.reason) {
				t.Fatalf("refusal = %v status=%d body=%s, want %s", err, rec.Code, rec.Body.String(), test.reason)
			}
		})
	}
}

func TestPrivilegedRouteDecisionForOlderRunningAndNotAppliedStacks(t *testing.T) {
	committed := cloneTestSpec(map[string]any{
		"kit":    map[string]any{"slug": "cloud-kit"},
		"access": map[string]any{"cloud-public-admin": map[string]any{"exposure": "public", "privilege": "admin", "authentication": "human"}},
		"routes": map[string]any{"cloud-hub-public": map[string]any{"accessPolicyRef": "cloud-public-admin", "host": "base.example.test"}},
	})

	prev := currentSpecMigrator()
	t.Cleanup(func() { ConfigureSpecMigrator(prev) })

	// Ready corrector simulating the pinned StackKits CLI confirming the candidate.
	ConfigureSpecMigrator(testPrivilegedRouteCorrector{correction: specv2.CorrectionReady})

	t.Run("legacy_running_single_node_without_rollout_binding_is_ready", func(t *testing.T) {
		stack := &controlplane.Stack{
			ID: "legacy-running", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
			Status: "running", Config: map[string]any{"stack_spec_v2": committed},
		}
		decision := PrivilegedRouteDecisionForStack(t.Context(), stack, nil)
		if decision == nil || len(decision.Options) != 1 {
			t.Fatalf("decision = %+v, want 1 option", decision)
		}
		// Without tenantguard active in unit tests, keep-remote becomes on_server;
		// crucially it is NOT not_applied.
		if decision.Options[0].Correction == specv2.CorrectionNotApplied {
			t.Fatalf("legacy running single-node stack got correction=%q, want ready/on_server", decision.Options[0].Correction)
		}
		if !orchestrator.CanSettlePrivilegedRoutes(stack.Status, stack.Config) {
			t.Fatal("CanSettlePrivilegedRoutes = false for legacy running single-node stack")
		}
	})

	t.Run("legacy_running_stays_settleable_across_provisioning_and_failed_retry", func(t *testing.T) {
		decision := specv2.PreparePrivilegedRouteDecision(committed)
		settled := cloneTestSpec(decision.Options[0].CandidateSpec)
		store := controlplane.NewMemoryStore()
		stack, err := store.CreateStack(t.Context(), controlplane.CreateStackRequest{
			ID: "legacy-lifecycle", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
			Status: "running", Config: map[string]any{"stack_spec_v2": cloneTestSpec(committed)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !orchestrator.CanSettlePrivilegedRoutes(stack.Status, stack.Config) {
			t.Fatal("running legacy stack must be settleable")
		}
		// Submit records PendingSettlement with LegacyRunningHome=true; the
		// orchestrator then moves the stack to provisioning and, on failure, to error.
		stack, err = store.CompareAndSwapStackConfig(t.Context(), controlplane.StackConfigCAS{
			TenantID: "tenant-1", StackID: "legacy-lifecycle",
			ExpectedUpdatedAt: stack.UpdatedAt, Config: stack.Config,
			SubmitSettlement: &controlplane.PendingSettlement{JobID: "job-settle-1", Candidate: settled, LegacyRunningHome: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, status := range []string{"provisioning", "error"} {
			if !orchestrator.CanSettlePrivilegedRoutes(status, stack.Config) {
				t.Fatalf("legacy stack with PendingSettlement lost eligibility in status=%q", status)
			}
			probe := *stack
			probe.Status = status
			got := PrivilegedRouteDecisionForStack(t.Context(), &probe, nil)
			if got == nil || len(got.Options) != 1 || got.Options[0].Correction == specv2.CorrectionNotApplied {
				t.Fatalf("status=%q decision=%+v, must not downgrade to not_applied", status, got)
			}
		}
		// A PendingSettlement without LegacyRunningHome (e.g. from a never-applied
		// stack retrying a failed source job) must NOT turn an error stack into a
		// legacy running home.
		nonLegacyStore := controlplane.NewMemoryStore()
		nonLegacy, err := nonLegacyStore.CreateStack(t.Context(), controlplane.CreateStackRequest{
			ID: "non-legacy-pending", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
			Status: "error", Config: map[string]any{"stack_spec_v2": cloneTestSpec(committed)},
		})
		if err != nil {
			t.Fatal(err)
		}
		nonLegacy, err = nonLegacyStore.CompareAndSwapStackConfig(t.Context(), controlplane.StackConfigCAS{
			TenantID: "tenant-1", StackID: "non-legacy-pending",
			ExpectedUpdatedAt: nonLegacy.UpdatedAt, Config: nonLegacy.Config,
			SubmitSettlement: &controlplane.PendingSettlement{JobID: "job-source-1", Candidate: settled},
		})
		if err != nil {
			t.Fatal(err)
		}
		if orchestrator.CanSettlePrivilegedRoutes("error", nonLegacy.Config) {
			t.Fatal("never-applied stack with non-legacy PendingSettlement must not be treated as legacy running")
		}
		// Without PendingSettlement, a non-running stack without rollout binding
		// is still not_applied.
		if orchestrator.CanSettlePrivilegedRoutes("error", map[string]any{"stack_spec_v2": committed}) {
			t.Fatal("error stack without PendingSettlement must not be treated as legacy running")
		}
	})

	t.Run("kombify_me_address_prefix_running_stack_excluded", func(t *testing.T) {
		kombifyMeInstallZone := cloneTestSpec(committed)
		kombifyMeInstallZone["network"] = map[string]any{"domain": map[string]any{"base": "sh-abc123.kombify.me"}}
		kombifyMeApex := cloneTestSpec(committed)
		kombifyMeApex["network"] = map[string]any{"domain": map[string]any{"base": "kombify.me"}}
		kombifyMeMetaMode := cloneTestSpec(committed)
		kombifyMeMetaMode["metadata"] = map[string]any{"address_mode": "kombify-me"}
		kombifyMeMetaPrefix := cloneTestSpec(committed)
		kombifyMeMetaPrefix["metadata"] = map[string]any{"kombify_me_address_prefix": "abc123"}
		for _, cfg := range []map[string]any{
			{"stack_spec_v2": kombifyMeInstallZone},
			{"stack_spec_v2": kombifyMeApex},
			{"stack_spec_v2": kombifyMeMetaMode},
			{"stack_spec_v2": kombifyMeMetaPrefix},
			{"stack_spec_v2": committed, "kombify_me_address_prefix": "abc123"},
			{"stack_spec_v2": committed, "user_config": map[string]any{"kombify_me_address_prefix": "abc123"}},
			{"stack_spec_v2": committed, "bound_spec_path": "stack-spec.bound.yaml"},
		} {
			if orchestrator.CanSettlePrivilegedRoutes("running", cfg) {
				t.Fatalf("CanSettlePrivilegedRoutes admitted split-prefix stack config: %v", cfg)
			}
		}
	})

	t.Run("bound_spec_running_stack_stays_not_applied", func(t *testing.T) {
		stack := &controlplane.Stack{
			ID: "bound-running", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
			Status: "running", Config: map[string]any{
				"stack_spec_v2":                        committed,
				jobs.StackKitRolloutBindingResultField: map[string]any{"stackkit": "cloud-kit@0.70.0", "spec_path": "stack-spec.yaml", "bound_spec_path": "bound.yaml"},
			},
		}
		if orchestrator.CanSettlePrivilegedRoutes(stack.Status, stack.Config) {
			t.Fatal("CanSettlePrivilegedRoutes admitted a bound-spec stack")
		}
	})

	t.Run("pending_not_applied_preserves_not_supported", func(t *testing.T) {
		ConfigureSpecMigrator(testPrivilegedRouteCorrector{correction: specv2.CorrectionNotSupported})
		t.Cleanup(func() { ConfigureSpecMigrator(testPrivilegedRouteCorrector{correction: specv2.CorrectionReady}) })
		basement := cloneTestSpec(map[string]any{
			"kit":    map[string]any{"slug": "basement-kit"},
			"access": map[string]any{"cloud-public-admin": map[string]any{"exposure": "public", "privilege": "admin", "authentication": "human"}},
			"routes": map[string]any{"cloud-hub-public": map[string]any{"accessPolicyRef": "cloud-public-admin", "host": "base.example.test"}},
		})
		stack := &controlplane.Stack{
			ID: "pending-unsupported", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
			Status: "pending", Config: map[string]any{"stack_spec_v2": basement},
		}
		decision := PrivilegedRouteDecisionForStack(t.Context(), stack, nil)
		if decision == nil || len(decision.Options) == 0 {
			t.Fatalf("decision = %+v", decision)
		}
		for _, opt := range decision.Options {
			if opt.Choice == specv2.PrivilegedRouteLocalOnly && opt.Correction != specv2.CorrectionNotSupported {
				t.Fatalf("local-only correction = %q, want %q", opt.Correction, specv2.CorrectionNotSupported)
			}
		}
	})
}

func TestDeployStackAdmitsNotAppliedPrivilegedRouteSettlement(t *testing.T) {
	committed := cloneTestSpec(map[string]any{
		"kit":    map[string]any{"slug": "cloud-kit"},
		"access": map[string]any{"cloud-public-admin": map[string]any{"exposure": "public", "privilege": "admin", "authentication": "human"}},
		"routes": map[string]any{"cloud-hub-public": map[string]any{"accessPolicyRef": "cloud-public-admin", "host": "base.example.test"}},
	})
	decision := specv2.PreparePrivilegedRouteDecision(committed)
	if decision == nil || len(decision.Options) != 1 {
		t.Fatalf("decision = %+v", decision)
	}
	settled := cloneTestSpec(decision.Options[0].CandidateSpec)

	newFixture := func(status string) (*controlplane.MemoryStore, crudRouteHandlers) {
		store := controlplane.NewMemoryStore()
		if _, err := store.CreateStack(t.Context(), controlplane.CreateStackRequest{
			ID: "s-not-applied", TenantID: "owner-1", OwnerSubjectID: "owner-1", Name: "Legacy Home", Status: status,
			Config: map[string]any{"stack_spec_v2": cloneTestSpec(committed)},
		}); err != nil {
			t.Fatal(err)
		}
		return store, crudRouteHandlers{
			stackStore:     store,
			jobStore:       store,
			deploymentMode: config.ModeSaaS,
			specMigrator:   testPrivilegedRouteCorrector{correction: specv2.CorrectionReady},
		}
	}

	makeEvent := func(t *testing.T, claims middleware.StepUpClaims, body any) (*httpx.Event, *httptest.ResponseRecorder) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/stacks/s-not-applied/deploy", bytes.NewReader(raw))
		req.SetPathValue("id", "s-not-applied")
		ctx := identity.NewContext(signedInContext(t), &identity.Identity{UserID: "owner-1"})
		ctx = middleware.WithVerifiedStepUp(ctx, claims)
		rec := httptest.NewRecorder()
		return &httpx.Event{Request: req.WithContext(ctx), Response: rec}, rec
	}

	freshOwner := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeUser, ACR: middleware.ACRMultiFactor, AuthTime: time.Now().UTC()}
	plainOwner := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeUser}
	agent := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeAgent, AgentID: "ainst-1"}

	t.Run("agent_is_refused", func(t *testing.T) {
		store, h := newFixture("pending")
		stack, _ := store.GetStack(t.Context(), "owner-1", "s-not-applied")
		e, rec := makeEvent(t, agent, map[string]any{"candidate_spec": settled, "owner_approved": true})
		if _, err := h.admitNotAppliedDeploySettlement(e, stack, settled, true); err == nil || rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), reasonPrivilegedRoutePersonOnly) {
			t.Fatalf("agent = %v status=%d body=%s", err, rec.Code, rec.Body.String())
		}
	})

	t.Run("owner_without_mfa_needs_step_up", func(t *testing.T) {
		store, h := newFixture("pending")
		stack, _ := store.GetStack(t.Context(), "owner-1", "s-not-applied")
		e, rec := makeEvent(t, plainOwner, map[string]any{"candidate_spec": settled, "owner_approved": true})
		if _, err := h.admitNotAppliedDeploySettlement(e, stack, settled, true); err == nil || rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), reasonPrivilegedRouteStepUp) {
			t.Fatalf("plain owner = %v status=%d body=%s", err, rec.Code, rec.Body.String())
		}
	})

	t.Run("unapproved_or_tampered_candidate_refused", func(t *testing.T) {
		store, h := newFixture("pending")
		stack, _ := store.GetStack(t.Context(), "owner-1", "s-not-applied")
		e, rec := makeEvent(t, freshOwner, map[string]any{"candidate_spec": settled, "owner_approved": false})
		if _, err := h.admitNotAppliedDeploySettlement(e, stack, settled, false); err == nil || rec.Code != http.StatusBadRequest {
			t.Fatalf("unapproved = %v status=%d body=%s", err, rec.Code, rec.Body.String())
		}
		tampered := cloneTestSpec(settled)
		tampered["extra"] = "unexpected"
		e, rec = makeEvent(t, freshOwner, map[string]any{"candidate_spec": tampered, "owner_approved": true})
		if _, err := h.admitNotAppliedDeploySettlement(e, stack, tampered, true); err == nil || rec.Code != http.StatusBadRequest {
			t.Fatalf("tampered = %v status=%d body=%s", err, rec.Code, rec.Body.String())
		}
	})

	t.Run("running_stack_is_rejected_by_deploy", func(t *testing.T) {
		_, h := newFixture("running")
		e, _ := makeEvent(t, freshOwner, map[string]any{"candidate_spec": settled, "owner_approved": true})
		err := h.deployStack(e)
		if err == nil || !strings.Contains(err.Error(), "already running") {
			t.Fatalf("running stack deploy err=%v, want already running error", err)
		}
	})

	t.Run("owner_with_fresh_mfa_persists_corrected_spec_for_deploy", func(t *testing.T) {
		store, h := newFixture("pending")
		stack, _ := store.GetStack(t.Context(), "owner-1", "s-not-applied")
		e, rec := makeEvent(t, freshOwner, map[string]any{"candidate_spec": settled, "owner_approved": true})
		updated, err := h.admitNotAppliedDeploySettlement(e, stack, settled, true)
		if err != nil {
			t.Fatalf("admitNotAppliedDeploySettlement: %v (status=%d body=%s)", err, rec.Code, rec.Body.String())
		}
		if refs := specv2.LegacyPrivilegedPolicies(StoredStackSpec(updated)); len(refs) != 0 {
			t.Fatalf("stored spec still has refused policies after settlement: %v", refs)
		}
		reloaded, err := store.GetStack(t.Context(), "owner-1", "s-not-applied")
		if err != nil {
			t.Fatal(err)
		}
		if refs := specv2.LegacyPrivilegedPolicies(StoredStackSpec(reloaded)); len(refs) != 0 {
			t.Fatalf("persisted stack still has refused policies: %v", refs)
		}
		// Re-submitting the identical candidate after a transient deploy-start
		// failure (e.g. ErrNoAssignedWorkers) stays idempotent instead of 400.
		e2, rec2 := makeEvent(t, freshOwner, map[string]any{"candidate_spec": settled, "owner_approved": true})
		again, err := h.admitNotAppliedDeploySettlement(e2, reloaded, settled, true)
		if err != nil || again == nil {
			t.Fatalf("idempotent retry of already-saved candidate = %v (status=%d body=%s)", err, rec2.Code, rec2.Body.String())
		}
	})
}

type testPrivilegedRouteCorrector struct {
	correction string
}

func (c testPrivilegedRouteCorrector) MigrateBootstrapLevel(_ context.Context, stored map[string]any) (*specv2.BootstrapLevelMigrationResult, error) {
	return &specv2.BootstrapLevelMigrationResult{CanonicalSpec: stored}, nil
}

func (c testPrivilegedRouteCorrector) MigrateAdminConsolePolicies(_ context.Context, stored map[string]any) (*specv2.AdminConsolePolicyMigrationResult, error) {
	return &specv2.AdminConsolePolicyMigrationResult{CanonicalSpec: stored}, nil
}

func (c testPrivilegedRouteCorrector) CorrectPrivilegedRoutes(_ context.Context, committed map[string]any) *specv2.PrivilegedRouteDecision {
	decision := specv2.PreparePrivilegedRouteDecision(committed)
	if decision == nil {
		return nil
	}
	for i := range decision.Options {
		decision.Options[i].Correction = c.correction
	}
	return decision
}

// Identity reads must authorize the exact owner/tenant before consulting runtime
// state, including the normal no-provider response.
func TestStackIdentityReadAuthorizationAndAvailability(t *testing.T) {
	store := controlplane.NewMemoryStore()
	_, err := store.CreateStack(t.Context(), controlplane.CreateStackRequest{
		ID: "identity-stack", TenantID: "tenant-1", OwnerSubjectID: "auth0|user-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	h := newWizardRunTestHandlers(store, &wizardRunFakeValidator{})
	for _, tc := range []struct {
		owner, tenant string
		code          int
	}{
		{"auth0|user-1", "tenant-1", http.StatusOK},
		{"other-owner", "tenant-1", http.StatusNotFound},
		{"auth0|user-1", "other-tenant", http.StatusNotFound},
	} {
		event, rec := stackStoreRequestEvent(tc.owner, tc.tenant)
		event.Request.SetPathValue("id", "identity-stack")
		err := h.getStackIdentity(event)
		status := rec.Code
		if err != nil {
			status = httpx.StatusOf(err)
		}
		if status != tc.code {
			t.Fatalf("%+v: status=%d error=%v body=%s", tc, status, err, rec.Body.String())
		}
		if tc.code == http.StatusOK {
			var wire struct {
				Data struct {
					Owner struct {
						Status string `json:"status"`
						Reason string `json:"reason_code"`
					} `json:"owner"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			if wire.Data.Owner.Status != "unavailable" || wire.Data.Owner.Reason != "identity_not_configured" {
				t.Fatalf("unconfigured identity: %s", rec.Body.String())
			}
		}
	}
}

func TestWizardMemberAccessPreservesOpenEmptyAndUnknownGrants(t *testing.T) {
	members, err := decodeHouseholdMembers([]byte(`{"data":{"users":[
		{"username":"open","apps":"all"},
		{"username":"revoked","apps":[]},
		{"username":"unreported"},
		{"username":"scoped","apps":["photos","files"]}
	]}}`))
	if err != nil || len(members) != 4 {
		t.Fatalf("member readback: %v", err)
	}
	if !members[0].AllApps || members[1].AllApps || members[1].Apps == nil || len(members[1].Apps) != 0 ||
		members[2].AllApps || members[2].Apps != nil || members[3].AllApps || !slices.Equal(members[3].Apps, []string{"photos", "files"}) {
		t.Fatal("member readback changed the node's app grants")
	}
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

// The owner's sign-in link goes to the person's own call. For an agent no link
// is created, and a home without a sign-in service refuses it.
func TestOwnerActivationLinkGoesOnlyToThePerson(t *testing.T) {
	const link = "https://id.example.test/setup"
	signed := func(principalType, agentID string) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			return middleware.WithVerifiedStepUp(ctx, middleware.StepUpClaims{PrincipalType: principalType, AgentID: agentID})
		}
	}
	for name, tc := range map[string]struct {
		origin   func(context.Context) context.Context
		stack    string
		want     int
		wantLink bool
	}{
		"local session":             {func(ctx context.Context) context.Context { return ctx }, "stack", 200, true},
		"signed person":             {signed(middleware.PrincipalTypeUser, ""), "stack", 200, true},
		"MCP":                       {preenrollment.MarkAgentCall, "stack", 200, false},
		"signed agent":              {signed(middleware.PrincipalTypeAgent, "agent-1"), "stack", 200, false},
		"on behalf of the person":   {signed(middleware.PrincipalTypeDelegatedUser, "agent-1"), "stack", 200, false},
		"no signed principal type":  {signed("", ""), "stack", 200, false},
		"agent, no sign-in service": {preenrollment.MarkAgentCall, "bare", 409, false},
	} {
		t.Run(name, func(t *testing.T) {
			store := controlplane.NewMemoryStore()
			for id, config := range map[string]map[string]any{
				"stack": {stackConfigKeySpecV2: map[string]any{"metadata": map[string]any{"identity_provider": "pocketid"}}},
				"bare":  {},
			} {
				if _, err := store.CreateStack(t.Context(), controlplane.CreateStackRequest{ID: id, TenantID: "tenant", OwnerSubjectID: "owner", Name: id, Config: config}); err != nil {
					t.Fatal(err)
				}
			}
			h := newWizardRunTestHandlers(store, &wizardRunFakeValidator{})
			h.identitySnapshots = newIdentitySnapshotCoalescer()
			issued := false
			h.cfg.IdentityRuntime = orchestratorWizardIdentityRuntime{orch: identitySnapshotCommandRunner(func(_ context.Context, req orchestrator.StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error) {
				if req.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_ISSUE {
					return nil, errors.New("unexpected operation")
				}
				issued = true
				return &agentpb.StackKitResult{SensitiveResultJson: []byte(`{"data":{"status":"pending","origin":"https://id.example.test","activationURL":"` + link + `"}}`)}, nil
			})}
			event, rec := stackStoreRequestEvent("owner", "tenant")
			event.Request = event.Request.WithContext(tc.origin(event.Request.Context()))
			event.Request.SetPathValue("id", tc.stack)
			event.Request.Body = io.NopCloser(strings.NewReader(`{"owner_approved":true}`))
			if err := h.issueOwnerActivation(event); err != nil {
				t.Fatal(err)
			}
			body := rec.Body.String()
			if rec.Code != tc.want || issued != tc.wantLink || strings.Contains(body, link) != tc.wantLink {
				t.Fatalf("status %d, issued %t: %s", rec.Code, issued, body)
			}
			if guided := strings.Contains(body, "/settings?tab=homelab") && strings.Contains(body, "step=login"); guided != (tc.want == 200 && !tc.wantLink) {
				t.Fatalf("guidance = %t: %s", guided, body)
			}
		})
	}
}

type identitySnapshotCommandRunner func(context.Context, orchestrator.StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error)

func (run identitySnapshotCommandRunner) RunStackKitIdentityCommand(ctx context.Context, request orchestrator.StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error) {
	return run(ctx, request)
}

func TestIdentitySnapshotPreservesSuccessfulRead(t *testing.T) {
	for _, failedOperation := range []agentpb.StackKitOperation{
		agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_LIST,
	} {
		t.Run(failedOperation.String(), func(t *testing.T) {
			failed := make(chan struct{})
			runtime := orchestratorWizardIdentityRuntime{orch: identitySnapshotCommandRunner(func(ctx context.Context, request orchestrator.StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error) {
				if request.Operation == failedOperation {
					close(failed)
					return nil, errors.New("sign-in read failed")
				}
				<-failed
				// Give cancellation from a sibling failure a chance to propagate.
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(10 * time.Millisecond):
				}
				raw := `{"data":{"status":"active","origin":"https://id.lab.home"}}`
				if request.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_LIST {
					raw = `{"data":{"users":[{"username":"member","status":"active"}]}}`
				}
				return &agentpb.StackKitResult{CommandResultJson: []byte(raw)}, nil
			})}
			snapshot, err := runtime.Snapshot(t.Context(), WizardIdentityRuntimeRequest{TenantID: "tenant", OwnerID: "owner", DeploymentID: "stack"})
			if err != nil {
				t.Fatalf("successful half discarded: %v", err)
			}
			if failedOperation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_LIST {
				if snapshot.Owner.Status != "active" || !snapshot.MembersIncomplete {
					t.Fatalf("snapshot=%+v", snapshot)
				}
			} else if len(snapshot.Members) != 1 || snapshot.MembersIncomplete || snapshot.Owner.ReasonCode != "identity_status_failed" {
				t.Fatalf("snapshot=%+v", snapshot)
			}
		})
	}
}

func TestIdentityReadFailureClassifiesPendingAndOffline(t *testing.T) {
	for _, tc := range []struct {
		err            error
		status, reason string
	}{
		{readcoalesce.ErrPending, "unavailable", "identity_status_pending"},
		{orchestrator.ErrIdentityServerOffline, "failed", "identity_server_offline"},
		{errors.New("read failed"), "failed", "identity_status_failed"},
	} {
		owner := identityReadFailure(tc.err)
		if owner.Status != tc.status || owner.ReasonCode != tc.reason {
			t.Fatalf("%v: %+v", tc.err, owner)
		}
	}
}

func TestStackIdentityPendingReadRemainsUnavailable(t *testing.T) {
	store := controlplane.NewMemoryStore()
	_, err := store.CreateStack(t.Context(), controlplane.CreateStackRequest{
		ID: "identity-stack", TenantID: "tenant-1", OwnerSubjectID: "auth0|user-1",
		Services: []map[string]any{{"name": "Pocket ID"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	runtime := orchestratorWizardIdentityRuntime{orch: identitySnapshotCommandRunner(func(ctx context.Context, request orchestrator.StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &agentpb.StackKitResult{CommandResultJson: []byte(`{"data":{"status":"active","users":[]}}`)}, nil
	})}
	h := newWizardRunTestHandlers(store, &wizardRunFakeValidator{})
	h.cfg.IdentityRuntime = runtime
	h.identitySnapshots = &identitySnapshotCoalescer{group: readcoalesce.New[WizardIdentitySnapshot](readcoalesce.Options{
		Wait: time.Millisecond, Budget: time.Second,
	})}
	event, rec := stackStoreRequestEvent("auth0|user-1", "tenant-1")
	event.Request.SetPathValue("id", "identity-stack")
	if err := h.getStackIdentity(event); err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Data struct {
			Owner struct {
				Status string `json:"status"`
				Reason string `json:"reason_code"`
			} `json:"owner"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Data.Owner.Status != "unavailable" || wire.Data.Owner.Reason != "identity_status_pending" {
		t.Fatalf("running snapshot became a failure: %s", rec.Body.String())
	}
}

func TestOwnerDeviceLinksRequireCurrentIdentityAndPublicFingerprint(t *testing.T) {
	const fp = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	for _, prefix := range []string{"", "family-"} {
		value := WizardOwnerActivation{Status: "active", Origin: "https://" + prefix + "id.lab.home", CompanionAddress: "https://" + prefix + "base.lab.home#okf=" + fp}
		wire := ownerActivationWire(value, false)
		if wire["hub_url"] != "https://"+prefix+"base.lab.home/device/" || wire["owner_key_fingerprint"] != fp || wire["companion_link"] != "https://kombify.io/app/homelab/enroll#address=https%3A%2F%2F"+prefix+"base.lab.home%23okf%3D"+fp {
			t.Fatal("expected current origin and pinned address")
		}
		if ownerActivationWire(value, true)["companion_link"] != nil {
			t.Fatal("activation must not return device links")
		}
		value.Status = "pending"
		if ownerActivationWire(value, false)["companion_link"] != nil {
			t.Fatal("pending identity returned device links")
		}
		value.Status = "active"
		for _, bad := range []string{"https://base.other.test#okf=" + fp, value.CompanionAddress + "&extra=1", value.CompanionAddress[:len(value.CompanionAddress)-1]} {
			value.CompanionAddress = bad
			if ownerActivationWire(value, false)["companion_link"] != nil {
				t.Fatal("unexpected enrollment address")
			}
		}
	}
}

func TestOwnerDeviceLinksMatchNonDefaultPort(t *testing.T) {
	const pin = "#okf=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	for _, tc := range []struct {
		issuer, hub string
		want        bool
	}{
		{":8443", ":8443", true},
		{":8443", ":9443", false},
		{":65536", ":65536", false},
		{":0", ":0", false},
		{":443", ":443", false},
		{"", ":8443", false},
	} {
		value := WizardOwnerActivation{Status: "active", Origin: "https://id.lab.home" + tc.issuer, CompanionAddress: "https://base.lab.home" + tc.hub + pin}
		wire := ownerActivationWire(value, false)
		if (wire["companion_link"] != nil) != tc.want || (tc.want && wire["hub_url"] != "https://base.lab.home"+tc.hub+"/device/") {
			t.Fatalf("unexpected handoff for issuer port %q and Hub port %q", tc.issuer, tc.hub)
		}
	}
}

// unfencedStackKitSender is a command channel without the execution fence or
// durable command records, like the mTLS gRPC server.
type unfencedStackKitSender struct{ sent int }

func (s *unfencedStackKitSender) SendStackKitCommand(context.Context, string, *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	s.sent++
	return nil, errors.New("unexpected send")
}

// APPLICATION-MOVE-UNWIND.md section 5.3: on a command channel without the
// execution fence, the start route refuses a native move with the existing
// 503 and the reason code, and creates no job.
func TestNativeMoveStartRefusesACommandChannelWithoutTheFence(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	for _, stack := range []string{"source-stack", "destination-stack"} {
		if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: stack, TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: stack, Status: "running"}); err != nil {
			t.Fatal(err)
		}
	}
	sender := &unfencedStackKitSender{}
	orch := orchestrator.New(&orchestrator.Config{Workers: 1, WorkDir: t.TempDir(), StackStore: store, JobStore: store}, nil)
	orch.ConfigureStackKitCommander(sender)
	h := crudRouteHandlers{orch: orch, stackStore: store, jobStore: store, serviceStore: store, serverStore: store}

	body := `{"engine":"native","use_case":"photos","source_agent_id":"source-agent","destination_stack_id":"destination-stack","destination_agent_id":"destination-agent"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/stacks/source-stack/relocations", strings.NewReader(body))
	req.SetPathValue("id", "source-stack")
	req.Header.Set("Idempotency-Key", "move-key-00000001")
	req = req.WithContext(identity.NewContext(ctx, &identity.Identity{UserID: "owner-1", OrgID: "tenant-1"}))
	rec := httptest.NewRecorder()
	_ = h.startWorkloadRelocation(&httpx.Event{Request: req, Response: rec})

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	var answer struct {
		Error struct {
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatalf("body %s: %v", rec.Body.String(), err)
	}
	if answer.Error.Message != "Relocation prerequisites are unavailable" || answer.Error.Details["reason_code"] != jobs.NativeMoveCommandChannelReasonCode {
		t.Fatalf("answer %s", rec.Body.String())
	}
	if listed, err := store.ListJobsByTenant(ctx, "tenant-1", 10); err != nil || len(listed) != 0 || sender.sent != 0 {
		t.Fatalf("a refused move created %d jobs (%v) and sent %d commands", len(listed), err, sender.sent)
	}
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

// failingWakeStore claims like the memory store but cannot read the claimed
// unwind job back, so the claim commits and its job cannot be woken.
type failingWakeStore struct{ recoveryMemoryStore }

func (s failingWakeStore) GetJobForRecovery(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error) {
	if strings.Contains(jobID, "-unwind-") {
		return nil, controlplane.ErrConflict
	}
	return s.recoveryMemoryStore.GetJobForRecovery(ctx, tenantID, jobID)
}

// Review of part 7, F3: a failure after the claim committed is not a refused
// claim. It answers the generic refusal, never move_not_unwindable or the
// deleted source stack, and the claimed job stays pending for the next
// claim after 60 s to cancel.
func TestUnwindRouteReportsAFailureAfterTheClaimAsSuch(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	for _, stack := range []string{"source-stack", "destination-stack"} {
		if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: stack, TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: stack, Status: "running"}); err != nil {
			t.Fatal(err)
		}
	}
	seedUnwindRouteMove(t, store, "move-ok", "tenant-1", "owner-1", "failed", map[string]any{"state": "transferring", "unwind_protocol": 1, "transport": "direct"})
	orch := orchestrator.New(&orchestrator.Config{Workers: 1, WorkDir: t.TempDir(), StackStore: store, JobStore: failingWakeStore{recoveryMemoryStore{store}}}, nil)
	t.Cleanup(orch.Stop)
	orch.ConfigureStackKitCommander(&fencedStackKitSender{})
	h := crudRouteHandlers{orch: orch, stackStore: store, jobStore: store}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/stacks/source-stack/relocations/move-ok/unwind", nil)
	req.Body = nil
	req.SetPathValue("id", "source-stack")
	req.SetPathValue("jobId", "move-ok")
	req = req.WithContext(identity.NewContext(ctx, &identity.Identity{UserID: "owner-1", OrgID: "tenant-1"}))
	rec := httptest.NewRecorder()
	_ = h.unwindWorkloadRelocation(&httpx.Event{Request: req, Response: rec})
	var answer struct {
		Error struct {
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &answer)
	if rec.Code != http.StatusServiceUnavailable || answer.Error.Message != "Relocation prerequisites are unavailable" || answer.Error.Details["reason_code"] != nil {
		t.Fatalf("a failure after the claim answered %d %s", rec.Code, rec.Body.String())
	}
	if job, err := store.GetJob(ctx, "tenant-1", "move-ok-unwind-1"); err != nil || job.State != "pending" {
		t.Fatalf("the claimed job %+v %v", job, err)
	}
	if _, queued := orch.Queue().Get("move-ok-unwind-1"); queued {
		t.Fatal("a job that could not be read back was enqueued")
	}
}

type fakeRoutingLeases []vmlease.Lease

func (f fakeRoutingLeases) ListByTenant(context.Context, string) ([]vmlease.Lease, error) {
	return f, nil
}

type fakeRoutingDispatch struct{ requests []stackrouting.RolloutRequest }

func (f *fakeRoutingDispatch) DispatchRoutingRollout(_ context.Context, req stackrouting.RolloutRequest) (*stackrouting.RolloutResult, error) {
	f.requests = append(f.requests, req)
	return &stackrouting.RolloutResult{JobID: fmt.Sprintf("job-%d", len(f.requests))}, nil
}

// Cloud reads the owner's home for a domain and attaches with exactly that
// answer; a home that is set up keeps its address (platform-k27lv4).
func TestCloudDomainHandoverNamesOneHomeAndKeepsFixedAddresses(t *testing.T) {
	const secret, domain = "cloud-handover-test-secret", "example.com"
	t.Setenv("STACK_CONTROL_PLANE_SECRET", secret)
	now := time.Now().UTC()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": cloudServiceIssuer, "aud": cloudServiceAudience, "sub": "auth0|owner", "org_id": "tenant-1",
		"scopes": []string{stackDomainAttachScope}, "exp": now.Add(time.Minute).Unix(),
	}).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	stackAt := func(id, owner, status, base string) controlplane.CreateStackRequest {
		return controlplane.CreateStackRequest{ID: id, TenantID: "tenant-1", OwnerSubjectID: owner, Name: id, Status: status,
			Config: map[string]any{"stack_spec_v2": map[string]any{"network": map[string]any{"domain": map[string]any{"base": base}}}}}
	}
	for name, tc := range map[string]struct {
		stacks []controlplane.CreateStackRequest
		status int
		reason string
	}{
		"no home":              {nil, http.StatusNotFound, "home_pending"},
		"another owner's home": {[]controlplane.CreateStackRequest{stackAt("s1", "auth0|other", "pending", "kombify.me")}, http.StatusNotFound, "home_pending"},
		"one home":             {[]controlplane.CreateStackRequest{stackAt("s1", "auth0|owner", "pending", "kombify.me")}, http.StatusOK, ""},
		"home at this address": {[]controlplane.CreateStackRequest{stackAt("s1", "auth0|owner", "running", domain)}, http.StatusOK, ""},
		"home that is set up":  {[]controlplane.CreateStackRequest{stackAt("s1", "auth0|owner", "running", "abc.kombify.me")}, http.StatusOK, ""},
		"home that failed":     {[]controlplane.CreateStackRequest{stackAt("s1", "auth0|owner", "error", "kombify.me")}, http.StatusConflict, "home_address_fixed"},
		"several homes": {[]controlplane.CreateStackRequest{
			stackAt("s1", "auth0|owner", "pending", "kombify.me"), stackAt("s2", "auth0|owner", "pending", "kombify.me"),
		}, http.StatusConflict, "home_choice_required"},
	} {
		t.Run(name, func(t *testing.T) {
			store := controlplane.NewMemoryStore()
			var leases fakeRoutingLeases
			for _, req := range tc.stacks {
				if _, err := store.CreateStack(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				leases = append(leases, vmlease.Lease{
					ID: vmlease.LeaseID("lease-" + req.ID), Subject: vmlease.Subject{Kind: vmlease.SubjectUser, ID: req.OwnerSubjectID, OrgID: "tenant-1"},
					Resource: vmlease.ResourceRef{ProviderID: "centron-managed"}, BillingMode: vmlease.BillingModeSubscription,
					LifecycleClass: vmlease.LifecycleClassSubscription, RestartPolicy: vmlease.RestartPolicyOnUnexpectedStop, RecreatePolicy: vmlease.RecreatePolicyManual,
					DesiredState: vmlease.DesiredStateRunning, ValidFrom: now.Add(-time.Hour), ValidUntil: now.Add(time.Hour),
					Metadata: map[string]string{"stack_id": req.ID, "runtime_lane": "monthly-runtime", "role": "foundation", "runtime_public_ip": "203.0.113.7"},
				})
			}
			dispatch := &fakeRoutingDispatch{}
			h := crudRouteHandlers{stackStore: store, serverStore: store, routingStore: stackrouting.NewMemoryStore(), routingLeases: leases, routingDispatch: dispatch}
			call := func(method, path, body string, headers map[string]string, handler func(*httpx.Event) error) (int, map[string]any) {
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				for key, value := range headers {
					req.Header.Set(key, value)
				}
				rec := httptest.NewRecorder()
				if err := handler(&httpx.Event{Request: req, Response: rec}); err != nil {
					t.Fatal(err)
				}
				var out map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					t.Fatalf("body %q: %v", rec.Body.String(), err)
				}
				return rec.Code, out
			}
			status, out := call(http.MethodGet, "/api/internal/stacks/domain-target?domain="+domain, "", nil, h.stackDomainTarget)
			if status != tc.status {
				t.Fatalf("status = %d %v, want %d", status, out, tc.status)
			}
			if tc.reason != "" {
				failure, _ := out["error"].(map[string]any)
				details, _ := failure["details"].(map[string]any)
				if details[detailsKeyReasonCode] != tc.reason {
					t.Fatalf("error = %v, want %s", failure, tc.reason)
				}
				if tc.reason == "home_address_fixed" {
					body := fmt.Sprintf(`{"stack_id":"s1","server_id":%q,"lease_id":"lease-s1","domain":%q,"dns_provider":"external","source":"byod"}`,
						runtimeidentity.LeaseServerID("lease-s1"), domain)
					if status, out = call(http.MethodPost, "/api/internal/stacks/domain-attach", body, map[string]string{"Idempotency-Key": "k"}, h.attachDomainToStack); status != http.StatusConflict {
						t.Fatalf("attach = %d %v", status, out)
					}
					if _, err := h.routingStore.Get(t.Context(), "tenant-1", "s1"); !errors.Is(err, stackrouting.ErrNotFound) || len(dispatch.requests) != 0 {
						t.Fatalf("a refused domain was saved or rolled out: %v %v", err, dispatch.requests)
					}
				}
				return
			}
			target, _ := out["data"].(map[string]any)
			if target["ingress_ip"] != "203.0.113.7" || target["stack_id"] != "s1" {
				t.Fatalf("target = %v", target)
			}
			target["domain"], target["dns_provider"], target["source"] = domain, "external", "byod"
			body, _ := json.Marshal(target)
			headers := map[string]string{"Idempotency-Key": "k", "If-Match": `"0"`}
			if status, out = call(http.MethodPost, "/api/internal/stacks/domain-attach", string(body), headers, h.attachDomainToStack); status != http.StatusAccepted {
				t.Fatalf("attach = %d %v", status, out)
			}
			if status, out = call(http.MethodGet, "/api/internal/stacks/domain-target?domain="+domain, "", nil, h.stackDomainTarget); status != http.StatusOK {
				t.Fatalf("read after attach = %d %v", status, out)
			}
			if target, _ = out["data"].(map[string]any); target["rollout_job_id"] != "job-1" || target["revision"] != float64(1) || target["rollout_status"] != stackrouting.RolloutPending || len(dispatch.requests) != 1 {
				t.Fatalf("after attach: %v, %d rollouts", target, len(dispatch.requests))
			}
			// A failed rollout is told as such and may be asked for again; only a
			// new key starts it.
			if _, err := h.routingStore.MarkRolloutFinished(t.Context(), "tenant-1", "s1", 1, "job-1", stackrouting.RolloutFailed, stackrouting.ReasonRolloutFailed); err != nil {
				t.Fatal(err)
			}
			if status, out = call(http.MethodGet, "/api/internal/stacks/domain-target?domain="+domain, "", nil, h.stackDomainTarget); status != http.StatusOK {
				t.Fatalf("read after a failed rollout = %d %v", status, out)
			}
			if target, _ = out["data"].(map[string]any); target["rollout_status"] != stackrouting.RolloutFailed {
				t.Fatalf("after a failed rollout: %v", target)
			}
			headers = map[string]string{"Idempotency-Key": "k", "If-Match": `"1"`}
			if status, out = call(http.MethodPost, "/api/internal/stacks/domain-attach", string(body), headers, h.attachDomainToStack); len(dispatch.requests) != 1 {
				t.Fatalf("the same key started a second rollout: %d %v", status, out)
			}
			headers["Idempotency-Key"] = "k2"
			if status, out = call(http.MethodPost, "/api/internal/stacks/domain-attach", string(body), headers, h.attachDomainToStack); status != http.StatusAccepted || len(dispatch.requests) != 2 {
				t.Fatalf("retry with a new key = %d %v, %d rollouts", status, out, len(dispatch.requests))
			}
		})
	}
}

// changingRoutingStore answers one read and then lets another request save first.
type changingRoutingStore struct {
	stackrouting.Store
	between func()
}

func (s *changingRoutingStore) Get(ctx context.Context, tenantID, stackID string) (*stackrouting.DesiredState, error) {
	state, err := s.Store.Get(ctx, tenantID, stackID)
	if between := s.between; between != nil {
		s.between = nil
		between()
	}
	return state, err
}

// A saved domain fixes no address: until a rollout accepted it the owner may
// correct it (platform-k27lv4).
func TestRoutingDomainCanBeCorrectedUntilARolloutAcceptedIt(t *testing.T) {
	now := time.Now().UTC()
	setup := func(t *testing.T) (stackrouting.Service, *fakeRoutingDispatch, func(domain, key string, rollout bool) (*stackrouting.View, error)) {
		store := controlplane.NewMemoryStore()
		if _, err := store.CreateStack(t.Context(), controlplane.CreateStackRequest{ID: "s1", TenantID: "tenant-1", OwnerSubjectID: "auth0|owner", Name: "s1", Status: "pending",
			Config: map[string]any{"stack_spec_v2": map[string]any{"network": map[string]any{"domain": map[string]any{"base": "kombify.me"}}}}}); err != nil {
			t.Fatal(err)
		}
		dispatch := &fakeRoutingDispatch{}
		service := stackrouting.Service{Stacks: store, Servers: store, Store: stackrouting.NewMemoryStore(), Dispatcher: dispatch, Leases: fakeRoutingLeases{{
			ID: "lease-s1", Subject: vmlease.Subject{Kind: vmlease.SubjectUser, ID: "auth0|owner", OrgID: "tenant-1"},
			Resource: vmlease.ResourceRef{ProviderID: "centron-managed"}, BillingMode: vmlease.BillingModeSubscription,
			LifecycleClass: vmlease.LifecycleClassSubscription, RestartPolicy: vmlease.RestartPolicyOnUnexpectedStop, RecreatePolicy: vmlease.RecreatePolicyManual,
			DesiredState: vmlease.DesiredStateRunning, ValidFrom: now.Add(-time.Hour), ValidUntil: now.Add(time.Hour),
			Metadata: map[string]string{"stack_id": "s1", "runtime_lane": "monthly-runtime", "role": "foundation", "runtime_public_ip": "203.0.113.7"},
		}}}
		put := func(domain, key string, rollout bool) (*stackrouting.View, error) {
			return service.Ensure(t.Context(), stackrouting.Principal{TenantID: "tenant-1", OwnerSubjectID: "auth0|owner"}, "s1", stackrouting.EnsureInput{
				ServerID: runtimeidentity.LeaseServerID("lease-s1"), LeaseID: "lease-s1", Domain: domain, EnsureRollout: rollout,
				Provenance: stackrouting.Provenance{Source: "byod", DNSProvider: "external"},
			}, stackrouting.MutationOptions{IdempotencyKey: key})
		}
		return service, dispatch, put
	}

	t.Run("corrected before any rollout, fixed after one", func(t *testing.T) {
		service, dispatch, put := setup(t)
		if view, err := put("a.example", "k1", false); err != nil || view.Desired.Revision != 1 {
			t.Fatalf("save a.example = %+v, %v", view, err)
		}
		if view, err := put("b.example", "k2", false); err != nil || view.Desired.Revision != 2 || view.Desired.Domain != "b.example" || len(dispatch.requests) != 0 {
			t.Fatalf("correct to b.example = %+v, %v, %d rollouts", view, err, len(dispatch.requests))
		}
		if view, err := put("b.example", "k3", true); err != nil || view.Rollout.Status != stackrouting.RolloutPending {
			t.Fatalf("roll out b.example = %+v, %v", view, err)
		}
		if _, err := service.Store.MarkRolloutFinished(t.Context(), "tenant-1", "s1", 2, "job-1", stackrouting.RolloutCompleted, ""); err != nil {
			t.Fatal(err)
		}
		// A custom domain after an accepted rollout is added beside the primary
		// address rather than replacing it (D-2026-12-16-07, platform-do1401).
		if view, err := put("c.example", "k-c.example", false); err != nil || view.Desired.Domain != "b.example" || len(view.Desired.AdditionalDomains) != 1 || view.Desired.AdditionalDomains[0].Domain != "c.example" {
			t.Fatalf("add c.example beside b.example = %+v, %v", view, err)
		}
		// Platform-managed kombify.me names and sign-in domains cannot be added as
		// custom additional domains beside an already set-up home.
		for _, domain := range []string{"x.kombify.me", "kombify.me", "id.kombifyid.com", "lab.home"} {
			if _, err := put(domain, "k-"+domain, false); !errors.Is(err, stackrouting.ErrHomeAddressFixed) {
				t.Fatalf("%s after the rollout = %v, want fixed", domain, err)
			}
		}
	})
	t.Run("a running home is not moved by a routing nobody rolled out", func(t *testing.T) {
		service, dispatch, put := setup(t)
		if _, err := put("a.example", "k1", false); err != nil {
			t.Fatal(err)
		}
		if _, err := service.Stacks.(*controlplane.MemoryStore).UpdateStackRuntime(t.Context(), "tenant-1", "s1", controlplane.RuntimeUpdate{Status: "running"}); err != nil {
			t.Fatal(err)
		}
		if _, err := put("a.example", "k2", true); !errors.Is(err, stackrouting.ErrHomeAddressFixed) || len(dispatch.requests) != 0 {
			t.Fatalf("roll out the saved domain on a running home = %v, %d rollouts, want fixed and none", err, len(dispatch.requests))
		}
	})
	t.Run("a routing saved in between wins", func(t *testing.T) {
		service, _, put := setup(t)
		routing := service.Store
		changing := &changingRoutingStore{Store: routing}
		changing.between = func() {
			if _, err := put("a.example", "k1", false); err != nil {
				t.Error(err)
			}
		}
		service.Store = changing
		_, err := service.Ensure(t.Context(), stackrouting.Principal{TenantID: "tenant-1", OwnerSubjectID: "auth0|owner"}, "s1", stackrouting.EnsureInput{
			ServerID: runtimeidentity.LeaseServerID("lease-s1"), LeaseID: "lease-s1", Domain: "b.example",
			Provenance: stackrouting.Provenance{Source: "byod", DNSProvider: "external"},
		}, stackrouting.MutationOptions{IdempotencyKey: "k2"})
		if !errors.Is(err, stackrouting.ErrRevisionConflict) {
			t.Fatalf("second save = %v, want a revision conflict", err)
		}
		if state, err := routing.Get(t.Context(), "tenant-1", "s1"); err != nil || state.Domain != "a.example" || state.Revision != 1 {
			t.Fatalf("stored = %+v, %v", state, err)
		}
	})
	t.Run("a home keeps its domain while its server is replaced", func(t *testing.T) {
		service, _, put := setup(t)
		if _, err := put("a.example", "k1", true); err != nil {
			t.Fatal(err)
		}
		service.Leases = fakeRoutingLeases{}
		if _, err := service.FindHomeForDomain(t.Context(), stackrouting.Principal{TenantID: "tenant-1", OwnerSubjectID: "auth0|owner"}, "a.example"); !errors.Is(err, stackrouting.ErrHomePending) {
			t.Fatalf("home without its server = %v, want pending", err)
		}
	})
}

// A homelab already set up on a kombify.me address takes one own domain (BYOD)
// and one registered domain (Cloudflare) side by side as additional addresses,
// keeps its kombify.me primary and sign-in hosts intact, and authors
// routes.*.addresses on its canonical v2 StackSpec (platform-do1401).
func TestRunningKombifyHomeTakesOwnAndRegisteredDomainsBesidePrimaryAddress(t *testing.T) {
	now := time.Now().UTC()
	store := controlplane.NewMemoryStore()
	if _, err := store.CreateStack(t.Context(), controlplane.CreateStackRequest{
		ID: "s1", TenantID: "tenant-1", OwnerSubjectID: "auth0|owner", Name: "s1", Status: "running",
		Config: map[string]any{"stack_spec_v2": map[string]any{
			"apiVersion": "stackkit.kombify.dev/v2alpha2",
			"kind":       "StackSpec",
			"kit":        map[string]any{"slug": "cloud-kit"},
			"network":    map[string]any{"domain": map[string]any{"base": "abc.kombify.me"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	dispatch := &fakeRoutingDispatch{}
	routingStore := stackrouting.NewMemoryStore()
	service := stackrouting.Service{
		Stacks: store, Servers: store, Store: routingStore, Dispatcher: dispatch,
		Leases: fakeRoutingLeases{{
			ID: "lease-s1", Subject: vmlease.Subject{Kind: vmlease.SubjectUser, ID: "auth0|owner", OrgID: "tenant-1"},
			Resource: vmlease.ResourceRef{ProviderID: "centron-managed"}, BillingMode: vmlease.BillingModeSubscription,
			LifecycleClass: vmlease.LifecycleClassSubscription, RestartPolicy: vmlease.RestartPolicyOnUnexpectedStop, RecreatePolicy: vmlease.RecreatePolicyManual,
			DesiredState: vmlease.DesiredStateRunning, ValidFrom: now.Add(-time.Hour), ValidUntil: now.Add(time.Hour),
			Metadata: map[string]string{"stack_id": "s1", "runtime_lane": "monthly-runtime", "role": "foundation", "runtime_public_ip": "203.0.113.7"},
		}},
	}
	principal := stackrouting.Principal{TenantID: "tenant-1", OwnerSubjectID: "auth0|owner"}
	serverID := runtimeidentity.LeaseServerID("lease-s1")

	// 1. Connect own (BYOD) domain beside abc.kombify.me.
	home, err := service.FindHomeForDomain(t.Context(), principal, "own.example")
	if err != nil || home.StackID != "s1" || home.Revision != 0 {
		t.Fatalf("FindHomeForDomain(own.example) = %+v, %v", home, err)
	}
	rev0 := home.Revision
	v1, err := service.Ensure(t.Context(), principal, "s1", stackrouting.EnsureInput{
		ServerID: serverID, LeaseID: "lease-s1", Domain: "own.example", EnsureRollout: true, RequireLease: true,
		Provenance: stackrouting.Provenance{Source: "byod", DNSProvider: "external"},
	}, stackrouting.MutationOptions{IdempotencyKey: "k-own-1", ExpectedRevision: &rev0})
	if err != nil {
		t.Fatalf("attach own.example: %v", err)
	}
	if v1.Desired.Domain != "abc.kombify.me" || v1.Desired.Revision != 1 || v1.Rollout.Status != stackrouting.RolloutPending {
		t.Fatalf("after own.example = %+v", v1)
	}
	if got := v1.Desired.AdditionalDomainNames(); len(got) != 1 || got[0] != "own.example" {
		t.Fatalf("additional domains after own.example = %v", got)
	}
	if _, err := routingStore.MarkRolloutFinished(t.Context(), "tenant-1", "s1", 1, "job-1", stackrouting.RolloutCompleted, ""); err != nil {
		t.Fatal(err)
	}

	// 2. Connect registered (Cloudflare) domain beside abc.kombify.me and own.example.
	home2, err := service.FindHomeForDomain(t.Context(), principal, "registered.example")
	if err != nil || home2.StackID != "s1" || home2.Revision != 1 || home2.RolloutStatus != stackrouting.RolloutCompleted {
		t.Fatalf("FindHomeForDomain(registered.example) = %+v, %v", home2, err)
	}
	rev1 := home2.Revision
	v2, err := service.Ensure(t.Context(), principal, "s1", stackrouting.EnsureInput{
		ServerID: serverID, LeaseID: "lease-s1", Domain: "registered.example", EnsureRollout: true, RequireLease: true,
		Provenance: stackrouting.Provenance{Source: "managed_purchase", DNSProvider: "cloudflare", ZoneID: "cf-zone-1"},
	}, stackrouting.MutationOptions{IdempotencyKey: "k-reg-1", ExpectedRevision: &rev1})
	if err != nil {
		t.Fatalf("attach registered.example: %v", err)
	}
	if v2.Desired.Domain != "abc.kombify.me" || v2.Desired.Revision != 2 || len(dispatch.requests) != 2 {
		t.Fatalf("after registered.example = %+v, %d rollouts", v2, len(dispatch.requests))
	}
	if got := v2.Desired.AdditionalDomainNames(); len(got) != 2 || got[0] != "own.example" || got[1] != "registered.example" {
		t.Fatalf("additional domains after registered.example = %v", got)
	}
	if _, err := routingStore.MarkRolloutFinished(t.Context(), "tenant-1", "s1", 2, "job-2", stackrouting.RolloutCompleted, ""); err != nil {
		t.Fatal(err)
	}

	// Re-attaching own.example after completion is an idempotent no-op (no 3rd rollout).
	rev2 := int64(2)
	v3, err := service.Ensure(t.Context(), principal, "s1", stackrouting.EnsureInput{
		ServerID: serverID, LeaseID: "lease-s1", Domain: "own.example", EnsureRollout: true, RequireLease: true,
		Provenance: stackrouting.Provenance{Source: "byod", DNSProvider: "external"},
	}, stackrouting.MutationOptions{IdempotencyKey: "k-own-2", ExpectedRevision: &rev2})
	if err != nil || v3.Desired.Revision != 2 || len(dispatch.requests) != 2 {
		t.Fatalf("re-attach completed own.example = %+v, %v, %d rollouts", v3, err, len(dispatch.requests))
	}

	// 3. Authoring routes.*.addresses onto a canonical v2 Cloud Kit StackSpec keeps
	// network.domain.base and sign-in hosts on abc.kombify.me, adds apex + base.<domain>
	// on Hub and <service>.<domain> on apps.
	spec := map[string]any{
		"apiVersion": "stackkit.kombify.dev/v2alpha2",
		"kind":       "StackSpec",
		"network":    map[string]any{"domain": map[string]any{"base": "abc.kombify.me"}},
		"routes": map[string]any{
			"cloud-hub-public": map[string]any{
				"serviceRef": "base", "moduleRef": "stackkits-cloud-core-standalone-runtime",
				"exposure": "public", "host": "base.abc.kombify.me",
			},
			"cloud-pocketid-public": map[string]any{
				"serviceRef": "id", "moduleRef": "stackkits-cloud-core-standalone-runtime",
				"exposure": "public", "host": "id.abc.kombify.me",
			},
			"cloud-tinyauth-public": map[string]any{
				"serviceRef": "auth", "moduleRef": "stackkits-cloud-core-standalone-runtime",
				"exposure": "public", "host": "auth.abc.kombify.me",
			},
			"photos-public": map[string]any{
				"serviceRef": "photos", "moduleRef": "stackkits-immich-runtime",
				"exposure": "public", "host": "photos.abc.kombify.me",
			},
		},
	}
	stackrouting.ApplyAdditionalDomainsToCanonicalV2(spec, v2.Desired.AdditionalDomainNames())
	routes := spec["routes"].(map[string]any)
	for _, signIn := range []string{"cloud-pocketid-public", "cloud-tinyauth-public"} {
		if _, has := routes[signIn].(map[string]any)["addresses"]; has {
			t.Fatalf("sign-in route %s must not receive additional addresses", signIn)
		}
	}
	hubAddrs, _ := routes["cloud-hub-public"].(map[string]any)["addresses"].([]any)
	wantHub := []string{"base.abc.kombify.me", "own.example", "base.own.example", "registered.example", "base.registered.example"}
	if len(hubAddrs) != len(wantHub) {
		t.Fatalf("hub addresses = %#v, want %v", hubAddrs, wantHub)
	}
	for i, want := range wantHub {
		entry := hubAddrs[i].(map[string]any)
		if entry["host"] != want || entry["primary"] != (i == 0) {
			t.Fatalf("hub address[%d] = %#v, want host=%s primary=%v", i, entry, want, i == 0)
		}
	}
	photoAddrs, _ := routes["photos-public"].(map[string]any)["addresses"].([]any)
	wantPhotos := []string{"photos.abc.kombify.me", "photos.own.example", "photos.registered.example"}
	if len(photoAddrs) != len(wantPhotos) {
		t.Fatalf("photos addresses = %#v, want %v", photoAddrs, wantPhotos)
	}
	for i, want := range wantPhotos {
		entry := photoAddrs[i].(map[string]any)
		if entry["host"] != want || entry["primary"] != (i == 0) {
			t.Fatalf("photos address[%d] = %#v, want host=%s primary=%v", i, entry, want, i == 0)
		}
	}

	// 4. Replaying an earlier idempotency key after a second domain was added
	// returns the original receipt instead of an idempotency conflict.
	replay, err := service.Ensure(t.Context(), principal, "s1", stackrouting.EnsureInput{
		ServerID: serverID, LeaseID: "lease-s1", Domain: "own.example", EnsureRollout: true, RequireLease: true,
		Provenance: stackrouting.Provenance{Source: "byod", DNSProvider: "external"},
	}, stackrouting.MutationOptions{IdempotencyKey: "k-own-1"})
	if err != nil || !replay.IdempotentReplay || replay.Desired.Revision != 1 {
		t.Fatalf("replay k-own-1 after revision 2 = %+v, %v", replay, err)
	}
}

// A normally founded managed Cloud home keeps network.domain.base="kombify.me"
// in stack_spec_v2 and records its bound install zone in RuntimeSummary; it
// still takes own and registered domains beside that zone, refuses overlapping
// subdomains, preserves x.kombify.me recovery for unallocated placeholder homes,
// and defers routes.*.addresses authoring while base is still the placeholder
// kombify.me (platform-do1401).
func TestPlaceholderKombifyHomeAndOverlapAndRecoveryGuards(t *testing.T) {
	now := time.Now().UTC()
	principal := stackrouting.Principal{TenantID: "tenant-1", OwnerSubjectID: "auth0|owner"}
	serverID := runtimeidentity.LeaseServerID("lease-s1")
	makeService := func(t *testing.T, status, base string, runtimeSummary map[string]any) (stackrouting.Service, *fakeRoutingDispatch) {
		t.Helper()
		store := controlplane.NewMemoryStore()
		if _, err := store.CreateStack(t.Context(), controlplane.CreateStackRequest{
			ID: "s1", TenantID: "tenant-1", OwnerSubjectID: "auth0|owner", Name: "s1", Status: status,
			Config: map[string]any{"stack_spec_v2": map[string]any{
				"network": map[string]any{"domain": map[string]any{"base": base}},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if runtimeSummary != nil {
			if _, err := store.UpdateStackRuntime(t.Context(), "tenant-1", "s1", controlplane.RuntimeUpdate{
				Status: status, RuntimeSummary: runtimeSummary,
			}); err != nil {
				t.Fatal(err)
			}
		}
		dispatch := &fakeRoutingDispatch{}
		return stackrouting.Service{
			Stacks: store, Servers: store, Store: stackrouting.NewMemoryStore(), Dispatcher: dispatch,
			Leases: fakeRoutingLeases{{
				ID: "lease-s1", Subject: vmlease.Subject{Kind: vmlease.SubjectUser, ID: "auth0|owner", OrgID: "tenant-1"},
				Resource: vmlease.ResourceRef{ProviderID: "centron-managed"}, BillingMode: vmlease.BillingModeSubscription,
				LifecycleClass: vmlease.LifecycleClassSubscription, RestartPolicy: vmlease.RestartPolicyOnUnexpectedStop, RecreatePolicy: vmlease.RecreatePolicyManual,
				DesiredState: vmlease.DesiredStateRunning, ValidFrom: now.Add(-time.Hour), ValidUntil: now.Add(time.Hour),
				Metadata: map[string]string{"stack_id": "s1", "runtime_lane": "monthly-runtime", "role": "foundation", "runtime_public_ip": "203.0.113.7"},
			}},
		}, dispatch
	}

	t.Run("running home with placeholder base and RuntimeSummary zone takes own and registered domains", func(t *testing.T) {
		service, _ := makeService(t, "running", "kombify.me", map[string]any{"kombify_me_address_zone": "abc.kombify.me"})
		home, err := service.FindHomeForDomain(t.Context(), principal, "own.example")
		if err != nil || home.StackID != "s1" {
			t.Fatalf("FindHomeForDomain(own.example) on placeholder+zone home = %+v, %v", home, err)
		}
		view, err := service.Ensure(t.Context(), principal, "s1", stackrouting.EnsureInput{
			ServerID: serverID, LeaseID: "lease-s1", Domain: "own.example", EnsureRollout: true, RequireLease: true,
			Provenance: stackrouting.Provenance{Source: "byod", DNSProvider: "external"},
		}, stackrouting.MutationOptions{IdempotencyKey: "k1"})
		if err != nil || view.Desired.Domain != "abc.kombify.me" || len(view.Desired.AdditionalDomains) != 1 || view.Desired.AdditionalDomains[0].Domain != "own.example" {
			t.Fatalf("Ensure(own.example) on placeholder+zone home = %+v, %v", view, err)
		}
		// Placeholder v2 spec must not receive unaligned base.kombify.me addresses
		// before address bind runs; v1 handoff preserves kombify.me and carries
		// routing_additional_domains.
		placeholderSpec := map[string]any{
			"apiVersion": "stackkit.kombify.dev/v2alpha2",
			"kind":       "StackSpec",
			"network":    map[string]any{"domain": map[string]any{"base": "kombify.me"}},
			"routes": map[string]any{
				"cloud-hub-public": map[string]any{"serviceRef": "base", "exposure": "public", "host": "base.kombify.me"},
			},
		}
		stackrouting.ApplyAdditionalDomainsToCanonicalV2(placeholderSpec, view.Desired.AdditionalDomainNames())
		if _, has := placeholderSpec["routes"].(map[string]any)["cloud-hub-public"].(map[string]any)["addresses"]; has {
			t.Fatal("placeholder kombify.me spec must not receive routes.*.addresses before address bind")
		}
		v1Overlay, err := stackrouting.ApplyToStackSpecBytes([]byte("domain: kombify.me\nmetadata:\n  address_mode: kombify-me\n  kombify_me_address_zone: abc.kombify.me\n"), &view.Desired)
		if err != nil {
			t.Fatalf("ApplyToStackSpecBytes(v1 placeholder+additional): %v", err)
		}
		if !strings.Contains(string(v1Overlay), "routing_additional_domains: own.example") || !strings.Contains(string(v1Overlay), "address_mode: kombify-me") {
			t.Fatalf("v1 overlay lost kombify-me metadata or additional domains:\n%s", string(v1Overlay))
		}
	})

	t.Run("overlapping subdomains of primary or additional domains are refused with ErrInvalid", func(t *testing.T) {
		service, _ := makeService(t, "running", "b.example", nil)
		for _, bad := range []string{"photos.b.example", "id.b.example", "sub.photos.b.example"} {
			if _, err := service.FindHomeForDomain(t.Context(), principal, bad); !errors.Is(err, stackrouting.ErrInvalid) {
				t.Fatalf("FindHomeForDomain(%s) = %v, want ErrInvalid", bad, err)
			}
			if _, err := service.Ensure(t.Context(), principal, "s1", stackrouting.EnsureInput{
				ServerID: serverID, LeaseID: "lease-s1", Domain: bad, EnsureRollout: false, RequireLease: true,
				Provenance: stackrouting.Provenance{Source: "byod", DNSProvider: "external"},
			}, stackrouting.MutationOptions{IdempotencyKey: "k-" + bad}); !errors.Is(err, stackrouting.ErrInvalid) {
				t.Fatalf("Ensure(%s) = %v, want ErrInvalid", bad, err)
			}
		}
		// Add own.example, then refuse sub.own.example.
		if _, err := service.Ensure(t.Context(), principal, "s1", stackrouting.EnsureInput{
			ServerID: serverID, LeaseID: "lease-s1", Domain: "own.example", EnsureRollout: false, RequireLease: true,
			Provenance: stackrouting.Provenance{Source: "byod", DNSProvider: "external"},
		}, stackrouting.MutationOptions{IdempotencyKey: "k-own"}); err != nil {
			t.Fatalf("Ensure(own.example): %v", err)
		}
		if _, err := service.Ensure(t.Context(), principal, "s1", stackrouting.EnsureInput{
			ServerID: serverID, LeaseID: "lease-s1", Domain: "sub.own.example", EnsureRollout: false, RequireLease: true,
			Provenance: stackrouting.Provenance{Source: "byod", DNSProvider: "external"},
		}, stackrouting.MutationOptions{IdempotencyKey: "k-sub-own"}); !errors.Is(err, stackrouting.ErrInvalid) {
			t.Fatalf("Ensure(sub.own.example) = %v, want ErrInvalid", err)
		}
	})

	t.Run("unallocated placeholder home still allows x.kombify.me recovery and writes it to handoff", func(t *testing.T) {
		service, _ := makeService(t, "error", "kombify.me", nil)
		home, err := service.FindHomeForDomain(t.Context(), principal, "x.kombify.me")
		if err != nil || home.StackID != "s1" {
			t.Fatalf("FindHomeForDomain(x.kombify.me) on unallocated error home = %+v, %v", home, err)
		}
		view, err := service.Ensure(t.Context(), principal, "s1", stackrouting.EnsureInput{
			ServerID: serverID, LeaseID: "lease-s1", Domain: "x.kombify.me", EnsureRollout: false, RequireLease: true,
			Provenance: stackrouting.Provenance{Source: "kombify_me", DNSProvider: "kombify"},
		}, stackrouting.MutationOptions{IdempotencyKey: "k-zone"})
		if err != nil || view.Desired.Domain != "x.kombify.me" {
			t.Fatalf("Ensure(x.kombify.me) = %+v, %v", view, err)
		}
		v1Overlay, err := stackrouting.ApplyToStackSpecBytes([]byte("domain: kombify.me\n"), &view.Desired)
		if err != nil {
			t.Fatalf("ApplyToStackSpecBytes(x.kombify.me): %v", err)
		}
		if !strings.Contains(string(v1Overlay), "domain: x.kombify.me") {
			t.Fatalf("v1 overlay dropped x.kombify.me:\n%s", string(v1Overlay))
		}
	})
}

func TestAssignWizardInstallZoneAllowsIdempotentRetryAfterHomeOnly(t *testing.T) {
	makeRun := func(config map[string]any) *wizardRunState {
		return &wizardRunState{
			tenantID: "t1",
			ownerID:  "owner-1",
			runID:    "run-1",
			resumeStack: &controlplane.Stack{
				ID:     "stack-1",
				Config: config,
			},
			request: wizardRunRequest{
				Intent: specv2.WizardIntent{
					KitAssignment: specv2.KitAssignment{Mode: specv2.KitAssignmentFound, KitSlug: specv2.KitSlugBasement},
					Access:        specv2.AccessIntent{Mode: specv2.AccessModeRemotePrivate},
					Server:        specv2.ServerIntent{Transport: specv2.TransportHypervisor},
				},
			},
		}
	}
	labHomeSpec := map[string]any{
		"network": map[string]any{"domain": map[string]any{"base": "lab.home"}},
	}

	// Switched from pending_home_address to home_only -> idempotent retry succeeds and preserves local-only mode.
	rec := httptest.NewRecorder()
	e := &httpx.Event{Request: httptest.NewRequest(http.MethodPost, "/api/v1/wizard/runs", nil), Response: rec}
	run := makeRun(map[string]any{
		stackConfigKeySpecV2:                     labHomeSpec,
		jobs.PendingHomeAddressHomeOnlyConfigKey: true,
	})
	if handled := (wizardRunHandlers{}).assignWizardInstallZone(e, run); handled {
		t.Fatalf("idempotent retry after home_only was rejected: %d %s", rec.Code, rec.Body.String())
	}
	if run.request.Intent.Access.Mode != specv2.AccessModeLocal || run.pendingHomeAddress {
		t.Fatalf("retry intent = (%q, pending=%v), want (local, false)", run.request.Intent.Access.Mode, run.pendingHomeAddress)
	}

	// Ordinary lab.home stack without home_only switch marker still fails closed with 409 conflict.
	recConflict := httptest.NewRecorder()
	eConflict := &httpx.Event{Request: httptest.NewRequest(http.MethodPost, "/api/v1/wizard/runs", nil), Response: recConflict}
	runConflict := makeRun(map[string]any{
		stackConfigKeySpecV2: labHomeSpec,
	})
	if handled := (wizardRunHandlers{}).assignWizardInstallZone(eConflict, runConflict); !handled {
		t.Fatal("ordinary lab.home stack was not rejected on remote retry")
	}
	if recConflict.Code != http.StatusConflict || !strings.Contains(recConflict.Body.String(), "wizard_identity_origin_conflict") {
		t.Fatalf("ordinary lab.home conflict = (%d, %s), want 409 wizard_identity_origin_conflict", recConflict.Code, recConflict.Body.String())
	}
}
