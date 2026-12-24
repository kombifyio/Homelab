package guardrelease

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"time"
)

const (
	treeMemorySchema = "homelab.guard-tree-memory/v1"
	// treeMemoryMaxAge makes a pass read every file again once a day, so damage
	// on the disk that leaves no trace in the file system is found too.
	treeMemoryMaxAge = 24 * time.Hour
	// A file that changed this shortly before it was read may change again
	// within the same time stamp: its digest is not kept.
	treeMemorySettled = 5 * time.Second
)

// TreeMemory keeps the content digests of an installed tree, each with the
// identity of the file it was read from. The caller stores it where only root
// writes.
type TreeMemory struct {
	Schema string                    `json:"schema"`
	Root   string                    `json:"root"`
	Since  time.Time                 `json:"since"`
	Files  map[string]RememberedFile `json:"files"`
}

// RememberedFile is one content digest and the file it belongs to.
type RememberedFile struct {
	FileIdentity
	SHA256 string `json:"sha256"`
}

// FileIdentity tells whether a file is still the one that was read. The kernel
// sets the change time at every write; a program cannot put an old one back.
type FileIdentity struct {
	Device   uint64 `json:"device"`
	Inode    uint64 `json:"inode"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified_ns"`
	Changed  int64  `json:"changed_ns"`
}

// MeasureRememberedTree is MeasureInstalledTree for an answer that only
// announces what a later full measurement decides: it reads a file only when it
// is not the one memory knows. It returns what to remember, nil when that is
// unchanged, also when ctx ends the pass, so that a slow server finishes over
// several passes instead of starting over each time.
func MeasureRememberedTree(ctx context.Context, root string, memory TreeMemory) (RuntimeTree, *TreeMemory, error) {
	started := time.Now()
	age := started.Sub(memory.Since)
	if memory.Schema != treeMemorySchema || memory.Root != root || age < 0 || age >= treeMemoryMaxAge {
		memory = TreeMemory{Schema: treeMemorySchema, Root: root, Since: started.UTC()}
	}
	next, learned := make(map[string]RememberedFile, len(memory.Files)), false
	tree, err := measureInstalledTree(ctx, root, func(ctx context.Context, rel, path string, info fs.FileInfo) (string, int64, error) {
		identity, identified := identifyFile(info)
		if known, ok := memory.Files[rel]; ok && identified && known.FileIdentity == identity && digestPattern.MatchString(known.SHA256) {
			next[rel] = known
			return known.SHA256, info.Size(), nil
		}
		sum, size, err := hashRegular(ctx, path, info)
		if err != nil || !identified || started.Sub(time.Unix(0, identity.Changed)) < treeMemorySettled {
			return sum, size, err
		}
		if after, err := os.Lstat(path); err == nil {
			if read, ok := identifyFile(after); ok && read == identity {
				next[rel], learned = RememberedFile{FileIdentity: identity, SHA256: sum}, true
			}
		}
		return sum, size, nil
	})
	if err != nil {
		// Files this pass did not reach stay known; the next one compares them.
		merged := maps.Clone(memory.Files)
		if merged == nil {
			merged = next
		} else {
			maps.Copy(merged, next)
		}
		next = merged
	}
	if !learned && len(next) == len(memory.Files) {
		return tree, nil, err
	}
	memory.Files = next
	return tree, &memory, err
}
