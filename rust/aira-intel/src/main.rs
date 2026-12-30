//! `aira-intel` daemon and direct CLI entry point.

use std::path::{Path, PathBuf};
use std::process::{Command, ExitCode};
use std::sync::Arc;
use std::time::Duration;

use intel_proto::{
    codes, resolve_socket_path, DiagnoseParams, DocsOperation, DocsParams, DoctorParams,
    EmbedParams, EmbedScope, ImpactOperation, ImpactParams, IndexParams, InspectOperation,
    InspectParams, MetricsParams, RpcRequest, RpcResponse, ScoutParams, SyncParams, ToolName,
    DEFAULT_BUDGET_TOKENS, DEFAULT_MAX_SLOTS, DEFAULT_VRAM_BUDGET, ENV_AIRA_INTEL_SOCKET,
    MAX_BUDGET_TOKENS, MAX_INSPECT_BATCH,
};
use intel_server::{
    default_fast_workers, exit_code_for_response, EvalParams, IntelServer, LiveBackend,
    ServerConfig, UnixRpcClient, WarmCacheParams, WorktreeScope,
};

const DEFAULT_RPC_TIMEOUT: Duration = Duration::from_secs(30);
const LONG_JOB_RPC_TIMEOUT: Duration = Duration::from_secs(300);

fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let code = run_cli(&args);
    ExitCode::from(u8::try_from(code).unwrap_or(4))
}

fn run_cli(args: &[String]) -> i32 {
    if args.is_empty() {
        print_usage();
        return 2;
    }

    match args[0].as_str() {
        "-V" | "--version" | "version" => {
            println!("aira-intel {}", env!("CARGO_PKG_VERSION"));
            0
        }
        "-h" | "--help" | "help" => {
            print_usage();
            0
        }
        "serve" => cmd_serve(&args[1..]),
        "health" => cmd_health(&args[1..]),
        "ping" => cmd_ping(&args[1..]),
        "index" => cmd_index(&args[1..]),
        "sync" => cmd_sync(&args[1..]),
        "inspect" => cmd_inspect(&args[1..]),
        "docs" => cmd_docs(&args[1..]),
        "impact" => cmd_impact(&args[1..]),
        "diagnose" => cmd_diagnose(&args[1..]),
        "scout" => cmd_scout(&args[1..]),
        "embed" => cmd_embed(&args[1..]),
        "metrics" => cmd_metrics(&args[1..]),
        "doctor" => cmd_doctor(&args[1..]),
        "eval" => cmd_eval(&args[1..]),
        "warm-cache" => cmd_warm_cache(&args[1..]),
        "gpu-cmd" => cmd_gpu_cmd(&args[1..]),
        other => emit_error(
            "cli",
            codes::E_ARGUMENT_INVALID,
            format!("unknown subcommand {other:?}; run `aira-intel --help`"),
        ),
    }
}

fn print_usage() {
    let sock = resolve_socket_path()
        .map(|p| p.display().to_string())
        .unwrap_or_else(|| "<unresolved>".to_string());
    eprintln!(
        "aira-intel {} (default socket: {sock})\n\n\
USAGE:\n\
  aira-intel <SUBCOMMAND> [OPTIONS]\n\n\
SUBCOMMANDS:\n\
  serve       [--socket PATH] [--fast-workers N] [--gpu-slots N]\n\
  health      [--socket PATH]\n\
  ping        [--socket PATH] [--direct]\n\
  index       [--repo PATH] [--scip PATH] [--force] [--socket PATH] [--direct]\n\
  sync        [--repo PATH] [--force] [--socket PATH] [--direct]\n\
  inspect     <TARGET> [--targets A,B,C] [--op explain|refs|tests|symbol|outline|find] [--names A,B] [--kind K,K] [--path P] [--include-slices]\n\
              [--budget N] [--repo PATH] [--socket PATH] [--direct]\n\
  docs        --op section|toc|ledger|search|index_hint|map [--path PATH] [--section SEC]\n\
              [--ids ID1,ID2] [--query Q] [--budget N] [--repo PATH] [--socket PATH] [--direct]\n\
  impact      --op preflight|diff_diagnostics|pr_snapshot|query_structured\n\
              [--targets T1,T2] [--base REF] [--checkers C1,C2] [--path PATH]\n\
              [--selector SEL] [--budget N] [--repo PATH] [--socket PATH] [--direct]\n\
  diagnose    [--log-path PATH] [--job-name NAME] [--include-slices|--no-slices]\n\
              [--budget N] [--repo PATH] [--socket PATH] [--direct]\n\
  scout       <QUESTION> [--scope GLOB] [--max-tokens N] [--repo PATH] [--socket PATH] [--direct]\n\
  embed       [--scope docs|code|all] [--force] [--batch-size N] [--max-chunks N] [--repo PATH] [--socket PATH] [--direct]\n\
  metrics     [--since-hours N | --since 7d|24h] [--socket PATH] [--direct]\n\
  doctor      [--repo PATH] [--socket PATH] [--direct]\n\
  eval        [--repo PATH] [--limit N] [--base REF]\n\
  warm-cache  [--repo PATH] [--scope GLOB] [--force] [--socket PATH]\n\
  gpu-cmd     [--model PATH] [--port PORT] [--vram BUDGET] [--slots N]\n\
              [--ctx-size N] [--threads N]\n\n\
--budget bounds the whole reply in tokens (default {DEFAULT_BUDGET_TOKENS}, maximum {MAX_BUDGET_TOKENS}).\n",
        env!("CARGO_PKG_VERSION")
    );
}

#[derive(Debug, Default)]
struct ParsedArgs {
    positionals: Vec<String>,
    flags: Vec<(String, Option<String>)>,
}

fn parse_args(args: &[String], bool_flags: &[&str]) -> Result<ParsedArgs, String> {
    let mut out = ParsedArgs::default();
    let mut i = 0;
    while i < args.len() {
        let token = &args[i];
        if token == "--" {
            out.positionals.extend(args[i + 1..].iter().cloned());
            break;
        }
        if let Some(rest) = token.strip_prefix("--") {
            if let Some((k, v)) = rest.split_once('=') {
                out.flags.push((k.to_string(), Some(v.to_string())));
            } else if bool_flags.contains(&rest) {
                out.flags.push((rest.to_string(), None));
            } else {
                let next = args
                    .get(i + 1)
                    .ok_or_else(|| format!("flag --{rest} requires a value"))?;
                out.flags.push((rest.to_string(), Some(next.clone())));
                i += 1;
            }
        } else {
            out.positionals.push(token.clone());
        }
        i += 1;
    }
    Ok(out)
}

