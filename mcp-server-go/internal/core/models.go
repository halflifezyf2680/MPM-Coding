package core

import (
	"database/sql"
	"time"
)

// Memo 原子操作备忘 (SSOT)
type Memo struct {
	ID        int64          `db:"id"`
	Category  string         `db:"category"`
	Entity    string         `db:"entity"`
	Act       string         `db:"act"`
	Path      string         `db:"path"`
	Content   string         `db:"content"`
	SessionID sql.NullString `db:"session_id"`
	Timestamp time.Time      `db:"timestamp"`
}

// ConstraintRule 约束规则
type ConstraintRule struct {
	ID             int64     `db:"id"`
	RuleName       string    `db:"rule_name"`
	Category       string    `db:"category"`
	RuleDefinition string    `db:"rule_definition"` // JSON string
	Description    string    `db:"description"`
	Priority       int       `db:"priority"`
	FilePatterns   string    `db:"file_patterns"` // JSON string
	ExpertScope    string    `db:"expert_scope"`  // JSON string
	IsActive       bool      `db:"is_active"`
	CreatedAt      time.Time `db:"created_at"`
	UpdatedAt      time.Time `db:"updated_at"`
}

// SystemState 全局状态
type SystemState struct {
	Key       string    `db:"key"`
	Value     string    `db:"value"`
	Category  string    `db:"category"`
	UpdatedAt time.Time `db:"updated_at"`
}
