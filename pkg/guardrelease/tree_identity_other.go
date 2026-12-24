//go:build !linux

package guardrelease

import "io/fs"

// identifyFile knows no file outside Linux, where the Guard runs: every pass
// reads every file.
func identifyFile(fs.FileInfo) (FileIdentity, bool) { return FileIdentity{}, false }
