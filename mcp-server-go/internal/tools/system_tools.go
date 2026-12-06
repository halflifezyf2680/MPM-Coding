package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mcp-server-go/internal/core"
	"mcp-server-go/internal/services"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	headerMemos         = "## 📝 Memos (%d)\n\n"
	memoContentMaxRunes = 240
	recallTotalMaxChars = 6000
)

type index_build_status struct {
	Status      string `json:"status"`
	Mode        string `json:"mode,omitempty"`
	ProjectRoot string `json:"project_root"`
	StartedAt   string `json:"started_at,omitempty"`
	FinishedAt  string `json:"finished_at,omitempty"`
	TotalFiles  int    `json:"total_files,omitempty"`
	ElapsedMs   int64  `json:"elapsed_ms,omitempty"`
	Error       string `json:"error,omitempty"`
}

type openCommandSpec struct {
	name string
	args []string
}

func indexStatusFile(projectRoot string) string {
	return filepath.Join(projectRoot, core.DataDirName, "index_status.json")
}

func writeIndexStatus(projectRoot string, st index_build_status) {
	st.ProjectRoot = projectRoot
	statusPath := indexStatusFile(projectRoot)
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmpPath := statusPath + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0644); err != nil {
		return
	}
	_ = os.Rename(tmpPath, statusPath)
}

func buildTimelineOpenCommands(goos string, target string) []openCommandSpec {
	switch goos {
	case "windows":
		// 关键修复：优先使用原生文件路径 + 系统文件关联（start / rundll32）。
		// 这样对带空格、中文、特殊字符的项目路径更可靠，不会因为 file:/// + msedge --app 参数传递问题
		// 而导致浏览器只打开主页（之前常见于非 MPM-Coding 项目的路径）。
		// msedge --app 模式容易吞掉复杂本地路径参数，降为最后回退。
		return []openCommandSpec{
			{name: "cmd", args: []string{"/c", "start", "", target}},
			{name: "cmd", args: []string{"/c", "rundll32", "url.dll,FileProtocolHandler", target}},
			// 旧策略保留作为最后兼容回退（某些 file: 场景或用户偏好）
			{name: "cmd", args: []string{"/c", "start", "", "msedge", fmt.Sprintf("--app=%s", target)}},
			{name: "cmd", args: []string{"/c", "start", "", target}},
		}
	case "darwin":
		return []openCommandSpec{
			{name: "open", args: []string{target}},
		}
	default:
		return []openCommandSpec{
			{name: "xdg-open", args: []string{target}},
			{name: "gio", args: []string{"open", target}},
		}
	}
}

func startTimelineTarget(target string) error {
	var failures []string
	for _, spec := range buildTimelineOpenCommands(runtime.GOOS, target) {
		cmd := exec.Command(spec.name, spec.args...)
		if err := cmd.Start(); err == nil {
			return nil
		} else {
			failures = append(failures, fmt.Sprintf("%s: %v", spec.name, err))
		}
	}
	return errors.New(strings.Join(failures, "; "))
}

// startAsyncIndexBuild 在后台构建索引，并在会话上记录构建状态供入口守卫拦截：
// 构建中与构建失败期间，索引类工具都不可用，直到显式重新 initialize_project。
func (sm *SessionManager) startAsyncIndexBuild(projectRoot string, ai *services.ASTIndexer, forceFull bool) {
	startedAt := time.Now()
	mode := "auto"
	if forceFull {
		mode = "full"
	}
	writeIndexStatus(projectRoot, index_build_status{
		Status:    "running",
		Mode:      mode,
		StartedAt: startedAt.Format(time.RFC3339),
	})

	sm.mu.Lock()
	sm.building = true
	sm.buildMode = mode
	sm.buildErr = ""
	sm.mu.Unlock()

	go func(root string, started time.Time) {
		var (
			result *services.IndexResult
			err    error
		)
		if forceFull {
			result, err = ai.IndexFull(root)
		} else {
			result, err = ai.Index(root)
		}

		sm.mu.Lock()
		sm.building = false
		sm.buildErr = ""
		if err != nil {
			sm.buildErr = err.Error()
		}
		sm.mu.Unlock()

		if err != nil {
			writeIndexStatus(root, index_build_status{
				Status:     "failed",
				Mode:       mode,
				StartedAt:  started.Format(time.RFC3339),
				FinishedAt: time.Now().Format(time.RFC3339),
				Error:      err.Error(),
			})
			return
		}

		writeIndexStatus(root, index_build_status{
			Status:     "success",
			Mode:       mode,
			StartedAt:  started.Format(time.RFC3339),
			FinishedAt: time.Now().Format(time.RFC3339),
			TotalFiles: result.TotalFiles,
			ElapsedMs:  result.ElapsedMs,
		})
	}(projectRoot, startedAt)
}

