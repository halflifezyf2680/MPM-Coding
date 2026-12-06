package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DataDirName is the canonical data directory name for MPM
	DataDirName = ".mpm-data"
	// LegacyDataDirName is the legacy data directory name (for migration)
	LegacyDataDirName = ".mcp-data"
	// ProjectConfigFile is the project configuration filename
	ProjectConfigFile = "project_config.json"
)

// 绑定信号来源（启动日志三要素之一）
const (
	BindSourceEnv    = "env"    // MPM_PROJECT_ROOT 显式声明（当下）
	BindSourceAnchor = "anchor" // project_config.json 锚点（历史声明的恢复）
	BindSourceCWD    = "cwd"    // 无任何声明时的约定兜底
)

// ProjectConfig represents the project configuration
type ProjectConfig struct {
	ProjectRoot   string `json:"project_root"`
	InitializedAt string `json:"initialized_at"`
}

// DetectProjectRoot 三层信任链定位项目根，返回 (root, source)。
// 设计度量衡：猜测归零——每个信号必须是声明或约定，不得是目录内容猜测。
//  1. env（当下声明）：MPM_PROJECT_ROOT 唯一显式通道；指向不存在路径→拒绝绑定（fail-fast）。
//  2. anchor（历史声明的恢复）：cwd 向上搜 initialize_project 写过的锚点，
//     校验 root 与锚点所在目录一致（clone 携带的跨机器锚点视为无效）。
//  3. cwd（约定兜底）：信任客户端把项目根设为 cwd 的约定，VCS 标识作最后一道统计性网。
//
// 未绑定返回 ("", "")，调用方以 initialize_project 显式接手。
func DetectProjectRoot() (string, string) {
	// 第一层 env。显式声明指向坏路径时整体拒绝绑定（fail-fast，不降级）：
	// 过期的永久 env（如 shell profile 里的 export）若降级到 cwd 会静默绑到别的项目。
	if v := strings.TrimSpace(os.Getenv("MPM_PROJECT_ROOT")); v != "" {
		abs, err := filepath.Abs(v)
		if err == nil && ValidateProjectPath(abs) {
			return abs, BindSourceEnv
		}
		fmt.Fprintf(os.Stderr, "[MPM][ERROR] MPM_PROJECT_ROOT=%s 路径非法或不存在，拒绝绑定（可 initialize_project 显式指定）\n", v)
		return "", ""
	}

	// 第二层 anchor
	cwd, _ := os.Getwd()
	if root := findProjectRootByAnchor(cwd); root != "" {
		return root, BindSourceAnchor
	}

	// 第三层 cwd
	if cwd != "" {
		if abs, err := filepath.Abs(cwd); err == nil && ValidateProjectPath(abs) && looksLikeProjectRoot(abs) {
			return abs, BindSourceCWD
		}
	}

	return "", ""
}

// findProjectRootByAnchor 从指定路径向上搜索 .mpm-data/project_config.json
// 如果找到，返回包含该目录的父目录作为项目根
func findProjectRootByAnchor(startPath string) string {
	current, err := filepath.Abs(startPath)
	if err != nil {
		return ""
	}

	for {
		// 优先检查新目录名
		configPath := filepath.Join(current, DataDirName, ProjectConfigFile)
		if _, err := os.Stat(configPath); err == nil {
			// 验证配置文件
			if root := validateProjectConfig(configPath); root != "" {
				return root
			}
			fmt.Fprintf(os.Stderr, "[MPM][WARN] 锚点校验失败(root 与锚点所在目录不一致或路径无效)，视为无锚点: %s\n", configPath)
		}

		// 兼容旧目录名（仅当新目录不存在时）
		legacyConfigPath := filepath.Join(current, LegacyDataDirName, ProjectConfigFile)
		if _, err := os.Stat(legacyConfigPath); err == nil {
			if root := validateProjectConfig(legacyConfigPath); root != "" {
				return root
			}
			fmt.Fprintf(os.Stderr, "[MPM][WARN] 锚点校验失败(root 与锚点所在目录不一致或路径无效)，视为无锚点: %s\n", legacyConfigPath)
		}

		// 向上一级
		parent := filepath.Dir(current)
		if parent == current {
			// 已到达根目录
			break
		}
		current = parent
	}

	return ""
}

// validateProjectConfig 验证并读取项目配置。
// 一致性校验：锚点内 root 必须与锚点文件所在的项目目录一致——
// clone 携带的跨机器锚点（root 指向原机器路径）与移动过的项目目录均视为无效锚点。
func validateProjectConfig(configPath string) string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}

	var config ProjectConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return ""
	}

	if config.ProjectRoot != "" {
		abs, err := filepath.Abs(config.ProjectRoot)
		expectedRoot := filepath.Dir(filepath.Dir(configPath)) // <root>/.mpm-data/project_config.json
		if err == nil && ValidateProjectPath(abs) && filepath.Clean(abs) == filepath.Clean(expectedRoot) {
			return abs
		}
	}

	return ""
}

