package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testFactHeader 与真实文件表头保持一致，仅测试用（factHeader 常量已随写入端下架删除）。
const testFactHeader = "# Known Facts\n\n| 状态 | 类型 | 内容 | scope |\n|---|---|---|---|\n"

func writeFactFile(t *testing.T, root, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, factFileName), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestParseFactTable(t *testing.T) {
	content := `# Known Facts

| 状态 | 类型 | 内容 | scope |
|---|---|---|---|
| active | 铁律 | 测试必须先失败 | project |
| candidate | success_pattern | 待验证经验 | symbol:get_db |
| rejected | 避坑 | 已证伪 | project |
| bogus | note | 非法状态行 | project |
| 列数不足
| active | note | 缺 scope 列 |
`
	rows, warnings := parseFactTable(content)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3 (active/candidate/rejected), got %+v", len(rows), rows)
	}
	if rows[0].Type != "铁律" || rows[1].Scope != "symbol:get_db" {
		t.Fatalf("unexpected rows: %+v", rows)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "非法状态") {
		t.Fatalf("warnings = %v, want 1 illegal-status warning", warnings)
	}
}

func TestRenderRecallFacts(t *testing.T) {
	t.Run("missing file returns empty", func(t *testing.T) {
		if got := renderRecallFacts(t.TempDir(), "cache", 10); got != "" {
			t.Fatalf("want empty, got %q", got)
		}
	})

	t.Run("filters status and non-matching, orders pitfall first", func(t *testing.T) {
		root := t.TempDir()
		var sb strings.Builder
		sb.WriteString(testFactHeader)
		sb.WriteString("| active | success_pattern | cache the go build artifacts | project |\n")
		sb.WriteString("| active | 避坑 | cache must be invalidated on config change | project |\n")
		sb.WriteString("| candidate | success_pattern | cache everything aggressively | project |\n")
		sb.WriteString("| rejected | 避坑 | cache is unnecessary | project |\n")
		writeFactFile(t, root, sb.String())

		got := renderRecallFacts(root, "cache", 10)
		if !strings.Contains(got, "cache must be invalidated") || !strings.Contains(got, "cache the go build") {
			t.Fatalf("expected both matching active rows:\n%s", got)
		}
		if strings.Contains(got, "aggressively") || strings.Contains(got, "unnecessary") {
			t.Fatalf("candidate/rejected must be filtered:\n%s", got)
		}
		// 避坑优先于 success_pattern
		if strings.Index(got, "cache must be invalidated") > strings.Index(got, "cache the go build") {
			t.Fatalf("pitfall should rank first:\n%s", got)
		}
		if !strings.Contains(got, factFileName) {
			t.Fatalf("should mention fact file path:\n%s", got)
		}
	})

	t.Run("no keyword hit returns empty", func(t *testing.T) {
		root := t.TempDir()
		writeFactFile(t, root, testFactHeader+"| active | note | totally unrelated content | project |\n")
		if got := renderRecallFacts(root, "cache", 10); got != "" {
			t.Fatalf("want empty on no hit, got %q", got)
		}
	})

	t.Run("warns when active exceeds threshold", func(t *testing.T) {
		root := t.TempDir()
		var sb strings.Builder
		sb.WriteString(testFactHeader)
		for i := 0; i < factActiveThreshold+1; i++ {
			sb.WriteString("| active | note | cache row whatever | project |\n")
		}
		writeFactFile(t, root, sb.String())

		got := renderRecallFacts(root, "cache", 10)
		if !strings.Contains(got, "建议人工去重") {
			t.Fatalf("threshold warning missing:\n%s", got)
		}
		if got := strings.Count(got, "- **[note]**"); got > 10 {
			t.Fatalf("limit not applied: %d rows", got)
		}
	})
}

