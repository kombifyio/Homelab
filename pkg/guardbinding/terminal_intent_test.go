package guardbinding

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func terminalIntentJSON(t *testing.T, mutate func(map[string]any)) []byte {
	t.Helper()
	doc := map[string]any{
		"schema": TerminalIntentSchema, "session_id": "0b7c4f0e-1d2a-4c3b-9e8f-112233445566",
		"server_id": "srv-1", "worker_id": "wrk-1", "container": "stackkit-media-main-jellyfin-1",
		"cols": 120, "rows": 40, "issued_at": "2026-12-17T12:00:00Z", "not_after": "2026-12-17T13:00:00Z",
		"audit_ref": "evt-1",
	}
	if mutate != nil {
		mutate(doc)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// The intent is the signed payload of a terminal open: its digest must not
// depend on field order or whitespace, and its decoder must refuse anything
// that could smuggle a second meaning past the signature (unknown fields,
// trailing data, a container name read as a flag or an ID, another schema).
func TestTerminalIntentDigestAndStrictDecode(t *testing.T) {
	raw := terminalIntentJSON(t, nil)
	reordered := []byte(`{"audit_ref":"evt-1","not_after":"2026-12-17T13:00:00Z","issued_at":"2026-12-17T12:00:00Z","rows":40,"cols":120,
		"container":"stackkit-media-main-jellyfin-1","worker_id":"wrk-1","server_id":"srv-1","session_id":"0b7c4f0e-1d2a-4c3b-9e8f-112233445566",
		"schema":"kombify.guard-terminal-intent/v1"}`)
	a, errA := CanonicalDigest(raw)
	b, errB := CanonicalDigest(reordered)
	if errA != nil || errB != nil || a != b {
		t.Fatalf("digest depends on encoding: %s vs %s (%v, %v)", a, b, errA, errB)
	}
	intent, err := DecodeTerminalIntent(raw)
	if err != nil {
		t.Fatal(err)
	}
	if intent.Container != "stackkit-media-main-jellyfin-1" || !intent.NotAfter.Equal(time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)) {
		t.Fatalf("decoded %+v", intent)
	}
	if TerminalCommandID(intent.SessionID) != "terminal-0b7c4f0e-1d2a-4c3b-9e8f-112233445566" {
		t.Fatal("command ID")
	}

	refused := map[string][]byte{
		"unknown field":         terminalIntentJSON(t, func(d map[string]any) { d["user"] = "root" }),
		"other schema":          terminalIntentJSON(t, func(d map[string]any) { d["schema"] = "kombify.guard-terminal-intent/v2" }),
		"upper-case session":    terminalIntentJSON(t, func(d map[string]any) { d["session_id"] = "0B7C4F0E-1D2A-4C3B-9E8F-112233445566" }),
		"flag container":        terminalIntentJSON(t, func(d map[string]any) { d["container"] = "--privileged" }),
		"empty container":       terminalIntentJSON(t, func(d map[string]any) { d["container"] = "" }),
		"path container":        terminalIntentJSON(t, func(d map[string]any) { d["container"] = "a/b" }),
		"label with a slash":    terminalIntentJSON(t, func(d map[string]any) { d["server_id"] = "srv/1" }),
		"audit ref with spaces": terminalIntentJSON(t, func(d map[string]any) { d["audit_ref"] = "a b" }),
		"missing not_after":     terminalIntentJSON(t, func(d map[string]any) { delete(d, "not_after") }),
		"trailing data":         append(terminalIntentJSON(t, nil), []byte(` {}`)...),
	}
	for name, raw := range refused {
		if _, err := DecodeTerminalIntent(raw); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}

	for _, tc := range []struct{ cols, rows, wantCols, wantRows int }{
		{0, 0, TerminalMinCols, TerminalMinRows}, {120, 40, 120, 40}, {5000, 5000, TerminalMaxCols, TerminalMaxRows},
	} {
		if c, r := ClampTerminalSize(tc.cols, tc.rows); c != tc.wantCols || r != tc.wantRows {
			t.Errorf("clamp(%d,%d) = %d,%d", tc.cols, tc.rows, c, r)
		}
	}
}

// TestTerminalEligibilityDecode covers the per-container inventory fact the
// daemon forwards and the control plane stores (design 9.5): strict, bounded,
// closed reasons, rejected whole on any defect.
func TestTerminalEligibilityDecode(t *testing.T) {
	id := func(c string) string { return strings.Repeat(c, 64) }
	good := `[{"id":"` + id("a") + `","name":"stackkit-media-main-jellyfin-1","eligible":true},` +
		`{"id":"` + id("b") + `","name":"stackkit-game-main-wings-1","eligible":false,"reason":"host_equivalent"}]`
	entries, err := DecodeTerminalEligibility([]byte(good))
	if err != nil || len(entries) != 2 || !entries[0].Eligible || entries[1].Reason != TerminalReasonHostEquivalent {
		t.Fatalf("valid fact: %v %+v", err, entries)
	}
	if entries, err := DecodeTerminalEligibility([]byte(`[]`)); err != nil || entries == nil || len(entries) != 0 {
		t.Errorf("empty host: %v %+v", err, entries)
	}
	one := func(fields string) string { return `[{"id":"` + id("c") + `",` + fields + `}]` }
	for name, raw := range map[string]string{
		"null":                     `null`,
		"object":                   `{}`,
		"trailing data":            good + `[]`,
		"unknown field":            one(`"name":"app","eligible":true,"image":"x"`),
		"short ID":                 `[{"id":"abc","name":"app","eligible":true}]`,
		"upper-case ID":            `[{"id":"` + id("A") + `","name":"app","eligible":true}]`,
		"name with a slash":        one(`"name":"/app","eligible":true`),
		"name like a flag":         one(`"name":"-app","eligible":true`),
		"eligible with a reason":   one(`"name":"app","eligible":true,"reason":"platform"`),
		"refused without a reason": one(`"name":"app","eligible":false`),
		"resolution reason":        one(`"name":"app","eligible":false,"reason":"not_found"`),
		"unknown reason":           one(`"name":"app","eligible":false,"reason":"maybe"`),
		"same ID twice":            `[{"id":"` + id("d") + `","name":"a","eligible":true},{"id":"` + id("d") + `","name":"b","eligible":true}]`,
		"same name twice":          `[{"id":"` + id("d") + `","name":"a","eligible":true},{"id":"` + id("e") + `","name":"a","eligible":true}]`,
	} {
		if entries, err := DecodeTerminalEligibility([]byte(raw)); err == nil {
			t.Errorf("%s: accepted %+v", name, entries)
		}
	}
	over := make([]TerminalEligibility, MaxTerminalEligibility+1)
	for i := range over {
		over[i] = TerminalEligibility{ID: fmt.Sprintf("%064x", i+1), Name: fmt.Sprintf("c%d", i), Eligible: true}
	}
	if err := ValidateTerminalEligibility(over); err == nil {
		t.Error("more than the bound accepted")
	}
	if err := ValidateTerminalEligibility(over[:MaxTerminalEligibility]); err != nil {
		t.Errorf("at the bound: %v", err)
	}
}
