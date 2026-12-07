package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FixResult summarizes what was changed (or would be changed) in one file.
type FixResult struct {
	FilePath string
	Fixes    int // number of words replaced
	Skipped  int // typos with no suggestion (left untouched)
}

// fixKey identifies a specific typo occurrence by line and column (1-based
// rune column, matching MisspelledWord.Column). Keying by column — not just
// word — ensures --fix replaces only the flagged occurrence, not every token
// on the line that happens to spell the same (e.g. inside inline code or an
// identifier fragment the checker deliberately skipped).
type fixKey struct {
	line   int
	column int // 1-based rune column, same as MisspelledWord.Column
}

// runFixer applies the top suggestion for each typo across all flagged files.
// When dryRun is true, nothing is written; the function only reports what it
// would change. Files are rewritten using a temp-file + rename so a failure
// never leaves a half-written file. Progress and summary lines go to out so
// --quiet (which passes io.Discard) suppresses them.
//
// Returns the total number of fixed and skipped typos so callers (e.g. main)
// can decide an exit code: a real fix that leaves skipped typos behind still
// counts as "typos remain" and should fail CI.
func runFixer(results CheckResults, dryRun bool, out io.Writer) (totalFixed, totalSkipped int, err error) {
	if len(results) == 0 {
		fmt.Fprintln(out, "No typos to fix.")
		return 0, 0, nil
	}

	paths := sortedResultPaths(results)

	filesChanged := 0
	var errs []error
	for _, path := range paths {
		res, err := fixFile(path, results[path], dryRun)
		if err != nil {
			errs = append(errs, fmt.Errorf("fixing %q: %w", path, err))
			continue
		}
		totalFixed += res.Fixes
		totalSkipped += res.Skipped
		if res.Fixes > 0 {
			filesChanged++
		}
		reportFixFile(res, dryRun, out)
	}
	if len(errs) > 0 {
		return totalFixed, totalSkipped, errors.Join(errs...)
	}

	verb := "Fixed"
	if dryRun {
		verb = "Would fix"
	}
	fmt.Fprintf(out, "\n%s %d typo(s) across %d file(s).", verb, totalFixed, filesChanged)
	if totalSkipped > 0 {
		fmt.Fprintf(out, " %d typo(s) had no suggestion and were left unchanged.", totalSkipped)
	}
	fmt.Fprintln(out)
	return totalFixed, totalSkipped, nil
}

func reportFixFile(res FixResult, dryRun bool, out io.Writer) {
	if res.Fixes == 0 && res.Skipped == 0 {
		return
	}
	prefix := "fixed"
	if dryRun {
		prefix = "would fix"
	}
	fmt.Fprintf(out, "%s: %s %d, skipped %d\n", res.FilePath, prefix, res.Fixes, res.Skipped)
}

// buildFixRepl maps each typo's (line, column) to its top suggestion, counting
// uncorrectable typos (no suggestion) as skipped. Shared by fixFile and
// fixStdin so the fixer never diverges between file and stdin modes.
func buildFixRepl(typos []MisspelledWord, res *FixResult) map[fixKey]string {
	repl := make(map[fixKey]string, len(typos))
	for _, t := range typos {
		if len(t.Suggestions) == 0 {
			res.Skipped++
			continue
		}
		repl[fixKey{line: t.LineNumber, column: t.Column}] = t.Suggestions[0]
	}
	return repl
}

// fixFile rewrites a single file, replacing each typo with its top suggestion.
// It re-tokenizes line by line (using the same word regex as the checker) so
// replacements stay correct regardless of multibyte/rune column math. The
// rewrite streams straight into the replacement temp file (or io.Discard for
// dry-run), so memory stays bounded by one line no matter the file size;
// when nothing is fixable the file is left untouched.
func fixFile(path string, typos []MisspelledWord, dryRun bool) (FixResult, error) {
	res := FixResult{FilePath: path}
	repl := buildFixRepl(typos, &res)
	in, err := os.Open(path)
	if err != nil {
		return res, fmt.Errorf("could not open %q: %w", path, err)
	}
	defer in.Close()
	if len(repl) == 0 {
		// No fixable typo: res.Fixes would stay 0, so leave the file
		// untouched (same outcome as before, without a pointless rewrite).
		return res, nil
	}

	// Iterate with the same lineReader and maxLineLen as scanForTypos so the
	// fixer re-tokenizes exactly the lines the checker flagged, keeping line
	// numbers aligned. Over-long lines (which the checker skips) are streamed
	// into the output verbatim so the rebuilt file is byte-identical.
	lr := newLineReader(in, maxLineLen)
	rewrite := func(w io.Writer) error {
		lr.setOverlong(w)
		return rewriteLines(lr, w, repl, &res)
	}
	if dryRun {
		// Count fixes without writing anything; the output is discarded.
		if err := rewrite(io.Discard); err != nil {
			return res, fmt.Errorf("fixing %q: %w", path, err)
		}
		return res, nil
	}
	if err := writeFileAtomicStream(path, true, rewrite); err != nil {
		return res, fmt.Errorf("fixing %q: %w", path, err)
	}
	return res, nil
}

