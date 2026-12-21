//! Deterministic secret redaction for logs, source/doc slices, and LLM prompts.

use std::sync::LazyLock;

use regex::Regex;

const REDACTED: &str = "[REDACTED]";

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RedactionResult {
    pub text: String,
    pub redacted: bool,
    pub count: usize,
}

struct SecretRule {
    regex: Regex,
    /// When true, replacement preserves capture group 1 (e.g. `api_key=`).
    preserve_prefix_group: bool,
}

static SECRET_RULES: LazyLock<Vec<SecretRule>> = LazyLock::new(|| {
    vec![
        // PEM private keys (multiline)
        SecretRule {
            regex: Regex::new(
                r"(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----",
            )
            .expect("valid PEM regex"),
            preserve_prefix_group: false,
        },
        // AWS access key IDs
        SecretRule {
            regex: Regex::new(r"\b(?:AKIA|ASIA)[0-9A-Z]{16}\b").expect("valid AWS key regex"),
            preserve_prefix_group: false,
        },
        // GitHub tokens (classic + fine-grained)
        SecretRule {
            regex: Regex::new(r"\b(?:gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{20,})\b")
                .expect("valid GitHub token regex"),
            preserve_prefix_group: false,
        },
        // OpenAI / Anthropic / Stripe / Slack style prefixes
        SecretRule {
            regex: Regex::new(
                r"\b(?:sk-ant-[A-Za-z0-9_-]{16,}|sk-(?:proj-|live-|test-)?[A-Za-z0-9_-]{20,}|xox[baprs]-[A-Za-z0-9-]{10,})\b",
            )
            .expect("valid API token regex"),
            preserve_prefix_group: false,
        },
        // HTTP Bearer tokens
        SecretRule {
            regex: Regex::new(r"(?i)(Bearer\s+)[A-Za-z0-9._~+/=-]{20,}")
                .expect("valid bearer regex"),
            preserve_prefix_group: true,
        },
        // URLs with embedded user:pass@ credentials
        SecretRule {
            regex: Regex::new(r"(https?://)[^:\s/@]+:[^@\s/]+@")
                .expect("valid basic auth URL regex"),
            preserve_prefix_group: true,
        },
        // Generic secret/token/password assignments
        SecretRule {
            regex: Regex::new(
                r#"(?i)((?:api[_-]?key|secret(?:[_-]?key)?|password|passwd|access[_-]?token|auth[_-]?token|private[_-]?key|client[_-]?secret)\s*[:=]\s*['"]?)([A-Za-z0-9._~+/=-]{12,})(['"]?)"#,
            )
            .expect("valid assignment regex"),
            preserve_prefix_group: true,
        },
    ]
});

/// Redacts recognized secret/credential patterns from `text`.
pub fn redact_secrets(text: &str) -> RedactionResult {
    let mut current = text.to_string();
    let mut count = 0usize;

    for rule in SECRET_RULES.iter() {
        let matches = rule.regex.find_iter(&current).count();
        if matches == 0 {
            continue;
        }
        count += matches;
        if rule.preserve_prefix_group {
            current = rule
                .regex
                .replace_all(&current, |caps: &regex::Captures<'_>| {
                    let prefix = caps.get(1).map(|m| m.as_str()).unwrap_or("");
                    let suffix = caps.get(3).map(|m| m.as_str()).unwrap_or("");
                    if prefix.ends_with("://") {
                        format!("{prefix}{REDACTED}@")
                    } else {
                        format!("{prefix}{REDACTED}{suffix}")
                    }
                })
                .into_owned();
        } else {
            current = rule.regex.replace_all(&current, REDACTED).into_owned();
        }
    }

    RedactionResult {
        text: current,
        redacted: count > 0,
        count,
    }
}

/// Convenience wrapper returning only the redacted string.
pub fn redact_secrets_str(text: &str) -> String {
    redact_secrets(text).text
}

/// Returns true if `text` matches any known secret pattern.
pub fn contains_secret(text: &str) -> bool {
    SECRET_RULES.iter().any(|rule| rule.regex.is_match(text))
}
