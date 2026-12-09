package trust

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// Zero-terminal Home PC onboarding (Autonomy A10): the preflight is a pure,
// read-only evaluation of the device the owner is about to pair. It never
// creates a worker, token or job and never returns a credential; the pairing
// token is still minted by POST /api/v1/trust/pairing-tokens after the owner
// confirms the recommendation.

const (
	hostPreflightMaxBodyBytes      = 4 << 10
	hostPreflightMinimumRAMGB      = 2
	hostPreflightRecommendedRAMGB  = 4
	hostPreflightMaxRAMGB          = 16384
	hostPreflightMinimumDiskGB     = 10
	hostPreflightRecommendedDiskGB = 20
	hostPreflightMaxDiskGB         = 1048576

	hostPreflightModeExistingHomelab = "existing_homelab"
	hostPreflightModeWSL2HomeNode    = "wsl2_home_node"
	hostPreflightModeUSBAppliance    = "usb_appliance"
	hostPreflightModeLinuxAgent      = "linux_agent"
	hostPreflightModeCloudVPS        = "cloud_vps_fallback"

	hostPreflightStatusPass = "pass"
	hostPreflightStatusWarn = "warn"
	hostPreflightStatusFail = "fail"

	hostPreflightMigrationHomeNodeToDedicated = "homelab.preflight.migration.home_node_to_dedicated"
)

// hostPreflightRequest is the onboarding wizard's device report. Every field
// except os is optional because the browser cannot always observe it; unknown
// values stay unknown instead of being guessed.
type hostPreflightRequest struct {
	OS                    string `json:"os"`
	RAMGB                 *int   `json:"ram_gb"`
	DiskFreeGB            *int   `json:"disk_free_gb"`
	VirtualizationEnabled *bool  `json:"virtualization_enabled"`
	WSL2Installed         *bool  `json:"wsl2_installed"`
	LANReachable          *bool  `json:"lan_reachable"`
}

// hostPreflightCheck is one localized readiness item. MessageKey is a
// translation key, never English prose.
type hostPreflightCheck struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	MessageKey string `json:"message_key"`
}

// hostPreflightResult is the preflight answer. MigrationGuidanceKey is only
// set when the recommendation moves an owner from a Home Node to a dedicated
// host.
type hostPreflightResult struct {
	OS                   string               `json:"os"`
	RecommendedMode      string               `json:"recommended_mode"`
	PairingSupported     bool                 `json:"pairing_supported"`
	ExistingPairedHosts  int                  `json:"existing_paired_hosts"`
	MigrationGuidanceKey string               `json:"migration_guidance_key,omitempty"`
	Checks               []hostPreflightCheck `json:"checks"`
}

func hostPreflightHandler(stores RouteStores) func(e *httpx.Event) error {
	return func(e *httpx.Event) error {
		userID, authErr := requireTrustUserID(e)
		if authErr != nil {
			return authErr
		}
		tenantID, err := requireTrustTenantID(e, userID, "homelab.trust.host-preflight")
		if err != nil {
			return err
		}
		if stores.Workers == nil {
			return trustStoreUnavailable(e)
		}

		var req hostPreflightRequest
		if e.Request.Body == nil {
			return httpx.BadRequest(e, "Invalid request body")
		}
		limited := http.MaxBytesReader(e.Response, e.Request.Body, hostPreflightMaxBodyBytes)
		dec := json.NewDecoder(limited)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			return httpx.BadRequest(e, "Invalid request body")
		}
		var trailing struct{}
		if err := dec.Decode(&trailing); err != io.EOF {
			return httpx.BadRequest(e, "Invalid request body")
		}
		osName, ok := normalizeHostPreflightOS(req.OS)
		if !ok {
			return httpx.BadRequest(e, "Unsupported os value")
		}
		if req.RAMGB != nil && (*req.RAMGB < 0 || *req.RAMGB > hostPreflightMaxRAMGB) {
			return httpx.BadRequest(e, "ram_gb must be between 0 and 16384")
		}
		if req.DiskFreeGB != nil && (*req.DiskFreeGB < 0 || *req.DiskFreeGB > hostPreflightMaxDiskGB) {
			return httpx.BadRequest(e, "disk_free_gb must be between 0 and 1048576")
		}

		// Only this owner's workers in this tenant count; another owner's
		// host never changes the recommendation.
		workers, err := stores.Workers.ListWorkersByTenant(e.Request.Context(), tenantID)
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to read paired hosts", nil)
		}
		existing := 0
		for _, worker := range workers {
			if worker.OwnerSubjectID != userID {
				continue
			}
			if hostPreflightWorkerIsPaired(worker) {
				existing++
			}
		}

		return httpx.Success(e, http.StatusOK, evaluateHostPreflight(osName, req, existing))
	}
}

