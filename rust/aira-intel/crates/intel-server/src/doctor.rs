//! Diagnostic health command (`ToolName::Doctor`) checking daemon socket & pools,
//! registered AIRA projects in `installs.json`, caller scope index & `.aira/config`,
//! and optional loopback GPU sidecar reachability.

use std::env;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::time::Duration;

use intel_proto::{
    AiraConfigSubset, DoctorCheck, DoctorResult, IndexState, IndexStatus, IntelConfig,
};
use intel_scout::LoopbackEndpoint;
use intel_store::WorktreeScope;
use serde_json::Value;

use crate::backend::{resolve_default_branch_sha, ToolBackend};

/// Environment variable overriding `$XDG_CONFIG_HOME/aira/installs.json` (for tests).
pub const ENV_AIRA_INSTALLS_PATH: &str = "AIRA_INSTALLS_PATH";

/// Default timeout for optional loopback GPU `/models` / `/health` probes.
pub const DEFAULT_GPU_PROBE_TIMEOUT: Duration = Duration::from_secs(1);

/// Runtime daemon context passed into [`run_doctor`].
#[derive(Debug, Clone)]
pub struct DoctorContext {
    pub daemon_pid: u32,
    pub version: String,
    pub socket_path: PathBuf,
    pub fast_workers: usize,
    pub gpu_slots_total: usize,
    pub gpu_slots_in_use: usize,
    pub installs_path: Option<PathBuf>,
    pub gpu_probe_timeout: Duration,
}

fn parse_registered_project_roots(raw: &str) -> Result<Vec<String>, serde_json::Error> {
    let val: Value = serde_json::from_str(raw)?;
    let roots = val
        .get("projects")
        .and_then(Value::as_array)
        .map(|arr| {
            arr.iter()
                .filter_map(|item| item.get("root").and_then(Value::as_str))
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToOwned::to_owned)
                .collect()
        })
        .unwrap_or_default();
    Ok(roots)
}

/// Resolves the machine-local `installs.json` path:
/// 1. `$AIRA_INSTALLS_PATH`
/// 2. `$XDG_CONFIG_HOME/aira/installs.json`
/// 3. `$HOME/.config/aira/installs.json`
pub fn resolve_installs_path() -> Option<PathBuf> {
    resolve_installs_path_from(
        env::var(ENV_AIRA_INSTALLS_PATH).ok().as_deref(),
        env::var("XDG_CONFIG_HOME").ok().as_deref(),
        env::var("HOME").ok().as_deref(),
    )
}

/// Pure precedence helper for [`resolve_installs_path`].
pub fn resolve_installs_path_from(
    explicit: Option<&str>,
    xdg_config_home: Option<&str>,
    home: Option<&str>,
) -> Option<PathBuf> {
    if let Some(val) = explicit.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(PathBuf::from(val));
    }
    if let Some(val) = xdg_config_home.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(PathBuf::from(val).join("aira").join("installs.json"));
    }
    if let Some(val) = home.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(
            PathBuf::from(val)
                .join(".config")
                .join("aira")
                .join("installs.json"),
        );
    }
    None
}

