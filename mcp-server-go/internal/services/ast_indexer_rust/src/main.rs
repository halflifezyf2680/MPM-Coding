use clap::Parser;
use ignore::WalkBuilder;
use rayon::prelude::*;
use rusqlite::{params, Connection, OptionalExtension, Result};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::collections::{HashMap, HashSet};
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::{
    atomic::{AtomicUsize, Ordering},
    mpsc, Arc,
};
use std::time::{SystemTime, UNIX_EPOCH};
use tree_sitter::{Language, Parser as TsParser, Query, QueryCursor, StreamingIterator};
use tree_sitter_language_pack::{detect_language_from_extension, get_language};

// ============================================================================
// CLI Arguments
// ============================================================================
#[derive(Parser, Debug)]
#[command(author, version, about, long_about = None)]
struct Args {
    /// Project root path
    #[arg(short, long)]
    project: String,

    /// Database path (symbols.db)
    #[arg(short, long)]
    db: String,

    /// Mode: index, map, query, structure, analyze, snapshot, diff
    #[arg(short, long, default_value = "index")]
    mode: String,

    /// Query string (for query mode)
    #[arg(short, long)]
    query: Option<String>,

    /// Extensions to include (comma separated)
    #[arg(short, long)]
    extensions: Option<String>,

    /// Output path for JSON result
    #[arg(short, long)]
    output: Option<String>,

    /// Directories to ignore (comma separated)
    #[arg(long)]
    ignore_dirs: Option<String>,

    /// Base snapshot path (for diff mode)
    #[arg(long)]
    base: Option<String>,

    /// Target snapshot path (for diff mode)
    #[arg(long)]
    target: Option<String>,

    /// File path for line-based symbol lookup (for query mode)
    #[arg(short, long)]
    file: Option<String>,

    /// Line number for symbol lookup (for query mode)
    #[arg(short, long)]
    line: Option<usize>,

    /// Scope path filter (for map/analyze mode)
    #[arg(long)]
    scope: Option<String>,

    /// Detail level: overview, standard, full (for map mode)
    #[arg(long, default_value = "standard")]
    detail: String,

    /// Analysis direction: forward, backward, both (for analyze mode)
    #[arg(long, default_value = "backward")]
    direction: String,

    /// Re-parse every file, skipping the unchanged-file checks (true rebuild)
    #[arg(long, default_value_t = false)]
    force_full: bool,

    /// Path to a file containing changed file paths (one per line) for incremental indexing
    #[arg(long)]
    changed_files: Option<String>,
}

#[derive(Serialize)]
struct IndexResult {
    status: String,
    total_files: usize,
    parsed_files: usize,
    meta_files: usize,
    skipped_files: usize,
    strategy: String,
    elapsed_ms: u128,
}

// ============================================================================
// Data Models
// ============================================================================

struct ParseResult {
    file_path: String,
    file_hash: String,
    file_size: u64,
    file_mtime: i64,
    language: String,
    index_level: String,
    line_count: usize,
    symbols: Vec<PendingSymbol>,
    calls: Vec<PendingCall>,
}

struct PendingSymbol {
    temp_id: usize,
    parent_temp_id: Option<usize>,
    name: String,
    qualified_name: String,
    scope_path: String, // 🆕 层级路径：module::class::func
    symbol_type: String,
    line_start: usize,
    line_end: usize,
    text: String,
    signature: Option<String>, // 🆕 函数签名
}

struct PendingCall {
    caller_temp_id: usize,
    callee_name: String,
    line: usize,
}

#[derive(Debug, Serialize, Deserialize, Clone)]
struct Node {
    id: String,
    #[serde(rename = "type")]
    node_type: String,
    name: String,
    qualified_name: String,
    file_path: String,
    line_start: usize,
    line_end: usize,
    #[serde(skip_serializing_if = "Option::is_none")]
    signature: Option<String>,
    #[serde(default)]
    calls: Vec<String>,
}

const HTML_LAYOUT_TAGS: &[&str] = &[
    "html", "body", "main", "section", "article", "aside", "nav", "header", "footer", "form",
    "dialog",
];

fn capture_kind(capture_name: &str) -> Option<&'static str> {
    match capture_name {
        "def.func" => Some("function"),
        "def.class" => Some("class"),
        "def.component" => Some("component"),
        "def.typedef" => Some("typedef"),
        "def.const" => Some("constant"),
        "def.static" => Some("constant"),
        "def.macro" => Some("macro"),
        "def.var" => Some("variable"),
        "def.namespace" => Some("namespace"),
        _ => None,
    }
}

fn is_scope_container(node_kind: &str) -> bool {
    matches!(
        node_kind,
        "class_definition"
            | "class"
            | "function_definition"
            | "method_declaration"
            | "class_declaration"
            | "interface_declaration"
            | "enum_declaration"
            | "type_alias_declaration"
            | "struct_item"
            | "enum_item"
            | "impl_item"
            | "mod_item"
            | "trait_item"
            | "enum_specifier"
            | "namespace_definition"
            | "module"
            | "internal_module"
            | "element"
            | "script_element"
            | "style_element"
    )
}

fn is_scope_name_kind(node_kind: &str) -> bool {
    matches!(
        node_kind,
        "identifier" | "type_identifier" | "name" | "field_identifier" | "tag_name"
    )
}

