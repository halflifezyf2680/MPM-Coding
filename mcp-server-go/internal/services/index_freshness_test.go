package services

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// 索引库缺失时必须在碰到索引器之前就返回错误，不得静默重建（二进制路径故意不存在）
func TestEnsureFreshIndex_MissingIndexIsNotSilentlyRebuilt(t *testing.T) {
	ai := NewASTIndexerAt("definitely-not-a-real-indexer-binary")
	root := t.TempDir()

	if _, err := ai.EnsureFreshIndex(root); !errors.Is(err, ErrIndexNotInitialized) {
		t.Fatalf("Expected ErrIndexNotInitialized, got %v", err)
	}
	if HasUsableIndex(root) {
		t.Fatalf("HasUsableIndex should be false for a project without index db")
	}
	if _, err := os.Stat(IndexDBPath(root)); !os.IsNotExist(err) {
		t.Fatalf("an intercepted call must not create the index db, stat err = %v", err)
	}
}

func TestPathWithinScope(t *testing.T) {
	root := t.TempDir()
	abs := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }

	cases := []struct {
		file  string
		scope string
		want  bool
	}{
		{"a/b/c.go", "a/b", true},
		{"a/b/c.go", "a", true},
		{"a/b/c.go", "a/bb", false},    // 路径段边界：a/bb 不是 a/b 的上级
		{"a/xb/c.go", "a/x", false},    // 尾部相同前缀的兄弟目录不算
		{"a/b/c.go", "a/b/c.go", true}, // scope 可以精确到单个文件
		{"a/b/c.go", "", true},
		{"a/b/c.go", "b", false},   // 不是项目根下的相对路径
		{"a/b/c.go", "A/B", false}, // 区分大小写，与索引器的判定一致
		{"a/b/c.go", "a/_", false}, // _ 不是通配符
	}
	for _, tc := range cases {
		if got := PathWithinScope(root, abs(tc.file), tc.scope); got != tc.want {
			t.Errorf("PathWithinScope(%q, %q) = %v, want %v", tc.file, tc.scope, got, tc.want)
		}
	}

	// 项目外的文件永远不算在 scope 内
	outside := filepath.Join(filepath.Dir(root), "elsewhere", "a", "b.go")
	if PathWithinScope(root, outside, "a") {
		t.Errorf("file outside the project root must not match scope")
	}
}
