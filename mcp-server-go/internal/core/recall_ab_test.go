package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// A/B 评测：旧实现（改前逐字复制）vs 新 SearchMemos，在真实 memo 库副本上跑。
// 用法：
//   MPM_RECALL_AB_SPEC=path\to\spec.json go test ./internal/core -run TestRecallAB -v
// spec 里 truth_path/truth_entity/truth_content/truth_act 定义"客观相关集"（OR 关系）。

type abQuery struct {
	Q     string `json:"q"`
	Path  string `json:"truth_path"`
	Ent   string `json:"truth_entity"`
	Cont  string `json:"truth_content"`
	Act   string `json:"truth_act"`
}

type abSpec struct {
	DB      string    `json:"db"`
	Queries []abQuery `json:"queries"`
}

func (q abQuery) match(m Memo) bool {
	if q.Path != "" && strings.Contains(strings.ToLower(m.Path), strings.ToLower(q.Path)) {
		return true
	}
	if q.Ent != "" && strings.Contains(strings.ToLower(m.Entity), strings.ToLower(q.Ent)) {
		return true
	}
	if q.Cont != "" && strings.Contains(strings.ToLower(m.Content), strings.ToLower(q.Cont)) {
		return true
	}
	if q.Act != "" && strings.Contains(strings.ToLower(m.Act), strings.ToLower(q.Act)) {
		return true
	}
	return false
}

// ---------- 旧实现（改前版本，逐字复制，仅用于对照） ----------

func legacySearchMemos(ml *MemoryLayer, keywords string, limit int) ([]Memo, error) {
	query := "SELECT id, category, entity, act, path, content, session_id, timestamp FROM memos WHERE 1=1"
	var args []interface{}
	words := recallKeywords(keywords)
	if len(words) > 0 {
		var ors []string
		for _, w := range words {
			ors = append(ors, "(content LIKE ? OR entity LIKE ? OR act LIKE ?)")
			p := "%" + w + "%"
			args = append(args, p, p, p)
		}
		query += " AND (" + strings.Join(ors, " OR ") + ")"
	}
	query += " ORDER BY timestamp DESC LIMIT ?"
	if limit <= 0 {
		limit = 20
	}
	sqlLimit := limit
	if len(words) > 1 {
		sqlLimit = limit * 4
		if sqlLimit < 20 {
			sqlLimit = 20
		}
		if sqlLimit > 100 {
			sqlLimit = 100
		}
	}
	args = append(args, sqlLimit)

	rows, err := ml.dbManager.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var memos []Memo
	for rows.Next() {
		var m Memo
		if err := rows.Scan(&m.ID, &m.Category, &m.Entity, &m.Act, &m.Path, &m.Content, &m.SessionID, &m.Timestamp); err != nil {
			return nil, err
		}
		memos = append(memos, m)
	}
	return legacyRank(memos, words, limit), rows.Err()
}

