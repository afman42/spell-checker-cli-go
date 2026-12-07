package main

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// mdFrontmatterDelimRE detects the opening --- of YAML frontmatter at the very
// start of a file. The fence-strip logic handles the closing ---.
var mdFrontmatterDelimRE = regexp.MustCompile(`^---\s*$`)

// mdFrontmatterEndRE detects a YAML frontmatter closing delimiter: --- or
// ... (both are valid closers; only --- opens).
var mdFrontmatterEndRE = regexp.MustCompile(`^(---|\.\.\.)\s*$`)

// markdownURLRE matches bare http/https/ftp URLs in prose.
var markdownURLRE = regexp.MustCompile(`\b(https?|ftp)://[^\s)]+`)

// parseFence returns the fence character (` or ~) and run length for a fence
// line (up to 3 leading spaces, run of at least 3), or ('\x00', 0) when the
// line is not a fence. A 4-space indented ``` line is not a fence — it is
// indented code, handled separately.
func parseFence(line string) (byte, int) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return 0, 0
	}
	ch := line[i]
	n := 0
	for i < len(line) && line[i] == ch {
		n++
		i++
	}
	if n < 3 {
		return 0, 0
	}
	return ch, n
}

// isListMarker reports whether s starts a markdown list item (unordered
// -, *, + or ordered 1. / 1) followed by a space or end of line). List
// markers are never indented code, even when nested.
func isListMarker(s string) bool {
	if s == "" {
		return false
	}
	switch s[0] {
	case '-', '*', '+':
		return len(s) == 1 || s[1] == ' ' || s[1] == '\t'
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i < len(s) && (s[i] == '.' || s[i] == ')') &&
		(i+1 == len(s) || s[i+1] == ' ' || s[i+1] == '\t') {
		return true
	}
	return false
}

// stripInlineCode blanks inline code spans delimited by runs of backticks.
// A span opens with a run of N backticks and closes at the next run of
// exactly N backticks (CommonMark), so “code `x` “ is one span while the
// single-backtick case keeps working; unmatched runs are left as prose.
// Blanking uses one space per rune so column numbers stay accurate.
func stripInlineCode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		if s[i] != '`' {
			b.WriteByte(s[i])
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		n := j - i
		// Find the next run of exactly n backticks.
		found := -1
		for k := j; k < len(s); {
			if s[k] != '`' {
				k++
				continue
			}
			m := k
			for m < len(s) && s[m] == '`' {
				m++
			}
			if m-k == n {
				found = k
				break
			}
			k = m
		}
		if found < 0 {
			// No closing run: leave the run as prose.
			b.WriteString(s[i:j])
			i = j
			continue
		}
		b.WriteString(strings.Repeat(" ", utf8.RuneCountInString(s[i:found+n])))
		i = found + n
	}
	return b.String()
}

// stripLinkDests blanks the destination of [text](dest) links, counting
// parentheses so destinations containing balanced parens (e.g. Wikipedia
// URLs) are stripped whole. The link text is kept; only the destination
// (from the opening paren through its match) becomes spaces, preserving
// rune offsets. An unbalanced "(" is left as prose.
func stripLinkDests(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		j := strings.Index(s[i:], "](")
		if j < 0 {
			b.WriteString(s[i:])
			break
		}
		j += i
		b.WriteString(s[i : j+1]) // up to and including ']'
		k := j + 2
		depth := 1
		for k < len(s) && depth > 0 {
			switch s[k] {
			case '(':
				depth++
			case ')':
				depth--
			}
			k++
		}
		if depth > 0 {
			// Unbalanced: leave the rest as prose.
			b.WriteString(s[j+1:])
			break
		}
		b.WriteString(spacesOfLen(s[j+1 : k]))
		i = k
	}
	return b.String()
}

