package httpguard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

// HostDrivesMaxAge is how long an observation of the drives may be acted on.
// The Guard looks again after it and whenever a disk is plugged in or pulled.
const HostDrivesMaxAge = 60 * time.Second

const (
	hostDiskCap       = 16
	hostDiskVolumeCap = 16
)

// HostDrives is what the Guard saw attached to the server: every physical
// disk once, with the filesystems on it. It is an observation, never an
// approval: before a disk is changed StackKits looks again on the server and
// compares with what the owner confirmed.
type HostDrives struct {
	// ObservedAt is when the Guard looked. See Stale.
	ObservedAt time.Time  `json:"observed_at"`
	Disks      []HostDisk `json:"disks,omitempty"`
}

// Stale reports whether the observation is too old to offer anything from.
func (d *HostDrives) Stale(now time.Time) bool {
	return d == nil || d.ObservedAt.IsZero() || now.Sub(d.ObservedAt) > HostDrivesMaxAge
}

// HostDisk is one physical disk, however many partitions it holds.
type HostDisk struct {
	// PhysicalID is a digest of the disk's world wide name or serial number,
	// or of its port where it states neither. The number itself stays on the
	// server.
	PhysicalID string `json:"physical_id,omitempty"`
	// IDSource is "wwn", "serial" or "path".
	IDSource string `json:"id_source,omitempty"`
	// Kind is usb-hdd, usb-ssd, usb-flash, sd-card, sata-hdd, sata-ssd, nvme,
	// guest-disk or disk.
	Kind      string `json:"kind"`
	Model     string `json:"model,omitempty"`
	SizeBytes int64  `json:"size_bytes"`
	Removable bool   `json:"removable,omitempty"`
	ReadOnly  bool   `json:"read_only,omitempty"`
	// System is a disk the server runs from. It is never offered.
	System bool `json:"system,omitempty"`
	// Virtual is a disk a hypervisor provides.
	Virtual bool `json:"virtual,omitempty"`
	// IndependenceProven is whether this is known to be a disk of its own. A
	// virtual disk and one without an identity never are.
	IndependenceProven bool `json:"independence_proven,omitempty"`
	// Content is "none" when nothing on the disk is recognised (which does
	// not make it empty), "filesystem", "partitions" or "other" for a volume
	// group, RAID, ZFS, swap or an encrypted disk.
	Content string           `json:"content"`
	Volumes []HostDiskVolume `json:"volumes,omitempty"`
}

// HostDiskVolume is one filesystem on a disk.
type HostDiskVolume struct {
	UUID       string `json:"uuid,omitempty"`
	Filesystem string `json:"filesystem"`
	Label      string `json:"label,omitempty"`
	SizeBytes  int64  `json:"size_bytes"`
	// FreeBytes is measured on a mounted filesystem and absent otherwise.
	FreeBytes  *int64 `json:"free_bytes,omitempty"`
	MountPoint string `json:"mount_point,omitempty"`
	// WriteAccess is "writable", "read-only" or, for a filesystem that is not
	// mounted, "unverified".
	WriteAccess string `json:"write_access"`
	// Roles are what the filesystem may be offered for: app-data, backup,
	// media, media-read-only, import. ext4, XFS and Btrfs can hold application
	// data; NTFS, exFAT and FAT are for import, media that is read and a
	// backup copy once driver and writing are checked.
	Roles []string `json:"roles,omitempty"`
}