func legacyRank(memos []Memo, words []string, limit int) []Memo {
	if limit <= 0 {
		limit = 20
	}
	if len(words) == 0 || len(memos) <= 1 {
		if len(memos) > limit {
			return memos[:limit]
		}
		return memos
	}
	type scored struct {
		memo  Memo
		score float64
	}
	var list []scored
	best := 0.0
	for _, m := range memos {
		s := legacyScore(m, words)
		if s <= 0 {
			continue
		}
		if s > best {
			best = s
		}
		list = append(list, scored{m, s})
	}
	if len(list) == 0 {
		return nil
	}
	minScore := math.Max(2.0, best*0.45)
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].score == list[j].score {
			return list[i].memo.Timestamp.After(list[j].memo.Timestamp)
		}
		return list[i].score > list[j].score
	})
	var out []Memo
	for _, it := range list {
		if it.score < minScore {
			continue
		}
		out = append(out, it.memo)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func legacyScore(memo Memo, words []string) float64 {
	entity := strings.ToLower(memo.Entity)
	act := strings.ToLower(memo.Act)
	path := strings.ToLower(memo.Path)
	content := strings.ToLower(memo.Content)
	matches := 0
	score := 0.0
	for _, w := range words {
		ws := 0.0
		if strings.Contains(entity, w) {
			ws += 2.0
		}
		if strings.Contains(act, w) {
			ws += 1.5
		}
		if strings.Contains(path, w) {
			ws += 1.0
		}
		if strings.Contains(content, w) {
			ws += 1.0
		}
		if ws > 0 {
			matches++
			score += ws
		}
	}
	if matches == 0 {
		return 0
	}
	cov := float64(matches) / float64(len(words))
	score += float64(matches-1) * 1.25
	return score * (0.5 + cov)
}

// ---------- 评测 ----------

func TestRecallAB(t *testing.T) {
	specPath := os.Getenv("MPM_RECALL_AB_SPEC")
	if specPath == "" {
		t.Skip("MPM_RECALL_AB_SPEC not set")
	}
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var spec abSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse spec: %v", err)
	}
	if _, err := os.Stat(spec.DB); err != nil {
		t.Fatalf("db not found: %v", err)
	}

	root := filepath.Join(".", ".tmp-tests")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	tmp, err := os.MkdirTemp(root, "recall-ab-*")
	if err != nil {
		t.Fatalf("tmpdir: %v", err)
	}
	defer os.RemoveAll(tmp)

	dataDir := filepath.Join(tmp, DataDirName)
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	target := filepath.Join(dataDir, "mcp_memory.db")
	if err := copyFileAB(spec.DB, target); err != nil {
		t.Fatalf("copy db: %v", err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, statErr := os.Stat(spec.DB + suffix); statErr == nil {
			_ = copyFileAB(spec.DB+suffix, target+suffix)
		}
	}

	ml, err := NewMemoryLayer(tmp)
	if err != nil {
		t.Fatalf("NewMemoryLayer: %v", err)
	}
	all, err := loadAllMemoesForAB(ml)
	if err != nil {
		t.Fatalf("load all: %v", err)
	}

	label := filepath.Base(filepath.Dir(filepath.Dir(spec.DB)))
	fmt.Printf("\n=== %s | memos=%d | queries=%d ===\n", label, len(all), len(spec.Queries))
	fmt.Printf("%-26s %6s %5s %5s %7s %7s %4s %4s %5s %5s\n", "query", "truth", "oldN", "newN", "oldP", "newP", "oT1", "nT1", "oHit", "nHit")

	var oldP, newP float64
	var oldZero, newZero, n, oT1, nT1, oT3, nT3, oHitC, nHitC int
	for _, q := range spec.Queries {
		var truth []Memo
		for _, m := range all {
			if q.match(m) {
				truth = append(truth, m)
			}
		}
		truthSet := make(map[int64]bool, len(truth))
		for _, m := range truth {
			truthSet[m.ID] = true
		}

		oldRes, err := legacySearchMemos(ml, q.Q, 8)
		if err != nil {
			t.Fatalf("legacy search %q: %v", q.Q, err)
		}
		newRes, err := ml.SearchMemos(context.Background(), q.Q, "", 8)
		if err != nil {
			t.Fatalf("new search %q: %v", q.Q, err)
		}

		oldPrec := precisionAB(oldRes, truthSet)
		newPrec := precisionAB(newRes, truthSet)
		oldHit := len(oldRes) > 0 && oldPrec > 0
		newHit := len(newRes) > 0 && newPrec > 0
		oldT1 := len(oldRes) > 0 && truthSet[oldRes[0].ID]
		newT1 := len(newRes) > 0 && truthSet[newRes[0].ID]
		oldT3 := top3HitAB(oldRes, truthSet)
		newT3 := top3HitAB(newRes, truthSet)
		if oldHit {
			oHitC++
		}
		if newHit {
			nHitC++
		}
		fmt.Printf("%-26s %6d %5d %5d %7.2f %7.2f %4t %4t %5t %5t\n",
			truncateAB(q.Q, 26), len(truth), len(oldRes), len(newRes), oldPrec, newPrec, oldT1, newT1, oldHit, newHit)

		n++
		oldP += oldPrec
		newP += newPrec
		if oldT1 {
			oT1++
		}
		if newT1 {
			nT1++
		}
		if oldT3 {
			oT3++
		}
		if newT3 {
			nT3++
		}
		if len(oldRes) == 0 {
			oldZero++
		}
		if len(newRes) == 0 {
			newZero++
		}
	}
	fmt.Printf("\n均值精度: old=%.3f new=%.3f | 零结果: old=%d/%d new=%d/%d | 命中: old=%d new=%d | top1: old=%d new=%d | top3: old=%d new=%d\n",
		oldP/float64(n), newP/float64(n), oldZero, n, newZero, n, oHitC, nHitC, oT1, nT1, oT3, nT3)
}

func top3HitAB(res []Memo, truth map[int64]bool) bool {
	for i := 0; i < len(res) && i < 3; i++ {
		if truth[res[i].ID] {
			return true
		}
	}
	return false
}

func precisionAB(res []Memo, truth map[int64]bool) float64 {
	if len(res) == 0 {
		return 0
	}
	hit := 0
	for _, m := range res {
		if truth[m.ID] {
			hit++
		}
	}
	return float64(hit) / float64(len(res))
}

func loadAllMemoesForAB(ml *MemoryLayer) ([]Memo, error) {
	rows, err := ml.dbManager.Query("SELECT id, category, entity, act, path, content, session_id, timestamp FROM memos")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Memo
	for rows.Next() {
		var m Memo
		if err := rows.Scan(&m.ID, &m.Category, &m.Entity, &m.Act, &m.Path, &m.Content, &m.SessionID, &m.Timestamp); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func copyFileAB(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0644)
}

func truncateAB(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