fn get_query_for_language(lang_name: &str) -> Option<&'static str> {
    match lang_name {
        "python" => Some(r#"
            (function_definition name: (identifier) @name) @def.func
            (class_definition name: (identifier) @name) @def.class
            (call function: (identifier) @callee) @ref.call
            (call function: (attribute attribute: (identifier) @callee)) @ref.call
            (call
              function: (attribute attribute: (identifier) @callee)
              arguments: (argument_list
                (keyword_argument
                  name: (identifier) @bind.name
                  value: (identifier) @bind.value))) @ref.bind
        "#),
        "javascript" => Some(r#"
            (function_declaration name: (identifier) @name) @def.func
            (class_declaration name: (identifier) @name) @def.class
            (call_expression function: (identifier) @callee) @ref.call
            (call_expression function: (member_expression property: (property_identifier) @callee)) @ref.call
        "#),
        "typescript" | "tsx" => Some(r#"
            (function_declaration name: (identifier) @name) @def.func
            (class_declaration name: (type_identifier) @name) @def.class
            (method_definition name: (property_identifier) @name) @def.func
            (interface_declaration name: (type_identifier) @name) @def.class
            (type_alias_declaration name: (type_identifier) @name) @def.class
            (enum_declaration name: (identifier) @name) @def.class
            (lexical_declaration (variable_declarator name: (identifier) @name)) @def.var
            (function_signature name: (identifier) @name) @def.func
            (call_expression function: (identifier) @callee) @ref.call
            (call_expression function: (member_expression property: (property_identifier) @callee)) @ref.call
        "#),
        "html" => Some(r#"
            (element
              (start_tag
                (tag_name) @name) @def.component)
            (self_closing_tag
              (tag_name) @name) @def.component
            (script_element
              (start_tag
                (tag_name) @name) @def.component)
            (style_element
              (start_tag
                (tag_name) @name) @def.component)
        "#),
        "css" => Some(r#"
            (rule_set
              (selectors) @name) @def.component
            (keyframes_statement
              (keyframes_name) @name) @def.component
        "#),
        "go" => Some(r#"
            (function_declaration name: (identifier) @name) @def.func
            (method_declaration name: (field_identifier) @name) @def.func
            (type_spec name: (type_identifier) @name) @def.class
            (const_declaration (const_spec name: (identifier) @name)) @def.const
            (var_declaration (var_spec name: (identifier) @name)) @def.var
            (call_expression function: (identifier) @callee) @ref.call
            (call_expression function: (selector_expression field: (field_identifier) @callee)) @ref.call
        "#),
        "rust" => Some(r#"
            (function_item name: (identifier) @name) @def.func
            (struct_item name: (type_identifier) @name) @def.class
            (enum_item name: (type_identifier) @name) @def.class
            (impl_item type: (type_identifier) @name) @def.class
            (trait_item name: (type_identifier) @name) @def.class
            (const_item name: (identifier) @name) @def.const
            (static_item name: (identifier) @name) @def.static
            (type_item name: (type_identifier) @name) @def.class
            (macro_definition name: (identifier) @name) @def.macro
            (call_expression function: (identifier) @callee) @ref.call
            (call_expression function: (scoped_identifier name: (identifier) @callee)) @ref.call
            (call_expression function: (field_expression field: (field_identifier) @callee)) @ref.call
        "#),
        "java" => Some(r#"
            (class_declaration name: (identifier) @name) @def.class
            (method_declaration name: (identifier) @name) @def.func
            (interface_declaration name: (identifier) @name) @def.class
            (enum_declaration name: (identifier) @name) @def.class
            (method_invocation name: (identifier) @callee) @ref.call
        "#),
        "c" => Some(r#"
            (function_definition declarator: (function_declarator declarator: (identifier) @name)) @def.func
            (struct_specifier name: (type_identifier) @name) @def.class
            (enum_specifier name: (type_identifier) @name) @def.class
            (type_definition declarator: (type_identifier) @name) @def.typedef
            (preproc_def name: (identifier) @name) @def.macro
            (preproc_function_def name: (identifier) @name) @def.macro
            (call_expression function: (identifier) @callee) @ref.call
        "#),
        "cpp" => Some(r#"
            (function_definition declarator: (function_declarator declarator: (identifier) @name)) @def.func
            (class_specifier name: (type_identifier) @name) @def.class
            (struct_specifier name: (type_identifier) @name) @def.class
            (enum_specifier name: (type_identifier) @name) @def.class
            (type_definition declarator: (type_identifier) @name) @def.typedef
            (alias_declaration name: (type_identifier) @name) @def.typedef
            (preproc_def name: (identifier) @name) @def.macro
            (preproc_function_def name: (identifier) @name) @def.macro
            (namespace_definition name: (namespace_identifier) @name) @def.namespace
            (call_expression function: (identifier) @callee) @ref.call
            (call_expression function: (field_expression field: (field_identifier) @callee)) @ref.call
        "#),
        _ => None,
    }
}

fn extract_scope_name(node: tree_sitter::Node, content: &str) -> Option<String> {
    for i in 0..node.child_count() {
        let child = node.child(i as u32)?;
        let child_kind = child.kind();
        if is_scope_name_kind(child_kind) {
            return Some(content[child.start_byte()..child.end_byte()].to_string());
        }
        if matches!(child_kind, "start_tag" | "self_closing_tag" | "end_tag") {
            for j in 0..child.child_count() {
                let nested = child.child(j as u32)?;
                if is_scope_name_kind(nested.kind()) {
                    return Some(content[nested.start_byte()..nested.end_byte()].to_string());
                }
            }
        }
    }
    None
}

fn html_symbol_type(name: &str, snippet: &str) -> Option<&'static str> {
    let normalized = name.to_ascii_lowercase();
    if normalized == "template" {
        return Some("template");
    }
    if normalized == "slot" {
        return Some("slot");
    }
    if normalized.contains('-') {
        return Some("component");
    }
    if HTML_LAYOUT_TAGS.contains(&normalized.as_str()) || snippet.to_ascii_lowercase().contains(" id=")
    {
        return Some("layout");
    }
    None
}

fn css_symbol_type(node_kind: &str) -> Option<&'static str> {
    match node_kind {
        "rule_set" => Some("selector"),
        "keyframes_statement" => Some("keyframes"),
        "media_statement" => Some("media"),
        _ => None,
    }
}

fn resolve_enclosing_temp_id(
    node: tree_sitter::Node,
    node_id_map: &HashMap<usize, usize>,
) -> usize {
    let mut p_cursor = node.parent();
    while let Some(p) = p_cursor {
        if let Some(pid) = node_id_map.get(&p.id()) {
            return *pid;
        }
        p_cursor = p.parent();
    }
    0
}

fn extract_symbols_and_calls(
    content: &str,
    ext: &str,
    lang: &Language,
    query: &Query,
) -> (Vec<PendingSymbol>, Vec<PendingCall>, usize) {
    let mut parser = TsParser::new();
    parser
        .set_language(lang)
        .expect("failed to set parser language");

    let tree = parser.parse(content, None).unwrap();

    let mut cursor = QueryCursor::new();
    let mut symbols = vec![];
    let mut calls = vec![];
    let mut node_id_map: HashMap<usize, usize> = HashMap::new();
    let mut binding_targets: HashMap<(usize, String), String> = HashMap::new();
    let mut temp_counter = 0;
    let capture_names = query.capture_names();

    let mut matches_iter = cursor.matches(query, tree.root_node(), content.as_bytes());
    while let Some(m) = matches_iter.next() {
        let mut node_name: Option<String> = None;
        let mut node_type: Option<&str> = None;
        let mut def_node: Option<tree_sitter::Node> = None;
        let mut callee_node: Option<tree_sitter::Node> = None;
        let mut bind_name: Option<String> = None;
        let mut bind_value: Option<String> = None;

        for capture in m.captures {
            let capture_name = &capture_names[capture.index as usize];
            match capture_name.as_ref() {
                "name" => {
                    node_name = Some(
                        content[capture.node.start_byte()..capture.node.end_byte()].to_string(),
                    );
                }
                "callee" => {
                    callee_node = Some(capture.node);
                }
                "bind.name" => {
                    bind_name = Some(
                        content[capture.node.start_byte()..capture.node.end_byte()].to_string(),
                    );
                }
                "bind.value" => {
                    bind_value = Some(
                        content[capture.node.start_byte()..capture.node.end_byte()].to_string(),
                    );
                }
                _ if capture_kind(capture_name).is_some() => {
                    node_type = capture_kind(capture_name);
                    def_node = Some(capture.node);
                }
                _ => {}
            }
        }

        if let (Some(name), Some(kind), Some(full_node)) = (node_name, node_type, def_node) {
            let resolved_kind = if ext == "html" || ext == "htm" {
                let snippet = &content[full_node.start_byte()..full_node.end_byte()];
                match html_symbol_type(&name, snippet) {
                    Some(symbol_type) => symbol_type,
                    None => continue,
                }
            } else if ext == "css" {
                match css_symbol_type(full_node.kind()) {
                    Some(symbol_type) => symbol_type,
                    None => continue,
                }
            } else {
                kind
            };

            let start = full_node.start_position().row + 1;
            let end = full_node.end_position().row + 1;

            temp_counter += 1;
            let tid = temp_counter;
            node_id_map.insert(full_node.id(), tid);

            let mut parent_temp_id = None;
            let mut p_cursor = full_node.parent();
            while let Some(p) = p_cursor {
                if let Some(pid) = node_id_map.get(&p.id()) {
                    parent_temp_id = Some(*pid);
                    break;
                }
                p_cursor = p.parent();
            }

            let mut scope_parts: Vec<String> = Vec::new();
            let mut scope_cursor = full_node.parent();
            while let Some(p) = scope_cursor {
                if is_scope_container(p.kind()) {
                    if let Some(parent_name) = extract_scope_name(p, content) {
                        if parent_name != name {
                            scope_parts.push(parent_name);
                        }
                    }
                }
                scope_cursor = p.parent();
            }
            scope_parts.reverse();
            let scope_path = if scope_parts.is_empty() {
                name.clone()
            } else {
                format!("{}::{}", scope_parts.join("::"), name)
            };

            symbols.push(PendingSymbol {
                temp_id: tid,
                parent_temp_id,
                name: name.clone(),
                qualified_name: scope_path.clone(),
                scope_path,
                symbol_type: resolved_kind.to_string(),
                line_start: start,
                line_end: end,
                text: name,
                signature: if resolved_kind == "function" {
                    let sig_text = &content[full_node.start_byte()..full_node.end_byte()];
                    sig_text.lines().next().map(|s| s.trim().to_string())
                } else {
                    None
                },
            });
        }

        if let (Some(bind_name), Some(bind_value)) = (bind_name, bind_value) {
            let scope_tid = if let Some(def_node) = def_node {
                resolve_enclosing_temp_id(def_node, &node_id_map)
            } else {
                0
            };
            binding_targets.insert((scope_tid, bind_name), bind_value);
        }

        if let Some(c_node) = callee_node {
            let callee_name = content[c_node.start_byte()..c_node.end_byte()].to_string();
            let caller_tid = resolve_enclosing_temp_id(c_node, &node_id_map);
            let line = c_node.start_position().row + 1;

            if caller_tid > 0 {
                let resolved = binding_targets
                    .get(&(caller_tid, callee_name.clone()))
                    .or_else(|| binding_targets.get(&(0usize, callee_name.clone())))
                    .cloned()
                    .unwrap_or(callee_name);
                calls.push(PendingCall {
                    caller_temp_id: caller_tid,
                    callee_name: resolved,
                    line,
                });
            }
        }
    }

    let line_count = content.lines().count();
    (symbols, calls, line_count)
}

// ============================================================================
// Database & Indexer
// ============================================================================

fn init_db(conn: &Connection) -> Result<()> {
    conn.execute(
        "CREATE TABLE IF NOT EXISTS files (
            file_id INTEGER PRIMARY KEY AUTOINCREMENT,
            file_path TEXT UNIQUE NOT NULL,
            file_hash TEXT NOT NULL,
            file_size INTEGER DEFAULT 0,
            file_mtime INTEGER DEFAULT 0,
            language TEXT DEFAULT 'unknown',
            line_count INTEGER DEFAULT 0,
            index_level TEXT DEFAULT 'symbol',
            indexed_at INTEGER DEFAULT 0,
            updated_at INTEGER NOT NULL
        )",
        [],
    )?;

    // symbols 新结构：包含 canonical_id + scope_path
    conn.execute(
        "CREATE TABLE IF NOT EXISTS symbols (
            symbol_id INTEGER PRIMARY KEY AUTOINCREMENT,
            file_id INTEGER NOT NULL,
            name TEXT NOT NULL,
            qualified_name TEXT NOT NULL,
            canonical_id TEXT NOT NULL,
            scope_path TEXT,
            symbol_type TEXT NOT NULL,
            line_start INTEGER,
            line_end INTEGER,
            signature TEXT,
            parent_id INTEGER,
            FOREIGN KEY (file_id) REFERENCES files(file_id) ON DELETE CASCADE
        )",
        [],
    )?;

    // calls 新结构：包含 callee_id（精确调用链）
    conn.execute(
        "CREATE TABLE IF NOT EXISTS calls (
            call_id INTEGER PRIMARY KEY AUTOINCREMENT,
            caller_id INTEGER NOT NULL,
            callee_name TEXT NOT NULL,
            call_line INTEGER,
            callee_id TEXT,
            FOREIGN KEY (caller_id) REFERENCES symbols(symbol_id) ON DELETE CASCADE
        )",
        [],
    )?;

    // Performance Indices
    conn.execute(
        "CREATE INDEX IF NOT EXISTS idx_symbols_file ON symbols(file_id)",
        [],
    )?;
    conn.execute(
        "CREATE INDEX IF NOT EXISTS idx_symbols_name ON symbols(name)",
        [],
    )?;
    conn.execute(
        "CREATE INDEX IF NOT EXISTS idx_symbols_qname ON symbols(qualified_name)",
        [],
    )?;
    conn.execute(
        "CREATE INDEX IF NOT EXISTS idx_calls_caller ON calls(caller_id)",
        [],
    )?;
    conn.execute(
        "CREATE INDEX IF NOT EXISTS idx_calls_callee ON calls(callee_name)",
        [],
    )?;

    // ========================================================================
    // 迁移：scope_path + callee_id（阶段 A/B）
    // ========================================================================

    // 检查 symbols.scope_path 是否存在
    let scope_path_exists: bool = conn
        .query_row(
            "SELECT COUNT(*) FROM pragma_table_info('symbols') WHERE name='scope_path'",
            [],
            |row| row.get::<_, i32>(0),
        )
        .unwrap_or(0)
        > 0;

    if !scope_path_exists {
        conn.execute("ALTER TABLE symbols ADD COLUMN scope_path TEXT", [])?;
        println!("[Migration] Added symbols.scope_path column");
    }

    // 检查 calls.callee_id 是否存在
    let callee_id_exists: bool = conn
        .query_row(
            "SELECT COUNT(*) FROM pragma_table_info('calls') WHERE name='callee_id'",
            [],
            |row| row.get::<_, i32>(0),
        )
        .unwrap_or(0)
        > 0;

    if !callee_id_exists {
        conn.execute("ALTER TABLE calls ADD COLUMN callee_id TEXT", [])?;
        println!("[Migration] Added calls.callee_id column");
    }

    // files 增量字段：file_size, file_mtime
    let file_size_exists: bool = conn
        .query_row(
            "SELECT COUNT(*) FROM pragma_table_info('files') WHERE name='file_size'",
            [],
            |row| row.get::<_, i32>(0),
        )
        .unwrap_or(0)
        > 0;
    if !file_size_exists {
        conn.execute(
            "ALTER TABLE files ADD COLUMN file_size INTEGER DEFAULT 0",
            [],
        )?;
        println!("[Migration] Added files.file_size column");
    }

    let file_mtime_exists: bool = conn
        .query_row(
            "SELECT COUNT(*) FROM pragma_table_info('files') WHERE name='file_mtime'",
            [],
            |row| row.get::<_, i32>(0),
        )
        .unwrap_or(0)
        > 0;
    if !file_mtime_exists {
        conn.execute(
            "ALTER TABLE files ADD COLUMN file_mtime INTEGER DEFAULT 0",
            [],
        )?;
        println!("[Migration] Added files.file_mtime column");
    }

    let index_level_exists: bool = conn
        .query_row(
            "SELECT COUNT(*) FROM pragma_table_info('files') WHERE name='index_level'",
            [],
            |row| row.get::<_, i32>(0),
        )
        .unwrap_or(0)
        > 0;
    if !index_level_exists {
        conn.execute(
            "ALTER TABLE files ADD COLUMN index_level TEXT DEFAULT 'symbol'",
            [],
        )?;
        println!("[Migration] Added files.index_level column");
    }

    let indexed_at_exists: bool = conn
        .query_row(
            "SELECT COUNT(*) FROM pragma_table_info('files') WHERE name='indexed_at'",
            [],
            |row| row.get::<_, i32>(0),
        )
        .unwrap_or(0)
        > 0;
    if !indexed_at_exists {
        conn.execute(
            "ALTER TABLE files ADD COLUMN indexed_at INTEGER DEFAULT 0",
            [],
        )?;
        println!("[Migration] Added files.indexed_at column");
    }

    // 新增索引（幂等）
    conn.execute(
        "CREATE INDEX IF NOT EXISTS idx_symbols_scope_path ON symbols(scope_path)",
        [],
    )?;
    conn.execute(
        "CREATE INDEX IF NOT EXISTS idx_calls_callee_id ON calls(callee_id)",
        [],
    )?;
    // 调用边自愈（relink_calls）按 canonical_id 反查被调符号，依赖此索引
    conn.execute(
        "CREATE INDEX IF NOT EXISTS idx_symbols_canonical ON symbols(canonical_id)",
        [],
    )?;

    Ok(())
}

fn calculate_hash(path: &Path) -> std::io::Result<String> {
    let mut file = fs::File::open(path)?;
    let mut hasher = Sha256::new();
    std::io::copy(&mut file, &mut hasher)?;
    Ok(hex::encode(hasher.finalize()))
}

fn main() -> anyhow::Result<()> {
    let args = Args::parse();
    let project_path = Path::new(&args.project);

    // Heartbeat setup
    let mpm_data = project_path.join(".mpm-data");
    let _ = fs::create_dir_all(&mpm_data);
    let heartbeat_path = mpm_data.join("heartbeat");

    if args.mode == "index" {
        run_indexer(&args, &heartbeat_path)?;
    } else if args.mode == "query" {
        run_query(&args)?;
    } else if args.mode == "map" {
        run_map(&args)?;
    } else if args.mode == "analyze" {
        run_analyze(&args)?;
    } else if args.mode == "snapshot" {
        run_snapshot(&args)?;
    } else if args.mode == "diff" {
        run_diff(&args)?;
    } else if args.mode == "structure" {
        run_structure(&args)?;
    } else if args.mode == "ensure-languages" {
        run_ensure_languages(&args)?;
    }

    Ok(())
}

fn run_indexer(args: &Args, heartbeat_path: &Path) -> anyhow::Result<()> {
    println!("Starting indexer for: {}", args.project);

    // 1. Setup DB
    let mut conn = Connection::open(&args.db)?;
    init_db(&conn)?;

    // Optimizations
    conn.execute("PRAGMA synchronous = OFF", [])?;
    // 收尾的调用边自愈要按符号反查多张表；默认 2MB 页缓存在百万级边的库上会退化成逐边随机读
    conn.execute("PRAGMA cache_size = -16384", [])?;
    // PRAGMA journal_mode returns the new mode (string), so we must use query_row, not execute
    let _: String = conn
        .query_row("PRAGMA journal_mode = WAL", [], |r| r.get(0))
        .unwrap_or_default();
    // Keep WAL growth bounded on large projects.
    let _: i64 = conn
        .query_row("PRAGMA wal_autocheckpoint = 1000", [], |r| r.get(0))
        .unwrap_or(1000);

    // 2. Discover Files
    let mut builder = WalkBuilder::new(&args.project);
    builder.hidden(false); // Process .git ? No, usually we want to ignore .git
    builder.git_ignore(true); // Respect .gitignore

    // Default ignores to avoid indexing third-party/build artifacts even when caller forgets.
    let default_ignores: HashSet<String> = [
        ".git",
        "node_modules",
        "vendor",
        "dist",
        "build",
        "out",
        "target",
        "__pycache__",
        ".venv",
        "venv",
        "site-packages",
        ".m2",
        ".gradle",
        ".idea",
        ".vscode",
        "coverage",
        "_build",
        ".next",
        ".nuxt",
        ".svelte-kit",
    ]
    .into_iter()
    .map(|s| s.to_string())
    .collect();

    {
        let mut ignore_set = default_ignores;
        if let Some(ignores) = &args.ignore_dirs {
            for s in ignores
                .split(',')
                .map(|s| s.trim())
                .filter(|s| !s.is_empty())
            {
                ignore_set.insert(s.to_string());
            }
        }
        builder.filter_entry(move |entry| {
            if !entry.file_type().map(|f| f.is_dir()).unwrap_or(false) {
                return true;
            }
            !ignore_set.contains(entry.file_name().to_str().unwrap_or(""))
        });
    }

    let allowed_exts: HashSet<String> = args
        .extensions
        .as_ref()
        .map(|s| {
            s.split(',')
                .map(|ext| ext.trim().trim_start_matches('.').to_string())
                .collect()
        })
        .unwrap_or_default();

    println!("Scanning directory...");
    let entries: Vec<PathBuf> = if let Some(changed_files_path) = &args.changed_files {
        // Fast path: only index files listed in the changed-files manifest
        let manifest = std::fs::read_to_string(changed_files_path)
            .map_err(|e| anyhow::anyhow!("Failed to read changed-files manifest {}: {}", changed_files_path, e))?;
        manifest
            .lines()
            .filter(|l| !l.trim().is_empty())
            .filter_map(|line| {
                let rel = line.trim();
                let full = Path::new(&args.project).join(rel);
                if full.exists() {
                    Some(full)
                } else {
                    None // File was deleted, will be cleaned up separately
                }
            })
            .collect()
    } else {
        builder
            .build()
            .filter_map(|e| e.ok())
            .filter(|e| e.file_type().map(|t| t.is_file()).unwrap_or(false))
            .map(|e| e.path().to_path_buf())
            .filter(|p| {
                if allowed_exts.is_empty() {
                    return true;
                }
                p.extension()
                    .map(|e| allowed_exts.contains(e.to_str().unwrap_or("")))
                    .unwrap_or(false)
            })
            .collect()
    };

    println!("Found {} files", entries.len());

    // 3. Process Files (Linear for DB safety, Rayon can be used for parsing if we separate Read/Write)
    // To keep it simple and safe for MVP: Sync Loop but fast because Tree-sitter is fast.
    // Actually, simple Loop is fine for < 10k files.

    // 3. Setup Parsers (Init once per thread inside par_iter to be safe, or local init)
    // Actually, tree-sitter parsers are cheap. We can init inside the loop.
    // Ideally we share `Query` objects as they are thread-safe (arc reference counting in rust wrapping?)
    // `tree_sitter::Query` is Send+Sync? Let's check docs. Yes usually.
    // The `Language` is just a pointer.

    // We'll prepare the Query map in main thread, and pass ref to workers.
    let parsers_setup = get_parser_setup();
    // parser_setup is HashMap<String, (Language, Query)>
    // Query is not cloneable easily? It is.
    // We wrap it in Arc for cheap sharing.
    let parsers_arc = Arc::new(parsers_setup);

    println!("Found {} files", entries.len());

    // 4. Pre-load file metadata (Optimization)
    #[derive(Clone)]
    struct DbFileMeta {
        hash: String,
        size: u64,
        mtime: i64,
        level: String,
    }

    let mut db_files: HashMap<String, DbFileMeta> = HashMap::new();
    {
        let mut stmt = conn.prepare(
            "SELECT file_path, file_hash, file_size, file_mtime, index_level FROM files",
        )?;
        let rows = stmt.query_map([], |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, String>(1)?,
                row.get::<_, i64>(2).unwrap_or(0),
                row.get::<_, i64>(3).unwrap_or(0),
                row.get::<_, String>(4)
                    .unwrap_or_else(|_| "symbol".to_string()),
            ))
        })?;
        for r in rows {
            if let Ok((path, hash, size_i64, mtime, level)) = r {
                let size = if size_i64 > 0 { size_i64 as u64 } else { 0 };
                db_files.insert(
                    path,
                    DbFileMeta {
                        hash,
                        size,
                        mtime,
                        level,
                    },
                );
            }
        }
    }

    let total = entries.len();

    let huge_threshold = std::env::var("MPM_AST_HUGE_FILE_THRESHOLD")
        .ok()
        .and_then(|v| v.parse::<usize>().ok())
        .unwrap_or(50_000);
    let bootstrap_parse_budget = std::env::var("MPM_AST_BOOTSTRAP_MAX_PARSE")
        .ok()
        .and_then(|v| v.parse::<usize>().ok())
        .unwrap_or(5_000);

    let initial_build = db_files.is_empty();
    let has_meta_backlog = db_files.values().any(|f| f.level == "meta");
    let use_bootstrap_strategy =
        (initial_build && total > huge_threshold) || (has_meta_backlog && total > huge_threshold);
    let force_full = args.force_full;
    let strategy = if force_full {
        "force_full"
    } else if use_bootstrap_strategy {
        "bootstrap"
    } else {
        "full_or_incremental"
    };
    println!(
        "Index strategy: {} (total_files={}, threshold={}, parse_budget={})",
        strategy, total, huge_threshold, bootstrap_parse_budget
    );

    // Channel for results
    let (tx_chan, rx_chan) = mpsc::channel::<ParseResult>();

    // 5. Parallel Processing
    // We use scoped thread or just rayon spawn. par_iter is blocking for the iterator, but we want to consume in main thread.
    // Pattern: `entries.par_iter().for_each_with(sender, ...)`
    // But `entries` needs to be moved or shared.

    // We can spawn a thread to drive the parallel processing, while main thread waits on RX.
    let entries_arc = Arc::new(entries);
    let db_files_arc = Arc::new(db_files);
    let project_root = args.project.clone();
    let parse_counter = Arc::new(AtomicUsize::new(0));
    let parsed_counter = Arc::new(AtomicUsize::new(0));
    let meta_counter = Arc::new(AtomicUsize::new(0));
    let skipped_counter = Arc::new(AtomicUsize::new(0));
    let parse_counter_worker = Arc::clone(&parse_counter);
    let parsed_counter_worker = Arc::clone(&parsed_counter);
    let meta_counter_worker = Arc::clone(&meta_counter);
    let skipped_counter_worker = Arc::clone(&skipped_counter);

    let producer_handle = std::thread::spawn(move || {
        let parse_counter = parse_counter_worker;
        let parsed_counter = parsed_counter_worker;
        let meta_counter = meta_counter_worker;
        let skipped_counter = skipped_counter_worker;
        entries_arc.par_iter().for_each(|path| {
            let path_str = path.to_string_lossy().replace("\\", "/");

            // Fast filters: extension whitelist + supported parser
            let ext = path
                .extension()
                .and_then(|e| e.to_str())
                .unwrap_or("")
                .to_lowercase();

            if !allowed_exts.is_empty() {
                // allowed_exts stores raw extension strings without dot
                if !allowed_exts.contains(ext.as_str()) {
                    return;
                }
            }

            let (lang, query) = match parsers_arc.get(&ext) {
                Some(v) => v,
                None => return,
            };

            // Metadata-based skip (avoid reading file content when unchanged)
            let (file_size, file_mtime) = match fs::metadata(path).and_then(|m| {
                let size = m.len();
                let mtime = m
                    .modified()?
                    .duration_since(UNIX_EPOCH)
                    .unwrap_or_default()
                    .as_secs() as i64;
                Ok((size, mtime))
            }) {
                Ok(v) => v,
                Err(_) => return,
            };

            let project_prefix = project_root.replace("\\", "/");
            let mut rel_path = path_str.clone();
            if rel_path.starts_with(&project_prefix) {
                rel_path = rel_path.replace(&project_prefix, "");
            }
            if rel_path.starts_with('/') {
                rel_path = rel_path[1..].to_string();
            }

            // --force-full 时不跳过：所有文件重新解析（size+mtime 与内容哈希两处跳过同时失效）
            if let Some(old) = db_files_arc.get(&rel_path) {
                if !force_full
                    && old.level == "symbol"
                    && old.size == file_size
                    && old.mtime == file_mtime
                {
                    skipped_counter.fetch_add(1, Ordering::Relaxed);
                    let _ = tx_chan.send(ParseResult {
                        file_path: path_str,
                        file_hash: old.hash.clone(),
                        file_size,
                        file_mtime,
                        language: "skip".into(),
                        index_level: old.level.clone(),
                        line_count: 0,
                        symbols: vec![],
                        calls: vec![],
                    });
                    return;
                }
            }

            if use_bootstrap_strategy && !force_full {
                let seen = parse_counter.fetch_add(1, Ordering::Relaxed);
                if seen >= bootstrap_parse_budget {
                    meta_counter.fetch_add(1, Ordering::Relaxed);
                    let _ = tx_chan.send(ParseResult {
                        file_path: path_str,
                        file_hash: format!("meta:{}:{}", file_size, file_mtime),
                        file_size,
                        file_mtime,
                        language: "meta".into(),
                        index_level: "meta".into(),
                        line_count: 0,
                        symbols: vec![],
                        calls: vec![],
                    });
                    return;
                }
            }

            // Read & hash only when needed
            let content = match fs::read_to_string(path) {
                Ok(c) => c,
                Err(_) => return,
            };

            let mut hasher = Sha256::new();
            hasher.update(content.as_bytes());
            let result = hasher.finalize();
            let new_hash = hex::encode(result);

            // Check Skip by hash (handles metadata-only changes)
            if let Some(old) = db_files_arc.get(&rel_path) {
                if !force_full && old.hash == new_hash {
                    skipped_counter.fetch_add(1, Ordering::Relaxed);
                    let _ = tx_chan.send(ParseResult {
                        file_path: path_str,
                        file_hash: new_hash,
                        file_size,
                        file_mtime,
                        language: "skip".into(),
                        index_level: old.level.clone(),
                        line_count: 0,
                        symbols: vec![],
                        calls: vec![],
                    });
                    return;
                }
            }

            let mut parser = TsParser::new();
            if let Err(e) = parser.set_language(lang) {
                eprintln!("Warning: set_language failed: {:?}", e);
                return;
            }

            let (symbols, calls, line_count) =
                extract_symbols_and_calls(&content, &ext, lang, query);
            parsed_counter.fetch_add(1, Ordering::Relaxed);

            let _ = tx_chan.send(ParseResult {
                file_path: path_str,
                file_hash: new_hash,
                file_size,
                file_mtime,
                language: ext,
                index_level: "symbol".into(),
                line_count,
                symbols,
                calls,
            });
        });
    });

    // 6. Consumer (Main Thread)
    let batch_size: usize = 300;
    let mut tx = conn.transaction()?;

    let upsert_file_sql =
        "INSERT INTO files (file_path, file_hash, file_size, file_mtime, language, line_count, index_level, indexed_at, updated_at)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)
         ON CONFLICT(file_path) DO UPDATE SET file_hash=?2, file_size=?3, file_mtime=?4, language=?5, line_count=?6, index_level=?7, indexed_at=?8, updated_at=?9";
    let ins_symbol_sql =
        "INSERT INTO symbols (file_id, name, qualified_name, canonical_id, scope_path, symbol_type, line_start, line_end, signature)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)";

    let mut stmt_upsert_file = tx.prepare(upsert_file_sql)?;
    let mut stmt_del_symbols = tx.prepare("DELETE FROM symbols WHERE file_id = ?1")?;
    let mut stmt_ins_symbol = tx.prepare(ins_symbol_sql)?;
    let mut stmt_ins_call =
        tx.prepare("INSERT INTO calls (caller_id, callee_name, call_line) VALUES (?1, ?2, ?3)")?;

    let mut processed_count = 0;
    let mut changed_in_batch = 0;

    let project_prefix = args.project.clone().replace("\\", "/");

    // Process results
    let mut rx_iter = rx_chan.into_iter();
    while let Some(res) = rx_iter.next() {
        processed_count += 1;

        let mut file_path = res.file_path.clone();
        if file_path.starts_with(&project_prefix) {
            file_path = file_path.replace(&project_prefix, "");
        }
        if file_path.starts_with('/') {
            file_path = file_path[1..].to_string();
        }

        // Heartbeat
        if processed_count % 10 == 0 {
            let json = format!(
                r#"{{"timestamp": {}, "processed": {}, "total": {}}}"#,
                SystemTime::now()
                    .duration_since(UNIX_EPOCH)
                    .unwrap_or_default()
                    .as_secs(),
                processed_count,
                total
            );
            let _ = fs::write(heartbeat_path, json);
        }

        // Handle Skip
        if res.language == "skip" {
            continue;
        }

        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs();

        // 1. Upsert File
        stmt_upsert_file.execute(params![
            &file_path,
            &res.file_hash,
            res.file_size as i64,
            res.file_mtime,
            &res.language,
            res.line_count,
            &res.index_level,
            if res.index_level == "symbol" { now } else { 0 },
            now
        ])?;

        // 2. Lookup file id
        let file_id: i64 = tx.query_row(
            "SELECT file_id FROM files WHERE file_path = ?1",
            [&file_path],
            |r| r.get(0),
        )?;

        // 3. Replace symbols/calls for this file
        // meta level means metadata-only bootstrap: remove stale symbols and continue.
        stmt_del_symbols.execute(params![file_id])?;
        if res.index_level == "meta" {
            changed_in_batch += 1;
            if changed_in_batch >= batch_size {
                drop(stmt_upsert_file);
                drop(stmt_del_symbols);
                drop(stmt_ins_symbol);
                drop(stmt_ins_call);
                tx.commit()?;

                let _ = conn.query_row("PRAGMA wal_checkpoint(PASSIVE)", [], |r| {
                    Ok((
                        r.get::<_, i64>(0)?,
                        r.get::<_, i64>(1)?,
                        r.get::<_, i64>(2)?,
                    ))
                });

                tx = conn.transaction()?;
                stmt_upsert_file = tx.prepare(upsert_file_sql)?;
                stmt_del_symbols = tx.prepare("DELETE FROM symbols WHERE file_id = ?1")?;
                stmt_ins_symbol = tx.prepare(ins_symbol_sql)?;
                stmt_ins_call = tx.prepare(
                    "INSERT INTO calls (caller_id, callee_name, call_line) VALUES (?1, ?2, ?3)",
                )?;
                changed_in_batch = 0;
            }
            continue;
        }

        let mut temp_to_db_id: HashMap<usize, i64> = HashMap::new();

        for sym in &res.symbols {
            let prefix = match sym.symbol_type.as_str() {
                "class" | "struct" | "interface" => "class",
                "component" | "template" | "layout" | "slot" => "component",
                "selector" | "keyframes" | "media" => "style",
                "typedef" | "macro" | "namespace" => &sym.symbol_type,
                "constant" | "variable" => "const",
                _ => "func",
            };
            let canonical_id = format!("{}:{}::{}", prefix, res.file_path, sym.name);

            stmt_ins_symbol.execute(params![
                file_id,
                sym.name,
                sym.qualified_name,
                canonical_id,
                sym.scope_path,
                sym.symbol_type,
                sym.line_start,
                sym.line_end,
                sym.signature
            ])?;

            let db_id = tx.last_insert_rowid();
            temp_to_db_id.insert(sym.temp_id, db_id);
        }

        for call in &res.calls {
            if let Some(caller_db_id) = temp_to_db_id.get(&call.caller_temp_id) {
                stmt_ins_call.execute(params![*caller_db_id, call.callee_name, call.line])?;
            }
        }

        changed_in_batch += 1;
        if changed_in_batch >= batch_size {
            drop(stmt_upsert_file);
            drop(stmt_del_symbols);
            drop(stmt_ins_symbol);
            drop(stmt_ins_call);
            tx.commit()?;

            let _ = conn.query_row("PRAGMA wal_checkpoint(PASSIVE)", [], |r| {
                Ok((
                    r.get::<_, i64>(0)?,
                    r.get::<_, i64>(1)?,
                    r.get::<_, i64>(2)?,
                ))
            });

            tx = conn.transaction()?;
            stmt_upsert_file = tx.prepare(upsert_file_sql)?;
            stmt_del_symbols = tx.prepare("DELETE FROM symbols WHERE file_id = ?1")?;
            stmt_ins_symbol = tx.prepare(ins_symbol_sql)?;
            stmt_ins_call = tx.prepare(
                "INSERT INTO calls (caller_id, callee_name, call_line) VALUES (?1, ?2, ?3)",
            )?;
            changed_in_batch = 0;
        }
    }

    producer_handle.join().unwrap(); // Wait for producer to finish (should be done if channel closed)

    drop(stmt_upsert_file);
    drop(stmt_del_symbols);
    drop(stmt_ins_symbol);
    drop(stmt_ins_call);
    tx.commit()?;

    let final_tx = conn.transaction()?;

    // ========================================================================
    // 🆕 Phase: Clean up deleted files (增量清理阶段)
    // 删除数据库中存在但文件系统中已不存在的文件记录
    // 必须先于调用边自愈执行：先删文件再重连，否则清理阶段会制造新的悬空边
    // ========================================================================
    {
        let project_path = Path::new(&args.project);
        let mut stmt = final_tx.prepare("SELECT file_id, file_path FROM files")?;
        let rows: Vec<(i64, String)> = stmt
            .query_map([], |row| {
                Ok((row.get::<_, i64>(0)?, row.get::<_, String>(1)?))
            })?
            .filter_map(|r| r.ok())
            .collect();

        let mut deleted_count = 0;
        for (file_id, rel_path) in rows {
            let full_path = project_path.join(&rel_path);
            if !full_path.exists() {
                // File was deleted from filesystem, remove from index
                final_tx.execute("DELETE FROM symbols WHERE file_id = ?1", params![file_id])?;
                final_tx.execute("DELETE FROM files WHERE file_id = ?1", params![file_id])?;
                deleted_count += 1;
            }
        }

        if deleted_count > 0 {
            println!(
                "[Cleanup] Removed {} stale file entries from index",
                deleted_count
            );
        }
    }

    // ========================================================================
    // 🆕 Phase: 调用边自愈（Linking calls.callee_id，阶段 B）
    // 规则：同语言族内同文件优先，否则 symbol_id 最小；无匹配时保持 NULL
    // ========================================================================
    let (dangling, cross_lang, linked) = relink_calls(&final_tx)?;
    println!(
        "[Linking] Updated {} call edges with callee_id (invalidated dangling: {}, cross-language: {})",
        linked, dangling, cross_lang
    );

    final_tx.commit()?;

    // Final checkpoint after full pass.
    let _ = conn.query_row("PRAGMA wal_checkpoint(TRUNCATE)", [], |r| {
        Ok((
            r.get::<_, i64>(0)?,
            r.get::<_, i64>(1)?,
            r.get::<_, i64>(2)?,
        ))
    });

    let parsed_files = parsed_counter.load(Ordering::Relaxed);
    let meta_files = meta_counter.load(Ordering::Relaxed);
    let skipped_files = skipped_counter.load(Ordering::Relaxed);

    println!(
        "Indexing completed. Processed {} files. parsed={}, meta={}, skipped={}, strategy={}",
        processed_count, parsed_files, meta_files, skipped_files, strategy
    );
    // Write Output
    if let Some(out_path) = &args.output {
        let result = IndexResult {
            status: "success".into(),
            total_files: total,
            parsed_files,
            meta_files,
            skipped_files,
            strategy: strategy.to_string(),
            elapsed_ms: 0,
        };
        let f = fs::File::create(out_path)?;
        serde_json::to_writer(f, &result)?;
    }

    Ok(())
}

// ============================================================================
// 调用边自愈（Call Edge Relinking）
// ============================================================================

// 语言族 SQL 表达式：files.language 存的是小写扩展名
// js 系归 'js'，c 系归 'c'，html 系归 'html'，其余扩展名各自成族
fn lang_family_sql(col: &str) -> String {
    format!(
        "CASE WHEN {col} IN ('js', 'jsx', 'mjs', 'cjs', 'ts', 'tsx') THEN 'js'
         WHEN {col} IN ('c', 'h', 'cpp', 'cc', 'hpp') THEN 'c'
         WHEN {col} IN ('html', 'htm') THEN 'html'
         ELSE {col} END"
    )
}

// 每次索引收尾执行；必须在清理已删除文件之后调用（先删文件再重连，否则清理阶段会制造新的悬空边）
// 返回：(悬空而被清空的边数, 跨语言族而被清空的边数, 重新连上的边数)
fn relink_calls(tx: &rusqlite::Transaction) -> rusqlite::Result<(usize, usize, usize)> {
    // 步骤 A：被调符号已不存在（改名 / 删除 / 移动）→ 清空 callee_id
    let dangling = tx.execute(
        "UPDATE calls SET callee_id = NULL WHERE callee_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM symbols t WHERE t.canonical_id = calls.callee_id)",
        [],
    )?;

    // 步骤 B：调用方所在文件与被调符号所在文件语言族不同（按裸名字跨语言误连）→ 清空 callee_id
    let cross_lang = tx.execute(
        &format!(
            "UPDATE calls
             SET callee_id = NULL
             WHERE callee_id IS NOT NULL
               AND EXISTS (
                 SELECT 1 FROM symbols sc
                 JOIN files fc ON fc.file_id = sc.file_id
                 JOIN symbols t ON t.canonical_id = calls.callee_id
                 JOIN files ft ON ft.file_id = t.file_id
                 WHERE sc.symbol_id = calls.caller_id
                   AND {} <> {}
               )",
            lang_family_sql("fc.language"),
            lang_family_sql("ft.language")
        ),
        [],
    )?;

    // 步骤 C：callee_id 为空的边重连，规则：同语言族内同文件优先，其次同目录（目录 ≈ 包 / 模块），否则 symbol_id 最小
    let linked_before: i64 = tx.query_row(
        "SELECT COUNT(*) FROM calls WHERE callee_id IS NOT NULL",
        [],
        |r| r.get(0),
    )?;
    tx.execute(
        &format!(
            "UPDATE calls
             SET callee_id = (
                 SELECT s2.canonical_id
                 FROM symbols sc
                 JOIN symbols s2 ON s2.name = calls.callee_name
                 JOIN files fc ON fc.file_id = sc.file_id
                 JOIN files ft ON ft.file_id = s2.file_id
                 WHERE sc.symbol_id = calls.caller_id
                   AND {} = {}
                 ORDER BY CASE
                            WHEN s2.file_id = sc.file_id THEN 0
                            WHEN rtrim(fc.file_path, replace(fc.file_path, '/', '')) = rtrim(ft.file_path, replace(ft.file_path, '/', '')) THEN 1
                            ELSE 2 END,
                          s2.symbol_id ASC
                 LIMIT 1
             )
             WHERE callee_id IS NULL
               AND EXISTS (SELECT 1 FROM symbols s2 WHERE s2.name = calls.callee_name)",
            lang_family_sql("fc.language"),
            lang_family_sql("ft.language")
        ),
        [],
    )?;
    // UPDATE 的行数包含仍未解析的边，所以用前后差值统计真正连上的边数
    let linked_after: i64 = tx.query_row(
        "SELECT COUNT(*) FROM calls WHERE callee_id IS NOT NULL",
        [],
        |r| r.get(0),
    )?;

    Ok((
        dangling,
        cross_lang,
        (linked_after - linked_before) as usize,
    ))
}

#[derive(Serialize)]
struct QueryResult {
    status: String,
    query: String,
    found_symbol: Option<Node>,
    match_type: Option<String>, // 🆕 匹配类型：exact/prefix_suffix/substring/levenshtein/stem
    candidates: Vec<CandidateMatch>, // 🆕 多候选列表
    related_nodes: Vec<CallerInfo>,
}

#[derive(Serialize, Clone)]
struct CandidateMatch {
    node: Node,
    match_type: String,
    score: f32,
}

#[derive(Serialize)]
struct CallerInfo {
    node: Node,
    call_type: String,
}

// ============================================================================
// Progressive Fallback Search (渐进式容错查询)
// ============================================================================
use strsim::levenshtein;

fn progressive_search(conn: &Connection, query_str: &str) -> Option<(Node, String)> {
    let (best, _, _) = progressive_search_multi(conn, query_str);
    best.map(|n| (n.0, n.1))
}

// 🆕 多候选渐进式搜索 (5层全部执行，不提前返回)
fn progressive_search_multi(
    conn: &Connection,
    query_str: &str,
) -> (Option<(Node, String)>, Vec<CandidateMatch>, bool) {
    let mut candidates: Vec<CandidateMatch> = vec![];
    let max_candidates = 20; // 增加上限

    // Layer 1: 精确匹配 (score = 1.0)
    if let Some(node) = exact_match(conn, query_str) {
        candidates.push(CandidateMatch {
            node,
            match_type: "exact".to_string(),
            score: 1.0,
        });
    }

    // Layer 2: 前缀/后缀匹配 (score = 0.9)
    let prefix_matches = prefix_suffix_match_multi(conn, query_str, max_candidates);
    for node in prefix_matches {
        candidates.push(CandidateMatch {
            node,
            match_type: "prefix_suffix".to_string(),
            score: 0.9,
        });
    }

    // Layer 3: 子串匹配 (score = 0.8)
    let substring_matches = substring_match_multi(conn, query_str, max_candidates);
    for node in substring_matches {
        candidates.push(CandidateMatch {
            node,
            match_type: "substring".to_string(),
            score: 0.8,
        });
    }

    // Layer 4: 编辑距离匹配 (score based on distance)
    let lev_matches = levenshtein_match_multi(conn, query_str, 3, max_candidates);
    for (node, dist) in lev_matches {
        let score = 1.0 - (dist as f32 / 4.0);
        candidates.push(CandidateMatch {
            node,
            match_type: format!("levenshtein_d{}", dist),
            score,
        });
    }

    // Layer 5: 词根匹配 (score = 0.5)
    let stem_matches = stem_match_multi(conn, query_str, max_candidates);
    for node in stem_matches {
        candidates.push(CandidateMatch {
            node,
            match_type: "stem".to_string(),
            score: 0.5,
        });
    }

    // 去重（按 canonical_id，保留 score 最高的）
    use std::collections::HashMap;
    let mut unique_map: HashMap<String, CandidateMatch> = HashMap::new();
    for c in candidates {
        let id = c.node.id.clone();
        if let Some(existing) = unique_map.get(&id) {
            if c.score > existing.score {
                unique_map.insert(id, c);
            }
        } else {
            unique_map.insert(id, c);
        }
    }

    let mut unique_candidates: Vec<CandidateMatch> = unique_map.into_values().collect();
    unique_candidates.sort_by(|a, b| {
        b.score
            .partial_cmp(&a.score)
            .unwrap_or(std::cmp::Ordering::Equal)
    });

    if unique_candidates.is_empty() {
        return (None, unique_candidates, false);
    }

    // 最佳匹配 = score 最高的第一个
    let best = unique_candidates[0].clone();
    (
        Some((best.node, best.match_type)),
        unique_candidates,
        true,
    )
}

// 🆕 修改：使用 canonical_id 而不是 symbol_id
fn exact_match(conn: &Connection, query: &str) -> Option<Node> {
    let mut stmt = conn.prepare(
        "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
         FROM symbols JOIN files ON symbols.file_id = files.file_id
         WHERE name = ?1 LIMIT 1"
    ).ok()?;
    stmt.query_row([query], |row| {
        Ok(Node {
            id: row.get::<_, String>(0)?, // 🆕 canonical_id
            name: row.get(1)?,
            qualified_name: row.get(2)?,
            file_path: row.get(3)?,
            line_start: row.get(4)?,
            line_end: row.get(5)?,
            node_type: row.get(6)?,
            signature: None,
            calls: vec![],
        })
    })
    .ok()
}

// 🆕 修改：使用 canonical_id
fn prefix_suffix_match(conn: &Connection, query: &str) -> Option<Node> {
    let prefix_pattern = format!("{}%", query);
    let suffix_pattern = format!("%{}", query);
    let mut stmt = conn.prepare(
        "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
         FROM symbols JOIN files ON symbols.file_id = files.file_id
         WHERE name LIKE ?1 OR name LIKE ?2 LIMIT 1"
    ).ok()?;
    stmt.query_row([prefix_pattern, suffix_pattern], |row| {
        Ok(Node {
            id: row.get::<_, String>(0)?, // 🆕 canonical_id
            name: row.get(1)?,
            qualified_name: row.get(2)?,
            file_path: row.get(3)?,
            line_start: row.get(4)?,
            line_end: row.get(5)?,
            node_type: row.get(6)?,
            signature: None,
            calls: vec![],
        })
    })
    .ok()
}

// 🆕 修改：使用 canonical_id
fn substring_match(conn: &Connection, query: &str) -> Option<Node> {
    let pattern = format!("%{}%", query);
    let mut stmt = conn.prepare(
        "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
         FROM symbols JOIN files ON symbols.file_id = files.file_id
         WHERE name LIKE ?1 LIMIT 1"
    ).ok()?;
    stmt.query_row([pattern], |row| {
        Ok(Node {
            id: row.get::<_, String>(0)?, // 🆕 canonical_id
            name: row.get(1)?,
            qualified_name: row.get(2)?,
            file_path: row.get(3)?,
            line_start: row.get(4)?,
            line_end: row.get(5)?,
            node_type: row.get(6)?,
            signature: None,
            calls: vec![],
        })
    })
    .ok()
}

// 🆕 修改：使用 canonical_id
fn levenshtein_match(conn: &Connection, query: &str, max_distance: usize) -> Option<Node> {
    // 获取所有符号名，在内存中计算编辑距离
    let mut stmt = conn.prepare(
        "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
         FROM symbols JOIN files ON symbols.file_id = files.file_id"
    ).ok()?;

    let mut best: Option<(Node, usize)> = None;
    let query_lower = query.to_lowercase();

    let rows = stmt
        .query_map([], |row| {
            Ok(Node {
                id: row.get::<_, String>(0)?, // 🆕 canonical_id
                name: row.get(1)?,
                qualified_name: row.get(2)?,
                file_path: row.get(3)?,
                line_start: row.get(4)?,
                line_end: row.get(5)?,
                node_type: row.get(6)?,
                signature: None,
                calls: vec![],
            })
        })
        .ok()?;

    for r in rows {
        if let Ok(node) = r {
            let dist = levenshtein(&query_lower, &node.name.to_lowercase());
            if dist <= max_distance {
                if best.is_none() || dist < best.as_ref().unwrap().1 {
                    best = Some((node, dist));
                }
            }
        }
    }

    best.map(|(n, _)| n)
}

// 🆕 修改：使用 canonical_id
fn stem_match(conn: &Connection, query: &str) -> Option<Node> {
    // 简单词根：取前 4 个字符
    if query.len() < 4 {
        return None;
    }
    let stem = &query[..4];
    let pattern = format!("{}%", stem);
    let mut stmt = conn.prepare(
        "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
         FROM symbols JOIN files ON symbols.file_id = files.file_id
         WHERE name LIKE ?1 LIMIT 5"
    ).ok()?;
    stmt.query_row([pattern], |row| {
        Ok(Node {
            id: row.get::<_, String>(0)?, // 🆕 canonical_id
            name: row.get(1)?,
            qualified_name: row.get(2)?,
            file_path: row.get(3)?,
            line_start: row.get(4)?,
            line_end: row.get(5)?,
            node_type: row.get(6)?,
            signature: None,
            calls: vec![],
        })
    })
    .ok()
}

// ============================================================================
// Multi-Candidate Match Functions (多候选匹配函数)
// ============================================================================

// 🆕 修改：使用 canonical_id
fn prefix_suffix_match_multi(conn: &Connection, query: &str, limit: usize) -> Vec<Node> {
    let prefix_pattern = format!("{}%", query);
    let suffix_pattern = format!("%{}", query);
    let mut stmt = match conn.prepare(
        "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
         FROM symbols JOIN files ON symbols.file_id = files.file_id
         WHERE name LIKE ?1 OR name LIKE ?2 LIMIT ?3",
    ) {
        Ok(s) => s,
        Err(_) => return vec![],
    };

    let rows = match stmt.query_map(
        params![prefix_pattern, suffix_pattern, limit as i64],
        |row| {
            Ok(Node {
                id: row.get::<_, String>(0)?, // 🆕 canonical_id
                name: row.get(1)?,
                qualified_name: row.get(2)?,
                file_path: row.get(3)?,
                line_start: row.get(4)?,
                line_end: row.get(5)?,
                node_type: row.get(6)?,
                signature: None,
                calls: vec![],
            })
        },
    ) {
        Ok(r) => r,
        Err(_) => return vec![],
    };

    rows.filter_map(|r| r.ok()).collect()
}

// 🆕 修改：使用 canonical_id
fn substring_match_multi(conn: &Connection, query: &str, limit: usize) -> Vec<Node> {
    let pattern = format!("%{}%", query);
    let mut stmt = match conn.prepare(
        "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
         FROM symbols JOIN files ON symbols.file_id = files.file_id
         WHERE name LIKE ?1 LIMIT ?2",
    ) {
        Ok(s) => s,
        Err(_) => return vec![],
    };

    let rows = match stmt.query_map(params![pattern, limit as i64], |row| {
        Ok(Node {
            id: row.get::<_, String>(0)?, // 🆕 canonical_id
            name: row.get(1)?,
            qualified_name: row.get(2)?,
            file_path: row.get(3)?,
            line_start: row.get(4)?,
            line_end: row.get(5)?,
            node_type: row.get(6)?,
            signature: None,
            calls: vec![],
        })
    }) {
        Ok(r) => r,
        Err(_) => return vec![],
    };

    rows.filter_map(|r| r.ok()).collect()
}

// 🆕 修改：使用 canonical_id
fn levenshtein_match_multi(
    conn: &Connection,
    query: &str,
    max_distance: usize,
    limit: usize,
) -> Vec<(Node, usize)> {
    let mut stmt = match conn.prepare(
        "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
         FROM symbols JOIN files ON symbols.file_id = files.file_id",
    ) {
        Ok(s) => s,
        Err(_) => return vec![],
    };

    let query_lower = query.to_lowercase();
    let mut matches: Vec<(Node, usize)> = vec![];

    let rows = match stmt.query_map([], |row| {
        Ok(Node {
            id: row.get::<_, String>(0)?, // 🆕 canonical_id
            name: row.get(1)?,
            qualified_name: row.get(2)?,
            file_path: row.get(3)?,
            line_start: row.get(4)?,
            line_end: row.get(5)?,
            node_type: row.get(6)?,
            signature: None,
            calls: vec![],
        })
    }) {
        Ok(r) => r,
        Err(_) => return vec![],
    };

    for r in rows {
        if let Ok(node) = r {
            let dist = levenshtein(&query_lower, &node.name.to_lowercase());
            if dist <= max_distance {
                matches.push((node, dist));
            }
        }
    }

    // 按距离排序
    matches.sort_by_key(|(_, d)| *d);
    matches.truncate(limit);
    matches
}

// 🆕 修改：使用 canonical_id
fn stem_match_multi(conn: &Connection, query: &str, limit: usize) -> Vec<Node> {
    if query.len() < 4 {
        return vec![];
    }
    let stem = &query[..4];
    let pattern = format!("{}%", stem);
    let mut stmt = match conn.prepare(
        "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
         FROM symbols JOIN files ON symbols.file_id = files.file_id
         WHERE name LIKE ?1 LIMIT ?2",
    ) {
        Ok(s) => s,
        Err(_) => return vec![],
    };

    let rows = match stmt.query_map(params![pattern, limit as i64], |row| {
        Ok(Node {
            id: row.get::<_, String>(0)?, // 🆕 canonical_id
            name: row.get(1)?,
            qualified_name: row.get(2)?,
            file_path: row.get(3)?,
            line_start: row.get(4)?,
            line_end: row.get(5)?,
            node_type: row.get(6)?,
            signature: None,
            calls: vec![],
        })
    }) {
        Ok(r) => r,
        Err(_) => return vec![],
    };

    rows.filter_map(|r| r.ok()).collect()
}

fn run_query(args: &Args) -> anyhow::Result<()> {
    let conn = Connection::open(&args.db)?;

    // 策略优先级：
    // 1. 如果有 file + line，按行号定位符号
    // 2. 如果有 query，使用模糊匹配

    let mut found: Option<Node>;
    let mut candidates: Vec<CandidateMatch> = vec![];
    let mut match_type_str: Option<String> = None;

    if let (Some(file_path), Some(line_num)) = (&args.file, &args.line) {
        // === 行号定位模式 ===
        // 找到包含该行的符号（line_start <= line <= line_end）
        let mut stmt = conn.prepare(
            "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
             FROM symbols JOIN files ON symbols.file_id = files.file_id
             WHERE file_path LIKE ?1 AND line_start <= ?2 AND line_end >= ?2
             ORDER BY (line_end - line_start) ASC
             LIMIT 1",
        )?;
        // 使用 LIKE 模糊匹配文件路径（支持相对路径）
        let file_pattern = format!("%{}", file_path.replace("\\", "/"));
        found = stmt
            .query_row(params![file_pattern, line_num], |row| {
                Ok(Node {
                    id: row.get::<_, String>(0)?,
                    name: row.get(1)?,
                    qualified_name: row.get(2)?,
                    file_path: row.get(3)?,
                    line_start: row.get(4)?,
                    line_end: row.get(5)?,
                    node_type: row.get(6)?,
                    signature: None,
                    calls: vec![],
                })
            })
            .optional()?;
    } else if let Some(query_str) = &args.query {
        // === 渐进式容错匹配（多候选） ===
        let (best_match, cands, _success) = progressive_search_multi(&conn, query_str);
        found = best_match.clone().map(|(node, _)| node);
        candidates = cands;
        match_type_str = best_match.map(|(_, mt)| mt);
    } else {
        // 无查询条件
        found = None;
        candidates = vec![];
        match_type_str = None;
    }

    // 查找调用者（保持原有逻辑）
    let mut related = vec![];
    if let Some(ref sym) = found {
        let mut call_stmt = conn.prepare(
            "SELECT s.canonical_id, s.name, s.qualified_name, f.file_path, s.line_start, s.line_end, s.symbol_type
             FROM calls c
             JOIN symbols s ON c.caller_id = s.symbol_id
             JOIN files f ON s.file_id = f.file_id
             WHERE c.callee_id = ?1 OR (c.callee_id IS NULL AND c.callee_name = ?2)"
        )?;

        let rows = call_stmt.query_map(params![sym.id.clone(), sym.name.clone()], |row| {
            Ok(CallerInfo {
                node: Node {
                    id: row.get::<_, String>(0)?,
                    name: row.get(1)?,
                    qualified_name: row.get(2)?,
                    file_path: row.get(3)?,
                    line_start: row.get(4)?,
                    line_end: row.get(5)?,
                    node_type: row.get(6)?,
                    signature: None,
                    calls: vec![],
                },
                call_type: "direct".to_string(),
            })
        })?;

        for r in rows {
            if let Ok(info) = r {
                related.push(info);
            }
        }
    }

    // 🧹 统一后置处理：将数据库中读取的相对路径在内存中恢复为绝对路径
    let project_prefix = args.project.clone().replace("\\", "/");
    let resolve_path = |p: &str| -> String {
        if p.is_empty() { return p.to_string(); }
        if project_prefix.ends_with('/') {
            format!("{}{}", project_prefix, p)
        } else {
            format!("{}/{}", project_prefix, p)
        }
    };

    if let Some(ref mut sym) = found {
        sym.file_path = resolve_path(&sym.file_path);
    }
    for cand in &mut candidates {
        cand.node.file_path = resolve_path(&cand.node.file_path);
    }
    for info in &mut related {
        info.node.file_path = resolve_path(&info.node.file_path);
    }

    // 输出结果
    if let Some(out_path) = &args.output {
        let res = QueryResult {
            status: "success".to_string(),
            query: args.query.clone().unwrap_or_default(),
            found_symbol: found,
            match_type: match_type_str,
            candidates: candidates,
            related_nodes: related,
        };
        let f = fs::File::create(out_path)?;
        serde_json::to_writer(f, &res)?;
    }

    Ok(())
}

#[derive(Serialize)]
struct MapResult {
    statistics: Stats,
    structure: HashMap<String, Vec<Node>>,
    elapsed: String,
}

#[derive(Serialize, Default)]
struct Stats {
    total_files: usize,
    total_symbols: usize,
}

// ============================================================================
// --scope 路径边界匹配
// ============================================================================

// --scope 归一化：去空白、去开头的 "./" 和首尾 "/"，反斜杠转正斜杠；归一化后为空表示不限范围
fn normalize_scope(raw: Option<&String>) -> Option<String> {
    let scope = raw?
        .trim()
        .trim_start_matches("./")
        .trim_matches('/')
        .replace('\\', "/");
    if scope.is_empty() {
        None
    } else {
        Some(scope)
    }
}

// scope 匹配条件：等于 scope，或以 scope + "/" 开头（internal/tool 不会匹配到 internal/tools/...）。
// 不用 LIKE：目录名里的 _ 和 % 会被当成通配符，ASCII 还会大小写不敏感。{param} 由调用方绑定 scope 原值。
fn scope_condition(col: &str, param: &str) -> String {
    format!("({col} = {param} OR substr({col}, 1, length({param}) + 1) = {param} || '/')")
}

// 索引库里的相对路径是否落在 scope 内，与 scope_condition 的判定一致
fn path_in_scope(file_path: &str, scope: &str) -> bool {
    let file_path = file_path.replace('\\', "/");
    file_path == scope || file_path.starts_with(&format!("{}/", scope))
}

fn run_map(args: &Args) -> anyhow::Result<()> {
    let conn = Connection::open(&args.db)?;

    // Stats
    let mut stats = Stats::default();

    // Structure
    let mut structure: HashMap<String, Vec<Node>> = HashMap::new();

    // 🆕 修改：添加 canonical_id 和 signature 字段
    let sql_base = "SELECT file_path, name, qualified_name, symbol_type, line_start, line_end, canonical_id, signature FROM symbols JOIN files ON symbols.file_id = files.file_id";

    if let Some(scope) = &args.scope {
        if let Some(scope) = normalize_scope(Some(scope)) {
            // === 有 Scope 过滤 ===
            let in_scope = scope_condition("file_path", "?1");

            // Stats (Scoped)
            stats.total_files = conn
                .query_row(&format!("SELECT count(*) FROM files WHERE {in_scope}"), params![scope], |r| r.get(0))
                .unwrap_or(0);
            stats.total_symbols = conn.query_row(&format!("SELECT count(*) FROM symbols JOIN files ON symbols.file_id = files.file_id WHERE {in_scope}"), params![scope], |r| r.get(0)).unwrap_or(0);

            let sql = format!("{} WHERE {in_scope}", sql_base);
            let mut stmt = conn.prepare(&sql)?;
            let project_prefix = args.project.replace("\\", "/");
            let rows = stmt.query_map(params![scope], |row| {
                let rel_path: String = row.get(0)?;
                let full_path = if project_prefix.ends_with('/') {
                    format!("{}{}", project_prefix, rel_path)
                } else {
                    format!("{}/{}", project_prefix, rel_path)
                };

                Ok((
                    full_path.clone(), // HashMap Key
                    Node {
                        id: row.get::<_, String>(6)?,
                        name: row.get(1)?,
                        qualified_name: row.get(2)?,
                        file_path: full_path, // Node.file_path
                        line_start: row.get(4)?,
                        line_end: row.get(5)?,
                        node_type: row.get(3)?,
                        signature: row.get(7)?,
                        calls: vec![],
                    },
                ))
            })?;

            for r in rows {
                if let Ok((path, node)) = r {
                    structure.entry(path).or_default().push(node);
                }
            }
        } else {
            // === Scope 为空字符串，视为全量 ===
            stats.total_files = conn
                .query_row("SELECT count(*) FROM files", [], |r| r.get(0))
                .unwrap_or(0);
            stats.total_symbols = conn
                .query_row("SELECT count(*) FROM symbols", [], |r| r.get(0))
                .unwrap_or(0);

            let mut stmt = conn.prepare(sql_base)?;
            let project_prefix = args.project.replace("\\", "/");
            let rows = stmt.query_map([], |row| {
                let rel_path: String = row.get(0)?;
                let full_path = if project_prefix.ends_with('/') {
                    format!("{}{}", project_prefix, rel_path)
                } else {
                    format!("{}/{}", project_prefix, rel_path)
                };

                Ok((
                    full_path.clone(),
                    Node {
                        id: row.get::<_, String>(6)?,
                        name: row.get(1)?,
                        qualified_name: row.get(2)?,
                        file_path: full_path,
                        line_start: row.get(4)?,
                        line_end: row.get(5)?,
                        node_type: row.get(3)?,
                        signature: row.get(7)?,
                        calls: vec![],
                    },
                ))
            })?;
            for r in rows {
                if let Ok((path, node)) = r {
                    structure.entry(path).or_default().push(node);
                }
            }
        }
    } else {
        // === 无 Scope 参数，视为全量 ===
        stats.total_files = conn
            .query_row("SELECT count(*) FROM files", [], |r| r.get(0))
            .unwrap_or(0);
        stats.total_symbols = conn
            .query_row("SELECT count(*) FROM symbols", [], |r| r.get(0))
            .unwrap_or(0);

        let mut stmt = conn.prepare(sql_base)?;
        let project_prefix = args.project.replace("\\", "/");
        let rows = stmt.query_map([], |row| {
            let rel_path: String = row.get(0)?;
            let full_path = if project_prefix.ends_with('/') {
                format!("{}{}", project_prefix, rel_path)
            } else {
                format!("{}/{}", project_prefix, rel_path)
            };

            Ok((
                full_path.clone(),
                Node {
                    id: row.get::<_, String>(6)?,
                    name: row.get(1)?,
                    qualified_name: row.get(2)?,
                    file_path: full_path,
                    line_start: row.get(4)?,
                    line_end: row.get(5)?,
                    node_type: row.get(3)?,
                    signature: row.get(7)?, // 🆕
                    calls: vec![],
                },
            ))
        })?;
        for r in rows {
            if let Ok((path, node)) = r {
                structure.entry(path).or_default().push(node);
            }
        }
    };

    if let Some(out_path) = &args.output {
        let res = MapResult {
            statistics: stats,
            structure,
            elapsed: "0s".to_string(),
        };
        let f = fs::File::create(out_path)?;
        serde_json::to_writer(f, &res)?;
    }

    Ok(())
}

fn get_parser_setup() -> HashMap<String, (Language, Query)> {
    let mut map = HashMap::new();

    let ext_lang_pairs: Vec<(&str, &str)> = vec![
        ("py", "python"),
        ("js", "javascript"), ("jsx", "javascript"), ("mjs", "javascript"), ("cjs", "javascript"),
        ("ts", "typescript"), ("tsx", "tsx"),
        ("html", "html"), ("htm", "html"),
        ("css", "css"),
        ("go", "go"),
        ("rs", "rust"),
        ("java", "java"),
        ("c", "c"), ("h", "c"),
        ("cpp", "cpp"), ("cc", "cpp"), ("hpp", "cpp"),
    ];

    let mut lang_to_exts: HashMap<&str, Vec<&str>> = HashMap::new();
    for (ext, lang) in &ext_lang_pairs {
        lang_to_exts.entry(lang).or_default().push(ext);
    }

    for (lang_name, exts) in &lang_to_exts {
        let lang = match get_language(lang_name) {
            Ok(l) => l,
            Err(e) => {
                eprintln!("Warning: failed to load language '{}': {}", lang_name, e);
                continue;
            }
        };

        if let Some(query_str) = get_query_for_language(lang_name) {
            for ext in exts {
                match Query::new(&lang, query_str) {
                    Ok(query) => {
                        map.insert(ext.to_string(), (lang.clone(), query));
                    }
                    Err(e) => {
                        eprintln!("Warning: invalid query for '{}' (ext {}): {}", lang_name, ext, e);
                    }
                }
            }
        }
    }

    map
}

// ============================================================================
// Impact Analysis & Dice Algorithm (Rust Implementation)
// ============================================================================

#[derive(Serialize)]
struct AnalysisResult {
    status: String,
    node_id: String,
    complexity_score: f64,
    complexity_level: String,
    affected_nodes: usize,
    direct_callers: Vec<CallerInfo>,
    indirect_callers: Vec<CallerInfo>,
    risk_level: String,
    modification_checklist: Vec<String>,
    target_file: String,
    target_line: usize,
    same_name_count: usize,
    same_name_defs: Vec<SymbolSite>,
}

// 一处符号定义的位置
#[derive(Serialize)]
struct SymbolSite {
    file_path: String,
    line_start: usize,
}

// 同名定义最多回报几处
const SAME_NAME_SITES_LIMIT: usize = 5;

// 路径后缀条件：{col} 等于 {param}，或以 "/" + {param} 结尾（按整段匹配，tools/a.go 不会命中 xtools/a.go）。
// 不用 LIKE：路径里的 _ 和 % 会被当成通配符，ASCII 还会大小写不敏感。
fn path_suffix_condition(col: &str, param: &str) -> String {
    format!("({col} = {param} OR substr({col}, -length({param}) - 1) = '/' || {param})")
}

fn row_to_symbol(row: &rusqlite::Row) -> Result<Node> {
    Ok(Node {
        id: row.get(0)?,
        name: row.get(1)?,
        qualified_name: row.get(2)?,
        file_path: row.get(3)?,
        line_start: row.get(4)?,
        line_end: row.get(5)?,
        node_type: row.get(6)?,
        signature: None,
        calls: vec![],
    })
}

// 按 "路径:名字" 或 "名字" 精确定位目标符号，查不到返回 None，不回退到别的符号：
// 名字必须完全相等（区分大小写）；带路径时，该路径须是索引库路径本身或它的整段后缀。
// 同名多定义都命中时取最近索引的一处，其余定义由 same_name_definitions 回报，交给调用方消歧。
fn locate_target(conn: &Connection, query: &str) -> Result<Option<Node>> {
    let (name, path) = match query.rfind(':') {
        Some(idx) => (&query[idx + 1..], Some(query[..idx].replace('\\', "/"))),
        None => (query, None),
    };
    let sql = format!(
        "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
         FROM symbols JOIN files ON symbols.file_id = files.file_id
         WHERE name = ?1{}
         ORDER BY files.indexed_at DESC, files.file_mtime DESC LIMIT 1",
        match path {
            Some(_) => format!(" AND {}", path_suffix_condition("file_path", "?2")),
            None => String::new(),
        }
    );
    let mut stmt = conn.prepare(&sql)?;
    let node = match &path {
        Some(path) => stmt.query_row(params![name, path], row_to_symbol).optional()?,
        None => stmt.query_row(params![name], row_to_symbol).optional()?,
    };
    Ok(node)
}

// 与目标同语言族的同名定义（不含目标自身）：返回 (总数, 最近索引的至多 limit 处)。
// 只看同语言族，与调用边的连边范围一致：跨语言的同名类型不构成歧义。
fn same_name_definitions(conn: &Connection, target: &Node, limit: usize) -> Result<(usize, Vec<SymbolSite>)> {
    let target_family = format!(
        "SELECT {} FROM symbols t JOIN files ft ON ft.file_id = t.file_id WHERE t.canonical_id = ?2",
        lang_family_sql("ft.language")
    );
    let filter = format!(
        "s.name = ?1 AND s.canonical_id <> ?2 AND {} = ({target_family})",
        lang_family_sql("f.language")
    );
    let total: usize = conn.query_row(
        &format!("SELECT count(*) FROM symbols s JOIN files f ON f.file_id = s.file_id WHERE {filter}"),
        params![target.name, target.id],
        |r| r.get(0),
    )?;
    let mut stmt = conn.prepare(&format!(
        "SELECT f.file_path, s.line_start FROM symbols s JOIN files f ON f.file_id = s.file_id
         WHERE {filter} ORDER BY f.indexed_at DESC, f.file_mtime DESC LIMIT ?3"
    ))?;
    let sites = stmt
        .query_map(params![target.name, target.id, limit], |row| {
            Ok(SymbolSite {
                file_path: row.get(0)?,
                line_start: row.get(1)?,
            })
        })?
        .filter_map(|r| r.ok())
        .collect();
    Ok((total, sites))
}

// 🆕 修改：使用 canonical_id
fn run_analyze(args: &Args) -> anyhow::Result<()> {
    let conn = Connection::open(&args.db)?;
    let query_str = args.query.as_ref().expect("Query required for analysis");
    // --scope 子图限定：目标符号与调用关系的两端都必须落在 scope 内；归一化后为空则与不带 scope 完全一致
    let scope = normalize_scope(args.scope.as_ref());

    // 1. 定位目标符号：只做精确匹配，查不到就如实返回，不回退到别的符号
    // 支持带文件路径（"路径:名字"）消歧：flow_trace 传的就是这一种
    let target_node = locate_target(&conn, query_str)?;

    // --scope 下目标符号必须落在 scope 内
    let target_node = match (&scope, target_node) {
        (Some(scope), Some(node)) if !path_in_scope(&node.file_path, scope) => None,
        (_, node) => node,
    };

    let mut target = match target_node {
        Some(n) => n,
        None => {
            // Return empty/error JSON
            if let Some(out_path) = &args.output {
                let err = serde_json::json!({"status": "error", "message": "Symbol not found"});
                let f = fs::File::create(out_path)?;
                serde_json::to_writer(f, &err)?;
            }
            return Ok(());
        }
    };

    // 同名定义只用到名字和 canonical_id：要在 target.id 被移走之前查，
    // 也必须在路径还原成绝对路径之前查（索引库里存的是相对路径）
    let (same_name_count, mut same_name_sites) =
        same_name_definitions(&conn, &target, SAME_NAME_SITES_LIMIT)?;

    // 🆕 target.id 现在是 canonical_id (String)，不再需要 parse
    let target_id: String = target.id;

    // 2. Build In-Memory Graph (Adjacency & Reverse Adjacency)
    // For Dice: we need Outgoing edges (Calls).
    // For Impact: we need Incoming edges (Called By).

    // Query all calls: caller_id -> callee_id

    println!("Building dependency graph...");

    // Load all calls
    // 使用 canonical_id (String) 而不是 i64 (symbol_id)
    let mut adjacency: HashMap<String, Vec<String>> = HashMap::new(); // Caller -> Callee(s)
    let mut reverse_adjacency: HashMap<String, Vec<String>> = HashMap::new(); // Callee -> Caller(s)

    {
        // JOIN symbols 获取 caller 的 canonical_id；callee_id 为空的调用解析不到目标符号（标准库 / 第三方），建图时直接丢弃。
        // 不按 callee_name 回退连边：那会不分语言族地连向所有同名符号，绕过索引收尾的调用边自愈。
        // --scope 非空时只纳入调用双方都落在该目录内的边
        let scoped_sql = scope.as_ref().map(|_| {
            format!(
                "SELECT s.canonical_id, c.callee_id FROM calls c
                 JOIN symbols s ON c.caller_id = s.symbol_id
                 JOIN files f ON f.file_id = s.file_id
                 JOIN symbols t ON t.canonical_id = c.callee_id
                 JOIN files ft ON ft.file_id = t.file_id
                 WHERE {} AND {}",
                scope_condition("f.file_path", "?1"),
                scope_condition("ft.file_path", "?1")
            )
        });
        let mut s = conn.prepare(scoped_sql.as_deref().unwrap_or(
            "SELECT s.canonical_id, c.callee_id FROM calls c JOIN symbols s ON c.caller_id = s.symbol_id",
        ))?;
        let rows = s.query_map(rusqlite::params_from_iter(scope.iter().map(String::as_str)), |r| {
            Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?))
        })?;
        for r in rows {
            if let Ok((caller_canonical_id, callee_id)) = r {
                adjacency
                    .entry(caller_canonical_id.clone())
                    .or_default()
                    .push(callee_id.clone());
                reverse_adjacency
                    .entry(callee_id)
                    .or_default()
                    .push(caller_canonical_id);
            }
        }
    }

    // 3. Impact Analysis (BFS)
    let mut direct_nodes = Vec::new();
    let mut indirect_nodes = Vec::new();
    let mut affected_nodes = HashSet::new();

    let direction = args.direction.to_lowercase();

    // 我们定义“主方向图”
    // 如果是 backward (影响分析)，我们需要找到“谁在调用我”，即使用 reverse_adjacency
    // 如果是 forward (依赖分析)，我们需要找到“我在调用谁”，即使用 adjacency
    let primary_graph = if direction == "forward" {
        &adjacency
    } else {
        &reverse_adjacency // 默认 backward
    };

    // Direct
    if let Some(nodes) = primary_graph.get(&target_id) {
        for cid in nodes {
            // 忽略无效边：边指向的符号已不存在（库被外部改动）时跳过该边，不中止整个分析
            let Some(node) = get_node_by_id(&conn, cid).optional()? else {
                continue;
            };
            affected_nodes.insert(cid.clone());
            direct_nodes.push(CallerInfo {
                node,
                call_type: "direct".to_string(),
            });
        }
    }

    // Indirect (Depth 2-3) - BFS
    let mut queue: Vec<(String, usize)> = direct_nodes
        .iter()
        .map(|c| (c.node.id.clone(), 1))
        .collect();
    let mut visited: HashSet<String> = HashSet::new();
    visited.insert(target_id.clone());
    for c in &direct_nodes {
        visited.insert(c.node.id.clone());
    }

    while let Some((curr, depth)) = queue.pop() {
        if depth >= 3 {
            continue;
        }
        if let Some(nodes) = primary_graph.get(&curr) {
            for cid in nodes {
                if !visited.contains(cid) {
                    visited.insert(cid.clone());
                    // 忽略无效边：同 Direct，取不到节点则跳过
                    let Some(node) = get_node_by_id(&conn, cid).optional()? else {
                        continue;
                    };
                    affected_nodes.insert(cid.clone());
                    indirect_nodes.push(CallerInfo {
                        node,
                        call_type: "indirect".to_string(),
                    });
                    queue.push((cid.clone(), depth + 1));
                }
            }
        }
    }

    // 4. Dice Algorithm (Complexity Score via Random Walk)
    // Run random walk starting from target node on the DIRECT graph (forward).
    // "If I am complex, I call many things which call many things."
    use rand::prelude::IndexedRandom; // rand 0.9 fix

    // 🆕 使用 String (canonical_id) 而不是 i64 (symbol_id)
    let mut walk_visits: HashMap<String, u32> = HashMap::new();
    let num_walks = 1000;
    let walk_length = 10;
    let damping = 0.85;
    let mut rng = rand::rng(); // rand 0.9 fix

    for _ in 0..num_walks {
        let mut curr = target_id.clone();
        for _ in 0..walk_length {
            *walk_visits.entry(curr.clone()).or_insert(0) += 1;

            if rand::random::<f64>() > damping {
                break;
            }

            match adjacency.get(&curr) {
                Some(neighbors) if !neighbors.is_empty() => {
                    curr = neighbors.choose(&mut rng).unwrap().clone();
                }
                _ => break,
            }
        }
    }

    // Calculate Score
    // Scope (Affected Nodes in dependency chain) - actually Random Walk measures "Effort to understand dependencies".
    let coverage = walk_visits.len();

    // Density (Fan-out)
    let out_degree = adjacency.get(&target_id).map(|v| v.len()).unwrap_or(0);
    let in_degree = reverse_adjacency
        .get(&target_id)
        .map(|v| v.len())
        .unwrap_or(0);

    // Formula from dice.py: (affected * 0.4) + (density * 0.3) + (variance * 0.3)
    // Simplify for Rust MVP
    let complexity_score =
        (coverage as f64 * 0.5) + (out_degree as f64 * 2.0) + (in_degree as f64 * 1.0);
    let normalized_score = if complexity_score > 100.0 {
        100.0
    } else {
        complexity_score
    };

    let complexity_level = if normalized_score < 20.0 {
        "Simple"
    } else if normalized_score < 50.0 {
        "Medium"
    } else if normalized_score < 80.0 {
        "High"
    } else {
        "Extreme"
    };

    // Risk Level (Only meaningful for backward)
    let total_affected = direct_nodes.len() + indirect_nodes.len();
    let risk_level = if total_affected == 0 {
        "low"
    } else if total_affected <= 3 {
        "low"
    } else if total_affected <= 10 {
        "medium"
    } else {
        "high"
    };

    // 🧹 统一后置处理：将数据库中读取的相对路径在内存中恢复为绝对路径
    let project_prefix = args.project.clone().replace("\\", "/");
    let resolve_path = |p: &str| -> String {
        if p.is_empty() { return p.to_string(); }
        if project_prefix.ends_with('/') {
            format!("{}{}", project_prefix, p)
        } else {
            format!("{}/{}", project_prefix, p)
        }
    };

    target.file_path = resolve_path(&target.file_path);
    for site in &mut same_name_sites {
        site.file_path = resolve_path(&site.file_path);
    }
    for c in &mut direct_nodes {
        c.node.file_path = resolve_path(&c.node.file_path);
    }
    for c in &mut indirect_nodes {
        c.node.file_path = resolve_path(&c.node.file_path);
    }

    // Generate Checklist
    let mut checklist = vec![format!(
        "📌 Target Symbol: {} ({})",
        target.qualified_name, target.file_path
    )];
    let label = if direction == "forward" {
        "Dependency"
    } else {
        "Caller"
    };
    for c in &direct_nodes {
        checklist.push(format!(
            "⚠️ Check {}: {}:{} ({})",
            label, c.node.node_type, c.node.name, c.node.file_path
        ));
    }

    let final_res = AnalysisResult {
        status: "success".to_string(),
        node_id: target_id,
        complexity_score: normalized_score,
        complexity_level: complexity_level.to_string(),
        affected_nodes: total_affected,
        direct_callers: direct_nodes,
        indirect_callers: indirect_nodes,
        risk_level: risk_level.to_string(),
        modification_checklist: checklist,
        target_file: target.file_path.clone(),
        target_line: target.line_start,
        same_name_count,
        same_name_defs: same_name_sites,
    };

    if let Some(out_path) = &args.output {
        let f = fs::File::create(out_path)?;
        serde_json::to_writer(f, &final_res)?;
    }

    Ok(())
}