var (
	hostDiskKinds    = map[string]bool{"usb-hdd": true, "usb-ssd": true, "usb-flash": true, "sd-card": true, "sata-hdd": true, "sata-ssd": true, "nvme": true, "guest-disk": true, "disk": true}
	hostDiskContents = map[string]bool{"none": true, "filesystem": true, "partitions": true, "other": true}
	hostDiskSources  = map[string]bool{"wwn": true, "serial": true, "path": true}
	hostWriteAccess  = map[string]bool{"writable": true, "read-only": true, "unverified": true}
	hostDriveRoles   = map[string]bool{"app-data": true, "backup": true, "media": true, "media-read-only": true, "import": true}
	hostDiskID       = regexp.MustCompile(`^[0-9a-f]{32}$`)
	hostVolumeUUID   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{3,63}$`)
	hostDiskModel    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._+/-]{0,63}$`)
	hostDiskVirtual  = regexp.MustCompile(`(?i)\b(qemu|vmware|vbox|virtualbox|virtual|msft|xen|virtio|persistentdisk|elastic block store|hc volume|blockvolume)\b`)
	hostCardReader   = regexp.MustCompile(`(?i)\b(card|reader|sd|mmc|microsd)\b`)
	hostVirtualBlock = regexp.MustCompile(`^(loop|ram|zram|nbd|dm-|md|sr|fd)`)
)

// hostFilesystemRoles is the filesystem matrix of a Linux server.
func hostFilesystemRoles(filesystem, access string) []string {
	if access == "read-only" {
		switch filesystem {
		case "ext2", "ext3", "ext4", "xfs", "btrfs", "ntfs", "exfat", "vfat":
			return []string{"import", "media-read-only"}
		}
		return nil
	}
	switch filesystem {
	case "ext4", "xfs", "btrfs":
		return []string{"app-data", "backup", "media", "media-read-only", "import"}
	case "ext2", "ext3":
		return []string{"backup", "media", "media-read-only", "import"}
	case "ntfs", "exfat", "vfat":
		return []string{"import", "media-read-only", "backup"}
	}
	return nil
}

// UnmarshalJSON keeps only what a control plane may store, so a report is
// sanitized wherever it is read.
func (d *HostDrives) UnmarshalJSON(raw []byte) error {
	type plain HostDrives
	var read plain
	if err := json.Unmarshal(raw, &read); err != nil {
		return err
	}
	if clean := (*HostDrives)(&read).Sanitized(); clean != nil {
		*d = *clean
	} else {
		*d = HostDrives{}
	}
	return nil
}

// Sanitized keeps closed vocabularies, bounded tokens and nothing else. It
// returns nil for a report without a time: its age could not be judged.
func (d *HostDrives) Sanitized() *HostDrives {
	if d == nil || d.ObservedAt.IsZero() {
		return nil
	}
	clean := HostDrives{ObservedAt: d.ObservedAt.UTC()}
	for _, item := range d.Disks {
		if !hostDiskKinds[item.Kind] || !hostDiskContents[item.Content] || item.SizeBytes <= 0 || len(clean.Disks) == hostDiskCap {
			continue
		}
		kept := HostDisk{Kind: item.Kind, Content: item.Content, SizeBytes: item.SizeBytes, Removable: item.Removable, ReadOnly: item.ReadOnly, System: item.System}
		kept.Virtual = item.Virtual || item.Kind == "guest-disk"
		if hostDiskID.MatchString(item.PhysicalID) && hostDiskSources[item.IDSource] {
			kept.PhysicalID, kept.IDSource = item.PhysicalID, item.IDSource
		}
		if hostDiskModel.MatchString(item.Model) {
			kept.Model = item.Model
		}
		// Never taken from the report alone.
		kept.IndependenceProven = item.IndependenceProven && !kept.Virtual && kept.PhysicalID != "" && kept.Kind != "disk"
		for _, volume := range item.Volumes {
			filesystem := strings.ToLower(strings.TrimSpace(volume.Filesystem))
			if volume.SizeBytes <= 0 || !hostWriteAccess[volume.WriteAccess] || !hostHardwareToken.MatchString(filesystem) || len(kept.Volumes) == hostDiskVolumeCap {
				continue
			}
			next := HostDiskVolume{Filesystem: filesystem, SizeBytes: volume.SizeBytes, WriteAccess: volume.WriteAccess, Label: sanitizeVolumeLabel(volume.Label)}
			if hostVolumeUUID.MatchString(volume.UUID) {
				next.UUID = volume.UUID
			}
			if mount := filepath.ToSlash(strings.TrimSpace(volume.MountPoint)); strings.HasPrefix(mount, "/") && !strings.Contains(mount, "..") && len(mount) <= 256 {
				next.MountPoint = mount
				if volume.FreeBytes != nil && *volume.FreeBytes >= 0 && *volume.FreeBytes <= volume.SizeBytes {
					free := *volume.FreeBytes
					next.FreeBytes = &free
				}
			} else {
				next.WriteAccess = map[bool]string{true: "read-only", false: "unverified"}[volume.WriteAccess == "read-only"]
			}
			// The roles follow from the matrix; a report cannot widen them.
			if !kept.System && kept.Content != "other" {
				allowed := hostFilesystemRoles(filesystem, next.WriteAccess)
				for _, role := range volume.Roles {
					if hostDriveRoles[role] && slices.Contains(allowed, role) && !slices.Contains(next.Roles, role) {
						next.Roles = append(next.Roles, role)
					}
				}
			}
			kept.Volumes = append(kept.Volumes, next)
		}
		clean.Disks = append(clean.Disks, kept)
	}
	return &clean
}