impl ParsedArgs {
    fn get(&self, key: &str) -> Option<&str> {
        self.flags
            .iter()
            .rev()
            .find(|(k, _)| k == key)
            .and_then(|(_, v)| v.as_deref())
    }

    fn has(&self, key: &str) -> bool {
        self.flags.iter().any(|(k, _)| k == key)
    }

    fn validate_allowed(&self, allowed: &[&str]) -> Result<(), String> {
        for (k, _) in &self.flags {
            if !allowed.contains(&k.as_str()) {
                return Err(format!("unknown option --{k}"));
            }
        }
        Ok(())
    }
}

fn parse_u32_opt(parsed: &ParsedArgs, key: &str) -> Result<Option<u32>, String> {
    match parsed.get(key) {
        Some(raw) => raw
            .parse::<u32>()
            .map(Some)
            .map_err(|_| format!("--{key} must be an unsigned integer (got {raw:?})")),
        None => Ok(None),
    }
}

fn parse_usize_opt(parsed: &ParsedArgs, key: &str) -> Result<Option<usize>, String> {
    match parsed.get(key) {
        Some(raw) => raw
            .parse::<usize>()
            .map(Some)
            .map_err(|_| format!("--{key} must be an unsigned integer (got {raw:?})")),
        None => Ok(None),
    }
}

fn parse_csv_opt(parsed: &ParsedArgs, key: &str) -> Option<Vec<String>> {
    let items: Vec<String> = parsed
        .flags
        .iter()
        .filter(|(k, _)| k == key)
        .filter_map(|(_, v)| v.as_deref())
        .flat_map(|s| s.split(','))
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToOwned::to_owned)
        .collect();
    if items.is_empty() {
        None
    } else {
        Some(items)
    }
}

fn validate_budget(budget: Option<u32>) -> Result<(), String> {
    if let Some(b) = budget {
        if b == 0 || b > MAX_BUDGET_TOKENS {
            return Err(format!(
                "budget must be between 1 and {MAX_BUDGET_TOKENS} (got {b})"
            ));
        }
    }
    Ok(())
}

fn resolve_git_scope(repo_arg: Option<&str>) -> Result<WorktreeScope, (String, String)> {
    let dir = repo_arg
        .map(PathBuf::from)
        .unwrap_or_else(|| std::env::current_dir().unwrap_or_else(|_| PathBuf::from(".")));
    if !dir.exists() {
        return Err((
            codes::E_NOT_PROJECT.to_string(),
            format!("repo path does not exist: {}", dir.display()),
        ));
    }

    let output = Command::new("git")
        .arg("-C")
        .arg(&dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(std::process::Stdio::null())
        .args(["rev-parse", "--git-common-dir", "--show-toplevel"])
        .output()
        .map_err(|e| {
            (
                codes::E_INTEL_INTERNAL.to_string(),
                format!("failed to invoke git: {e}"),
            )
        })?;

    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        return Err((
            codes::E_NOT_PROJECT.to_string(),
            format!(
                "{} is not inside a git worktree: {}",
                dir.display(),
                stderr.trim()
            ),
        ));
    }

    let stdout = String::from_utf8_lossy(&output.stdout);
    let mut lines = stdout.lines();
    let raw_common = lines.next().unwrap_or("").trim();
    let raw_top = lines.next().unwrap_or("").trim();
    if raw_common.is_empty() || raw_top.is_empty() {
        return Err((
            codes::E_NOT_PROJECT.to_string(),
            format!("could not resolve git scope for {}", dir.display()),
        ));
    }

    let common_path = resolve_against(&dir, raw_common);
    let top_path = resolve_against(&dir, raw_top);
    Ok(WorktreeScope::new(
        common_path.display().to_string(),
        top_path.display().to_string(),
    ))
}

fn resolve_against(base: &Path, raw: &str) -> PathBuf {
    let p = Path::new(raw);
    let joined = if p.is_absolute() {
        p.to_path_buf()
    } else {
        base.join(p)
    };
    std::fs::canonicalize(&joined).unwrap_or(joined)
}

fn build_server(socket_override: Option<&str>) -> IntelServer {
    let socket_path = socket_override
        .map(PathBuf::from)
        .or_else(resolve_socket_path)
        .unwrap_or_else(|| PathBuf::from("aira-intel.sock"));
    IntelServer::new(ServerConfig::new(socket_path), Arc::new(LiveBackend::new()))
}

/// Dispatches an RPC request either over the daemon Unix socket or directly in-process.
///
/// Precedence:
/// - `--direct`: always executes in-process.
/// - `--socket PATH` or `$AIRA_INTEL_SOCKET` set: always sends over that socket (fail-closed `U_INTEL_UNAVAILABLE` if unreachable).
/// - Otherwise: uses default socket if it exists on disk, else executes directly in-process.
fn dispatch_cli_request(req: &RpcRequest, socket_flag: Option<&str>, direct: bool) -> RpcResponse {
    dispatch_cli_request_with_timeout(req, socket_flag, direct, DEFAULT_RPC_TIMEOUT)
}

fn dispatch_cli_request_with_timeout(
    req: &RpcRequest,
    socket_flag: Option<&str>,
    direct: bool,
    timeout: Duration,
) -> RpcResponse {
    if direct {
        return build_server(socket_flag).dispatch(req);
    }

    if let Some(sock) = socket_flag {
        return UnixRpcClient::call_or_response(Path::new(sock), req, timeout);
    }

    let env_socket_set = std::env::var(ENV_AIRA_INTEL_SOCKET)
        .map(|v| !v.trim().is_empty())
        .unwrap_or(false);
    if let Some(sock) = resolve_socket_path() {
        if env_socket_set || sock.exists() {
            return UnixRpcClient::call_or_response(&sock, req, timeout);
        }
    }

    build_server(None).dispatch(req)
}

fn emit_response(resp: &RpcResponse) -> i32 {
    println!(
        "{}",
        serde_json::to_string(resp).expect("serialize RpcResponse")
    );
    exit_code_for_response(resp)
}

fn emit_error(request_id: &str, code: &str, message: impl Into<String>) -> i32 {
    let resp = RpcResponse::error(request_id, code, message, None, 0);
    emit_response(&resp)
}