// 🆕 修改：使用 canonical_id (String) 而不是 symbol_id (i64)
fn get_node_by_id(conn: &Connection, id: &str) -> Result<Node> {
    conn.query_row(
        "SELECT canonical_id, name, qualified_name, file_path, line_start, line_end, symbol_type
         FROM symbols JOIN files ON symbols.file_id = files.file_id
         WHERE canonical_id = ?1",
        [id],
        |row| {
            Ok(Node {
                id: row.get::<_, String>(0)?, // 🆕 canonical_id
                name: row.get(1)?,
                qualified_name: row.get(2)?,
                file_path: row.get(3)?,
                line_start: row.get(4)?,
                line_end: row.get(5)?,
                node_type: row.get(6)?,
                signature: None,
                calls: vec![],
            })
        },
    )
}

// ============================================================================
// Snapshot & Diff
// ============================================================================

#[derive(Serialize, Deserialize)]
struct Snapshot {
    timestamp: u64,
    symbols: HashMap<String, SnapshotSymbol>, // key: qualified_name (or id if stable)
}

#[derive(Serialize, Deserialize, Debug, PartialEq)] // Added PartialEq for easy diff
struct SnapshotSymbol {
    name: String,
    qualified_name: String,
    file_path: String,
    symbol_type: String,
    line_start: usize,
    signature: Option<String>,
    calls: Vec<String>, // List of callee qualified_names
}