// InitArgs 初始化参数
type InitArgs struct {
	ProjectRoot    string `json:"project_root,omitempty" jsonschema:"description=项目根路径 (绝对路径，留空自动探测)"`
	ForceFullIndex bool   `json:"force_full_index,omitempty" jsonschema:"description=全量重建索引：重新解析全部文件并重连所有调用边（默认 false，按文件变化增量更新）"`
	SkipRules      bool   `json:"skip_rules,omitempty" jsonschema:"description=跳过AGENTS.md协议注入（上下文已有MPM协议时使用，默认false）"`
}

type SessionManager struct {
	Memory      *core.MemoryLayer
	ProjectRoot string
	Version     string // injected via ldflags at build time

	mu         sync.Mutex
	watcher    *services.FileWatcher
	staleFiles []string // watcher 回调写入，refreshIndex 消费
	building   bool     // initialize_project 启动的后台索引构建中
	buildMode  string   // 后台构建模式：auto / full
	buildErr   string   // 最近一次后台构建的失败原因；成功后清空
}

// indexBuildState 返回后台构建导致的不可用原因；空串表示没有构建在挡路。
func (sm *SessionManager) indexBuildState() string {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	switch {
	case sm.building:
		return fmt.Sprintf("⏳ 索引正在后台构建（mode=%s），暂时不可用。请稍后重试，或先用 index_status 查看进度。", sm.buildMode)
	case sm.buildErr != "":
		return fmt.Sprintf("❌ 上次索引构建失败：%s\n\n请重新调用 initialize_project(project_root=\"%s\", force_full_index=true) 重建索引。",
			sm.buildErr, sm.ProjectRoot)
	}
	return ""
}

// StartWatcher 启动文件监控，在 initialize_project 成功后调用；变更只登记到变更名单，查询时由 refreshIndex 消费
func (sm *SessionManager) StartWatcher(projectRoot string) {
	w, err := services.NewFileWatcher(projectRoot, services.WatcherConfig{
		DebounceMs: 2000,
		OnStale: func(changedFiles []string) {
			sm.mu.Lock()
			sm.staleFiles = append(sm.staleFiles, changedFiles...)
			sm.mu.Unlock()
		},
	})
	if err != nil {
		return // 监控启动失败不阻塞正常使用
	}
	if err := w.Start(); err != nil {
		return
	}
	sm.watcher = w
}

// StopWatcher 停止文件监控
func (sm *SessionManager) StopWatcher() {
	if sm.watcher != nil {
		sm.watcher.Stop()
		sm.watcher = nil
	}
}

// SystemRecallArgs 历史召回参数
type SystemRecallArgs struct {
	Keywords string `json:"keywords" jsonschema:"required,description=检索关键词"`
	Category string `json:"category,omitempty" jsonschema:"description=过滤类型 (开发/重构/避坑等)"`
	Limit    int    `json:"limit,omitempty" jsonschema:"default=8,description=返回条数(默认8，精而少)"`
}

// IndexStatusArgs 索引状态参数
type IndexStatusArgs struct {
	ProjectRoot string `json:"project_root" jsonschema:"description=可选项目根路径，留空时使用当前会话项目"`
}

