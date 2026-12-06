# MPM Complete Manual

[中文](MANUAL.md) | English

---

## Table of Contents

1. [Core Concepts](#1-core-concepts)
2. [Tool Reference](#2-tool-reference)
3. [Workflows](#3-workflows)
4. [FAQ](#4-faq)

---

## 1. Core Concepts

```
Locate ──▶ Analyze ──▶ Execute ──▶ Record
code_search  code_impact  memo
```
- **Short tasks**: `code_search -> code_impact -> edit -> memo`
- **Blocked**: suspend with `system_hook`

### 1.1 AST Indexing

`initialize_project` triggers background index build. The process:

1. Tree-sitter (Rust-side, rayon parallelism) parses source code, extracting symbols such as functions/classes/methods/type definitions/constants/macros/namespaces
2. Generates `canonical_id` (globally unique) for each symbol, with type-prefixed IDs: `func:`, `class:`, `typedef:`, `macro:`, `const:`, `namespace:`
3. Builds call edges (caller -> callee), forming a call graph
4. Writes to `symbols.db` (SQLite)

The indexing strategy uses a two-phase design. Phase 1 places no restrictions on file types; the Rust side adaptively parses all tree-sitter-supported languages based on actual file extensions. Only when Phase 1 fails does it fall back to Phase 2 (parsing only files corresponding to the tech stack detected by the Go side).

After file changes, there is no need to manually rebuild the index. MPM starts file monitoring (2000ms debounce) upon initialization. Changed files are marked as stale, and the next tool call automatically triggers incremental indexing -- only the modified files are re-parsed, not a full scan.

`code_search` queries this database. `code_impact` performs BFS link discovery + Dice Random Walk complexity scoring on the call graph.

Supported languages: Go, Rust, Python, TS/JS, Java, C/C++, HTML, CSS.

### 1.2 Context Cleaning & Attention Convergence

The core bottleneck in AI coding isn't model capability -- it's **too much garbage in the context window**.

In a 5,000-file project, if the AI relies on reading files to understand code, it either reads everything (token explosion) or guesses which files to read (missing critical dependencies). Both approaches are disastrous.

MPM tools don't do IDE things -- completions, go-to-definition, rename. AI clients already handle those. MPM solves a different problem: **how to make the AI understand code structure with minimal tokens**.

- `code_search` returns the exact location of a symbol definition -- not a pile of grep results
- `code_impact` returns the full call chain panorama -- not making the AI guess file by file who calls it
- `flow_trace` returns the main business logic chain -- not a directory listing
- `project_map` returns a structured symbol inventory -- not `ls` output

The **output** of these tools constitutes context cleaning -- injecting only deterministic structural information, filtering out noise. The AI no longer needs to blindly search through oceans of code. Tool outputs have already focused its attention on the few symbols and relationships that matter.

This is **attention convergence**: from "guessing files" to "querying symbols", from "reading entire files" to "following call chains". What's truly valuable is the effect these results produce once injected into the AI's context.

[View interactive architecture diagram](https://halflifezyf2680.github.io/MPM-Coding/architecture.html)

---

## 2. Tool Reference

### 2.0 Overview

| # | Tool | Category | One-liner |
|---|------|----------|-----------|
| 1 | `initialize_project` | System | Initialize project environment, AST index, and file monitoring |
| 2 | `index_status` | System | Check index build progress |
| 3 | `project_map` | Navigation | Adaptive project structure + symbol inventory + complexity markers |
| 4 | `flow_trace` | Navigation | Call chain tracing + side effect detection + stage analysis |
| 5 | `code_search` | Navigation | 5-layer degradation symbol lookup + ripgrep deep context reverse lookup |
| 6 | `code_impact` | Safety | BFS chain discovery + Dice Random Walk complexity scoring |
| 7 | `system_hook` | Execution | Block suspend / resume |
| 8 | `memo` | Memory | Change record (SSOT + disaster recovery) |
| 9 | `system_recall` | Memory | Search history (Memo + experience fact table, facts shown first) |
| 10 | `persona` | Enhancement | AI personality switching |
| 11 | `open_timeline` | Enhancement | Project evolution timeline visualization |
| 12 | `ensure_languages` | System | Scan project file extensions, download missing tree-sitter grammars |

---

### 2.1 initialize_project

Initialize project environment. **Prerequisite for all other operations.**

**Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `project_root` | string | No | Absolute path to project root. Auto-detected if empty. |
| `force_full_index` | boolean | No | Full rebuild: re-parse every file and re-link all call edges. Use when the index is broken. Default: false, incremental by file changes. |
| `skip_rules` | boolean | No | Skip AGENTS.md protocol injection. Before calling, the LLM checks its own context: pass true if the system prompt already contains the MPM protocol (e.g. a user-level AGENTS.md) to avoid double injection. Default: false. |

**Full behavior**:

1. **Path safety validation**: Filters dangerous paths (`.`, `..`, `/`, volume roots, etc.), blocks system directories, IDE runtime directories, and sensitive directories from initialization. Only exception: directory contains `.git`
2. **Legacy migration**: When `.mcp-data` (old format) is detected, automatically migrates to `.mpm-data` (rename or copy+fallback), leaving `MIGRATED.txt` after migration
3. **Tech stack detection**: Recursively scans file extensions (max depth 8 levels), detects 6 tech stacks (Python / Frontend / Go / Rust / C++ / Java), integrates `.gitignore` parsing to ignore directories
4. **Create data directory**: `.mpm-data/` (SQLite databases + index files)
5. **Initialize memory layer**: `mcp_memory.db` (Memo / Hook); experience facts live in `known-facts.md` at the project root
6. **Start AST index build in background**: Two-phase strategy (full index first -> whitelist fallback), executes asynchronously without blocking; the response states plainly that the index is not ready yet
7. **Start file monitoring**: 2000ms debounce, changes marked as stale, triggers incremental indexing on next tool call; re-initialization stops the previous project's watcher first
8. **Inject project protocol**: injects the MPM protocol as a marker-delimited block at the top of the project root `AGENTS.md` (idempotent replacement, content outside the block untouched), loaded automatically by clients

**Index-tool entry guard** (shared by code_search / project_map / flow_trace / code_impact): when the project is unbound, the index database is missing, a background build is still running, or the last build failed, the tool intercepts the call and asks for `initialize_project` instead of silently rebuilding the index. A deleted index database is intercepted the same way and only comes back after an explicit initialize.

**Project root binding** (three-tier trust chain, executed at startup and when left empty):

| Tier | Signal | Semantics | Behavior |
|------|--------|-----------|----------|
| 1 | `MPM_PROJECT_ROOT` env (the only explicit channel) | Present declaration | Invalid/missing path → refuse to bind with an error, no crash |
| 2 | Search upward from CWD for `.mpm-data/project_config.json` anchor | Recovery of a past declaration (the initialize_project confirmation) | Validates anchor root matches its directory (clone-carried/moved anchors are void); on failure falls through to tier 3 with a log line |
| 3 | CWD + VCS markers (`.git/.svn/.hg`) | Convention fallback when nothing is declared | Stops non-VCS client directories; monorepo subpackage launches recover the root via tier 2 |

- Binding essentials (source / root / DB path) are logged at startup; memo and system_hook echo the target DB in write responses — a wrong binding is exposed in a single call.
- Per client: ZCode / Claude Code / Codex work zero-config (cwd is the root); when the client's working directory is not the project root (e.g. desktop agent profile dirs), set `MPM_PROJECT_ROOT` or run `initialize_project` first; mcpb installs expose the `MPM_PROJECT_ROOT` field.
- MCP roots: not integrated. Trigger condition = first real-world case of "client cwd ≠ root AND rootsCapability declared"; then roots/list joins as the signal below env.

---

### 2.2 index_status

Check AST index build progress.

**Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `project_root` | string | No | Uses current session project if empty. |

**Returns**:
- `index_status`: status (running/success/failed), mode (auto/full), started_at, finished_at, total_files, elapsed_ms
- `heartbeat`: processed / total progress
- `db_file_sizes`: symbols.db / symbols.db-wal / symbols.db-shm file sizes

---

### 2.3 project_map

Project structure navigation. Two view modes, adaptive output.

**Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `level` | string | No | `structure` (directory tree) / `symbols` (symbol inventory + complexity). Default: symbols |
| `scope` | string | No | Directory scope (relative path). Empty = entire project. |

**structure view**: Directories sorted by file count, adaptive expansion depth:

| Directory count | Expansion strategy |
|-----------------|---------------------|
| <= 20 | Expand all to L3 |
| 20-40 | First 8 expand to L3, first 18 expand to L2 |
| > 40 | First 6 expand to L3, first 12 expand to L2 |

**symbols view**: Symbols displayed with complexity tier markers, 3-tier folding:

| File sequence | Display mode |
|---------------|--------------|
| 1-10 | Full symbol details (name, line number, complexity `[HIGH:xx.x]`/`[MED:xx.x]`/`[LOW:xx.x]`) |
| 11-30 | File name + symbol count only |
| > 30 | Collapsed into omission hint |

Complexity scoring is based on Fan-in/Fan-out model: `score = maxFanOut * 1.0 + maxFanIn * 0.5`. FanOut > 10 marked as "High Coupling", FanIn > 20 marked as "Core Module".

**Large output auto-save**: When output exceeds 2000 characters, it is automatically saved to `.mpm-data/project_map_symbols.md` or `.mpm-data/project_map_structure.md`, returning the file path. This prevents massive text from being injected into the context window.

**Example output**:
```
66 files | 168 symbols
Complexity: High: 6 | Med: 18 | Low: 144

internal/tools/ (14 files)
  search_tools.go
    f wrapSearch L47 [HIGH:83.5]
    SearchArgs L15
```

---

### 2.4 code_search

AST-level symbol lookup. Use when you know the name but can't find the location.

**Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `query` | string | Yes | Symbol name (not natural language) |
| `scope` | string | No | Result filter: only results inside this directory are returned (project-relative path, may point at a single file). Empty = entire project. Matched on path-segment boundaries |
| `search_type` | string | No | `any` / `function` / `class`. Default: any. `class` also matches struct/interface/typedef/namespace |

**Search strategy -- 5-layer degradation + ripgrep deep context reverse lookup**:

```
AST exact match -> prefix/suffix match -> substring match -> edit distance match -> stem match
     | all failed
Ripgrep text search + GetSymbolAtLine reverse lookup
```

Key design: the ripgrep fallback is not a simple text search. Each matched line calls `GetSymbolAtLine()` to reverse-lookup the AST database, finding the symbol that line belongs to. The output format is `L42: \`someFunction(args)\` in \`handleRequest\` (function)`. Even when taking the text search path, the LLM receives results with semantic context -- not raw line numbers.

`search_type` filtering is effective at both the AST layer and text layer: `function` matches function/method, `class` matches class/struct/interface/component/template/typedef/namespace, etc.

**Candidate list**: Even when an exact match is found, up to 5 candidates are output (after deduplication), including symbol type, file path, and match score. The LLM can discover "the second one might be what I actually need."

**Output**: Best match's canonical_id, file location, signature, call relations (functions called by this symbol + locations that call this symbol) + candidate list + ripgrep text search results (with semantic context annotations).

---

### 2.5 code_impact

Call chain impact analysis. Use before modifying code.

**Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `symbol_name` | string | Yes | Exact symbol name (case-sensitive, not natural language search); when several definitions share a name, use `file_path:symbol_name`, e.g. `internal/tools/a.go:handle` |
| `direction` | string | No | `backward` (who calls me) / `forward` (what I call) / `both`. Default: backward |

**Target lookup is exact only**: if the file path has no such symbol, or the name differs in case or is only a prefix, the tool never analyses a different symbol in its place. It returns where the name is defined (or similar names) so the caller can retry with `file_path:symbol_name`. When a name has several definitions, the most recently indexed one is analysed, and the output names the analysed target and lists the other definitions.

**Risk scoring**: Two-phase analysis. First, BFS (depth 3) discovers direct and indirect callers along the call graph, determining the risk level (by number of affected nodes). Then, the Dice algorithm (Random Walk, 1000 walks x 10 steps x 0.85 damping) calculates a complexity score using the formula `coverage * 0.5 + fanOut * 2.0 + fanIn * 1.0`, normalized to 0-100. Complexity tiers: Simple(<20) / Medium(<50) / High(<80) / Extreme. When no direct callers exist, the output says no obvious static callers were found and states that this does not mean the change is safe.

**Output**: the analysed target, risk level, complexity score, affected node count, direct caller list (top 10, with file path and line number), indirect caller list (top 20, with file path and line number, sorted by BFS distance).

---

### 2.6 flow_trace

Call chain tracing engine. Establishes code reading paths.

**Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `symbol_name` | string | Yes | Function name, class name, or file path. Auto-detected by the system. Supports: `handleRequest`, `internal/tools/a.go`, `internal/tools/a.go:handleRequest` |
| `scope` | string | No | Result filter: only results inside this directory are returned (project-relative path, may point at a single file). Empty = entire project. Matched on path-segment boundaries |
| `direction` | string | No | `backward` / `forward` / `both`. Default: both |
| `mode` | string | No | `brief` / `standard` / `deep`. Default: brief |
| `max_nodes` | int | No | Max nodes. Default: 40, upper limit: 120 |

**Dual-mode entry recognition**:

| Input | Mode | Behavior |
|-------|------|----------|
| `handleRequest` | symbol mode | Traces upstream and downstream of a single symbol |
| `internal/tools/a.go` | file mode | Extracts all symbols in the file, sorts by score, displays top entry points |
| `internal/tools/a.go:handle` | mixed mode | Finds the specified symbol within the specified file |

**File mode smart filtering**: Extracts all callable and type symbols within the file, builds a call chain snapshot for each, and sorts by composite score. The scoring formula weights cross-file in-degree highest (x50), meaning core externally-exposed interfaces rank first. Truncation by mode: brief=1, standard=2, deep=4.

**Side effect detection**: Evidence-based two-phase analysis. Collects called function names from actual call chains, then scores and determines 5 categories of side effects:

| Side effect type | Evidence examples |
|------------------|-------------------|
| filesystem | readFile, writeFile, os.Open, mkdir, remove |
| database | query, begin, commit, db.Exec, stmt.Query |
| network | listen, dial, http.Get, grpc.Dial |
| process | exec.Command, StartProcess, spawn |
| state | Lock, Mutex, cache.Set, session.Save |

Occam's razor principle: no evidence, no report. Avoids over-generalization.

**Stage detection**: Automatically identifies init -> validate -> execute -> query -> persist business stages.

**Output boundary declaration**: Below the title, annotates `> The following is a call chain index (upstream/downstream symbol relationships) and does not include implementation details. Read the full context of target files before proposing solutions.` This prevents the LLM from mistaking the call chain for complete understanding.

**Mode differences**:

| Information | brief | standard | deep |
|-------------|-------|----------|------|
| Entry location/type | Yes | Yes | Yes |
| Cross-file connection count | Yes | Yes | Yes |
| Upstream/downstream impact count | Yes | Yes | Yes |
| Upstream key nodes | No | Yes | Yes |
| Critical path Top 3 | No | Yes | Yes |
| Stage summary | No | Yes | Yes |
| Side effect annotations | No | Yes | Yes |
| Candidate entry count | 1 | 2 | 4 |

---

### 2.8 system_hook

Suspend/resume mechanism for blocked tasks.

**mode parameters**:

| mode | Description | Required params |
|------|-------------|-----------------|
| `create` | Create hook | `description`, `priority` |
| `list` | List hooks | `status` (open/closed) |
| `release` | Release hook | `hook_id`, `result_summary` |

**Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `description` | string | Required for create | Reason for suspension |
| `priority` | string | No | `high` / `medium` / `low`. Default: medium |
| `tag` | string | No | Category tag |
| `expires_in_hours` | int | No | Expiration time (hours). Expired hooks show EXPIRED marker in list |
| `hook_id` | string | Required for release | Hook number (e.g. #001) |
| `result_summary` | string | Optional for release | Completion summary |

**Real-world scenario**: While discussing a problem with AI, you spot 5 things that need handling but can't act on right now. `create` a hook for each one and keep the conversation going. Keep finding new issues? Keep `create`-ing hooks. When the discussion wraps up, batch `release` them one by one. Nothing to hold in your head, nothing to forget. **system_hook is the ultimate decision-making tool** -- it turns "discuss and forget" into "discuss, record, and batch-process."

---

### 2.9 memo

Change record (SSOT). Must call after every code modification.

**Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `items` | array | Yes | Array of records, each with `category`, `entity`, `act`, `path`, `content` |
| `lang` | string | No | `zh` / `en`. Default: zh |

**category**: `modification` / `development` / `decision` / `refactoring` / `pitfall`

**Example**:
```javascript
memo(items=[{
  category: "modification",
  entity: "GetSession",
  act: "add idempotency check",
  path: "core/session.go",
  content: "prevent duplicate requests from creating multiple sessions"
}])
```

**Storage mechanism**:
- Written to SQLite (`mcp_memory.db`)
- Async refresh to Markdown (`dev-log.md`, top 100 entries, newest first)
- Async append to JSONL archive (`dev-log-archive/memo_archive.jsonl`)

**Disaster recovery**: On initialization, checks whether the DB memos table is empty. If empty, attempts recovery from the JSONL archive; if JSONL is also empty, recovers from `dev-log.md` via regex parsing. This three-layer strategy ensures that even if the SQLite file is corrupted, historical records are not completely lost.

---

### 2.10 system_recall

Search history. Check before modifying code to avoid repeating past mistakes.

**Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `keywords` | string | Yes | Space-separated keywords, supports fuzzy matching |
| `category` | string | No | Type filter (e.g. "pitfall", "development", "decision") |
| `limit` | int | No | Max results. Default: 20 |

**Search scope**: Memo (change records) + fact table (known-facts.md, active filter + type-priority ranking, one line each). Facts shown first; empty keywords search Memo only.

---

### 2.11 Known Facts Table (known-facts.md)

The single source of truth for project experience facts: `known-facts.md` in the project root, a four-column markdown table (status/type/content/scope), committed to git, human-readable, maintainable by external scripts.

Design principle: **zero automatic evolution** — status (active/candidate/rejected) only flips via manual edits or scripts; edits take effect on the next round (tools read the file directly every call, no cache, no index).

| Stage | Mechanism |
|-------|-----------|
| Read | `system_recall` hits the fact table when keywords are present: active filter + type priority (rules/pitfalls before success patterns) + hit-weighted ranking + one line per fact + file path appended (Read it yourself for details); empty keywords skip facts |
| Write | Manual edits / external scripts only. The former `memo` optional field `fact_observations` (auto-append candidate) has been removed: candidates had no review outlet — accumulate-only (hundreds of dead rows with zero recall in practice) |
| Governance | recall warns when active rows exceed 20; dedup/compaction/status flips belong to git code review and scripts |

The `known_facts` strategy engine (before/after_action modes + confidence evolution + fact_events audit) has been removed: zero real-world calls in three months, evolution outputs had no consumer, and the self-reported reward loop was unreliable.

---

### 2.12 persona

AI personality management.

**Modes**: `list` / `activate` / `create` / `update` / `delete`

Optional fields for create/update: `name`, `display_name`, `hard_directive`, `aliases`, `style_must`, `style_signature`, `style_taboo`, `triggers`

Personality data saved to `.mcp-config/personas.json`.

---

### 2.13 open_timeline

Generates project evolution timeline (HTML) based on memo records. Auto-opens in browser.

No parameters.

---

### 2.14 ensure_languages

Scans project file extensions and triggers tree-sitter grammar downloads. Usually executed automatically during `initialize_project`; no manual invocation needed.

**Parameters**:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `project_root` | string | No | Absolute path to project root. Uses current session project if empty. |

**Behavior**: Recursively scans the project directory, collects all file extensions, detects corresponding languages via `tree-sitter-language-pack`, and triggers grammar compilation/download. Languages already present are skipped.

---

## 3. Workflows

### 3.1 Setup

```
1. initialize_project
2. The MPM protocol is injected at the top of AGENTS.md automatically and loaded by the client
3. Start working
```

### 3.2 Code modification

```
code_search(query="target symbol")          -> locate (AST 5-layer degradation + ripgrep reverse lookup)
code_impact(symbol_name="target symbol")    -> assess impact (call chain BFS + risk scoring)
(read code, make changes)
memo(items=[{...}])                         -> record why (SSOT + disaster recovery)
```

### 3.3 Understanding business logic

```
flow_trace(symbol_name="entry function", mode="standard")  -> call chain + side effects + stages
or
flow_trace(symbol_name="internal/service/user.go")          -> file mode, auto-filter high-entry symbols
```

### 3.4 Long tasks

(task_chain removed: long-horizon planning and verification now belong to client-side goal modes; MPM focuses on locate / impact / record / experience.)

### 3.5 Experience Accumulation

```
// Hitting a familiar pitfall / user pushing on progress: "I remember fixing this before"
system_recall(keywords="ble reconnect crash")
  -> hits the fact table + memo history (writes effective next round, no restart needed)

// Deposit reusable experience: goes into memo (category="pitfall"), recall-searchable;
// high signal-to-noise rules then get hand-written into known-facts.md active rows
memo(items=[{category:"pitfall", ...}])
```

### 3.6 Blocked

```
system_hook(mode="create", description="waiting for API key", priority="high")  -> suspend
(user provides the key)
system_hook(mode="release", hook_id="#001", result_summary="configured")       -> resume
```

---

## 4. FAQ

### Which languages are supported?

Go, Rust, Python, TypeScript/JavaScript, Java, C/C++, HTML (structural symbols), CSS (structural symbols), and 20+ more via tree-sitter-language-pack

The first indexing phase places no restrictions on file types; all tree-sitter-parseable languages are indexed (30+).

Extracted symbol types: function, method, class, struct, interface, component, typedef, constant, macro, variable, namespace, selector, keyframes, layout, template, slot.

### Where is data stored?

| Data | Location |
|------|----------|
| AST index | `.mpm-data/symbols.db` |
| Memo/Task/Hook | `.mpm-data/mcp_memory.db` |
| Experience fact table | `known-facts.md` at project root (git-committed) |
| Human-readable log | `.mpm-data/dev-log.md` |
| JSONL archive | `.mpm-data/dev-log-archive/memo_archive.jsonl` |
| Project anchor | `.mpm-data/project_config.json` |
| Project protocol | Marker block at the top of project root `AGENTS.md` |
| Large output cache | `.mpm-data/project_map_*.md` |

`.mpm-data/` is never committed to git.

### How to switch between projects?

Each project has its own `.mpm-data/`. When multiple projects exist under a workspace, `initialize_project` requires explicit `project_root`.

### Can I use tools before indexing finishes?

`code_search` and related tools depend on the index. For large repos, use `index_status` to check progress. Results may be incomplete before indexing finishes.

Indexing uses a three-layer freshness cache (in-memory 5-minute threshold -> file modification time -> database row count check). Tools automatically check before each call and only trigger incremental indexing when stale.

### Do I need to reinitialize for a new session?

No. As long as the MCP Server hasn't restarted and `.mpm-data/` exists, just continue directly. For new sessions, it's recommended to run `system_recall` first to restore context.

### Does the index auto-update?

Yes. After initialization, file monitoring starts (2000ms debounce). File changes are automatically marked as stale, and incremental indexing is triggered on the next tool call (only modified files are re-parsed).

---

*MPM Manual v3.0 -- 2026-05*
