//! Thin `git` CLI wrappers for tracked blob enumeration, batch blob reading,
//! commit history, and live worktree diffs against `base_sha`.

use std::collections::{BTreeSet, HashMap};
use std::io::{BufRead, BufReader, Read, Write};
use std::path::Path;
use std::process::{Command, Stdio};
use std::sync::LazyLock;

use intel_proto::CommitRecord;
use regex::Regex;

use crate::StoreError;

static LEDGER_ID_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"\b([A-Z]{2,}-[1-9][0-9]*[a-z]?)\b").expect("valid id regex"));

#[derive(Debug, Clone, Default)]
pub struct WorktreeDiff {
    pub modified: Vec<String>,
    /// Those of `modified` that the base commit does not have.
    pub added: BTreeSet<String>,
    pub deleted: Vec<String>,
}

/// Returns the full 40-char HEAD SHA for `worktree_dir`.
pub fn head_sha(worktree_dir: &Path) -> Result<String, StoreError> {
    let out = run_git(worktree_dir, &["rev-parse", "HEAD"])?;
    let sha = String::from_utf8_lossy(&out).trim().to_string();
    if sha.is_empty() {
        return Err(StoreError::Backend(
            "git rev-parse HEAD returned empty SHA".to_string(),
        ));
    }
    Ok(sha)
}

/// The repository's default branch and the commits of its local and `origin` refs.
/// At least one of the two is present.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DefaultBranch {
    pub name: String,
    pub local: Option<String>,
    pub origin: Option<String>,
}

/// Finds the default branch: the one `refs/remotes/origin/HEAD` names, else `main` or `master`
/// (a local branch before a remote-only one). `None` means that it is not known.
pub fn resolve_default_branch(
    repo_common_dir: &Path,
    worktree_dir: &Path,
) -> Option<DefaultBranch> {
    let probe_dir = if repo_common_dir.exists() {
        repo_common_dir
    } else {
        worktree_dir
    };
    let branch = |name: &str| {
        let sha = |prefix: &str| {
            let rev = format!("{prefix}/{name}^{{commit}}");
            rev_parse_quiet(probe_dir, worktree_dir, &rev)
        };
        let (local, origin) = (sha("refs/heads"), sha("refs/remotes/origin"));
        (local.is_some() || origin.is_some()).then(|| DefaultBranch {
            name: name.to_string(),
            local,
            origin,
        })
    };

    let origin_head = run_git_dir(
        probe_dir,
        worktree_dir,
        &["symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"],
    );
    if let Some(found) = origin_head.ok().and_then(|out| {
        let sym = String::from_utf8_lossy(&out);
        branch(sym.trim().strip_prefix("refs/remotes/origin/")?)
    }) {
        return Some(found);
    }

    let head_is_master = std::fs::read_to_string(probe_dir.join("HEAD"))
        .ok()
        .is_some_and(|s| s.trim() == "ref: refs/heads/master");
    let names = if head_is_master {
        ["master", "main"]
    } else {
        ["main", "master"]
    };
    let mut found: Vec<DefaultBranch> = names.into_iter().filter_map(branch).collect();
    // Stable sort: a branch with a local ref goes before a remote-only one.
    found.sort_by_key(|b| b.local.is_none());
    found.into_iter().next()
}

/// The commit the shared base index is built from: the default branch's local ref, or its
/// `origin` ref when the local one is strictly behind it or absent, or `worktree_dir`'s `HEAD`
/// when the default branch is not known.
pub fn resolve_default_base_sha(
    repo_common_dir: &Path,
    worktree_dir: &Path,
) -> Result<String, StoreError> {
    match resolve_default_branch(repo_common_dir, worktree_dir) {
        Some(DefaultBranch {
            local: Some(local),
            origin: Some(origin),
            ..
        }) => {
            let is_behind = run_git(
                worktree_dir,
                &["merge-base", "--is-ancestor", &local, &origin],
            )
            .is_ok();
            Ok(if is_behind { origin } else { local })
        }
        Some(DefaultBranch { local, origin, .. }) => match local.or(origin) {
            Some(sha) => Ok(sha),
            None => head_sha(worktree_dir),
        },
        None => head_sha(worktree_dir),
    }
}