// PhysicallyIndependent reports whether the two disks are proven to be
// different ones. Unknown or virtual backing never proves it.
func (a HostDisk) PhysicallyIndependent(b HostDisk) bool {
	return a.IndependenceProven && b.IndependenceProven && a.PhysicalID != "" && a.PhysicalID != b.PhysicalID
}

type hostBlockDevice struct {
	Name     string            `json:"name"`
	Path     string            `json:"path"`
	Size     json.RawMessage   `json:"size"`
	Type     string            `json:"type"`
	FSType   string            `json:"fstype"`
	PTType   string            `json:"pttype"`
	UUID     string            `json:"uuid"`
	Label    string            `json:"label"`
	Model    string            `json:"model"`
	Vendor   string            `json:"vendor"`
	Tran     string            `json:"tran"`
	Serial   string            `json:"serial"`
	WWN      string            `json:"wwn"`
	RM       json.RawMessage   `json:"rm"`
	RO       json.RawMessage   `json:"ro"`
	Rota     json.RawMessage   `json:"rota"`
	Children []hostBlockDevice `json:"children"`
}

// Different util-linux releases print numbers and flags plain or quoted.
func hostBlockFlag(raw json.RawMessage) bool {
	text := strings.Trim(string(raw), `"`)
	return text == "true" || text == "1"
}

func hostBlockSize(raw json.RawMessage) int64 {
	size, _ := strconv.ParseInt(strings.Trim(string(raw), `"`), 10, 64)
	return size
}

type hostMount struct {
	point    string
	readOnly bool
}

// hostDriveFacts is what the listing cannot say.
type hostDriveFacts struct {
	// guest is whether a hypervisor runs this server.
	guest bool
	// ports names the port of each whole disk; mounts the mount of each device.
	ports  map[string]string
	mounts map[string]hostMount
	swaps  map[string]bool
	free   func(mount string) (int64, bool)
}