// fixStdin applies the top suggestion for each typo in piped stdin and writes
// the corrected stream to stdout. Same re-tokenization and case-preserving
// replacement as fixFile, but in-memory (no file path). The corrected text is
// always printed (a preview); nothing is persisted anywhere.
func fixStdin(r io.Reader, typos []MisspelledWord) (fixed, skipped int, err error) {
	res := FixResult{FilePath: "<stdin>"}
	repl := buildFixRepl(typos, &res)
	var out strings.Builder
	lr := newLineReader(r, maxLineLen)
	lr.setOverlong(&out)
	if err := rewriteLines(lr, &out, repl, &res); err != nil {
		return 0, 0, fmt.Errorf("reading stdin: %w", err)
	}
	if _, err := io.WriteString(os.Stdout, out.String()); err != nil {
		return 0, 0, fmt.Errorf("writing fixed stdin to stdout: %w", err)
	}
	return res.Fixes, res.Skipped, nil
}

// rewriteLines streams every line of lr through replaceLine into out. Shared
// by fixFile and fixStdin so the rebuild rules cannot drift: lines are
// re-tokenized with the same regex, over-long lines arrive via lr's overlong
// sink, and trailing newlines are preserved only where the source had them.
// Write errors are returned so a failed temp-file write aborts the fix
// instead of silently producing a truncated file.
func rewriteLines(lr *lineReader, out io.Writer, repl map[fixKey]string, res *FixResult) error {
	for {
		line, lineNumber, err := lr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		// lineReader returns the newline for complete lines; strip it so the
		// rebuilt file keeps single terminators. Only re-add it when the
		// source line actually had one — a file with no trailing newline
		// must not gain one.
		hadNL := strings.HasSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\n")
		if _, err := io.WriteString(out, replaceLine(line, lineNumber, repl, res)); err != nil {
			return err
		}
		if hadNL {
			if _, err := out.Write([]byte{'\n'}); err != nil {
				return err
			}
		}
	}
}

func replaceLine(line string, lineNumber int, repl map[fixKey]string, res *FixResult) string {
	matches := wordRegex.FindAllStringIndex(line, -1)
	if len(matches) == 0 {
		return line
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		// Compute 1-based rune column from the byte offset, matching
		// MisspelledWord.Column so only the exact flagged token is replaced.
		col := utf8.RuneCountInString(line[:m[0]]) + 1
		word := line[m[0]:m[1]]
		if r, ok := repl[fixKey{line: lineNumber, column: col}]; ok {
			b.WriteString(line[last:m[0]])
			b.WriteString(matchCase(word, r))
			last = m[1]
			res.Fixes++
		}
	}
	b.WriteString(line[last:])
	return b.String()
}

// matchCase applies the typo's capitalization to the replacement so --fix
// keeps "Teh" -> "The" and "TEH" -> "THE" instead of dropping to lowercase.
// Lowercase typo gets the lowercase suggestion untouched.
func matchCase(typo, suggestion string) string {
	if typo == strings.ToUpper(typo) {
		// ALL CAPS typo -> all-caps suggestion.
		return strings.ToUpper(suggestion)
	}
	// Title-case typo (first rune uppercase) -> uppercase the suggestion's
	// first rune, keep the rest. Use utf8 to stay safe on accented letters.
	if r, _ := utf8.DecodeRuneInString(typo); r != utf8.RuneError && unicode.IsUpper(r) {
		rs := []rune(suggestion)
		if len(rs) > 0 {
			rs[0] = unicode.ToUpper(rs[0])
			return string(rs)
		}
	}
	return suggestion
}

// writeFileAtomic writes content to a temp file in the target's directory,
// fsyncs it, closes it, then renames it over path so readers never see a
// partial write; the temp file is removed if any step fails. When
// preserveMode is true the existing target's permission bits are copied onto
// the replacement — a stat failure there propagates instead of silently
// skipping the chmod. After a successful rename the parent directory is
// fsynced best-effort so the rename itself is durable.
func writeFileAtomic(path, content string, preserveMode bool) error {
	return writeFileAtomicStream(path, preserveMode, func(w io.Writer) error {
		_, err := io.WriteString(w, content)
		return err
	})
}

// writeFileAtomicStream is writeFileAtomic for content produced incrementally:
// write fills a temp file in the target's directory, which is then fsynced,
// closed, and renamed over path with the same durability guarantees —
// without ever holding the whole content in memory. write's error is
// returned unwrapped so the caller can add its own context.
func writeFileAtomicStream(path string, preserveMode bool, write func(w io.Writer) error) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".spellfix-*")
	if err != nil {
		return fmt.Errorf("could not create temp file in %q: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op if rename succeeds
	if err := write(tmp); err != nil {
		tmp.Close()
		return err
	}
	// Durability: flush the temp file's data to disk before swapping it in.
	// Without this, a crash after rename can leave the target file empty
	// because the rename is durable but the data write is not.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("syncing temp file for %q: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp file for %q: %w", path, err)
	}

	if preserveMode {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("could not stat %q: %w", path, err)
		}
		if err := os.Chmod(tmpName, info.Mode()); err != nil {
			return fmt.Errorf("could not chmod %q: %w", tmpName, err)
		}
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("could not rename %q to %q: %w", tmpName, path, err)
	}
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		dirFile.Close()
	}
	return nil
}
