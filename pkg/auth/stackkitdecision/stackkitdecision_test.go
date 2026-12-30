package stackkitdecision

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func testReceipt(t *testing.T, mutate func(map[string]any)) json.RawMessage {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	receipt := map[string]any{
		"receiptId": "rcpt-0001", "decisionId": "dec-0001", "operationId": "op-0001", "subjectStore": SubjectStore,
		"issuedAt": now.Add(-time.Minute).Format(time.RFC3339), "expiresAt": now.Add(10 * time.Minute).Format(time.RFC3339),
		"outcome": "allowed", "optionKind": "allow_once", "answeredBy": map[string]any{"kind": "person", "id": "auth0|owner-0001"},
		"surface": "companion", "assurance": "L1", "intentDigest": "sha256:" + strings.Repeat("f", 64),
		"lifetime":  map[string]any{"scope": "once"},
		"signature": map[string]any{"alg": "ES256", "kid": "dr-1", "value": "c2lnbmF0dXJl"},
	}
	if mutate != nil {
		mutate(receipt)
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func expectRefusal(t *testing.T, err error, name string) {
	t.Helper()
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Name != name {
		t.Fatalf("expected %s, got %v", name, err)
	}
}

func TestCheckAdmitsOnlyTheFiledAllowedReceipt(t *testing.T) {
	digest := "sha256:" + strings.Repeat("f", 64)
	now := time.Now().UTC()
	admitted, err := Check(testReceipt(t, nil), "dec-0001", digest, now)
	if err != nil {
		t.Fatalf("the filed allowed receipt must be admitted: %v", err)
	}
	parts := strings.Split(admitted.Compact, ".")
	if len(parts) != 3 || parts[2] != "c2lnbmF0dXJl" {
		t.Fatalf("compact form %q", admitted.Compact)
	}
	header, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if string(header) != `{"alg":"ES256","kid":"dr-1","typ":"kombify.decision-receipt.v1"}` {
		t.Fatalf("header %s", header)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if strings.Contains(string(payload), "signature") || !strings.HasPrefix(string(payload), `{"answeredBy":{"id":"auth0|owner-0001","kind":"person"},"assurance":"L1",`) {
		t.Fatalf("payload %s", payload)
	}

	expectRefusal(t, func() error {
		_, err := Check(testReceipt(t, func(r map[string]any) { r["outcome"] = "denied" }), "dec-0001", digest, now)
		return err
	}(), RefusalInvalid)
	expectRefusal(t, func() error {
		_, err := Check(testReceipt(t, func(r map[string]any) { r["subjectStore"] = "ril_action" }), "dec-0001", digest, now)
		return err
	}(), RefusalInvalid)
	expectRefusal(t, func() error {
		_, err := Check(testReceipt(t, func(r map[string]any) { r["surface"] = "equipment" }), "dec-0001", digest, now)
		return err
	}(), RefusalInvalid)
	expectRefusal(t, func() error { _, err := Check(testReceipt(t, nil), "dec-0002", digest, now); return err }(), RefusalTargetMismatch)
	expectRefusal(t, func() error {
		_, err := Check(testReceipt(t, nil), "dec-0001", "sha256:"+strings.Repeat("0", 64), now)
		return err
	}(), RefusalTargetMismatch)
	expectRefusal(t, func() error {
		_, err := Check(testReceipt(t, nil), "dec-0001", digest, now.Add(20*time.Minute))
		return err
	}(), RefusalExpired)
	expectRefusal(t, func() error {
		_, err := Check(testReceipt(t, func(r map[string]any) {
			r["expiresAt"] = time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339)
		}), "dec-0001", digest, now)
		return err
	}(), RefusalInvalid)
}