// 🆕 修改：使用 canonical_id
fn run_snapshot(args: &Args) -> anyhow::Result<()> {
    // Export current DB state to a JSON file
    let conn = Connection::open(&args.db)?;

    // 1. Load Symbols
    let mut symbols_map: HashMap<String, SnapshotSymbol> = HashMap::new();
    let mut id_to_qname: HashMap<String, String> = HashMap::new(); // 🆕 canonical_id -> qualified_name

    {
        // 🆕 查询包含 canonical_id
        let mut stmt = conn.prepare("SELECT canonical_id, name, qualified_name, file_path, line_start, symbol_type FROM symbols JOIN files ON symbols.file_id = files.file_id")?;
        let rows = stmt.query_map([], |row| {
            Ok((
                row.get::<_, String>(0)?, // 🆕 canonical_id
                SnapshotSymbol {
                    name: row.get(1)?,
                    qualified_name: row.get(2)?,
                    file_path: row.get(3)?,
                    symbol_type: row.get(5)?,
                    line_start: row.get(4)?,
                    signature: None,
                    calls: vec![],
                },
            ))
        })?;

        for r in rows {
            if let Ok((id, sym)) = r {
                id_to_qname.insert(id.clone(), sym.qualified_name.clone());
                // Use canonical_id as stable key
                symbols_map.insert(id, sym);
            }
        }
    }

    // 2. Load Calls (hydrate symbols)
    {
        // 🆕 JOIN symbols 表获取 canonical_id
        let mut stmt = conn.prepare("SELECT s.canonical_id, c.callee_name FROM calls c JOIN symbols s ON c.caller_id = s.symbol_id")?;
        let rows = stmt.query_map([], |row| {
            Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?))
        })?;

        for r in rows {
            if let Ok((caller_canonical_id, callee_name)) = r {
                if let Some(sym) = symbols_map.get_mut(&caller_canonical_id) {
                    sym.calls.push(callee_name);
                }
            }
        }
    }

    let snapshot = Snapshot {
        timestamp: SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_secs(),
        symbols: symbols_map,
    };

    if let Some(out_path) = &args.output {
        let f = fs::File::create(out_path)?;
        serde_json::to_writer(f, &snapshot)?;
    } else {
        // Print to stdout? No, binary output usually silent unless error.
    }

    Ok(())
}