// EnsureLanguagesArgs 下载 grammar 参数
type EnsureLanguagesArgs struct {
	ProjectRoot string `json:"project_root" jsonschema:"description=可选项目根路径，留空时使用当前会话项目"`
}

// RegisterSystemTools 注册系统工具
func RegisterSystemTools(s *server.MCPServer, sm *SessionManager, ai *services.ASTIndexer) {
	s.AddTool(mcp.NewTool("initialize_project",
		mcp.WithDescription(`initialize_project - 初始化项目环境与数据库

用途：
  为指定项目建立索引库并启动后台索引。索引类工具（code_search / project_map / flow_trace / code_impact）
  在项目未绑定、索引库缺失、或后台构建未完成时会直接拦截并提示调用本工具；它们不会自行重建索引。

参数：
  project_root (必填)
    项目根目录的绝对路径。如果留空，工具会尝试自动探测。
  force_full_index (可选)
    全量重建索引：重新解析全部文件并重连所有调用边，索引损坏时使用。
    默认 false，此时只按文件变化增量更新。
  skip_rules (可选)
    跳过 AGENTS.md 协议注入。默认 false。

说明：
  - 索引在后台构建，返回时未必就绪；就绪前索引类工具会被拦截，可用 index_status 查看进度。
  - 手动指定 project_root 时必须使用绝对路径。
  - 调用前先检查你的上下文/系统提示词中是否已包含 MPM 协议（如用户级
    AGENTS.md 已有 MPM 工具协议）。若已包含，传 skip_rules=true 避免项目级
    重复注入；若未包含，协议将注入项目根 AGENTS.md 顶部（marker 区段，
    幂等更新），客户端自动加载。

示例：
  initialize_project(project_root="D:/AI_Project/MyProject")
    -> 初始化指定路径的项目
  initialize_project(project_root="D:/AI_Project/MyProject", skip_rules=true)
    -> 上下文已有 MPM 协议，跳过项目级注入

触发词：
  "mpm 初始化", "mpm init"`),
		mcp.WithInputSchema[InitArgs](),
	), wrapInit(sm, ai))

	s.AddTool(mcp.NewTool("open_timeline",
		mcp.WithDescription(`open_timeline - 项目演进可视化界面

用途：
  生成并展示交互式时间线，可视化项目的开发历史和决策演进。

参数：
  无

说明：
  - 基于 memo 记录生成 project_timeline.html。
  - 会尝试自动在默认浏览器中打开生成的文件（Windows 下已加强空格/中文等路径的兼容性，优先使用系统文件关联）。

示例：
  open_timeline()
    -> 在浏览器中打开项目演进时间线

触发词：
  "mpm 时间线", "mpm timeline"`),
	), wrapOpenTimeline(sm))

	s.AddTool(mcp.NewTool("system_recall",
		mcp.WithDescription(`system_recall - 你的记忆回溯器 (少走弯路)

用途：
  【下手前推荐】想改某个功能，但不确定以前有没有类似的逻辑？或者怕踩到以前的坑？
  用此工具查一下记忆库，避免重复造轮子或重蹈覆辙。

参数策略：
  keywords (必填)
    想查什么就填什么：文件名/符号名（会匹配 path 列）、决策关键词、避坑现象；
    中文可直接写整句（服务端会拆 bigram），多词用空格/逗号分隔。
    known-facts 表会同时命中。
  
  category (可选)
    缩小范围：如 "避坑" / "开发" / "决策"

触发词：
  "mpm 召回", "mpm 历史", "mpm recall"`),
		mcp.WithInputSchema[SystemRecallArgs](),
	), wrapSystemRecall(sm))

	s.AddTool(mcp.NewTool("index_status",
		mcp.WithDescription(`index_status - 查看 AST 索引后台任务状态

用途：
  查询 initialize_project 启动的后台索引任务进度、心跳和数据库文件大小。

参数：
  project_root (可选)
    指定项目根路径。留空时使用当前会话项目。

返回：
  - status/mode/started_at/finished_at
  - heartbeat(processed/total)
  - symbols.db / symbols.db-wal / symbols.db-shm 文件大小

触发词：
  "mpm 索引状态", "mpm index status"`),
		mcp.WithInputSchema[IndexStatusArgs](),
	), wrapIndexStatus(sm))

	s.AddTool(mcp.NewTool("check_update",
		mcp.WithDescription(`check_update - 检查 MPM-Coding 新版本

用途:
  检查 GitHub Releases 是否有新版本, 提示用户手动更新。

参数: 无

触发词:
  "mpm 更新", "mpm update", "mpm check update"`),
), wrapCheckUpdate(sm))

	s.AddTool(mcp.NewTool("ensure_languages",
		mcp.WithDescription(`ensure_languages - 确保 tree-sitter grammar 已下载

用途：
  扫描项目文件扩展名，下载缺失的 tree-sitter grammar。通常在 initialize_project 时自动执行。

参数：
  project_root (可选)
    指定项目根路径。留空时使用当前会话项目。

触发词：
  "mpm 下载语法", "mpm ensure languages"`),
		mcp.WithInputSchema[EnsureLanguagesArgs](),
	), wrapEnsureLanguages(sm, ai))
}

