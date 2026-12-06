package tools

import (
	"context"
	"fmt"
	"mcp-server-go/internal/core"
	"mcp-server-go/internal/services"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ImpactArgs 影响分析参数
type ImpactArgs struct {
	SymbolName string `json:"symbol_name" jsonschema:"required,description=要分析的符号名 (函数名或类名)"`
	Direction  string `json:"direction" jsonschema:"default=backward,enum=backward,enum=forward,enum=both,description=分析方向"`
}

// ProjectMapArgs 项目地图参数
type ProjectMapArgs struct {
	Scope string `json:"scope" jsonschema:"description=限定范围 (项目内相对目录路径，留空=整个项目)"`
	Level string `json:"level" jsonschema:"default=symbols,enum=structure,enum=symbols,description=视图层级"`
}

// FlowTraceArgs 业务流程追踪参数
type FlowTraceArgs struct {
	SymbolName string `json:"symbol_name" jsonschema:"description=函数名、类名或文件路径。支持以下格式：函数名如 handleRequest；文件路径如 internal/tools/analysis.go；路径+函数如 internal/tools/analysis.go:handleRequest。系统自动识别类型"`
	Scope      string `json:"scope" jsonschema:"description=只在该目录内查找入口并追踪调用关系（项目内相对路径，如 internal/services）。留空表示整个项目"`
	Direction  string `json:"direction" jsonschema:"default=both,enum=backward,enum=forward,enum=both,description=追踪方向"`
	Mode       string `json:"mode" jsonschema:"default=brief,enum=brief,enum=standard,enum=deep,description=输出层级"`
	MaxNodes   int    `json:"max_nodes" jsonschema:"default=40,description=输出节点上限"`
}

// RegisterAnalysisTools 注册分析类工具
func RegisterAnalysisTools(s *server.MCPServer, sm *SessionManager, ai *services.ASTIndexer) {
	s.AddTool(mcp.NewTool("code_impact",
		mcp.WithDescription(`code_impact - 改动风险报警

用途：
  基于静态索引提示明显上游/下游风险点；用于改前优先检查，不是完整影响范围证明

参数：
  symbol_name (必填)
    要分析的符号名（函数名或类名），区分大小写
    同名符号有多处时，用 "文件路径:符号名" 精确指定，如 "internal/tools/a.go:handle"
    注意：必须是精确的代码符号，不支持字符串搜索；查不到时返回定义位置或相近符号
  
  direction (默认: backward)
    - backward: 谁调用了我（影响上游）
    - forward: 我调用了谁（影响下游）
    - both: 双向分析

返回：
  - 风险等级（low/medium/high）
  - 明显风险点列表（前10个）
  - 间接风险线索数量
  - 改前优先检查锚点

示例：
  code_impact(symbol_name="Login", direction="backward")
    -> 分析谁在调用 Login 函数

触发词：
  "mpm 影响", "mpm 依赖", "mpm impact"`),
		mcp.WithInputSchema[ImpactArgs](),
	), wrapImpact(sm, ai))

	s.AddTool(mcp.NewTool("project_map",
		mcp.WithDescription(`project_map - 项目导航仪（不知道代码在哪时用）

用途：
  宏观视角：当你迷路了，或不知道该改哪个文件时，用我获取项目导航锚点。

参数速查：
  level     symbols|structure（默认 symbols）
  scope     项目内相对目录（留空=整个项目）

⚠️ 注意：scope 是相对路径，如 "internal/services"，不要填绝对路径。

调用示例：
  { "level": "structure" }
  { "level": "symbols", "scope": "internal/core" }

触发词：
  "mpm 地图", "mpm 结构", "mpm map"`),
		mcp.WithInputSchema[ProjectMapArgs](),
	), wrapProjectMap(sm, ai))

	s.AddTool(mcp.NewTool("flow_trace",
		mcp.WithDescription(`flow_trace - 业务流程追踪(文件/函数)

用途:
  给 LLM 建立代码阅读候选主链: 先定位入口锚点, 再看上下游候选依赖, 按关键节点顺序阅读源码。

参数:
  symbol_name  函数名、类名或文件路径, 系统自动识别
  scope        只在该目录内查找入口并追踪调用关系(大项目建议填), 例如 "internal/services"
  direction    both|forward|backward(默认 both)
  mode         brief|standard|deep(默认 brief)
  max_nodes    输出节点上限(默认 40)

触发词:
  "mpm 流程", "mpm flow"`),
		mcp.WithInputSchema[FlowTraceArgs](),
	), wrapFlowTrace(sm, ai))
}

type flowTraceSnapshot struct {
	Node        *services.Node
	Forward     *services.ImpactResult
	Backward    *services.ImpactResult
	Direction   string
	Score       float64
	NodeKind    string
	ExternalIn  int
	ExternalOut int
	InternalIn  int
	InternalOut int
	SideEffects []string
	Stages      []string
}

// sameNameLine 同名定义提示；目标没有歧义时返回空串
func (s *flowTraceSnapshot) sameNameLine() string {
	res := s.Backward
	if res == nil {
		res = s.Forward
	}
	if res == nil || res.SameNameCount == 0 {
		return ""
	}
	return fmt.Sprintf("- ⚠️ 同名定义还有 %d 处，这里只追踪上面这一处：%s。要追踪别的定义，用 `文件路径:符号名` 或 `scope` 指定。\n",
		res.SameNameCount, sameNameSites(res.SameNameDefs))
}

func normalizeFlowMode(mode string) string {
	m := strings.ToLower(strings.TrimSpace(mode))
	switch m {
	case "brief", "standard", "deep":
		return m
	default:
		return "brief"
	}
}

// parseFlowTraceTarget 智能解析 flow_trace 的 symbol_name 参数。
// 支持三种输入格式，自动拆分：
//   - 纯符号名：  "handleRequest"         → symbol="handleRequest", file=""
//   - 纯文件路径："internal/tools/a.go"   → symbol="", file="internal/tools/a.go"
//   - 路径+符号："internal/tools/a.go:handleRequest" → symbol="handleRequest", file="internal/tools/a.go"
func parseFlowTraceTarget(raw string) (symbol, filePath string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}

	// Case 1: path:symbol format (e.g. "internal/tools/a.go:handleRequest")
	if idx := strings.LastIndex(raw, ":"); idx > 0 {
		left := raw[:idx]
		right := raw[idx+1:]
		// Validate: left looks like a file path (has / or .), right looks like a symbol
		if (strings.Contains(left, "/") || strings.Contains(left, ".")) && !strings.Contains(right, "/") {
			return right, left
		}
	}

	// Case 2: looks like a file path (has extension with / or just .go/.py/.ts etc)
	if strings.Contains(raw, "/") || hasCodeExtension(raw) {
		return "", raw
	}

	// Case 3: pure symbol name
	return raw, ""
}

