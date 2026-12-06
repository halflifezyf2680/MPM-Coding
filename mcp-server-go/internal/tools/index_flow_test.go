package tools

import (
	"context"
	"mcp-server-go/internal/core"
	"mcp-server-go/internal/services"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// indexerBinary 返回仓库内已构建的索引器可执行文件路径；未构建时跳过依赖它的集成测试。
func indexerBinary(t *testing.T) string {
	t.Helper()
	name := "ast_indexer.exe"
	if runtime.GOOS != "windows" {
		name = "ast_indexer"
	}
	p := filepath.Join("..", "..", "bin", name)
	if _, err := os.Stat(p); err != nil {
		t.Skipf("索引器未构建，跳过集成测试: %v", err)
	}
	return p
}

// callIndexTool 直接调用工具处理函数，返回首段文本与是否为错误结果。
func callIndexTool(t *testing.T, handler server.ToolHandlerFunc, name string, args map[string]any) (string, bool) {
	t.Helper()
	result, err := handler(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      name,
			Arguments: args,
		},
	})
	if err != nil {
		t.Fatalf("%s call failed: %v", name, err)
	}
	return getTextResult(t, result), result.IsError
}

// waitIndexReady 等待 initialize_project 启动的后台构建结束；失败或超时则终止测试。
func waitIndexReady(t *testing.T, sm *SessionManager) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		state := sm.indexBuildState()
		if state == "" {
			return
		}
		if !strings.Contains(state, "后台构建") {
			t.Fatalf("后台索引构建失败: %s", state)
		}
		if time.Now().After(deadline) {
			t.Fatalf("后台索引构建超时: %s", state)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 索引生命周期的端到端行为：未初始化就拦截并提示显式初始化，工具不静默重建；
// scope 是结果过滤条件，只返回目录内的符号与调用关系。
func TestIndexLifecycle_GuardAndScopeFilter(t *testing.T) {
	ai := services.NewASTIndexerAt(indexerBinary(t))
	root := t.TempDir()
	// initialize_project 拒绝系统与临时目录，带 .git 标记的项目目录才放行
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0755); err != nil {
		t.Fatalf("Failed to create .git marker: %v", err)
	}
	files := map[string]string{
		"aaa/util.ts":     "export function TsOnly() {}\n",
		"alpha/shared.go": "package alpha\n\nfunc Shared() {}\n",
		"alpha/caller.go": "package alpha\n\nfunc CallerA() {\n\tShared()\n\tOnlyInBeta()\n\tTsOnly()\n}\n",
		"beta/shared.go":  "package beta\n\nfunc Shared() {}\n",
		"beta/caller.go":  "package beta\n\nfunc CallerB() {\n\tShared()\n\tOnlyInBeta()\n}\n",
		"beta/only.go":    "package beta\n\nfunc OnlyInBeta() {}\n",
	}
	for rel, src := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatalf("Failed to create dir: %v", err)
		}
		if err := os.WriteFile(p, []byte(src), 0644); err != nil {
			t.Fatalf("Failed to write %s: %v", rel, err)
		}
	}

	sm := &SessionManager{}
	t.Cleanup(func() {
		// initialize_project 打开的记忆库是进程级单例；Windows 下不关掉它，临时目录删不掉
		if mgr, err := core.GetDBForProject(root); err == nil {
			_ = mgr.Close()
		}
	})
	t.Cleanup(sm.StopWatcher)

	search := func(args map[string]any) (string, bool) {
		if _, ok := args["scope"]; !ok {
			args["scope"] = ""
		}
		if _, ok := args["search_type"]; !ok {
			args["search_type"] = "any"
		}
		return callIndexTool(t, wrapSearch(sm, ai), "code_search", args)
	}
	trace := func(args map[string]any) (string, bool) {
		if _, ok := args["scope"]; !ok {
			args["scope"] = ""
		}
		if _, ok := args["direction"]; !ok {
			args["direction"] = "forward"
		}
		if _, ok := args["mode"]; !ok {
			args["mode"] = "standard"
		}
		if _, ok := args["max_nodes"]; !ok {
			args["max_nodes"] = 40
		}
		return callIndexTool(t, wrapFlowTrace(sm, ai), "flow_trace", args)
	}
	impact := func(args map[string]any) (string, bool) {
		if _, ok := args["direction"]; !ok {
			args["direction"] = "backward"
		}
		return callIndexTool(t, wrapImpact(sm, ai), "code_impact", args)
	}

	// 未初始化：拦截并提示 initialize_project，且不创建索引库
	out, isErr := search(map[string]any{"query": "Shared"})
	if !isErr || !strings.Contains(out, "initialize_project") {
		t.Fatalf("Expected interception with initialize_project hint before init, got err=%v:\n%s", isErr, out)
	}
	if _, err := os.Stat(services.IndexDBPath(root)); !os.IsNotExist(err) {
		t.Fatalf("An intercepted call must not create the index db, stat err = %v", err)
	}

	// 显式初始化：如实回报“尚未就绪”
	out, _ = callIndexTool(t, wrapInit(sm, ai), "initialize_project", map[string]any{
		"project_root": root,
		"skip_rules":   true,
	})
	if !strings.Contains(out, "尚未就绪") {
		t.Fatalf("initialize_project must report that the index is not ready yet:\n%s", out)
	}

	// 构建期间若被拦截，原因只能是后台构建
	if out, isErr := search(map[string]any{"query": "Shared"}); isErr && !strings.Contains(out, "后台构建") {
		t.Fatalf("Unexpected interception during background build:\n%s", out)
	}
	waitIndexReady(t, sm)

	// 构建完成后入口放行，且没有刷新告警
	if res, warning := requireIndexReady(sm, ai); res != nil || warning != "" {
		t.Fatalf("Index should be ready after the build, res=%v warning=%q", res, warning)
	}

	// 不带 scope：两个目录里的同名 Shared 都在结果里
	out, isErr = search(map[string]any{"query": "Shared"})
	if isErr {
		t.Fatalf("code_search failed after init:\n%s", out)
	}
	if !strings.Contains(out, "alpha/") || !strings.Contains(out, "beta/") {
		t.Fatalf("Unscoped search should surface both directories:\n%s", out)
	}

	// 改代码后不用重新初始化：监听器登记的变更在下一次调用时增量入库（防抖 2 秒，轮询等待）
	waitUntil := func(desc string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("Timed out waiting for %s", desc)
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	added := filepath.Join(root, "alpha", "added.go")
	writeAdded := func(src string) {
		t.Helper()
		if err := os.WriteFile(added, []byte(src), 0644); err != nil {
			t.Fatalf("Failed to write %s: %v", added, err)
		}
	}
	// code_search 查不到符号时会退到文本搜索，不能当作“已入索引”的证据；用纯 AST 的 flow_trace 探测
	astHas := func(name string) bool {
		_, isErr := trace(map[string]any{"symbol_name": name})
		return !isErr
	}
	callersOfOnlyInBeta := func() string {
		out, isErr := trace(map[string]any{"symbol_name": "OnlyInBeta", "direction": "backward"})
		if isErr {
			t.Fatalf("flow_trace failed on a watcher-driven index:\n%s", out)
		}
		return out
	}

	// 新增文件：符号入库，调用边连上
	writeAdded("package alpha\n\nfunc AddedLater() { OnlyInBeta() }\n")
	waitUntil("a new file to be indexed", func() bool { return astHas("AddedLater") })
	if out = callersOfOnlyInBeta(); !strings.Contains(out, "AddedLater") {
		t.Fatalf("A caller added in a new file must show up in its callee's upstream:\n%s", out)
	}
	// 改名：旧名消失，新名接管调用边
	writeAdded("package alpha\n\nfunc Zebra() { OnlyInBeta() }\n")
	waitUntil("a renamed function to be indexed", func() bool { return astHas("Zebra") })
	if out, isErr = trace(map[string]any{"symbol_name": "AddedLater"}); !isErr || !strings.Contains(out, "未找到符号") {
		t.Fatalf("The old name must be gone after a rename, got err=%v:\n%s", isErr, out)
	}
	if out = callersOfOnlyInBeta(); !strings.Contains(out, "Zebra") || strings.Contains(out, "AddedLater") {
		t.Fatalf("The renamed function must take over the call edge:\n%s", out)
	}
	// 删除文件：符号与调用边一并消失
	if err := os.Remove(added); err != nil {
		t.Fatalf("Failed to remove %s: %v", added, err)
	}
	waitUntil("a deleted file to be dropped from the index", func() bool { return !astHas("Zebra") })
	if out = callersOfOnlyInBeta(); strings.Contains(out, "Zebra") {
		t.Fatalf("Call edges of a deleted file must be dropped:\n%s", out)
	}

	// scope=beta：只返回 beta 目录内的符号与调用者
	out, isErr = search(map[string]any{"query": "Shared", "scope": "beta"})
	if isErr {
		t.Fatalf("scoped code_search failed:\n%s", out)
	}
	if !strings.Contains(out, "beta/shared.go") {
		t.Fatalf("Scoped search must return the in-scope symbol:\n%s", out)
	}
	if strings.Contains(out, "alpha/") {
		t.Fatalf("Scoped search must not return symbols outside scope:\n%s", out)
	}

	// scope 内没有的符号：不把 scope 外的符号当匹配
	out, isErr = search(map[string]any{"query": "OnlyInBeta", "scope": "alpha"})
	if isErr {
		t.Fatalf("scoped code_search failed:\n%s", out)
	}
	if strings.Contains(out, "最佳匹配") || strings.Contains(out, "beta/") {
		t.Fatalf("A symbol that only exists outside scope must not be matched:\n%s", out)
	}

	// scope 外符号的模糊邻居不顶替：找 CallerB（只在 beta）不会悄悄返回 alpha 里的 CallerA
	out, isErr = search(map[string]any{"query": "CallerB", "scope": "alpha"})
	if isErr || strings.Contains(out, "最佳匹配") {
		t.Fatalf("A fuzzy neighbour inside scope must not stand in for an exact match outside it:\n%s", out)
	}

	// flow_trace：入口在 scope 外时拦截
	if out, isErr = trace(map[string]any{"symbol_name": "CallerB", "scope": "alpha"}); !isErr || !strings.Contains(out, "未在 scope") {
		t.Fatalf("flow_trace must reject an entry outside scope, got err=%v:\n%s", isErr, out)
	}
	// flow_trace：文件模式的目标文件不在 scope 内时拦截
	if out, isErr = trace(map[string]any{"symbol_name": "beta/caller.go", "scope": "alpha"}); !isErr || !strings.Contains(out, "不在 scope") {
		t.Fatalf("flow_trace must reject a file outside scope, got err=%v:\n%s", isErr, out)
	}
	// flow_trace：CallerA 调用了 beta 目录的 OnlyInBeta；scope=alpha 时下游不出现 scope 外的符号
	out, isErr = trace(map[string]any{"symbol_name": "CallerA", "scope": "alpha"})
	if isErr {
		t.Fatalf("scoped flow_trace failed:\n%s", out)
	}
	if strings.Contains(out, "OnlyInBeta") {
		t.Fatalf("Scoped flow_trace must not list symbols outside scope:\n%s", out)
	}
	out, isErr = trace(map[string]any{"symbol_name": "CallerA"})
	if isErr || !strings.Contains(out, "OnlyInBeta") {
		t.Fatalf("Unscoped flow_trace should list the cross-directory callee, got err=%v:\n%s", isErr, out)
	}
	// 同名符号分布在两个目录：scope=alpha 时追踪的是 alpha 里的那个，上游只有 alpha 目录内的调用方
	out, isErr = trace(map[string]any{"symbol_name": "Shared", "scope": "alpha", "direction": "backward"})
	if isErr || !strings.Contains(out, "alpha/shared.go") || !strings.Contains(out, "CallerA") || strings.Contains(out, "CallerB") {
		t.Fatalf("Scoped flow_trace must follow the in-scope symbol, got err=%v:\n%s", isErr, out)
	}
	// 调用边只在同语言族内按名字连：Go 里的 TsOnly() 调用不能连到 TS 的同名函数
	if out, isErr = trace(map[string]any{"symbol_name": "TsOnly", "direction": "backward"}); isErr || strings.Contains(out, "CallerA") {
		t.Fatalf("A call must not be linked across language families by bare name, got err=%v:\n%s", isErr, out)
	}

	// 同名提示：不带 scope 时如实说明还有别的定义，不把一处当成全部
	out, isErr = trace(map[string]any{"symbol_name": "Shared", "direction": "backward"})
	if isErr || !strings.Contains(out, "同名定义还有 1 处") || !strings.Contains(out, "alpha/shared.go") || !strings.Contains(out, "beta/shared.go") {
		t.Fatalf("flow_trace must flag the other definitions of an ambiguous symbol, got err=%v:\n%s", isErr, out)
	}

	// code_impact 定位目标只做精确匹配：查不到就给出定义位置或相近符号，不换一个符号来分析
	cases := []struct {
		name     string
		symbol   string
		contains []string
	}{
		{"wrong file", "alpha/missing.go:Shared", []string{"没有名为 `Shared` 的定义", "alpha/shared.go", "beta/shared.go"}},
		{"case variant", "shared", []string{"未找到符号: `shared`", "名字相近的符号"}},
		{"partial name", "Shar", []string{"未找到符号: `Shar`"}},
	}
	for _, tc := range cases {
		if out, isErr = impact(map[string]any{"symbol_name": tc.symbol}); !isErr {
			t.Fatalf("code_impact must not analyse another symbol for %s, got:\n%s", tc.name, out)
		}
		for _, want := range tc.contains {
			if !strings.Contains(out, want) {
				t.Fatalf("code_impact output for %s must contain %q, got:\n%s", tc.name, want, out)
			}
		}
	}
	// 命中时写明实际分析的是哪个符号，有同名定义时一并提示
	if out, isErr = impact(map[string]any{"symbol_name": "alpha/shared.go:Shared"}); isErr ||
		!strings.Contains(out, "分析对象") || !strings.Contains(out, "alpha/shared.go:3") || !strings.Contains(out, "同名定义还有 1 处") {
		t.Fatalf("code_impact must name the analysed symbol and flag other definitions, got err=%v:\n%s", isErr, out)
	}
	if out, isErr = impact(map[string]any{"symbol_name": "alpha/caller.go:CallerA"}); isErr ||
		strings.Contains(out, "同名定义") || !strings.Contains(out, "alpha/caller.go:3") {
		t.Fatalf("an unambiguous target must not carry a same-name warning, got err=%v:\n%s", isErr, out)
	}

	// 索引库被删：拦截并提示初始化，而不是静默重建
	if err := os.Remove(services.IndexDBPath(root)); err != nil {
		t.Fatalf("Failed to remove index db: %v", err)
	}
	if out, isErr = search(map[string]any{"query": "Shared"}); !isErr || !strings.Contains(out, "尚未建立索引") {
		t.Fatalf("Expected interception after index db removal, got err=%v:\n%s", isErr, out)
	}

	// 显式全量重建后恢复可用
	out, _ = callIndexTool(t, wrapInit(sm, ai), "initialize_project", map[string]any{
		"project_root":     root,
		"skip_rules":       true,
		"force_full_index": true,
	})
	if !strings.Contains(out, "全量重建") {
		t.Fatalf("initialize_project must report the full rebuild:\n%s", out)
	}
	waitIndexReady(t, sm)
	if out, isErr = search(map[string]any{"query": "Shared", "scope": "beta"}); isErr || !strings.Contains(out, "beta/shared.go") {
		t.Fatalf("Search should work again after explicit rebuild, got err=%v:\n%s", isErr, out)
	}

	// force_full 是真重建：未变化的文件在普通索引里全部跳过，在全量重建里全部重新解析
	incremental, err := ai.Index(root)
	if err != nil {
		t.Fatalf("Index failed: %v", err)
	}
	if incremental.ParsedFiles != 0 {
		t.Fatalf("Unchanged files must be skipped by incremental index: %+v", incremental)
	}
	full, err := ai.IndexFull(root)
	if err != nil {
		t.Fatalf("IndexFull failed: %v", err)
	}
	if full.SkippedFiles != 0 || full.ParsedFiles < len(files) {
		t.Fatalf("force_full must re-parse every source file: %+v", full)
	}
}
