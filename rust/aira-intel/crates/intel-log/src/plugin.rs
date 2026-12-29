//! Pluggable repo `log_parsers` JSON-stdio runner with strict timeout enforcement.

use std::io::{Read, Write};
use std::path::Path;
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

use intel_proto::{
    redact_secrets_str, LogParserPluginInput, LogParserPluginOutput, DEFAULT_PLUGIN_TIMEOUT_MS,
};

use intel_store::{check_deadline, within_deadline_ms};

use crate::LogError;

const MAX_PLUGIN_STDOUT_BYTES: usize = 4 * 1024 * 1024;
const MAX_PLUGIN_STDERR_BYTES: usize = 64 * 1024;

/// Invokes a configured `intel.plugins.log_parsers` subprocess over JSON-stdio.
///
/// Protocol:
/// - `cwd` is set to `input.worktree_dir` (when non-empty and existing).
/// - Stdin receives serialized [`LogParserPluginInput`] followed by EOF.
/// - Stdout must emit a single JSON [`LogParserPluginOutput`] object.
/// - Enforces a strict wall-clock timeout; kills the process on timeout.
pub fn run_log_parser_plugin(
    argv: &[String],
    input: &LogParserPluginInput,
    timeout_ms: u64,
) -> Result<LogParserPluginOutput, LogError> {
    let Some(program) = argv.first().map(|s| s.trim()).filter(|s| !s.is_empty()) else {
        return Err(LogError::Plugin(
            "log_parsers plugin argv must not be empty".to_string(),
        ));
    };

    let mut cmd = Command::new(program);
    cmd.args(&argv[1..])
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .env("PYTHONDONTWRITEBYTECODE", "1")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());

    if !input.worktree_dir.trim().is_empty() {
        let wt = Path::new(&input.worktree_dir);
        if wt.is_dir() {
            cmd.current_dir(wt);
        }
    }

    let mut child = cmd.spawn().map_err(|e| {
        LogError::Plugin(format!(
            "failed to spawn log_parsers plugin {program:?}: {e}"
        ))
    })?;

    let payload = serde_json::to_vec(input)
        .map_err(|e| LogError::Plugin(format!("failed to serialize plugin input: {e}")))?;

    if let Some(mut stdin) = child.stdin.take() {
        // Ignore broken-pipe on write so we can report the child's actual exit/stderr.
        let _ = stdin.write_all(&payload);
        let _ = stdin.write_all(b"\n");
    }

    let mut stdout_pipe = child
        .stdout
        .take()
        .ok_or_else(|| LogError::Plugin("plugin stdout pipe unavailable".to_string()))?;
    let mut stderr_pipe = child
        .stderr
        .take()
        .ok_or_else(|| LogError::Plugin("plugin stderr pipe unavailable".to_string()))?;

    let stdout_handle = std::thread::spawn(move || {
        let mut buf = Vec::new();
        let _ = stdout_pipe
            .by_ref()
            .take((MAX_PLUGIN_STDOUT_BYTES + 1) as u64)
            .read_to_end(&mut buf);
        buf
    });
    let stderr_handle = std::thread::spawn(move || {
        let mut buf = Vec::new();
        let _ = stderr_pipe
            .by_ref()
            .take(MAX_PLUGIN_STDERR_BYTES as u64)
            .read_to_end(&mut buf);
        buf
    });

    let effective_timeout = within_deadline_ms(if timeout_ms == 0 {
        DEFAULT_PLUGIN_TIMEOUT_MS
    } else {
        timeout_ms
    });
    let deadline = Instant::now() + Duration::from_millis(effective_timeout);

    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status,
            Ok(None) => {
                if Instant::now() >= deadline {
                    let _ = child.kill();
                    let _ = child.wait();
                    // Detach reader handles rather than blocking on grandchild processes
                    // that may still hold pipe descriptors open.
                    drop(stdout_handle);
                    drop(stderr_handle);
                    let _ = check_deadline();
                    return Err(LogError::Plugin(format!(
                        "log_parsers plugin {program:?} timed out after {effective_timeout}ms"
                    )));
                }
                std::thread::sleep(Duration::from_millis(10));
            }
            Err(e) => {
                let _ = child.kill();
                let _ = child.wait();
                drop(stdout_handle);
                drop(stderr_handle);
                return Err(LogError::Plugin(format!(
                    "failed waiting for log_parsers plugin {program:?}: {e}"
                )));
            }
        }
    };

    let stdout_bytes = stdout_handle
        .join()
        .map_err(|_| LogError::Plugin("plugin stdout reader thread panicked".to_string()))?;
    let stderr_bytes = stderr_handle
        .join()
        .map_err(|_| LogError::Plugin("plugin stderr reader thread panicked".to_string()))?;

    if !status.success() {
        let stderr_text = redact_secrets_str(String::from_utf8_lossy(&stderr_bytes).trim());
        let excerpt: String = stderr_text.chars().take(400).collect();
        return Err(LogError::Plugin(format!(
            "log_parsers plugin {program:?} exited with status {status}{}",
            if excerpt.is_empty() {
                String::new()
            } else {
                format!(": {excerpt}")
            }
        )));
    }

    if stdout_bytes.len() > MAX_PLUGIN_STDOUT_BYTES {
        return Err(LogError::Plugin(format!(
            "log_parsers plugin {program:?} output exceeded {} bytes",
            MAX_PLUGIN_STDOUT_BYTES
        )));
    }

    let parsed: LogParserPluginOutput = serde_json::from_slice(&stdout_bytes).map_err(|e| {
        LogError::Plugin(format!(
            "log_parsers plugin {program:?} emitted invalid JSON: {e}"
        ))
    })?;

    Ok(parsed)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn plugin_handles_valid_json_response() {
        let input = LogParserPluginInput {
            log_path: "/nonexistent/run.log".to_string(),
            worktree_dir: String::new(),
        };
        let argv = vec![
            "sh".to_string(),
            "-c".to_string(),
            r#"cat >/dev/null; printf '{"handled":true,"tool":"custom-gate","failures":[{"id":"f1","summary":"ratchet +2","file":"src/a.py","line":10}]}'"#.to_string(),
        ];
        let out = run_log_parser_plugin(&argv, &input, 2_000).expect("plugin ok");
        assert!(out.handled);
        assert_eq!(out.tool.as_deref(), Some("custom-gate"));
        assert_eq!(out.failures.len(), 1);
        assert_eq!(out.failures[0].id, "f1");
    }

    #[test]
    fn plugin_sets_safe_child_env_defaults() {
        let input = LogParserPluginInput {
            log_path: "/nonexistent/run.log".to_string(),
            worktree_dir: String::new(),
        };
        let argv = vec![
            "sh".to_string(),
            "-c".to_string(),
            r#"cat >/dev/null; printf '{"handled":true,"tool":"%s,%s,%s","failures":[]}' "$GIT_OPTIONAL_LOCKS" "$GIT_TERMINAL_PROMPT" "$PYTHONDONTWRITEBYTECODE""#.to_string(),
        ];
        let out = run_log_parser_plugin(&argv, &input, 2_000).expect("plugin env check");
        assert_eq!(out.tool.as_deref(), Some("0,0,1"));
    }

    #[test]
    fn plugin_enforces_timeout() {
        let input = LogParserPluginInput {
            log_path: "/nonexistent/run.log".to_string(),
            worktree_dir: String::new(),
        };
        let argv = vec![
            "sh".to_string(),
            "-c".to_string(),
            "exec sleep 5".to_string(),
        ];
        let err = run_log_parser_plugin(&argv, &input, 100).unwrap_err();
        assert!(matches!(err, LogError::Plugin(ref msg) if msg.contains("timed out")));
    }

    #[test]
    fn plugin_reports_invalid_json_and_nonzero_exit() {
        let input = LogParserPluginInput {
            log_path: "/nonexistent/run.log".to_string(),
            worktree_dir: String::new(),
        };

        let bad_json = vec![
            "sh".to_string(),
            "-c".to_string(),
            "echo not-json".to_string(),
        ];
        let err = run_log_parser_plugin(&bad_json, &input, 2_000).unwrap_err();
        assert!(matches!(err, LogError::Plugin(ref msg) if msg.contains("invalid JSON")));

        let nonzero = vec![
            "sh".to_string(),
            "-c".to_string(),
            "echo 'secret api_key=SUPERSECRETTOKEN12345' >&2; exit 2".to_string(),
        ];
        let err = run_log_parser_plugin(&nonzero, &input, 2_000).unwrap_err();
        match err {
            LogError::Plugin(msg) => {
                assert!(msg.contains("exited"));
                assert!(!msg.contains("SUPERSECRETTOKEN12345"));
                assert!(msg.contains("[REDACTED]"));
            }
            other => panic!("expected Plugin error, got {other:?}"),
        }
    }
}
