package core

// WorkerRequirements defines minimum worker specifications.
type WorkerRequirements struct {
	// Minimum number of cloud-hosted servers (Hetzner, etc.)
	MinCloudServers int `json:"minCloudServers"`

	// Minimum number of local/on-prem servers
	MinLocalServers int `json:"minLocalServers"`

	// Minimum total RAM in MB across all workers
	MinRAM int `json:"minRAM"`

	// Minimum total CPU cores across all workers
	MinCPU int `json:"minCPU"`

	// Special requirements as human-readable hints
	SpecialRequirements []string `json:"specialRequirements,omitempty"`
}

// =============================================================================
// Phase 2: Worker Registration & Matching
// =============================================================================

// Worker represents a registered node with capabilities.
// Used by Phase 2 (Unify) for service-to-worker matching.
type Worker struct {
	// Unique identifier (agent ID or node name)
	ID string `json:"id"`

	// Display name
	Name string `json:"name"`

	// Node type: "main", "worker", "storage"
	Type string `json:"type"`

	// Provider: "local", "hetzner", "aws", etc.
	Provider string `json:"provider"`

	// Connection status: "online", "offline", "unknown"
	Status string `json:"status"`

	// Hardware capabilities
	Capabilities WorkerCapabilities `json:"capabilities"`

	// Current resource usage (for load balancing)
	Usage WorkerUsage `json:"usage"`

	// Tags for affinity rules
	Tags map[string]string `json:"tags,omitempty"`

	// ServerID is the canonical runtime-inventory server this worker reports
	// for; StackID is the kit deployment that server belongs to, if any.
	ServerID string `json:"serverId,omitempty"`
	StackID  string `json:"stackId,omitempty"`

	// EnvironmentClass is the hosting class ("local", "cloud" or "unknown")
	// of the canonical server, set only from the server record Homelab wrote
	// at enrollment (owner-declared pairing, managed lease). It is never read
	// from a request or from free-form worker tags.
	EnvironmentClass string `json:"-"`
	// PublicAddressReady reports that the canonical server's runtime record
	// carries a globally routable public IPv4 another node can dial: the
	// fact the servers API serves as public_address_ready.
	PublicAddressReady bool `json:"-"`

	// Availability is observed availability evidence; nil when none exists.
	Availability *WorkerAvailability `json:"availability,omitempty"`

	// UsageObserved reports that CPU, RAM and Disk of Usage were all measured,
	// so a zero is an idle axis. Without it Usage holds at most the axes that
	// were read, and a zero is unknown, never "idle".
	UsageObserved bool `json:"usageObserved,omitempty"`

	// ObservedOS is the operating system the Guard read on the host; nil when
	// it reported none. Capabilities.OS is a display label and no evidence.
	// Like EnvironmentClass it is never read from a request.
	ObservedOS *ObservedOS `json:"-"`
}

// ObservedOS is a complete operating system observation.
type ObservedOS struct {
	Family       string
	Distribution string
	Version      string
}

// WorkerAvailability is a node availability fact with its provenance. It is
// observed from the server transition history and may be confirmed by the
// user; it is never inferred from chassis or battery alone.
type WorkerAvailability struct {
	// Class: "always-on", "part-time" or "unknown".
	Class string `json:"class"`
	// Source: "server-transitions", "user-confirmed" or "none".
	Source string `json:"source"`
	// UptimeRatio over the observed part of the window; nil when unobserved.
	UptimeRatio *float64 `json:"uptimeRatio,omitempty"`
	// ObservedSeconds is the time with an availability signal in the window.
	ObservedSeconds int64 `json:"observedSeconds,omitempty"`
	// WindowDays is the evaluation window length.
	WindowDays int `json:"windowDays,omitempty"`
	// Confirmed is true when the owner confirmed the class.
	Confirmed bool `json:"confirmed,omitempty"`
}

// HardwareFact carries a hardware class with the provenance it came from,
// for example a Guard probe reading or an estimate.
type HardwareFact struct {
	Class  string `json:"class"`
	Source string `json:"source"`
}

// WorkerCapabilities defines hardware and software capabilities.
type WorkerCapabilities struct {
	// Total CPU cores
	CPU int `json:"cpu"`

	// Total RAM in MB
	RAM int `json:"ram"`

	// Disk space in GB. This is the root filesystem, where the operating system lives.
	Disk int `json:"disk"`

	// Volumes are mounted filesystems other than the root disk.
	Volumes []StorageVolume `json:"volumes,omitempty"`

	// StorageCapacity is the observed filesystem and free GiB of the data root.
	StorageCapacity *StorageCapacityFact `json:"storage_capacity,omitempty"`

	// GPU info if available
	GPU *GPUInfo `json:"gpu,omitempty"`

	// Architecture: "amd64", "arm64"
	Arch string `json:"arch"`

	// OS: "linux", "darwin"
	OS string `json:"os"`

	// Docker version if installed
	DockerVersion string `json:"dockerVersion,omitempty"`

	// Special hardware flags
	HasNVMe                     bool `json:"hasNVMe,omitempty"`
	HasHWTranscode              bool `json:"hasHWTranscode,omitempty"`
	AMD64MicroarchitectureLevel int  `json:"amd64MicroarchitectureLevel,omitempty"`

	// Media is the integrated or discrete GPU media capability, for example
	// class "hardware-transcode" from a Guard probe; nil when unobserved.
	Media *HardwareFact `json:"media,omitempty"`
	// DiskClass is the class of the system disk ("nvme", "ssd", "hdd").
	DiskClass *HardwareFact `json:"diskClass,omitempty"`
	// PowerClass is an estimated power class ("low", "medium", "high").
	PowerClass *HardwareFact `json:"powerClass,omitempty"`
}

// GPUInfo contains GPU details for AI workloads.
type GPUInfo struct {
	// Vendor: "nvidia", "amd", "intel"
	Vendor string `json:"vendor"`

	// Model name
	Model string `json:"model"`

	// VRAM in MB
	VRAM int `json:"vram"`

	// Compute capability for CUDA
	ComputeCapability string `json:"computeCapability,omitempty"`
	DriverMajor       int    `json:"driverMajor,omitempty"`
}

// WorkerUsage tracks current resource allocation.
type WorkerUsage struct {
	// Allocated CPU cores
	CPU int `json:"cpu"`

	// Allocated RAM in MB
	RAM int `json:"ram"`

	// Allocated disk in GB
	Disk int `json:"disk"`

	// Number of services currently assigned
	ServiceCount int `json:"serviceCount"`
}

// ServicePlacement is the result of matching a service to a worker.
type ServicePlacement struct {
	// Service being placed
	Service ServiceSpec `json:"service"`

	// Target worker ID
	WorkerID string `json:"workerId"`

	// Worker name for display
	WorkerName string `json:"workerName"`

	// Placement score (higher = better match)
	Score int `json:"score"`

	// Warnings if placement is suboptimal
	Warnings []string `json:"warnings,omitempty"`
}
