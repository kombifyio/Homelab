package controlplane

import "strings"

// StackKitRolloutBindingKey is the stack-config key that records the home a
// stack has on its server: its folder, StackSpec, kit and, for a home outside
// Homelab's own folder, its identity.
const StackKitRolloutBindingKey = "stackkit_rollout_binding"

// StackKitRolloutBindingInstanceKey is the identity inside that record.
const StackKitRolloutBindingInstanceKey = "instance_id"

// boundStackKitInstanceID is the identity of a stack's home. The column is
// unique inside one homelab, and every default installation of the public
// StackKits installer carries the same identity. The second such home of an
// owner therefore keeps its identity in its binding only.
func boundStackKitInstanceID(column string, config map[string]any) string {
	if column != "" {
		return column
	}
	binding, _ := config[StackKitRolloutBindingKey].(map[string]any)
	bound, _ := binding[StackKitRolloutBindingInstanceKey].(string)
	return strings.TrimSpace(bound)
}