func normalizeHostPreflightOS(value string) (string, bool) {
	switch strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "-", "_") {
	case "unknown":
		return "unknown", true
	case "windows", "win":
		return "windows", true
	case "linux":
		return "linux", true
	case "macos", "mac", "mac_os", "darwin":
		return "macos", true
	case "mini_pc", "minipc", "mini":
		return "mini_pc", true
	default:
		return "", false
	}
}

func hostPreflightWorkerIsPaired(worker controlplane.Worker) bool {
	switch worker.Status {
	case "revoked", "pending":
		return false
	case "approved", "connected", "active":
		return true
	}
	return worker.Approved
}

// evaluateHostPreflight is deterministic and side-effect free so the same
// report always yields the same recommendation.
func evaluateHostPreflight(osName string, req hostPreflightRequest, existingPairedHosts int) hostPreflightResult {
	checks := []hostPreflightCheck{hostPreflightOSCheck(osName)}
	if osName == "windows" {
		checks = append(checks, hostPreflightVirtualizationCheck(req.VirtualizationEnabled), hostPreflightWSL2Check(req.WSL2Installed))
	}
	checks = append(checks,
		hostPreflightMemoryCheck(req.RAMGB),
		hostPreflightDiskCheck(req.DiskFreeGB),
		hostPreflightLANCheck(req.LANReachable),
	)

	result := hostPreflightResult{
		OS:                  osName,
		ExistingPairedHosts: existingPairedHosts,
		Checks:              checks,
	}

	if existingPairedHosts > 0 {
		result.RecommendedMode = hostPreflightModeExistingHomelab
		result.PairingSupported = true
		return result
	}

	hardwareMinimum := hostPreflightHardwareMeetsMinimum(req.RAMGB, req.DiskFreeGB)
	hardwareRecommended := hostPreflightHardwareMeetsRecommended(req.RAMGB, req.DiskFreeGB)
	switch {
	case osName == "windows" && hardwareRecommended && hostPreflightBool(req.VirtualizationEnabled) && hostPreflightBool(req.WSL2Installed):
		// Ubuntu Home Node under WSL2 requires the recommended headroom
		// (>= 4 GB RAM and >= 20 GB free disk) in addition to virtualization
		// and WSL2; below that the wizard recommends a Cloud VPS fallback.
		result.RecommendedMode = hostPreflightModeWSL2HomeNode
		result.PairingSupported = true
		result.MigrationGuidanceKey = hostPreflightMigrationHomeNodeToDedicated
	case osName == "mini_pc":
		// A mini PC is already the dedicated appliance shape; the USB image
		// pairs it without needing the browser's hardware numbers.
		result.RecommendedMode = hostPreflightModeUSBAppliance
		result.PairingSupported = true
	case osName == "linux" && hardwareMinimum:
		// Native Linux agent runs directly without WSL2 VM overhead, so the
		// minimum 2 GB RAM / 10 GB disk floor is sufficient (checks still warn
		// below 4 GB / 20 GB).
		result.RecommendedMode = hostPreflightModeLinuxAgent
		result.PairingSupported = true
	default:
		result.RecommendedMode = hostPreflightModeCloudVPS
		result.PairingSupported = false
	}
	return result
}

func hostPreflightOSCheck(osName string) hostPreflightCheck {
	switch osName {
	case "windows":
		return hostPreflightCheck{ID: "os", Status: hostPreflightStatusPass, MessageKey: "homelab.preflight.check.os.windows_wsl2"}
	case "linux":
		return hostPreflightCheck{ID: "os", Status: hostPreflightStatusPass, MessageKey: "homelab.preflight.check.os.linux"}
	case "mini_pc":
		return hostPreflightCheck{ID: "os", Status: hostPreflightStatusPass, MessageKey: "homelab.preflight.check.os.mini_pc"}
	case "macos":
		return hostPreflightCheck{ID: "os", Status: hostPreflightStatusWarn, MessageKey: "homelab.preflight.check.os.macos"}
	default:
		return hostPreflightCheck{ID: "os", Status: hostPreflightStatusWarn, MessageKey: "homelab.preflight.check.os.unknown"}
	}
}

