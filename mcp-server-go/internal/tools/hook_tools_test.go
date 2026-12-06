package tools

import (
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

// 可选参数的 json tag 必须带 omitempty，否则会被反射进 required，客户端被迫逐个传值。
func TestSystemHookSchema_OnlyModeRequired(t *testing.T) {
	tool := mcp.NewTool("system_hook", mcp.WithInputSchema[SystemHookArgs]())

	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(tool.RawInputSchema, &schema); err != nil {
		t.Fatalf("Failed to unmarshal input schema: %v", err)
	}
	if len(schema.Required) != 1 || schema.Required[0] != "mode" {
		t.Errorf("Expected required=[mode], got %v", schema.Required)
	}
	if _, ok := schema.Properties["task_id"]; ok {
		t.Errorf("task_id should not be part of system_hook schema")
	}
}
