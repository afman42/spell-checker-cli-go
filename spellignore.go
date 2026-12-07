package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// loadSpellignore reads a .spellignore file (one glob pattern per line, #
// comments and blank lines ignored) from the working directory and returns
// its patterns.  Missing file → empty slice (no error).  The patterns are
// later merged with --exclude and built-in excludes by collectFiles.
// A read failure (other than missing file) warns on errW so --quiet can
// suppress it.
func loadSpellignore(cwd string, errW io.Writer) []string {
	path := filepath.Join(cwd, ".spellignore")
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			// A missing file is normal; anything else (permissions,
			// corruption) must not silently drop user exclusions.
			fmt.Fprintf(errW, "Warning: could not read .spellignore: %v\n", err)
		}
		return []string{}
	}
	patterns := []string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		patterns = append(patterns, line)
	}
	return patterns
}