func hostPreflightVirtualizationCheck(enabled *bool) hostPreflightCheck {
	switch {
	case enabled == nil:
		return hostPreflightCheck{ID: "virtualization", Status: hostPreflightStatusWarn, MessageKey: "homelab.preflight.check.virtualization.unknown"}
	case *enabled:
		return hostPreflightCheck{ID: "virtualization", Status: hostPreflightStatusPass, MessageKey: "homelab.preflight.check.virtualization.enabled"}
	default:
		return hostPreflightCheck{ID: "virtualization", Status: hostPreflightStatusFail, MessageKey: "homelab.preflight.check.virtualization.disabled"}
	}
}

func hostPreflightWSL2Check(installed *bool) hostPreflightCheck {
	switch {
	case installed == nil:
		return hostPreflightCheck{ID: "wsl2", Status: hostPreflightStatusWarn, MessageKey: "homelab.preflight.check.wsl2.unknown"}
	case *installed:
		// Ubuntu Home Node under WSL2 wants >= 4 GB RAM and >= 20 GB free
		// disk; the memory and disk checks carry those thresholds.
		return hostPreflightCheck{ID: "wsl2", Status: hostPreflightStatusPass, MessageKey: "homelab.preflight.check.wsl2.installed"}
	default:
		return hostPreflightCheck{ID: "wsl2", Status: hostPreflightStatusFail, MessageKey: "homelab.preflight.check.wsl2.missing"}
	}
}

func hostPreflightMemoryCheck(ramGB *int) hostPreflightCheck {
	switch {
	case ramGB == nil:
		return hostPreflightCheck{ID: "memory", Status: hostPreflightStatusWarn, MessageKey: "homelab.preflight.check.memory.unknown"}
	case *ramGB < hostPreflightMinimumRAMGB:
		return hostPreflightCheck{ID: "memory", Status: hostPreflightStatusFail, MessageKey: "homelab.preflight.check.memory.below_minimum"}
	case *ramGB < hostPreflightRecommendedRAMGB:
		return hostPreflightCheck{ID: "memory", Status: hostPreflightStatusWarn, MessageKey: "homelab.preflight.check.memory.low"}
	default:
		return hostPreflightCheck{ID: "memory", Status: hostPreflightStatusPass, MessageKey: "homelab.preflight.check.memory.adequate"}
	}
}

func hostPreflightDiskCheck(diskFreeGB *int) hostPreflightCheck {
	switch {
	case diskFreeGB == nil:
		return hostPreflightCheck{ID: "disk", Status: hostPreflightStatusWarn, MessageKey: "homelab.preflight.check.disk.unknown"}
	case *diskFreeGB < hostPreflightMinimumDiskGB:
		return hostPreflightCheck{ID: "disk", Status: hostPreflightStatusFail, MessageKey: "homelab.preflight.check.disk.below_minimum"}
	case *diskFreeGB < hostPreflightRecommendedDiskGB:
		return hostPreflightCheck{ID: "disk", Status: hostPreflightStatusWarn, MessageKey: "homelab.preflight.check.disk.low"}
	default:
		return hostPreflightCheck{ID: "disk", Status: hostPreflightStatusPass, MessageKey: "homelab.preflight.check.disk.adequate"}
	}
}

func hostPreflightLANCheck(reachable *bool) hostPreflightCheck {
	switch {
	case reachable == nil:
		return hostPreflightCheck{ID: "lan", Status: hostPreflightStatusWarn, MessageKey: "homelab.preflight.check.lan.unknown"}
	case *reachable:
		return hostPreflightCheck{ID: "lan", Status: hostPreflightStatusPass, MessageKey: "homelab.preflight.check.lan.reachable"}
	default:
		// An unreachable LAN only degrades direct pairing; a tunnel or cloud
		// VPS still works, so it warns instead of failing.
		return hostPreflightCheck{ID: "lan", Status: hostPreflightStatusWarn, MessageKey: "homelab.preflight.check.lan.unreachable"}
	}
}

func hostPreflightHardwareMeetsMinimum(ramGB, diskFreeGB *int) bool {
	return ramGB != nil && *ramGB >= hostPreflightMinimumRAMGB &&
		diskFreeGB != nil && *diskFreeGB >= hostPreflightMinimumDiskGB
}

func hostPreflightHardwareMeetsRecommended(ramGB, diskFreeGB *int) bool {
	return ramGB != nil && *ramGB >= hostPreflightRecommendedRAMGB &&
		diskFreeGB != nil && *diskFreeGB >= hostPreflightRecommendedDiskGB
}

func hostPreflightBool(value *bool) bool { return value != nil && *value }
