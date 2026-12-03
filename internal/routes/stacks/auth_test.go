package stacks

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/readcoalesce"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/specv2"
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
			monthlyruntime.FeatureHomelabManagedRuntimeIONOS:    true,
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
			monthlyruntime.FeatureHomelabManagedRuntimeIONOS:    true,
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
			monthlyruntime.FeatureHomelabManagedRuntimeIONOS:    true,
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

	t.Run("disabled IONOS base managed runtime entitlement on resume returns 403", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		features := wizardRunFeatureMap{
			monthlyruntime.FeatureHomelabManagedRuntime:         true,
			monthlyruntime.FeatureHomelabManagedRuntimeCloudKit: true,
			monthlyruntime.FeatureHomelabManagedRuntimeIONOS:    false,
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
			monthlyruntime.FeatureHomelabManagedRuntimeIONOS:    true,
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
	// A settled stack whose identity policy loses and regains its opt-in, and
	// a new public route on an opted-in policy, both publish privileged reach.
	identityBase := map[string]any{"access": map[string]any{"identity": map[string]any{"exposure": "public", "privilege": "sign-in", "authentication": "human"}}}
	identityOptIn := map[string]any{"access": map[string]any{"identity": map[string]any{"exposure": "public", "privilege": "sign-in", "authentication": "human", "ownerRemoteOptIn": true}}}
	if choices := specv2.ClassifyPrivilegedRouteSettlement(identityBase, identityOptIn); choices["identity"] != specv2.PrivilegedRouteKeepRemote {
		t.Fatalf("identity administration opt-in not classified: %v", choices)
	}
	newPublicRoute := map[string]any{"access": keepRemote["access"], "routes": map[string]any{
		"cloud-hub-public":   map[string]any{"accessPolicyRef": "cloud-public-admin", "host": "base.example.test"},
		"cloud-admin-second": map[string]any{"accessPolicyRef": "cloud-public-admin", "host": "admin2.example.test", "exposure": "public"},
	}}
	if choices := specv2.ClassifyPrivilegedRouteSettlement(keepRemote, newPublicRoute); choices["cloud-public-admin"] != specv2.PrivilegedRouteKeepRemote {
		t.Fatalf("new public route on an opted-in policy not classified: %v", choices)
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
		{"agent opts identity administration in", config.ModeSaaS, &agent, identityOptIn, reasonPrivilegedRoutePersonOnly},
		{"agent publishes an opted-in policy on a new route", config.ModeSaaS, &agent, newPublicRoute, reasonPrivilegedRoutePersonOnly},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			if test.claims != nil {
				ctx = middleware.WithVerifiedStepUp(ctx, *test.claims)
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

// After the owner approved a settlement, the committed spec is that
// settlement. A retry that replays it (no candidate, or the same one) is still
// the owner's decision: an agent is refused, and keeping remote reach needs
// the fresh second factor again.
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
	raw, err := json.Marshal(settled)
	if err != nil {
		t.Fatal(err)
	}
	stackConfig := map[string]any{
		"stack_spec_v2":                      settled,
		"privileged_route_settlement_sha256": fmt.Sprintf("sha256:%x", sha256.Sum256(raw)),
	}
	if !orchestrator.ApprovedPrivilegedRouteSettlement(stackConfig, nil) || !orchestrator.ApprovedPrivilegedRouteSettlement(stackConfig, settled) {
		t.Fatal("a replay of the recorded settlement was not recognised")
	}
	if orchestrator.ApprovedPrivilegedRouteSettlement(map[string]any{"stack_spec_v2": settled}, nil) {
		t.Fatal("a stack without a recorded settlement counted as a replay")
	}
	person := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeUser}
	freshPerson := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeUser, ACR: middleware.ACRMultiFactor, AuthTime: time.Now().UTC()}
	agent := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeAgent, AgentID: "ainst-1"}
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
			ctx := middleware.WithVerifiedStepUp(context.Background(), test.claims)
			e := &httpx.Event{Request: httptest.NewRequest(http.MethodPost, "/api/v1/stacks/s/retry-rollout", nil).WithContext(ctx), Response: rec}
			err := (crudRouteHandlers{deploymentMode: config.ModeSaaS}).admitApprovedPrivilegedRouteSettlementReplay(e, settled)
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
