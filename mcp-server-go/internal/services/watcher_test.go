package services

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 监听器必须在防抖期结束后把变更文件交给回调，并且之后还能正常停止
func TestFileWatcher_FlushesStaleFilesAndStops(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "a.go")
	if err := os.WriteFile(src, []byte("package a\n"), 0o644); err != nil {
		t.Fatalf("Failed to write source file: %v", err)
	}

	got := make(chan []string, 1)
	w, err := NewFileWatcher(root, WatcherConfig{
		DebounceMs: 200,
		OnStale:    func(files []string) { got <- files },
	})
	if err != nil {
		t.Fatalf("NewFileWatcher failed: %v", err)
	}
	if err := w.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	if err := os.WriteFile(src, []byte("package a\n\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatalf("Failed to modify source file: %v", err)
	}

	select {
	case files := <-got:
		if len(files) != 1 || files[0] != "a.go" {
			t.Fatalf("Unexpected stale files: %v", files)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Watcher never delivered the stale files: the debounce flush is stuck")
	}

	done := make(chan struct{})
	go func() {
		w.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Watcher Stop() did not return: the flush callback is holding the lock")
	}
}

// 排除目录自身的事件也必须滤掉：索引库每次查询都会改动 .mpm-data 目录条目，
// 漏过去会不停重置防抖，真正的代码变更永远下发不了
func TestFileWatcher_ShouldIgnoreSkipsExcludedDirsThemselves(t *testing.T) {
	w := &FileWatcher{}

	ignored := []string{
		".mpm-data", ".mpm-data/symbols.db", ".git", ".git/config",
		"src/bin", "src/bin/tool.go", "a.log", "Makefile",
	}
	for _, rel := range ignored {
		if !w.shouldIgnore(rel) {
			t.Errorf("shouldIgnore(%q) = false, want true", rel)
		}
	}

	kept := []string{"a.go", "alpha/added.go", "internal/tools/search_tools.go", "target.go", "AGENTS.md"}
	for _, rel := range kept {
		if w.shouldIgnore(rel) {
			t.Errorf("shouldIgnore(%q) = true, want false", rel)
		}
	}
}
