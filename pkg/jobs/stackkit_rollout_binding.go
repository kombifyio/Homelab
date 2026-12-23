package jobs

import (
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/nodehome"
)

// StackKitRolloutBindingResultField is the deploy-result and stack-config key
// that records the folder, the StackSpec and the kit of the home on the node.
const StackKitRolloutBindingResultField = controlplane.StackKitRolloutBindingKey

// defaultStackKitSpecPath is the StackKits CLI's own default StackSpec path. It
// is only the fallback for a stack no managed rollout has bound yet.
const defaultStackKitSpecPath = "stack-spec.yaml"

// StackKitRolloutBinding names the home a stack has on its node: the folder it
// lives in, the kit it runs and the StackSpec generate, plan and apply read. A
// managed rollout records it for a home Homelab installed itself; the owner's
// confirmation records it for a home they installed with the public StackKits
// installer. Every later typed operation must address that same folder and
// document; the CLI default stack-spec.yaml is only the pre-bind intent when an
// address bind ran, and absent otherwise.
type StackKitRolloutBinding struct {
	// WorkingDirectory is the folder on the node. Empty only for a stack that
	// has no home yet.
	WorkingDirectory string
	// InstanceID is the identity of a home outside Homelab's own folder. Every
	// command into such a folder carries it, so a folder that holds another
	// home by now is refused by the node.
	InstanceID string
	StackKit   string
	// SpecPath is the StackSpec Apply used: the bound spec when ADDRESS_BIND
	// ran, the init spec otherwise.
	SpecPath string
	// InitSpecPath and BoundSpecPath record the two documents when an address
	// bind split them.
	InitSpecPath  string
	BoundSpecPath string
}

// stackKitRolloutBindingFor derives the binding from the request the rollout
// dispatched, mirroring how the apply sequence swaps in the bound spec.
func stackKitRolloutBindingFor(request StackKitLifecycleRequest) StackKitRolloutBinding {
	binding := StackKitRolloutBinding{
		WorkingDirectory: firstNonEmpty(request.WorkingDirectory, defaultStackKitNodeWorkspace),
		StackKit:         strings.TrimSpace(request.StackKit),
		SpecPath:         strings.TrimSpace(request.SpecPath),
	}
	if binding.OutsideDefaultFolder() {
		binding.InstanceID = strings.TrimSpace(request.StackKitInstanceID)
	}
	if bound := strings.TrimSpace(request.BoundSpecPath); bound != "" {
		binding.InitSpecPath = binding.SpecPath
		binding.BoundSpecPath = bound
		binding.SpecPath = bound
	}
	return binding
}

// Map is the persisted wire form.
func (b StackKitRolloutBinding) Map() map[string]interface{} {
	out := map[string]interface{}{"stackkit": b.StackKit, "spec_path": b.SpecPath, "working_directory": b.WorkingDirectory}
	if b.InstanceID != "" {
		out[controlplane.StackKitRolloutBindingInstanceKey] = b.InstanceID
	}
	if b.BoundSpecPath != "" {
		out["init_spec_path"] = b.InitSpecPath
		out["bound_spec_path"] = b.BoundSpecPath
	}
	return out
}

// OutsideDefaultFolder reports that the home does not live in the folder
// Homelab installs into.
func (b StackKitRolloutBinding) OutsideDefaultFolder() bool {
	return b.WorkingDirectory != "" && b.WorkingDirectory != defaultStackKitNodeWorkspace
}

// DecodeStackKitRolloutBinding reads a persisted binding. A value without a
// spec path is not a binding, and neither is one that names something else than
// a folder. A binding a rollout recorded without its folder is a home Homelab
// installed, which is always in Homelab's own folder.
func DecodeStackKitRolloutBinding(value interface{}) (StackKitRolloutBinding, bool) {
	raw, ok := value.(map[string]interface{})
	if !ok {
		return StackKitRolloutBinding{}, false
	}
	binding := StackKitRolloutBinding{
		WorkingDirectory: firstNonEmpty(stringFromInterface(raw["working_directory"]), defaultStackKitNodeWorkspace),
		InstanceID:       strings.TrimSpace(stringFromInterface(raw[controlplane.StackKitRolloutBindingInstanceKey])),
		StackKit:         strings.TrimSpace(stringFromInterface(raw["stackkit"])),
		SpecPath:         strings.TrimSpace(stringFromInterface(raw["spec_path"])),
		InitSpecPath:     strings.TrimSpace(stringFromInterface(raw["init_spec_path"])),
		BoundSpecPath:    strings.TrimSpace(stringFromInterface(raw["bound_spec_path"])),
	}
	if binding.SpecPath == "" || !nodehome.ValidWorkspace(binding.WorkingDirectory) {
		return StackKitRolloutBinding{}, false
	}
	return binding, true
}

// ApplyStackKitRolloutDefaults fills what an operator request omitted from
// the stack's recorded home: the kit whose local execution binding the node
// owns and the StackSpec that was applied. Explicit request values win. The
// folder is never a choice of the request: a recorded home stays where it is,
// and only a stack without one uses the folder Homelab installs into. A stack
// with no recorded home keeps the CLI default spec path. Requests that skip
// NormalizeStackKitLifecycleRequest (the native use-case inspection and its
// candidates) get their workspace only here (uoe2: an empty one failed every
// inspection with "StackKit working_directory is required").
func ApplyStackKitRolloutDefaults(request StackKitLifecycleRequest, binding StackKitRolloutBinding, fallbackKit string) StackKitLifecycleRequest {
	if folder := firstNonEmpty(binding.WorkingDirectory, request.WorkingDirectory, defaultStackKitNodeWorkspace); folder != request.WorkingDirectory {
		request.WorkingDirectory = folder
	}
	if strings.TrimSpace(request.StackKit) == "" {
		request.StackKit = firstNonEmpty(binding.StackKit, NormalizeStackKitRef(fallbackKit))
	}
	if strings.TrimSpace(request.SpecPath) == "" {
		request.SpecPath = binding.SpecPath
	}
	if strings.TrimSpace(request.SpecPath) == "" {
		request.SpecPath = defaultStackKitSpecPath
	}
	return request
}

// NormalizeStackKitRef maps the catalog-ref spellings a stack record carries
// onto the kit slugs that have a local execution binding. Anything else is
// returned trimmed and fails closed at dispatch.
func NormalizeStackKitRef(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return ""
	case "basement", "basementkit", "basement-kit":
		return "basement-kit"
	case "cloud", "cloudkit", "kombify-cloud-kit", "cloud-kit":
		return "cloud-kit"
	case "modern", "modern-kit", "homelab-advanced", "modern-homelab":
		return "modern-homelab"
	default:
		return strings.TrimSpace(value)
	}
}