#[derive(Serialize)]
struct DiffResult {
    added: Vec<String>,
    removed: Vec<String>,
    modified: Vec<String>,
    details: HashMap<String, DiffDetail>,
}

#[derive(Serialize)]
struct DiffDetail {
    change_type: String, // "signature_changed", "calls_changed", "moved"
    diff_msg: String,
}

fn run_diff(args: &Args) -> anyhow::Result<()> {
    let base_path = args.base.as_ref().expect("Base snapshot required for diff");
    let target_path = args
        .target
        .as_ref()
        .expect("Target snapshot required for diff");

    let base: Snapshot = serde_json::from_reader(fs::File::open(base_path)?)?;
    let target: Snapshot = serde_json::from_reader(fs::File::open(target_path)?)?;

    let mut added = vec![];
    let mut removed = vec![];
    let mut modified = vec![];
    let mut details = HashMap::new();

    // Check Removed
    for (k, _) in &base.symbols {
        if !target.symbols.contains_key(k) {
            removed.push(k.clone());
        }
    }

    // Check Added & Modified
    for (k, target_sym) in &target.symbols {
        if !base.symbols.contains_key(k) {
            added.push(k.clone());
        } else {
            let base_sym = base.symbols.get(k).unwrap();

            // Compare
            let mut diffs = vec![];

            if base_sym.file_path != target_sym.file_path {
                diffs.push(format!(
                    "Moved from {} to {}",
                    base_sym.file_path, target_sym.file_path
                ));
            }

            if base_sym.symbol_type != target_sym.symbol_type {
                diffs.push(format!(
                    "Type changed: {} -> {}",
                    base_sym.symbol_type, target_sym.symbol_type
                ));
            }

            // Check Calls
            let base_calls: HashSet<_> = base_sym.calls.iter().collect();
            let target_calls: HashSet<_> = target_sym.calls.iter().collect();

            let new_calls: Vec<_> = target_calls.difference(&base_calls).collect();
            let lost_calls: Vec<_> = base_calls.difference(&target_calls).collect();

            if !new_calls.is_empty() {
                diffs.push(format!("Added calls: {:?}", new_calls));
            }
            if !lost_calls.is_empty() {
                diffs.push(format!("Removed calls: {:?}", lost_calls));
            }

            if !diffs.is_empty() {
                modified.push(k.clone());
                details.insert(
                    k.clone(),
                    DiffDetail {
                        change_type: "modified".into(),
                        diff_msg: diffs.join("; "),
                    },
                );
            }
        }
    }

    let res = DiffResult {
        added,
        removed,
        modified,
        details,
    };

    if let Some(out_path) = &args.output {
        let f = fs::File::create(out_path)?;
        serde_json::to_writer(f, &res)?;
    }

    Ok(())
}

