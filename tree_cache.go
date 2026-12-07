package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// treeCacheVersion is bumped whenever the serialized format or BK-tree
// structure changes, so a stale on-disk tree is never loaded.
const treeCacheVersion = 2

// maxTreeCacheBytes caps the on-disk BK-tree cache size. The cache file is
// keyed by dictionary hash and written by this tool, but it lives in the
// user's cache dir where another local process could corrupt or replace it; a
// hostile gob length field must not force a huge allocation during decode.
const maxTreeCacheBytes = 32 << 20 // 32 MiB

// maxTreeCacheNodes caps the total nodes decoded from a cache file. A gob
// length field can make a tiny input expand into many nodes, so the byte
// cap above cannot bound allocation alone; BKNode.GobDecode counts every
// node against this budget. A var (not const) so tests can lower it.
// Concurrent decodes share one budget, which is conservative but safe.
var maxTreeCacheNodes = 1_000_000

var (
	bkDecodeMu    sync.Mutex
	bkDecodeCount int
)

// resetBKDecodeCount zeroes the node budget before a decode. It must be
// called under bkDecodeMu by readBKTreeCacheAt before gob runs.
func resetBKDecodeCount() {
	bkDecodeMu.Lock()
	bkDecodeCount = 0
	bkDecodeMu.Unlock()
}

// treeCacheKey derives a stable identity from the dictionary's exact contents,
// so a persisted tree is reused only for identical dictionaries. Words are
// sorted and length-framed so different sets can't collide.
func treeCacheKey(dict map[string]struct{}) string {
	words := make([]string, 0, len(dict))
	for w := range dict {
		words = append(words, w)
	}
	sort.Strings(words)
	h := sha256.New()
	var verBuf [4]byte
	binary.BigEndian.PutUint32(verBuf[:], uint32(treeCacheVersion))
	h.Write(verBuf[:])
	var lenBuf [4]byte
	for _, w := range words {
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(w)))
		h.Write(lenBuf[:])
		h.Write([]byte(w))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// treeCachePath returns the cache file path for a dictionary, or "" when no
// user cache directory can be determined or created.
func treeCachePath(dict map[string]struct{}) string {
	base, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(base, "spellchecker")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return ""
	}
	return filepath.Join(dir, fmt.Sprintf("bktree-v%d-%s.gob", treeCacheVersion, treeCacheKey(dict)))
}

// readBKTreeCacheAt decodes a persisted tree from path.
func readBKTreeCacheAt(path string) (*BKTree, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("could not open cache %s: %w", path, err)
	}
	defer f.Close()
	var tree BKTree
	resetBKDecodeCount()
	if err := gob.NewDecoder(io.LimitReader(f, maxTreeCacheBytes+1)).Decode(&tree); err != nil {
		return nil, fmt.Errorf("decoding cache %s: %w", path, err)
	}
	return &tree, nil
}

// writeBKTreeCacheAt encodes tree to path via a temp file + rename so a crash
// never leaves a partial cache file. The cache is private to the user, so the
// temp file's 0600 default needs no mode preservation.
func writeBKTreeCacheAt(path string, tree *BKTree) error {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(tree); err != nil {
		return fmt.Errorf("encoding BK-tree for %s: %w", path, err)
	}
	return writeFileAtomic(path, buf.String(), false)
}

// loadBKTreeCache returns the persisted tree for dict, or nil if none exists
// (or is invalid).
func loadBKTreeCache(dict map[string]struct{}) *BKTree {
	path := treeCachePath(dict)
	if path == "" {
		return nil
	}
	tree, err := readBKTreeCacheAt(path)
	if err != nil {
		return nil
	}
	return tree
}

// storeBKTreeCache writes the tree for dict, best-effort: a failure here (no
// cache dir, no permission, disk full) just means the next run rebuilds.
func storeBKTreeCache(dict map[string]struct{}, tree *BKTree) {
	path := treeCachePath(dict)
	if path == "" {
		return
	}
	_ = writeBKTreeCacheAt(path, tree)
}
