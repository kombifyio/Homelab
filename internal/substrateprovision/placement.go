package substrateprovision

import (
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/safeconv"
	"github.com/kombifyio/homelab/internal/substrate"
)

var ErrInsufficientResources = errors.New("insufficient hypervisor resources")

type Placement struct {
	ServerID  string `json:"server_id"`
	ProfileID string `json:"profile_id"`
	Storage   string `json:"storage"`
	// ImportStorage optionally selects the active local directory storage used
	// for verified image imports, cloud-init snippets and HAOS archive staging.
	// When omitted, ResolveImportStorage selects Storage if eligible or falls
	// back to an active dir storage (preferring "local") so stock Proxmox hosts
	// with separate local (dir) and local-lvm/ZFS (images) storages work.
	ImportStorage string `json:"import_storage,omitempty"`
	Bridge        string `json:"bridge"`
	CPU           int    `json:"cpu"`
	MemoryMiB     int    `json:"memory_mib"`
	DiskGiB       int    `json:"disk_gib"`
	Isolated      bool   `json:"isolated,omitempty"`
	// Accelerator is the GPU the guest receives. RequiresAccelerator is set
	// when the selected use case cannot run without one, so a placement that
	// lost its device is refused instead of producing a guest that cannot run
	// the workload.
	Accelerator         *substrate.PCIPassthrough `json:"accelerator,omitempty"`
	RequiresAccelerator bool                      `json:"requires_accelerator,omitempty"`
}

const (
	minUbuntuStagingBytes uint64 = 2 << 30
	minHAOSStagingBytes   uint64 = 6 << 30
)

func isStagingStorageEligible(s substrate.Storage, profile substrate.Profile, needsHookscript, requireStagingHeadroom bool) bool {
	if s.Active != 1 {
		return false
	}
	// Empty Type retains compatibility with Guard observations emitted before
	// Storage.Type was added; once Type is reported, only local dir storages can
	// host cloud-init snippets and compressed image materialization.
	if s.Type != "" && s.Type != "dir" {
		return false
	}
	content := "," + s.Content + ","
	if !strings.Contains(content, ",import,") {
		return false
	}
	if (profile.CloudInit || needsHookscript) && !strings.Contains(content, ",snippets,") {
		return false
	}
	if profile.Appliance && !strings.Contains(content, ",vztmpl,") {
		return false
	}
	if requireStagingHeadroom {
		minBytes := minUbuntuStagingBytes
		if profile.Appliance {
			minBytes = minHAOSStagingBytes
		}
		if s.Available < minBytes {
			return false
		}
	}
	return true
}

// ResolveImportStorage returns the active local directory storage for image
// imports, cloud-init snippets and HAOS archive staging. If Placement.Storage
// itself qualifies (single-dir layout), it is preferred to preserve stable
// creation digests; otherwise an eligible dir storage (preferring "local", then
// largest available space) is selected automatically.
func ResolveImportStorage(p Placement, inventory substrate.Inventory) (string, error) {
	var profile *substrate.Profile
	for _, candidate := range substrate.Profiles() {
		if candidate.ID == p.ProfileID {
			copy := candidate
			profile = &copy
			break
		}
	}
	if profile == nil {
		return "", errors.New("guest resources outside profile limits")
	}
	needsHookscript := p.Accelerator != nil
	if requested := strings.TrimSpace(p.ImportStorage); requested != "" {
		for _, s := range inventory.Storage {
			if s.ID == requested && isStagingStorageEligible(s, *profile, needsHookscript, s.ID != p.Storage) {
				return s.ID, nil
			}
		}
		return "", fmt.Errorf("active local directory staging storage required")
	}
	for _, s := range inventory.Storage {
		if s.ID == p.Storage && isStagingStorageEligible(s, *profile, needsHookscript, false) {
			return s.ID, nil
		}
	}
	var best *substrate.Storage
	for i := range inventory.Storage {
		s := inventory.Storage[i]
		if !isStagingStorageEligible(s, *profile, needsHookscript, true) {
			continue
		}
		if s.ID == "local" {
			return s.ID, nil
		}
		if best == nil || s.Available > best.Available || (s.Available == best.Available && s.ID < best.ID) {
			copy := s
			best = &copy
		}
	}
	if best == nil {
		return "", fmt.Errorf("active local directory staging storage required")
	}
	return best.ID, nil
}

// ValidatePlacement checks guest resources against the profile and available
// substrate capacity. Inventory must already account for retained reservations.
// This decision grants no ownership, provider admission or resource reservation.
func ValidatePlacement(p Placement, inventory substrate.Inventory) error {
	var profile *substrate.Profile
	for _, candidate := range substrate.Profiles() {
		if candidate.ID == p.ProfileID {
			copy := candidate
			profile = &copy
			break
		}
	}
	if profile == nil || p.CPU < profile.MinCPU || p.CPU > 256 || p.MemoryMiB < profile.MinMemoryMiB || p.MemoryMiB > 1048576 || p.DiskGiB < profile.MinDiskGiB || p.DiskGiB > 65536 {
		return errors.New("guest resources outside profile limits")
	}
	if inventory.Architecture != profile.Architecture || !inventory.HardwareVirtualization {
		return substrate.ErrCapability
	}
	if p.CPU > inventory.CPU || safeconv.IntToUint64(p.MemoryMiB)*1024*1024 > inventory.MemoryAvailable {
		return ErrInsufficientResources
	}
	storageOK, bridgeOK := false, false
	for _, s := range inventory.Storage {
		if s.ID == p.Storage && s.Active == 1 && s.Available >= safeconv.IntToUint64(p.DiskGiB)*1024*1024*1024 {
			content := "," + s.Content + ","
			storageOK = strings.Contains(content, ",images,")
		}
	}
	if _, err := ResolveImportStorage(p, inventory); err != nil {
		storageOK = false
	}
	for _, n := range inventory.Networks {
		if n.Name == p.Bridge && n.Type == "bridge" && n.Active == 1 {
			bridgeOK = true
		}
	}
	if !storageOK || !bridgeOK {
		return fmt.Errorf("active LAN bridge and suitable image/import storage required")
	}
	if p.RequiresAccelerator && p.Accelerator == nil {
		return errors.New("the selected use case needs a GPU and the placement names none")
	}
	return nil
}
