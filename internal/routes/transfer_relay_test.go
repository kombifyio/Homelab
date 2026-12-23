package routes

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func clearRenderMarkers(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"RENDER", "RENDER_SERVICE_ID", "RENDER_INSTANCE_ID",
		"RENDER_EXTERNAL_HOSTNAME", "RENDER_EXTERNAL_URL",
	} {
		t.Setenv(key, "")
	}
}

func TestTransferRelayFailsClosedOnRenderForLocalModeAndSelfOrigin(t *testing.T) {
	clearRenderMarkers(t)
	t.Setenv("RENDER", "true")
	t.Setenv("RENDER_EXTERNAL_HOSTNAME", "kombify-homelab.onrender.com")
	t.Setenv("RENDER_EXTERNAL_URL", "https://kombify-homelab.onrender.com")

	// Local in-process relay MUST refuse to initialize on Render.
	if store := NewTransferRelayStore(TransferRelayConfig{BaseURL: "https://homelab.kombify.io"}); store != nil {
		store.Close()
		t.Fatal("expected nil TransferRelayStore for local mode on Render")
	}

	// Self-origin and Render hostnames MUST be detected as Render targets.
	for _, forbidden := range []string{
		"https://homelab.kombify.io",
		"https://homelab.kombify.io/v1/internal/transfer-relay",
		"https://kombify-homelab.onrender.com/v1/internal/transfer-relay",
		"https://another-service.onrender.com",
	} {
		if !TransferRelayPointsToRender(forbidden, "https://homelab.kombify.io") {
			t.Fatalf("expected %q to be detected as Render target", forbidden)
		}
	}

	// The same host on another port or scheme is still this Render service.
	for _, sameHost := range []string{"https://homelab.kombify.io:8443/x", "http://homelab.kombify.io/x"} {
		if !TransferRelayPointsToRender(sameHost, "https://homelab.kombify.io") {
			t.Fatalf("expected %q to be detected as Render target", sameHost)
		}
	}

	if TransferRelayPointsToRender("https://api.kombify.io/v1/internal/transfer-relay", "https://homelab.kombify.io") {
		t.Fatal("expected Gateway edge URL not to be classified as Render target")
	}
}