func hasCodeExtension(s string) bool {
	exts := []string{".go", ".py", ".ts", ".js", ".rs", ".java", ".c", ".cpp", ".h", ".tsx", ".jsx", ".css", ".html"}
	lower := strings.ToLower(s)
	for _, ext := range exts {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func flowNodeKind(nodeType string) string {
	t := strings.ToLower(strings.TrimSpace(nodeType))
	if t == "" {
		return "callable"
	}
	callableTypes := map[string]bool{
		"function":  true,
		"method":    true,
		"func":      true,
		"procedure": true,
		"lambda":    true,
	}
	typeTypes := map[string]bool{
		"class":     true,
		"struct":    true,
		"interface": true,
		"enum":      true,
		"type":      true,
	}
	if callableTypes[t] {
		return "callable"
	}
	if typeTypes[t] {
		return "type"
	}
	if strings.Contains(t, "module") || strings.Contains(t, "package") || strings.Contains(t, "namespace") {
		return "module"
	}
	return "other"
}

func flowKindPriority(kind string) int {
	switch kind {
	case "callable":
		return 0
	case "type":
		return 1
	case "module":
		return 2
	default:
		return 3
	}
}

func buildCriticalPaths(entry string, upNames []string, downNames []string, limit int) []string {
	if limit <= 0 {
		limit = 3
	}
	paths := make([]string, 0, limit)
	seen := make(map[string]bool)

	push := func(path string) {
		p := strings.TrimSpace(path)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		paths = append(paths, p)
	}

	if len(upNames) > 0 && len(downNames) > 0 {
		push(fmt.Sprintf("%s -> %s -> %s", upNames[0], entry, downNames[0]))
	}
	for _, up := range upNames {
		push(fmt.Sprintf("%s -> %s", up, entry))
		if len(paths) >= limit {
			break
		}
	}
	for _, down := range downNames {
		push(fmt.Sprintf("%s -> %s", entry, down))
		if len(paths) >= limit {
			break
		}
	}

	if len(paths) > limit {
		return paths[:limit]
	}
	return paths
}

func impactDirectCount(r *services.ImpactResult) int {
	if r == nil {
		return 0
	}
	return len(r.DirectCallers)
}

func impactIndirectCount(r *services.ImpactResult) int {
	if r == nil {
		return 0
	}
	return len(r.IndirectCallers)
}

func callerNames(items []services.CallerInfo, limit int) []string {
	out := make([]string, 0, limit)
	for _, c := range pickCallers(items, limit) {
		name := c.Node.Name
		if strings.TrimSpace(name) == "" {
			name = c.Node.QualifiedName
		}
		if strings.TrimSpace(name) == "" {
			name = c.Node.ID
		}
		if strings.TrimSpace(name) == "" {
			continue
		}
		out = append(out, name)
	}
	return out
}

func mergeUniqueStrings(items ...[]string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0)
	for _, arr := range items {
		for _, s := range arr {
			v := strings.TrimSpace(s)
			if v == "" || seen[v] {
				continue
			}
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func detectSideEffects(node *services.Node, related []services.CallerInfo) []string {
	if node == nil {
		return nil
	}

	// ========== 333（证据优先）：Phase 1 - 收集调用证据 ==========
	callEvidence := make(map[string]bool)
	normalizeCall := func(callee string) string {
		// 规整化：转小写、去前缀路径（取最后一部分）
		parts := strings.FieldsFunc(strings.ToLower(callee), func(r rune) bool {
			return r == '.' || r == '/' || r == ':'
		})
		if len(parts) > 0 {
			return parts[len(parts)-1]
		}
		return strings.ToLower(callee)
	}

	// 从 node.Calls 收集
	for _, callee := range node.Calls {
		callEvidence[normalizeCall(callee)] = true
	}
	// 从 related 节点的 Calls 收集
	for _, r := range related {
		for _, callee := range r.Node.Calls {
			callEvidence[normalizeCall(callee)] = true
		}
	}

	// ========== Phase 2 - 证据匹配（优先级高于启发式）==========
	evidenceScores := map[string]int{
		"filesystem": 0,
		"database":   0,
		"network":    0,
		"process":    0,
		"state":      0,
	}

	// 证据匹配规则（强信号，得分高）
	for callee := range callEvidence {
		// filesystem evidence
		if strings.Contains(callee, "readfile") || strings.Contains(callee, "writefile") ||
			strings.Contains(callee, "openfile") || strings.Contains(callee, "create") ||
			strings.Contains(callee, "mkdir") || strings.Contains(callee, "remove") ||
			strings.Contains(callee, "rename") || strings.Contains(callee, "stat") ||
			strings.Contains(callee, "chmod") || strings.Contains(callee, "chown") ||
			strings.Contains(callee, "os.open") || strings.Contains(callee, "ioutil") {
			evidenceScores["filesystem"] += 10
		}

		// database evidence（注意避免 process 的 Exec）
		if strings.Contains(callee, "query") || strings.Contains(callee, "begin") ||
			strings.Contains(callee, "commit") || strings.Contains(callee, "rollback") ||
			strings.Contains(callee, "insert") || strings.Contains(callee, "sqltransaction") ||
			strings.Contains(callee, "db.exec") || strings.Contains(callee, "db.query") ||
			strings.Contains(callee, "stmt.exec") || strings.Contains(callee, "stmt.query") {
			evidenceScores["database"] += 10
		}

		// network evidence
		if strings.Contains(callee, "listen") || strings.Contains(callee, "dial") ||
			strings.Contains(callee, "serve") || strings.Contains(callee, "request") ||
			strings.Contains(callee, "response") || strings.Contains(callee, "http") ||
			strings.Contains(callee, "grpc") || strings.Contains(callee, "websocket") ||
			strings.Contains(callee, "connect") || strings.Contains(callee, "net.dial") {
			evidenceScores["network"] += 10
		}

		// process evidence（避免与 DB 的 Exec 冲突，要求更强证据）
		if strings.Contains(callee, "command") || strings.Contains(callee, "startprocess") ||
			strings.Contains(callee, "spawn") || strings.Contains(callee, "fork") ||
			strings.Contains(callee, "kill") || strings.Contains(callee, "wait") ||
			strings.Contains(callee, "exec.command") || strings.Contains(callee, "os.exec") {
			evidenceScores["process"] += 10
		}

		// state evidence（设更高阈值，避免泛化）
		if strings.Contains(callee, "lock") || strings.Contains(callee, "unlock") ||
			strings.Contains(callee, "mutex") || strings.Contains(callee, "atomic") ||
			strings.Contains(callee, "cache") || strings.Contains(callee, "session") {
			evidenceScores["state"] += 8
		}
	}

	// 检查是否有证据命中
	hasEvidence := false
	for _, score := range evidenceScores {
		if score >= 10 {
			hasEvidence = true
			break
		}
	}

	// ========== Phase 3 - 返回结果（仅 evidence，奥卡姆剃刀：无证据则返回空）==========
	if !hasEvidence {
		return nil
	}

	types := make([]string, 0, 5)
	if evidenceScores["filesystem"] >= 10 {
		types = append(types, "filesystem[evidence]")
	}
	if evidenceScores["database"] >= 10 {
		types = append(types, "database[evidence]")
	}
	if evidenceScores["network"] >= 10 {
		types = append(types, "network[evidence]")
	}
	if evidenceScores["process"] >= 10 {
		types = append(types, "process[evidence]")
	}
	if evidenceScores["state"] >= 10 {
		types = append(types, "state[evidence]")
	}
	return mergeUniqueStrings(types)
}

func detectStages(node *services.Node, related []services.CallerInfo) []string {
	if node == nil {
		return nil
	}
	bags := []string{node.Name, node.QualifiedName}
	for _, c := range related {
		bags = append(bags, c.Node.Name, c.Node.QualifiedName)
	}
	joined := strings.ToLower(strings.Join(bags, " "))

	stages := make([]string, 0, 6)
	if strings.Contains(joined, "init") || strings.Contains(joined, "setup") || strings.Contains(joined, "new") || strings.Contains(joined, "bootstrap") || strings.Contains(joined, "load") {
		stages = append(stages, "init")
	}
	if strings.Contains(joined, "validate") || strings.Contains(joined, "check") || strings.Contains(joined, "verify") || strings.Contains(joined, "guard") {
		stages = append(stages, "validate")
	}
	if strings.Contains(joined, "run") || strings.Contains(joined, "process") || strings.Contains(joined, "handle") || strings.Contains(joined, "execute") || strings.Contains(joined, "build") || strings.Contains(joined, "index") {
		stages = append(stages, "execute")
	}
	if strings.Contains(joined, "query") || strings.Contains(joined, "search") || strings.Contains(joined, "map") || strings.Contains(joined, "trace") || strings.Contains(joined, "analyze") {
		stages = append(stages, "query")
	}
	if strings.Contains(joined, "save") || strings.Contains(joined, "write") || strings.Contains(joined, "insert") || strings.Contains(joined, "commit") || strings.Contains(joined, "persist") {
		stages = append(stages, "persist")
	}
	return mergeUniqueStrings(stages)
}

func pickCallers(items []services.CallerInfo, limit int) []services.CallerInfo {
	if limit <= 0 {
		limit = 10
	}
	seen := make(map[string]bool)
	out := make([]services.CallerInfo, 0, limit)
	for _, c := range items {
		id := c.Node.ID
		if id == "" {
			id = c.Node.QualifiedName
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, c)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// buildFlowSnapshot 为入口节点构建上下游快照。
// 追踪时带上"文件:符号"提示，保证分析的就是这里定位到的符号（同名符号不会串）；
// scope 非空时只在落在该目录内的子图上追踪。
func buildFlowSnapshot(ai *services.ASTIndexer, projectRoot string, node *services.Node, direction, scope string) (*flowTraceSnapshot, error) {
	if node == nil {
		return nil, fmt.Errorf("入口符号为空")
	}
	query := node.Name
	if rel, err := filepath.Rel(projectRoot, node.FilePath); err == nil {
		query = filepath.ToSlash(rel) + ":" + node.Name
	}

	s := &flowTraceSnapshot{Node: node, Direction: direction, NodeKind: flowNodeKind(node.NodeType)}
	needForward := direction == "forward" || direction == "both"
	needBackward := direction == "backward" || direction == "both"

	if needForward {
		forward, err := ai.Analyze(projectRoot, query, "forward", scope)
		if err != nil {
			return nil, err
		}
		s.Forward = forward
	}
	if needBackward {
		backward, err := ai.Analyze(projectRoot, query, "backward", scope)
		if err != nil {
			return nil, err
		}
		s.Backward = backward
	}

	forwardDirect := 0
	forwardIndirect := 0
	backwardDirect := 0
	backwardIndirect := 0
	complexity := 0.0

	if s.Forward != nil {
		forwardDirect = len(s.Forward.DirectCallers)
		forwardIndirect = len(s.Forward.IndirectCallers)
		complexity = s.Forward.ComplexityScore
	}
	if s.Backward != nil {
		backwardDirect = len(s.Backward.DirectCallers)
		backwardIndirect = len(s.Backward.IndirectCallers)
		if complexity == 0 {
			complexity = s.Backward.ComplexityScore
		}
	}

	if s.Backward != nil {
		for _, c := range s.Backward.DirectCallers {
			if strings.TrimSpace(c.Node.FilePath) != "" && c.Node.FilePath != node.FilePath {
				s.ExternalIn++
			} else {
				s.InternalIn++
			}
		}
	}
	if s.Forward != nil {
		for _, c := range s.Forward.DirectCallers {
			if strings.TrimSpace(c.Node.FilePath) != "" && c.Node.FilePath != node.FilePath {
				s.ExternalOut++
			} else {
				s.InternalOut++
			}
		}
	}

	if complexity > 40 {
		complexity = 40
	}
	s.Score = float64(
		s.ExternalIn*50+
			s.ExternalOut+
			backwardDirect*8+
			backwardIndirect*2+
			forwardDirect*2+
			forwardIndirect,
	) + complexity/8.0
	related := make([]services.CallerInfo, 0)
	if s.Forward != nil {
		related = append(related, pickCallers(s.Forward.DirectCallers, 8)...)
	}
	if s.Backward != nil {
		related = append(related, pickCallers(s.Backward.DirectCallers, 8)...)
	}
	s.SideEffects = detectSideEffects(node, related)
	s.Stages = detectStages(node, related)

	return s, nil
}

func wrapFlowTrace(sm *SessionManager, ai *services.ASTIndexer) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_ = ctx
		blocked, warmupWarning := requireIndexReady(sm, ai)
		if blocked != nil {
			return blocked, nil
		}
		var args FlowTraceArgs
		if err := request.BindArguments(&args); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("参数错误: %v", err)), nil
		}

		// parseFlowTraceTarget auto-detects: pure symbol, file path, or path:symbol
		raw := strings.TrimSpace(args.SymbolName)
		if raw == "" {
			return mcp.NewToolResultError("parameter error: symbol_name is required"), nil
		}

		parsedSymbol, parsedFile := parseFlowTraceTarget(raw)
		hasFile := parsedFile != ""

		scope, err := normalizeProjectRelativePath(sm.ProjectRoot, args.Scope, "scope")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		filePath := ""
		if hasFile {
			filePath, err = normalizeProjectRelativePath(sm.ProjectRoot, parsedFile, "file_path")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if scope != "" && !services.PathWithinScope(sm.ProjectRoot, filePath, scope) {
				return mcp.NewToolResultError(fmt.Sprintf("❌ 文件 `%s` 不在 scope `%s` 内。", filePath, scope)), nil
			}
		}

		direction := strings.ToLower(strings.TrimSpace(args.Direction))
		if direction == "" {
			direction = "both"
		}
		if direction != "backward" && direction != "forward" && direction != "both" {
			direction = "both"
		}

		mode := normalizeFlowMode(args.Mode)

		maxNodes := args.MaxNodes
		if maxNodes <= 0 {
			maxNodes = 40
		}
		if maxNodes > 120 {
			maxNodes = 120
		}

		var snapshots []*flowTraceSnapshot
		allSnapshots := 0

		if strings.TrimSpace(parsedSymbol) != "" {
			searchResult, err := ai.SearchSymbolWithScope(sm.ProjectRoot, parsedSymbol, scope)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("symbol 定位失败: %v", err)), nil
			}
			if searchResult == nil || searchResult.FoundSymbol == nil {
				// 构造友好的错误提示
				var errMsg strings.Builder
				if scope != "" {
					errMsg.WriteString(fmt.Sprintf("❌ 未在 scope `%s` 内找到符号: `%s`\n\n", scope, parsedSymbol))
				} else {
					errMsg.WriteString(fmt.Sprintf("❌ 未找到符号: `%s`\n\n", parsedSymbol))
				}

				// 如果有候选，列出 top 5
				if searchResult != nil && len(searchResult.Candidates) > 0 {
					errMsg.WriteString("**您是不是想找以下符号？**\n\n")
					limit := 5
					if len(searchResult.Candidates) < limit {
						limit = len(searchResult.Candidates)
					}
					for i := 0; i < limit; i++ {
						c := searchResult.Candidates[i]
						name := c.Node.Name
						if name == "" {
							name = c.Node.QualifiedName
						}
						errMsg.WriteString(fmt.Sprintf("%d. `%s` @ %s:%d (%s, score=%.2f)\n",
							i+1, name, c.Node.FilePath, c.Node.LineStart, c.MatchType, c.Score))
					}
					errMsg.WriteString("\n")
				}

				// 明确提示用户
				errMsg.WriteString("**建议**:\n")
				errMsg.WriteString("- 如果您的本意是**文件**，请直接传入文件路径, 如 \"internal/tools/a.go\"\n")
				errMsg.WriteString("- 如果您的本意是**符号**，请先用 `code_search` 确认精确的符号名\n")
				errMsg.WriteString("- 如果不确定，可以尝试 `code_search(query=\"关键词\")` 进行模糊搜索")

				return mcp.NewToolResultError(errMsg.String()), nil
			}
			snap, err := buildFlowSnapshot(ai, sm.ProjectRoot, searchResult.FoundSymbol, direction, scope)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("flow_trace 失败: %v", err)), nil
			}
			snapshots = append(snapshots, snap)
		} else {
			// file mode
			mapResult, err := ai.MapProjectWithScope(sm.ProjectRoot, "symbols", filePath)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("文件符号提取失败: %v", err)), nil
			}
			if mapResult == nil || len(mapResult.Structure) == 0 {
				return mcp.NewToolResultError(fmt.Sprintf("文件无可追踪符号: %s", filePath)), nil
			}

			primaryNodes := make([]services.Node, 0)
			secondaryNodes := make([]services.Node, 0)
			for _, list := range mapResult.Structure {
				for _, n := range list {
					kind := flowNodeKind(n.NodeType)
					if kind == "callable" {
						primaryNodes = append(primaryNodes, n)
					} else if kind == "type" || kind == "module" {
						secondaryNodes = append(secondaryNodes, n)
					}
				}
			}

			nodes := primaryNodes
			if len(nodes) == 0 {
				nodes = secondaryNodes
			}
			if len(nodes) == 0 {
				return mcp.NewToolResultError(fmt.Sprintf("文件中无函数/类符号: %s", filePath)), nil
			}
			sort.Slice(nodes, func(i, j int) bool {
				ki := flowKindPriority(flowNodeKind(nodes[i].NodeType))
				kj := flowKindPriority(flowNodeKind(nodes[j].NodeType))
				if ki != kj {
					return ki < kj
				}
				if nodes[i].LineStart == nodes[j].LineStart {
					return nodes[i].Name < nodes[j].Name
				}
				return nodes[i].LineStart < nodes[j].LineStart
			})

			candidateLimit := 8
			if mode == "deep" {
				candidateLimit = 12
			} else if mode == "brief" {
				candidateLimit = 6
			}
			if len(nodes) < candidateLimit {
				candidateLimit = len(nodes)
			}
			for i := 0; i < candidateLimit; i++ {
				n := nodes[i]
				node := n
				snap, err := buildFlowSnapshot(ai, sm.ProjectRoot, &node, direction, scope)
				if err == nil {
					snapshots = append(snapshots, snap)
				}
			}
			allSnapshots = len(snapshots)
			sort.Slice(snapshots, func(i, j int) bool {
				if snapshots[i].ExternalIn != snapshots[j].ExternalIn {
					return snapshots[i].ExternalIn > snapshots[j].ExternalIn
				}
				bi := impactDirectCount(snapshots[i].Backward)
				bj := impactDirectCount(snapshots[j].Backward)
				if bi != bj {
					return bi > bj
				}
				ii := impactIndirectCount(snapshots[i].Backward)
				ij := impactIndirectCount(snapshots[j].Backward)
				if ii != ij {
					return ii > ij
				}
				if snapshots[i].Score == snapshots[j].Score {
					return snapshots[i].Node.LineStart < snapshots[j].Node.LineStart
				}
				return snapshots[i].Score > snapshots[j].Score
			})

			keep := 2
			if mode == "brief" {
				keep = 1
			} else if mode == "deep" {
				keep = 4
			}
			// 实测修复（用户反馈 query_v2.py argparse dispatch）：当候选中存在 0 inbound（典型 cmd_* 动态入口，无静态调用边）
			// 时放宽 keep，避免它们全被 prune 导致 flow_trace 只显示 get_db/row_to_dict
			hasZeroInbound := false
			for _, s := range snapshots {
				if impactDirectCount(s.Backward) == 0 {
					hasZeroInbound = true
					break
				}
			}
			if hasZeroInbound {
				keep += 4
				if keep > 10 {
					keep = 10
				}
			}
			if len(snapshots) > keep {
				snapshots = snapshots[:keep]
			}

			if len(snapshots) == 0 {
				return mcp.NewToolResultError(fmt.Sprintf("文件流程追踪失败: %s", filePath)), nil
			}
		}

		var sb strings.Builder
		sb.WriteString("### 🔄 业务流程追踪\n\n")
		sb.WriteString("> 以下为代码阅读锚点（候选上下游符号关系），不是完整代码或完整调用图。请用它减少盲目遍历，并按任务风险和信息量补读关键源码片段。\n\n")
		if warmupWarning != "" {
			sb.WriteString(warmupWarning)
			sb.WriteString("\n\n")
		}
		sb.WriteString(fmt.Sprintf("**模式**: %s | **视图**: %s | **方向**: %s\n\n", func() string {
			if strings.TrimSpace(parsedSymbol) != "" {
				return "symbol"
			}
			return "file"
		}(), mode, direction))

		shownNodes := 0
		omitted := 0

		for _, snap := range snapshots {
			n := snap.Node
			sb.WriteString(fmt.Sprintf("#### 候选入口 `%s`\n", n.Name))
			sb.WriteString(fmt.Sprintf("- 类型: `%s` | 位置: `%s:%d` | score=%.1f\n", snap.NodeKind, n.FilePath, n.LineStart, snap.Score))
			sb.WriteString(fmt.Sprintf("- 跨文件连接: inbound=%d, outbound=%d\n", snap.ExternalIn, snap.ExternalOut))
			// 带 scope 时调用方已经限定过范围，同名提示留给不带 scope 的情况
			if scope == "" {
				sb.WriteString(snap.sameNameLine())
			}

			upNamesPreview := make([]string, 0)
			downNamesPreview := make([]string, 0)

			if snap.Backward != nil {
				upLimit := maxNodes / 4
				if upLimit < 2 {
					upLimit = 2
				}
				if mode == "deep" {
					upLimit = maxNodes / 3
				}
				upDirect := pickCallers(snap.Backward.DirectCallers, upLimit)
				upIndirect := pickCallers(snap.Backward.IndirectCallers, upLimit)
				sb.WriteString(fmt.Sprintf("- 候选上游: direct=%d, indirect=%d, risk=%s\n", len(upDirect), len(upIndirect), snap.Backward.RiskLevel))
				if len(upDirect) > 0 && mode != "brief" {
					sb.WriteString("- 上游关键节点: ")
					names := callerNames(upDirect, upLimit)
					upNamesPreview = names
					for i, name := range names {
						if i > 0 {
							sb.WriteString(" -> ")
						}
						sb.WriteString(fmt.Sprintf("`%s`", name))
					}
					sb.WriteString("\n")
				}
				shownNodes += len(upDirect) + len(upIndirect)
				if len(snap.Backward.DirectCallers) > len(upDirect) {
					omitted += len(snap.Backward.DirectCallers) - len(upDirect)
				}
				if len(snap.Backward.IndirectCallers) > len(upIndirect) {
					omitted += len(snap.Backward.IndirectCallers) - len(upIndirect)
				}
			}

			if snap.Forward != nil {
				downLimit := maxNodes / 4
				if downLimit < 2 {
					downLimit = 2
				}
				if mode == "deep" {
					downLimit = maxNodes / 3
				}
				downDirect := pickCallers(snap.Forward.DirectCallers, downLimit)
				downIndirect := pickCallers(snap.Forward.IndirectCallers, downLimit)
				sb.WriteString(fmt.Sprintf("- 候选下游: direct=%d, indirect=%d, complexity=%.1f\n", len(downDirect), len(downIndirect), snap.Forward.ComplexityScore))
				if len(downDirect) > 0 {
					sb.WriteString("- 下游关键节点: ")
					names := callerNames(downDirect, downLimit)
					downNamesPreview = names
					for i, name := range names {
						if i > 0 {
							sb.WriteString(" -> ")
						}
						sb.WriteString(fmt.Sprintf("`%s`", name))
					}
					sb.WriteString("\n")
				}
				shownNodes += len(downDirect) + len(downIndirect)
				if len(snap.Forward.DirectCallers) > len(downDirect) {
					omitted += len(snap.Forward.DirectCallers) - len(downDirect)
				}
				if len(snap.Forward.IndirectCallers) > len(downIndirect) {
					omitted += len(snap.Forward.IndirectCallers) - len(downIndirect)
				}
			}

			if mode != "brief" {
				critical := buildCriticalPaths(n.Name, upNamesPreview, downNamesPreview, 3)
				if len(critical) > 0 {
					sb.WriteString("- 关键路径Top3:\n")
					for i, p := range critical {
						sb.WriteString(fmt.Sprintf("  %d) `%s`\n", i+1, p))
					}
				}
				if len(snap.Stages) > 0 {
					sb.WriteString(fmt.Sprintf("- 阶段摘要: %s\n", strings.Join(snap.Stages, " -> ")))
				}
				if len(snap.SideEffects) > 0 {
					sb.WriteString(fmt.Sprintf("- 副作用: %s\n", strings.Join(snap.SideEffects, ", ")))
				}
			}

			sb.WriteString("\n")
		}

		sb.WriteString("**建议**:\n")
		sb.WriteString("- 若要精确改动风险，用 `code_impact(symbol_name=入口函数, direction=backward)` 二次确认。\n")
		sb.WriteString("- 若输出仍偏长，请缩小 `scope` 到单目录或单文件。\n")
		sb.WriteString("- 若需更多细节，将 `mode` 提升为 `standard` 或 `deep`。\n")

		if allSnapshots > len(snapshots) {
			sb.WriteString(fmt.Sprintf("\n_注：文件模式下候选入口较多，已从 %d 个中展示 %d 个（按连接度排序；0 inbound 者通常为 argparse/动态 dispatch 入口如 cmd_*，之前易被严重漏报）。_\n", allSnapshots, len(snapshots)))
		}
		if omitted > 0 || shownNodes > maxNodes {
			sb.WriteString(fmt.Sprintf("_注：已按输出预算截断，省略约 %d 个节点（max_nodes=%d）。_\n", omitted, maxNodes))
		}

		return mcp.NewToolResultText(sb.String()), nil
	}
}

