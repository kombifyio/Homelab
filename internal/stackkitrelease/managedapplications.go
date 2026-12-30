package stackkitrelease

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
	"sync"
)

// ManagedApplication is one application's placement fact from the pinned
// StackKits release: whether kombify may run it as an isolated customer
// instance on its own infrastructure, and with which image, port, data path and
// memory. It is the only definition of the admitted managed applications.
// Homelab adds no application, image or limit of its own.
type ManagedApplication struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Fit repeats the module's placementSupport.managed_app_fit.
	Fit bool `json:"fit"`
	// Reason and Prerequisite state why an application is not admitted.
	Reason       string `json:"reason,omitempty"`
	Prerequisite string `json:"prerequisite,omitempty"`
	MemoryMB     int    `json:"memory_mb,omitempty"`
	StorageClass string `json:"storage_class,omitempty"`
	// Runtime is set when the release describes the application as one
	// container with at most one persistent volume and setup steps Homelab
	// implements. A fit application of another shape stays unavailable.
	Runtime *ManagedApplicationRuntime `json:"runtime,omitempty"`
}

// ManagedApplicationRuntime is the released single-container profile.
type ManagedApplicationRuntime struct {
	Version    string `json:"version"`
	Image      string `json:"image"`
	Port       int    `json:"port"`
	HealthPath string `json:"health_path"`
	DataPath   string `json:"data_path,omitempty"`
	// Egress is false for an application that opens no connection of its own.
	Egress            bool              `json:"egress,omitempty"`
	Environment       map[string]string `json:"environment,omitempty"`
	OriginEnvironment []string          `json:"origin_environment,omitempty"`
	SecretEnvironment []string          `json:"secret_environment,omitempty"`
	SetupActions      []string          `json:"setup_actions,omitempty"`
}

const (
	ManagedStorageIsolatedVolume = "isolated-volume"
	ManagedStorageObject         = "object-storage"

	managedApplicationsPath = "modules"
)

var (
	managedApplicationID    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)
	managedApplicationImage = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+(:[0-9]+)?/[a-z0-9][a-z0-9._/-]*@sha256:[0-9a-f]{64}$`)
	managedEnvironmentName  = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
)

// managedSetupActions is the closed list of first-setup steps Homelab knows. An
// application that needs another one has no runtime profile here, and a placement
// that does not implement a listed step must refuse the application, so none is
// ever offered half set up.
var managedSetupActions = map[string]bool{"vault-owner-invite": true}

// ManagedSetupImplemented reports whether every released setup step exists here.
func ManagedSetupImplemented(actions []string) bool {
	for _, action := range actions {
		if !managedSetupActions[action] {
			return false
		}
	}
	return true
}

// Operable reports whether a placement may start this application at all.
func (app ManagedApplication) Operable() bool { return app.Fit && app.Runtime != nil }

// Validate refuses an incomplete or contradictory released fact.
func (app ManagedApplication) Validate() error {
	refuse := func(what string) error {
		return fmt.Errorf("managed application %q has an invalid %s", app.ID, what)
	}
	switch {
	case !managedApplicationID.MatchString(app.ID):
		return refuse("identity")
	case !managedText(app.Name, 128) || app.Name == "":
		return refuse("name")
	case !managedText(app.Reason, 1024) || !managedText(app.Prerequisite, 128):
		return refuse("reason")
	case !app.Fit:
		if app.Runtime != nil {
			return refuse("runtime for an application that is not admitted")
		}
		return nil
	case app.MemoryMB < 128 || app.MemoryMB > 512:
		return refuse("memory limit")
	case app.StorageClass != ManagedStorageIsolatedVolume && app.StorageClass != ManagedStorageObject:
		return refuse("storage class")
	case app.Runtime == nil:
		return nil
	}
	runtime := app.Runtime
	switch {
	case !managedApplicationImage.MatchString(runtime.Image):
		return refuse("image")
	case !managedText(runtime.Version, 128) || runtime.Version == "":
		return refuse("version")
	case runtime.Port < 1 || runtime.Port > 65535:
		return refuse("port")
	case !managedPath(runtime.HealthPath):
		return refuse("health path")
	case (runtime.DataPath != "") != (app.StorageClass == ManagedStorageIsolatedVolume):
		return refuse("data path for its storage class")
	case !ManagedSetupImplemented(runtime.SetupActions) || (len(runtime.SetupActions) > 0 && len(runtime.SecretEnvironment) == 0):
		return refuse("setup step")
	case runtime.DataPath != "" && (!managedPath(runtime.DataPath) || runtime.DataPath == "/"):
		return refuse("data path")
	}
	seen := map[string]bool{}
	names := append(append([]string{}, runtime.OriginEnvironment...), runtime.SecretEnvironment...)
	for name, value := range runtime.Environment {
		if !managedText(value, 1024) {
			return refuse("environment value")
		}
		names = append(names, name)
	}
	for _, name := range names {
		if !managedEnvironmentName.MatchString(name) || seen[name] {
			return refuse("environment name")
		}
		seen[name] = true
	}
	return nil
}

func managedText(value string, limit int) bool {
	return len(value) <= limit && !strings.ContainsAny(value, "\x00\r\n")
}

func managedPath(value string) bool {
	return strings.HasPrefix(value, "/") && path.Clean(value) == value && managedText(value, 256) && !strings.ContainsAny(value, ":, ?#%\\")
}

// PinnedManagedApplications returns the applications of the pinned release that
// state a managed placement, admitted or not.
func PinnedManagedApplications() ([]ManagedApplication, error) {
	return pinnedManagedApplications()
}

var pinnedManagedApplications = sync.OnceValues(func() ([]ManagedApplication, error) {
	return DecodeManagedApplications(pinnedKitMetadataJSON)
})

// OperableManagedApplications returns the applications a placement may run, by ID.
func OperableManagedApplications() (map[string]ManagedApplication, error) {
	applications, err := PinnedManagedApplications()
	if err != nil {
		return nil, err
	}
	operable := map[string]ManagedApplication{}
	for _, app := range applications {
		if app.Operable() {
			operable[app.ID] = app
		}
	}
	return operable, nil
}

// DecodeManagedApplications reads the generated, checksum-bound projection.
func DecodeManagedApplications(data []byte) ([]ManagedApplication, error) {
	document, err := decodePinnedMetadata(data)
	if err != nil {
		return nil, err
	}
	section := document.ManagedApplications
	if section == nil || section.Path != managedApplicationsPath {
		return nil, fmt.Errorf("pinned kit metadata states no managed applications")
	}
	digest := sha256.Sum256([]byte(section.JSON))
	if hex.EncodeToString(digest[:]) != section.SHA256 {
		return nil, fmt.Errorf("managed application digest mismatch")
	}
	var applications []ManagedApplication
	if err := json.Unmarshal([]byte(section.JSON), &applications); err != nil {
		return nil, fmt.Errorf("decode managed applications: %w", err)
	}
	seen := map[string]bool{}
	for _, app := range applications {
		if err := app.Validate(); err != nil {
			return nil, err
		}
		if seen[app.ID] {
			return nil, fmt.Errorf("managed application %q is declared twice", app.ID)
		}
		seen[app.ID] = true
	}
	return applications, nil
}