func wrapInit(sm *SessionManager, ai *services.ASTIndexer) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args InitArgs
		if err := request.BindArguments(&args); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("参数格式错误： %v", err)), nil
		}

		root := args.ProjectRoot

		// 1. 危险路径过滤：拒绝可能导致路径漂移的输入
		dangerousRoots := []string{"", ".", "..", "/", "\\", "./", ".\\"}
		for _, d := range dangerousRoots {
			if root == d {
				root = "" // 强制触发自动探测
				break
			}
		}

		if root == "" {
			// 自动探测（三层信任链 env > anchor > cwd）
			root, _ = core.DetectProjectRoot()
		}

		if root == "" {
			return mcp.NewToolResultText("❌ 无法自动识别项目路径，请手动指定 project_root（需为绝对路径）。"), nil
		}

		// 1. 路径统一化 (Path Normalization)
		absRoot, err := filepath.Abs(root)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("路径解析失败： %v", err)), nil
		}

		absRoot = filepath.ToSlash(filepath.Clean(absRoot))
		if len(absRoot) > 1 && absRoot[1] == ':' {
			drive := strings.ToUpper(string(absRoot[0]))
			absRoot = drive + absRoot[1:]
		}

		// 2. 校验路径安全性
		if !core.ValidateProjectPath(absRoot) {
			return mcp.NewToolResultError(fmt.Sprintf("⛔ 敏感路径（系统或 IDE 目录），禁止在此初始化项目： %s", absRoot)), nil
		}

		// 3. 确保数据目录存在（自动处理迁移）
		dataDir, err := core.GetDataDir(absRoot)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("获取/创建数据目录失败： %v", err)), nil
		}

		// 4. 持久化项目配置
		configPath := filepath.Join(dataDir, core.ProjectConfigFile)
		configContent := fmt.Sprintf(`{
  "project_root": "%s",
  "initialized_at": "%s"
}`, absRoot, time.Now().Format(time.RFC3339))
		_ = os.WriteFile(configPath, []byte(configContent), 0644)

		// 5. 初始化记忆层
		mem, err := core.NewMemoryLayer(absRoot)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("初始化记忆层失败： %v", err)), nil
		}

		sm.Memory = mem
		sm.ProjectRoot = absRoot

	// 6. 植入 visualize_history.py (Timeline 生成脚本)：只在缺失时写入，不覆盖已有文件
	scriptPath := filepath.Join(absRoot, "visualize_history.py")
	if _, statErr := os.Stat(scriptPath); os.IsNotExist(statErr) {
		if err := os.WriteFile(scriptPath, []byte(VisualizeHistoryScript), 0644); err != nil {
			// 记录警告但不阻断（stdio MCP 服务器的 stdout 是协议流，日志只能走 stderr）
			fmt.Fprintf(os.Stderr, "[MCP-Go][WARN] Failed to inject visualize_history.py: %v\n", err)
		}
	}

		// 7. 将 MPM 协议注入 AGENTS.md 顶部（marker 区段，幂等），客户端自动加载，无需人工复制。
		// skip_rules：LLM 预判上下文已含 MPM 协议（如用户级 AGENTS.md）时跳过，避免双重注入稀释注意力。
		var rulesMsg string
		if args.SkipRules {
			rulesMsg = "\n\n[SKIP] 已按 skip_rules 跳过 AGENTS.md 协议注入（判定上下文已包含 MPM 协议）。若误判，重新初始化并省略该参数即可补注入。"
		} else {
			rulesMsg = "\n\n[NEW] MPM 协议已注入 AGENTS.md 顶部（marker 区段，重复初始化幂等更新，自定义规则请写在区段外）。"
			if err := injectProjectRules(absRoot); err != nil {
				rulesMsg = fmt.Sprintf("\n⚠️ MPM 协议注入 AGENTS.md 失败: %v", err)
			}
		}

		// 8. 重复初始化时先停掉旧项目的文件监听并清空它留下的陈旧文件，避免监听器泄漏与跨项目文件混入
		sm.StopWatcher()
		sm.mu.Lock()
		sm.staleFiles = nil
		sm.mu.Unlock()

		// 9. 异步启动索引，避免大项目初始化阻塞/超时。构建完成前索引类工具会被入口守卫拦截。
		sm.startAsyncIndexBuild(absRoot, ai, args.ForceFullIndex)
		// 10. 启动文件监控（懒更新：变更只登记 stale，查询时由入口守卫触发增量索引）
		sm.StartWatcher(absRoot)

		buildNote := "后台增量构建中"
		if args.ForceFullIndex {
			buildNote = "后台全量重建中（重新解析全部文件）"
		}
		indexStatus := fmt.Sprintf(
			"🚀 索引%s，尚未就绪；完成前索引类工具会被拦截，可用 index_status 查看进度（状态文件: %s）",
			buildNote, filepath.ToSlash(indexStatusFile(absRoot)),
		)

		return mcp.NewToolResultText(fmt.Sprintf("✅ 项目初始化已启动！\n\n项目目录: %s\n索引库: %s\nAST 索引: %s%s",
			absRoot, filepath.ToSlash(services.IndexDBPath(absRoot)), indexStatus, rulesMsg)), nil
	}
}

