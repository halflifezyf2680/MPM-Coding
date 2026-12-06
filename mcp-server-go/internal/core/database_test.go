package core

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// legacyTaskSchema 复刻 task_chain 下架前的老库结构：遗留表带着数据，pending_hooks 带 related_task_id 列。
// 各表列定义照抄当时的建表语句，不增不减。
const legacyTaskSchema = `
CREATE TABLE task_chains (
	task_id TEXT PRIMARY KEY,
	description TEXT,
	protocol TEXT DEFAULT 'linear',
	status TEXT DEFAULT 'running',
	phases_json TEXT,
	current_phase TEXT,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE task_chain_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id TEXT NOT NULL,
	phase_id TEXT,
	sub_id TEXT,
	event_type TEXT NOT NULL,
	payload TEXT,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (task_id) REFERENCES task_chains(task_id)
);
CREATE TABLE tasks (
	task_id TEXT PRIMARY KEY,
	description TEXT
);
CREATE TABLE pending_hooks (
	hook_id TEXT PRIMARY KEY,
	description TEXT,
	priority TEXT DEFAULT 'medium',
	context TEXT,
	result_summary TEXT,
	related_task_id TEXT,
	expires_at DATETIME,
	status TEXT DEFAULT 'open',
	tag TEXT,
	summary TEXT,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
`

// newTestDBDir 建一个用完即删的临时项目目录
func newTestDBDir(t *testing.T) string {
	t.Helper()
	projectTempRoot := filepath.Join(".", ".tmp-tests")
	if err := os.MkdirAll(projectTempRoot, 0755); err != nil {
		t.Fatalf("Failed to create test root dir: %v", err)
	}
	tempDir, err := os.MkdirTemp(projectTempRoot, "mcp-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(tempDir) })
	return tempDir
}

// seedLegacyDB 在项目数据目录写出一个 task_chain 下架前的老库
func seedLegacyDB(t *testing.T, projectRoot string) {
	t.Helper()
	dataDir := filepath.Join(projectRoot, DataDirName)
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatalf("Failed to create data dir: %v", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "mcp_memory.db"))
	if err != nil {
		t.Fatalf("Failed to open legacy db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(legacyTaskSchema); err != nil {
		t.Fatalf("Failed to create legacy schema: %v", err)
	}
	// 子表留一行指向父表：外键开启时先删父表会报约束错误
	seed := []string{
		"INSERT INTO task_chains (task_id, description) VALUES ('tc_1', 'legacy chain')",
		"INSERT INTO task_chain_events (task_id, event_type) VALUES ('tc_1', 'phase_start')",
		"INSERT INTO tasks (task_id, description) VALUES ('task_1', 'legacy task')",
		"INSERT INTO pending_hooks (hook_id, description, priority, related_task_id, tag, summary) VALUES ('hook_legacy', 'legacy hook', 'high', 'tc_1', 'auth', '#legacy')",
	}
	for _, q := range seed {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("Failed to seed legacy db: %v", err)
		}
	}
}

func TestMemoryLayer_HealsLegacyTaskSchema(t *testing.T) {
	tempDir := newTestDBDir(t)
	seedLegacyDB(t, tempDir)

	ml, err := NewMemoryLayer(tempDir)
	if err != nil {
		t.Fatalf("Failed to create MemoryLayer: %v", err)
	}
	t.Cleanup(func() { _ = ml.dbManager.Close() })

	count := func(query string, args ...interface{}) int {
		t.Helper()
		var n int
		if err := ml.dbManager.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatalf("Query failed (%s): %v", query, err)
		}
		return n
	}

	// 遗留表与旧列已清
	for _, table := range []string{"task_chain_events", "task_chains", "tasks"} {
		if n := count("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table); n != 0 {
			t.Errorf("Legacy table %s still exists after healSchema", table)
		}
	}
	if n := count("SELECT COUNT(*) FROM pragma_table_info('pending_hooks') WHERE name = 'related_task_id'"); n != 0 {
		t.Errorf("Column pending_hooks.related_task_id still exists after healSchema")
	}

	// 老行保住，新钩子照常读写
	ctx := context.Background()
	hooks, err := ml.ListHooks(ctx, "open")
	if err != nil {
		t.Fatalf("ListHooks failed: %v", err)
	}
	if len(hooks) != 1 || hooks[0].HookID != "hook_legacy" || hooks[0].Description != "legacy hook" ||
		hooks[0].Priority != "high" || hooks[0].Tag != "auth" {
		t.Fatalf("Legacy hook not preserved after healSchema: %+v", hooks)
	}

	newID, err := ml.CreateHook(ctx, "等待用户提供 API 密钥", "high", "auth", 0)
	if err != nil {
		t.Fatalf("CreateHook failed: %v", err)
	}
	if err := ml.ReleaseHook(ctx, newID, "API 密钥已配置并测试通过"); err != nil {
		t.Fatalf("ReleaseHook failed: %v", err)
	}
	if n := count("SELECT COUNT(*) FROM pending_hooks WHERE status = 'open'"); n != 1 {
		t.Errorf("Expected 1 open hook after release, got %d", n)
	}
	if n := count("SELECT COUNT(*) FROM pending_hooks WHERE status = 'closed' AND hook_id = ?", newID); n != 1 {
		t.Errorf("Released hook %s not closed", newID)
	}
}

func TestDatabaseManager_FreshSchemaHasNoTaskTables(t *testing.T) {
	tempDir := newTestDBDir(t)
	dbPath := filepath.Join(tempDir, "mcp_memory.db")

	mgr, err := NewDatabaseManager(dbPath)
	if err != nil {
		t.Fatalf("NewDatabaseManager failed: %v", err)
	}
	rows, err := mgr.Query("SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name")
	if err != nil {
		t.Fatalf("Failed to list tables: %v", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("Failed to scan table name: %v", err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("Failed to iterate tables: %v", err)
	}
	// sqlite_sequence 随 memos 的自增主键一并建出
	want := []string{"memos", "pending_hooks", "sqlite_sequence", "system_state"}
	if len(tables) != len(want) {
		t.Fatalf("Expected tables %v, got %v", want, tables)
	}
	for i := range want {
		if tables[i] != want[i] {
			t.Fatalf("Expected tables %v, got %v", want, tables)
		}
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// 再开一次：清理步骤对已清理的库必须是空操作
	mgr, err = NewDatabaseManager(dbPath)
	if err != nil {
		t.Fatalf("Reopen failed: %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}