fn cmd_serve(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &[]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-serve", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&["socket", "fast-workers", "gpu-slots"]) {
        return emit_error("cli-serve", codes::E_ARGUMENT_INVALID, e);
    }
    if !parsed.positionals.is_empty() {
        return emit_error(
            "cli-serve",
            codes::E_ARGUMENT_INVALID,
            format!("unexpected positional argument: {}", parsed.positionals[0]),
        );
    }

    let socket_path = match parsed
        .get("socket")
        .map(PathBuf::from)
        .or_else(resolve_socket_path)
    {
        Some(p) => p,
        None => {
            return emit_error(
                "cli-serve",
                codes::E_CONFIG_INVALID,
                "could not resolve socket path; pass --socket PATH or set XDG_RUNTIME_DIR / HOME",
            );
        }
    };

    let fast_workers = match parse_usize_opt(&parsed, "fast-workers") {
        Ok(Some(0)) => {
            return emit_error(
                "cli-serve",
                codes::E_ARGUMENT_INVALID,
                "--fast-workers must be >= 1",
            );
        }
        Ok(v) => v.unwrap_or_else(default_fast_workers),
        Err(e) => return emit_error("cli-serve", codes::E_ARGUMENT_INVALID, e),
    };

    let gpu_slots = match parse_usize_opt(&parsed, "gpu-slots") {
        Ok(Some(0)) => {
            return emit_error(
                "cli-serve",
                codes::E_ARGUMENT_INVALID,
                "--gpu-slots must be >= 1",
            );
        }
        Ok(v) => v.unwrap_or(DEFAULT_MAX_SLOTS),
        Err(e) => return emit_error("cli-serve", codes::E_ARGUMENT_INVALID, e),
    };

    let mut cfg = ServerConfig::new(socket_path);
    cfg.fast_workers = fast_workers;
    cfg.gpu_slots = gpu_slots;

    let server = Arc::new(IntelServer::new(
        cfg,
        Arc::new(LiveBackend::new().with_auto_sync(true)),
    ));
    match server.serve_until_signal() {
        Ok(()) => 0,
        Err(e) => emit_error("cli-serve", codes::E_INTEL_INTERNAL, e.to_string()),
    }
}

fn cmd_health(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &[]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-health", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&["socket"]) {
        return emit_error("cli-health", codes::E_ARGUMENT_INVALID, e);
    }
    let Some(sock) = parsed
        .get("socket")
        .map(PathBuf::from)
        .or_else(resolve_socket_path)
    else {
        return emit_error(
            "cli-health",
            codes::E_CONFIG_INVALID,
            "could not resolve socket path; pass --socket PATH",
        );
    };
    let req = RpcRequest::new(
        "cli-health",
        "",
        "",
        ToolName::Health,
        serde_json::json!({}),
    );
    let resp = UnixRpcClient::call_or_response(&sock, &req, Duration::from_secs(5));
    emit_response(&resp)
}

fn cmd_ping(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["direct"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-ping", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&["socket", "direct"]) {
        return emit_error("cli-ping", codes::E_ARGUMENT_INVALID, e);
    }
    let req = RpcRequest::new("cli-ping", "", "", ToolName::Ping, serde_json::json!({}));
    let resp = dispatch_cli_request(&req, parsed.get("socket"), parsed.has("direct"));
    emit_response(&resp)
}

fn cmd_index(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["force", "direct"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-index", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&["repo", "scip", "force", "socket", "direct"]) {
        return emit_error("cli-index", codes::E_ARGUMENT_INVALID, e);
    }
    let scope = match resolve_git_scope(parsed.get("repo")) {
        Ok(s) => s,
        Err((code, msg)) => return emit_error("cli-index", &code, msg),
    };
    let params = IndexParams {
        force: parsed.has("force"),
        scip_path: parsed.get("scip").map(ToOwned::to_owned),
    };
    let req = RpcRequest::new(
        "cli-index",
        scope.repo_common_dir,
        scope.worktree_dir,
        ToolName::Index,
        serde_json::to_value(params).expect("serialize IndexParams"),
    );
    let resp = dispatch_cli_request_with_timeout(
        &req,
        parsed.get("socket"),
        parsed.has("direct"),
        LONG_JOB_RPC_TIMEOUT,
    );
    emit_response(&resp)
}

fn cmd_sync(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["force", "direct"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-sync", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&["repo", "force", "socket", "direct"]) {
        return emit_error("cli-sync", codes::E_ARGUMENT_INVALID, e);
    }
    let scope = match resolve_git_scope(parsed.get("repo")) {
        Ok(s) => s,
        Err((code, msg)) => return emit_error("cli-sync", &code, msg),
    };
    let params = SyncParams {
        force: parsed.has("force"),
    };
    let req = RpcRequest::new(
        "cli-sync",
        scope.repo_common_dir,
        scope.worktree_dir,
        ToolName::Sync,
        serde_json::to_value(params).expect("serialize SyncParams"),
    );
    let resp = dispatch_cli_request_with_timeout(
        &req,
        parsed.get("socket"),
        parsed.has("direct"),
        LONG_JOB_RPC_TIMEOUT,
    );
    emit_response(&resp)
}

