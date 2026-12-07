package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestIsMarkdownExt verifies extension detection is case-insensitive and
// matches .md and .markdown only.
func TestIsMarkdownExt(t *testing.T) {
	cases := []struct {
		name string
		path string
		want bool
	}{
		{"lower md", "notes.md", true},
		{"upper MD", "README.MD", true},
		{"markdown", "doc.markdown", true},
		{"txt", "notes.txt", false},
		{"no ext", "Makefile", false},
		{"dotfile", ".gitignore", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isMarkdownExt(c.path); got != c.want {
				t.Errorf("isMarkdownExt(%q) = %v, want %v", c.path, got, c.want)
			}
		})
	}
}

// TestScanMarkdownLines verifies prose-only extraction through checkFile on a
// real temp .md file: YAML frontmatter, fenced code blocks, inline code
// spans, link destinations, and bare URLs are stripped while real prose
// survives with its line positions intact.
func TestScanMarkdownLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "post.md")
	input := "---\ntitle: My Post\n---\n\nHello wrld here.\n\n```go\nfunc wrld() {}\n```\n\nInline `code wrld` and a link [text](http://example.com/api/v2/users).\n\nhttps://example.com/bare-url\n\nFinal line frm.\n"
	if err := os.WriteFile(path, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := checkFile(path, NewConcurrentDictionary(map[string]struct{}{}))
	if err != nil {
		t.Fatalf("checkFile(%s) error: %v", path, err)
	}

	words := make([]string, len(got))
	var wrld *MisspelledWord
	for i, m := range got {
		words[i] = m.Word
		if m.Word == "wrld" && wrld == nil {
			wrld = &got[i]
		}
	}
	join := strings.Join(words, "\n")

	// Prose survives.
	for _, want := range []string{"Hello", "here", "frm", "text"} {
		if !strings.Contains(join, want) {
			t.Errorf("prose word %q missing from result:\n%s", want, join)
		}
	}
	// Frontmatter, code fences, inline code, and URLs are stripped.
	for _, banned := range []string{"title", "My", "Post", "func", "code", "users", "https", "example", "bare-url"} {
		if strings.Contains(join, banned) {
			t.Errorf("noise not stripped, found %q:\n%s", banned, join)
		}
	}
	// Line numbers stay accurate against the source file: wrld is on line 5,
	// column 7 of the original input.
	if wrld == nil {
		t.Fatalf("expected misspelling %q, got:\n%s", "wrld", join)
	}
	if wrld.LineNumber != 5 || wrld.Column != 7 {
		t.Errorf("wrld at line/col %d/%d, want 5/7", wrld.LineNumber, wrld.Column)
	}
}

// TestScanMarkdownIndentedCodeBlock verifies indented code blocks are
// skipped only where CommonMark allows them: after a blank line (or another
// indented line), but not right after prose, where an indented line cannot
// interrupt a paragraph.
func TestScanMarkdownIndentedCodeBlock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "post.md")
	input := "Hello wrld here.\n\n    codde indented block\n    more codde here\n\nProse agian here.\n    wrold continuation\n"
	if err := os.WriteFile(path, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := checkFile(path, NewConcurrentDictionary(map[string]struct{}{}))
	if err != nil {
		t.Fatalf("checkFile(%s) error: %v", path, err)
	}
	words := make([]string, len(got))
	for i, m := range got {
		words[i] = m.Word
	}
	join := strings.Join(words, "\n")

	// Prose survives, including the indented line right after prose.
	for _, want := range []string{"Hello", "wrld", "Prose", "agian", "wrold", "continuation"} {
		if !strings.Contains(join, want) {
			t.Errorf("prose word %q missing from result:\n%s", want, join)
		}
	}
	// The indented code block after the blank line is skipped.
	for _, banned := range []string{"codde", "indented", "block", "more"} {
		if strings.Contains(join, banned) {
			t.Errorf("indented code not stripped, found %q:\n%s", banned, join)
		}
	}
}