// stripMarkdownNoise removes tokens from a markdown line that should not be
// spell-checked: inline code spans, link destinations, and bare URLs. Fence
// delimiters are handled by scanMarkdownLine's state machine instead.
// The replacement is a space so rune offsets in the original line are
// preserved, keeping column numbers accurate.
func stripMarkdownNoise(line string) string {
	// Inline code spans → spaces (preserve length where possible).
	line = stripInlineCode(line)
	// Link destinations → spaces, keep the link text (including its
	// closing bracket).
	line = stripLinkDests(line)
	// Bare URLs → spaces (preserve rune offsets like the other passes).
	line = markdownURLRE.ReplaceAllStringFunc(line, func(m string) string {
		return spacesOfLen(m)
	})
	return line
}

// spacesOfLen returns a string of n spaces, capped at the rune length of s.
func spacesOfLen(s string) string {
	n := utf8.RuneCountInString(s)
	return strings.Repeat(" ", n)
}

// mdState tracks code-fence and YAML-frontmatter state across the lines of a
// markdown file.
type mdState struct {
	inCodeFence    bool
	fenceChar      byte // ` or ~ of the opening fence
	fenceLen       int  // backtick/tilde run length of the opening fence
	inFrontmatter  bool
	inIndentedCode bool // inside an indented code block
	prevBlank      bool // previous line was blank (indented-code entry)
}

// isIndentedCodeLine reports whether line is part of an indented code block:
// indented by at least 4 spaces (a tab counts as 4) and following a blank
// line or another indented-code line. Indented code cannot interrupt a
// paragraph, so an indented line right after prose is still prose. List
// markers are never code. Limitation: indented code inside list items
// (which needs indent relative to the list content) is not recognised and
// is still scanned as prose.
func isIndentedCodeLine(line string, st *mdState) bool {
	indent := 0
	i := 0
	for i < len(line) {
		switch line[i] {
		case ' ':
			indent++
			i++
		case '\t':
			indent += 4 - (indent % 4)
			i++
		default:
			goto done
		}
	}
done:
	if indent < 4 {
		return false
	}
	if isListMarker(strings.TrimLeft(line, " \t")) {
		return false
	}
	return st.prevBlank || st.inIndentedCode
}

// scanMarkdownLine filters one physical line of a markdown file. It returns ""
// for lines to skip (code-fence delimiters, code blocks, frontmatter) and the
// prose with inline-code/URL noise stripped otherwise. lineNumber is 1-based
// (frontmatter on line 1 only, per CommonMark).
func scanMarkdownLine(trimmed string, lineNumber int, st *mdState) string {
	if lineNumber == 1 && mdFrontmatterDelimRE.MatchString(trimmed) {
		st.inFrontmatter = true
		return ""
	}
	if st.inFrontmatter {
		if mdFrontmatterEndRE.MatchString(trimmed) {
			st.inFrontmatter = false
			st.prevBlank = true // block boundary: an indented line after it is code
		}
		return ""
	}
	if ch, n := parseFence(trimmed); n > 0 {
		if !st.inCodeFence {
			st.inCodeFence = true
			st.fenceChar, st.fenceLen = ch, n
		} else if ch == st.fenceChar && n >= st.fenceLen {
			// Only a fence of the same kind and at least the opening
			// length closes the block; a ~~~ line inside a ``` block
			// (or a shorter run) is block content, not a delimiter.
			st.inCodeFence = false
			st.prevBlank = true // block boundary
		}
		st.inIndentedCode = false
		return ""
	}
	if st.inCodeFence {
		return ""
	}
	if strings.TrimSpace(trimmed) == "" {
		st.prevBlank = true
		// inIndentedCode is kept: blank lines may occur inside an
		// indented code block, and the next indented line re-enters it.
		return ""
	}
	if isIndentedCodeLine(trimmed, st) {
		st.inIndentedCode = true
		st.prevBlank = false
		return ""
	}
	st.inIndentedCode = false
	st.prevBlank = false
	return stripMarkdownNoise(trimmed)
}