/// Runs all diagnostic checks and produces a [`DoctorResult`].
pub fn run_doctor(
    ctx: &DoctorContext,
    backend: &dyn ToolBackend,
    scope: Option<&WorktreeScope>,
) -> DoctorResult {
    let mut checks = Vec::new();

    // 1. Daemon & pool health.
    checks.push(DoctorCheck {
        name: "daemon".to_string(),
        status: "ok".to_string(),
        detail: format!(
            "pid={}, fast_workers={}, gpu_slots={}/{}",
            ctx.daemon_pid, ctx.fast_workers, ctx.gpu_slots_in_use, ctx.gpu_slots_total
        ),
    });

    // 2. Socket file status.
    let socket_exists = ctx.socket_path.exists();
    checks.push(DoctorCheck {
        name: "socket".to_string(),
        status: if socket_exists { "ok" } else { "missing" }.to_string(),
        detail: if socket_exists {
            format!("socket present at {}", ctx.socket_path.display())
        } else {
            format!("socket not present at {}", ctx.socket_path.display())
        },
    });

    // 3. Caller scope `.aira/config`, index status, and optional GPU reachability.
    let mut active_intel_cfg: Option<IntelConfig> = None;
    if let Some(sc) =
        scope.filter(|s| !s.worktree_dir.trim().is_empty() && !s.repo_common_dir.trim().is_empty())
    {
        let (cfg_check, parsed_cfg) = check_worktree_config(Path::new(&sc.worktree_dir));
        checks.push(cfg_check);
        active_intel_cfg = parsed_cfg;

        let idx_check = match backend.index_state(sc) {
            Ok(state) => index_state_check(
                "scope.index",
                &sc.worktree_dir,
                &state,
                resolve_default_branch_sha(Path::new(&sc.repo_common_dir)).as_deref(),
            ),
            Err(err) => DoctorCheck {
                name: "scope.index".to_string(),
                status: "error".to_string(),
                detail: err.to_string(),
            },
        };
        checks.push(idx_check);
    }

    // 4. Optional GPU `embed_url` and `llm_url` loopback reachability (1s timeout).
    let embed_url = active_intel_cfg
        .as_ref()
        .and_then(|c| c.gpu.embed_url.as_deref());
    let llm_url = active_intel_cfg
        .as_ref()
        .and_then(|c| c.gpu.llm_url.as_deref());
    checks.push(probe_gpu_url(
        "gpu.embed_url",
        embed_url,
        ctx.gpu_probe_timeout,
    ));
    checks.push(probe_gpu_url("gpu.llm_url", llm_url, ctx.gpu_probe_timeout));

    // 5. Registered projects from `$XDG_CONFIG_HOME/aira/installs.json`.
    let installs_path = ctx.installs_path.clone().or_else(resolve_installs_path);
    match installs_path {
        Some(path) => checks.extend(check_registered_projects(&path, backend)),
        None => checks.push(DoctorCheck {
            name: "registry".to_string(),
            status: "missing".to_string(),
            detail: "could not resolve installs.json path (XDG_CONFIG_HOME/HOME unset)".to_string(),
        }),
    }

    DoctorResult {
        daemon_pid: ctx.daemon_pid,
        version: ctx.version.clone(),
        socket_path: ctx.socket_path.display().to_string(),
        checks,
    }
}

fn check_worktree_config(worktree_dir: &Path) -> (DoctorCheck, Option<IntelConfig>) {
    let cfg_path = worktree_dir.join(".aira").join("config");
    let (detail_ok, mut intel) = if !cfg_path.is_file() {
        (
            format!(
                "no .aira/config in {} (using defaults)",
                worktree_dir.display()
            ),
            IntelConfig::default(),
        )
    } else {
        let raw = match fs::read_to_string(&cfg_path) {
            Ok(r) => r,
            Err(err) => {
                return (
                    DoctorCheck {
                        name: "scope.config".to_string(),
                        status: "error".to_string(),
                        detail: format!("failed to read {}: {err}", cfg_path.display()),
                    },
                    None,
                );
            }
        };

        let subset: AiraConfigSubset = match serde_json::from_str(&raw) {
            Ok(s) => s,
            Err(err) => {
                return (
                    DoctorCheck {
                        name: "scope.config".to_string(),
                        status: "error".to_string(),
                        detail: format!("invalid JSON in {}: {err}", cfg_path.display()),
                    },
                    None,
                );
            }
        };

        (
            format!("valid {}", cfg_path.display()),
            subset.intel.unwrap_or_default(),
        )
    };

    if let Err(err) = intel.apply_gpu_env_overrides() {
        return (
            DoctorCheck {
                name: "scope.config".to_string(),
                status: "error".to_string(),
                detail: err.to_string(),
            },
            None,
        );
    }

    if let Err(err) = intel.validate() {
        return (
            DoctorCheck {
                name: "scope.config".to_string(),
                status: "error".to_string(),
                detail: err.to_string(),
            },
            None,
        );
    }

    (
        DoctorCheck {
            name: "scope.config".to_string(),
            status: "ok".to_string(),
            detail: detail_ok,
        },
        Some(intel),
    )
}

