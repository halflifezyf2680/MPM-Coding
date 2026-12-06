package tools

import (
	"errors"
	"fmt"
	"mcp-server-go/internal/services"
	"os"

	"github.com/mark3labs/mcp-go/mcp"
)

// requireIndexReady 是所有索引类工具的统一入口。
// 索引不可用就直接拦截并提示显式调用 initialize_project，工具内部不做静默重建；
// 可用则做一次增量刷新，保证结果基于最新代码。scope 只是结果过滤条件，不单独触发索引。
// 第一个返回值非 nil 表示本次调用被拦截；第二个返回值是刷新失败时的告警文本（结果可能基于旧索引）。
func requireIndexReady(sm *SessionManager, ai *services.ASTIndexer) (*mcp.CallToolResult, string) {
	if res := indexUnavailable(sm); res != nil {
		return res, ""
	}
	if err := sm.refreshIndex(ai); err != nil {
		if errors.Is(err, services.ErrIndexNotInitialized) {
			return indexUnavailable(sm), ""
		}
		return nil, fmt.Sprintf("⚠️ 索引刷新失败，以下结果可能基于旧索引：%v", err)
	}
	return nil, ""
}

// indexUnavailable 检查索引当前是否可用；不可用时返回拦截结果，可用返回 nil。
func indexUnavailable(sm *SessionManager) *mcp.CallToolResult {
	if sm.ProjectRoot == "" {
		cwd, _ := os.Getwd()
		return mcp.NewToolResultError(indexInitHint(cwd, "项目未绑定", ""))
	}
	if msg := sm.indexBuildState(); msg != "" {
		return mcp.NewToolResultError(msg)
	}
	if !services.HasUsableIndex(sm.ProjectRoot) {
		detail := fmt.Sprintf("索引库不存在或不可用: %s", services.IndexDBPath(sm.ProjectRoot))
		return mcp.NewToolResultError(indexInitHint(sm.ProjectRoot, "当前项目尚未建立索引", detail))
	}
	return nil
}

// indexInitHint 生成拦截提示：说明原因，并给出可直接执行的 initialize_project 调用。
func indexInitHint(projectRoot, reason, detail string) string {
	hint := fmt.Sprintf("❌ %s，索引类工具不可用。\n\n", reason)
	if detail != "" {
		hint += fmt.Sprintf("%s\n\n", detail)
	}
	hint += fmt.Sprintf("请先调用 initialize_project(project_root=\"%s\") 把项目初始化到当前工作目录，再重试。", projectRoot)
	return hint
}

// refreshIndex 增量刷新索引：先重解析文件监听器标记的变更文件，再按新鲜度窗口补一次全项目增量索引。
func (sm *SessionManager) refreshIndex(ai *services.ASTIndexer) error {
	sm.mu.Lock()
	files := sm.staleFiles
	sm.staleFiles = nil
	sm.mu.Unlock()

	if len(files) > 0 {
		if _, err := ai.IndexFiles(sm.ProjectRoot, files); err != nil {
			// 刷新失败的文件留在变更名单里，下次调用重试
			sm.mu.Lock()
			sm.staleFiles = append(files, sm.staleFiles...)
			sm.mu.Unlock()
			return err
		}
	}
	_, err := ai.EnsureFreshIndex(sm.ProjectRoot)
	return err
}
