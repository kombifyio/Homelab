package serviceauth_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/internal/datasubject"
	"github.com/kombifyio/homelab/internal/household"
	"github.com/kombifyio/homelab/internal/routes"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceauth"
	"github.com/kombifyio/homelab/pkg/vmleases"
	contract "github.com/kombifyio/stackkits/contracts/datasubject"
	"golang.org/x/crypto/ssh"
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

	// The Gateway's inventory-bound SSH target tuple is the one private read
	// an off-host observe shell may make: only caller gateway, only a bound
	// request, only its own narrow scope, and only the tuple of a cloud server
	// whose Guard signed the observe endpoint — never a credential, the LAN
	// address it refused or another owner's server.
	t.Run("server access tuple", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		if _, err := store.UpsertServerRuntime(context.Background(), controlplane.ServerRuntime{
			ID: "srv-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-1",
			Name: "lab", LeaseID: "lease-1", WorkerID: "worker-1", ConnectionState: "connected", Generation: 7,
			RuntimeTarget: serverregistry.ManagedVPSRuntimeTarget("ionos", "vm-1", "lease-1", time.Now()),
		}); err != nil {
			t.Fatal(err)
		}
		posture, err := guardposture.NewService(guardposture.ServiceConfig{Store: gatewayAccessPosture{}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(posture.Close)
		router := httpx.NewRouter()
		routes.RegisterServerTerminalRoutes(router, routes.ServerTerminalRouteConfig{
			Servers: store,
			Jobs:    gatewayAccessSessions{MemoryStore: store},
			Posture: posture,
			Targets: gatewayAccessTargets{},
			ResolveHost: func(_ context.Context, host string) ([]netip.Addr, error) {
				if host == "lab.example.com" {
					return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
				}
				return []netip.Addr{netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("::1")}, nil
			},
			Now: time.Now,
		})
		mux := router.BuildMux()
		path := "/api/v1/internal/servers/srv-1/access"
		body := func(owner, tenant, serverID string) []byte {
			encoded, err := json.Marshal(map[string]string{
				"ownerSubject": owner, "tenantId": tenant, "serverId": serverID,
				"agent": "agent-1", "phase": "start", "command": "id", "command_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("id"))),
			})
			if err != nil {
				t.Fatal(err)
			}
			return encoded
		}
		binding, err := servicecall.NewRequestBinding(http.MethodPost, path, body("owner-1", "tenant-1", "srv-1"))
		if err != nil {
			t.Fatal(err)
		}
		send := func(payload []byte, token string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(servicecall.HeaderServiceAuth, token)
			mux.ServeHTTP(rec, req)
			return rec
		}
		issueBound := func(caller, kid string, key ed25519.PrivateKey) string {
			tok, tokErr := servicecall.IssueBoundToken(servicecall.Config{
				ServiceName: caller, SigningKey: key, SigningKeyID: kid,
				Scope: routes.ServerAccessGatewayScope, TokenTTL: time.Minute,
			}, "homelab", binding, "req-1")
			if tokErr != nil {
				t.Fatal(tokErr)
			}
			return tok
		}
		bound := body("owner-1", "tenant-1", "srv-1")

		t.Run("returns only the inventory tuple to the gateway", func(t *testing.T) {
			setInboundEnv(t, allPublicKeys)
			rec := send(bound, issueBound("gateway", gwKid, gwKey))
			if rec.Code != http.StatusOK {
				t.Fatalf("bound gateway tuple = %d: %s", rec.Code, rec.Body.String())
			}
			var answer map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
				t.Fatalf("tuple is not JSON: %v", err)
			}
			if answer["server_id"] != "srv-1" || answer["host"] != "lab.example.com" ||
				answer["port"] != float64(2222) || answer["host_key_fingerprint"] != gatewayAccessEndpoint().HostKeyFingerprint ||
				answer["server_generation"] != float64(7) || answer["resolved_address"] != "93.184.216.34" ||
				answer["login"] != "stackkit-observe" || answer["observe_principal"] != gatewayAccessEndpoint().Principal {
				t.Fatalf("tuple = %v, want the inventory and the signed observe endpoint", answer)
			}
			want := []string{"ca_item_id", "ca_item_version", "expires_at", "host", "host_key_fingerprint", "host_public_key", "login",
				"observe_principal", "observe_profile", "observed_at", "operation_id", "port", "reachability", "resolved_address",
				"server_generation", "server_id", "target_digest", "tenant_id"}
			if got := slices.Sorted(maps.Keys(answer)); !slices.Equal(got, want) {
				t.Fatalf("tuple fields = %v, want exactly %v", got, want)
			}
			for _, forbidden := range []string{"PRIVATE KEY", "user", "password", "10.0.0.5"} {
				if strings.Contains(rec.Body.String(), forbidden) {
					t.Fatalf("tuple carries %q: %s", forbidden, rec.Body.String())
				}
			}
		})

		t.Run("repairs only through the server's own operate grant and keeps a readable receipt", func(t *testing.T) {
			setInboundEnv(t, allPublicKeys)
			receipts := map[string]any{}
			access := func(evidence gatewayAccessPosture, extra map[string]any) (*httptest.ResponseRecorder, map[string]any) {
				t.Helper()
				granting, err := guardposture.NewService(guardposture.ServiceConfig{Store: evidence})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(granting.Close)
				router := httpx.NewRouter()
				routes.RegisterServerTerminalRoutes(router, routes.ServerTerminalRouteConfig{
					Servers: store, Jobs: gatewayAccessSessions{MemoryStore: store, receipt: receipts}, Posture: granting, Targets: gatewayAccessTargets{},
					ResolveHost: func(context.Context, string) ([]netip.Addr, error) {
						return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
					},
					Now: time.Now,
				})
				fields := map[string]any{"ownerSubject": "owner-1", "tenantId": "tenant-1", "serverId": "srv-1", "agent": "agent-1"}
				maps.Copy(fields, extra)
				payload, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				own, err := servicecall.NewRequestBinding(http.MethodPost, path, payload)
				if err != nil {
					t.Fatal(err)
				}
				token, err := servicecall.IssueBoundToken(servicecall.Config{
					ServiceName: "gateway", SigningKey: gwKey, SigningKeyID: gwKid,
					Scope: routes.ServerAccessGatewayScope, TokenTTL: time.Minute,
				}, "homelab", own, "req-operate")
				if err != nil {
					t.Fatal(err)
				}
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set(servicecall.HeaderServiceAuth, token)
				router.BuildMux().ServeHTTP(rec, req)
				return rec, receipts
			}
			command := "DB_PASSWORD=\"$(cat /root/pw)\" dpkg --configure -a"
			start := map[string]any{"phase": "start", "purpose": "repair", "command": command, "command_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(command)))}
			granted := gatewayAccessPosture{operate: true}

			if rec, _ := access(gatewayAccessPosture{}, start); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "operate_evidence_unavailable") {
				t.Fatalf("repair without an operate grant = %d %s, want 409 operate_evidence_unavailable", rec.Code, rec.Body.String())
			}
			// The Gateway asks for the target before a session starts: the CA it names, and no receipt.
			resolve := map[string]any{"phase": "resolve", "purpose": "repair"}
			if rec, _ := access(gatewayAccessPosture{}, resolve); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "operate_evidence_unavailable") {
				t.Fatalf("resolve without an operate grant = %d %s, want 409", rec.Code, rec.Body.String())
			}
			if rec, receipt := access(granted, resolve); rec.Code != http.StatusOK || len(receipt) != 0 || !strings.Contains(rec.Body.String(), `"operation_id":""`) ||
				!strings.Contains(rec.Body.String(), `"ca_item_id":"itm_`) {
				t.Fatalf("resolve = %d %s with receipt %v, want the target and no receipt", rec.Code, rec.Body.String(), receipt)
			}
			rec, receipt := access(granted, start)
			var tuple map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &tuple); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("repair = %d %s", rec.Code, rec.Body.String())
			}
			if tuple["login"] != "stackkit-operate" || tuple["observe_profile"] != "stackkit.operate/v1" || !strings.HasPrefix(fmt.Sprint(tuple["observe_principal"]), "operate-") {
				t.Fatalf("repair tuple = %v, want the operate login", tuple)
			}
			if receipt["purpose"] != "repair" || receipt["command"] != command ||
				receipt["command_sha256"] != start["command_sha256"] {
				t.Fatalf("receipt = %v, want the command as it runs", receipt)
			}
			// The signer learns the command digest from the receipt, and only when it signs.
			sign := map[string]any{"phase": "sign", "operation_id": tuple["operation_id"], "target_digest": tuple["target_digest"]}
			var signing map[string]any
			if rec, _ := access(granted, sign); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &signing) != nil || signing["command_sha256"] != start["command_sha256"] {
				t.Fatalf("sign = %d %s, want the recorded command digest", rec.Code, rec.Body.String())
			}
			if _, named := tuple["command_sha256"]; named {
				t.Fatal("the start answer names the digest")
			}
			own := maps.Clone(sign)
			own["command_sha256"] = strings.Repeat("0", 64)
			if rec, _ := access(granted, own); json.Unmarshal(rec.Body.Bytes(), &signing) != nil || signing["command_sha256"] != start["command_sha256"] {
				t.Fatalf("the caller of the signer chose the digest: %d %s", rec.Code, rec.Body.String())
			}
			// A later phase follows the digest the session started with.
			check := map[string]any{"phase": "check", "operation_id": tuple["operation_id"], "target_digest": tuple["target_digest"]}
			if rec, _ := access(granted, check); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"login":"stackkit-operate"`) {
				t.Fatalf("check of a repair session = %d %s", rec.Code, rec.Body.String())
			}
			if rec, _ := access(gatewayAccessPosture{}, check); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "target_generation_changed") {
				t.Fatalf("check after the operate grant was withdrawn = %d %s, want 409", rec.Code, rec.Body.String())
			}
			// The owner's switch for changes by agents holds for a repair at every step, also right before the dial.
			agentActions := func(state string) {
				t.Helper()
				server, readErr := store.GetServerRuntime(context.Background(), "tenant-1", "srv-1")
				if readErr != nil {
					t.Fatal(readErr)
				}
				server.Metadata = map[string]any{"agent_actions": state}
				if _, err := store.UpsertServerRuntime(context.Background(), *server); err != nil {
					t.Fatal(err)
				}
			}
			diagnose := map[string]any{"phase": "start", "command": "uptime", "command_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("uptime")))}
			for state, want := range map[string]string{"off": "agent_actions_disabled", "?": "agent_actions_state_unavailable"} {
				agentActions(state)
				for _, step := range []map[string]any{resolve, start, sign, check} {
					if rec, _ := access(granted, step); rec.Code < http.StatusConflict || !strings.Contains(rec.Body.String(), want) {
						t.Fatalf("%v of a repair with agent changes %q = %d %s, want %s", step["phase"], state, rec.Code, rec.Body.String(), want)
					}
				}
				if rec, _ := access(granted, diagnose); rec.Code != http.StatusOK {
					t.Fatalf("diagnosis with agent changes %q = %d %s", state, rec.Code, rec.Body.String())
				}
			}
			agentActions("on")
			if rec, _ := access(granted, check); rec.Code != http.StatusOK {
				t.Fatalf("check after agent changes were turned on = %d %s", rec.Code, rec.Body.String())
			}
			// A command with a credential written out starts nothing and leaves no receipt.
			for _, hiding := range []string{"sh -c 'mysql -pX'; id 'y'", "sshpass -psecret reboot", "rm -rf 'a --password b' / 'c'", "echo '-----BEGIN " + "PRIVATE " + "KEY-----'; reboot"} {
				clear(receipts)
				digest := fmt.Sprintf("%x", sha256.Sum256([]byte(hiding)))
				for _, purpose := range []string{"diagnose", "repair"} {
					rec, receipt := access(granted, map[string]any{"phase": "start", "purpose": purpose, "command": hiding, "command_sha256": digest})
					if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != `{"reason":"command_not_showable"}` || len(receipt) != 0 {
						t.Fatalf("%s %q = %d %s with receipt %v, want 409 command_not_showable and none", purpose, hiding, rec.Code, rec.Body.String(), receipt)
					}
				}
			}
			// The receipt shows every character of the command; the digest names the exact bytes.
			hidden := "rm -rf /srv/x\r\u202els\n"
			masked := map[string]any{"phase": "start", "purpose": "repair", "command": hidden, "command_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(hidden)))}
			if rec, receipt := access(granted, masked); rec.Code != http.StatusOK || receipt["command"] != "rm -rf /srv/x⟦U+000D⟧⟦U+202E⟧ls⟦U+000A⟧" ||
				receipt["command_sha256"] != masked["command_sha256"] {
				t.Fatalf("receipt of a command that hides itself = %v (%d %s)", receipt, rec.Code, rec.Body.String())
			}
			for name, change := range map[string]map[string]any{
				"another command than the digest names": {"command": "id"},
				"a digest without its command":          {"command": "", "purpose": ""},
				"a purpose without its command":         {"command": ""},
				"blanks for a command":                  {"command": " ", "command_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(" ")))},
				"an unknown purpose":                    {"purpose": "admin"},
			} {
				altered := maps.Clone(start)
				maps.Copy(altered, change)
				if rec, _ := access(granted, altered); rec.Code != http.StatusBadRequest {
					t.Fatalf("%s = %d %s, want 400", name, rec.Code, rec.Body.String())
				}
			}
		})

		t.Run("refuses HS256, another caller, and an unbound token", func(t *testing.T) {
			setInboundEnv(t, allPublicKeys)
			if rec := send(bound, issueHS256(t, "gateway", routes.ServerAccessGatewayScope, nil)); rec.Code != http.StatusUnauthorized {
				t.Fatalf("HS256 token = %d, want 401: %s", rec.Code, rec.Body.String())
			}
			if rec := send(bound, issueBound("cloud", cloudKid, cloudKey)); rec.Code != http.StatusForbidden {
				t.Fatalf("wrong caller cloud = %d, want 403: %s", rec.Code, rec.Body.String())
			}
			if rec := send(bound, issueEdDSA(t, "gateway", gwKid, gwKey, routes.ServerAccessGatewayScope, nil)); rec.Code != http.StatusUnauthorized {
				t.Fatalf("unbound token = %d, want 401: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("refuses another owner, another tenant and an unknown field", func(t *testing.T) {
			setInboundEnv(t, allPublicKeys)
			foreign := body("owner-2", "tenant-1", "srv-1")
			foreignBinding, bindErr := servicecall.NewRequestBinding(http.MethodPost, path, foreign)
			if bindErr != nil {
				t.Fatal(bindErr)
			}
			tok, tokErr := servicecall.IssueBoundToken(servicecall.Config{
				ServiceName: "gateway", SigningKey: gwKey, SigningKeyID: gwKid,
				Scope: routes.ServerAccessGatewayScope, TokenTTL: time.Minute,
			}, "homelab", foreignBinding, "req-2")
			if tokErr != nil {
				t.Fatal(tokErr)
			}
			if rec := send(foreign, tok); rec.Code != http.StatusNotFound {
				t.Fatalf("another owner's server = %d, want 404: %s", rec.Code, rec.Body.String())
			}
			otherTenant := body("owner-1", "tenant-2", "srv-1")
			otherBinding, bindErr := servicecall.NewRequestBinding(http.MethodPost, path, otherTenant)
			if bindErr != nil {
				t.Fatal(bindErr)
			}
			tok, tokErr = servicecall.IssueBoundToken(servicecall.Config{
				ServiceName: "gateway", SigningKey: gwKey, SigningKeyID: gwKid,
				Scope: routes.ServerAccessGatewayScope, TokenTTL: time.Minute,
			}, "homelab", otherBinding, "req-3")
			if tokErr != nil {
				t.Fatal(tokErr)
			}
			if rec := send(otherTenant, tok); rec.Code != http.StatusNotFound {
				t.Fatalf("another tenant = %d, want 404: %s", rec.Code, rec.Body.String())
			}
			// A body the route does not know is refused even when the caller
			// signs exactly what it sends, and the mismatch path above already
			// refuses a signed body that is then altered.
			unknown := []byte(`{"ownerSubject":"owner-1","tenantId":"tenant-1","serverId":"srv-1","host":"evil.example.com"}`)
			unknownBinding, bindErr := servicecall.NewRequestBinding(http.MethodPost, path, unknown)
			if bindErr != nil {
				t.Fatal(bindErr)
			}
			tok, tokErr = servicecall.IssueBoundToken(servicecall.Config{
				ServiceName: "gateway", SigningKey: gwKey, SigningKeyID: gwKid,
				Scope: routes.ServerAccessGatewayScope, TokenTTL: time.Minute,
			}, "homelab", unknownBinding, "req-4")
			if tokErr != nil {
				t.Fatal(tokErr)
			}
			if rec := send(unknown, tok); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request") {
				t.Fatalf("body with an unknown field = %d, want 400 invalid_request: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("refuses a resolved address that is not public", func(t *testing.T) {
			setInboundEnv(t, allPublicKeys)
			// A host whose only answers are the LAN and the host itself is
			// never handed out, and the refused address is not echoed.
			router := httpx.NewRouter()
			routes.RegisterServerTerminalRoutes(router, routes.ServerTerminalRouteConfig{
				Servers: store,
				Jobs:    gatewayAccessSessions{MemoryStore: store},
				Posture: posture,
				Targets: gatewayAccessTargets{host: "lan-only.invalid"},
				ResolveHost: func(_ context.Context, host string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("100.64.0.9")}, nil
				},
				Now: time.Now,
			})
			lanMux := router.BuildMux()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(bound))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(servicecall.HeaderServiceAuth, issueBound("gateway", gwKid, gwKey))
			lanMux.ServeHTTP(rec, req)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "resolved_address_not_public") {
				t.Fatalf("LAN-only answer = %d %s, want 409 resolved_address_not_public", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "10.0.0.5") || strings.Contains(rec.Body.String(), "169.254") {
				t.Fatalf("refusal echoes the address: %s", rec.Body.String())
			}
		})

		t.Run("fails closed 503 when only SERVICE_AUTH_SECRET is set", func(t *testing.T) {
			setInboundEnv(t, "")
			if rec := send(bound, issueHS256(t, "gateway", routes.ServerAccessGatewayScope, nil)); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("missing Ed25519 keys = %d, want 503", rec.Code)
			}
		})
	})
}

// gatewayAccessEndpoint is the observe endpoint the lab server's Guard signed:
// a host key of its own and the principal bound to tenant, server and generation.
func gatewayAccessEndpoint() guardposture.ObserveSSH {
	key, err := ssh.NewPublicKey(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public())
	if err != nil {
		panic(err)
	}
	bound, _ := json.Marshal([]string{"stackkit.observe/v1", "tenant-1", "srv-1", "7"})
	return guardposture.ObserveSSH{
		Profile: "stackkit.observe/v1", Principal: fmt.Sprintf("observe-%x", sha256.Sum256(bound)), ConfiguredPort: 2222,
		HostPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), HostKeyFingerprint: ssh.FingerprintSHA256(key),
		CAItemID: "itm_" + strings.Repeat("a", 26), CAItemVersion: "1",
	}
}

// gatewayAccessPosture holds the signed evidence of that one server.
type gatewayAccessPosture struct {
	guardposture.Store
	operate bool
}

func (p gatewayAccessPosture) Get(context.Context, string, string) (*guardposture.Posture, error) {
	endpoint, now := gatewayAccessEndpoint(), time.Now().UTC()
	posture := &guardposture.Posture{
		TenantID: "tenant-1", WorkerID: "worker-1", ServerID: "srv-1", OwnerSubjectID: "owner-1", GuardSigned: true,
		Security: guardposture.SecurityRecord{Evidence: &guardposture.Evidence{
			ObserveSSH: &endpoint, ObservedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
			Controls: []guardposture.Control{{ID: "ssh.user_ca_trust", State: "compliant"}, {ID: "ssh.observe_isolation", State: "compliant"}},
		}},
	}
	if p.operate {
		operate := endpoint
		bound, _ := json.Marshal([]string{"stackkit.operate/v1", "tenant-1", "srv-1", "7"})
		operate.Profile, operate.Principal = "stackkit.operate/v1", fmt.Sprintf("operate-%x", sha256.Sum256(bound))
		posture.Security.Evidence.OperateSSH = &operate
		posture.Security.Evidence.Controls = append(posture.Security.Evidence.Controls, guardposture.Control{ID: "ssh.operate_fence", State: "compliant"})
	}
	return posture, nil
}

// gatewayAccessSessions keeps the receipt of an observe session, which only the
// Postgres store records durably.
type gatewayAccessSessions struct {
	*controlplane.MemoryStore
	receipt map[string]any
}

func (s gatewayAccessSessions) ObserveSession(_ context.Context, request controlplane.ObserveSessionRequest) (map[string]any, error) {
	if s.receipt == nil {
		return map[string]any{}, nil
	}
	maps.Copy(s.receipt, request.Details)
	return s.receipt, nil
}

// gatewayAccessTargets is the managed-lease resolver of a lab server: a name,
// a port, the confirmed host key and custody evidence, never a private address.
type gatewayAccessTargets struct{ host string }

func (g gatewayAccessTargets) ResolveManagedRuntimeTarget(context.Context, jobs.ManagedRuntimeTargetRequest) (*jobs.ManagedRuntimeTarget, error) {
	host := g.host
	if host == "" {
		host = "lab.example.com"
	}
	return &jobs.ManagedRuntimeTarget{
		Host: host, SSHUser: "owner", SSHPort: 2222,
		SSHHostKey: gatewayAccessEndpoint().HostKeyFingerprint, SSHPrivateKey: "custody-key-reference",
	}, nil
}
