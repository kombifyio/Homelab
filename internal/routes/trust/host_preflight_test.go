package trust

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

func TestNormalizeHostPreflightOS(t *testing.T) {
	for _, test := range []struct {
		in   string
		want string
		ok   bool
	}{
		{in: "", ok: false},
		{in: "unknown", want: "unknown", ok: true},
		{in: " Windows ", want: "windows", ok: true},
		{in: "Linux", want: "linux", ok: true},
		{in: "macOS", want: "macos", ok: true},
		{in: "darwin", want: "macos", ok: true},
		{in: "mini-pc", want: "mini_pc", ok: true},
		{in: "miniPC", want: "mini_pc", ok: true},
		{in: "solaris", ok: false},
	} {
		got, ok := normalizeHostPreflightOS(test.in)
		if ok != test.ok || (ok && got != test.want) {
			t.Fatalf("normalizeHostPreflightOS(%q) = (%q, %v), want (%q, %v)", test.in, got, ok, test.want, test.ok)
		}
	}
}

func TestEvaluateHostPreflightWindowsReadyRecommendsWSL2HomeNode(t *testing.T) {
	yes := true
	ram, disk := 8, 64
	result := evaluateHostPreflight("windows", hostPreflightRequest{
		OS: "windows", RAMGB: &ram, DiskFreeGB: &disk, VirtualizationEnabled: &yes, WSL2Installed: &yes, LANReachable: &yes,
	}, 0)

	if result.RecommendedMode != hostPreflightModeWSL2HomeNode || !result.PairingSupported {
		t.Fatalf("unexpected recommendation: %#v", result)
	}
	if result.MigrationGuidanceKey != hostPreflightMigrationHomeNodeToDedicated {
		t.Fatalf("WSL2 home node must carry migration guidance, got %q", result.MigrationGuidanceKey)
	}
	for _, check := range result.Checks {
		if check.Status == hostPreflightStatusFail {
			t.Fatalf("ready Windows host has a failing check: %#v", check)
		}
		if check.MessageKey == "" {
			t.Fatalf("check %q has no localized message key", check.ID)
		}
	}
}

func TestEvaluateHostPreflightVirtualizationDisabledFallsBack(t *testing.T) {
	no := false
	ram, disk := 16, 100
	result := evaluateHostPreflight("windows", hostPreflightRequest{
		OS: "windows", RAMGB: &ram, DiskFreeGB: &disk, VirtualizationEnabled: &no, WSL2Installed: &no,
	}, 0)

	if result.RecommendedMode != hostPreflightModeCloudVPS || result.PairingSupported {
		t.Fatalf("disabled virtualization must fall back, got %#v", result)
	}
	assertHostPreflightCheck(t, result, "virtualization", hostPreflightStatusFail)
	assertHostPreflightCheck(t, result, "wsl2", hostPreflightStatusFail)
}

func TestEvaluateHostPreflightInsufficientRAMFallsBack(t *testing.T) {
	ram, disk := 1, 100
	result := evaluateHostPreflight("linux", hostPreflightRequest{OS: "linux", RAMGB: &ram, DiskFreeGB: &disk}, 0)

	if result.RecommendedMode != hostPreflightModeCloudVPS || result.PairingSupported {
		t.Fatalf("insufficient RAM must fall back, got %#v", result)
	}
	assertHostPreflightCheck(t, result, "memory", hostPreflightStatusFail)
}

func TestEvaluateHostPreflightMiniPCRecomeUSBAppliance(t *testing.T) {
	result := evaluateHostPreflight("mini_pc", hostPreflightRequest{OS: "mini_pc"}, 0)
	if result.RecommendedMode != hostPreflightModeUSBAppliance || !result.PairingSupported {
		t.Fatalf("mini PC must recommend the USB appliance, got %#v", result)
	}
}

func TestEvaluateHostPreflightExistingHomelabWins(t *testing.T) {
	result := evaluateHostPreflight("macos", hostPreflightRequest{OS: "macos"}, 1)
	if result.RecommendedMode != hostPreflightModeExistingHomelab || !result.PairingSupported {
		t.Fatalf("an existing paired host must win, got %#v", result)
	}
	if result.ExistingPairedHosts != 1 {
		t.Fatalf("existing paired hosts = %d, want 1", result.ExistingPairedHosts)
	}
}

