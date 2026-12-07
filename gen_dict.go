//go:build ignore

// Command gen_dict regenerates the embedded dictionary word list from
// dictionary.csv. It extracts the first column (the word), lowercases and
// de-duplicates it, sorts it, and writes a zstd-compressed, newline-delimited
// word list to dictionary.txt.zst.
//
// Run it whenever dictionary.csv changes:
//
//	go run gen_dict.go
package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "gen_dict:", err)
		os.Exit(1)
	}
}

func run() error {
	in, err := os.Open("dictionary.csv")
	if err != nil {
		return fmt.Errorf("opening dictionary.csv: %w", err)
	}
	defer in.Close()

	r := csv.NewReader(in)
	r.FieldsPerRecord = -1 // tolerate ragged rows

	// Skip header.
	if _, err := r.Read(); err != nil {
		return fmt.Errorf("reading header: %w", err)
	}

	seen := make(map[string]struct{})
	for {
		record, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading record: %w", err)
		}
		if len(record) == 0 {
			continue
		}
		word := strings.ToLower(record[0])
		if word == "" {
			continue
		}
		seen[word] = struct{}{}
	}

	words := make([]string, 0, len(seen))
	for w := range seen {
		words = append(words, w)
	}
	sort.Strings(words)

	// Write to a temp file in the same directory and rename it over the
	// target, so a crash or write error mid-stream never leaves a partial
	// dictionary.txt.zst behind. (gen_dict.go is a standalone //go:build
	// ignore program, so it cannot reuse writeFileAtomic from fixer.go;
	// this is the same temp + fsync + rename pattern, inlined.)
	tmp, err := os.CreateTemp(".", ".dictionary.txt.zst-*")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op if rename succeeds
	zw, err := zstd.NewWriter(tmp, zstd.WithEncoderLevel(zstd.SpeedBestCompression))
	if err != nil {
		tmp.Close()
		return fmt.Errorf("creating zstd writer: %w", err)
	}
	// No deferred backup close: the explicit checked Close below flushes.

	for _, w := range words {
		if _, err := io.WriteString(zw, w+"\n"); err != nil {
			zw.Close()
			tmp.Close()
			return fmt.Errorf("writing word %q: %w", w, err)
		}
	}

	if err := zw.Close(); err != nil {
		tmp.Close()
		return fmt.Errorf("closing zstd writer: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("syncing temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp file: %w", err)
	}
	if err := os.Rename(tmpName, "dictionary.txt.zst"); err != nil {
		return fmt.Errorf("renaming temp file to dictionary.txt.zst: %w", err)
	}

	fmt.Printf("wrote dictionary.txt.zst: %d unique words\n", len(words))
	return nil
}