func wrapImpact(sm *SessionManager, ai *services.ASTIndexer) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args ImpactArgs
		if err := request.BindArguments(&args); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("参数格式错误: %v", err)), nil
		}

		if blocked, _ := requireIndexReady(sm, ai); blocked != nil {
			return blocked, nil
		}

		// 默认方向
		if args.Direction == "" {
			args.Direction = "backward"
		}

		// 支持与 flow_trace 一致的 "file:func" qualified 语法（便于用户精确定位，避免同名符号歧义如 get_db 在 .claude 废弃 vs 当前 query_v2）
		parsedSym, parsedF := parseFlowTraceTarget(args.SymbolName)
		effectiveQuery := args.SymbolName
		if parsedF != "" && parsedSym != "" {
			effectiveQuery = parsedF + ":" + parsedSym
		}

		// 1. AST 静态分析 (硬调用)
		astResult, err := ai.Analyze(sm.ProjectRoot, effectiveQuery, args.Direction, "")
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("AST 分析失败: %v", err)), nil
		}

		if astResult == nil || astResult.Status != "success" {
			return mcp.NewToolResultError(impactNotFoundMessage(ai, sm.ProjectRoot, args.SymbolName, parsedSym, parsedF)), nil
		}

		return mcp.NewToolResultText(renderImpactAlarm(args.SymbolName, astResult)), nil
	}
}