// ============================================================================
// Structure Mode - 快速目录结构扫描 (No AST)
// ============================================================================

#[derive(Serialize)]
struct DirInfo {
    file_count: usize,
    files: Vec<String>,
}

#[derive(Serialize)]
struct StructureResult {
    status: String,
    total_files: usize,
    structure: HashMap<String, DirInfo>,
}

fn run_structure(args: &Args) -> anyhow::Result<()> {
    // 快速目录扫描，不做任何 AST 解析
    let project_path = Path::new(&args.project);

    let scan_root = if let Some(scope) = &args.scope {
        let normalized = scope.trim().trim_start_matches("./").trim_matches('/');
        if normalized.is_empty() {
            PathBuf::from(&args.project)
        } else {
            project_path.join(normalized)
        }
    } else {
        PathBuf::from(&args.project)
    };

    // 构建目录遍历器
    let mut builder = WalkBuilder::new(&scan_root);
    builder.hidden(false);
    builder.git_ignore(true);

    // 应用忽略目录过滤（包含默认忽略）
    let default_ignores: HashSet<String> = [
        ".git",
        "node_modules",
        "vendor",
        "dist",
        "build",
        "out",
        "target",
        "__pycache__",
        ".venv",
        "venv",
        "site-packages",
        ".m2",
        ".gradle",
        ".idea",
        ".vscode",
        "coverage",
        "_build",
        ".next",
        ".nuxt",
        ".svelte-kit",
    ]
    .into_iter()
    .map(|s| s.to_string())
    .collect();

    {
        let mut ignore_set = default_ignores;
        if let Some(ignores) = &args.ignore_dirs {
            for s in ignores
                .split(',')
                .map(|s| s.trim())
                .filter(|s| !s.is_empty())
            {
                ignore_set.insert(s.to_string());
            }
        }
        builder.filter_entry(move |entry| {
            if !entry.file_type().map(|f| f.is_dir()).unwrap_or(false) {
                return true;
            }
            !ignore_set.contains(entry.file_name().to_str().unwrap_or(""))
        });
    }

    // 应用扩展名过滤
    let allowed_exts: HashSet<String> = args
        .extensions
        .as_ref()
        .map(|s| {
            s.split(',')
                .map(|ext| ext.trim().trim_start_matches('.').to_string())
                .collect()
        })
        .unwrap_or_default();

    // 收集文件，按目录分组
    let include_files = args.detail == "full";
    let file_list_limit: usize = 50;
    let mut structure: HashMap<String, DirInfo> = HashMap::new();
    let mut total_files = 0;

    for entry in builder.build() {
        if let Ok(entry) = entry {
            if entry.file_type().map(|t| t.is_file()).unwrap_or(false) {
                let path = entry.path();

                // 扩展名过滤
                if !allowed_exts.is_empty() {
                    let ext = path.extension().and_then(|e| e.to_str()).unwrap_or("");
                    if !allowed_exts.contains(ext) {
                        continue;
                    }
                }

                // 计算相对路径
                let rel_path = path.strip_prefix(project_path).unwrap_or(path);
                let rel_str = rel_path.to_string_lossy().replace("\\", "/");

                // 提取目录和文件名
                let (dir, file_name) = if let Some(parent) = rel_path.parent() {
                    let parent_str = parent.to_string_lossy().replace("\\", "/");
                    let fname = rel_path
                        .file_name()
                        .map(|n| n.to_string_lossy().to_string())
                        .unwrap_or_default();
                    (parent_str, fname)
                } else {
                    ("".to_string(), rel_str.to_string())
                };

                // 添加到结构
                let dir_info = structure.entry(dir).or_insert(DirInfo {
                    file_count: 0,
                    files: vec![],
                });
                dir_info.file_count += 1;
                if include_files && dir_info.files.len() < file_list_limit {
                    dir_info.files.push(file_name);
                }
                total_files += 1;
            }
        }
    }

    // 输出结果
    let result = StructureResult {
        status: "success".to_string(),
        total_files,
        structure,
    };

    if let Some(out_path) = &args.output {
        let f = fs::File::create(out_path)?;
        serde_json::to_writer(f, &result)?;
    }

    Ok(())
}

