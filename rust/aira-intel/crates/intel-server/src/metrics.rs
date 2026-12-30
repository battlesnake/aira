//! Lightweight local RPC usage telemetry (`intel-metrics.jsonl`) and
//! `ToolName::Metrics` aggregator.

use std::collections::BTreeMap;
use std::env;
use std::fs::{self, OpenOptions};
use std::io::{BufRead, BufReader, Write};
use std::path::{Path, PathBuf};
use std::sync::Mutex;
use std::time::{SystemTime, UNIX_EPOCH};

use intel_proto::{
    estimate_tokens, redact_secrets, AiraConfigSubset, MetricsResult, MetricsToolSummary,
    ResponseStatus, RpcRequest, RpcResponse, ToolName,
};
use serde_json::{json, Value};

/// Environment variable overriding the local metrics JSONL file path (primarily for tests).
pub const ENV_AIRA_INTEL_METRICS_PATH: &str = "AIRA_INTEL_METRICS_PATH";

/// Environment variable disabling local telemetry writes when set to `1`/`true`/`yes`/`on`.
pub const ENV_AIRA_INTEL_METRICS_DISABLE: &str = "AIRA_INTEL_METRICS_DISABLE";

/// Maximum file size (10 MiB) before `intel-metrics.jsonl` auto-rotates to `.1`.
pub const MAX_METRICS_FILE_BYTES: u64 = 10 * 1024 * 1024;

/// Longest `target` in a metrics line.
const MAX_LOGGED_TARGET_CHARS: usize = 200;

/// Default lookback window for `ToolName::Metrics` (7 days).
pub const DEFAULT_METRICS_SINCE_HOURS: u64 = 168;

/// Process-local lock serializing rotation and line appends to prevent torn lines.
static METRICS_WRITE_LOCK: Mutex<()> = Mutex::new(());

/// One compact JSONL telemetry entry emitted per handled RPC.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MetricsRecord {
    pub ts_epoch_s: u64,
    pub repo_slug: String,
    pub tool: String,
    pub op: Option<String>,
    pub status: String,
    pub elapsed_ms: u64,
    /// What the call asked about: a path, a symbol or an entry ID.
    pub target: Option<String>,
    /// The part of `elapsed_ms` before a worker started on the call.
    pub queue_ms: Option<u64>,
    pub overlay_files: usize,
    pub budget_tokens_used: u32,
    pub truncated: bool,
    pub gpu_used: bool,
}

impl MetricsRecord {
    pub fn to_json_line(&self) -> Result<String, serde_json::Error> {
        let mut obj = serde_json::Map::with_capacity(10);
        obj.insert("ts_epoch_s".to_string(), json!(self.ts_epoch_s));
        obj.insert("repo_slug".to_string(), json!(self.repo_slug));
        obj.insert("tool".to_string(), json!(self.tool));
        if let Some(ref op) = self.op {
            obj.insert("op".to_string(), json!(op));
        }
        obj.insert("status".to_string(), json!(self.status));
        obj.insert("elapsed_ms".to_string(), json!(self.elapsed_ms));
        if let Some(ref target) = self.target {
            obj.insert("target".to_string(), json!(target));
        }
        if let Some(queue_ms) = self.queue_ms {
            let service_ms = self.elapsed_ms.saturating_sub(queue_ms);
            obj.insert("queue_ms".to_string(), json!(queue_ms));
            obj.insert("service_ms".to_string(), json!(service_ms));
        }
        obj.insert("overlay_files".to_string(), json!(self.overlay_files));
        obj.insert(
            "budget_tokens_used".to_string(),
            json!(self.budget_tokens_used),
        );
        obj.insert("truncated".to_string(), json!(self.truncated));
        obj.insert("gpu_used".to_string(), json!(self.gpu_used));
        serde_json::to_string(&Value::Object(obj))
    }

