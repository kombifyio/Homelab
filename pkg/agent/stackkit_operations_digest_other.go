//go:build !unix

package agent

import "os"

func requireRootOwnedOperationsExecutable(os.FileInfo) error { return nil }
