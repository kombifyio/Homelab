package notifications

import "strings"

// The four lines of a finished StackKit lifecycle job. The English fallbacks
// equal the kombify-Cloud catalog entries of the same ids
// (services/notifications/internal/messagecatalog/catalogs/homelab.*.json).
var (
	stackKitInstalled = noticeText{"homelab.stackkit.install.completed", "Homelab was installed",
		"{name} was installed successfully."}
	stackKitInstallFailed = noticeText{"homelab.stackkit.install.failed", "Homelab: installation failed",
		"{name} could not be installed."}
	stackKitUpdated = noticeText{"homelab.stackkit.update.completed", "Homelab was updated",
		"{name} was updated successfully."}
	stackKitUpdateFailed = noticeText{"homelab.stackkit.update.failed", "Homelab: update failed",
		"{name} could not be updated."}
)

// StackKitLifecycleNotice returns the fallback text and catalog reference of
// one finished StackKit lifecycle job. name is the home as its owner reads it.
func StackKitLifecycleNotice(name, operation, state string) (subject, body string, message map[string]any) {
	text := stackKitUpdateFailed
	switch {
	case operation == "install" && state == "completed":
		text = stackKitInstalled
	case operation == "install":
		text = stackKitInstallFailed
	case state == "completed":
		text = stackKitUpdated
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Homelab"
	}
	return text.render(map[string]string{"name": name})
}