    pub fn from_json_line(line: &str) -> Option<Self> {
        let val: Value = serde_json::from_str(line).ok()?;
        let obj = val.as_object()?;
        Some(Self {
            ts_epoch_s: obj.get("ts_epoch_s")?.as_u64()?,
            repo_slug: obj
                .get("repo_slug")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string(),
            tool: obj.get("tool")?.as_str()?.to_string(),
            op: obj.get("op").and_then(Value::as_str).map(ToOwned::to_owned),
            status: obj.get("status")?.as_str()?.to_string(),
            elapsed_ms: obj.get("elapsed_ms").and_then(Value::as_u64).unwrap_or(0),
            target: obj
                .get("target")
                .and_then(Value::as_str)
                .map(ToOwned::to_owned),
            queue_ms: obj.get("queue_ms").and_then(Value::as_u64),
            overlay_files: obj
                .get("overlay_files")
                .and_then(Value::as_u64)
                .and_then(|v| usize::try_from(v).ok())
                .unwrap_or(0),
            budget_tokens_used: obj
                .get("budget_tokens_used")
                .and_then(Value::as_u64)
                .and_then(|v| u32::try_from(v).ok())
                .unwrap_or(0),
            truncated: obj
                .get("truncated")
                .and_then(Value::as_bool)
                .unwrap_or(false),
            gpu_used: obj
                .get("gpu_used")
                .and_then(Value::as_bool)
                .unwrap_or(false),
        })
    }
}

/// Returns `true` when `AIRA_INTEL_METRICS_DISABLE` requests telemetry suppression.
pub fn is_metrics_disabled_for_env(disable_val: Option<&str>) -> bool {
    matches!(
        disable_val.map(str::trim),
        Some("1" | "true" | "TRUE" | "yes" | "YES" | "on" | "ON")
    )
}

/// Returns `true` when `AIRA_INTEL_METRICS_DISABLE` is active in the current process environment.
pub fn is_metrics_disabled() -> bool {
    is_metrics_disabled_for_env(env::var(ENV_AIRA_INTEL_METRICS_DISABLE).ok().as_deref())
}

/// Returns `true` when running inside a `rustc --test` unit, integration, or bin-test harness.
///
/// Cargo places every `rustc --test` executable under `target/<profile>/deps/<name>-<hash>`,
/// whereas real `aira-intel` builds live directly in `target/<profile>/aira-intel` or `$BINDIR`.
/// Checking both `cfg!(test)` and the `deps` harness directory ensures integration tests in
/// `tests/*.rs` and bin tests in `src/main.rs` never pollute the user's real `$XDG_STATE_HOME`.
pub fn is_test_harness_binary() -> bool {
    if cfg!(test) {
        return true;
    }
    env::current_exe()
        .ok()
        .and_then(|exe| {
            exe.parent()
                .and_then(|p| p.file_name())
                .and_then(|s| s.to_str())
                .map(|dir| dir == "deps")
        })
        .unwrap_or(false)
}

/// Resolves the metrics JSONL path:
/// - Returns `None` whenever `AIRA_INTEL_METRICS_DISABLE=1` is set.
/// - Returns `Some($AIRA_INTEL_METRICS_PATH)` when explicitly provided.
/// - Returns `None` under `#[cfg(test)]` or `cargo test` harness binaries so tests never touch
///   the user's real `$XDG_STATE_HOME/aira/intel-metrics.jsonl`.
/// - Otherwise resolves `$XDG_STATE_HOME/aira/intel-metrics.jsonl` or
///   `$HOME/.local/state/aira/intel-metrics.jsonl`.
pub fn resolve_metrics_path() -> Option<PathBuf> {
    resolve_metrics_path_with_gate(
        env::var(ENV_AIRA_INTEL_METRICS_PATH).ok().as_deref(),
        env::var(ENV_AIRA_INTEL_METRICS_DISABLE).ok().as_deref(),
        is_test_harness_binary(),
        env::var("XDG_STATE_HOME").ok().as_deref(),
        env::var("HOME").ok().as_deref(),
    )
}

/// Gate-aware pure precedence helper for [`resolve_metrics_path`].
pub fn resolve_metrics_path_with_gate(
    explicit: Option<&str>,
    disable_env: Option<&str>,
    in_test_harness: bool,
    xdg_state_home: Option<&str>,
    home: Option<&str>,
) -> Option<PathBuf> {
    if is_metrics_disabled_for_env(disable_env) {
        return None;
    }
    if let Some(val) = explicit.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(PathBuf::from(val));
    }
    if in_test_harness {
        return None;
    }
    resolve_metrics_path_from(None, xdg_state_home, home)
}

