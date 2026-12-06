package main

import (
	"fmt"
	"os"

	"mcp-server-go/internal/core"
	"mcp-server-go/internal/services"
	"mcp-server-go/internal/tools"

	"github.com/mark3labs/mcp-go/server"
)

var version = "dev"

func init() {
	os.Setenv("LANG", "zh_CN.UTF-8")
	os.Setenv("LC_ALL", "zh_CN.UTF-8")
}

func main() {
	sm := &tools.SessionManager{Version: version}
	ai := services.NewASTIndexer()

	// 🚀 [LifeCycle] 三层信任链定位并尝试绑定项目（env > anchor > cwd）
	projectRoot, source := core.DetectProjectRoot()
	if projectRoot != "" {
		fmt.Fprintf(os.Stderr, "[MCP-Go] 项目绑定: 来源=%s 根=%s\n", source, projectRoot)
		m, err := core.NewMemoryLayer(projectRoot)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[MCP-Go][ERROR] 记忆层初始化受阻: %v\n", err)
		} else {
			sm.Memory = m
			sm.ProjectRoot = projectRoot
			fmt.Fprintf(os.Stderr, "[MCP-Go] 记忆层（SSOT）就绪，目标库: %s\n", m.DBPath())
		}
	} else {
		fmt.Fprintf(os.Stderr, "[MCP-Go][WARN] 未绑定项目（无 MPM_PROJECT_ROOT/锚点/VCS cwd），写库工具将拒绝；可 initialize_project 显式绑定。\n")
	}

	// 注：HUD 自动启动已移至 initialize_project 工具，不再在 server 启动时触发

	// 启动 MCP Server (StdIO)
	s := server.NewMCPServer(
		"MyProjectManager-Go",
		version,
	)
	tools.RegisterSystemTools(s, sm, ai)   // 系统初始化
	tools.RegisterMemoryTools(s, sm)       // 备忘与检索
	tools.RegisterSearchTools(s, sm, ai)   // 项目地图与搜索
	tools.RegisterAnalysisTools(s, sm, ai) // 影响分析工具
	tools.RegisterHookTools(s, sm)         // 钩子工具
	tools.RegisterEnhanceTools(s, sm)      // 增强工具 (persona)

	fmt.Fprintf(os.Stderr, "[MCP-Go] MyProjectManager 正在启动...\n")

	if err := server.ServeStdio(s); err != nil {
		fmt.Fprintf(os.Stderr, "服务运行错误: %v\n", err)
		os.Exit(1)
	}
}
