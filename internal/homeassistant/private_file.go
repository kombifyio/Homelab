package homeassistant

import (
	"errors"
	"io"
	"os"
)

var errPrivateFile = errors.New("private regular file required")

// readPrivateFile reads a file only this server's user can access. A link is
// refused, and type, permissions and size are those of the opened file, so a
// file exchanged meanwhile is never read.
func readPrivateFile(path string, limit int64) ([]byte, error) {
	named, err := os.Lstat(path)
	if err != nil || !named.Mode().IsRegular() {
		return nil, errPrivateFile
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errPrivateFile
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(named, opened) || !opened.Mode().IsRegular() || opened.Mode().Perm()&0077 != 0 {
		return nil, errPrivateFile
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errPrivateFile
	}
	return raw, nil
}