// classifyHostDrives turns one lsblk listing into the report.
func classifyHostDrives(raw []byte, facts hostDriveFacts, observedAt time.Time) *HostDrives {
	var listing struct {
		Devices []hostBlockDevice `json:"blockdevices"`
	}
	if json.Unmarshal(raw, &listing) != nil {
		return nil
	}
	report := HostDrives{ObservedAt: observedAt}
	for _, device := range listing.Devices {
		size := hostBlockSize(device.Size)
		if device.Type != "disk" || size <= 0 || hostVirtualBlock.MatchString(device.Name) {
			continue
		}
		model := strings.Join(strings.Fields(device.Vendor+" "+device.Model), " ")
		bus := strings.ToLower(strings.TrimSpace(device.Tran))
		removable, rotating := hostBlockFlag(device.RM), hostBlockFlag(device.Rota)
		item := HostDisk{Model: model, SizeBytes: size, Removable: removable || bus == "usb", ReadOnly: hostBlockFlag(device.RO)}
		named := func(prefixes ...string) bool {
			return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(device.Name, prefix) })
		}
		// A disk on a USB port of a virtual machine is passed through, unless
		// the hypervisor made it up; everything else there is the hypervisor's.
		item.Virtual = bus == "virtio" || named("vd", "xvd") || hostDiskVirtual.MatchString(model) || (facts.guest && bus != "usb")
		switch {
		case item.Virtual:
			item.Kind = "guest-disk"
		case bus == "mmc" || named("mmcblk"), bus == "usb" && removable && hostCardReader.MatchString(model):
			item.Kind = "sd-card"
		case bus == "usb" && removable:
			item.Kind = "usb-flash"
		case bus == "usb" && rotating:
			item.Kind = "usb-hdd"
		case bus == "usb":
			item.Kind = "usb-ssd"
		case bus == "nvme" || named("nvme"):
			item.Kind = "nvme"
		case (bus == "sata" || bus == "ata") && rotating:
			item.Kind = "sata-hdd"
		case bus == "sata" || bus == "ata":
			item.Kind = "sata-ssd"
		default:
			item.Kind = "disk"
		}
		for _, identity := range [][2]string{{"wwn", device.WWN}, {"serial", device.Serial}, {"path", facts.ports[device.Path]}} {
			if value := strings.TrimSpace(identity[1]); value != "" {
				digest := sha256.Sum256([]byte(identity[0] + ":" + value))
				item.IDSource, item.PhysicalID = identity[0], hex.EncodeToString(digest[:16])
				break
			}
		}
		item.IndependenceProven = !item.Virtual && item.PhysicalID != "" && item.Kind != "disk"
		item.Content = "none"
		other := false
		var visit func(hostBlockDevice)
		visit = func(node hostBlockDevice) {
			mounted, isMounted := facts.mounts[node.Path]
			if isMounted && (mounted.point == "/" || mounted.point == "/boot" || strings.HasPrefix(mounted.point, "/boot/") || mounted.point == "/usr" || mounted.point == "/var" || mounted.point == "/var/lib/docker") {
				item.System = true
			}
			filesystem := strings.ToLower(node.FSType)
			switch {
			case facts.swaps[node.Path] || filesystem == "swap":
				item.System, other = item.System || facts.swaps[node.Path], true
			case filesystem == "crypto_luks" || strings.HasSuffix(filesystem, "_member") || filesystem == "bcache":
				other = true
			case filesystem != "":
				volume := HostDiskVolume{UUID: node.UUID, Filesystem: filesystem, Label: node.Label, SizeBytes: hostBlockSize(node.Size), WriteAccess: "unverified"}
				if item.ReadOnly || hostBlockFlag(node.RO) || (isMounted && mounted.readOnly) {
					volume.WriteAccess = "read-only"
				} else if isMounted {
					volume.WriteAccess = "writable"
				}
				if isMounted {
					volume.MountPoint = mounted.point
					if free, ok := facts.free(mounted.point); ok {
						volume.FreeBytes = &free
					}
				}
				volume.Roles = hostFilesystemRoles(filesystem, volume.WriteAccess)
				item.Volumes = append(item.Volumes, volume)
			}
			for _, child := range node.Children {
				visit(child)
			}
		}
		visit(device)
		switch {
		case other:
			item.Content = "other"
		case len(device.Children) != 0 || device.PTType != "":
			item.Content = "partitions"
		case device.FSType != "":
			item.Content = "filesystem"
		}
		report.Disks = append(report.Disks, item)
	}
	sort.SliceStable(report.Disks, func(i, j int) bool { return report.Disks[i].System && !report.Disks[j].System })
	return report.Sanitized()
}

// hostDriveMark changes whenever a disk or card is plugged in, pulled or
// replaced. Empty means the kernel could not be asked.
func hostDriveMark() string {
	const folder = "/sys/class/block"
	entries, err := os.ReadDir(folder)
	if err != nil {
		return ""
	}
	var mark strings.Builder
	for _, entry := range entries {
		mark.WriteString(entry.Name())
		for _, attribute := range []string{"diskseq", "size", "ro"} {
			value, _ := os.ReadFile(filepath.Join(folder, entry.Name(), attribute)) // #nosec G304 -- kernel attributes of listed block devices.
			mark.WriteString(":" + strings.TrimSpace(string(value)))
		}
		mark.WriteString("\n")
	}
	return mark.String()
}

