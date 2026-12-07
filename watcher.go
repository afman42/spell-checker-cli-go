package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/fsnotify/fsnotify"
)

const debouncePeriod = 200 * time.Millisecond

func runWatcherWithContext(ctx context.Context, rootPath string, dictionary map[string]struct{}, excludePatterns []string, outW, errW io.Writer) error {
	concurrentDict := NewConcurrentDictionary(dictionary)
	fmt.Fprintln(outW, "Performing initial scan...")
	allTypos, err := runConcurrentCheckerWithDictAndContext(ctx, rootPath, concurrentDict, excludePatterns, false, scanOptions{}, errW)
	if err != nil {
		return fmt.Errorf("initial scan failed: %w", err)
	}
	if len(allTypos) == 0 {
		fmt.Fprintln(outW, "  No typos found.")
	} else {
		if err := generateTextReport(outW, allTypos); err != nil {
			fmt.Fprintf(errW, "Error generating report: %v\n", err)
		}
		fmt.Fprintf(outW, "\n%d file(s) have typos.\n", len(allTypos))
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("failed to create file watcher: %w", err)
	}
	defer watcher.Close()
	if err := addDirsToWatcher(watcher, rootPath, excludePatterns); err != nil {
		return fmt.Errorf("failed to watch directories: %w", err)
	}
	fmt.Fprintln(outW, "\nWatching for changes... (Ctrl+C to stop)")
	eventCh := make(chan string, 100)
	defer close(eventCh)
	go debounceAndProcessWithContext(ctx, eventCh, concurrentDict, outW, errW)
	for {
		select {
		case <-ctx.Done():
			return nil
		case event, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			handleWatchEvent(event, watcher, eventCh, excludePatterns, errW)
		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			fmt.Fprintf(errW, "Watch error: %v\n", err)
		}
	}
}

func addDirsToWatcher(watcher *fsnotify.Watcher, rootPath string, excludePatterns []string) error {
	patterns := mergeDefaultExcludes(excludePatterns)
	return filepath.Walk(rootPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return fmt.Errorf("watching %s: %w", path, err)
		}
		if !info.IsDir() {
			return nil
		}
		excluded, err := shouldExclude(path, patterns)
		if err != nil {
			return fmt.Errorf("checking exclude for %s: %w", path, err)
		}
		if excluded {
			return filepath.SkipDir
		}
		return watcher.Add(path)
	})
}
func handleWatchEvent(event fsnotify.Event, watcher *fsnotify.Watcher, eventCh chan<- string, excludePatterns []string, errW io.Writer) {
	// Editors save in many ways: direct writes, or write-temp-then-rename
	// (atomic save). Cover Write, Create, Rename, and Remove so saves and
	// deletions are handled and stale watches don't leak.
	if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) == 0 {
		return
	}

	info, err := os.Stat(event.Name)
	if err != nil {
		// Removed or renamed away; drop any stale watch on it, then nothing
		// left to check.
		_ = watcher.Remove(event.Name)
		return
	}

	patterns := mergeDefaultExcludes(excludePatterns)

	// A new directory: watch it (and any subtree it already contains).
	if info.IsDir() {
		excluded, err := shouldExclude(event.Name, patterns)
		if err != nil {
			fmt.Fprintf(errW, "Error checking exclude pattern on %q: %v\n", event.Name, err)
			return
		}
		if !excluded {
			if err := addDirsToWatcher(watcher, event.Name, patterns); err != nil {
				fmt.Fprintf(errW, "Error watching new directory %s: %v\n", event.Name, err)
			}
		}
		return
	}

	if gate, err := classifyFile(event.Name, patterns); gate != fileOK {
		// Error gates carry their message in err; excluded/binary files
		// only log when verbose, matching the directory-walk policy.
		if !logGate(errW, gate, event.Name, err, false) && err != nil {
			fmt.Fprintf(errW, "Error checking %q: %v\n", event.Name, err)
		}
		return
	}

	// Non-blocking: if the queue is full (the debounce loop is busy with a
	// large batch), drop the event rather than stall the fsnotify loop — a
	// blocked main loop can overflow fsnotify's internal buffer and lose the
	// whole event stream. Editors emit multiple events per save, so the next
	// one re-triggers the re-check.
	select {
	case eventCh <- event.Name:
	default:
		fmt.Fprintf(errW, "Watch: event queue full, dropping %s\n", event.Name)
	}
}

func debounceAndProcess(eventCh <-chan string, dict *ConcurrentDictionary, out io.Writer) {
	debounceAndProcessWithContext(context.Background(), eventCh, dict, out, os.Stderr)
}

func debounceAndProcessWithContext(ctx context.Context, eventCh <-chan string, dict *ConcurrentDictionary, out io.Writer, errW io.Writer) {
	defer func() {
		// A panic here would silently kill the watch loop; report it instead.
		if r := recover(); r != nil {
			fmt.Fprintf(errW, "watcher panic: %v\n", r)
		}
	}()
	pending := make(map[string]struct{})
	var timer *time.Timer
	// resetTimer re-arms the single debounce timer instead of allocating a
	// new one per event.
	resetTimer := func() {
		if timer == nil {
			timer = time.NewTimer(debouncePeriod)
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(debouncePeriod)
	}
	for {
		if timer == nil {
			select {
			case <-ctx.Done():
				return
			case path, ok := <-eventCh:
				if !ok {
					if len(pending) > 0 {
						processBatch(pending, dict, out, errW)
					}
					return
				}
				pending[path] = struct{}{}
				resetTimer()
				continue
			}
		}
		select {
		case <-ctx.Done():
			if len(pending) > 0 {
				processBatch(pending, dict, out, errW)
			}
			if timer != nil {
				timer.Stop()
			}
			return
		case path, ok := <-eventCh:
			if !ok {
				if len(pending) > 0 {
					processBatch(pending, dict, out, errW)
				}
				if timer != nil {
					timer.Stop()
				}
				return
			}
			pending[path] = struct{}{}
			resetTimer()
		case <-timer.C:
			processBatch(pending, dict, out, errW)
			pending = make(map[string]struct{})
			timer = nil
		}
	}
}

func processBatch(files map[string]struct{}, dict *ConcurrentDictionary, out io.Writer, errW io.Writer) {
	timestamp := time.Now().Format("15:04:05")
	// Sort paths for deterministic batch output.
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		typos, err := checkFile(path, dict)
		if err != nil {
			fmt.Fprintf(errW, "[%s] Error checking %s: %v\n", timestamp, path, err)
			continue
		}
		if len(typos) == 0 {
			fmt.Fprintf(out, "[%s] %s - no typos\n", timestamp, path)
			continue
		}
		fmt.Fprintf(out, "[%s] %s\n", timestamp, path)
		for _, m := range typos {
			fmt.Fprintf(out, "  - %s\n", formatTypoLine(m, m.Word, m.SuggestionString()))
		}
	}
}
