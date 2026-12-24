package guardrelease

import (
	"io/fs"
	"syscall"
)

func identifyFile(info fs.FileInfo) (FileIdentity, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return FileIdentity{}, false
	}
	return FileIdentity{
		Device: uint64(stat.Dev), Inode: uint64(stat.Ino), Size: info.Size(), //nolint:unconvert // the widths differ between architectures.
		Modified: info.ModTime().UnixNano(), Changed: stat.Ctim.Nano(),
	}, true
}
