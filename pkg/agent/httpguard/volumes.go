package httpguard

import (
	"context"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/shirou/gopsutil/v4/disk"

	"github.com/kombifyio/homelab/internal/safeconv"
)

const (
	// hostVolumeMinBytes is the smallest mounted filesystem reported as package
	// storage. Smaller mounts are firmware, boot, or virtual media.
	hostVolumeMinBytes = 1 << 30
	hostVolumeCap      = 8
)

// HostVolume is one mounted filesystem other than the root disk. External is
// always true for a volume that survives sanitizing: the root disk stays on
// Host.DiskGB.
type HostVolume struct {
	MountPoint string `json:"mount_point,omitempty"`
	SizeGB     int    `json:"size_gb,omitempty"`
	FreeGB     int    `json:"free_gb,omitempty"`
	Filesystem string `json:"filesystem,omitempty"`
	Label      string `json:"label,omitempty"`
	External   bool   `json:"external,omitempty"`
}

// HostStorageCapacity is the observed filesystem and free space of the host's
// container/application data root, matching StackKits Inventory storageCapacity.
type HostStorageCapacity struct {
	SourceRef         string  `json:"source_ref,omitempty"`
	Path              string  `json:"path,omitempty"`
	FreeGiB           float64 `json:"free_gib,omitempty"`
	FilesystemType    string  `json:"filesystem_type,omitempty"`
	FilesystemClass   string  `json:"filesystem_class,omitempty"`
	SupportsOwnership bool    `json:"supports_ownership,omitempty"`
}

// ObserveDataRootStorageCapacity observes the filesystem class, type, POSIX
// ownership capability, and free GiB of /var/lib/docker (or / when absent) on
// Linux so StackKits feasibility can verify storageFilesystem requirements.
func ObserveDataRootStorageCapacity(ctx context.Context) *HostStorageCapacity {
	if runtime.GOOS != "linux" {
		return nil
	}
	sourceRef := "system.container.dataRoot"
	target := "/var/lib/docker"
	if info, err := os.Stat(target); err != nil || !info.IsDir() {
		sourceRef = "storage.dataRoot"
		target = "/"
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return nil
	}
	resolved = path.Clean(resolved)
	partitions, err := disk.PartitionsWithContext(ctx, true)
	if err != nil {
		return nil
	}
	var bestMount, bestFstype, bestDevice string
	ambiguous := false
	for _, p := range partitions {
		mp := path.Clean(strings.TrimSpace(p.Mountpoint))
		if mp == "" || !strings.HasPrefix(mp, "/") {
			continue
		}
		if mp != "/" && resolved != mp && !strings.HasPrefix(resolved, mp+"/") {
			continue
		}
		fstype := strings.ToLower(strings.TrimSpace(p.Fstype))
		if len(mp) > len(bestMount) {
			bestMount, bestFstype, bestDevice, ambiguous = mp, fstype, strings.TrimSpace(p.Device), false
		} else if len(mp) == len(bestMount) && mp == bestMount && bestMount != "" {
			if fstype != bestFstype || strings.TrimSpace(p.Device) != bestDevice {
				ambiguous = true
			}
		}
	}
	if bestMount == "" || bestFstype == "" {
		return nil
	}
	usage, err := disk.UsageWithContext(ctx, resolved)
	if err != nil || usage == nil {
		return nil
	}
	fsClass, supportsOwnership := "unknown", false
	if !ambiguous {
		fsClass, supportsOwnership = classifyDataRootFilesystem(bestFstype, bestDevice)
	}
	return SanitizeHostStorageCapacity(&HostStorageCapacity{
		SourceRef:         sourceRef,
		Path:              target,
		FreeGiB:           math.Floor(float64(usage.Free) / float64(hostVolumeMinBytes)),
		FilesystemType:    bestFstype,
		FilesystemClass:   fsClass,
		SupportsOwnership: supportsOwnership,
	})
}

func classifyDataRootFilesystem(fstype, device string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(fstype)) {
	case "ext2", "ext3", "ext4", "xfs", "btrfs", "zfs":
		return "local-posix", true
	case "9p", "afs", "ceph", "cifs", "fuse.sshfs", "glusterfs", "nfs", "nfs4", "smb3", "sshfs":
		return "network", false
	case "exfat", "fat", "hfs", "hfsplus", "iso9660", "msdos", "ntfs", "ntfs3", "udf", "vfat":
		return "non-posix", false
	case "aufs", "devtmpfs", "overlay", "ramfs", "squashfs", "tmpfs":
		return "ephemeral", false
	}
	dev := strings.ToLower(strings.TrimSpace(device))
	if strings.HasPrefix(dev, "//") || strings.HasPrefix(dev, "nfs:") || strings.HasPrefix(dev, "cifs:") {
		return "network", false
	}
	return "unknown", false
}

// SanitizeHostStorageCapacity validates a Guard-reported data-root storage
// observation against the closed StackKits storageCapacity contract.
func SanitizeHostStorageCapacity(cap *HostStorageCapacity) *HostStorageCapacity {
	if cap == nil {
		return nil
	}
	sourceRef := strings.TrimSpace(cap.SourceRef)
	if sourceRef != "system.container.dataRoot" && sourceRef != "storage.dataRoot" {
		return nil
	}
	cleanPath := strings.TrimSpace(cap.Path)
	if cleanPath == "" || !strings.HasPrefix(cleanPath, "/") || strings.Contains(cleanPath, "..") {
		return nil
	}
	cleanPath = path.Clean(cleanPath)
	if math.IsNaN(cap.FreeGiB) || math.IsInf(cap.FreeGiB, 0) || cap.FreeGiB < 0 {
		return nil
	}
	fsClass := strings.ToLower(strings.TrimSpace(cap.FilesystemClass))
	switch fsClass {
	case "local-posix", "network", "non-posix", "ephemeral", "unknown":
	default:
		return nil
	}
	fsType := strings.ToLower(strings.TrimSpace(cap.FilesystemType))
	if len(fsType) > 64 {
		return nil
	}
	return &HostStorageCapacity{
		SourceRef:         sourceRef,
		Path:              cleanPath,
		FreeGiB:           math.Floor(cap.FreeGiB),
		FilesystemType:    fsType,
		FilesystemClass:   fsClass,
		SupportsOwnership: cap.SupportsOwnership && fsClass == "local-posix",
	}
}

