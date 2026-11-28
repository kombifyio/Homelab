//go:build !linux

package stackkitrelease

func MigrateInstalledPublicPin(string) error {
	return ErrPreRenamePublicPin
}
