package tools

import (
	"database/sql"
	"mcp-server-go/internal/core"
	"mcp-server-go/internal/services"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeUsableIndex 在项目数据目录造一个满足可用性判定的索引库（files 表存在且有记录）
func writeUsableIndex(t *testing.T, projectRoot string) {
	t.Helper()
	dbPath := filepath.Join(projectRoot, core.DataDirName, "symbols.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		t.Fatalf("Failed to create data dir: %v", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("Failed to open index db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE files (file_id INTEGER PRIMARY KEY, file_path TEXT)"); err != nil {
		t.Fatalf("Failed to create files table: %v", err)
	}
	if _, err := db.Exec("INSERT INTO files (file_path) VALUES ('a.go')"); err != nil {
		t.Fatalf("Failed to seed files table: %v", err)
	}
}

// brokenIndexer 返回一个可执行文件不存在的索引器：索引库在但刷新必然失败
func brokenIndexer() *services.ASTIndexer {
	return services.NewASTIndexerAt("definitely-not-a-real-indexer-binary")
}

// ageIndex 把索引库的修改时间拨回新鲜度窗口之外，迫使入口做一次真正的刷新
func ageIndex(t *testing.T, projectRoot string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(services.IndexDBPath(projectRoot), old, old); err != nil {
		t.Fatalf("Failed to age the index db: %v", err)
	}
}

func TestRequireIndexReady_InterceptsWhenIndexUnavailable(t *testing.T) {
	root := t.TempDir()

	cases := []struct {
		name     string
		sm       *SessionManager
		contains []string
	}{
		{
			name:     "unbound project",
			sm:       &SessionManager{},
			contains: []string{"项目未绑定", "initialize_project"},
		},
		{
			name:     "index missing",
			sm:       &SessionManager{ProjectRoot: root},
			contains: []string{"尚未建立索引", "initialize_project", root},
		},
		{
			name: "background build in progress",
			sm:   &SessionManager{ProjectRoot: root, building: true, buildMode: "full"},
			contains: []string{
				"后台构建",
				"mode=full",
			},
		},
		{
			name: "background build failed",
			sm:   &SessionManager{ProjectRoot: root, buildErr: "indexer exploded"},
			contains: []string{
				"构建失败",
				"indexer exploded",
				"force_full_index=true",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, warning := requireIndexReady(tc.sm, brokenIndexer())
			if res == nil {
				t.Fatalf("Expected interception, got nil")
			}
			if !res.IsError {
				t.Errorf("Expected an error result")
			}
			if warning != "" {
				t.Errorf("An intercepted call must not report a refresh warning: %s", warning)
			}
			text := getTextResult(t, res)
			for _, want := range tc.contains {
				if !strings.Contains(text, want) {
					t.Errorf("Interception message missing %q:\n%s", want, text)
				}
			}
		})
	}
}

func TestRequireIndexReady_RefreshFailureDoesNotBlock(t *testing.T) {
	root := t.TempDir()
	writeUsableIndex(t, root)

	// 索引可用但刷新失败：不拦截，结果附带告警
	ageIndex(t, root)
	res, warning := requireIndexReady(&SessionManager{ProjectRoot: root}, brokenIndexer())
	if res != nil {
		t.Fatalf("A refresh failure must not block the call, got: %s", getTextResult(t, res))
	}
	if !strings.Contains(warning, "索引刷新失败") {
		t.Fatalf("Expected a refresh warning, got %q", warning)
	}
}

func TestRequireIndexReady_RefreshFailureKeepsStaleFiles(t *testing.T) {
	root := t.TempDir()
	writeUsableIndex(t, root)
	sm := &SessionManager{ProjectRoot: root, staleFiles: []string{"a.go"}}

	_, _ = requireIndexReady(sm, brokenIndexer())
	// 刷新失败的文件必须留在变更名单里，下次调用重试
	if len(sm.staleFiles) != 1 || sm.staleFiles[0] != "a.go" {
		t.Fatalf("Failed files must stay in the stale list for retry, got %v", sm.staleFiles)
	}
}

func TestRequireIndexReady_RecoversAfterSuccessfulRebuild(t *testing.T) {
	root := t.TempDir()
	sm := &SessionManager{ProjectRoot: root, buildErr: "earlier failure"}

	// 构建失败的状态只在显式重新初始化成功后才解除
	if res, _ := requireIndexReady(sm, brokenIndexer()); res == nil {
		t.Fatalf("Expected interception after a failed build")
	}
	sm.mu.Lock()
	sm.buildErr = ""
	sm.mu.Unlock()
	writeUsableIndex(t, root)

	if res, _ := requireIndexReady(sm, brokenIndexer()); res != nil {
		t.Fatalf("Expected index to be ready after rebuild, got: %s", getTextResult(t, res))
	}
}