const (
	mpmRulesBeginMarker = "<!-- MPM_PROTOCOL_BEGIN: auto-managed by MPM, re-synced on initialize_project -->"
	mpmRulesEndMarker   = "<!-- MPM_PROTOCOL_END -->"
)

// mpmProtocolBody 是注入 AGENTS.md 的 MPM 协议正文（无首尾 marker）。
const mpmProtocolBody = `# MPM 强制协议

## 🚨 死规则 (违反即失败)

1. **改代码前** → 必须先 ` + "`code_search`" + ` 或 ` + "`project_map`" + ` 定位，严禁凭记忆改
2. **改代码后** → 必须立即 ` + "`memo`" + ` 记录
3. **准备改函数时** → 必须先 ` + "`code_impact`" + ` 分析谁在调用它
4. **code_search 失败** → 必须换词重试（同义词/缩写/驼峰变体），禁止放弃
5. **阅读业务流程时** → 优先使用 ` + "`flow_trace`" + `，禁止只看文件名凭感觉推断

---

## 🔧 工具使用时机

- **上下文出现指向过去的信号**（如用户催促进度、质疑方法、"我记得…"、"又…"，或你在重复处理同类问题）: 先 ` + "`system_recall`" + ` 查相关经验（fact 表与历史 memo 一起命中）
- **刚接手陌生项目且无任何代码线索 / 上下文过多需收敛注意力**: 使用 ` + "`project_map`" + ` / ` + "`flow_trace`" + `
- **刚接手项目 / 宏观探索**: 使用 ` + "`project_map`" + `
- **理解业务逻辑主链**: 使用 ` + "`flow_trace`" + `
- **找具体函数/类的定义**: 使用 ` + "`code_search`" + `
- **准备修改某函数**: 使用 ` + "`code_impact`" + `
- **代码改完了**: 使用 ` + "`memo`" + ` (SSOT)

---

## 🚫 禁止

- 禁止凭记忆修改代码
- 禁止 code_search 失败后直接放弃
- 禁止修改代码后不调用 memo
- 禁止并发调用工具

---

> 本区段由 MPM 在 initialize_project 时自动维护（marker 区段，重复初始化幂等更新）。
> 自定义规则请写在 MPM_PROTOCOL_END 标记之外。本协议适用于代码修改任务。
`

