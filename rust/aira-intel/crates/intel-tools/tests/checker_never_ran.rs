//! `diff_diagnostics` when `aira confine` refuses a checker. This file holds ONE test: it
//! changes the process environment, so it must not share a process with other tests.

use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::process::Command;

use intel_proto::{codes, CheckerStatus, ImpactOperation, ImpactParams, ResponseStatus};
use intel_store::{StubStore, WorktreeScope};
use intel_tools::ToolsEngine;

/// Refuses every pyright job, as `aira` does when admission is saturated; runs any other.
const FAKE_AIRA: &str = r#"#!/bin/sh
case "$3" in
intel-chk-pyright-*)
    echo "confine: ran=no code=E_ADMIT_SATURATED slice=aira.slice name=$3 admission=saturated" >&2
    exit 4 ;;
esac
while [ "$1" != -- ]; do shift; done
shift
exec "$@"
"#;

struct TempDir(PathBuf);

impl Drop for TempDir {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

fn git(repo: &Path, args: &[&str]) {
    let out = Command::new("git")
        .arg("-C")
        .arg(repo)
        .args(["-c", "user.name=Test", "-c", "user.email=test@example.com"])
        .args(["-c", "commit.gpgsign=false"])
        .args(args)
        .output()
        .expect("spawn git");
    assert!(out.status.success(), "git {args:?}: {out:?}");
}

// verifies: AIRA-423
#[test]
fn a_checker_that_never_ran_is_unevaluated_in_the_response() {
    let tmp = TempDir(
        Path::new(env!("CARGO_TARGET_TMPDIR"))
            .join(format!("checker-never-ran-{}", std::process::id())),
    );
    let (bin, repo) = (tmp.0.join("bin"), tmp.0.join("repo"));
    std::fs::create_dir_all(&bin).unwrap();
    std::fs::create_dir_all(repo.join(".aira")).unwrap();

    let aira = bin.join("aira");
    std::fs::write(&aira, FAKE_AIRA).unwrap();
    std::fs::set_permissions(&aira, std::fs::Permissions::from_mode(0o755)).unwrap();
    let path = std::env::var_os("PATH").unwrap_or_default();
    let dirs = std::iter::once(bin).chain(std::env::split_paths(&path));
    std::env::set_var("PATH", std::env::join_paths(dirs).unwrap());
    std::env::remove_var("AIRA_CONFINE_SCOPE_ID");
    std::env::remove_var("AIRA_INTEL_NO_CONFINE");

    git(&repo, &["init", "-q", "-b", "main"]);
    std::fs::write(repo.join("clean.sh"), "echo '[]'\n").unwrap();
    std::fs::write(repo.join("app.py"), "x = 1\n").unwrap();
    git(&repo, &["add", "-A"]);
    git(&repo, &["commit", "-q", "-m", "base"]);
    std::fs::write(repo.join("app.py"), "x = 2\n").unwrap();

    let diagnose = |checkers: &str| {
        // The command itself works and finds nothing, so only the refusal keeps it from `ran`.
        std::fs::write(
            repo.join(".aira/config"),
            format!(r#"{{"schema": 1, "intel": {{"checkers": {{{checkers}}}}}}}"#),
        )
        .unwrap();
        ToolsEngine::default().impact_outcome(
            &StubStore,
            &WorktreeScope::new(repo.join(".git").to_string_lossy(), repo.to_string_lossy()),
            &ImpactParams {
                operation: ImpactOperation::DiffDiagnostics,
                targets: None,
                base: Some("main".into()),
                checkers: None,
                path: None,
                selector: None,
                budget_tokens: None,
                scope_dir: None,
            },
        )
    };

    // Nothing ran: the whole answer is unevaluated, not `ok` with zero findings.
    let err = diagnose(r#""pyright": ["sh", "clean.sh"]"#).expect_err("no checker ran");
    assert!(err.is_unevaluated(), "{err:?}");
    assert_eq!(err.aira_code(), codes::U_INTEL_UNEVALUATED);
    assert!(err.to_string().contains("E_ADMIT_SATURATED"), "{err}");

    // One of two ran: partial, and the refused one is neither `ran` nor `failed`.
    let out =
        diagnose(r#""pyright": ["sh", "clean.sh"], "ruff": ["sh", "clean.sh"]"#).expect("ruff ran");
    assert_eq!(out.status, ResponseStatus::PartialFactsOnly);
    let report = out.data.diagnostics.expect("diagnostics report");
    assert_eq!(report.checkers_run, ["ruff"]);
    let pyright = report.checkers.iter().find(|c| c.name == "pyright");
    let pyright = pyright.expect("pyright outcome");
    assert_eq!(pyright.outcome, CheckerStatus::Unevaluated);
    let wire = serde_json::to_string(&report.checkers).unwrap();
    assert!(wire.contains(r#""outcome":"unevaluated""#), "{wire}");
}