/// Pure precedence helper for [`resolve_metrics_path`] (testable without mutating env).
pub fn resolve_metrics_path_from(
    explicit: Option<&str>,
    xdg_state_home: Option<&str>,
    home: Option<&str>,
) -> Option<PathBuf> {
    if let Some(val) = explicit.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(PathBuf::from(val));
    }
    if let Some(val) = xdg_state_home.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(PathBuf::from(val).join("aira").join("intel-metrics.jsonl"));
    }
    if let Some(val) = home.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(
            PathBuf::from(val)
                .join(".local")
                .join("state")
                .join("aira")
                .join("intel-metrics.jsonl"),
        );
    }
    None
}

/// Builds a [`MetricsRecord`] from a handled RPC request/response pair.
pub fn build_metrics_record(req: &RpcRequest, resp: &RpcResponse) -> MetricsRecord {
    let ts_epoch_s = current_epoch_secs();
    let repo_slug = resolve_repo_slug(&req.worktree_dir, &req.repo_common_dir);
    let op = extract_op(req);
    let status = response_status_str(resp.status).to_string();
    let budget_tokens_used = extract_tokens_used(resp);
    let gpu_used = detect_gpu_used(req, resp);

    MetricsRecord {
        ts_epoch_s,
        repo_slug,
        tool: req.tool.as_str().to_string(),
        op,
        status,
        elapsed_ms: resp.elapsed_ms,
        target: extract_target(req),
        queue_ms: resp.queue_ms,
        overlay_files: resp.index_state.as_ref().map_or(0, |s| s.overlay_files),
        budget_tokens_used,
        truncated: resp.truncated,
        gpu_used,
    }
}

/// Appends one compact JSON line to `path`, auto-rotating `path` -> `path.1` when
/// its size exceeds [`MAX_METRICS_FILE_BYTES`]. Never returns an error or fails an RPC.
pub fn append_metrics_record(path: &Path, record: &MetricsRecord) {
    append_metrics_record_with_max_bytes(path, record, MAX_METRICS_FILE_BYTES);
}

/// Testable variant of [`append_metrics_record`] with configurable rotation threshold.
pub fn append_metrics_record_with_max_bytes(path: &Path, record: &MetricsRecord, max_bytes: u64) {
    let Ok(line) = record.to_json_line() else {
        return;
    };
    let _guard = match METRICS_WRITE_LOCK.lock() {
        Ok(g) => g,
        Err(poisoned) => poisoned.into_inner(),
    };
    if let Some(parent) = path.parent().filter(|p| !p.as_os_str().is_empty()) {
        if fs::create_dir_all(parent).is_err() {
            return;
        }
    }
    if let Ok(meta) = fs::metadata(path) {
        if meta.len() >= max_bytes {
            let rotated = rotated_metrics_path(path);
            let _ = fs::rename(path, rotated);
        }
    }
    let Ok(mut file) = OpenOptions::new().create(true).append(true).open(path) else {
        return;
    };
    let _ = writeln!(file, "{line}");
}

/// Returns the `.1` rotation path for a metrics JSONL file.
pub fn rotated_metrics_path(path: &Path) -> PathBuf {
    let mut os = path.as_os_str().to_os_string();
    os.push(".1");
    PathBuf::from(os)
}