// injectProjectRules 将 MPM 协议作为 marker 区段注入项目根 AGENTS.md 顶部，
// 使客户端自动加载协议而无需人工复制。幂等：重复调用只替换 marker 区段，
// 区段外的既有内容（含其他工具维护的区块）保持不变。
func injectProjectRules(projectRoot string) error {
	agentsPath := filepath.Join(projectRoot, "AGENTS.md")
	existing, err := os.ReadFile(agentsPath)
	content := string(existing)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("读取 AGENTS.md 失败: %w", err)
	}

	block := mpmRulesBeginMarker + "\n" + mpmProtocolBody + mpmRulesEndMarker + "\n"

	var newContent string
	if begin := strings.Index(content, mpmRulesBeginMarker); begin >= 0 {
		// 已有区段：原位替换，区段前后内容不动。
		// END marker 缺失（被手删）时重建到文件尾部，避免吞掉后续内容的判断歧义。
		endOffset := len(content)
		if end := strings.Index(content, mpmRulesEndMarker); end >= begin {
			endOffset = end + len(mpmRulesEndMarker)
		}
		newContent = content[:begin] + block + content[endOffset:]
	} else if content == "" {
		newContent = block
	} else {
		// 首次注入：置于文件顶部，与既有内容空一行分隔。
		trimmed := strings.TrimLeft(content, "\n")
		newContent = block + "\n" + trimmed
	}

	tmpPath := agentsPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(newContent), 0644); err != nil {
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, agentsPath); err != nil {
		return fmt.Errorf("重命名失败: %w", err)
	}
	return nil
}

func wrapIndexStatus(sm *SessionManager) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_ = ctx

		var args IndexStatusArgs
		if err := request.BindArguments(&args); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("参数错误: %v", err)), nil
		}

		root := strings.TrimSpace(args.ProjectRoot)
		if root == "" {
			root = sm.ProjectRoot
		}
		if root == "" {
			return mcp.NewToolResultError("项目未初始化，请先执行 initialize_project 或传入 project_root"), nil
		}

		absRoot, err := filepath.Abs(root)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("路径解析失败: %v", err)), nil
		}
		absRoot = filepath.ToSlash(filepath.Clean(absRoot))

		result := map[string]interface{}{
			"project_root": absRoot,
		}

		statusPath := indexStatusFile(absRoot)
		result["status_file"] = filepath.ToSlash(statusPath)
		if raw, err := os.ReadFile(statusPath); err == nil {
			var status map[string]interface{}
			if err := json.Unmarshal(raw, &status); err == nil {
				result["index_status"] = status
			} else {
				result["index_status_raw"] = string(raw)
			}
		} else {
			result["index_status_error"] = err.Error()
		}

		heartbeatPath := filepath.Join(absRoot, core.DataDirName, "heartbeat")
		result["heartbeat_file"] = filepath.ToSlash(heartbeatPath)
		if raw, err := os.ReadFile(heartbeatPath); err == nil {
			var heartbeat map[string]interface{}
			if err := json.Unmarshal(raw, &heartbeat); err == nil {
				result["heartbeat"] = heartbeat
			} else {
				result["heartbeat_raw"] = string(raw)
			}
		} else {
			result["heartbeat_error"] = err.Error()
		}

		sizeMap := map[string]int64{}
		for _, name := range []string{"symbols.db", "symbols.db-wal", "symbols.db-shm"} {
			p := filepath.Join(absRoot, core.DataDirName, name)
			if st, err := os.Stat(p); err == nil {
				sizeMap[name] = st.Size()
			}
		}
		result["db_file_sizes"] = sizeMap

		rawOut, _ := json.MarshalIndent(result, "", "  ")
		return mcp.NewToolResultText(string(rawOut)), nil
	}
}

