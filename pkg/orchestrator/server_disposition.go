package orchestrator

import "fmt"

// What the person was told a destroy does to the homelab's servers before
// they confirmed it. A destroy that states it is refused, before anything is
// cancelled or changed, when the control plane classifies the homelab the
// other way; a destroy without it (CLI, MCP, scripts) is admitted as before.
const (
	// ServerDispositionKept: the servers stay (the owner's own servers).
	ServerDispositionKept = "kept"
	// ServerDispositionDeleted: the server is deleted with its data at the
	// provider (a managed server).
	ServerDispositionDeleted = "deleted"
	// ReasonServerDispositionChanged refuses a destroy whose statement does
	// not match the control plane's classification.
	ReasonServerDispositionChanged = "server_disposition_changed"
)

// ServerDispositionRefusal names what the destroy really does to the servers.
type ServerDispositionRefusal struct {
	Stated, Actual string
}

func (e *ServerDispositionRefusal) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s: the person was told the servers are %s, but this homelab's servers are %s", ReasonServerDispositionChanged, e.Stated, e.Actual)
}

// checkServerDisposition compares the stated disposition with the destroy's
// managed-runtime classification (managedRuntimeDecommissionRequired).
func checkServerDisposition(stated string, managed bool) error {
	if stated == "" {
		return nil
	}
	actual := ServerDispositionKept
	if managed {
		actual = ServerDispositionDeleted
	}
	if stated != actual {
		return &ServerDispositionRefusal{Stated: stated, Actual: actual}
	}
	return nil
}