fn rev_parse_quiet(probe_dir: &Path, worktree_dir: &Path, rev: &str) -> Option<String> {
    let out = run_git_dir(
        probe_dir,
        worktree_dir,
        &["rev-parse", "--verify", "--quiet", rev],
    )
    .ok()?;
    let sha = String::from_utf8_lossy(&out).trim().to_string();
    (!sha.is_empty()).then_some(sha)
}

/// Reads a single regular blob at `<rev>:<rel_path>` via `git show <rev>:<rel_path>`,
/// returning `Ok(None)` when `<rel_path>` is absent (or not a regular blob) at `<rev>`.
pub fn show_file_at_rev(
    worktree_dir: &Path,
    rev: &str,
    rel_path: &str,
) -> Result<Option<Vec<u8>>, StoreError> {
    let spec = format!("{rev}:{rel_path}");
    let Ok(kind_out) = run_git(worktree_dir, &["cat-file", "-t", &spec]) else {
        return Ok(None);
    };
    if String::from_utf8_lossy(&kind_out).trim() != "blob" {
        return Ok(None);
    }
    let bytes = run_git(worktree_dir, &["show", &spec])?;
    Ok(Some(bytes))
}

/// Lists all regular tracked blobs at `HEAD` as `(path, blob_sha)`.
pub fn list_tracked_blobs(worktree_dir: &Path) -> Result<Vec<(String, String)>, StoreError> {
    list_tracked_blobs_at(worktree_dir, "HEAD")
}

/// Lists all regular tracked blobs at `rev` as `(path, blob_sha)`.
pub fn list_tracked_blobs_at(
    worktree_dir: &Path,
    rev: &str,
) -> Result<Vec<(String, String)>, StoreError> {
    let out = run_git(worktree_dir, &["ls-tree", "-r", "-z", rev])?;
    let mut files = Vec::new();
    for entry in out.split(|&b| b == 0) {
        if entry.is_empty() {
            continue;
        }
        // Format: `<mode> <type> <sha>\t<path>`
        let Some(tab_pos) = entry.iter().position(|&b| b == b'\t') else {
            continue;
        };
        let meta = String::from_utf8_lossy(&entry[..tab_pos]);
        let path = String::from_utf8_lossy(&entry[tab_pos + 1..]).to_string();
        let mut parts = meta.split_whitespace();
        let mode = parts.next().unwrap_or("");
        let kind = parts.next().unwrap_or("");
        let sha = parts.next().unwrap_or("");
        // Only regular files (100644 / 100755) — skip symlinks (120000) and submodules (160000).
        if kind == "blob" && matches!(mode, "100644" | "100755") && !sha.is_empty() {
            files.push((path, sha.to_string()));
        }
    }
    Ok(files)
}

/// Batch-reads git blob objects for `shas` via a single `git cat-file --batch`
/// invocation (spawns a writer thread to avoid stdin/stdout pipe deadlock).
pub fn read_blobs_batch(
    worktree_dir: &Path,
    shas: &[String],
) -> Result<HashMap<String, Vec<u8>>, StoreError> {
    if shas.is_empty() {
        return Ok(HashMap::new());
    }
    let unique: Vec<String> = {
        let set: BTreeSet<&String> = shas.iter().collect();
        set.into_iter().cloned().collect()
    };

    let mut child = git_command(worktree_dir)
        .args(["cat-file", "--batch"])
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()?;

    let mut stdin = child
        .stdin
        .take()
        .ok_or_else(|| StoreError::Backend("failed to open git cat-file stdin".to_string()))?;
    let stdout = child
        .stdout
        .take()
        .ok_or_else(|| StoreError::Backend("failed to open git cat-file stdout".to_string()))?;

    let write_shas = unique.clone();
    let writer = std::thread::spawn(move || -> std::io::Result<()> {
        for sha in &write_shas {
            stdin.write_all(sha.as_bytes())?;
            stdin.write_all(b"\n")?;
        }
        stdin.flush()?;
        Ok(())
    });

    let mut reader = BufReader::new(stdout);
    let mut results = HashMap::with_capacity(unique.len());
    let mut header = String::new();

    for expected_sha in &unique {
        header.clear();
        let n = reader.read_line(&mut header)?;
        if n == 0 {
            break;
        }
        let line = header.trim_end_matches(['\r', '\n']);
        let parts: Vec<&str> = line.split_whitespace().collect();
        if parts.len() >= 3 && parts[1] == "blob" {
            let size: usize = parts[2].parse().unwrap_or(0);
            let mut buf = vec![0u8; size];
            reader.read_exact(&mut buf)?;
            // Consume trailing LF emitted by git cat-file --batch.
            let mut lf = [0u8; 1];
            let _ = reader.read_exact(&mut lf);
            results.insert(expected_sha.clone(), buf);
        }
    }

    let _ = writer.join();
    let status = child.wait()?;
    if !status.success() {
        return Err(StoreError::Backend(format!(
            "git cat-file --batch exited with status {status}"
        )));
    }

    Ok(results)
}