func wrapEnsureLanguages(sm *SessionManager, ai *services.ASTIndexer) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_ = ctx

		var args EnsureLanguagesArgs
		if err := request.BindArguments(&args); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("参数错误: %v", err)), nil
		}

		root := strings.TrimSpace(args.ProjectRoot)
		if root == "" {
			root = sm.ProjectRoot
		}
		if root == "" {
			return mcp.NewToolResultError("项目未初始化，请先执行 initialize_project 或传入 project_root"), nil
		}

		if err := ai.EnsureLanguages(root); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("grammar 下载失败: %v", err)), nil
		}

		return mcp.NewToolResultText("tree-sitter grammar 已就绪"), nil
	}
}

type githubRelease struct {
	TagName string `json:"tag_name"`
	HTMLURL string `json:"html_url"`
	Body    string `json:"body"`
}

func wrapCheckUpdate(sm *SessionManager) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_ = ctx

		localVer := sm.Version
		if localVer == "" || localVer == "dev" {
			return mcp.NewToolResultText("当前为开发版本 (dev), 无法检查更新。请使用正式 release 版本。"), nil
		}

		client := &http.Client{Timeout: 10 * time.Second}
		req, err := http.NewRequestWithContext(ctx, "GET",
			"https://api.github.com/repos/halflifezyf2680/MPM-Coding/releases/latest", nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("创建请求失败: %v", err)), nil
		}
		req.Header.Set("Accept", "application/vnd.github+json")

		resp, err := client.Do(req)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("网络请求失败: %v", err)), nil
		}
		defer resp.Body.Close()

		if resp.StatusCode != 200 {
			return mcp.NewToolResultError(fmt.Sprintf("GitHub API 返回 %d", resp.StatusCode)), nil
		}

		var release githubRelease
		if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("解析响应失败: %v", err)), nil
		}

		localClean := strings.TrimPrefix(localVer, "v")
		remoteClean := strings.TrimPrefix(release.TagName, "v")

		if localClean == remoteClean {
			return mcp.NewToolResultText("MPM-Coding is up to date! Current: " + localVer), nil
		}

		sep := string([]byte{10, 10})
		sep1 := string([]byte{10})
		msg := "New version available!" + sep +
			"Current: " + localVer + sep1 +
			"Latest: " + release.TagName + sep +
			"Download: " + release.HTMLURL + sep +
			"Please download and update manually."
		return mcp.NewToolResultText(msg), nil
	}
}