fn probe_gpu_url(name: &str, url: Option<&str>, timeout: Duration) -> DoctorCheck {
    let Some(raw_url) = url.map(str::trim).filter(|s| !s.is_empty()) else {
        return DoctorCheck {
            name: name.to_string(),
            status: "not_configured".to_string(),
            detail: "not configured".to_string(),
        };
    };

    let endpoint = match LoopbackEndpoint::parse(raw_url) {
        Ok(ep) => ep,
        Err(err) => {
            return DoctorCheck {
                name: name.to_string(),
                status: "unreachable".to_string(),
                detail: format!("invalid loopback URL {raw_url:?}: {err}"),
            };
        }
    };

    match endpoint.probe_reachable(timeout) {
        Ok(Some(model)) => DoctorCheck {
            name: name.to_string(),
            status: "ok".to_string(),
            detail: format!("{raw_url} reachable (model={model})"),
        },
        Ok(None) => DoctorCheck {
            name: name.to_string(),
            status: "ok".to_string(),
            detail: format!("{raw_url} reachable"),
        },
        Err(err) => DoctorCheck {
            name: name.to_string(),
            status: "unreachable".to_string(),
            detail: format!("{raw_url} unreachable: {err}"),
        },
    }
}

fn check_registered_projects(installs_path: &Path, backend: &dyn ToolBackend) -> Vec<DoctorCheck> {
    let mut checks = Vec::new();
    if !installs_path.is_file() {
        checks.push(DoctorCheck {
            name: "registry".to_string(),
            status: "missing".to_string(),
            detail: format!("{} not found", installs_path.display()),
        });
        return checks;
    }

    let raw = match fs::read_to_string(installs_path) {
        Ok(r) => r,
        Err(err) => {
            checks.push(DoctorCheck {
                name: "registry".to_string(),
                status: "error".to_string(),
                detail: format!("failed to read {}: {err}", installs_path.display()),
            });
            return checks;
        }
    };

    let project_roots = match parse_registered_project_roots(&raw) {
        Ok(r) => r,
        Err(err) => {
            checks.push(DoctorCheck {
                name: "registry".to_string(),
                status: "error".to_string(),
                detail: format!("invalid {}: {err}", installs_path.display()),
            });
            return checks;
        }
    };

    checks.push(DoctorCheck {
        name: "registry".to_string(),
        status: "ok".to_string(),
        detail: format!(
            "{} ({} registered project(s))",
            installs_path.display(),
            project_roots.len()
        ),
    });

    for root in &project_roots {
        let root_path = Path::new(root);
        if !root_path.is_dir() {
            continue;
        }
        let label = root_path
            .file_name()
            .and_then(|s| s.to_str())
            .unwrap_or(root.as_str());
        let check_name = format!("project:{label}");
        match resolve_git_scope_for_dir(root_path) {
            Some(proj_scope) => match backend.index_state(&proj_scope) {
                Ok(state) => checks.push(index_state_check(
                    &check_name,
                    root,
                    &state,
                    resolve_default_branch_sha(Path::new(&proj_scope.repo_common_dir)).as_deref(),
                )),
                Err(err) => checks.push(DoctorCheck {
                    name: check_name,
                    status: "error".to_string(),
                    detail: format!("root={root}: {err}"),
                }),
            },
            None => checks.push(DoctorCheck {
                name: check_name,
                status: "missing".to_string(),
                detail: format!("root={root} is not a git repository"),
            }),
        }
    }

    checks
}