// looksLikeProjectRoot 检查路径是否看起来像真正的项目根目录。
// 只认 VCS 强标识（.git/.svn/.hg）：构建文件（package.json 等）弱信号不触发启动期
// 静默绑定——客户端工作目录可能恰好含构建文件（DSH profile 目录曾因此被误绑），
// 且旧清单含 .mpm-data 自指，误绑建的 .mpm-data 会使假根永久"像项目"。
// 无 VCS 的项目用 initialize_project 显式写锚点后由第 1/2 步锚点探测接手。
func looksLikeProjectRoot(path string) bool {
	vcsMarkers := []string{".git", ".svn", ".hg"}
	for _, marker := range vcsMarkers {
		markerPath := filepath.Join(path, marker)
		if _, err := os.Stat(markerPath); err == nil {
			return true
		}
	}

	return false
}

// GetDataDir 获取项目的数据目录路径（返回绝对路径）
// 如果 legacy 目录存在但新目录不存在，会自动迁移
func GetDataDir(projectRoot string) (string, error) {
	absRoot, err := filepath.Abs(projectRoot)
	if err != nil {
		return "", err
	}

	newDir := filepath.Join(absRoot, DataDirName)
	legacyDir := filepath.Join(absRoot, LegacyDataDirName)

	// 检查新目录是否存在
	if _, err := os.Stat(newDir); err == nil {
		return newDir, nil
	}

	// 检查旧目录是否存在，需要迁移
	if _, err := os.Stat(legacyDir); err == nil {
		// 执行迁移
		if err := migrateDataDir(legacyDir, newDir); err != nil {
			// 迁移失败，返回旧目录（降级）
			fmt.Fprintf(os.Stderr, "[MPM][WARN] 迁移 %s -> %s 失败: %v，继续使用旧目录\n", legacyDir, newDir, err)
			return legacyDir, nil
		}
		fmt.Fprintf(os.Stderr, "[MPM][INFO] 已迁移 %s -> %s\n", legacyDir, newDir)
		return newDir, nil
	}

	// 都不存在，创建新目录
	if err := os.MkdirAll(newDir, 0755); err != nil {
		return "", err
	}
	return newDir, nil
}

// migrateDataDir 迁移旧数据目录到新目录
// 在 Windows 上使用 rename 可能失败（跨卷/锁定），改用 copy + 保留旧目录
func migrateDataDir(src, dst string) error {
	// 目标目录的父目录必须存在
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}

	// 尝试直接重命名（最快，同一文件系统）
	if err := os.Rename(src, dst); err == nil {
		return nil
	}

	// rename 失败，使用复制方式
	if err := copyDir(src, dst); err != nil {
		return err
	}

	// 复制成功后保留旧目录，添加 README 说明
	readmePath := filepath.Join(src, "MIGRATED.txt")
	readmeContent := fmt.Sprintf(`MPM Data Directory Migration Notice
===================================
Date: %s

This directory has been migrated to: %s

The new canonical data directory name is ".mpm-data/".
You can safely delete this legacy ".mcp-data/" directory after verifying the migration.
`, time.Now().Format(time.RFC3339), dst)
	_ = os.WriteFile(readmePath, []byte(readmeContent), 0644)

	return nil
}

// copyDir 递归复制目录
func copyDir(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(dst, srcInfo.Mode()); err != nil {
		return err
	}

	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())

		if entry.IsDir() {
			if err := copyDir(srcPath, dstPath); err != nil {
				return err
			}
		} else {
			// 复制文件
			data, err := os.ReadFile(srcPath)
			if err != nil {
				return err
			}
			if err := os.WriteFile(dstPath, data, 0644); err != nil {
				return err
			}
		}
	}

	return nil
}

// ValidateProjectPath 验证路径是否安全且合法
func ValidateProjectPath(path string) bool {
	if path == "" || path == "Unknown" {
		return false
	}

	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}

	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return false
	}

	// 0. 基础过滤：绝对禁止直接在盘符根目录 (如 D:\, C:\) 创建项目
	// 如果路径等于其体积标识（如 C:\），则拒绝
	if abs == filepath.VolumeName(abs)+string(filepath.Separator) {
		return false
	}

	pLow := strings.ToLower(abs)

	// 1. 严格系统禁区
	systemTraps := []string{"c:\\windows", "system32", "program files", "programdata", "users\\all users"}
	for _, trap := range systemTraps {
		if strings.Contains(pLow, trap) {
			return false
		}
	}

	// 2. 严格排除 IDE 运行时目录、应用数据区、临时目录等容器环境
	ideTraps := []string{"antigravity", "kiro", "vscode", "cursor", "claude", "windsurf", "pycharm", "intellij"}
	for _, trap := range ideTraps {
		if strings.Contains(pLow, trap) {
			return false
		}
	}

	sensitiveDirs := []string{"appdata", "local/programs", "local\\programs", "application data", "temp", "prefetch"}
	for _, sd := range sensitiveDirs {
		if strings.Contains(pLow, sd) {
			// 除非明确包含 .git 标记
			if _, err := os.Stat(filepath.Join(abs, ".git")); err != nil {
				return false
			}
		}
	}

	return true
}
