package test

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"path/filepath"
)

// shardFilter selects whole test files using the one-based index and count
// checked by validateShard.
func shardFilter(root string, index, count int) func(string) (bool, error) {
	root = filepath.Clean(root)
	return func(path string) (bool, error) {
		if count < 1 || index < 1 || index > count {
			return false, fmt.Errorf("invalid shard %d of %d", index, count)
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return false, fmt.Errorf("determine shard for %q: %w", path, err)
		}

		// Hash only the slash-separated relative path so checkout locations,
		// directory order and other files cannot affect this assignment.
		digest := sha256.Sum256([]byte(filepath.ToSlash(relative)))
		owner := 1 + binary.BigEndian.Uint64(digest[:8])%uint64(count)
		return owner == uint64(index), nil
	}
}