// impactNotFoundMessage 说明目标为什么没找到，并列出可改用的符号：
// 带了文件路径但该文件里没有这个名字时，列出这个名字的全部定义位置；否则列出名字相近的符号。
// 目标定位只做精确匹配，不回退到别的符号，消歧交给调用方。
func impactNotFoundMessage(ai *services.ASTIndexer, projectRoot, symbolName, name, file string) string {
	lookup := symbolName
	if name != "" {
		lookup = name
	}

	var sb strings.Builder
	if file != "" && name != "" {
		sb.WriteString(fmt.Sprintf("❌ 文件 `%s` 里没有名为 `%s` 的定义。\n\n", file, name))
	} else {
		sb.WriteString(fmt.Sprintf("❌ 未找到符号: `%s`。\n\n", symbolName))
	}

	search, err := ai.SearchSymbol(projectRoot, lookup)
	if err != nil || search == nil {
		sb.WriteString("符号名区分大小写，用 `code_search` 确认确切名字后重试。")
		return sb.String()
	}

	sameName := make([]services.CandidateMatch, 0, len(search.Candidates))
	related := make([]services.CandidateMatch, 0, len(search.Candidates))
	seen := map[string]bool{}
	add := func(n *services.Node) {
		if n == nil {
			return
		}
		key := fmt.Sprintf("%s:%d", n.FilePath, n.LineStart)
		if seen[key] {
			return
		}
		seen[key] = true
		if n.Name == lookup {
			sameName = append(sameName, services.CandidateMatch{Node: *n})
		} else {
			related = append(related, services.CandidateMatch{Node: *n})
		}
	}
	add(search.FoundSymbol)
	for _, c := range search.Candidates {
		add(&c.Node)
	}

	sections := make([]string, 0, 2)
	if len(sameName) > 0 {
		sections = append(sections, fmt.Sprintf(
			"**`%s` 定义在以下位置**，用 `文件路径:符号名` 重新调用可精确指定：\n%s",
			lookup, formatCandidates(sameName, 5)))
	}
	if len(related) > 0 {
		sections = append(sections, "**名字相近的符号：**\n"+formatCandidates(related, 5))
	}
	return sb.String() + strings.Join(sections, "\n")
}