func TestHostPreflightHandlerCountsOnlyCallersPairedWorkers(t *testing.T) {
	store := controlplane.NewMemoryStore()
	ctx := context.Background()
	for _, worker := range []controlplane.Worker{
		{ID: "mine", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Status: "approved", Approved: true},
		{ID: "mine-pending", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Status: "pending"},
		{ID: "other-owner", TenantID: "tenant-1", OwnerSubjectID: "owner-2", Status: "approved", Approved: true},
		{ID: "other-tenant", TenantID: "tenant-2", OwnerSubjectID: "owner-1", Status: "approved", Approved: true},
	} {
		if _, err := store.UpsertWorkerHeartbeat(ctx, worker); err != nil {
			t.Fatalf("seed worker %s: %v", worker.ID, err)
		}
	}

	event, recorder := pairingRouteTestEvent(http.MethodPost, "/api/v1/trust/host-preflight", "owner-1", "tenant-1", []byte(`{"os":"linux","ram_gb":8,"disk_free_gb":64}`))
	if err := hostPreflightHandler(RouteStores{Workers: store})(event); err != nil {
		t.Fatalf("host preflight: %v", err)
	}
	var response struct {
		Data hostPreflightResult `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Data.ExistingPairedHosts != 1 {
		t.Fatalf("existing paired hosts = %d, want only the caller's approved worker", response.Data.ExistingPairedHosts)
	}
	if response.Data.RecommendedMode != hostPreflightModeExistingHomelab {
		t.Fatalf("recommended mode = %q, want %q", response.Data.RecommendedMode, hostPreflightModeExistingHomelab)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
}

func TestHostPreflightHandlerRejectsUnknownOS(t *testing.T) {
	store := controlplane.NewMemoryStore()
	oversized := `{"os":"linux","extra":"` + strings.Repeat("a", hostPreflightMaxBodyBytes+64) + `"}`
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "unknown os", body: `{"os":"plan9"}`},
		{name: "missing os", body: `{}`},
		{name: "unknown field", body: `{"os":"linux","unexpected":true}`},
		{name: "malformed json", body: `{"os":`},
		{name: "oversized body", body: oversized},
		{name: "negative ram", body: `{"os":"linux","ram_gb":-1}`},
		{name: "negative disk", body: `{"os":"linux","disk_free_gb":-5}`},
		{name: "excessive ram", body: `{"os":"linux","ram_gb":100000}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event, recorder := pairingRouteTestEvent(http.MethodPost, "/api/v1/trust/host-preflight", "owner-1", "tenant-1", []byte(tc.body))
			if err := hostPreflightHandler(RouteStores{Workers: store})(event); err != nil {
				t.Fatalf("host preflight (%s): %v", tc.name, err)
			}
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status (%s) = %d, want %d", tc.name, recorder.Code, http.StatusBadRequest)
			}
		})
	}
}

func TestEvaluateHostPreflightWindowsBelowRecommendedFallsBack(t *testing.T) {
	yes := true
	ram, disk := 2, 10
	result := evaluateHostPreflight("windows", hostPreflightRequest{
		OS: "windows", RAMGB: &ram, DiskFreeGB: &disk, VirtualizationEnabled: &yes, WSL2Installed: &yes,
	}, 0)

	if result.RecommendedMode != hostPreflightModeCloudVPS || result.PairingSupported {
		t.Fatalf("Windows host below recommended 4 GB / 20 GB must fall back, got %#v", result)
	}
	assertHostPreflightCheck(t, result, "memory", hostPreflightStatusWarn)
	assertHostPreflightCheck(t, result, "disk", hostPreflightStatusWarn)
	for _, check := range result.Checks {
		if !strings.HasPrefix(check.MessageKey, "homelab.preflight.") {
			t.Fatalf("check %q message key %q missing homelab.preflight. prefix", check.ID, check.MessageKey)
		}
	}
}

func TestHostPreflightHandlerRequiresAuth(t *testing.T) {
	store := controlplane.NewMemoryStore()
	event, _ := pairingRouteTestEvent(http.MethodPost, "/api/v1/trust/host-preflight", "", "", []byte(`{"os":"linux"}`))
	err := hostPreflightHandler(RouteStores{Workers: store})(event)
	var apiErr *httpx.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated preflight = %v, want a 401 APIError", err)
	}
}

func assertHostPreflightCheck(t *testing.T, result hostPreflightResult, id, status string) {
	t.Helper()
	for _, check := range result.Checks {
		if check.ID == id {
			if check.Status != status {
				t.Fatalf("check %q status = %q, want %q", id, check.Status, status)
			}
			return
		}
	}
	t.Fatalf("check %q missing from %#v", id, result.Checks)
}