// ObserveDataVolumes lists filesystems a customer can use for package data.
// A probe error returns no volumes and does not fail the host report. The
// root filesystem is not a volume.
func ObserveDataVolumes(ctx context.Context) []HostVolume {
	if runtime.GOOS != "linux" {
		return nil
	}
	partitions, err := disk.PartitionsWithContext(ctx, true)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var volumes []HostVolume
	for _, partition := range partitions {
		if partitionReadOnly(partition.Opts) {
			continue
		}
		mount := path.Clean(strings.TrimSpace(partition.Mountpoint))
		if seen[mount] || skippedDataMount(mount) {
			continue
		}
		usage, usageErr := disk.UsageWithContext(ctx, partition.Mountpoint)
		if usageErr != nil || usage == nil || usage.Total < hostVolumeMinBytes {
			continue
		}
		seen[mount] = true
		freeGB := safeconv.Uint64ToInt(usage.Free / hostVolumeMinBytes)
		if usage.Free < hostVolumeMinBytes {
			// Measured free space below 1 GiB is not an unknown zero.
			freeGB = 1
		}
		volumes = append(volumes, HostVolume{
			MountPoint: mount,
			SizeGB:     safeconv.Uint64ToInt(usage.Total / hostVolumeMinBytes),
			FreeGB:     freeGB,
			Filesystem: strings.ToLower(strings.TrimSpace(partition.Fstype)),
			Label:      volumeLabel(partition.Device),
			External:   true,
		})
	}
	return SanitizeHostVolumes(volumes)
}

// SanitizeHostVolumes keeps mounts a control plane may store. It drops the
// root disk, virtual filesystems, read-only media, and paths that are not a
// customer data volume. At most eight volumes remain, ordered by mount.
func SanitizeHostVolumes(volumes []HostVolume) []HostVolume {
	if len(volumes) == 0 {
		return nil
	}
	clean := make([]HostVolume, 0, len(volumes))
	seen := map[string]bool{}
	for _, volume := range volumes {
		next, ok := sanitizeHostVolume(volume)
		if !ok || seen[next.MountPoint] {
			continue
		}
		seen[next.MountPoint] = true
		clean = append(clean, next)
	}
	sort.Slice(clean, func(i, j int) bool { return clean[i].MountPoint < clean[j].MountPoint })
	if len(clean) > hostVolumeCap {
		clean = clean[:hostVolumeCap]
	}
	if len(clean) == 0 {
		return nil
	}
	return clean
}

func sanitizeHostVolume(volume HostVolume) (HostVolume, bool) {
	if !volume.External || volume.SizeGB < 1 || volume.FreeGB < 0 {
		return HostVolume{}, false
	}
	raw := strings.TrimSpace(volume.MountPoint)
	if strings.Contains(raw, "..") {
		return HostVolume{}, false
	}
	mount := path.Clean(raw)
	if skippedDataMount(mount) {
		return HostVolume{}, false
	}
	switch strings.ToLower(strings.TrimSpace(volume.Filesystem)) {
	case "ext4", "xfs", "btrfs":
	default:
		return HostVolume{}, false
	}
	label := sanitizeVolumeLabel(volume.Label)
	return HostVolume{
		MountPoint: mount,
		SizeGB:     volume.SizeGB,
		FreeGB:     volume.FreeGB,
		Filesystem: strings.ToLower(strings.TrimSpace(volume.Filesystem)),
		Label:      label,
		External:   true,
	}, true
}

func skippedDataMount(mount string) bool {
	if mount == "." || mount == "/" || !strings.HasPrefix(mount, "/") || strings.Contains(mount, "..") {
		return true
	}
	if mount == "/boot" || strings.HasPrefix(mount, "/boot/") || mount == "/sysroot" || strings.HasPrefix(mount, "/sysroot/") {
		return true
	}
	for _, prefix := range []string{
		"/snap", "/proc", "/sys", "/dev", "/run",
		"/var/lib/docker", "/var/lib/containerd", "/var/lib/containers",
	} {
		if mount == prefix || strings.HasPrefix(mount, prefix+"/") {
			return true
		}
	}
	return false
}

func partitionReadOnly(opts []string) bool {
	for _, opt := range opts {
		for _, token := range strings.Split(opt, ",") {
			if strings.TrimSpace(token) == "ro" {
				return true
			}
		}
	}
	return false
}

func volumeLabel(device string) string {
	device = strings.TrimSpace(device)
	if device == "" {
		return ""
	}
	target, err := filepath.EvalSymlinks(device)
	if err != nil {
		target = device
	}
	entries, err := os.ReadDir("/dev/disk/by-label")
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		resolved, linkErr := filepath.EvalSymlinks("/dev/disk/by-label/" + entry.Name())
		if linkErr != nil || resolved != target {
			continue
		}
		return entry.Name()
	}
	return ""
}

func sanitizeVolumeLabel(label string) string {
	label = strings.TrimSpace(label)
	if label == "" || len(label) > 64 {
		return ""
	}
	for _, char := range label {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9':
		case char == '.' || char == '_' || char == '-' || char == ':' || char == '+' || char == '/':
		default:
			return ""
		}
	}
	return label
}