// formatCandidates 把候选符号渲染成 "名字 @ 路径:行" 的编号列表
func formatCandidates(candidates []services.CandidateMatch, limit int) string {
	var sb strings.Builder
	for i, c := range candidates {
		if i >= limit {
			break
		}
		sb.WriteString(fmt.Sprintf("%d. `%s` @ %s:%d\n", i+1, c.Node.Name, c.Node.FilePath, c.Node.LineStart))
	}
	return sb.String()
}

// sameNameSites 把同名定义位置拼成一行
func sameNameSites(sites []services.SymbolSite) string {
	parts := make([]string, 0, len(sites))
	for _, s := range sites {
		parts = append(parts, fmt.Sprintf("%s:%d", s.FilePath, s.LineStart))
	}
	return strings.Join(parts, "、")
}

func renderImpactAlarm(symbolName string, astResult *services.ImpactResult) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("## `%s` 改动风险报警\n\n", symbolName))
	sb.WriteString(fmt.Sprintf("> 分析对象: `%s:%d`\n", astResult.TargetFile, astResult.TargetLine))
	if astResult.SameNameCount > 0 {
		sb.WriteString(fmt.Sprintf("> ⚠️ 同名定义还有 %d 处，本报警只针对上面这一处：%s。要分析别的定义，用 `文件路径:符号名` 指定。\n",
			astResult.SameNameCount, sameNameSites(astResult.SameNameDefs)))
	}
	sb.WriteString("> 这是基于静态索引的报警面板，不是完整影响范围证明；有明显风险时，改之前先看这些点。\n\n")
	sb.WriteString(fmt.Sprintf("**风险**: %s | **复杂度**: %.0f | **影响节点**: %d\n\n",
		astResult.RiskLevel, astResult.ComplexityScore, astResult.AffectedNodes))

	// 直接调用者列表
	if len(astResult.DirectCallers) > 0 {
		sb.WriteString("### 明显风险点（改前优先检查）\n")
		limit := 10
		if len(astResult.DirectCallers) < limit {
			limit = len(astResult.DirectCallers)
		}
		for i := 0; i < limit; i++ {
			c := astResult.DirectCallers[i]
			sb.WriteString(fmt.Sprintf("- `%s` @ %s:%d\n", c.Node.Name, c.Node.FilePath, c.Node.LineStart))
		}
		if len(astResult.DirectCallers) > limit {
			sb.WriteString(fmt.Sprintf("- ... 还有 %d 个\n", len(astResult.DirectCallers)-limit))
		}
	} else {
		sb.WriteString("✅ 未发现明显静态调用者；这表示当前索引未报警，不等于修改一定安全。\n")
	}

	// 间接调用者列表（前20个，BFS已按距离排序）
	if len(astResult.IndirectCallers) > 0 {
		sb.WriteString(fmt.Sprintf("\n### 间接风险线索（%d 个函数）\n", len(astResult.IndirectCallers)))
		indirectLimit := 20
		if len(astResult.IndirectCallers) < indirectLimit {
			indirectLimit = len(astResult.IndirectCallers)
		}
		for i := 0; i < indirectLimit; i++ {
			c := astResult.IndirectCallers[i]
			sb.WriteString(fmt.Sprintf("- `%s` @ %s:%d\n", c.Node.Name, c.Node.FilePath, c.Node.LineStart))
		}
		if len(astResult.IndirectCallers) > indirectLimit {
			sb.WriteString(fmt.Sprintf("- ... 还有 %d 个\n", len(astResult.IndirectCallers)-indirectLimit))
		}
	}

	return sb.String()
}

