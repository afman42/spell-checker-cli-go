package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseChangedLinesEmpty(t *testing.T) {
	if got := parseChangedLines(""); got != nil {
		t.Errorf("empty input: got %v, want nil", got)
	}
	if got := parseChangedLines("   \n\n  "); got != nil {
		t.Errorf("whitespace-only input: got %v, want nil", got)
	}
}

func TestParseChangedLinesSingleHunk(t *testing.T) {
	input := `diff --git a/foo.txt b/foo.txt
index 1234567..89abcde 100644
--- a/foo.txt
+++ b/foo.txt
@@ -1,3 +1,5 @@
+line1
+added1
+line2
+added2
+line3`
	got := parseChangedLines(input)
	want := ChangedLines{"foo.txt": {1: {}, 2: {}, 3: {}, 4: {}, 5: {}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("single hunk: got %v, want %v", got, want)
	}
}

func TestParseChangedLinesMultipleHunks(t *testing.T) {
	input := `--- a/bar.txt
+++ b/bar.txt
@@ -1 +1,2 @@
+first
@@ -10,3 +11,4 @@
+second`
	got := parseChangedLines(input)
	want := ChangedLines{"bar.txt": {1: {}, 2: {}, 11: {}, 12: {}, 13: {}, 14: {}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("multiple hunks: got %v, want %v", got, want)
	}
}

func TestParseChangedLinesMultipleFiles(t *testing.T) {
	input := `--- a/a.txt
+++ b/a.txt
@@ -5 +5,2 @@
+hello
--- a/b.txt
+++ b/b.txt
@@ -10 +10,2 @@
+world`
	got := parseChangedLines(input)
	want := ChangedLines{
		"a.txt": {5: {}, 6: {}},
		"b.txt": {10: {}, 11: {}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("multiple files: got %v, want %v", got, want)
	}
}

func TestParseChangedLinesZeroCount(t *testing.T) {
	input := `--- a/d.txt
+++ b/d.txt
@@ -1,5 +0,0 @@
-old1
-old2`
	got := parseChangedLines(input)
	if len(got) != 0 {
		t.Errorf("zero count: got %v, want empty map", got)
	}
}

func TestParseChangedLinesNoBPrefix(t *testing.T) {
	input := `+++ not_a_header
@@ -1 +1,2 @@
+line`
	got := parseChangedLines(input)
	if len(got) != 0 {
		t.Errorf("no b/ prefix: got %v, want empty", got)
	}
}

func TestParseChangedLinesPlusWithoutHunk(t *testing.T) {
	input := `--- a/empty.txt
+++ b/empty.txt`
	got := parseChangedLines(input)
	if len(got) != 0 {
		t.Errorf("no hunk: got %v, want empty", got)
	}
}

func TestParseChangedLinesDefaultCount(t *testing.T) {
	input := `--- a/d.txt
+++ b/d.txt
@@ -5 +6 @@
+only`
	got := parseChangedLines(input)
	want := ChangedLines{"d.txt": {6: {}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("default count: got %v, want %v", got, want)
	}
}

// TestGitDiffNonASCIIFilename verifies --git-diff does not silently drop
// files git would C-quote (non-ASCII names under the default
// core.quotePath): gitDiffFilesWithContext must return the real name and
// gitDiffHunks must key its changed lines under it.
func TestGitDiffNonASCIIFilename(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	ctx := context.Background()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	name := "café.md"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-qm", "init")
	// Modify the file (add a line) so HEAD has a diff.
	if err := os.WriteFile(filepath.Join(dir, name), []byte("hello world\nhello wrld\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// gitDiffFilesWithContext runs git in the process cwd, so run it with
	// the fixture repo as the working directory.
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	files, err := gitDiffFilesWithContext(ctx, "HEAD")
	if err != nil {
		t.Fatalf("gitDiffFilesWithContext: %v", err)
	}
	if len(files) != 1 || files[0] != name {
		t.Errorf("gitDiffFilesWithContext = %q, want [%q]", files, name)
	}

	hunks, err := gitDiffHunks(ctx, "HEAD")
	if err != nil {
		t.Fatalf("gitDiffHunks: %v", err)
	}
	changed := parseChangedLines(hunks)
	if _, ok := changed[name]; !ok {
		t.Errorf("parseChangedLines(hunks) keys = %v, want key %q (hunks:\n%s)", changed, name, hunks)
	} else if _, ok := changed[name][2]; !ok {
		t.Errorf("changed lines for %q = %v, want line 2 present", name, changed[name])
	}
}