/// Reads `path`, filters entries within `since_hours` (default `168` = 7d), and
/// aggregates per-tool counts, latency percentiles (`p50_ms`, `p95_ms`), and
/// `mean_tokens`.
pub fn summarize_metrics(
    path: &Path,
    since_hours: Option<u64>,
    now_epoch_s: Option<u64>,
) -> MetricsResult {
    let hours = since_hours.unwrap_or(DEFAULT_METRICS_SINCE_HOURS);
    let now = now_epoch_s.unwrap_or_else(current_epoch_secs);
    let cutoff = now.saturating_sub(hours.saturating_mul(3600));
    let log_path = path.display().to_string();

    let Ok(file) = fs::File::open(path) else {
        return MetricsResult {
            since_hours: hours,
            total_calls: 0,
            by_tool: Vec::new(),
            log_path,
        };
    };

    let reader = BufReader::new(file);
    let mut grouped: BTreeMap<String, Vec<MetricsRecord>> = BTreeMap::new();
    let mut total_calls: u64 = 0;

    for line in reader.lines().map_while(Result::ok) {
        let trimmed = line.trim();
        if trimmed.is_empty() {
            continue;
        }
        let Some(rec) = MetricsRecord::from_json_line(trimmed) else {
            continue;
        };
        if rec.ts_epoch_s < cutoff {
            continue;
        }
        total_calls = total_calls.saturating_add(1);
        grouped.entry(rec.tool.clone()).or_default().push(rec);
    }

    let mut by_tool = Vec::with_capacity(grouped.len());
    for (tool, records) in grouped {
        let calls = records.len() as u64;
        let mut ok = 0u64;
        let mut partial = 0u64;
        let mut unevaluated = 0u64;
        let mut error = 0u64;
        let mut latencies: Vec<u64> = Vec::with_capacity(records.len());
        let mut total_tokens: u64 = 0;

        for rec in &records {
            match rec.status.as_str() {
                "ok" => ok += 1,
                "partial_facts_only" | "partial" => partial += 1,
                "unevaluated" => unevaluated += 1,
                _ => error += 1,
            }
            latencies.push(rec.elapsed_ms);
            total_tokens = total_tokens.saturating_add(u64::from(rec.budget_tokens_used));
        }

        latencies.sort_unstable();
        let p50_ms = percentile_u64(&latencies, 0.50);
        let p95_ms = percentile_u64(&latencies, 0.95);
        let mean_tokens = if calls == 0 {
            0.0
        } else {
            total_tokens as f64 / calls as f64
        };

        by_tool.push(MetricsToolSummary {
            tool,
            calls,
            ok,
            partial,
            unevaluated,
            error,
            p50_ms,
            p95_ms,
            mean_tokens,
        });
    }

    MetricsResult {
        since_hours: hours,
        total_calls,
        by_tool,
        log_path,
    }
}

fn current_epoch_secs() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0)
}

fn response_status_str(status: ResponseStatus) -> &'static str {
    match status {
        ResponseStatus::Ok => "ok",
        ResponseStatus::PartialFactsOnly => "partial_facts_only",
        ResponseStatus::Unevaluated => "unevaluated",
        ResponseStatus::Error => "error",
    }
}

fn extract_op(req: &RpcRequest) -> Option<String> {
    if let Some(op) = req
        .params
        .get("operation")
        .and_then(|v| v.as_str())
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        return Some(op.to_string());
    }
    if req.tool == ToolName::Embed {
        return req
            .params
            .get("scope")
            .and_then(|v| v.as_str())
            .map(ToOwned::to_owned)
            .or_else(|| Some("docs".to_string()));
    }
    None
}

/// The paths, symbols and IDs a call names. Questions and search text are not logged.
fn extract_target(req: &RpcRequest) -> Option<String> {
    const FIELDS: &[&str] = &[
        "target", "targets", "names", "path", "section", "ids", "log_path", "job_name",
    ];
    let mut named = Vec::new();
    for value in FIELDS.iter().filter_map(|f| req.params.get(*f)) {
        match value {
            Value::String(one) => named.push(one.as_str()),
            Value::Array(many) => named.extend(many.iter().filter_map(Value::as_str)),
            _ => {}
        }
    }
    named.retain(|n| !n.is_empty());
    let joined = redact_secrets(&named.join(" ")).text;
    (!joined.is_empty()).then(|| joined.chars().take(MAX_LOGGED_TARGET_CHARS).collect())
}

fn extract_tokens_used(resp: &RpcResponse) -> u32 {
    let Some(data) = resp.data.as_ref() else {
        return 0;
    };
    if let Some(explicit) = data.get("budget_tokens_used").and_then(|v| v.as_u64()) {
        return u32::try_from(explicit).unwrap_or(u32::MAX);
    }
    serde_json::to_string(data)
        .map(|s| estimate_tokens(&s))
        .unwrap_or(0)
}