func wrapProjectMap(sm *SessionManager, ai *services.ASTIndexer) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args ProjectMapArgs
		if err := request.BindArguments(&args); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("参数错误: %v", err)), nil
		}

		blocked, warmupWarning := requireIndexReady(sm, ai)
		if blocked != nil {
			return blocked, nil
		}

		scope, err := normalizeProjectRelativePath(sm.ProjectRoot, args.Scope, "scope")
		if err != nil {
			return mcp.NewToolResultError("❌ " + err.Error()), nil
		}

		level := args.Level
		if level == "" {
			level = "symbols"
		}

		if level == "structure" {
			// 结构视图走 Rust structure 模式，不触发全量符号索引，避免超大 JSON
			structureResult, err := ai.StructureProjectWithScope(sm.ProjectRoot, scope)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("生成结构地图失败: %v", err)), nil
			}

			// 🔧 空结果检测
			if structureResult.TotalFiles == 0 {
				var hint string
				if scope != "" {
					hint = fmt.Sprintf("\n\n💡 可能原因：目录 `%s` 在项目中不存在，或路径拼写有误。", scope)
				}
				return mcp.NewToolResultText(fmt.Sprintf("🗺️ 项目地图 (Structure)\n\n📊 范围统计: 0 files | 0 symbols%s", hint)), nil
			}

			type dirCount struct {
				Path  string
				Count int
			}
			dirs := make([]dirCount, 0, len(structureResult.Structure))
			for p, info := range structureResult.Structure {
				dirs = append(dirs, dirCount{Path: p, Count: info.FileCount})
			}
			sort.Slice(dirs, func(i, j int) bool {
				if dirs[i].Count == dirs[j].Count {
					return dirs[i].Path < dirs[j].Path
				}
				return dirs[i].Count > dirs[j].Count
			})

			var sb strings.Builder
			sb.WriteString("### 🗺️ 项目地图 (Structure)\n\n")
			sb.WriteString(fmt.Sprintf("**📊 统计**: %d 文件 | %d 目录\n\n", structureResult.TotalFiles, len(dirs)))
			sb.WriteString("> 这是目录导航锚点，用于减少盲目遍历；不是完整代码清单。请按任务风险和信息量，按需阅读关键源码片段。\n\n")
			if scope != "" {
				sb.WriteString(fmt.Sprintf("**🔎 Scope**: `%s`\n\n", scope))
			}
			sb.WriteString("**📁 目录结构** (按文件数排序):\n")

			limit := 120
			if len(dirs) < limit {
				limit = len(dirs)
			}
			for i := 0; i < limit; i++ {
				path := dirs[i].Path
				if path == "" {
					path = "(root)"
				}
				sb.WriteString(fmt.Sprintf("- `%s/` (%d files)\n", path, dirs[i].Count))
			}
			if len(dirs) > limit {
				sb.WriteString(fmt.Sprintf("\n... 其余 %d 个目录已省略，请使用 scope 下钻。\n", len(dirs)-limit))
			}

			content := sb.String()
			if len(content) > 2000 {
				mpmDataDir := filepath.Join(sm.ProjectRoot, core.DataDirName)
				_ = os.MkdirAll(mpmDataDir, 0755)
				outputPath := filepath.Join(mpmDataDir, "project_map_structure.md")
				if err := os.WriteFile(outputPath, []byte(content), 0644); err == nil {
					return mcp.NewToolResultText(fmt.Sprintf("⚠️ Map 内容较长 (%d chars)，已自动保存到项目文件：\n👉 `%s`\n\n请使用 view_file 查看。", len(content), outputPath)), nil
				}
			}

			return mcp.NewToolResultText(content), nil
		}

		// 调用 AST 服务生成数据
		// 注意：如果 scope 为空，底层会自动处理为整个项目
		result, err := ai.MapProjectWithScope(sm.ProjectRoot, level, scope)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("生成地图失败: %v", err)), nil
		}

		// 🔧 空结果检测
		totalSymbols := 0
		for _, nodes := range result.Structure {
			totalSymbols += len(nodes)
		}
		if totalSymbols == 0 {
			var hint string
			if scope != "" {
				hint = fmt.Sprintf("\n\n💡 可能原因：\n"+
					"   1. 目录 `%s` 在项目中不存在，或路径拼写有误\n"+
					"   2. 该目录下没有可解析的源代码文件\n"+
					"   3. 项目尚未初始化索引（请先执行 initialize_project）", scope)
			}
			return mcp.NewToolResultText(fmt.Sprintf("🗺️ 项目地图 (Symbols)\n\n📊 范围统计: 0 files | 0 symbols%s", hint)), nil
		}

		// 🆕 收集所有符号名并分析复杂度
		var symbolNames []string
		for _, nodes := range result.Structure {
			for _, node := range nodes {
				// 只分析函数、方法和类
				if node.NodeType == "function" || node.NodeType == "method" || node.NodeType == "class" {
					symbolNames = append(symbolNames, node.Name)
				}
			}
		}

		// 调用复杂度分析
		if len(symbolNames) > 0 {
			complexityReport, err := ai.AnalyzeComplexity(sm.ProjectRoot, symbolNames)
			if err == nil && complexityReport != nil {
				// 构建复杂度映射
				result.ComplexityMap = make(map[string]float64)
				for _, risk := range complexityReport.HighRiskSymbols {
					result.ComplexityMap[risk.SymbolName] = risk.Score
				}
			}
		}

		// 使用 MapRenderer 渲染结果
		mr := NewMapRenderer(result, sm.ProjectRoot)

		content := mr.RenderStandard()
		if warmupWarning != "" {
			content = warmupWarning + "\n\n" + content
		}

		// 🆕 主动接管大输出：如果 > 2000 字符，保存到文件
		if len(content) > 2000 {
			mpmDataDir := filepath.Join(sm.ProjectRoot, core.DataDirName)
			_ = os.MkdirAll(mpmDataDir, 0755)

			// 按模式固定命名，每次直接覆盖（不保留历史版本）
			filename := fmt.Sprintf("project_map_%s.md", level)
			outputPath := filepath.Join(mpmDataDir, filename)

			if err := os.WriteFile(outputPath, []byte(content), 0644); err == nil {
				return mcp.NewToolResultText(fmt.Sprintf(
					"⚠️ Map 内容较长 (%d chars)，已自动保存到项目文件：\n👉 `%s`\n\n请使用 view_file 查看。",
					len(content), outputPath)), nil
			}
			// 如果保存失败，降级回直接返回
		}

		return mcp.NewToolResultText(content), nil
	}
}