/// Computes all modified/added/untracked and deleted paths in `worktree_dir`
/// relative to `base_sha`. Detects:
/// - committed branch changes relative to `base_sha`
/// - staged and unstaged working tree modifications & deletions
/// - untracked non-ignored files
pub fn worktree_changes_against_base(
    worktree_dir: &Path,
    base_sha: &str,
) -> Result<WorktreeDiff, StoreError> {
    let mut modified = BTreeSet::new();
    let mut added = BTreeSet::new();
    let mut deleted = BTreeSet::new();

    // 1. Compare base_sha directly to live working tree (catches branch commits + dirty edits + deletes).
    // `--ignore-submodules=all` prevents multi-second recursive scans of huge submodules (which
    // `list_tracked_blobs` already skips).
    let diff_out = run_git(
        worktree_dir,
        &[
            "diff",
            "--name-status",
            "-z",
            "--ignore-submodules=all",
            base_sha,
        ],
    )?;
    let tokens: Vec<&[u8]> = diff_out
        .split(|&b| b == 0)
        .filter(|s| !s.is_empty())
        .collect();
    let mut i = 0;
    while i < tokens.len() {
        let status = String::from_utf8_lossy(tokens[i]);
        let code = status.chars().next().unwrap_or(' ');
        match code {
            'R' | 'C' => {
                if i + 2 < tokens.len() {
                    let old_path = String::from_utf8_lossy(tokens[i + 1]).to_string();
                    let new_path = String::from_utf8_lossy(tokens[i + 2]).to_string();
                    if code == 'R' {
                        deleted.insert(old_path);
                    }
                    added.insert(new_path.clone());
                    modified.insert(new_path);
                    i += 3;
                } else {
                    break;
                }
            }
            'D' => {
                if i + 1 < tokens.len() {
                    let path = String::from_utf8_lossy(tokens[i + 1]).to_string();
                    deleted.insert(path);
                    i += 2;
                } else {
                    break;
                }
            }
            _ => {
                if i + 1 < tokens.len() {
                    let path = String::from_utf8_lossy(tokens[i + 1]).to_string();
                    if code == 'A' {
                        added.insert(path.clone());
                    }
                    modified.insert(path);
                    i += 2;
                } else {
                    break;
                }
            }
        }
    }

    // 2. Discover untracked non-ignored files via git status --porcelain=v1 -z.
    // `--ignore-submodules=all` avoids scanning submodule worktrees (cuts 4-12s -> ~100ms on large repos).
    let status_out = run_git(
        worktree_dir,
        &[
            "status",
            "--porcelain=v1",
            "-z",
            "--untracked-files=all",
            "--ignore-submodules=all",
        ],
    )?;
    let st_tokens: Vec<&[u8]> = status_out
        .split(|&b| b == 0)
        .filter(|s| !s.is_empty())
        .collect();
    let mut j = 0;
    while j < st_tokens.len() {
        let raw = st_tokens[j];
        if raw.len() >= 4 {
            let x = raw[0];
            let y = raw[1];
            let path = String::from_utf8_lossy(&raw[3..]).to_string();
            if x == b'?' && y == b'?' && path.ends_with('/') {
                // A nested repository: a directory, never a file of this one.
            } else if x == b'?' && y == b'?' {
                if !deleted.remove(&path) {
                    added.insert(path.clone());
                }
                modified.insert(path);
            } else if x == b'R' || x == b'C' {
                // Next NUL token is the original path in porcelain -z.
                j += 1;
            }
        }
        j += 1;
    }

    // If a path was both deleted and recreated (e.g. replaced), modified wins.
    for m in &modified {
        deleted.remove(m);
    }

    Ok(WorktreeDiff {
        modified: modified.into_iter().collect(),
        added,
        deleted: deleted.into_iter().collect(),
    })
}

