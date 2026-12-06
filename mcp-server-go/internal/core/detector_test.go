package core

import (
	"os"
	"path/filepath"
	"testing"
)

// mkProjectDir 建可通过 ValidateProjectPath 的临时目录。
// t.TempDir() 位于系统 Temp 下会被 sensitiveDirs 拦截，放 .git 走既有豁免条款。
func mkProjectDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeAnchor(t *testing.T, projectRoot, rootField string) string {
	t.Helper()
	dataDir := filepath.Join(projectRoot, DataDirName)
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	content := `{"project_root": "` + filepath.ToSlash(rootField) + `", "initialized_at": "2026-11-16T00:00:00Z"}`
	configPath := filepath.Join(dataDir, ProjectConfigFile)
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return configPath
}

// 锚点一致性校验：root 与锚点所在目录一致才有效（clone 携带/移动过的锚点视为无效）。
func TestValidateProjectConfigConsistency(t *testing.T) {
	root := mkProjectDir(t)

	t.Run("consistent anchor accepted", func(t *testing.T) {
		configPath := writeAnchor(t, root, root)
		if got := validateProjectConfig(configPath); filepath.Clean(got) != filepath.Clean(root) {
			t.Fatalf("want %s, got %q", root, got)
		}
	})

	t.Run("clone-carried anchor (root points elsewhere) rejected", func(t *testing.T) {
		other := mkProjectDir(t)
		configPath := writeAnchor(t, root, other) // 锚点在 root 下，root 字段却指向 other 机器路径
		if got := validateProjectConfig(configPath); got != "" {
			t.Fatalf("clone-carried anchor must be void, got %q", got)
		}
	})
}

// DetectProjectRoot 第一层 env：有效路径命中；不存在路径拒绝绑定（不 crash、不落后续层）。
func TestDetectProjectRootEnvTier(t *testing.T) {
	t.Run("valid env wins", func(t *testing.T) {
		dir := mkProjectDir(t)
		t.Setenv("MPM_PROJECT_ROOT", dir)
		root, source := DetectProjectRoot()
		if source != BindSourceEnv || filepath.Clean(root) != filepath.Clean(dir) {
			t.Fatalf("want (%s, env), got (%q, %q)", dir, root, source)
		}
	})

	t.Run("missing env path refuses to bind", func(t *testing.T) {
		t.Setenv("MPM_PROJECT_ROOT", filepath.Join(t.TempDir(), "nonexistent"))
		root, source := DetectProjectRoot()
		if root != "" || source != "" {
			t.Fatalf("missing env path must refuse binding, got (%q, %q)", root, source)
		}
	})
}

// looksLikeProjectRoot 只认 VCS 标识。
func TestLooksLikeProjectRootVCSOnly(t *testing.T) {
	dir := t.TempDir()
	if looksLikeProjectRoot(dir) {
		t.Fatal("plain dir must not look like a project root")
	}
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	if !looksLikeProjectRoot(dir) {
		t.Fatal("dir with .git must look like a project root")
	}
}
