package monthlyruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/edgeauth/edgeauthtest"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
)

func TestManagedRuntimeCapacityPolicyRejectsInvalidConstruction(t *testing.T) {
	for name, authority := range map[string]CapacityAuthority{
		"caller-selected authority":             CapacityAuthority("caller-selected"),
		"signed authority without entitlements": CapacityAuthoritySignedEdge,
	} {
		t.Run(name, func(t *testing.T) {
			resolver, err := NewManagedRuntimeCapacityPolicy(authority, nil)
			if !errors.Is(err, ErrCapacityPolicyInvalidConfiguration) || resolver != nil {
				t.Fatalf("resolver=%#v error=%v, want fail-closed invalid configuration", resolver, err)
			}
		})
	}
}

func TestSignedManagedRuntimeCapacityPolicyResolvesLimitedBudget(t *testing.T) {
	resolver := newCapacityPolicyForTest(t, CapacityAuthoritySignedEdge)
	grant, err := resolver.ResolveCapacity(signedCapacityContext(t, ProviderIONOS, json.RawMessage(`{"managed_servers":{"mode":"limited","limit":3}}`)), CapacityPolicyRequest{
		TenantID: " tenant-1 ", OwnerSubjectID: " owner-1 ", ProviderID: ProviderIONOS,
	})
	if err != nil {
		t.Fatalf("ResolveCapacity: %v", err)
	}
	want := CapacityGrant{
		ScopeKind: CapacityScopeKindOwnerSubject, ScopeID: "owner-1",
		Mode: CapacityModeLimited, Limit: 3, DecisionSource: CapacityDecisionSourceSignedRuntimeBudget,
	}
	if grant != want {
		t.Fatalf("grant=%#v, want %#v", grant, want)
	}
}

func TestSignedManagedRuntimeCapacityPolicyRequiresCommercialEntitlements(t *testing.T) {
	resolver, err := NewManagedRuntimeCapacityPolicy(CapacityAuthoritySignedEdge, func(_ context.Context, entitlement string) (bool, error) {
		return entitlement == FeatureHomelabManagedRuntime, nil
	})
	if err != nil {
		t.Fatalf("NewManagedRuntimeCapacityPolicy: %v", err)
	}
	ctx := signedCapacityContext(t, ProviderIONOS, json.RawMessage(`{"managed_servers":{"mode":"limited","limit":3}}`))
	_, err = resolver.ResolveCapacity(ctx, CapacityPolicyRequest{
		TenantID: "tenant-1", OwnerSubjectID: "owner-1", ProviderID: ProviderIONOS,
	})
	var denial *CapacityPolicyDenialError
	if !errors.As(err, &denial) || denial == nil || len(denial.MissingFeatures) == 0 {
		t.Fatalf("error=%v, want missing signed provider entitlement denial", err)
	}
}