// ============================================================================
// Ensure Languages Mode
// ============================================================================

fn run_ensure_languages(args: &Args) -> anyhow::Result<()> {
    let project_path = Path::new(&args.project);
    if !project_path.exists() {
        anyhow::bail!("Project path does not exist: {}", args.project);
    }

    // 1. Collect unique file extensions from the project
    let mut ext_set: HashSet<String> = HashSet::new();
    let walker = WalkBuilder::new(project_path)
        .hidden(true)
        .git_ignore(true)
        .git_global(true)
        .git_exclude(true)
        .build();

    for entry in walker.flatten() {
        if let Some(ext) = entry.path().extension() {
            if let Some(ext_str) = ext.to_str() {
                ext_set.insert(ext_str.to_lowercase());
            }
        }
    }

    // 2. Map extensions to language names and trigger download
    let mut results: Vec<EnsureLangResult> = Vec::new();
    let mut seen_langs: HashSet<String> = HashSet::new();

    for ext in &ext_set {
        // detect_language_from_extension expects bare extension WITHOUT dot
        if let Some(lang_ref) = detect_language_from_extension(ext) {
            let lang_name = lang_ref.to_string();
            if seen_langs.contains(&lang_name) {
                continue;
            }
            seen_langs.insert(lang_name.clone());

            match get_language(lang_ref) {
                Ok(_lang) => {
                    let lang_owned = lang_name.clone();
                    results.push(EnsureLangResult {
                        language: lang_name,
                        extensions: ext_set
                            .iter()
                            .filter(|e| {
                                detect_language_from_extension(e)
                                    .map(|l| l == lang_owned)
                                    .unwrap_or(false)
                            })
                            .cloned()
                            .collect(),
                        status: "ok".to_string(),
                    });
                }
                Err(e) => {
                    results.push(EnsureLangResult {
                        language: lang_name,
                        extensions: vec![ext.clone()],
                        status: format!("download_failed: {}", e),
                    });
                }
            }
        }
    }

    // 3. Output JSON
    let output = serde_json::json!({
        "project": args.project,
        "total_extensions_found": ext_set.len(),
        "languages": results,
    });

    let json = serde_json::to_string_pretty(&output)?;
    println!("{}", json);

    if let Some(out_path) = &args.output {
        fs::write(out_path, &json)?;
    }

    Ok(())
}

#[derive(Serialize)]
struct EnsureLangResult {
    language: String,
    extensions: Vec<String>,
    status: String,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn html_symbol_type_assigns_semantic_roles() {
        assert_eq!(html_symbol_type("main", "<main>"), Some("layout"));
        assert_eq!(
            html_symbol_type("my-card", "<my-card></my-card>"),
            Some("component")
        );
        assert_eq!(
            html_symbol_type("div", r#"<div id="app"></div>"#),
            Some("layout")
        );
        assert_eq!(html_symbol_type("template", "<template></template>"), Some("template"));
        assert_eq!(html_symbol_type("slot", "<slot></slot>"), Some("slot"));
        assert_eq!(html_symbol_type("div", "<div></div>"), None);
        assert_eq!(html_symbol_type("span", "<span></span>"), None);
    }

    #[test]
    fn parser_setup_registers_html_extensions() {
        let setup = get_parser_setup();
        assert!(setup.contains_key("html"));
        assert!(setup.contains_key("htm"));
        assert!(setup.contains_key("css"));
    }

    #[test]
    fn html_query_extracts_structural_symbols() {
        let setup = get_parser_setup();
        let (lang, query) = setup.get("html").expect("html parser setup missing");

        let mut parser = TsParser::new();
        parser.set_language(lang).expect("failed to set html language");

        let source = r#"
            <body>
              <main id="app">
                <div class="hero"></div>
                <my-card></my-card>
              </main>
            </body>
        "#;
        let tree = parser.parse(source, None).expect("failed to parse html");
        let mut cursor = QueryCursor::new();
        let mut matches = cursor.matches(query, tree.root_node(), source.as_bytes());
        let capture_names = query.capture_names();

        let mut names = Vec::new();
        while let Some(m) = matches.next() {
            let mut node_name: Option<String> = None;
            let mut node_type: Option<&str> = None;
            let mut def_node: Option<tree_sitter::Node> = None;

            for capture in m.captures {
                let capture_name = &capture_names[capture.index as usize];
                match capture_name.as_ref() {
                    "name" => {
                        node_name = Some(
                            source[capture.node.start_byte()..capture.node.end_byte()].to_string(),
                        );
                    }
                    _ if capture_kind(capture_name).is_some() => {
                        node_type = capture_kind(capture_name);
                        def_node = Some(capture.node);
                    }
                    _ => {}
                }
            }

            if let (Some(name), Some(kind), Some(full_node)) = (node_name, node_type, def_node) {
                let snippet = &source[full_node.start_byte()..full_node.end_byte()];
                if kind == "component" && html_symbol_type(&name, snippet).is_some() {
                    names.push(name);
                }
            }
        }

        assert!(names.iter().any(|name| name == "body"));
        assert!(names.iter().any(|name| name == "main"));
        assert!(names.iter().any(|name| name == "my-card"));
        assert!(!names.iter().any(|name| name == "div"));
    }

    #[test]
    fn html_query_resolves_semantic_symbol_types() {
        let setup = get_parser_setup();
        let (lang, query) = setup.get("html").expect("html parser setup missing");

        let mut parser = TsParser::new();
        parser.set_language(lang).expect("failed to set html language");

        let source = r#"
            <body>
              <template id="row-template"></template>
              <slot name="actions"></slot>
              <my-panel></my-panel>
            </body>
        "#;
        let tree = parser.parse(source, None).expect("failed to parse html");
        let mut cursor = QueryCursor::new();
        let mut matches = cursor.matches(query, tree.root_node(), source.as_bytes());
        let capture_names = query.capture_names();

        let mut resolved = HashMap::new();
        while let Some(m) = matches.next() {
            let mut node_name: Option<String> = None;
            let mut def_node: Option<tree_sitter::Node> = None;

            for capture in m.captures {
                let capture_name = &capture_names[capture.index as usize];
                match capture_name.as_ref() {
                    "name" => {
                        node_name = Some(
                            source[capture.node.start_byte()..capture.node.end_byte()].to_string(),
                        );
                    }
                    _ if capture_kind(capture_name).is_some() => {
                        def_node = Some(capture.node);
                    }
                    _ => {}
                }
            }

            if let (Some(name), Some(full_node)) = (node_name, def_node) {
                let snippet = &source[full_node.start_byte()..full_node.end_byte()];
                if let Some(kind) = html_symbol_type(&name, snippet) {
                    resolved.insert(name, kind.to_string());
                }
            }
        }

        assert_eq!(resolved.get("body").map(String::as_str), Some("layout"));
        assert_eq!(resolved.get("template").map(String::as_str), Some("template"));
        assert_eq!(resolved.get("slot").map(String::as_str), Some("slot"));
        assert_eq!(resolved.get("my-panel").map(String::as_str), Some("component"));
    }

    #[test]
    fn css_query_extracts_selectors_and_keyframes() {
        let setup = get_parser_setup();
        let (lang, query) = setup.get("css").expect("css parser setup missing");

        let mut parser = TsParser::new();
        parser.set_language(lang).expect("failed to set css language");

        let source = r#"
            .hero-section {
                color: red;
            }
            #app {
                display: flex;
            }
            @keyframes fadeIn {
                from { opacity: 0; }
                to { opacity: 1; }
            }
        "#;
        let tree = parser.parse(source, None).expect("failed to parse css");
        let mut cursor = QueryCursor::new();
        let mut matches = cursor.matches(query, tree.root_node(), source.as_bytes());
        let capture_names = query.capture_names();

        let mut found_types: Vec<(String, String)> = Vec::new();
        while let Some(m) = matches.next() {
            let mut node_name: Option<String> = None;
            let mut def_node: Option<tree_sitter::Node> = None;

            for capture in m.captures {
                let capture_name = &capture_names[capture.index as usize];
                match capture_name.as_ref() {
                    "name" => {
                        node_name = Some(
                            source[capture.node.start_byte()..capture.node.end_byte()].to_string(),
                        );
                    }
                    _ if capture_kind(capture_name).is_some() => {
                        def_node = Some(capture.node);
                    }
                    _ => {}
                }
            }

            if let (Some(name), Some(full_node)) = (node_name, def_node) {
                if let Some(kind) = css_symbol_type(full_node.kind()) {
                    found_types.push((name.trim().to_string(), kind.to_string()));
                }
            }
        }

        assert!(found_types.iter().any(|(n, t)| n == ".hero-section" && t == "selector"));
        assert!(found_types.iter().any(|(n, t)| n == "#app" && t == "selector"));
        assert!(found_types.iter().any(|(n, t)| n == "fadeIn" && t == "keyframes"));
    }

    #[test]
    fn python_query_captures_basic_calls() {
        let setup = get_parser_setup();
        let (lang, query) = setup.get("py").expect("python parser setup missing");

        let mut parser = TsParser::new();
        parser
            .set_language(lang)
            .expect("failed to set python language");

        let source = r#"
def cmd_foo():
    helper()

def helper():
    pass
"#;
        let tree = parser.parse(source, None).expect("failed to parse python");
        let mut cursor = QueryCursor::new();
        let mut matches = cursor.matches(query, tree.root_node(), source.as_bytes());
        let capture_names = query.capture_names();

        let mut defs = Vec::new();
        let mut calls = Vec::new();

        while let Some(m) = matches.next() {
            let mut node_name: Option<String> = None;
            let mut def_node: Option<tree_sitter::Node> = None;
            let mut callee_node: Option<tree_sitter::Node> = None;

            for capture in m.captures {
                let capture_name = &capture_names[capture.index as usize];
                match capture_name.as_ref() {
                    "name" => {
                        node_name = Some(
                            source[capture.node.start_byte()..capture.node.end_byte()].to_string(),
                        );
                    }
                    "callee" => {
                        callee_node = Some(capture.node);
                    }
                    _ if capture_kind(capture_name).is_some() => {
                        def_node = Some(capture.node);
                    }
                    _ => {}
                }
            }

            if let Some(name) = node_name {
                if def_node.is_some() {
                    defs.push(name);
                }
            }
            if let Some(callee_node) = callee_node {
                calls.push(source[callee_node.start_byte()..callee_node.end_byte()].to_string());
            }
        }

        assert!(defs.iter().any(|name| name == "cmd_foo"));
        assert!(defs.iter().any(|name| name == "helper"));
        assert!(calls.iter().any(|name| name == "helper"));
    }