func wrapOpenTimeline(sm *SessionManager) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		root := sm.ProjectRoot
		if root == "" {
			return mcp.NewToolResultError("❌ 项目未初始化，请先调用 initialize_project"), nil
		}

		// 1. 定位脚本 (优先 scripts/, 其次 root)
		scriptPath := filepath.Join(root, "scripts", "visualize_history.py")
		if _, err := os.Stat(scriptPath); os.IsNotExist(err) {
			scriptPath = filepath.Join(root, "visualize_history.py")
			if _, err := os.Stat(scriptPath); os.IsNotExist(err) {
				return mcp.NewToolResultError(fmt.Sprintf("❌ 找不到生成脚本: %s (checked scripts/ and root)", "visualize_history.py")), nil
			}
		}

		// 2. 生成 HTML (Python)
		cmd := exec.Command("python", scriptPath)
		cmd.Dir = root
		output, err := cmd.CombinedOutput()
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("❌ 生成 Timeline 失败:\n%s\nOutput: %s", err, string(output))), nil
		}

		// 3. 定位 HTML
		htmlPath := filepath.Join(root, "project_timeline.html")
		if _, err := os.Stat(htmlPath); os.IsNotExist(err) {
			return mcp.NewToolResultError("❌ 脚本执行成功但未生成 project_timeline.html"), nil
		}

		// 4. 打开浏览器
		// 优先传递原生 OS 路径（而非 file:/// URL），配合 buildTimelineOpenCommands 的
		// start + rundll32 策略，对任意项目路径（空格/中文等）更可靠。
		// 仅在必要时才回退到 file URL。
		if err := startTimelineTarget(htmlPath); err != nil {
			// 回退尝试 file URL 版本（保留对旧行为的部分兼容）
			fileURL := "file:///" + filepath.ToSlash(htmlPath)
			if err2 := startTimelineTarget(fileURL); err2 == nil {
				return mcp.NewToolResultText(fmt.Sprintf("✅ Timeline 已生成并尝试打开。\n文件: %s", htmlPath)), nil
			}
			return mcp.NewToolResultText(fmt.Sprintf("⚠️ Timeline 已生成但无法自动打开。\n路径: %s\n错误: %v\n提示：请手动用浏览器打开该 HTML 文件，或检查默认浏览器关联。", htmlPath, err)), nil
		}

		return mcp.NewToolResultText(fmt.Sprintf("✅ Timeline 已生成并尝试打开。\n文件: %s", htmlPath)), nil
	}
}

func wrapSystemRecall(sm *SessionManager) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args SystemRecallArgs
		if err := request.BindArguments(&args); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("参数错误: %v", err)), nil
		}

		if sm.ProjectRoot == "" {
			return mcp.NewToolResultError("项目未初始化"), nil
		}

		// 1. 查询 Memos（历史修改记录）
		memos, err := sm.Memory.SearchMemos(ctx, args.Keywords, args.Category, args.Limit)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("检索 memos 失败: %v", err)), nil
		}

		// 2. 查询 fact 表（项目根 known-facts.md，直读热加载；空关键词不碰 fact）
		factSection := ""
		if strings.TrimSpace(args.Keywords) != "" {
			factSection = renderRecallFacts(sm.ProjectRoot, args.Keywords, args.Limit)
		}

		// 3. 检查是否有结果
		if len(memos) == 0 && factSection == "" {
			return mcp.NewToolResultText("未找到相关记录"), nil
		}

		// 4. 构建返回结果
		var sb strings.Builder
		sb.WriteString(factSection)

		// 输出 Memos：带来源（path/session）并受总预算约束。
		// 记忆的价值在于"能回跳到证据"；只给结论等于把追溯成本转嫁给模型。
		if len(memos) > 0 {
			sb.WriteString(fmt.Sprintf(headerMemos, len(memos)))
			omitted := 0
			truncated := 0
			for i, m := range memos {
				if sb.Len() >= recallTotalMaxChars {
					omitted = len(memos) - i
					break
				}
				content := strings.TrimSpace(m.Content)
				if r := []rune(content); len(r) > memoContentMaxRunes {
					content = string(r[:memoContentMaxRunes]) + "…"
					truncated++
				}
				line := fmt.Sprintf("- **[%d] %s** (%s) %s",
					m.ID, m.Timestamp.Format("2006-01-02 15:04"), m.Category, m.Act)
				if p := strings.TrimSpace(m.Path); p != "" && p != "-" {
					line += " `" + p + "`"
				}
				if m.SessionID.Valid && m.SessionID.String != "" {
					line += " s=" + shortSession(m.SessionID.String)
				}
				sb.WriteString(line + ": " + content + "\n")
			}
			if omitted > 0 {
				sb.WriteString(fmt.Sprintf("\n_（已达 %d 字预算，另有 %d 条未展开；缩小 keywords 或加 category 重查）_\n", recallTotalMaxChars, omitted))
			}
			if truncated > 0 {
				sb.WriteString(fmt.Sprintf("_（%d 条正文已截断至 %d 字）_\n", truncated, memoContentMaxRunes))
			}
		}

		return mcp.NewToolResultText(sb.String()), nil
	}
}

// shortSession 取会话号前 8 位，够定位且不占预算。
func shortSession(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
