package serviceauth_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/internal/datasubject"
	"github.com/kombifyio/homelab/internal/household"
	"github.com/kombifyio/homelab/internal/routes"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/serviceauth"
	"github.com/kombifyio/homelab/pkg/vmleases"
	contract "github.com/kombifyio/stackkits/contracts/datasubject"
)

// Boundary: all five Homelab inbound service-auth receivers (datasubject,
// household, inventory, vmleases, onboarding) verify callers solely against
// SERVICE_AUTH_ED25519_PUBLIC_KEYS, reject HS256 tokens even when
// SERVICE_AUTH_SECRET is set and SERVICE_AUTH_REQUIRE_ED25519 is unset, and
// fail closed (503) on missing or malformed Ed25519 caller keys.
func TestInboundReceiversAreEd25519Only(t *testing.T) {
	const (
		sharedSecret = "shared-hs256-inbound-secret"
		sharedNext   = "shared-hs256-inbound-secret-next"
	)

	cloudPriv, cloudPub, err := servicecall.GenerateSigningKey("cloud", "cloud-2026-12")
	if err != nil {
		t.Fatal(err)
	}
	cloudKid, cloudKey, err := servicecall.ParseSigningKey(cloudPriv)
	if err != nil {
		t.Fatal(err)
	}

	gwPriv, gwPub, err := servicecall.GenerateSigningKey("gateway", "gateway-2026-12")
	if err != nil {
		t.Fatal(err)
	}
	gwKid, gwKey, err := servicecall.ParseSigningKey(gwPriv)
	if err != nil {
		t.Fatal(err)
	}

	allPublicKeys := cloudPub + "," + gwPub

	setInboundEnv := func(t *testing.T, publicKeys string) {
		t.Helper()
		t.Setenv(servicecall.EnvEd25519PrivateKey, "")
		t.Setenv(servicecall.EnvEd25519PublicKeys, publicKeys)
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		t.Setenv(servicecall.EnvSecretNext, sharedNext)
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)
	}

	issueEdDSA := func(t *testing.T, caller, kid string, key ed25519.PrivateKey, scope string, obo *servicecall.OnBehalfOf) string {
		t.Helper()
		tok, issueErr := servicecall.IssueToken(servicecall.Config{
			ServiceName:  caller,
			SigningKey:   key,
			SigningKeyID: kid,
			Scope:        scope,
			TokenTTL:     time.Minute,
		}, "homelab", obo, "")
		if issueErr != nil {
			t.Fatal(issueErr)
		}
		return tok
	}

	issueHS256 := func(t *testing.T, caller, scope string, obo *servicecall.OnBehalfOf) string {
		t.Helper()
		tok, issueErr := servicecall.IssueToken(servicecall.Config{
			ServiceName: caller,
			Secret:      sharedSecret,
			Scope:       scope,
			TokenTTL:    time.Minute,
		}, "homelab", obo, "")
		if issueErr != nil {
			t.Fatal(issueErr)
		}
		return tok
	}

	t.Run("datasubject", func(t *testing.T) {
		_, receiptSigningKey, keyErr := ed25519.GenerateKey(rand.Reader)
		if keyErr != nil {
			t.Fatal(keyErr)
		}
		now := time.Now().UTC().Truncate(time.Second)
		body, marshalErr := json.Marshal(contract.Request{
			RequestID:   "11111111-1111-4111-8111-111111111111",
			Kind:        contract.KindExport,
			SubjectRef:  "opaque-subject-ref-1234",
			RequestedAt: now,
			Deadline:    now.Add(24 * time.Hour),
		})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		binding, bindErr := servicecall.NewRequestBinding(http.MethodPost, datasubject.Path, body)
		if bindErr != nil {
			t.Fatal(bindErr)
		}

		issueBoundEdDSA := func(caller, kid string, key ed25519.PrivateKey) string {
			tok, tokErr := servicecall.IssueBoundToken(servicecall.Config{
				ServiceName:  caller,
				SigningKey:   key,
				SigningKeyID: kid,
				Scope:        datasubject.Scope,
				TokenTTL:     time.Minute,
			}, datasubject.ServiceName, binding, "req-1")
			if tokErr != nil {
				t.Fatal(tokErr)
			}
			return tok
		}
		issueBoundHS256 := func(caller string) string {
			tok, tokErr := servicecall.IssueBoundToken(servicecall.Config{
				ServiceName: caller,
				Secret:      sharedSecret,
				Scope:       datasubject.Scope,
				TokenTTL:    time.Minute,
			}, datasubject.ServiceName, binding, "req-1")
			if tokErr != nil {
				t.Fatal(tokErr)
			}
			return tok
		}

		send := func(h http.Handler, token string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, datasubject.Path, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(servicecall.HeaderServiceAuth, token)
			h.ServeHTTP(rec, req)
			return rec
		}

		t.Run("accepts gateway Ed25519 and rejects HS256 and wrong caller", func(t *testing.T) {
			setInboundEnv(t, allPublicKeys)
			h := datasubject.NewHandler(datasubject.Config{
				Enabled:    true,
				SigningKey: receiptSigningKey,
			})
			if rec := send(h, issueBoundEdDSA("gateway", gwKid, gwKey)); rec.Code != http.StatusOK {
				t.Fatalf("Ed25519 gateway token = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			if rec := send(h, issueBoundHS256("gateway")); rec.Code != http.StatusUnauthorized {
				t.Fatalf("HS256 token = %d, want 401: %s", rec.Code, rec.Body.String())
			}
			if rec := send(h, issueBoundEdDSA("cloud", cloudKid, cloudKey)); rec.Code != http.StatusForbidden {
				t.Fatalf("wrong caller cloud = %d, want 403: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("fails closed 503 when only SERVICE_AUTH_SECRET is set", func(t *testing.T) {
			setInboundEnv(t, "")
			h := datasubject.NewHandler(datasubject.Config{
				Enabled:    true,
				SigningKey: receiptSigningKey,
			})
			if rec := send(h, issueBoundHS256("gateway")); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("missing Ed25519 keys = %d, want 503", rec.Code)
			}
		})

		t.Run("fails closed 503 on malformed Ed25519 caller keys", func(t *testing.T) {
			setInboundEnv(t, "gateway:bad=not-a-key")
			h := datasubject.NewHandler(datasubject.Config{
				Enabled:    true,
				SigningKey: receiptSigningKey,
			})
			if rec := send(h, issueBoundHS256("gateway")); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("malformed Ed25519 keys = %d, want 503", rec.Code)
			}
		})
	})

	t.Run("household", func(t *testing.T) {
		router := httpx.NewRouter()
		routes.RegisterHouseholdInternalRoutes(router, routes.HouseholdRouteConfig{
			Service: &household.Service{},
		})
		mux := router.BuildMux()

		send := func(token string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/household/links", nil)
			req.Header.Set(servicecall.HeaderServiceAuth, token)
			mux.ServeHTTP(rec, req)
			return rec
		}

		t.Run("accepts cloud Ed25519 and rejects HS256 and wrong caller", func(t *testing.T) {
			setInboundEnv(t, allPublicKeys)
			// Auth and scope pass; handler then checks owner_subject query param (400).
			rec := send(issueEdDSA(t, "cloud", cloudKid, cloudKey, routes.HouseholdLinksReadScope, nil))
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "owner_subject_required") {
				t.Fatalf("Ed25519 cloud token = %d %s, want 400 owner_subject_required", rec.Code, rec.Body.String())
			}
			if rec := send(issueHS256(t, "cloud", routes.HouseholdLinksReadScope, nil)); rec.Code != http.StatusUnauthorized {
				t.Fatalf("HS256 token = %d, want 401: %s", rec.Code, rec.Body.String())
			}
			if rec := send(issueEdDSA(t, "gateway", gwKid, gwKey, routes.HouseholdLinksReadScope, nil)); rec.Code != http.StatusForbidden {
				t.Fatalf("wrong caller gateway = %d, want 403: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("fails closed 503 when only SERVICE_AUTH_SECRET is set", func(t *testing.T) {
			setInboundEnv(t, "")
			if rec := send(issueHS256(t, "cloud", routes.HouseholdLinksReadScope, nil)); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("missing Ed25519 keys = %d, want 503", rec.Code)
			}
		})

		t.Run("fails closed 503 on malformed Ed25519 caller keys", func(t *testing.T) {
			setInboundEnv(t, "cloud:bad=not-a-key")
			if rec := send(issueHS256(t, "cloud", routes.HouseholdLinksReadScope, nil)); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("malformed Ed25519 keys = %d, want 503", rec.Code)
			}
		})
	})

	t.Run("inventory", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		router := httpx.NewRouter()
		routes.RegisterInventoryRoutes(router, routes.InventoryRouteConfig{
			ReadStore: store,
			RuntimeSummaryContext: func(ctx context.Context, tenant, _ string) (context.Context, string, error) {
				return ctx, tenant, nil
			},
			Now: time.Now,
		})
		mux := router.BuildMux()
		obo := &servicecall.OnBehalfOf{Sub: "owner-1", OrgID: "tenant-1"}

		send := func(token string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/runtime/summary", nil)
			req.Header.Set(servicecall.HeaderServiceAuth, token)
			mux.ServeHTTP(rec, req)
			return rec
		}

		t.Run("accepts cloud Ed25519 and rejects HS256 and wrong caller", func(t *testing.T) {
			setInboundEnv(t, allPublicKeys)
			if rec := send(issueEdDSA(t, "cloud", cloudKid, cloudKey, "", obo)); rec.Code != http.StatusOK {
				t.Fatalf("Ed25519 cloud token = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			if rec := send(issueHS256(t, "cloud", "", obo)); rec.Code != http.StatusUnauthorized {
				t.Fatalf("HS256 token = %d, want 401: %s", rec.Code, rec.Body.String())
			}
			if rec := send(issueEdDSA(t, "gateway", gwKid, gwKey, "", obo)); rec.Code != http.StatusForbidden {
				t.Fatalf("wrong caller gateway = %d, want 403: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("fails closed 503 when only SERVICE_AUTH_SECRET is set", func(t *testing.T) {
			setInboundEnv(t, "")
			if rec := send(issueHS256(t, "cloud", "", obo)); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("missing Ed25519 keys = %d, want 503", rec.Code)
			}
		})

		t.Run("fails closed 503 on malformed Ed25519 caller keys", func(t *testing.T) {
			setInboundEnv(t, "cloud:bad=not-a-key")
			if rec := send(issueHS256(t, "cloud", "", obo)); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("malformed Ed25519 keys = %d, want 503", rec.Code)
			}
		})
	})

	t.Run("vmleases", func(t *testing.T) {
		svc := vmleases.NewService(vmleases.NewMemoryStore(), vmleases.ServiceConfig{})
		h := vmleases.NewHandler(svc, vmleases.HandlerConfig{})
		obo := &servicecall.OnBehalfOf{Sub: "owner-1", OrgID: "tenant-1"}

		send := func(token string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/vm-leases/lease-1", nil)
			req.Header.Set(servicecall.HeaderServiceAuth, token)
			h.ServeHTTP(rec, req)
			return rec
		}

		t.Run("accepts cloud Ed25519 and rejects HS256 and wrong caller", func(t *testing.T) {
			setInboundEnv(t, allPublicKeys)
			// Auth and tenant validation succeed; empty memory store returns 404 not_found.
			if rec := send(issueEdDSA(t, "cloud", cloudKid, cloudKey, "", obo)); rec.Code != http.StatusNotFound {
				t.Fatalf("Ed25519 cloud token = %d, want 404: %s", rec.Code, rec.Body.String())
			}
			if rec := send(issueHS256(t, "cloud", "", obo)); rec.Code != http.StatusUnauthorized {
				t.Fatalf("HS256 token = %d, want 401: %s", rec.Code, rec.Body.String())
			}
			if rec := send(issueEdDSA(t, "gateway", gwKid, gwKey, "", obo)); rec.Code != http.StatusForbidden {
				t.Fatalf("wrong caller gateway = %d, want 403: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("fails closed 503 when only SERVICE_AUTH_SECRET is set", func(t *testing.T) {
			setInboundEnv(t, "")
			if rec := send(issueHS256(t, "cloud", "", obo)); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("missing Ed25519 keys = %d, want 503", rec.Code)
			}
		})

		t.Run("fails closed 503 on malformed Ed25519 caller keys", func(t *testing.T) {
			setInboundEnv(t, "cloud:bad=not-a-key")
			if rec := send(issueHS256(t, "cloud", "", obo)); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("malformed Ed25519 keys = %d, want 503", rec.Code)
			}
		})
	})

	t.Run("onboarding", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		stackroutes.ConfigureControlPlaneStores(stackroutes.ControlPlaneStores{
			Homelabs:   store,
			Stacks:     store,
			Servers:    store,
			Services:   store,
			Onboarding: store,
		})
		t.Cleanup(func() {
			stackroutes.ConfigureControlPlaneStores(stackroutes.ControlPlaneStores{})
		})
		router := httpx.NewRouter()
		stackroutes.RegisterOnboardingRoutes(router, stackroutes.OnboardingRouteConfig{})
		mux := router.BuildMux()
		obo := &servicecall.OnBehalfOf{Sub: "owner-1", OrgID: "tenant-1"}

		send := func(token string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/onboarding/facts/homelab", nil)
			req.Header.Set(servicecall.HeaderServiceAuth, token)
			mux.ServeHTTP(rec, req)
			return rec
		}

		t.Run("accepts cloud Ed25519 and rejects HS256 and wrong caller", func(t *testing.T) {
			setInboundEnv(t, allPublicKeys)
			if rec := send(issueEdDSA(t, "cloud", cloudKid, cloudKey, "", obo)); rec.Code != http.StatusOK {
				t.Fatalf("Ed25519 cloud token = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			if rec := send(issueHS256(t, "cloud", "", obo)); rec.Code != http.StatusUnauthorized {
				t.Fatalf("HS256 token = %d, want 401: %s", rec.Code, rec.Body.String())
			}
			if rec := send(issueEdDSA(t, "gateway", gwKid, gwKey, "", obo)); rec.Code != http.StatusForbidden {
				t.Fatalf("wrong caller gateway = %d, want 403: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("fails closed 503 when only SERVICE_AUTH_SECRET is set", func(t *testing.T) {
			setInboundEnv(t, "")
			if rec := send(issueHS256(t, "cloud", "", obo)); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("missing Ed25519 keys = %d, want 503", rec.Code)
			}
		})

		t.Run("fails closed 503 on malformed Ed25519 caller keys", func(t *testing.T) {
			setInboundEnv(t, "cloud:bad=not-a-key")
			if rec := send(issueHS256(t, "cloud", "", obo)); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("malformed Ed25519 keys = %d, want 503", rec.Code)
			}
		})
	})
}
