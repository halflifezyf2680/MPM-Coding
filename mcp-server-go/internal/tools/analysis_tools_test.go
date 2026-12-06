package tools

import (
	"mcp-server-go/internal/services"
	"strings"
	"testing"
)

func TestRenderImpactAlarmFramesDirectCallersAsPreChangeRisk(t *testing.T) {
	result := &services.ImpactResult{
		TargetFile:      "internal/tools/analysis_tools.go",
		TargetLine:      39,
		RiskLevel:       "medium",
		ComplexityScore: 18,
		AffectedNodes:   2,
		DirectCallers: []services.CallerInfo{
			{
				Node: services.Node{
					Name:      "RegisterAnalysisTools",
					FilePath:  "internal/tools/analysis_tools.go",
					LineStart: 39,
				},
			},
		},
	}

	out := renderImpactAlarm("wrapImpact", result)
	if !strings.Contains(out, "改动风险报警") {
		t.Fatalf("expected impact output to be framed as a change-risk alarm, got:\n%s", out)
	}
	if !strings.Contains(out, "有明显风险时，改之前先看这些点") {
		t.Fatalf("expected impact output to tell the LLM to inspect obvious risks before editing, got:\n%s", out)
	}
	if !strings.Contains(out, "明显风险点（改前优先检查）") {
		t.Fatalf("expected direct callers to be labeled as pre-change risk points, got:\n%s", out)
	}
	if strings.Contains(out, "候选影响锚点") || strings.Contains(out, "完整影响证明") {
		t.Fatalf("expected impact output not to imply a complete impact proof or old anchor framing, got:\n%s", out)
	}
}

func TestRenderImpactAlarmDoesNotTreatNoStaticCallersAsSafe(t *testing.T) {
	result := &services.ImpactResult{
		TargetFile:      "cmd/server/main.go",
		TargetLine:      20,
		RiskLevel:       "low",
		ComplexityScore: 3,
		AffectedNodes:   0,
	}

	out := renderImpactAlarm("Run", result)
	if !strings.Contains(out, "未发现明显静态调用者") {
		t.Fatalf("expected no-caller output to say no obvious static callers were found, got:\n%s", out)
	}
	if !strings.Contains(out, "不等于修改一定安全") {
		t.Fatalf("expected no-caller output not to imply safety, got:\n%s", out)
	}
}

// 标题用的是调用方传入的名字，实际分析的是哪个符号必须另外写明；有同名定义时一并提示
func TestRenderImpactAlarmNamesTargetAndFlagsSameNameDefinitions(t *testing.T) {
	result := &services.ImpactResult{
		TargetFile:    "D:/proj/internal/tools/a.go",
		TargetLine:    47,
		SameNameCount: 2,
		SameNameDefs: []services.SymbolSite{
			{FilePath: "D:/proj/internal/core/b.go", LineStart: 30},
			{FilePath: "D:/proj/internal/core/c.go", LineStart: 12},
		},
	}

	out := renderImpactAlarm("Shared", result)
	for _, want := range []string{
		"分析对象: `D:/proj/internal/tools/a.go:47`",
		"同名定义还有 2 处",
		"internal/core/b.go:30、D:/proj/internal/core/c.go:12",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected impact output to contain %q, got:\n%s", want, out)
		}
	}

	if out := renderImpactAlarm("Run", &services.ImpactResult{TargetFile: "a.go", TargetLine: 1}); strings.Contains(out, "同名定义") {
		t.Fatalf("an unambiguous target must not carry a same-name warning, got:\n%s", out)
	}
}
