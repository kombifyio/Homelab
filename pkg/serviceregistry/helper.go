package serviceregistry

import "regexp"

// HelperContainerPattern names the containers StackKits starts for one copy of
// a backup and removes afterwards (internal/hostdrive kopia.go: prefix, process
// and run number). It is read by Go and by PostgreSQL.
const HelperContainerPattern = `^stackkit-backup-copy-[0-9]+-[0-9]+$`

var helperContainer = regexp.MustCompile(HelperContainerPattern)

// IsHelperContainer reports whether a container is such a helper. It lives for
// one copy under a name of its own, so it is never a service of the host.
func IsHelperContainer(name string) bool {
	return helperContainer.MatchString(name)
}