func TestSignedManagedRuntimeCapacityPolicyResolvesOnlyExplicitUnlimitedMode(t *testing.T) {
	resolver := newCapacityPolicyForTest(t, CapacityAuthoritySignedEdge)
	grant, err := resolver.ResolveCapacity(signedCapacityContext(t, ProviderCentron, json.RawMessage(`{"managed_servers":{"mode":"unlimited"}}`)), CapacityPolicyRequest{
		TenantID: "tenant-1", OwnerSubjectID: "owner-1", ProviderID: ProviderCentron,
	})
	if err != nil {
		t.Fatalf("ResolveCapacity: %v", err)
	}
	if grant.Mode != CapacityModeUnlimited || grant.Limit != 0 || grant.DecisionSource != CapacityDecisionSourceSignedRuntimeBudget {
		t.Fatalf("grant=%#v, want explicit signed unlimited", grant)
	}
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{}`),
		json.RawMessage(`{"managed_servers":null}`),
		json.RawMessage(`{"managed_servers":{"mode":"limited","limit":-1}}`),
		json.RawMessage(`{"managed_servers":{"mode":"limited","limit":3.5}}`),
		json.RawMessage(`{"managed_servers":{"mode":"unlimited","limit":3}}`),
		json.RawMessage(`{"managed_servers":{"mode":"unknown"}}`),
		json.RawMessage(`{"managed_servers":{"mode":"limited","limit":3,"caller":true}}`),
		json.RawMessage(`{"managed_servers":{"mode":"limited","limit":3},"override":true}`),
		json.RawMessage(`{"managed_servers":true}`),
	} {
		if _, err := resolver.ResolveCapacity(signedCapacityContext(t, ProviderCentron, raw), CapacityPolicyRequest{
			TenantID: "tenant-1", OwnerSubjectID: "owner-1", ProviderID: ProviderCentron,
		}); !errors.Is(err, ErrCapacityPolicyAuthorityUnavailable) {
			t.Fatalf("budget=%s error=%v, want fail-closed", raw, err)
		}
	}
}

func TestSignedManagedRuntimeCapacityPolicyRejectsUnverifiedOrMismatchedDecision(t *testing.T) {
	validRequest := CapacityPolicyRequest{TenantID: "tenant-1", OwnerSubjectID: "owner-1", ProviderID: ProviderIONOS}
	validBudget := json.RawMessage(`{"managed_servers":{"mode":"limited","limit":3}}`)
	for _, test := range []struct {
		name           string
		contextFactory func(*testing.T) context.Context
		request        CapacityPolicyRequest
	}{
		{name: "missing verified decision", contextFactory: func(t *testing.T) context.Context { return t.Context() }},
		{
			name: "application-constructed budget",
			contextFactory: func(t *testing.T) context.Context {
				return edgeauth.FlagsToContext(t.Context(), edgeauth.FlagSet{Budgets: map[string]json.RawMessage{
					CapacityBudgetCloudRuntimeCredits: json.RawMessage(`{"managed_servers":{"mode":"unlimited"}}`),
				}})
			},
		},
		{name: "tenant transplant", request: CapacityPolicyRequest{TenantID: "tenant-other", OwnerSubjectID: "owner-1", ProviderID: ProviderIONOS}},
		{name: "owner transplant", request: CapacityPolicyRequest{TenantID: "tenant-1", OwnerSubjectID: "owner-other", ProviderID: ProviderIONOS}},
		{
			name: "mutated verified decision",
			contextFactory: func(t *testing.T) context.Context {
				ctx := signedCapacityContext(t, ProviderIONOS, validBudget)
				decisions, ok := edgeauth.FlagsFromContext(ctx)
				if !ok {
					t.Fatal("verified decision missing from test context")
				}
				decisions.Budgets[CapacityBudgetCloudRuntimeCredits] = json.RawMessage(`{"managed_servers":{"mode":"unlimited"}}`)
				return edgeauth.FlagsToContext(t.Context(), decisions)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var ctx context.Context
			if test.contextFactory != nil {
				ctx = test.contextFactory(t)
			} else {
				ctx = signedCapacityContext(t, ProviderIONOS, validBudget)
			}
			request := test.request
			if request.TenantID == "" {
				request = validRequest
			}
			resolver := newCapacityPolicyForTest(t, CapacityAuthoritySignedEdge)
			if _, err := resolver.ResolveCapacity(ctx, request); !errors.Is(err, ErrCapacityPolicyAuthorityUnavailable) {
				t.Fatalf("ResolveCapacity error = %v, want ErrCapacityPolicyAuthorityUnavailable", err)
			}
		})
	}
}

func TestSelfHostManagedRuntimeCapacityPolicyIsConstructionFixedUnlimited(t *testing.T) {
	resolver := newCapacityPolicyForTest(t, CapacityAuthoritySelfHostOSS)
	grant, err := resolver.ResolveCapacity(t.Context(), CapacityPolicyRequest{
		TenantID: "tenant-1", OwnerSubjectID: "owner-1", ProviderID: ProviderIONOS,
	})
	if err != nil {
		t.Fatalf("ResolveCapacity: %v", err)
	}
	if grant.Mode != CapacityModeUnlimited || grant.Limit != 0 || grant.DecisionSource != CapacityDecisionSourceSelfHostManifest {
		t.Fatalf("grant=%#v, want static self-host unlimited", grant)
	}
}

func TestManagedRuntimeCapacityPolicyRejectsInvalidRequest(t *testing.T) {
	resolver := newCapacityPolicyForTest(t, CapacityAuthoritySelfHostOSS)
	for _, request := range []CapacityPolicyRequest{
		{OwnerSubjectID: "owner-1", ProviderID: ProviderIONOS},
		{TenantID: "tenant-1", ProviderID: ProviderIONOS},
		{TenantID: "tenant-1", OwnerSubjectID: "owner-1", ProviderID: "ionos-managed"},
	} {
		if _, err := resolver.ResolveCapacity(t.Context(), request); !errors.Is(err, ErrCapacityPolicyInvalidRequest) {
			t.Fatalf("request=%#v error=%v, want invalid request", request, err)
		}
	}
}

func TestNilManagedRuntimeCapacityPolicyFailsClosed(t *testing.T) {
	var policy *managedRuntimeCapacityPolicy
	if _, err := policy.ResolveCapacity(t.Context(), CapacityPolicyRequest{
		TenantID: "tenant-1", OwnerSubjectID: "owner-1", ProviderID: ProviderIONOS,
	}); !errors.Is(err, ErrCapacityPolicyInvalidConfiguration) {
		t.Fatalf("error=%v, want invalid configuration", err)
	}
}

func newCapacityPolicyForTest(t *testing.T, authority CapacityAuthority) CapacityPolicyResolver {
	t.Helper()
	var entitlements CommercialEntitlementResolver
	if authority == CapacityAuthoritySignedEdge {
		entitlements = func(context.Context, string) (bool, error) { return true, nil }
	}
	resolver, err := NewManagedRuntimeCapacityPolicy(authority, entitlements)
	if err != nil {
		t.Fatalf("NewManagedRuntimeCapacityPolicy: %v", err)
	}
	return resolver
}

func signedCapacityContext(t *testing.T, providerID string, budget json.RawMessage) context.Context {
	t.Helper()
	const (
		edgeSecret  = "edge-secret"
		flagsSecret = "flags-secret"
	)
	now := time.Now().UTC().Truncate(time.Second)
	signedPath := "/api/v1/stacks/stack-1/managed-runtimes?provider=" + providerID
	r, err := http.NewRequest(http.MethodPost, "https://homelab.internal"+signedPath, nil)
	if err != nil {
		t.Fatalf("new capacity decision request: %v", err)
	}
	timestamp := strconv.FormatInt(now.Unix(), 10)
	r.Header.Set(edgeauth.HeaderEdgeAuth, edgeauth.EdgeAuthValueJWT)
	r.Header.Set(edgeauth.HeaderEdgeService, "homelab")
	r.Header.Set(edgeauth.HeaderPublicPrefix, "/v1/homelab")
	r.Header.Set(edgeauth.HeaderUserID, "owner-1")
	r.Header.Set(edgeauth.HeaderOrgID, "tenant-1")
	r.Header.Set(edgeauth.HeaderRequestID, "request-1")
	r.Header.Set(edgeauth.HeaderEdgeKeyID, "edge-primary")
	r.Header.Set(edgeauth.HeaderEdgeTimestamp, timestamp)
	r.Header.Set(edgeauth.HeaderEdgeNonce, "nonce-1")
	r.Header.Set(edgeauth.HeaderEdgeSignedPath, signedPath)
	edgeauthtest.Sign(t, r, edgeauthtest.Config{Version: "v2", Secret: edgeSecret, KeyID: "edge-primary", At: now, Nonce: "nonce-1"})
	edgeSignature := r.Header.Get(edgeauth.HeaderEdgeSignature)

	decisionHeaders, err := edgeauth.SignDecisionHeaders(edgeauth.DecisionSignInput{
		Secret:        flagsSecret,
		KeyID:         "flags-primary",
		Method:        r.Method,
		SignedPath:    signedPath,
		Audience:      "homelab",
		PublicPrefix:  "/v1/homelab",
		SubjectID:     "owner-1",
		TenantID:      "tenant-1",
		RequestID:     "request-1",
		EdgeKeyID:     "edge-primary",
		EdgeTimestamp: timestamp,
		EdgeNonce:     "nonce-1",
		EdgeSignature: edgeSignature,
		Flags: map[string]bool{
			FeatureHomelabManagedRuntime:         true,
			FeatureHomelabManagedRuntimeCloudKit: true,
			FeatureHomelabManagedRuntimeIONOS:    providerID == ProviderIONOS,
			FeatureHomelabManagedRuntimeCentron:  providerID == ProviderCentron,
		},
		Budgets: map[string]any{CapacityBudgetCloudRuntimeCredits: budget},
	})
	if err != nil {
		t.Fatalf("sign capacity decision: %v", err)
	}
	for header, values := range decisionHeaders {
		for _, value := range values {
			r.Header.Set(header, value)
		}
	}
	decisions, err := edgeauth.VerifyDecisionHeaders(r, edgeauth.DecisionVerifyConfig{
		PrimarySecret:        flagsSecret,
		PrimaryKeyID:         "flags-primary",
		ExpectedAudience:     "homelab",
		ExpectedPublicPrefix: "/v1/homelab",
		SignatureWindow:      5 * time.Minute,
		Now:                  func() time.Time { return now },
		IdentityConfig: edgeauth.Config{
			EdgeAuthSecret:  edgeSecret,
			EdgeAuthKeyID:   "edge-primary",
			SignatureWindow: 5 * time.Minute,
		},
	})
	if err != nil {
		t.Fatalf("verify capacity decision: %v", err)
	}
	return edgeauth.FlagsToContext(t.Context(), decisions)
}

func TestManagedRuntimeOfferingsAdvertiseActualProviderPackages(t *testing.T) {
	service := &Service{}
	for _, offering := range service.Offerings() {
		for provider, advertised := range offering.ProviderPackages {
			pkg, err := PackageForProvider(provider, string(offering.ID))
			if err != nil || advertised.MemoryMB != pkg.MemoryMB || advertised.VCPUs != pkg.VCPUs || advertised.DiskGB != pkg.DiskGB {
				t.Fatalf("advertised package differs from provisioned package: %s/%s advertised=%+v actual=%+v error=%v", provider, offering.ID, advertised, pkg, err)
			}
		}
		if string(offering.ID) == "monthly-runtime-standard" {
			ionos := offering.ProviderPackages[ProviderIONOS]
			if ionos.MemoryMB != 4096 || ionos.VCPUs != 2 || ionos.DiskGB != 120 {
				t.Fatalf("Standard must advertise IONOS Basic Cube S: %+v", offering)
			}
		}
		centron, exists := offering.ProviderPackages[ProviderCentron]
		if exists != (offering.ID == serverruntime.RuntimeOfferingPremium) || (exists && (centron.VCPUs != 4 || centron.MemoryMB != 8192 || centron.DiskGB != 320)) {
			t.Fatalf("Centron must advertise only its exact Premium package: %+v", offering)
		}
	}
}

func TestProviderCatalogRejectsStandardAtPremiumCompute(t *testing.T) {
	if err := ValidateProviderCatalog(); err != nil {
		t.Fatal(err)
	}
	for _, pkg := range []ProviderPackage{{VCPUs: 4, MemoryMB: 8192}, {VCPUs: 2, MemoryMB: 16384}} {
		catalog := map[string]map[serverruntime.RuntimeOfferingID][]ProviderPackage{
			"new-provider": {serverruntime.RuntimeOfferingStandard: {{VCPUs: 2, MemoryMB: 4096}, pkg}},
		}
		if err := validateProviderPackages(catalog); err == nil {
			t.Fatalf("validator accepted Standard package %+v", pkg)
		}
	}
}