func TestRemoteTransferRelayAuthCustodyAndSlotLifecycle(t *testing.T) {
	clearRenderMarkers(t)
	t.Setenv("RENDER", "true")

	privRaw, _, err := servicecall.GenerateSigningKey("homelab", "homelab-relay-test")
	if err != nil {
		t.Fatalf("generate signing key: %v", err)
	}
	kid, privKey, err := servicecall.ParseSigningKey(privRaw)
	if err != nil {
		t.Fatalf("parse signing key: %v", err)
	}
	pubKey := privKey.Public().(ed25519.PublicKey)

	edSigner := func(payload []byte) (string, bool, error) {
		hdr, err := json.Marshal(map[string]string{"alg": "EdDSA", "kid": kid, "typ": "JWT"})
		if err != nil {
			return "", false, err
		}
		enc := base64.RawURLEncoding
		input := enc.EncodeToString(hdr) + "." + enc.EncodeToString(payload)
		return input + "." + enc.EncodeToString(ed25519.Sign(privKey, []byte(input))), true, nil
	}

	setSharedSecrets := func(shared, sharedNext string) {
		t.Setenv(servicecall.EnvSecret, shared)
		t.Setenv(servicecall.EnvSecretNext, sharedNext)
	}

	t.Run("fails closed without dedicated custody or when reusing shared secret", func(t *testing.T) {
		setSharedSecrets("shared-secret-value-at-least-32-bytes", "shared-next-secret-at-least-32-bytes")

		if s := NewTransferRelayStore(TransferRelayConfig{
			BaseURL: "https://api.kombify.io/v1/internal/transfer-relay",
			Remote:  true,
		}); s != nil {
			t.Fatal("expected nil remote store without Ed25519 key or dedicated secret")
		}

		if s := NewTransferRelayStore(TransferRelayConfig{
			BaseURL:       "https://api.kombify.io/v1/internal/transfer-relay",
			Remote:        true,
			ServiceSecret: "shared-secret-value-at-least-32-bytes",
		}); s != nil {
			t.Fatal("expected nil remote store when ServiceSecret reuses SERVICE_AUTH_SECRET")
		}

		if s := NewTransferRelayStore(TransferRelayConfig{
			BaseURL:       "https://api.kombify.io/v1/internal/transfer-relay",
			Remote:        true,
			ServiceSecret: "shared-next-secret-at-least-32-bytes",
		}); s != nil {
			t.Fatal("expected nil remote store when ServiceSecret reuses SERVICE_AUTH_SECRET_NEXT")
		}
	})

	t.Run("mints and releases slot via Ed25519 request-bound service auth and skips local route registration", func(t *testing.T) {
		setSharedSecrets("", "")
		archiveHex := strings.Repeat("a", 64)
		transferID := "reloc-remote-0001"
		slotID := strings.Repeat("e", 64)
		var sawPost, sawDelete bool

		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := r.Header.Get(servicecall.HeaderServiceAuth)
			parts := strings.Split(token, ".")
			if len(parts) != 3 {
				http.Error(w, `{"reason_code":"malformed_token"}`, http.StatusUnauthorized)
				return
			}
			sigBytes, decErr := base64.RawURLEncoding.DecodeString(parts[2])
			if decErr != nil || !ed25519.Verify(pubKey, []byte(parts[0]+"."+parts[1]), sigBytes) {
				http.Error(w, `{"reason_code":"invalid_signature"}`, http.StatusUnauthorized)
				return
			}
			payloadBytes, decErr := base64.RawURLEncoding.DecodeString(parts[1])
			if decErr != nil {
				http.Error(w, `{"reason_code":"invalid_payload"}`, http.StatusUnauthorized)
				return
			}
			var claims remoteTransferRelayClaims
			if unmarshalErr := json.Unmarshal(payloadBytes, &claims); unmarshalErr != nil {
				http.Error(w, `{"reason_code":"invalid_claims"}`, http.StatusUnauthorized)
				return
			}
			bodyBytes, _ := io.ReadAll(r.Body)
			bodyHash := sha256.Sum256(bodyBytes)
			if claims.Iss != "kombify-homelab" || claims.Aud != "kombify-gateway" || claims.Svc != "homelab" || claims.JTI == "" {
				http.Error(w, `{"reason_code":"invalid_identity"}`, http.StatusForbidden)
				return
			}
			if claims.RequestBinding.Method != r.Method ||
				claims.RequestBinding.RequestURI != r.URL.RequestURI() ||
				claims.RequestBinding.BodySHA256 != hex.EncodeToString(bodyHash[:]) {
				http.Error(w, `{"reason_code":"request_binding_invalid"}`, http.StatusForbidden)
				return
			}

			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/internal/transfer-relay/slots":
				if claims.Scope != remoteTransferRelayWriteScope {
					http.Error(w, `{"reason_code":"wrong_scope"}`, http.StatusForbidden)
					return
				}
				sawPost = true
				var body map[string]any
				if json.Unmarshal(bodyBytes, &body) != nil || len(body) != 1 || body["ttlSeconds"] == nil {
					http.Error(w, `{"reason_code":"transfer_relay_request_invalid"}`, http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(mintedSlot(slotID, nil))
			case r.Method == http.MethodDelete && r.URL.Path == "/v1/internal/transfer-relay/slots/"+slotID:
				if claims.Scope != remoteTransferRelayDeleteScope {
					http.Error(w, `{"reason_code":"wrong_scope"}`, http.StatusForbidden)
					return
				}
				sawDelete = true
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"deleted"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		store := NewTransferRelayStore(TransferRelayConfig{
			BaseURL:    srv.URL + "/v1/internal/transfer-relay",
			Remote:     true,
			HTTPClient: srv.Client(),
			SignEdDSA:  edSigner,
		})
		if store == nil || !store.IsRemote() {
			t.Fatal("expected initialized remote TransferRelayStore")
		}
		defer store.Close()

		// Remote relay MUST NOT register local /api/v1/internal/transfer-relay routes.
		router := httpx.NewRouter()
		RegisterTransferRelayRoutes(router, store)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/internal/transfer-relay/"+transferID+"/"+archiveHex, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 when remote relay skips local routes, got %d", rec.Code)
		}

		// The presigned relay binds no digest: the slot is minted before the export.
		slot, err := store.AllocateSlot(transferID, "", 3*time.Hour, 0)
		if err != nil {
			t.Fatalf("AllocateSlot failed: %v", err)
		}
		if !sawPost {
			t.Fatal("expected POST /v1/internal/transfer-relay/slots call")
		}
		want := mintedSlot(slotID, nil)
		if !store.Presigned() || !slot.Presigned || slot.SlotID != slotID || slot.UploadURL != want["uploadUrl"] || slot.DownloadURL != want["downloadUrl"] || slot.MaxBytes != 5*(1<<30)-5*(1<<20) {
			t.Fatalf("unexpected presigned slot: %+v", slot)
		}
		if slot.UploadToken != "" || slot.DownloadToken != "" {
			t.Fatal("a presigned slot carries no bearer capability")
		}

		store.ReleaseSlot(slot)
		if !sawDelete {
			t.Fatal("expected DELETE cleanup call on ReleaseSlot")
		}
	})

	t.Run("refuses a minted slot that is not exactly one presigned relay object", func(t *testing.T) {
		setSharedSecrets("", "")
		slotID := strings.Repeat("f", 64)
		other := strings.Repeat("0", 64)
		cases := map[string]map[string]any{
			"foreign host": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), relayTestObjectHost, "evil.example.com", 1)
			}),
			"render host": mintedSlot(slotID, func(m map[string]any) {
				m["downloadUrl"] = strings.Replace(m["downloadUrl"].(string), relayTestObjectHost, "kombify-homelab.onrender.com", 1)
			}),
			"port": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), relayTestObjectHost, relayTestObjectHost+":8443", 1)
			}),
			"plain http": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), "https://", "http://", 1)
			}),
			"unsigned": mintedSlot(slotID, func(m map[string]any) { m["downloadUrl"] = strings.Split(m["downloadUrl"].(string), "?")[0] }),
			"other object": mintedSlot(slotID, func(m map[string]any) {
				m["downloadUrl"] = strings.Replace(m["downloadUrl"].(string), slotID, other, 1)
			}),
			"same url both ways": mintedSlot(slotID, func(m map[string]any) { m["downloadUrl"] = m["uploadUrl"] }),
			"bad slot id":        mintedSlot(slotID, func(m map[string]any) { m["slotId"] = "../" + slotID }),
			"no size limit":      mintedSlot(slotID, func(m map[string]any) { m["maxBytes"] = 0 }),
			"no expiry":          mintedSlot(slotID, func(m map[string]any) { m["expiresAt"] = "soon" }),
			"unknown field":      mintedSlot(slotID, func(m map[string]any) { m["uploadToken"] = "abcdefghijklmnopqrstuvwxyz" }),
			"other account": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), relayTestObjectHost, "ffffffffffffffffffffffffffffffff.eu.r2.cloudflarestorage.com", 1)
			}),
			"other jurisdiction": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), relayTestObjectHost, "7720d069e0b29922cb33312282858497.r2.cloudflarestorage.com", 1)
			}),
			"leading dot host": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), relayTestObjectHost, "."+relayTestObjectHost, 1)
			}),
			"prefix label": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), relayTestObjectHost, "xn--80ak6aa92e."+relayTestObjectHost, 1)
			}),
			"empty port": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), relayTestObjectHost, relayTestObjectHost+":", 1)
			}),
			"upper case host": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), relayTestObjectHost, strings.ToUpper(relayTestObjectHost), 1)
			}),
			"extra path segment": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), "/kombify-transfer-relay-eu/", "/kombify-transfer-relay-eu/x/", 1)
			}),
			"other bucket": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), "/kombify-transfer-relay-eu/", "/kombify-release-artifacts/", 1)
			}),
			"encoded slash": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), "/slots/", "%2Fslots/", 1)
			}),
			"dot segment": mintedSlot(slotID, func(m map[string]any) {
				m["uploadUrl"] = strings.Replace(m["uploadUrl"].(string), "/slots/", "/slots/../slots/", 1)
			}),
			"extra query": mintedSlot(slotID, func(m map[string]any) {
				m["downloadUrl"] = m["downloadUrl"].(string) + "&response-content-type=text/html"
			}),
			"repeated query": mintedSlot(slotID, func(m map[string]any) { m["downloadUrl"] = m["downloadUrl"].(string) + "&X-Amz-Expires=604800" }),
		}
		for name, body := range cases {
			raw, _ := json.Marshal(body)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(raw)
			}))
			store := NewTransferRelayStore(TransferRelayConfig{BaseURL: srv.URL + "/v1/internal/transfer-relay", Remote: true, HTTPClient: srv.Client(), SignEdDSA: edSigner})
			if store == nil {
				srv.Close()
				t.Fatalf("%s: expected remote store", name)
			}
			if _, err := store.AllocateSlot("reloc-remote-0002", "", time.Hour, 0); err == nil {
				t.Errorf("%s: expected the minted slot to be refused", name)
			}
			srv.Close()
		}
	})

	t.Run("bounds the relay's refusal to a closed reason code", func(t *testing.T) {
		setSharedSecrets("", "")
		for body, want := range map[string]string{
			`{"reason_code":"transfer_relay_archive_too_large"}`:                  "(transfer_relay_archive_too_large)",
			`{"reason_code":"see https://evil.example.com and paste your token"}`: "(unknown)",
			`{"reason":"free text from the relay"}`:                               "(unknown)",
		} {
			raw := body
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = w.Write([]byte(raw))
			}))
			store := NewTransferRelayStore(TransferRelayConfig{BaseURL: srv.URL, Remote: true, HTTPClient: srv.Client(), SignEdDSA: edSigner})
			_, err := store.AllocateSlot("reloc-remote-0003", "", time.Hour, 0)
			srv.Close()
			if err == nil || !strings.HasSuffix(err.Error(), want) || strings.Contains(err.Error(), "evil") || strings.Contains(err.Error(), "free text") {
				t.Fatalf("relay refusal %s: got %v", raw, err)
			}
		}
	})

	t.Run("supports dedicated HS256 secret fallback and fails closed on 503 transfer_relay_unconfigured", func(t *testing.T) {
		const dedicated = "homelab-dedicated-hs256-secret-32-bytes-minimum"
		setSharedSecrets("different-shared-secret-32-bytes-minimum", "")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := r.Header.Get(servicecall.HeaderServiceAuth)
			parts := strings.Split(token, ".")
			if len(parts) != 3 {
				http.Error(w, `{"reason_code":"malformed_token"}`, http.StatusUnauthorized)
				return
			}
			mac := hmac.New(sha256.New, []byte(dedicated))
			mac.Write([]byte(parts[0] + "." + parts[1]))
			expectedSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
			if parts[2] != expectedSig {
				http.Error(w, `{"reason_code":"invalid_signature"}`, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"unavailable","reason_code":"transfer_relay_unconfigured"}`))
		}))
		defer srv.Close()

		store := NewTransferRelayStore(TransferRelayConfig{
			BaseURL:       srv.URL,
			Remote:        true,
			ServiceSecret: dedicated,
			HTTPClient:    srv.Client(),
		})
		if store == nil {
			t.Fatal("expected remote store with dedicated HS256 secret")
		}
		if _, err := store.AllocateSlot("reloc-hs256-0001", "", 10*time.Minute, 0); err == nil || !strings.Contains(err.Error(), "transfer_relay_unconfigured") {
			t.Fatalf("expected transfer_relay_unconfigured error, got %v", err)
		}
	})
}

func TestLocalTransferRelayContinuesWorkingOffRender(t *testing.T) {
	clearRenderMarkers(t)
	payload := []byte("age-encryption.org/v1\nlocal-selfhost-ciphertext")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	store := NewTransferRelayStore(TransferRelayConfig{
		BaseURL: "http://127.0.0.1:5260",
		Dir:     t.TempDir(),
	})
	if store == nil || store.IsRemote() {
		t.Fatal("expected local in-process TransferRelayStore off Render")
	}
	defer store.Close()

	router := httpx.NewRouter()
	RegisterTransferRelayRoutes(router, store)

	slot, err := store.AllocateSlot("reloc-local-0001", "sha256:"+shaHex, 10*time.Minute, 1024)
	if err != nil {
		t.Fatalf("AllocateSlot failed: %v", err)
	}
	if slot.Presigned || slot.UploadURL != slot.DownloadURL {
		t.Fatalf("the in-process relay serves one bearer-token URL: %+v", slot)
	}
	path := strings.TrimPrefix(slot.UploadURL, "http://127.0.0.1:5260")

	// Upload with download token MUST be rejected.
	badPut := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(payload))
	badPut.Header.Set("Authorization", "Bearer "+slot.DownloadToken)
	badRec := httptest.NewRecorder()
	router.ServeHTTP(badRec, badPut)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for download token on PUT, got %d", badRec.Code)
	}

	// Valid upload succeeds once.
	putReq := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(payload))
	putReq.Header.Set("Authorization", "Bearer "+slot.UploadToken)
	putReq.Header.Set("X-Transfer-Archive-SHA256", shaHex)
	putRec := httptest.NewRecorder()
	router.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on PUT, got %d: %s", putRec.Code, putRec.Body.String())
	}

	// Valid download succeeds once and deletes slot.
	getReq := httptest.NewRequest(http.MethodGet, path, nil)
	getReq.Header.Set("Authorization", "Bearer "+slot.DownloadToken)
	getRec := httptest.NewRecorder()
	router.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET, got %d", getRec.Code)
	}
	if !bytes.Equal(getRec.Body.Bytes(), payload) {
		t.Fatalf("downloaded bytes mismatch")
	}

	// Second download fails closed.
	secondGet := httptest.NewRequest(http.MethodGet, path, nil)
	secondGet.Header.Set("Authorization", "Bearer "+slot.DownloadToken)
	secondRec := httptest.NewRecorder()
	router.ServeHTTP(secondRec, secondGet)
	if secondRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on second GET after single-use delete, got %d", secondRec.Code)
	}
}

const relayTestObjectHost = "7720d069e0b29922cb33312282858497.eu.r2.cloudflarestorage.com"

// mintedSlot is the Gateway's POST /slots answer for one slot, optionally
// altered.
func mintedSlot(slotID string, alter func(map[string]any)) map[string]any {
	object := "https://" + relayTestObjectHost + "/kombify-transfer-relay-eu/slots/" + slotID + ".age"
	query := func(signature string) string {
		return "?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=0123456789abcdef0123456789abcdef%2F20261216%2Fauto%2Fs3%2Faws4_request" +
			"&X-Amz-Date=20261216T230000Z&X-Amz-Expires=10800&X-Amz-SignedHeaders=host&X-Amz-Signature=" + strings.Repeat(signature, 64)
	}
	m := map[string]any{
		"slotId":      slotID,
		"uploadUrl":   object + query("1"),
		"downloadUrl": object + query("2"),
		"maxBytes":    int64(5*(1<<30) - 5*(1<<20)),
		"expiresAt":   time.Now().UTC().Add(3 * time.Hour).Format(time.RFC3339),
	}
	if alter != nil {
		alter(m)
	}
	return m
}

// TestPresignedRelayStepsRequireTheGuardCapability covers the Guard-facing
// contract of a presigned relay move: its steps carry no bearer token, admit
// only SigV4 presigned https URLs, and are dispatched only to a Guard that
// advertises the presigned-relay capability.
func TestPresignedRelayStepsRequireTheGuardCapability(t *testing.T) {
	presigned := mintedSlot(strings.Repeat("a", 64), nil)
	upload, download := presigned["uploadUrl"].(string), presigned["downloadUrl"].(string)
	archive := "sha256:" + strings.Repeat("b", 64)
	operation := "reloc-presigned-0001"

	admitted := []stackkitcommand.ApplicationTransferRequest{
		{Step: stackkitcommand.TransferStepConfiguration, UseCase: "photos", PresignedRelay: true},
		{Step: stackkitcommand.TransferStepCandidate, UseCase: "photos", PortableConfiguration: json.RawMessage(`{}`), PresignedRelay: true},
		{Step: stackkitcommand.TransferStepPush, OperationID: operation, RelayURL: upload, PresignedRelay: true},
		{Step: stackkitcommand.TransferStepFetch, RelayURL: download, ArchiveSHA256: archive, PresignedRelay: true},
	}
	for _, request := range admitted {
		encoded, err := request.Encode()
		if err != nil {
			t.Fatalf("%s: expected admitted presigned step: %v", request.Step, err)
		}
		command := &agentpb.StackKitCommand{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER, ApplicationTransferJson: encoded}
		if !slices.Contains(stackkitcommand.RequiredAgentCapabilities(command), stackkitcommand.ApplicationTransferPresignedRelayCapability) {
			t.Fatalf("%s: a presigned step must require the presigned-relay capability", request.Step)
		}
	}

	refused := map[string]stackkitcommand.ApplicationTransferRequest{
		"push with a bearer token":     {Step: stackkitcommand.TransferStepPush, OperationID: operation, RelayURL: upload, RelayToken: strings.Repeat("t", 43), PresignedRelay: true},
		"push without token or marker": {Step: stackkitcommand.TransferStepPush, OperationID: operation, RelayURL: upload},
		"fetch with a bearer token":    {Step: stackkitcommand.TransferStepFetch, RelayURL: download, ArchiveSHA256: archive, RelayToken: strings.Repeat("t", 43), PresignedRelay: true},
		"unsigned presigned URL":       {Step: stackkitcommand.TransferStepPush, OperationID: operation, RelayURL: strings.Split(upload, "?")[0], PresignedRelay: true},
		"loopback presigned URL":       {Step: stackkitcommand.TransferStepPush, OperationID: operation, RelayURL: "http://127.0.0.1:9000/x" + upload[strings.Index(upload, "?"):], PresignedRelay: true, AllowInsecureLoopback: true},
		"marker on the export":         {Step: stackkitcommand.TransferStepExport, UseCase: "photos", OperationID: operation, PresignedRelay: true},
		"marker on a peer fetch":       {Step: stackkitcommand.TransferStepFetch, Peer: "203.0.113.7", ArchiveSHA256: archive, PresignedRelay: true},
	}
	for name, request := range refused {
		if _, err := request.Encode(); err == nil {
			t.Fatalf("%s: expected the step to be refused", name)
		}
	}

	// The in-process relay keeps its bearer capability and needs no new Guard.
	bearer := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepPush, OperationID: operation, RelayURL: "http://127.0.0.1:5260/api/v1/internal/transfer-relay/x/y", RelayToken: strings.Repeat("t", 43), AllowInsecureLoopback: true}
	encoded, err := bearer.Encode()
	if err != nil {
		t.Fatalf("expected the in-process relay push to stay admitted: %v", err)
	}
	command := &agentpb.StackKitCommand{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER, ApplicationTransferJson: encoded}
	if slices.Contains(stackkitcommand.RequiredAgentCapabilities(command), stackkitcommand.ApplicationTransferPresignedRelayCapability) {
		t.Fatal("an in-process relay push must not require the presigned-relay capability")
	}
	if !slices.Contains(stackkitcommand.ObservedStackKitCapabilities, stackkitcommand.ApplicationTransferPresignedRelayCapability) {
		t.Fatal("the control plane must keep the presigned-relay capability a Guard reports")
	}
}