fn detect_gpu_used(req: &RpcRequest, resp: &RpcResponse) -> bool {
    match req.tool {
        ToolName::AiraScout => resp.status == ResponseStatus::Ok,
        ToolName::Embed => {
            resp.status == ResponseStatus::Ok
                && resp
                    .data
                    .as_ref()
                    .and_then(|d| d.get("chunks_embedded"))
                    .and_then(|v| v.as_u64())
                    .unwrap_or(0)
                    > 0
        }
        _ => false,
    }
}

fn resolve_repo_slug(worktree_dir: &str, repo_common_dir: &str) -> String {
    let wt = worktree_dir.trim();
    if !wt.is_empty() {
        let cfg_path = Path::new(wt).join(".aira").join("config");
        if let Ok(raw) = fs::read_to_string(&cfg_path) {
            if let Ok(subset) = serde_json::from_str::<AiraConfigSubset>(&raw) {
                let slug = subset.project.slug.trim();
                if !slug.is_empty() {
                    return slug.to_string();
                }
            }
        }
        if let Some(name) = Path::new(wt).file_name().and_then(|s| s.to_str()) {
            return name.to_string();
        }
    }
    let common = repo_common_dir.trim();
    if !common.is_empty() {
        let p = Path::new(common);
        if p.file_name().and_then(|s| s.to_str()) == Some(".git") {
            if let Some(parent_name) = p
                .parent()
                .and_then(|par| par.file_name())
                .and_then(|s| s.to_str())
            {
                return parent_name.to_string();
            }
        }
        if let Some(name) = p.file_name().and_then(|s| s.to_str()) {
            return name.to_string();
        }
    }
    String::new()
}

fn percentile_u64(sorted: &[u64], pct: f64) -> u64 {
    if sorted.is_empty() {
        return 0;
    }
    let rank = ((pct * sorted.len() as f64).ceil() as usize)
        .saturating_sub(1)
        .min(sorted.len() - 1);
    sorted[rank]
}

#[cfg(test)]
mod tests {
    use super::*;
    use tempfile::TempDir;

    fn make_tmp() -> TempDir {
        if let Some(home) = env::var_os("HOME").map(PathBuf::from) {
            let base = home.join("tmp");
            if fs::create_dir_all(&base).is_ok() {
                if let Ok(d) = tempfile::Builder::new().prefix("ai-met-").tempdir_in(base) {
                    return d;
                }
            }
        }
        tempfile::Builder::new()
            .prefix("ai-met-")
            .tempdir()
            .expect("tempdir")
    }

    #[test]
    fn resolve_metrics_path_follows_env_xdg_home_precedence() {
        assert_eq!(
            resolve_metrics_path_from(Some("/custom/metrics.jsonl"), Some("/xdg"), Some("/home")),
            Some(PathBuf::from("/custom/metrics.jsonl"))
        );
        assert_eq!(
            resolve_metrics_path_from(None, Some("/xdg/state"), Some("/home/u")),
            Some(PathBuf::from("/xdg/state/aira/intel-metrics.jsonl"))
        );
        assert_eq!(
            resolve_metrics_path_from(Some("  "), None, Some("/home/u")),
            Some(PathBuf::from(
                "/home/u/.local/state/aira/intel-metrics.jsonl"
            ))
        );
        assert_eq!(resolve_metrics_path_from(None, None, None), None);
    }