// TestScanMarkdownMultiBacktickCode verifies inline code spans delimited by
// runs of two or more backticks are stripped whole, including single
// backticks inside them.
func TestScanMarkdownMultiBacktickCode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "post.md")
	input := "Inline ``code `wrld` `` here.\nSingle `codde` span.\nProse wrold here.\n"
	if err := os.WriteFile(path, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := checkFile(path, NewConcurrentDictionary(map[string]struct{}{}))
	if err != nil {
		t.Fatalf("checkFile(%s) error: %v", path, err)
	}
	words := make([]string, len(got))
	for i, m := range got {
		words[i] = m.Word
	}
	join := strings.Join(words, "\n")

	for _, want := range []string{"Inline", "here", "Single", "span", "Prose", "wrold"} {
		if !strings.Contains(join, want) {
			t.Errorf("prose word %q missing from result:\n%s", want, join)
		}
	}
	for _, banned := range []string{"wrld", "code", "codde"} {
		if strings.Contains(join, banned) {
			t.Errorf("multi-backtick code not stripped, found %q:\n%s", banned, join)
		}
	}
}

// TestScanMarkdownLinkDestParens verifies link destinations containing
// balanced parentheses (e.g. Wikipedia URLs) are stripped whole while the
// link text survives.
func TestScanMarkdownLinkDestParens(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "post.md")
	input := "See [link text](https://en.wikipedia.org/wiki/Wrld_(disambiguation)) here.\nProse wrold here.\n"
	if err := os.WriteFile(path, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := checkFile(path, NewConcurrentDictionary(map[string]struct{}{}))
	if err != nil {
		t.Fatalf("checkFile(%s) error: %v", path, err)
	}
	words := make([]string, len(got))
	for i, m := range got {
		words[i] = m.Word
	}
	join := strings.Join(words, "\n")

	for _, want := range []string{"See", "link", "text", "here", "Prose", "wrold"} {
		if !strings.Contains(join, want) {
			t.Errorf("prose word %q missing from result:\n%s", want, join)
		}
	}
	for _, banned := range []string{"Wrld", "wikipedia", "disambiguation", "https", "en", "org", "wiki"} {
		if strings.Contains(join, banned) {
			t.Errorf("link destination not stripped, found %q:\n%s", banned, join)
		}
	}
}

// TestScanMarkdownFrontmatterDotDotDot verifies a YAML frontmatter block
// closed by ... (not just ---) stops being scanned.
func TestScanMarkdownFrontmatterDotDotDot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "post.md")
	input := "---\ntitle: Wrld Post\n...\nHello wrld here.\n"
	if err := os.WriteFile(path, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := checkFile(path, NewConcurrentDictionary(map[string]struct{}{}))
	if err != nil {
		t.Fatalf("checkFile(%s) error: %v", path, err)
	}
	words := make([]string, len(got))
	for i, m := range got {
		words[i] = m.Word
	}
	join := strings.Join(words, "\n")

	for _, want := range []string{"Hello", "wrld", "here"} {
		if !strings.Contains(join, want) {
			t.Errorf("prose word %q missing from result:\n%s", want, join)
		}
	}
	for _, banned := range []string{"title", "Post"} {
		if strings.Contains(join, banned) {
			t.Errorf("frontmatter not stripped, found %q:\n%s", banned, join)
		}
	}
}

// TestScanMarkdownFenceTypeMismatch verifies a fence only closes on a fence
// of the same kind and at least the opening length: a ~~~ line inside a ```
// block (and vice versa) is block content, not a delimiter.
func TestScanMarkdownFenceTypeMismatch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "post.md")
	input := "```go\nfunc wrld() {}\n~~~\nstill codde here\n```\nProse wrold here.\n\n~~~py\ntildefunc wrld() {}\n```\nstill codde here\n~~~\nProse agian here.\n"
	if err := os.WriteFile(path, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := checkFile(path, NewConcurrentDictionary(map[string]struct{}{}))
	if err != nil {
		t.Fatalf("checkFile(%s) error: %v", path, err)
	}
	words := make([]string, len(got))
	for i, m := range got {
		words[i] = m.Word
	}
	join := strings.Join(words, "\n")

	for _, want := range []string{"Prose", "wrold", "agian", "here"} {
		if !strings.Contains(join, want) {
			t.Errorf("prose word %q missing from result:\n%s", want, join)
		}
	}
	for _, banned := range []string{"func", "still", "codde", "tildefunc", "go", "py"} {
		if strings.Contains(join, banned) {
			t.Errorf("fenced code not stripped, found %q:\n%s", banned, join)
		}
	}
}