/// Doctor never starts a sync, so it says when the index is behind `default_sha`, the
/// commit the next sync would use. covers: AIRA-423
fn index_state_check(
    name: &str,
    root: &str,
    state: &IndexState,
    default_sha: Option<&str>,
) -> DoctorCheck {
    let raw_status = match state.status {
        IndexStatus::Ready => "ready",
        IndexStatus::Building => "building",
        IndexStatus::Missing => "missing",
        IndexStatus::Error => "error",
    };
    let sync_err = state
        .last_sync_error
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty());
    let check_status = if raw_status == "ready" && sync_err.is_some() {
        "warning"
    } else {
        raw_status
    };
    let sha = state.base_sha.as_deref().unwrap_or("none");
    let mut detail = format!(
        "root={root}, status={raw_status}, overlay_files={}, base_sha={sha}",
        state.overlay_files
    );
    if let Some(default) = default_sha.filter(|d| state.complete && *d != sha) {
        detail.push_str(&format!(
            " (base is stale: the default branch is at {default}; `aira intel sync` updates it)"
        ));
    }
    if state.syncing {
        detail.push_str(", syncing=true");
    }
    if let Some(err) = sync_err {
        detail.push_str(&format!(", last_sync_error={err}"));
    }
    DoctorCheck {
        name: name.to_string(),
        status: check_status.to_string(),
        detail,
    }
}