    #[test]
    fn summarize_metrics_filters_by_since_hours_and_computes_percentiles() {
        let tmp = make_tmp();
        let path = tmp.path().join("intel-metrics.jsonl");
        let now: u64 = 1_750_000_000;

        let records = vec![
            // Older than 24h -> must be filtered out when since_hours=24.
            MetricsRecord {
                ts_epoch_s: now - 48 * 3600,
                repo_slug: "aira".to_string(),
                tool: "aira_inspect".to_string(),
                op: Some("explain".to_string()),
                status: "ok".to_string(),
                elapsed_ms: 999,
                target: None,
                queue_ms: None,
                overlay_files: 0,
                budget_tokens_used: 500,
                truncated: false,
                gpu_used: false,
            },
            MetricsRecord {
                ts_epoch_s: now - 100,
                repo_slug: "aira".to_string(),
                tool: "aira_inspect".to_string(),
                op: Some("explain".to_string()),
                status: "ok".to_string(),
                elapsed_ms: 10,
                target: None,
                queue_ms: None,
                overlay_files: 1,
                budget_tokens_used: 100,
                truncated: false,
                gpu_used: false,
            },
            MetricsRecord {
                ts_epoch_s: now - 50,
                repo_slug: "aira".to_string(),
                tool: "aira_inspect".to_string(),
                op: Some("outline".to_string()),
                status: "error".to_string(),
                elapsed_ms: 40,
                target: None,
                queue_ms: None,
                overlay_files: 0,
                budget_tokens_used: 0,
                truncated: false,
                gpu_used: false,
            },
            MetricsRecord {
                ts_epoch_s: now - 30,
                repo_slug: "aira".to_string(),
                tool: "aira_inspect".to_string(),
                op: Some("explain".to_string()),
                status: "ok".to_string(),
                elapsed_ms: 20,
                target: None,
                queue_ms: None,
                overlay_files: 2,
                budget_tokens_used: 200,
                truncated: true,
                gpu_used: false,
            },
            MetricsRecord {
                ts_epoch_s: now - 20,
                repo_slug: "aira".to_string(),
                tool: "aira_scout".to_string(),
                op: None,
                status: "partial_facts_only".to_string(),
                elapsed_ms: 15,
                target: None,
                queue_ms: None,
                overlay_files: 0,
                budget_tokens_used: 300,
                truncated: false,
                gpu_used: false,
            },
            MetricsRecord {
                ts_epoch_s: now - 10,
                repo_slug: "aira".to_string(),
                tool: "aira_scout".to_string(),
                op: None,
                status: "unevaluated".to_string(),
                elapsed_ms: 5,
                target: None,
                queue_ms: None,
                overlay_files: 0,
                budget_tokens_used: 0,
                truncated: false,
                gpu_used: false,
            },
        ];

        for rec in &records {
            append_metrics_record(&path, rec);
        }
        // Inject one malformed line to verify graceful skipping.
        let mut f = OpenOptions::new().append(true).open(&path).unwrap();
        writeln!(f, "{{not valid json").unwrap();

        let summary = summarize_metrics(&path, Some(24), Some(now));
        assert_eq!(summary.since_hours, 24);
        assert_eq!(summary.total_calls, 5);
        assert_eq!(summary.by_tool.len(), 2);

        let inspect = &summary.by_tool[0];
        assert_eq!(inspect.tool, "aira_inspect");
        assert_eq!(inspect.calls, 3);
        assert_eq!(inspect.ok, 2);
        assert_eq!(inspect.error, 1);
        assert_eq!(inspect.p50_ms, 20);
        assert_eq!(inspect.p95_ms, 40);
        assert!((inspect.mean_tokens - 100.0).abs() < 1e-6);

        let scout = &summary.by_tool[1];
        assert_eq!(scout.tool, "aira_scout");
        assert_eq!(scout.calls, 2);
        assert_eq!(scout.partial, 1);
        assert_eq!(scout.unevaluated, 1);
        assert_eq!(scout.p50_ms, 5);
        assert_eq!(scout.p95_ms, 15);
        assert!((scout.mean_tokens - 150.0).abs() < 1e-6);
    }

    #[test]
    fn append_metrics_auto_rotates_to_dot_1_when_threshold_exceeded() {
        let tmp = make_tmp();
        let path = tmp.path().join("intel-metrics.jsonl");
        let rec = MetricsRecord {
            ts_epoch_s: 1_750_000_000,
            repo_slug: "aira".to_string(),
            tool: "aira_docs".to_string(),
            op: Some("map".to_string()),
            status: "ok".to_string(),
            elapsed_ms: 7,
            target: None,
            queue_ms: None,
            overlay_files: 0,
            budget_tokens_used: 120,
            truncated: false,
            gpu_used: false,
        };

        // Write two lines with tiny threshold so second write triggers rotation.
        append_metrics_record_with_max_bytes(&path, &rec, 50);
        assert!(path.exists());
        assert!(!rotated_metrics_path(&path).exists());

        append_metrics_record_with_max_bytes(&path, &rec, 50);
        let rotated = rotated_metrics_path(&path);
        assert!(rotated.exists(), "expected rotated .1 file");
        assert!(path.exists(), "expected fresh active metrics file");

        let active_lines = fs::read_to_string(&path).unwrap().lines().count();
        let rotated_lines = fs::read_to_string(&rotated).unwrap().lines().count();
        assert_eq!(active_lines, 1);
        assert_eq!(rotated_lines, 1);
    }