fn cmd_inspect(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["include-slices", "direct"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-inspect", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&[
        "target",
        "targets",
        "op",
        "operation",
        "names",
        "kind",
        "path",
        "include-slices",
        "budget",
        "repo",
        "socket",
        "direct",
    ]) {
        return emit_error("cli-inspect", codes::E_ARGUMENT_INVALID, e);
    }

    let target = parsed
        .get("target")
        .or_else(|| parsed.positionals.first().map(String::as_str))
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToOwned::to_owned);
    let targets = parse_csv_opt(&parsed, "targets").unwrap_or_default();

    if target.is_none() && targets.is_empty() {
        return emit_error(
            "cli-inspect",
            codes::E_ARGUMENT_INVALID,
            "inspect requires a <target> positional argument, --target, or --targets",
        );
    }
    if targets.len() > MAX_INSPECT_BATCH {
        return emit_error(
            "cli-inspect",
            codes::E_ARGUMENT_INVALID,
            format!(
                "--targets accepts at most {MAX_INSPECT_BATCH} targets (got {})",
                targets.len()
            ),
        );
    }

    let operation = match parsed.get("op").or_else(|| parsed.get("operation")) {
        None | Some("explain") => InspectOperation::Explain,
        Some("refs") => InspectOperation::Refs,
        Some("tests") => InspectOperation::Tests,
        Some("symbol") => InspectOperation::Symbol,
        Some("outline") => InspectOperation::Outline,
        Some("find") => InspectOperation::Find,
        Some(other) => {
            return emit_error(
                "cli-inspect",
                codes::E_ARGUMENT_INVALID,
                format!(
                    "unknown inspect operation {other:?} (expected explain|refs|tests|symbol|outline|find)"
                ),
            );
        }
    };

    let kinds = parse_csv_opt(&parsed, "kind").map(serde_json::to_value);
    let kinds = match kinds
        .map(|k| k.and_then(serde_json::from_value))
        .transpose()
    {
        Ok(kinds) => kinds,
        Err(e) => {
            let message = format!("--kind: {e}");
            return emit_error("cli-inspect", codes::E_ARGUMENT_INVALID, message);
        }
    };
    let budget = match parse_u32_opt(&parsed, "budget") {
        Ok(v) => v,
        Err(e) => return emit_error("cli-inspect", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = validate_budget(budget) {
        return emit_error("cli-inspect", codes::E_ARGUMENT_INVALID, e);
    }

    let scope = match resolve_git_scope(parsed.get("repo")) {
        Ok(s) => s,
        Err((code, msg)) => return emit_error("cli-inspect", &code, msg),
    };

    let params = InspectParams {
        target: target.unwrap_or_default(),
        targets,
        operation,
        names: parse_csv_opt(&parsed, "names"),
        kinds,
        path: parsed.get("path").map(ToOwned::to_owned),
        include_slices: if parsed.has("include-slices") {
            Some(true)
        } else {
            None
        },
        budget_tokens: budget,
        scope_dir: None,
        as_text: false,
    };

    let mut req = RpcRequest::new(
        "cli-inspect",
        scope.repo_common_dir,
        scope.worktree_dir,
        ToolName::AiraInspect,
        serde_json::to_value(params).expect("serialize InspectParams"),
    );
    req.budget_tokens = budget;
    let resp = dispatch_cli_request(&req, parsed.get("socket"), parsed.has("direct"));
    emit_response(&resp)
}

fn cmd_docs(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["direct"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-docs", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&[
        "op",
        "operation",
        "path",
        "section",
        "ids",
        "query",
        "budget",
        "repo",
        "socket",
        "direct",
    ]) {
        return emit_error("cli-docs", codes::E_ARGUMENT_INVALID, e);
    }

    let op_str = parsed
        .get("op")
        .or_else(|| parsed.get("operation"))
        .or_else(|| parsed.positionals.first().map(String::as_str));
    let operation = match op_str {
        Some("section") => DocsOperation::Section,
        Some("toc") => DocsOperation::Toc,
        Some("ledger") => DocsOperation::Ledger,
        Some("search") => DocsOperation::Search,
        Some("index_hint") | Some("index-hint") => DocsOperation::IndexHint,
        Some("map") => DocsOperation::Map,
        Some(other) => {
            return emit_error(
                "cli-docs",
                codes::E_ARGUMENT_INVALID,
                format!(
                    "unknown docs operation {other:?} (expected section|toc|ledger|search|index_hint|map)"
                ),
            );
        }
        None => {
            return emit_error(
                "cli-docs",
                codes::E_ARGUMENT_INVALID,
                "docs requires --op section|toc|ledger|search|index_hint|map",
            );
        }
    };

    let path = parsed.get("path").map(ToOwned::to_owned);
    let section = parsed.get("section").map(ToOwned::to_owned);
    let ids = parse_csv_opt(&parsed, "ids");
    let query = parsed.get("query").map(ToOwned::to_owned);

    match operation {
        DocsOperation::Section | DocsOperation::Toc if path.is_none() => {
            return emit_error(
                "cli-docs",
                codes::E_ARGUMENT_INVALID,
                "docs section/toc requires --path",
            );
        }
        DocsOperation::Ledger if ids.is_none() => {
            return emit_error(
                "cli-docs",
                codes::E_ARGUMENT_INVALID,
                "docs ledger requires --ids",
            );
        }
        DocsOperation::Search if query.is_none() => {
            return emit_error(
                "cli-docs",
                codes::E_ARGUMENT_INVALID,
                "docs search requires --query",
            );
        }
        _ => {}
    }

    let budget = match parse_u32_opt(&parsed, "budget") {
        Ok(v) => v,
        Err(e) => return emit_error("cli-docs", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = validate_budget(budget) {
        return emit_error("cli-docs", codes::E_ARGUMENT_INVALID, e);
    }

    let scope = match resolve_git_scope(parsed.get("repo")) {
        Ok(s) => s,
        Err((code, msg)) => return emit_error("cli-docs", &code, msg),
    };

    let params = DocsParams {
        operation,
        path,
        section,
        ids,
        query,
        budget_tokens: budget,
        scope_dir: None,
    };

    let mut req = RpcRequest::new(
        "cli-docs",
        scope.repo_common_dir,
        scope.worktree_dir,
        ToolName::AiraDocs,
        serde_json::to_value(params).expect("serialize DocsParams"),
    );
    req.budget_tokens = budget;
    let resp = dispatch_cli_request(&req, parsed.get("socket"), parsed.has("direct"));
    emit_response(&resp)
}

fn cmd_impact(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["direct"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-impact", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&[
        "op",
        "operation",
        "targets",
        "base",
        "checkers",
        "path",
        "selector",
        "budget",
        "repo",
        "socket",
        "direct",
    ]) {
        return emit_error("cli-impact", codes::E_ARGUMENT_INVALID, e);
    }

    let op_str = parsed
        .get("op")
        .or_else(|| parsed.get("operation"))
        .or_else(|| parsed.positionals.first().map(String::as_str));
    let operation = match op_str {
        Some("preflight") => ImpactOperation::Preflight,
        Some("diff_diagnostics") | Some("diff-diagnostics") => ImpactOperation::DiffDiagnostics,
        Some("pr_snapshot") | Some("pr-snapshot") => ImpactOperation::PrSnapshot,
        Some("query_structured") | Some("query-structured") => ImpactOperation::QueryStructured,
        Some(other) => {
            return emit_error(
                "cli-impact",
                codes::E_ARGUMENT_INVALID,
                format!(
                    "unknown impact operation {other:?} (expected preflight|diff_diagnostics|pr_snapshot|query_structured)"
                ),
            );
        }
        None => {
            return emit_error(
                "cli-impact",
                codes::E_ARGUMENT_INVALID,
                "impact requires --op preflight|diff_diagnostics|pr_snapshot|query_structured",
            );
        }
    };

    let path = parsed.get("path").map(ToOwned::to_owned);
    let selector = parsed.get("selector").map(ToOwned::to_owned);
    if operation == ImpactOperation::QueryStructured && (path.is_none() || selector.is_none()) {
        return emit_error(
            "cli-impact",
            codes::E_ARGUMENT_INVALID,
            "impact query_structured requires --path and --selector",
        );
    }

    let budget = match parse_u32_opt(&parsed, "budget") {
        Ok(v) => v,
        Err(e) => return emit_error("cli-impact", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = validate_budget(budget) {
        return emit_error("cli-impact", codes::E_ARGUMENT_INVALID, e);
    }

    let scope = match resolve_git_scope(parsed.get("repo")) {
        Ok(s) => s,
        Err((code, msg)) => return emit_error("cli-impact", &code, msg),
    };

    let params = ImpactParams {
        operation,
        targets: parse_csv_opt(&parsed, "targets"),
        base: parsed.get("base").map(ToOwned::to_owned),
        checkers: parse_csv_opt(&parsed, "checkers"),
        path,
        selector,
        budget_tokens: budget,
        scope_dir: None,
    };

    let mut req = RpcRequest::new(
        "cli-impact",
        scope.repo_common_dir,
        scope.worktree_dir,
        ToolName::AiraImpact,
        serde_json::to_value(params).expect("serialize ImpactParams"),
    );
    req.budget_tokens = budget;
    let timeout = if operation == ImpactOperation::DiffDiagnostics {
        LONG_JOB_RPC_TIMEOUT
    } else {
        DEFAULT_RPC_TIMEOUT
    };
    let resp = dispatch_cli_request_with_timeout(
        &req,
        parsed.get("socket"),
        parsed.has("direct"),
        timeout,
    );
    emit_response(&resp)
}

fn cmd_diagnose(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["include-slices", "no-slices", "direct"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-diagnose", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&[
        "log-path",
        "job-name",
        "include-slices",
        "no-slices",
        "budget",
        "repo",
        "socket",
        "direct",
    ]) {
        return emit_error("cli-diagnose", codes::E_ARGUMENT_INVALID, e);
    }

    let log_path = parsed
        .get("log-path")
        .or_else(|| parsed.positionals.first().map(String::as_str))
        .map(ToOwned::to_owned);
    let job_name = parsed.get("job-name").map(ToOwned::to_owned);
    if log_path.is_none() && job_name.is_none() {
        return emit_error(
            "cli-diagnose",
            codes::E_ARGUMENT_INVALID,
            "diagnose requires --log-path <PATH> or --job-name <NAME>",
        );
    }

    let include_slices = if parsed.has("no-slices") {
        Some(false)
    } else if parsed.has("include-slices") {
        Some(true)
    } else {
        None
    };

    let budget = match parse_u32_opt(&parsed, "budget") {
        Ok(v) => v,
        Err(e) => return emit_error("cli-diagnose", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = validate_budget(budget) {
        return emit_error("cli-diagnose", codes::E_ARGUMENT_INVALID, e);
    }

    let scope = match resolve_git_scope(parsed.get("repo")) {
        Ok(s) => s,
        Err((code, msg)) => return emit_error("cli-diagnose", &code, msg),
    };

    let params = DiagnoseParams {
        log_path,
        job_name,
        include_slices,
        budget_tokens: budget,
        scope_dir: None,
        ..Default::default()
    };

    let mut req = RpcRequest::new(
        "cli-diagnose",
        scope.repo_common_dir,
        scope.worktree_dir,
        ToolName::AiraDiagnose,
        serde_json::to_value(params).expect("serialize DiagnoseParams"),
    );
    req.budget_tokens = budget;
    let resp = dispatch_cli_request(&req, parsed.get("socket"), parsed.has("direct"));
    emit_response(&resp)
}

fn cmd_scout(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["direct"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-scout", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&[
        "question",
        "scope",
        "max-tokens",
        "budget",
        "repo",
        "socket",
        "direct",
    ]) {
        return emit_error("cli-scout", codes::E_ARGUMENT_INVALID, e);
    }

    let question = parsed.get("question").map(ToOwned::to_owned).or_else(|| {
        if parsed.positionals.is_empty() {
            None
        } else {
            Some(parsed.positionals.join(" "))
        }
    });
    let Some(question) = question.filter(|q| !q.trim().is_empty()) else {
        return emit_error(
            "cli-scout",
            codes::E_ARGUMENT_INVALID,
            "scout requires a non-empty <question> or --question",
        );
    };

    let max_tokens = match parse_u32_opt(&parsed, "max-tokens") {
        Ok(v) => v,
        Err(e) => return emit_error("cli-scout", codes::E_ARGUMENT_INVALID, e),
    };
    let budget = match parse_u32_opt(&parsed, "budget") {
        Ok(v) => v,
        Err(e) => return emit_error("cli-scout", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = validate_budget(max_tokens.or(budget)) {
        return emit_error("cli-scout", codes::E_ARGUMENT_INVALID, e);
    }

    let scope = match resolve_git_scope(parsed.get("repo")) {
        Ok(s) => s,
        Err((code, msg)) => return emit_error("cli-scout", &code, msg),
    };

    let params = ScoutParams {
        question,
        scope: parsed.get("scope").map(ToOwned::to_owned),
        max_tokens,
        scope_dir: None,
    };

    let mut req = RpcRequest::new(
        "cli-scout",
        scope.repo_common_dir,
        scope.worktree_dir,
        ToolName::AiraScout,
        serde_json::to_value(params).expect("serialize ScoutParams"),
    );
    req.budget_tokens = budget;
    let resp = dispatch_cli_request(&req, parsed.get("socket"), parsed.has("direct"));
    emit_response(&resp)
}

fn cmd_embed(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["force", "direct"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-embed", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&[
        "scope",
        "force",
        "batch-size",
        "max-chunks",
        "repo",
        "socket",
        "direct",
    ]) {
        return emit_error("cli-embed", codes::E_ARGUMENT_INVALID, e);
    }

    let embed_scope = match parsed.get("scope") {
        None | Some("docs") => EmbedScope::Docs,
        Some("code") => EmbedScope::Code,
        Some("all") => EmbedScope::All,
        Some(other) => {
            return emit_error(
                "cli-embed",
                codes::E_ARGUMENT_INVALID,
                format!("unknown embed scope {other:?} (expected docs|code|all)"),
            );
        }
    };

    let batch_size = match parse_usize_opt(&parsed, "batch-size") {
        Ok(Some(0)) => {
            return emit_error(
                "cli-embed",
                codes::E_ARGUMENT_INVALID,
                "--batch-size must be >= 1",
            );
        }
        Ok(v) => v,
        Err(e) => return emit_error("cli-embed", codes::E_ARGUMENT_INVALID, e),
    };

    let max_chunks = match parse_usize_opt(&parsed, "max-chunks") {
        Ok(Some(0)) => {
            return emit_error(
                "cli-embed",
                codes::E_ARGUMENT_INVALID,
                "--max-chunks must be >= 1",
            );
        }
        Ok(v) => v,
        Err(e) => return emit_error("cli-embed", codes::E_ARGUMENT_INVALID, e),
    };

    let scope = match resolve_git_scope(parsed.get("repo")) {
        Ok(s) => s,
        Err((code, msg)) => return emit_error("cli-embed", &code, msg),
    };

    let params = EmbedParams {
        scope: embed_scope,
        force: parsed.has("force"),
        batch_size,
        max_chunks,
    };

    let req = RpcRequest::new(
        "cli-embed",
        scope.repo_common_dir,
        scope.worktree_dir,
        ToolName::Embed,
        serde_json::to_value(params).expect("serialize EmbedParams"),
    );
    let resp = dispatch_cli_request_with_timeout(
        &req,
        parsed.get("socket"),
        parsed.has("direct"),
        LONG_JOB_RPC_TIMEOUT,
    );
    emit_response(&resp)
}

fn parse_since_hours(raw: &str) -> Result<u64, String> {
    let trimmed = raw.trim();
    if let Some(days) = trimmed.strip_suffix('d') {
        let n = days
            .parse::<u64>()
            .map_err(|_| format!("invalid --since duration {raw:?}"))?;
        return Ok(n.saturating_mul(24));
    }
    if let Some(hours) = trimmed.strip_suffix('h') {
        return hours
            .parse::<u64>()
            .map_err(|_| format!("invalid --since duration {raw:?}"));
    }
    trimmed
        .parse::<u64>()
        .map_err(|_| format!("invalid --since / --since-hours value {raw:?}"))
}

fn cmd_metrics(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["direct"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-metrics", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&["since-hours", "since", "socket", "direct"]) {
        return emit_error("cli-metrics", codes::E_ARGUMENT_INVALID, e);
    }

    let since_hours = if let Some(raw) = parsed.get("since-hours") {
        match raw.parse::<u64>() {
            Ok(h) => Some(h),
            Err(_) => {
                return emit_error(
                    "cli-metrics",
                    codes::E_ARGUMENT_INVALID,
                    format!("--since-hours must be an unsigned integer (got {raw:?})"),
                );
            }
        }
    } else if let Some(raw) = parsed.get("since") {
        match parse_since_hours(raw) {
            Ok(h) => Some(h),
            Err(e) => return emit_error("cli-metrics", codes::E_ARGUMENT_INVALID, e),
        }
    } else {
        None
    };

    let params = MetricsParams { since_hours };
    let req = RpcRequest::new(
        "cli-metrics",
        "",
        "",
        ToolName::Metrics,
        serde_json::to_value(params).expect("serialize MetricsParams"),
    );
    let resp = dispatch_cli_request(&req, parsed.get("socket"), parsed.has("direct"));
    emit_response(&resp)
}

fn cmd_doctor(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["direct"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-doctor", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&["repo", "socket", "direct"]) {
        return emit_error("cli-doctor", codes::E_ARGUMENT_INVALID, e);
    }

    let (common_dir, worktree_dir) = if let Some(repo) = parsed.get("repo") {
        match resolve_git_scope(Some(repo)) {
            Ok(s) => (s.repo_common_dir, s.worktree_dir),
            Err((code, msg)) => return emit_error("cli-doctor", &code, msg),
        }
    } else {
        match resolve_git_scope(None) {
            Ok(s) => (s.repo_common_dir, s.worktree_dir),
            Err(_) => (String::new(), String::new()),
        }
    };

    let req = RpcRequest::new(
        "cli-doctor",
        common_dir,
        worktree_dir,
        ToolName::Doctor,
        serde_json::to_value(DoctorParams::default()).expect("serialize DoctorParams"),
    );
    let resp = dispatch_cli_request(&req, parsed.get("socket"), parsed.has("direct"));
    emit_response(&resp)
}

fn cmd_eval(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &[]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-eval", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&["repo", "limit", "prs", "base"]) {
        return emit_error("cli-eval", codes::E_ARGUMENT_INVALID, e);
    }
    let limit = match parse_usize_opt(&parsed, "limit") {
        Ok(Some(v)) => Some(v),
        Ok(None) => match parse_usize_opt(&parsed, "prs") {
            Ok(v) => v,
            Err(e) => return emit_error("cli-eval", codes::E_ARGUMENT_INVALID, e),
        },
        Err(e) => return emit_error("cli-eval", codes::E_ARGUMENT_INVALID, e),
    };
    let scope = match resolve_git_scope(parsed.get("repo")) {
        Ok(s) => s,
        Err((code, msg)) => return emit_error("cli-eval", &code, msg),
    };
    let params = EvalParams {
        limit,
        base_ref: parsed.get("base").map(ToOwned::to_owned),
    };
    let resp = build_server(None).run_eval(&scope, &params);
    emit_response(&resp)
}

fn cmd_warm_cache(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &["force"]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-warm-cache", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) = parsed.validate_allowed(&["repo", "scope", "force", "socket"]) {
        return emit_error("cli-warm-cache", codes::E_ARGUMENT_INVALID, e);
    }
    if let Some(sock) = parsed.get("socket") {
        let ping = RpcRequest::new(
            "cli-warm-cache-health",
            "",
            "",
            ToolName::Health,
            serde_json::json!({}),
        );
        let resp = UnixRpcClient::call_or_response(Path::new(sock), &ping, Duration::from_secs(5));
        if !resp.ok {
            return emit_response(&resp);
        }
    }
    let scope = match resolve_git_scope(parsed.get("repo")) {
        Ok(s) => s,
        Err((code, msg)) => return emit_error("cli-warm-cache", &code, msg),
    };
    let params = WarmCacheParams {
        scope: parsed.get("scope").map(ToOwned::to_owned),
        force: parsed.has("force"),
    };
    let resp = build_server(parsed.get("socket")).run_warm_cache(&scope, &params);
    emit_response(&resp)
}

const DEFAULT_GPU_MODEL_PATH: &str = "~/models/qwen2.5-coder-7b-instruct-q4_k_m.gguf";
const DEFAULT_GPU_PORT: u16 = 18421;
const DEFAULT_GPU_CTX_SIZE: u32 = 12288;
const DEFAULT_GPU_THREADS: usize = 4;

fn format_gpu_cmd(
    model: &str,
    port: u16,
    vram: &str,
    slots: usize,
    ctx_size: u32,
    threads: usize,
) -> String {
    format!(
        "aira confine --service --name aira-intel-llm --vram {vram} -- nice -n 10 llama-server --model {model} --host 127.0.0.1 --port {port} -ngl 99 --ctx-size {ctx_size} --parallel {slots} -b 512 -ub 256 --poll 0 -t {threads} --flash-attn"
    )
}

fn cmd_gpu_cmd(args: &[String]) -> i32 {
    let parsed = match parse_args(args, &[]) {
        Ok(p) => p,
        Err(e) => return emit_error("cli-gpu-cmd", codes::E_ARGUMENT_INVALID, e),
    };
    if let Err(e) =
        parsed.validate_allowed(&["model", "port", "vram", "slots", "ctx-size", "threads"])
    {
        return emit_error("cli-gpu-cmd", codes::E_ARGUMENT_INVALID, e);
    }
    if !parsed.positionals.is_empty() {
        return emit_error(
            "cli-gpu-cmd",
            codes::E_ARGUMENT_INVALID,
            format!("unexpected positional argument: {}", parsed.positionals[0]),
        );
    }

    let model = parsed
        .get("model")
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .unwrap_or(DEFAULT_GPU_MODEL_PATH);
    let vram = parsed
        .get("vram")
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .unwrap_or(DEFAULT_VRAM_BUDGET);

    let port = match parsed.get("port") {
        Some(raw) => match raw.parse::<u16>() {
            Ok(p) if p > 0 => p,
            _ => {
                return emit_error(
                    "cli-gpu-cmd",
                    codes::E_ARGUMENT_INVALID,
                    format!("--port must be between 1 and 65535 (got {raw:?})"),
                );
            }
        },
        None => DEFAULT_GPU_PORT,
    };

    let slots = match parse_usize_opt(&parsed, "slots") {
        Ok(Some(0)) => {
            return emit_error(
                "cli-gpu-cmd",
                codes::E_ARGUMENT_INVALID,
                "--slots must be >= 1",
            );
        }
        Ok(v) => v.unwrap_or(DEFAULT_MAX_SLOTS),
        Err(e) => return emit_error("cli-gpu-cmd", codes::E_ARGUMENT_INVALID, e),
    };

    let ctx_size = match parse_u32_opt(&parsed, "ctx-size") {
        Ok(Some(0)) => {
            return emit_error(
                "cli-gpu-cmd",
                codes::E_ARGUMENT_INVALID,
                "--ctx-size must be >= 1",
            );
        }
        Ok(v) => v.unwrap_or(DEFAULT_GPU_CTX_SIZE),
        Err(e) => return emit_error("cli-gpu-cmd", codes::E_ARGUMENT_INVALID, e),
    };

    let threads = match parse_usize_opt(&parsed, "threads") {
        Ok(Some(0)) => {
            return emit_error(
                "cli-gpu-cmd",
                codes::E_ARGUMENT_INVALID,
                "--threads must be >= 1",
            );
        }
        Ok(v) => v.unwrap_or(DEFAULT_GPU_THREADS),
        Err(e) => return emit_error("cli-gpu-cmd", codes::E_ARGUMENT_INVALID, e),
    };

    println!(
        "{}",
        format_gpu_cmd(model, port, vram, slots, ctx_size, threads)
    );
    0
}

#[cfg(test)]
mod tests {
    use super::*;
    use intel_server::WorkspaceBackend;

    #[test]
    fn cli_argument_validation_returns_exit_code_2() {
        assert_eq!(run_cli(&[]), 2);
        assert_eq!(run_cli(&["unknown-cmd".to_string()]), 2);
        assert_eq!(run_cli(&["inspect".to_string()]), 2);
        assert_eq!(
            run_cli(&[
                "inspect".to_string(),
                "foo.py".to_string(),
                "--op".to_string(),
                "bogus".to_string()
            ]),
            2
        );
        assert_eq!(run_cli(&["docs".to_string()]), 2);
        assert_eq!(
            run_cli(&["docs".to_string(), "--op".to_string(), "toc".to_string()]),
            2
        );
        assert_eq!(run_cli(&["impact".to_string()]), 2);
        assert_eq!(
            run_cli(&[
                "impact".to_string(),
                "--op".to_string(),
                "query_structured".to_string()
            ]),
            2
        );
        assert_eq!(run_cli(&["diagnose".to_string()]), 2);
        assert_eq!(run_cli(&["scout".to_string()]), 2);
        assert_eq!(
            run_cli(&[
                "embed".to_string(),
                "--scope".to_string(),
                "invalid".to_string()
            ]),
            2
        );
        assert_eq!(
            run_cli(&[
                "embed".to_string(),
                "--batch-size".to_string(),
                "0".to_string()
            ]),
            2
        );
        assert_eq!(
            run_cli(&[
                "embed".to_string(),
                "--max-chunks".to_string(),
                "0".to_string()
            ]),
            2
        );
        assert_eq!(
            run_cli(&[
                "metrics".to_string(),
                "--since-hours".to_string(),
                "abc".to_string()
            ]),
            2
        );
        assert_eq!(
            run_cli(&[
                "metrics".to_string(),
                "--since".to_string(),
                "bogus".to_string()
            ]),
            2
        );
        assert_eq!(parse_since_hours("7d").unwrap(), 168);
        assert_eq!(parse_since_hours("24h").unwrap(), 24);
        assert_eq!(parse_since_hours("48").unwrap(), 48);
    }

    #[test]
    fn cli_ping_direct_and_version_exit_0() {
        assert_eq!(run_cli(&["--version".to_string()]), 0);
        assert_eq!(run_cli(&["ping".to_string(), "--direct".to_string()]), 0);
        assert_eq!(run_cli(&["gpu-cmd".to_string()]), 0);
        assert_eq!(
            run_cli(&["gpu-cmd".to_string(), "--port".to_string(), "0".to_string()]),
            2
        );
    }

    #[test]
    fn gpu_cmd_emits_wsl2_stutter_free_defaults() {
        let cmd = format_gpu_cmd(
            DEFAULT_GPU_MODEL_PATH,
            DEFAULT_GPU_PORT,
            DEFAULT_VRAM_BUDGET,
            DEFAULT_MAX_SLOTS,
            DEFAULT_GPU_CTX_SIZE,
            DEFAULT_GPU_THREADS,
        );
        for required in [
            "aira confine --service --name aira-intel-llm --vram 9G",
            "nice -n 10 llama-server",
            "--model ~/models/",
            "--host 127.0.0.1 --port 18421",
            "-ngl 99",
            "--ctx-size 12288",
            "--parallel 2",
            "-b 512 -ub 256",
            "--poll 0",
            "-t 4",
            "--flash-attn",
        ] {
            assert!(cmd.contains(required), "missing {required:?} in {cmd}");
        }
    }

    #[test]
    fn cli_health_missing_socket_exits_3_unevaluated() {
        let missing = std::env::var_os("HOME")
            .map(PathBuf::from)
            .unwrap_or_else(|| PathBuf::from("."))
            .join("tmp")
            .join(format!("ai-nonexistent-{}.sock", std::process::id()));
        let code = run_cli(&[
            "health".to_string(),
            "--socket".to_string(),
            missing.display().to_string(),
        ]);
        assert_eq!(code, 3);
    }

    #[test]
    fn cli_subcommands_round_trip_against_live_socket_and_non_git_repo() {
        let leaf = format!("ai-cli-rt-{}", std::process::id());
        let dir = std::env::var_os("HOME")
            .map(PathBuf::from)
            .map(|h| h.join("tmp").join(&leaf))
            .filter(|p| std::fs::create_dir_all(p).is_ok())
            .unwrap_or_else(|| {
                let p = std::env::temp_dir().join(&leaf);
                std::fs::create_dir_all(&p).expect("create temp test dir");
                p
            });
        let sock = dir.join("intel.sock");
        let sock_str = sock.display().to_string();

        let mut srv_cfg = ServerConfig::new(&sock);
        srv_cfg.metrics_path = Some(dir.join("intel-metrics.jsonl"));
        srv_cfg.installs_path = Some(dir.join("installs.json"));
        let server = Arc::new(IntelServer::new(
            srv_cfg,
            Arc::new(WorkspaceBackend::with_stubs()),
        ));
        let handle = server.spawn().expect("spawn live server");

        assert_eq!(
            run_cli(&[
                "health".to_string(),
                "--socket".to_string(),
                sock_str.clone()
            ]),
            0
        );
        assert_eq!(
            run_cli(&["ping".to_string(), "--socket".to_string(), sock_str.clone()]),
            0
        );

        // Stub backend returns honest `unevaluated` (exit 3) for all repo tools.
        assert_eq!(
            run_cli(&[
                "index".to_string(),
                "--force".to_string(),
                "--socket".to_string(),
                sock_str.clone(),
            ]),
            3
        );
        assert_eq!(
            run_cli(&["sync".to_string(), "--socket".to_string(), sock_str.clone(),]),
            3
        );
        assert_eq!(
            run_cli(&[
                "inspect".to_string(),
                "src/main.rs".to_string(),
                "--op".to_string(),
                "outline".to_string(),
                "--socket".to_string(),
                sock_str.clone(),
            ]),
            3
        );
        assert_eq!(
            run_cli(&[
                "docs".to_string(),
                "--op".to_string(),
                "toc".to_string(),
                "--path".to_string(),
                "README.md".to_string(),
                "--socket".to_string(),
                sock_str.clone(),
            ]),
            3
        );
        assert_eq!(
            run_cli(&[
                "impact".to_string(),
                "--op".to_string(),
                "preflight".to_string(),
                "--socket".to_string(),
                sock_str.clone(),
            ]),
            3
        );
        assert_eq!(
            run_cli(&[
                "diagnose".to_string(),
                "--log-path".to_string(),
                "output.txt".to_string(),
                "--socket".to_string(),
                sock_str.clone(),
            ]),
            3
        );
        assert_eq!(
            run_cli(&[
                "scout".to_string(),
                "where is socket binding implemented?".to_string(),
                "--socket".to_string(),
                sock_str.clone(),
            ]),
            3
        );
        assert_eq!(
            run_cli(&[
                "inspect".to_string(),
                "--targets".to_string(),
                "src/main.rs,Cargo.toml".to_string(),
                "--socket".to_string(),
                sock_str.clone(),
            ]),
            3
        );
        assert_eq!(
            run_cli(&[
                "docs".to_string(),
                "--op".to_string(),
                "map".to_string(),
                "--socket".to_string(),
                sock_str.clone(),
            ]),
            3
        );
        assert_eq!(
            run_cli(&[
                "embed".to_string(),
                "--scope".to_string(),
                "docs".to_string(),
                "--batch-size".to_string(),
                "16".to_string(),
                "--socket".to_string(),
                sock_str.clone(),
            ]),
            3
        );
        assert_eq!(
            run_cli(&[
                "metrics".to_string(),
                "--since".to_string(),
                "7d".to_string(),
                "--socket".to_string(),
                sock_str.clone(),
            ]),
            0
        );
        assert_eq!(
            run_cli(&[
                "doctor".to_string(),
                "--socket".to_string(),
                sock_str.clone(),
            ]),
            0
        );
        // Non-existent repo path must exit 2 (`E_NOT_PROJECT`) for eval, warm-cache, and inspect.
        assert_eq!(
            run_cli(&[
                "eval".to_string(),
                "--limit".to_string(),
                "5".to_string(),
                "--repo".to_string(),
                "/nonexistent-aira-intel-repo-path".to_string(),
            ]),
            2
        );
        assert_eq!(
            run_cli(&[
                "warm-cache".to_string(),
                "--scope".to_string(),
                "src/**".to_string(),
                "--repo".to_string(),
                "/nonexistent-aira-intel-repo-path".to_string(),
            ]),
            2
        );
        assert_eq!(
            run_cli(&[
                "inspect".to_string(),
                "foo.py".to_string(),
                "--repo".to_string(),
                "/nonexistent-aira-intel-repo-path".to_string(),
                "--socket".to_string(),
                sock_str,
            ]),
            2
        );

        handle.shutdown().expect("shutdown server");
        let _ = std::fs::remove_dir_all(&dir);
    }
}
