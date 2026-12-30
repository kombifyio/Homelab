package routes

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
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