fn resolve_git_scope_for_dir(dir: &Path) -> Option<WorktreeScope> {
    let output = Command::new("git")
        .arg("-C")
        .arg(dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(std::process::Stdio::null())
        .args(["rev-parse", "--git-common-dir", "--show-toplevel"])
        .output()
        .ok()?;
    if !output.status.success() {
        return None;
    }
    let stdout = String::from_utf8_lossy(&output.stdout);
    let mut lines = stdout.lines();
    let raw_common = lines.next()?.trim();
    let raw_top = lines.next()?.trim();
    if raw_common.is_empty() || raw_top.is_empty() {
        return None;
    }
    let resolve = |raw: &str| {
        let p = Path::new(raw);
        let joined = if p.is_absolute() {
            p.to_path_buf()
        } else {
            dir.join(p)
        };
        fs::canonicalize(&joined).unwrap_or(joined)
    };
    Some(WorktreeScope::new(
        resolve(raw_common).display().to_string(),
        resolve(raw_top).display().to_string(),
    ))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::{Read, Write};
    use std::net::TcpListener;

    use crate::backend::{LiveBackend, WorkspaceBackend};
    use intel_proto::SyncParams;
    use tempfile::TempDir;

    fn make_tmp() -> TempDir {
        if let Some(home) = env::var_os("HOME").map(PathBuf::from) {
            let base = home.join("tmp");
            if fs::create_dir_all(&base).is_ok() {
                if let Ok(d) = tempfile::Builder::new().prefix("ai-doc-").tempdir_in(base) {
                    return d;
                }
            }
        }
        tempfile::Builder::new()
            .prefix("ai-doc-")
            .tempdir()
            .expect("tempdir")
    }

    fn init_git_repo(dir: &Path) {
        fs::create_dir_all(dir).unwrap();
        for args in [
            &["init", "-b", "main"][..],
            &["config", "user.name", "Doctor Test"][..],
            &["config", "user.email", "doc@test.local"][..],
        ] {
            let st = Command::new("git")
                .arg("-C")
                .arg(dir)
                .args(args)
                .status()
                .unwrap();
            assert!(st.success());
        }
        fs::write(dir.join("README.md"), "# Demo\n").unwrap();
        assert!(Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(["add", "."])
            .status()
            .unwrap()
            .success());
        assert!(Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(["commit", "-m", "init"])
            .status()
            .unwrap()
            .success());
    }

    #[test]
    fn resolve_installs_path_precedence() {
        assert_eq!(
            resolve_installs_path_from(Some("/override/installs.json"), Some("/xdg"), Some("/h")),
            Some(PathBuf::from("/override/installs.json"))
        );
        assert_eq!(
            resolve_installs_path_from(None, Some("/xdg/cfg"), Some("/h")),
            Some(PathBuf::from("/xdg/cfg/aira/installs.json"))
        );
        assert_eq!(
            resolve_installs_path_from(None, None, Some("/home/u")),
            Some(PathBuf::from("/home/u/.config/aira/installs.json"))
        );
    }

    #[test]
    fn doctor_checks_registered_projects_config_and_gpu_reachability() {
        let tmp = make_tmp();
        let repo_a = tmp.path().join("repo-ready");
        let repo_b = tmp.path().join("repo-missing");
        init_git_repo(&repo_a);
        init_git_repo(&repo_b);

        // Start a mock loopback server for embed_url (/v1/models -> 200).
        let listener = TcpListener::bind("127.0.0.1:0").expect("bind loopback");
        let embed_port = listener.local_addr().unwrap().port();
        let srv = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().expect("accept");
            let mut buf = [0u8; 1024];
            let _ = stream.read(&mut buf);
            let body = r#"{"data":[{"id":"qwen3-embed"}]}"#;
            let resp = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                body.len(),
                body
            );
            let _ = stream.write_all(resp.as_bytes());
        });

        // Reserve an unused loopback port for unreachable llm_url.
        let closed_port = {
            let l = TcpListener::bind("127.0.0.1:0").unwrap();
            l.local_addr().unwrap().port()
        };

        // Write `.aira/config` in repo_a pointing embed_url to mock server and llm_url to closed port.
        fs::create_dir_all(repo_a.join(".aira")).unwrap();
        fs::write(
            repo_a.join(".aira").join("config"),
            serde_json::json!({
                "schema": 2,
                "project": { "slug": "repo-ready" },
                "intel": {
                    "gpu": {
                        "embed_url": format!("http://127.0.0.1:{embed_port}/v1"),
                        "llm_url": format!("http://127.0.0.1:{closed_port}/v1")
                    }
                }
            })
            .to_string(),
        )
        .unwrap();

        let installs_path = tmp.path().join("installs.json");
        fs::write(
            &installs_path,
            serde_json::json!({
                "version": 1,
                "projects": [
                    { "root": repo_a.display().to_string() },
                    { "root": repo_b.display().to_string() },
                    { "root": tmp.path().join("nonexistent-repo").display().to_string() }
                ]
            })
            .to_string(),
        )
        .unwrap();

        let cache_dir = tmp.path().join("cache");
        let backend = LiveBackend::with_cache_dir(&cache_dir);
        let scope_a = resolve_git_scope_for_dir(&repo_a).expect("scope a");
        backend
            .sync(&scope_a, &SyncParams { force: true })
            .expect("sync repo_a");

        let ctx = DoctorContext {
            daemon_pid: std::process::id(),
            version: "0.1.0".to_string(),
            socket_path: tmp.path().join("intel.sock"),
            fast_workers: 2,
            gpu_slots_total: 2,
            gpu_slots_in_use: 0,
            installs_path: Some(installs_path),
            gpu_probe_timeout: Duration::from_secs(1),
        };

        let result = run_doctor(&ctx, &backend, Some(&scope_a));
        srv.join().expect("join mock gpu server");

        let find = |name: &str| {
            result
                .checks
                .iter()
                .find(|c| c.name == name)
                .unwrap_or_else(|| panic!("missing check {name:?} in {:?}", result.checks))
        };

        assert_eq!(find("daemon").status, "ok");
        assert_eq!(find("scope.config").status, "ok");
        assert_eq!(find("scope.index").status, "ready");
        assert!(!find("scope.index").detail.contains("base is stale"));
        assert_eq!(find("gpu.embed_url").status, "ok");
        assert!(find("gpu.embed_url").detail.contains("qwen3-embed"));
        assert_eq!(find("gpu.llm_url").status, "unreachable");
        assert_eq!(find("project:repo-ready").status, "ready");
        assert_eq!(find("project:repo-missing").status, "missing");
        assert!(
            !result
                .checks
                .iter()
                .any(|c| c.name.contains("nonexistent-repo")),
            "nonexistent registered repos should be skipped"
        );
    }

    #[test]
    fn doctor_reports_not_configured_without_gpu_and_missing_registry() {
        let tmp = make_tmp();
        let backend = WorkspaceBackend::with_stubs();
        let ctx = DoctorContext {
            daemon_pid: 1234,
            version: "0.1.0".to_string(),
            socket_path: tmp.path().join("missing.sock"),
            fast_workers: 2,
            gpu_slots_total: 2,
            gpu_slots_in_use: 0,
            installs_path: Some(tmp.path().join("no-installs.json")),
            gpu_probe_timeout: Duration::from_millis(200),
        };
        let result = run_doctor(&ctx, &backend, None);
        assert_eq!(result.daemon_pid, 1234);
        assert!(result
            .checks
            .iter()
            .any(|c| c.name == "gpu.embed_url" && c.status == "not_configured"));
        assert!(result
            .checks
            .iter()
            .any(|c| c.name == "gpu.llm_url" && c.status == "not_configured"));
        assert!(result
            .checks
            .iter()
            .any(|c| c.name == "registry" && c.status == "missing"));

        // `index_state_check` surfaces `last_sync_error` and downgrades `ready` -> `warning`!
        let mut degraded = IndexState::ready("abc1234", 3);
        degraded.last_sync_error =
            Some("edges plugin failed (preserved prior plugin edges)".to_string());
        let chk = index_state_check("scope.index", "/repo", &degraded, None);
        assert_eq!(chk.status, "warning");
        assert!(
            chk.detail
                .contains("last_sync_error=edges plugin failed (preserved prior plugin edges)"),
            "doctor must surface last_sync_error: {}",
            chk.detail
        );
    }

    // verifies: AIRA-423
    #[test]
    fn doctor_names_the_default_branch_commit_when_the_base_is_behind_it() {
        let tmp = make_tmp();
        let repo = tmp.path().join("repo");
        init_git_repo(&repo);
        let git = |args: &[&str]| {
            let out = Command::new("git")
                .arg("-C")
                .arg(&repo)
                .args(args)
                .output()
                .unwrap();
            assert!(out.status.success(), "git {args:?}: {out:?}");
            String::from_utf8_lossy(&out.stdout).trim().to_string()
        };
        let backend = LiveBackend::with_cache_dir(tmp.path().join("cache"));
        let scope = resolve_git_scope_for_dir(&repo).expect("scope");

        let ctx = DoctorContext {
            daemon_pid: 1,
            version: "0.1.0".to_string(),
            socket_path: tmp.path().join("intel.sock"),
            fast_workers: 2,
            gpu_slots_total: 2,
            gpu_slots_in_use: 0,
            installs_path: Some(tmp.path().join("no-installs.json")),
            gpu_probe_timeout: Duration::from_millis(200),
        };
        let index_detail = || {
            run_doctor(&ctx, &backend, Some(&scope))
                .checks
                .into_iter()
                .find(|c| c.name == "scope.index")
                .expect("scope.index")
                .detail
        };

        // Never synced: there is no base to call stale.
        let detail = index_detail();
        assert!(detail.contains("base_sha=none"), "{detail}");
        assert!(!detail.contains("base is stale"), "{detail}");

        backend
            .sync(&scope, &SyncParams { force: true })
            .expect("sync");
        let synced = git(&["rev-parse", "HEAD"]);

        // origin/main moves ahead of local main, as after a `git fetch`.
        let fetched = git(&["commit-tree", "-p", "HEAD", "-m", "newer", "HEAD^{tree}"]);
        git(&["update-ref", "refs/remotes/origin/main", &fetched]);
        let detail = index_detail();
        assert!(detail.contains(&format!("base_sha={synced}")), "{detail}");
        assert!(
            detail.contains(&format!(
                "base is stale: the default branch is at {fetched}"
            )),
            "{detail}"
        );

        backend
            .sync(&scope, &SyncParams { force: false })
            .expect("resync");
        let detail = index_detail();
        assert!(detail.contains(&format!("base_sha={fetched}")), "{detail}");
        assert!(!detail.contains("base is stale"), "{detail}");
    }
}