    #[test]
    fn python_query_captures_keyword_dispatch_binding() {
        let setup = get_parser_setup();
        let (lang, query) = setup.get("py").expect("python parser setup missing");

        let mut parser = TsParser::new();
        parser
            .set_language(lang)
            .expect("failed to set python language");

        let source = r#"
def cmd_foo():
    pass

def build():
    parser.set_defaults(func=cmd_foo)
"#;
        let tree = parser.parse(source, None).expect("failed to parse python");
        let mut cursor = QueryCursor::new();
        let mut matches = cursor.matches(query, tree.root_node(), source.as_bytes());
        let capture_names = query.capture_names();

        let mut seen_keyword = false;
        while let Some(m) = matches.next() {
            let mut bind_name: Option<String> = None;
            let mut bind_value: Option<String> = None;
            let mut callee: Option<String> = None;

            for capture in m.captures {
                let capture_name = &capture_names[capture.index as usize];
                match capture_name.as_ref() {
                    "bind.name" => {
                        bind_name = Some(
                            source[capture.node.start_byte()..capture.node.end_byte()].to_string(),
                        );
                    }
                    "bind.value" => {
                        bind_value = Some(
                            source[capture.node.start_byte()..capture.node.end_byte()].to_string(),
                        );
                    }
                    "callee" => {
                        callee = Some(
                            source[capture.node.start_byte()..capture.node.end_byte()].to_string(),
                        );
                    }
                    _ => {}
                }
            }

            if bind_name.as_deref() == Some("func")
                && bind_value.as_deref() == Some("cmd_foo")
                && callee.as_deref() == Some("set_defaults")
            {
                seen_keyword = true;
                break;
            }
        }

        assert!(seen_keyword);
    }

    #[test]
    fn python_dispatch_binding_resolves_args_func_call() {
        let setup = get_parser_setup();
        let (lang, query) = setup.get("py").expect("python parser setup missing");

        let source = r#"
def cmd_foo(args):
    pass

def main():
    parser.set_defaults(func=cmd_foo)
    args = parser.parse_args()
    args.func(args)
"#;

        let (symbols, calls, _) = extract_symbols_and_calls(source, "py", lang, query);
        let main_tid = symbols
            .iter()
            .find(|symbol| symbol.name == "main")
            .map(|symbol| symbol.temp_id)
            .expect("main symbol missing");

        assert!(calls
            .iter()
            .any(|call| call.caller_temp_id == main_tid && call.callee_name == "cmd_foo"));
    }

    // 测试夹具：插入一个文件，返回 file_id
    fn insert_file(conn: &Connection, file_path: &str, language: &str) -> i64 {
        conn.execute(
            "INSERT INTO files (file_path, file_hash, language, updated_at) VALUES (?1, 'hash', ?2, 0)",
            params![file_path, language],
        )
        .unwrap();
        conn.last_insert_rowid()
    }

    #[test]
    fn lang_family_sql_groups_related_extensions() {
        let conn = Connection::open_in_memory().unwrap();
        init_db(&conn).unwrap();

        let expectations = [
            ("js", "js"),
            ("ts", "js"),
            ("tsx", "js"),
            ("c", "c"),
            ("cpp", "c"),
            ("h", "c"),
            ("html", "html"),
            ("htm", "html"),
            ("go", "go"),
            ("py", "py"),
            ("rs", "rs"),
        ];
        for (language, expected) in expectations {
            let file_path = format!("sample.{}", language);
            insert_file(&conn, &file_path, language);
            let family: String = conn
                .query_row(
                    &format!(
                        "SELECT {} FROM files WHERE file_path = ?1",
                        lang_family_sql("language")
                    ),
                    [&file_path],
                    |r| r.get(0),
                )
                .unwrap();
            assert_eq!(family, expected, "language {} 的语言族", language);
        }
    }

    // 测试夹具：插入一个符号，返回 (symbol_id, canonical_id)
    fn insert_symbol(conn: &Connection, file_id: i64, name: &str) -> (i64, String) {
        let file_path: String = conn
            .query_row(
                "SELECT file_path FROM files WHERE file_id = ?1",
                [file_id],
                |r| r.get(0),
            )
            .unwrap();
        let canonical_id = format!("func:{}::{}", file_path, name);
        conn.execute(
            "INSERT INTO symbols (file_id, name, qualified_name, canonical_id, symbol_type, line_start, line_end)
             VALUES (?1, ?2, ?2, ?3, 'function', 1, 1)",
            params![file_id, name, canonical_id],
        )
        .unwrap();
        (conn.last_insert_rowid(), canonical_id)
    }

    // 测试夹具：插入一条调用边，返回 call_id
    fn insert_call(
        conn: &Connection,
        caller_id: i64,
        callee_name: &str,
        callee_id: Option<&str>,
    ) -> i64 {
        conn.execute(
            "INSERT INTO calls (caller_id, callee_name, call_line, callee_id) VALUES (?1, ?2, 0, ?3)",
            params![caller_id, callee_name, callee_id],
        )
        .unwrap();
        conn.last_insert_rowid()
    }

    // 读取一条边当前的 callee_id
    fn callee_id_of(tx: &rusqlite::Transaction, call_id: i64) -> Option<String> {
        tx.query_row(
            "SELECT callee_id FROM calls WHERE call_id = ?1",
            [call_id],
            |r| r.get(0),
        )
        .unwrap()
    }

    #[test]
    fn relink_calls_self_heals_call_edges() {
        let mut conn = Connection::open_in_memory().unwrap();
        init_db(&conn).unwrap();

        let go_a = insert_file(&conn, "a.go", "go");
        let go_b = insert_file(&conn, "b.go", "go");
        let go_e = insert_file(&conn, "e.go", "go");
        let ts_c = insert_file(&conn, "c.ts", "ts");
        let tsx_d = insert_file(&conn, "d.tsx", "tsx");

        // 插入顺序决定 symbol_id：让跨语言族 / 跨文件候选排在前面，
        // 这样重连结果只能是由语言族条件和“同文件优先”选出来的，而不是碰巧取了最小 id
        let (_, _) = insert_symbol(&conn, go_b, "local"); // symbol_id 1
        let (alpha_id, _) = insert_symbol(&conn, go_a, "alpha"); // symbol_id 2
        let (_, local_a) = insert_symbol(&conn, go_a, "local"); // symbol_id 3
        let (make_ts_id, make_ts) = insert_symbol(&conn, ts_c, "make"); // symbol_id 4
        let (_, _) = insert_symbol(&conn, ts_c, "helper"); // symbol_id 5
        let (_, render_ts) = insert_symbol(&conn, ts_c, "render"); // symbol_id 6
        let (_, helper_b) = insert_symbol(&conn, go_b, "helper"); // symbol_id 7
        let (_, _) = insert_symbol(&conn, go_e, "helper"); // symbol_id 8
        let (_, _) = insert_symbol(&conn, tsx_d, "render"); // symbol_id 9
        let (panel_tsx_id, _) = insert_symbol(&conn, tsx_d, "panel"); // symbol_id 10

        // 边 1：已悬空（被调符号不存在）
        let dangling = insert_call(&conn, alpha_id, "gone", Some("func:a.go::gone"));
        // 边 2：Go 调用方连到了 TS 同名符号（跨语言族）
        let cross_lang = insert_call(&conn, alpha_id, "make", Some(&make_ts));
        // 边 3：未解析，存在同语言族匹配
        let same_family = insert_call(&conn, alpha_id, "helper", None);
        // 边 4：未解析，只有跨语言族候选
        let cross_only = insert_call(&conn, alpha_id, "render", None);
        // 边 5：未解析，同文件候选 id 更大（同文件优先应压过 symbol_id 最小）
        let same_file = insert_call(&conn, alpha_id, "local", None);
        // 边 6：已连且同语言族（ts → ts），应保持不变
        let keep = insert_call(&conn, make_ts_id, "render", Some(&render_ts));
        // 边 7：未解析，tsx 调用方连 ts 定义（同属 js 族）
        let tsx_caller = insert_call(&conn, panel_tsx_id, "make", None);

        let tx = conn.transaction().unwrap();
        // 悬空 1 条；跨语言族 1 条；真正连上 3 条（边 3 / 5 / 7），未解析的边不计入 linked
        assert_eq!(relink_calls(&tx).unwrap(), (1, 1, 3));

        assert_eq!(callee_id_of(&tx, dangling), None);
        assert_eq!(callee_id_of(&tx, cross_lang), None);
        assert_eq!(callee_id_of(&tx, same_family), Some(helper_b));
        assert_eq!(callee_id_of(&tx, cross_only), None);
        assert_eq!(callee_id_of(&tx, same_file), Some(local_a));
        assert_eq!(callee_id_of(&tx, keep), Some(render_ts));
        assert_eq!(callee_id_of(&tx, tsx_caller), Some(make_ts));
        tx.commit().unwrap();

        // 幂等：边已收敛后再跑一次，不应再有清空或重连
        let tx = conn.transaction().unwrap();
        assert_eq!(relink_calls(&tx).unwrap(), (0, 0, 0));
        tx.commit().unwrap();
    }

    // scope 只按路径段边界匹配：SQL 条件与 path_in_scope 的判定必须逐条一致
    #[test]
    fn scope_matches_on_path_boundary_only() {
        assert_eq!(
            normalize_scope(Some(&" ./internal/tool/ ".to_string())).as_deref(),
            Some("internal/tool")
        );
        assert_eq!(normalize_scope(Some(&String::new())), None);
        assert_eq!(normalize_scope(None), None);

        let conn = Connection::open_in_memory().unwrap();
        let stored = [
            "internal/tool/a.go",
            "internal/tool",
            "internal/tools/b.go",
            "internal/tool_x/c.go",
            "internal/tool%d/e.go",
            "Internal/Tool/f.go",
        ];
        for scope in ["internal/tool", "internal/tool_x", "internal/tool%", "Internal/Tool"] {
            let mut stmt = conn
                .prepare(&format!(
                    "SELECT value FROM (SELECT ?1 AS value) WHERE {}",
                    scope_condition("value", "?2")
                ))
                .unwrap();
            for path in stored {
                let hit = stmt
                    .query_row(params![path, scope], |_| Ok(true))
                    .optional()
                    .unwrap()
                    .unwrap_or(false);
                assert_eq!(hit, path_in_scope(path, scope), "scope {scope:?} path {path:?}");
            }
        }

        let in_tool: Vec<&str> = stored
            .iter()
            .copied()
            .filter(|p| path_in_scope(p, "internal/tool"))
            .collect();
        assert_eq!(in_tool, ["internal/tool/a.go", "internal/tool"]);
    }

    // 同名函数分布在多个目录：调用方连到自己目录下的定义，而不是 id 最小的那个
    #[test]
    fn relink_calls_prefers_same_directory() {
        let mut conn = Connection::open_in_memory().unwrap();
        init_db(&conn).unwrap();

        // other 目录先插入，它的 Shared id 最小
        let other = insert_file(&conn, "other/shared.go", "go");
        let pkg = insert_file(&conn, "pkg/shared.go", "go");
        let caller = insert_file(&conn, "pkg/caller.go", "go");
        insert_symbol(&conn, other, "Shared");
        let (_, pkg_shared) = insert_symbol(&conn, pkg, "Shared");
        let (caller_id, _) = insert_symbol(&conn, caller, "Caller");

        let call = insert_call(&conn, caller_id, "Shared", None);
        let tx = conn.transaction().unwrap();
        assert_eq!(relink_calls(&tx).unwrap(), (0, 0, 1));
        assert_eq!(callee_id_of(&tx, call), Some(pkg_shared));
        tx.commit().unwrap();
    }

    // 测试夹具：按指定的索引时间插入文件（定位与同名清单都按最近索引优先）
    fn insert_file_indexed_at(conn: &Connection, file_path: &str, language: &str, indexed_at: i64) -> i64 {
        conn.execute(
            "INSERT INTO files (file_path, file_hash, language, indexed_at, updated_at)
             VALUES (?1, 'hash', ?2, ?3, 0)",
            params![file_path, language, indexed_at],
        )
        .unwrap();
        conn.last_insert_rowid()
    }

    // locate_target 的结果压成 (名字, 文件)，便于断言
    fn located(conn: &Connection, query: &str) -> Option<(String, String)> {
        locate_target(conn, query)
            .unwrap()
            .map(|n| (n.name, n.file_path))
    }

    // 目标定位只做精确匹配：不换文件、不换名字，也不做大小写容错
    #[test]
    fn locate_target_is_exact_only() {
        let conn = Connection::open_in_memory().unwrap();
        init_db(&conn).unwrap();
        let tools = insert_file_indexed_at(&conn, "internal/tools/a.go", "go", 20);
        let core = insert_file_indexed_at(&conn, "internal/core/a.go", "go", 10);
        insert_symbol(&conn, tools, "Handle");
        insert_symbol(&conn, core, "Handle");
        insert_symbol(&conn, tools, "handleRequest");

        // 不带路径：同名取最近索引的一处
        assert_eq!(
            located(&conn, "Handle"),
            Some(("Handle".into(), "internal/tools/a.go".into()))
        );
        // 带路径：路径可以是整段后缀，但必须落在路径段边界上
        assert_eq!(
            located(&conn, "tools/a.go:Handle").map(|n| n.1),
            Some("internal/tools/a.go".into())
        );
        assert_eq!(
            located(&conn, "internal/core/a.go:Handle").map(|n| n.1),
            Some("internal/core/a.go".into())
        );
        assert_eq!(located(&conn, "ols/a.go:Handle"), None);

        // 文件里没有这个符号、名字大小写不同、名字只是前缀：都查不到
        assert_eq!(located(&conn, "internal/tools/missing.go:Handle"), None);
        assert_eq!(located(&conn, "handle"), None);
        assert_eq!(located(&conn, "handleRe"), None);
        assert_eq!(
            located(&conn, "internal/tools/a.go:handleRequest").map(|n| n.0),
            Some("handleRequest".into())
        );
    }

    // 同名定义只回报同语言族的，不含目标自身，按最近索引排序
    #[test]
    fn same_name_definitions_are_same_family_only() {
        let conn = Connection::open_in_memory().unwrap();
        init_db(&conn).unwrap();
        let go_a = insert_file_indexed_at(&conn, "pkg/a.go", "go", 30);
        let go_b = insert_file_indexed_at(&conn, "pkg/b.go", "go", 20);
        let go_c = insert_file_indexed_at(&conn, "pkg/c.go", "go", 10);
        let ts = insert_file_indexed_at(&conn, "web/x.ts", "ts", 40);
        insert_symbol(&conn, go_a, "Shared");
        insert_symbol(&conn, go_b, "Shared");
        insert_symbol(&conn, go_c, "Shared");
        insert_symbol(&conn, ts, "Shared");

        let target = locate_target(&conn, "pkg/a.go:Shared").unwrap().unwrap();
        let (total, sites) = same_name_definitions(&conn, &target, 5).unwrap();
        assert_eq!(total, 2);
        let paths: Vec<&str> = sites.iter().map(|s| s.file_path.as_str()).collect();
        assert_eq!(paths, ["pkg/b.go", "pkg/c.go"]);

        let (total, sites) = same_name_definitions(&conn, &target, 1).unwrap();
        assert_eq!((total, sites.len()), (2, 1));
    }
}