var hostDrives struct {
	sync.Mutex
	report *HostDrives
	mark   string
}

// ObserveHostDrives returns what is attached. It looks again when the last
// look is older than HostDrivesMaxAge or a disk was plugged in or pulled
// since; a probe that fails reports nothing rather than an old state.
func ObserveHostDrives(ctx context.Context) *HostDrives {
	if runtime.GOOS != "linux" {
		return nil
	}
	hostDrives.Lock()
	defer hostDrives.Unlock()
	mark := hostDriveMark()
	if mark != "" && mark == hostDrives.mark && !hostDrives.report.Stale(time.Now()) {
		return hostDrives.report
	}
	hostDrives.report, hostDrives.mark = probeHostDrives(ctx), mark
	return hostDrives.report
}

// ProbeHostDrives looks now, whatever was seen before. It runs after a
// hotplug event and before anything is offered for a change to a disk.
func ProbeHostDrives(ctx context.Context) *HostDrives {
	InvalidateHostDrives()
	return ObserveHostDrives(ctx)
}

// InvalidateHostDrives makes the next observation look again.
func InvalidateHostDrives() {
	hostDrives.Lock()
	defer hostDrives.Unlock()
	hostDrives.report, hostDrives.mark = nil, ""
}

func probeHostDrives(ctx context.Context) *HostDrives {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	observedAt := time.Now().UTC().Truncate(time.Second)
	raw, err := exec.CommandContext(ctx, "lsblk", "--json", "-b", "-o", "NAME,PATH,SIZE,TYPE,FSTYPE,PTTYPE,UUID,LABEL,MODEL,VENDOR,TRAN,SERIAL,WWN,RM,RO,ROTA").Output()
	if err != nil {
		return nil
	}
	facts := hostDriveFacts{ports: map[string]string{}, mounts: map[string]hostMount{}, swaps: map[string]bool{}}
	facts.free = func(mount string) (int64, bool) {
		usage, err := disk.UsageWithContext(ctx, mount)
		if err != nil || usage == nil {
			return 0, false
		}
		return safeInt64(usage.Free), true
	}
	partitions, err := disk.PartitionsWithContext(ctx, true)
	if err != nil {
		return nil // without the mounts the disk the server runs from is unknown
	}
	for _, partition := range partitions {
		device := partition.Device
		if resolved, err := filepath.EvalSymlinks(device); err == nil {
			device = resolved
		}
		if _, known := facts.mounts[device]; strings.HasPrefix(device, "/dev/") && !known {
			facts.mounts[device] = hostMount{point: partition.Mountpoint, readOnly: partitionReadOnly(partition.Opts)}
		}
	}
	if swaps, err := os.ReadFile("/proc/swaps"); err == nil {
		for line := range strings.Lines(string(swaps)) {
			if fields := strings.Fields(line); len(fields) != 0 && strings.HasPrefix(fields[0], "/dev/") {
				facts.swaps[fields[0]] = true
			}
		}
	}
	if entries, err := os.ReadDir("/dev/disk/by-path"); err == nil {
		for _, entry := range entries {
			if strings.Contains(entry.Name(), "-part") {
				continue
			}
			if device, err := filepath.EvalSymlinks("/dev/disk/by-path/" + entry.Name()); err == nil {
				if known, ok := facts.ports[device]; !ok || entry.Name() < known {
					facts.ports[device] = entry.Name()
				}
			}
		}
	}
	if _, err := os.Stat("/sys/hypervisor/type"); err == nil {
		facts.guest = true
	} else if info, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for line := range strings.Lines(string(info)) {
			if key, flags, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == "flags" {
				facts.guest = slices.Contains(strings.Fields(flags), "hypervisor")
				break
			}
		}
	}
	return classifyHostDrives(raw, facts, observedAt)
}
