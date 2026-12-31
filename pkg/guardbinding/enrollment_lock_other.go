//go:build !unix

package guardbinding

import "os"

// lockEnrollment has nothing to exclude here: the privileged executor and the
// enrollment gate run on Linux only.
func lockEnrollment(*os.Root) (func(), error) { return func() {}, nil }
