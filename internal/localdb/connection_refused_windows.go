package localdb

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// A refused loopback dial on Windows is WSAECONNREFUSED (10061). Go's
// syscall.ECONNREFUSED is an invented value there and syscall.Errno.Is maps no
// network errors, so matching only ECONNREFUSED ends the readiness wait at
// once while the embedded server is still starting.
func connectionRefused(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED) || errors.Is(err, syscall.ECONNREFUSED)
}