/// Fetches recent commits from `worktree_dir` (optionally limited to a git revision range
/// like `<base_sha>..HEAD`).
pub fn recent_commits(
    worktree_dir: &Path,
    range: Option<&str>,
    limit: usize,
) -> Result<Vec<CommitRecord>, StoreError> {
    let limit_arg = format!("-n{limit}");
    let mut args: Vec<&str> = vec![
        "log",
        &limit_arg,
        "--name-only",
        "--format=---AIRA-COMMIT---%x00%H%x00%h%x00%an%x00%at%x00%s",
    ];
    if let Some(r) = range {
        args.push(r);
    }
    let out = match run_git(worktree_dir, &args) {
        Ok(bytes) => bytes,
        Err(_) => return Ok(Vec::new()),
    };

    let text = String::from_utf8_lossy(&out);
    let mut commits: Vec<CommitRecord> = Vec::new();

    for line in text.lines() {
        if let Some(rest) = line.strip_prefix("---AIRA-COMMIT---\0") {
            let parts: Vec<&str> = rest.splitn(5, '\0').collect();
            if parts.len() == 5 {
                let subject = parts[4].to_string();
                let ledger_ids = extract_ledger_ids(&subject);
                commits.push(CommitRecord {
                    sha: parts[0].to_string(),
                    short_sha: parts[1].to_string(),
                    author: parts[2].to_string(),
                    timestamp: parts[3].parse::<i64>().unwrap_or(0),
                    subject,
                    files: Vec::new(),
                    ledger_ids,
                });
            }
        } else {
            let trimmed = line.trim();
            if !trimmed.is_empty() {
                if let Some(last) = commits.last_mut() {
                    last.files.push(trimmed.to_string());
                }
            }
        }
    }

    Ok(commits)
}

fn extract_ledger_ids(text: &str) -> Vec<String> {
    let mut seen = BTreeSet::new();
    for caps in LEDGER_ID_RE.captures_iter(text) {
        if let Some(m) = caps.get(1) {
            seen.insert(m.as_str().to_string());
        }
    }
    seen.into_iter().collect()
}

fn git_command(worktree_dir: &Path) -> Command {
    let mut cmd = Command::new("git");
    cmd.arg("-C")
        .arg(worktree_dir)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(Stdio::null());
    cmd
}

fn run_git_dir(
    git_common_dir: &Path,
    fallback_worktree: &Path,
    args: &[&str],
) -> Result<Vec<u8>, StoreError> {
    let mut cmd = Command::new("git");
    if git_common_dir.exists() {
        cmd.arg("--git-dir").arg(git_common_dir);
    } else {
        cmd.arg("-C").arg(fallback_worktree);
    }
    let output = cmd
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0")
        .stdin(Stdio::null())
        .args(args)
        .output()?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        return Err(StoreError::Backend(format!(
            "git {} failed ({}): {}",
            args.join(" "),
            output.status,
            stderr.trim()
        )));
    }
    Ok(output.stdout)
}

fn run_git(worktree_dir: &Path, args: &[&str]) -> Result<Vec<u8>, StoreError> {
    let output = git_command(worktree_dir).args(args).output()?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        return Err(StoreError::Backend(format!(
            "git {} failed ({}): {}",
            args.join(" "),
            output.status,
            stderr.trim()
        )));
    }
    Ok(output.stdout)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn git_command_disables_optional_locks_and_terminal_prompt() {
        let cmd = git_command(Path::new("."));
        let envs: HashMap<&std::ffi::OsStr, Option<&std::ffi::OsStr>> = cmd.get_envs().collect();
        assert_eq!(
            envs.get(std::ffi::OsStr::new("GIT_OPTIONAL_LOCKS"))
                .copied()
                .flatten(),
            Some(std::ffi::OsStr::new("0"))
        );
        assert_eq!(
            envs.get(std::ffi::OsStr::new("GIT_TERMINAL_PROMPT"))
                .copied()
                .flatten(),
            Some(std::ffi::OsStr::new("0"))
        );
    }
}
