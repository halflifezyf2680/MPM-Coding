package core

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// MemoryLayer 记忆层 (SSOT)
type MemoryLayer struct {
	dbManager   *DatabaseManager
	projectRoot string
}

// NewMemoryLayer 创建记忆层实例
func NewMemoryLayer(projectRoot string) (*MemoryLayer, error) {
	mgr, err := GetDBForProject(projectRoot)
	if err != nil {
		return nil, err
	}
	ml := &MemoryLayer{
		dbManager:   mgr,
		projectRoot: projectRoot,
	}

	if err := ml.ensureMemoData(); err != nil {
		fmt.Fprintf(os.Stderr, "[Memory][WARN] memo bootstrap failed: %v\n", err)
	}

	return ml, nil
}

// DBPath 返回底层库文件路径（供工具响应回显目标库）。
func (m *MemoryLayer) DBPath() string {
	return m.dbManager.DBPath()
}

// ========== Memo Management ==========

// memoArchiveEntry 用于持久化到 dev-log-archive 的备份条目
// 设计目标：即使 .mpm-data/mcp_memory.db 丢失，也可以通过重放此日志恢复 memos 表的核心字段。
type memoArchiveEntry struct {
	ID        int64     `json:"id"`
	Category  string    `json:"category"`
	Entity    string    `json:"entity"`
	Act       string    `json:"act"`
	Path      string    `json:"path"`
	Content   string    `json:"content"`
	SessionID string    `json:"session_id,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

var devLogMemoLinePattern = regexp.MustCompile(`^- \[(.*)\] \*\*([^*]+)\*\*: (.*?) \((.*?)\)\s*(.*)$`)

func (m *MemoryLayer) ensureMemoData() error {
	var count int
	if err := m.dbManager.QueryRow("SELECT COUNT(*) FROM memos").Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	archiveRecovered, err := m.recoverMemosFromArchive()
	if err != nil {
		return err
	}
	if archiveRecovered > 0 {
		fmt.Fprintf(os.Stderr, "[Memory] Recovered %d memos from archive\n", archiveRecovered)
		return nil
	}

	devLogRecovered, err := m.recoverMemosFromDevLog()
	if err != nil {
		return err
	}
	if devLogRecovered > 0 {
		fmt.Fprintf(os.Stderr, "[Memory] Recovered %d memos from dev-log.md\n", devLogRecovered)
	}

	return nil
}

func (m *MemoryLayer) recoverMemosFromArchive() (int, error) {
	archivePath := filepath.Join(m.projectRoot, "dev-log-archive", "memo_archive.jsonl")
	if _, err := os.Stat(archivePath); os.IsNotExist(err) {
		return 0, nil
	}

	f, err := os.Open(archivePath)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)

	recovered := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var entry memoArchiveEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}

		ts := entry.Timestamp
		if ts.IsZero() {
			ts = time.Now()
		}

		_, err := m.dbManager.Exec(
			"INSERT INTO memos (category, entity, act, path, content, session_id, timestamp) VALUES (?, ?, ?, ?, ?, ?, ?)",
			entry.Category, entry.Entity, entry.Act, entry.Path, entry.Content, entry.SessionID, ts.Format("2006-01-02 15:04:05"),
		)
		if err != nil {
			continue
		}
		recovered++
	}

	if err := scanner.Err(); err != nil {
		return recovered, err
	}

	return recovered, nil
}

func (m *MemoryLayer) recoverMemosFromDevLog() (int, error) {
	devLogPath := filepath.Join(m.projectRoot, "dev-log.md")
	if _, err := os.Stat(devLogPath); os.IsNotExist(err) {
		return 0, nil
	}

	f, err := os.Open(devLogPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)

	recovered := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		matches := devLogMemoLinePattern.FindStringSubmatch(line)
		if len(matches) != 6 {
			continue
		}

		content := strings.TrimSpace(matches[1])
		timestampStr := strings.TrimSpace(matches[2])
		category := strings.TrimSpace(matches[3])
		entity := strings.TrimSpace(matches[4])
		act := strings.TrimSpace(matches[5])

		ts := parseMemoTimestamp(timestampStr)
		_, err := m.dbManager.Exec(
			"INSERT INTO memos (category, entity, act, path, content, session_id, timestamp) VALUES (?, ?, ?, ?, ?, ?, ?)",
			category, entity, act, "", content, "rebuild-devlog", ts.Format("2006-01-02 15:04:05"),
		)
		if err != nil {
			continue
		}
		recovered++
	}

	if err := scanner.Err(); err != nil {
		return recovered, err
	}

	return recovered, nil
}

func parseMemoTimestamp(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Now()
	}

	layouts := []string{
		"2006-01-02 15:04:05",
		"2006/01/02 15:04:05",
		time.RFC3339,
		"2006-01-02T15:04:05Z07:00",
	}

	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
			return t
		}
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}

	return time.Now()
}

// AddMemos 批量添加原子操作备忘
func (m *MemoryLayer) AddMemos(ctx context.Context, items []Memo) ([]int64, error) {
	if len(items) == 0 {
		return nil, nil
	}

	sessionID := fmt.Sprintf("%x", time.Now().UnixNano())[:8]
	var ids []int64
	var archives []memoArchiveEntry

	now := time.Now()

	for _, item := range items {
		res, err := m.dbManager.Exec(
			"INSERT INTO memos (category, entity, act, path, content, session_id) VALUES (?, ?, ?, ?, ?, ?)",
			item.Category, item.Entity, item.Act, item.Path, item.Content, sessionID,
		)
		if err != nil {
			return nil, err
		}
		id, _ := res.LastInsertId()
		ids = append(ids, id)

		// 构造归档条目（与 DB 解耦，作为物理备份和重放来源）
		entry := memoArchiveEntry{
			ID:       id,
			Category: item.Category,
			Entity:   item.Entity,
			Act:      item.Act,
			Path:     item.Path,
			Content:  item.Content,
			// 这里使用 AddMemos 调用时的时间戳，精度足以支撑后续审计与恢复
			Timestamp: now,
		}
		if sessionID != "" {
			entry.SessionID = sessionID
		}
		archives = append(archives, entry)
	}

	// 触发同步 dev-log.md
	go m.SyncDevLog()

	// 异步追加写入 dev-log-archive 作为独立物理备份
	if len(archives) > 0 {
		go m.appendMemoArchive(archives)
	}

	// 写后主动 checkpoint（TRUNCATE）：主库 mtime 与数据同步并回收 wal 文件，
	// 避免"数据藏在 WAL 里、按主库 mtime 排查必然漏"的观测陷阱。
	// 单连接（MaxOpenConns=1）无并发 reader，TRUNCATE 不会阻塞。失败不影响写入结果。
	if _, err := m.dbManager.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		fmt.Fprintf(os.Stderr, "[Memory][WARN] wal_checkpoint: %v\n", err)
	}

	return ids, nil
}

// SearchMemos 搜索备忘录
func (m *MemoryLayer) SearchMemos(ctx context.Context, keywords string, category string, limit int) ([]Memo, error) {
	query := "SELECT id, category, entity, act, path, content, session_id, timestamp FROM memos WHERE 1=1"
	var args []interface{}
	words := recallKeywords(keywords) // 评分基准：原 token
	terms := expandRecallTerms(words) // SQL 候选：原 token + 中文 bigram

	if category != "" {
		query += " AND category = ?"
		args = append(args, category)
	}

	if len(terms) > 0 {
		// 宽进严出：支持空格和逗号拆分关键词，逻辑或(OR)匹配。
		// path 必须参与过滤：编码场景最自然的查询就是"这个文件/符号之前怎么定的"。
		var orConditions []string
		for _, term := range terms {
			orConditions = append(orConditions, "(content LIKE ? OR entity LIKE ? OR act LIKE ? OR path LIKE ?)")
			pattern := "%" + term + "%"
			args = append(args, pattern, pattern, pattern, pattern)
		}
		query += " AND (" + strings.Join(orConditions, " OR ") + ")"
	}

	// 候选排序不能只按时间：中文 bigram 展开后候选变宽，按时间截断会把老但精确的记录挤出窗口。
	if limit <= 0 {
		limit = 8
	}
	// 先用 SQL 侧命中权重（entity/path 3 > act 2 > content 1）排一次，再进内存精排。
	sqlLimit := limit * 20
	if sqlLimit < 120 {
		sqlLimit = 120
	}
	if sqlLimit > 2000 {
		sqlLimit = 2000
	}
	if len(terms) > 0 {
		var orderParts []string
		var orderArgs []interface{}
		for _, term := range terms {
			pattern := "%" + term + "%"
			orderParts = append(orderParts, "(CASE WHEN entity LIKE ? THEN 3 ELSE 0 END + CASE WHEN path LIKE ? THEN 3 ELSE 0 END + CASE WHEN act LIKE ? THEN 2 ELSE 0 END + CASE WHEN content LIKE ? THEN 1 ELSE 0 END)")
			orderArgs = append(orderArgs, pattern, pattern, pattern, pattern)
		}
		query += " ORDER BY (" + strings.Join(orderParts, " + ") + ") DESC, timestamp DESC LIMIT ?"
		args = append(args, orderArgs...)
	} else {
		query += " ORDER BY timestamp DESC LIMIT ?"
	}
	args = append(args, sqlLimit)

	start := time.Now()
	rows, err := m.dbManager.Query(query, args...)
	if err != nil {
		m.appendRecallDebug(keywords, terms, nil, 0, time.Since(start), err)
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
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历搜索结果失败: %w", err)
	}
	results := rankAndPruneMemos(memos, words, limit)
	// 追加式召回日志：覆盖写等于没有日志，无法做命中率回归。
	m.appendRecallDebug(keywords, terms, results, len(memos), time.Since(start), nil)
	return results, nil
}

type scoredMemo struct {
	memo  Memo
	score float64
}

func recallKeywords(keywords string) []string {
	keywords = strings.ReplaceAll(keywords, ",", " ")
	raw := strings.Fields(strings.ToLower(keywords))
	seen := make(map[string]bool, len(raw))
	var words []string
	for _, w := range raw {
		w = strings.TrimSpace(w)
		if w == "" || seen[w] {
			continue
		}
		seen[w] = true
		words = append(words, w)
	}
	return words
}

func rankAndPruneMemos(memos []Memo, words []string, limit int) []Memo {
	if limit <= 0 {
		limit = 20
	}
	if len(words) == 0 || len(memos) <= 1 {
		if len(memos) > limit {
			return memos[:limit]
		}
		return memos
	}

	var scored []scoredMemo
	bestScore := 0.0
	for _, memo := range memos {
		score := scoreMemoRecall(memo, words)
		if score <= 0 {
			continue
		}
		if score > bestScore {
			bestScore = score
		}
		scored = append(scored, scoredMemo{memo: memo, score: score})
	}
	if len(scored) == 0 {
		return nil
	}

	// 阈值只做相对剪枝：多关键词保留 best×0.35 以上；
	// 单关键词不做绝对下限——旧实现 max(2.0, …) 会丢弃只命中正文/路径（最高 1.5 分）的记录。
	minScore := 0.0
	if len(words) > 1 {
		minScore = bestScore * 0.35
	}
	sort.SliceStable(scored, func(i, j int) bool { return scored[i].score > scored[j].score })

	var out []Memo
	for _, item := range scored {
		if item.score < minScore {
			continue
		}
		out = append(out, item.memo)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func scoreMemoRecall(memo Memo, words []string) float64 {
	entity := strings.ToLower(memo.Entity)
	act := strings.ToLower(memo.Act)
	path := strings.ToLower(memo.Path)
	content := strings.ToLower(memo.Content)

	// path 与 entity 同权：编码场景里"按文件/符号查"是最强信号。
	fields := []struct {
		text   string
		weight float64
	}{
		{entity, 2.0},
		{act, 1.5},
		{path, 2.0},
		{content, 1.0},
	}

	matches := 0
	score := 0.0
	for _, word := range words {
		wordScore := 0.0
		exact := false
		for _, f := range fields {
			if strings.Contains(f.text, word) {
				wordScore += f.weight
				exact = true
			}
		}
		// 中文长词的精确子串未命中时，按 bigram 覆盖率给部分分（≥50% 起算），
		// 否则 bigram 只放开了候选、排序阶段仍会被原 token 匹配不到而丢弃。
		if !exact && hasCJK(word) {
			for _, f := range fields {
				if cov := bigramCoverage(f.text, word); cov > 0 {
					wordScore += f.weight * 0.7 * cov
				}
			}
		}
		if wordScore > 0 {
			matches++
			score += wordScore
		}
	}
	if matches == 0 {
		return 0
	}
	coverage := float64(matches) / float64(len(words))
	score += float64(matches-1) * 1.25
	score *= 0.5 + coverage
	return score
}

// isCJKRune 判断是否 CJK 统一表意文字（含扩展 A 与兼容区）。
func isCJKRune(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3400 && r <= 0x4DBF) || (r >= 0xF900 && r <= 0xFAFF)
}

// hasCJK 判断字符串是否含 CJK 字符。
func hasCJK(s string) bool {
	for _, r := range s {
		if isCJKRune(r) {
			return true
		}
	}
	return false
}

// cjkBigrams 为一个中文词生成相邻双字片段（只取两字都是 CJK 的片段；<4 字不拆）。
func cjkBigrams(word string) []string {
	runes := []rune(word)
	if len(runes) < 4 {
		return nil
	}
	out := make([]string, 0, len(runes)-1)
	for i := 0; i+1 < len(runes); i++ {
		if isCJKRune(runes[i]) && isCJKRune(runes[i+1]) {
			out = append(out, string(runes[i:i+2]))
		}
	}
	return out
}

// expandRecallTerms 生成 SQL 候选词：英文/短词原样保留，≥4 字中文词拆成 bigram。
// bigram 只用于放宽候选，排序仍按原 token（见 scoreMemoRecall 的部分分分支）。
func expandRecallTerms(words []string) []string {
	seen := make(map[string]bool, len(words)*2)
	out := make([]string, 0, len(words)*2)
	add := func(t string) {
		if t == "" || seen[t] {
			return
		}
		seen[t] = true
		out = append(out, t)
	}
	for _, w := range words {
		bgs := cjkBigrams(w)
		if len(bgs) == 0 {
			add(w)
			continue
		}
		for _, bg := range bgs {
			add(bg)
		}
	}
	return out
}

// bigramCoverage 计算 token 的 bigram 在 haystack 中的覆盖率（0~1）。
func bigramCoverage(haystack, token string) float64 {
	bgs := cjkBigrams(token)
	if len(bgs) == 0 {
		return 0
	}
	hit := 0
	for _, bg := range bgs {
		if strings.Contains(haystack, bg) {
			hit++
		}
	}
	return float64(hit) / float64(len(bgs))
}

// recallDebugMaxBytes 限制召回日志体积，超过则清空重记（防长期滞涨）。
const recallDebugMaxBytes = 2 << 20

// appendRecallDebug 追加一条 JSON 行：查询词、实际检索项、候选数、返回 id、耗时。
// 覆盖写等于没有日志；追加式才能算"某类查询的命中率是否退化"。
func (m *MemoryLayer) appendRecallDebug(keywords string, terms []string, results []Memo, candidates int, elapsed time.Duration, err error) {
	logPath := filepath.Join(m.projectRoot, DataDirName, "recall_debug.log")
	if st, statErr := os.Stat(logPath); statErr == nil && st.Size() > recallDebugMaxBytes {
		_ = os.Truncate(logPath, 0)
	}
	ids := make([]int64, 0, len(results))
	for _, r := range results {
		ids = append(ids, r.ID)
	}
	entry := map[string]interface{}{
		"time":       time.Now().Format(time.RFC3339),
		"keywords":   keywords,
		"terms":      terms,
		"candidates": candidates,
		"returned":   len(results),
		"ids":        ids,
		"elapsed_ms": elapsed.Milliseconds(),
	}
	if err != nil {
		entry["error"] = err.Error()
	}
	line, jsonErr := json.Marshal(entry)
	if jsonErr != nil {
		return
	}
	f, openErr := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if openErr != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

// SyncDevLog 同步更新 dev-log.md
func (m *MemoryLayer) SyncDevLog() {
	rows, err := m.dbManager.Query(`
		SELECT 
			id, content, timestamp, category, entity, act, path, session_id 
		FROM memos ORDER BY id DESC LIMIT 100`)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[SyncDevLog] Query failed: %v\n", err)
		return
	}
	defer rows.Close()

	var memos []Memo
	for rows.Next() {
		var m Memo
		// Physical order: 0:id, 1:content, 2:timestamp, 3:category, 4:entity, 5:act, 6:path, 7:session_id
		err := rows.Scan(
			&m.ID, &m.Content, &m.Timestamp, &m.Category, &m.Entity, &m.Act,
			&m.Path, &m.SessionID,
		)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[SyncDevLog] Scan failed: %v\n", err)
			continue
		}
		memos = append(memos, m)
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "[SyncDevLog] rows iteration error: %v\n", err)
		return
	}
	// memos 已经是从数据库按 id DESC 取出的，直接使用

	projectName := filepath.Base(m.projectRoot)
	var lines []string
	lines = append(lines, fmt.Sprintf("# Dev Log: %s (Surgical Snapshot)", projectName))
	lines = append(lines, "")
	lines = append(lines, "<!-- 由 MPM-Go 自动生成，请勿手动编辑 -->")
	lines = append(lines, "")

	for _, memo := range memos {
		// Convert UTC timestamp to Local time
		// Assuming DB stores UTC, and Scan reads it as UTC (or we treat it as such)
		// We explicitly convert to Local for display.
		displayTime := memo.Timestamp.In(time.Local).Format("2006-01-02 15:04:05")

		// Revert to Python-like format: - [Content] **Time**: Category (Entity) Act
		// This matches the format expected by the user and legacy logs.
		line := fmt.Sprintf("- [%s] **%s**: %s (%s) %s",
			memo.Content, displayTime, memo.Category, memo.Entity, memo.Act)
		lines = append(lines, line)
	}

	devLogPath := filepath.Join(m.projectRoot, "dev-log.md")
	os.WriteFile(devLogPath, []byte(strings.Join(lines, "\n")), 0644)
}

// appendMemoArchive 将新增的 memo 以 JSONL 形式追加写入 dev-log-archive 目录
// 路径示例：<project_root>/dev-log-archive/memo_archive.jsonl
// 说明：
// - 采用 append-only 设计，不做就地修改，便于事后重放恢复数据库
// - 写入失败不会影响主流程，只在 stderr 打印告警
func (m *MemoryLayer) appendMemoArchive(entries []memoArchiveEntry) {
	if len(entries) == 0 {
		return
	}

	archiveDir := filepath.Join(m.projectRoot, "dev-log-archive")
	if err := os.MkdirAll(archiveDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "[MemoArchive] MkdirAll failed: %v\n", err)
		return
	}

	archivePath := filepath.Join(archiveDir, "memo_archive.jsonl")
	f, err := os.OpenFile(archivePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[MemoArchive] OpenFile failed: %v\n", err)
		return
	}
	defer f.Close()

	encoder := json.NewEncoder(f)
	for _, e := range entries {
		if err := encoder.Encode(e); err != nil {
			fmt.Fprintf(os.Stderr, "[MemoArchive] Encode failed: %v\n", err)
			// 不中断后续写入，尽可能多地保留可用记录
		}
	}
}

// ========== Retrieval Operations ==========

// QueryMemos 检索备忘
func (m *MemoryLayer) QueryMemos(ctx context.Context, keywords, category string, limit int) ([]Memo, error) {
	query := `
		SELECT 
			id, content, timestamp, category, entity, act, path, session_id 
		FROM memos WHERE 1=1`
	var params []interface{}

	if category != "" {
		query += " AND category = ?"
		params = append(params, category)
	}

	if keywords != "" {
		// 亮窃谓：此处将词句拆解，若有一词相合，即入奏报。
		// 待日后功力深厚，再行复杂之权重排序。
		words := strings.Fields(strings.ReplaceAll(keywords, ",", " "))
		if len(words) > 0 {
			var subConditions []string
			for _, w := range words {
				subConditions = append(subConditions, "(entity LIKE ? OR act LIKE ? OR content LIKE ?)")
				pattern := "%" + w + "%"
				params = append(params, pattern, pattern, pattern)
			}
			query += " AND (" + strings.Join(subConditions, " OR ") + ")"
		}
	}

	query += " ORDER BY id DESC LIMIT ?"
	params = append(params, limit)

	rows, err := m.dbManager.Query(query, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []Memo
	for rows.Next() {
		var item Memo
		// Physical order: 0:id, 1:content, 2:timestamp, 3:category, 4:entity, 5:act, 6:path, 7:session_id
		err := rows.Scan(
			&item.ID, &item.Content, &item.Timestamp, &item.Category, &item.Entity, &item.Act,
			&item.Path, &item.SessionID,
		)
		if err != nil {
			continue
		}
		results = append(results, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历 memo 结果失败: %w", err)
	}
	return results, nil
}

// SaveState 保存系统状态
func (m *MemoryLayer) SaveState(ctx context.Context, key, value, category string) error {
	query := `INSERT INTO system_state (key, value, category, updated_at) 
			  VALUES (?, ?, ?, CURRENT_TIMESTAMP)
			  ON CONFLICT(key) DO UPDATE SET 
			  value=excluded.value, 
			  category=excluded.category, 
			  updated_at=CURRENT_TIMESTAMP`
	_, err := m.dbManager.Exec(query, key, value, category)
	return err
}

// GetState 获取系统状态
func (m *MemoryLayer) GetState(ctx context.Context, key string) (string, error) {
	var value string
	err := m.dbManager.QueryRow("SELECT value FROM system_state WHERE key = ?", key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return value, err
}

// ========== Hook Management ==========

// Hook 待办钩子
type Hook struct {
	HookID      string // mapped to hook_id
	Description string
	Priority    string
	Tag         string
	Status      string
	ExpiresAt   sql.NullTime
	CreatedAt   time.Time
	Summary     string
}

// CreateHook 创建待办钩子
func (m *MemoryLayer) CreateHook(ctx context.Context, description, priority, tag string, expiresHours int) (string, error) {
	// 生成 Hook ID (hook_hex5)
	// 使用纳秒的低 20 位生成 5 位 16 进制字符串 (约 100 万空间，足以区分)
	nano := time.Now().UnixNano()
	suffix := fmt.Sprintf("%x", nano&0xFFFFF)
	hookID := fmt.Sprintf("hook_%s", suffix)

	var expiresAt sql.NullTime
	if expiresHours > 0 {
		expiresAt.Time = time.Now().Add(time.Duration(expiresHours) * time.Hour)
		expiresAt.Valid = true
	}

	query := `INSERT INTO pending_hooks (
		hook_id, description, priority, tag, status, 
		expires_at, summary
	) VALUES (?, ?, ?, ?, 'open', ?, ?)`

	// summary 显示为 #后缀
	summary := fmt.Sprintf("#%s", suffix)

	_, err := m.dbManager.Exec(
		query,
		hookID, description, priority, tag, expiresAt, summary,
	)
	if err != nil {
		return "", err
	}
	return hookID, nil
}

// ListHooks 列出钩子
func (m *MemoryLayer) ListHooks(ctx context.Context, status string) ([]Hook, error) {
	query := `
		SELECT 
			hook_id, description, priority, tag, status, 
			created_at, expires_at, summary 
		FROM pending_hooks 
		WHERE status = ? 
		ORDER BY created_at DESC`

	rows, err := m.dbManager.Query(query, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hooks []Hook
	for rows.Next() {
		var h Hook
		var summary sql.NullString
		if err := rows.Scan(
			&h.HookID, &h.Description, &h.Priority, &h.Tag, &h.Status,
			&h.CreatedAt, &h.ExpiresAt, &summary,
		); err != nil {
			continue
		}
		h.Summary = summary.String
		hooks = append(hooks, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历 hooks 结果失败: %w", err)
	}
	return hooks, nil
}

// ReleaseHook 释放钩子
func (m *MemoryLayer) ReleaseHook(ctx context.Context, hookID string, resultSummary string) error {
	_, err := m.dbManager.Exec(
		"UPDATE pending_hooks SET status = 'closed', result_summary = ? WHERE hook_id = ?",
		resultSummary, hookID,
	)
	return err
}