    #[test]
    fn append_metrics_silently_ignores_unwritable_path() {
        let tmp = make_tmp();
        // Passing a directory path as file path fails `OpenOptions::open` — must not panic.
        let rec = MetricsRecord {
            ts_epoch_s: 1_750_000_000,
            repo_slug: String::new(),
            tool: "ping".to_string(),
            op: None,
            status: "ok".to_string(),
            elapsed_ms: 1,
            target: None,
            queue_ms: None,
            overlay_files: 0,
            budget_tokens_used: 0,
            truncated: false,
            gpu_used: false,
        };
        append_metrics_record(tmp.path(), &rec);
    }

    #[test]
    fn test_runs_and_disable_env_never_touch_user_state_dir_by_default() {
        let tmp = make_tmp();
        let fake_xdg = tmp.path().join("user-xdg-state");
        let fake_home = tmp.path().join("user-home");
        let fake_xdg_str = fake_xdg.display().to_string();
        let fake_home_str = fake_home.display().to_string();

        // 1. Under test harness without explicit override path, default resolution is None.
        assert_eq!(
            resolve_metrics_path_with_gate(
                None,
                None,
                true,
                Some(&fake_xdg_str),
                Some(&fake_home_str),
            ),
            None
        );
        // Live `resolve_metrics_path()` inside `cargo test` (without AIRA_INTEL_METRICS_PATH) is None.
        if env::var_os(ENV_AIRA_INTEL_METRICS_PATH).is_none() {
            assert_eq!(resolve_metrics_path(), None);
        }

        // 2. Explicit temp override path in tests IS honored unless disabled via AIRA_INTEL_METRICS_DISABLE=1.
        let explicit_tmp = tmp.path().join("custom-test-metrics.jsonl");
        let explicit_str = explicit_tmp.display().to_string();
        assert_eq!(
            resolve_metrics_path_with_gate(
                Some(&explicit_str),
                None,
                true,
                Some(&fake_xdg_str),
                Some(&fake_home_str),
            ),
            Some(explicit_tmp)
        );
        assert_eq!(
            resolve_metrics_path_with_gate(
                Some(&explicit_str),
                Some("1"),
                false,
                Some(&fake_xdg_str),
                Some(&fake_home_str),
            ),
            None
        );
        assert_eq!(
            resolve_metrics_path_with_gate(
                None,
                Some("true"),
                false,
                Some(&fake_xdg_str),
                Some(&fake_home_str),
            ),
            None
        );
        // Production binary (`in_test_harness = false`, not disabled) still resolves XDG_STATE_HOME.
        assert_eq!(
            resolve_metrics_path_with_gate(
                None,
                Some("0"),
                false,
                Some(&fake_xdg_str),
                Some(&fake_home_str),
            ),
            Some(fake_xdg.join("aira").join("intel-metrics.jsonl"))
        );

        // 3. Dispatching RPCs through a default IntelServer (metrics_path: None) in tests
        //    is a complete telemetry no-op and never creates or writes user state dirs.
        let srv = crate::IntelServer::new(
            crate::ServerConfig::new(tmp.path().join("intel.sock")),
            std::sync::Arc::new(crate::WorkspaceBackend::with_stubs()),
        );
        let ping_resp = srv.dispatch(&RpcRequest::new(
            "t6-ping",
            "",
            "",
            ToolName::Ping,
            json!({}),
        ));
        assert!(ping_resp.ok);
        let met_resp = srv.dispatch(&RpcRequest::new(
            "t6-met",
            "",
            "",
            ToolName::Metrics,
            json!({ "since_hours": 1 }),
        ));
        assert!(met_resp.ok);
        assert!(!fake_xdg.exists(), "must never create fake XDG_STATE_HOME");
        assert!(!fake_home.exists(), "must never create fake HOME state dir");
    }
}
