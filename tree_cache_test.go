package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestTreeCacheKeyStable verifies the cache key is deterministic for the same
// dictionary and changes for a different one (case included).
func TestTreeCacheKeyStable(t *testing.T) {
	a := map[string]struct{}{"hello": {}, "world": {}, "ONE": {}}
	b := map[string]struct{}{"hello": {}, "world": {}, "one": {}}
	if key := treeCacheKey(a); key != treeCacheKey(a) {
		t.Errorf("key not stable: %s vs %s", key, treeCacheKey(a))
	}
	if treeCacheKey(a) == treeCacheKey(b) {
		t.Error("different dictionaries should produce different keys")
	}
}

// TestBKTreeCacheRoundTrip verifies a persisted tree decodes into one that
// produces identical suggestions, and that garbage files are ignored.
func TestBKTreeCacheRoundTrip(t *testing.T) {
	dict := map[string]struct{}{
		"world": {}, "whorl": {}, "wald": {}, "word": {}, "hello": {}, "worn": {},
	}
	orig := NewBKTree(dict)

	path := filepath.Join(t.TempDir(), "bktree.gob")
	if err := writeBKTreeCacheAt(path, orig); err != nil {
		t.Fatalf("write: %v", err)
	}
	back, err := readBKTreeCacheAt(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	for _, w := range []string{"worl", "wrold", "helo", "xyz"} {
		got := rankSuggestions(back.Search(w, levenshteinThreshold), w)
		want := rankSuggestions(orig.Search(w, levenshteinThreshold), w)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("word %q: decoded=%v original=%v", w, got, want)
		}
	}

	// A corrupt cache file must be treated as a miss, not a panic.
	bad := filepath.Join(t.TempDir(), "bad.gob")
	if err := os.WriteFile(bad, []byte("not a gob stream"), 0644); err != nil {
		t.Fatalf("write bad: %v", err)
	}
	if _, err := readBKTreeCacheAt(bad); err == nil {
		t.Error("expected error decoding corrupt cache file")
	}
}

// TestBKTreeCacheNodeLimit verifies decode counts total nodes, not just
// input bytes: with the budget lowered below the tree's node count, a
// small (few hundred bytes) cache is rejected.
func TestBKTreeCacheNodeLimit(t *testing.T) {
	dict := map[string]struct{}{
		"world": {}, "whorl": {}, "wald": {}, "word": {}, "hello": {}, "worn": {},
	}
	orig := NewBKTree(dict)
	path := filepath.Join(t.TempDir(), "bktree.gob")
	if err := writeBKTreeCacheAt(path, orig); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Sanity: the full budget decodes it.
	if _, err := readBKTreeCacheAt(path); err != nil {
		t.Fatalf("read with full budget: %v", err)
	}

	oldLimit := maxTreeCacheNodes
	maxTreeCacheNodes = 2
	defer func() { maxTreeCacheNodes = oldLimit }()
	if _, err := readBKTreeCacheAt(path); err == nil {
		t.Error("expected decode to fail with a 2-node budget, got nil error")
	} else if !errors.Is(err, ErrImplausibleTreeCacheStructure) {
		t.Errorf("expected ErrImplausibleTreeCacheStructure, got %v", err)
	}
}
