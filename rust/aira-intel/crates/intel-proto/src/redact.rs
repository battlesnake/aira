//! Single-source-of-truth context-aware secret redaction and secret-file path
//! denylist shared across all `aira-intel` crates (`intel-store`, `intel-tools`,
//! `intel-log`, `intel-scout`, `intel-verify`, `intel-server`).

use std::path::{Component, Path};
use std::sync::LazyLock;

use regex::Regex;

const REDACTED: &str = "[REDACTED]";

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RedactionResult {
    pub text: String,
    pub redacted: bool,
    pub count: usize,
}

static PEM_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----|-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:(?:\r?\n(?:Proc-Type|DEK-Info):[^\r\n]*)+(?:\r?\n[ \t]*)?)?(?:\r?\n[ \t]*[A-Za-z0-9+/=]{8,})*",
    )
    .expect("valid PEM secret regex")
});

static TOKEN_PREFIX_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"\b(?:(?:AKIA|ASIA)[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{16,}|sk-ant-[A-Za-z0-9_-]{16,}|sk-(?:proj-|live-|test-)?[A-Za-z0-9_-]{16,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{10,}|xox[baprs]-[A-Za-z0-9-]{10,})\b",
    )
    .expect("valid token prefix secret regex")
});

static BASIC_AUTH_URL_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"(\b(?:https?|postgres(?:ql)?|mysql|mariadb|mongodb(?:\+srv)?|redis|rediss|amqp|amqps|ftp|ftps|ssh|sftp)://)([^:\s/@'"`]+:[^@\s/'"`]+)@"#,
    )
    .expect("valid basic auth URL regex")
});

static BEARER_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"(?i)(\bBearer[ \t]+)([A-Za-z0-9._~+/=-]{8,})").expect("valid bearer secret regex")
});

static JSON_CRED_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"(?i)(["'](?:aws_secret_access_key|(?:[a-z0-9_.-]+[_.-])?(?:api[_-]?key|secret(?:[_-]?key)?|access[_-]?key|private[_-]?key|client[_-]?secret|password|passwd)|(?:db|database|smtp|redis|pg|postgres|mysql|mongo|user|admin|auth|proxy|basic|ssh|ftp)[_-]?pass|(?:(?:auth|access|refresh|session|api|bot|bearer|id|github|gitlab|slack|npm|pypi|client|secret|private|csrf)[_-]?)?token)["'][ \t]*:[ \t]*)(?:"([^"\\\r\n]*(?:\\.[^"\\\r\n]*)*)"|'([^'\\\r\n]*(?:\\.[^'\\\r\n]*)*)')"#,
    )
    .expect("valid json cred secret regex")
});

static UPPER_ENV_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"(\b(?:AWS_SECRET_ACCESS_KEY|[A-Z][A-Z0-9_]*(?:_SECRET|_TOKEN|_PASSWORD|_PASSWD|_PASS\b|_API_KEY|_ACCESS_KEY|_PRIVATE_KEY|SECRET_|PASSWORD_|PASSWD_)[A-Z0-9_]*)[ \t]*=[ \t]*)(?:'([^'\r\n]{6,})'|"([^"\r\n]{6,})"|([A-Za-z0-9._~+/][A-Za-z0-9._~+/=@%-]{7,}))"#,
    )
    .expect("valid upper env secret regex")
});

static NAMED_CRED_SECRET_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"(?i)(\b(?:aws_secret_access_key|api[_-]?key|secret(?:[_-]?key)?|access[_-]?key|private[_-]?key|client[_-]?secret|(?:(?:auth|access|refresh|session|api|bot|bearer|id|github|gitlab|slack|npm|pypi)[_-]?)?token|password|passwd|(?:db|database|smtp|redis|pg|postgres|mysql|mongo|user|admin|auth)[_-]?pass)\b[ \t]*([:=])[ \t]*)(?:'([^'\r\n]{6,})'|"([^"\r\n]{6,})"|([A-Za-z0-9._~+/][A-Za-z0-9._~+/=@%-]{7,}))"#,
    )
    .expect("valid named cred secret regex")
});

fn is_non_secret_upper_var(key: &str) -> bool {
    let norm = key
        .trim()
        .trim_matches(['"', '\''])
        .to_ascii_uppercase()
        .replace('-', "_");
    norm == "TOKENS"
        || norm.ends_with("_TOKENS")
        || norm.ends_with("_TOKEN_BUDGET")
        || norm.ends_with("_TOKEN_LIMIT")
        || norm.ends_with("_TOKEN_COUNT")
        || norm.ends_with("_TOKEN_ESTIMATE")
        || norm == "TEST_PASS"
        || norm.ends_with("_TEST_PASS")
}

fn is_null_or_bool_keyword(val: &str) -> bool {
    matches!(
        val,
        "undefined" | "null" | "None" | "nil" | "true" | "false"
    )
}

fn is_ascii_ident(seg: &str) -> bool {
    let bytes = seg.as_bytes();
    if bytes.is_empty() {
        return false;
    }
    let first = bytes[0];
    if !(first.is_ascii_alphabetic() || first == b'_') {
        return false;
    }
    bytes[1..]
        .iter()
        .all(|&b| b.is_ascii_alphanumeric() || b == b'_')
}

fn is_code_identifier_or_member_expr(val: &str) -> bool {
    !val.is_empty() && val.split('.').all(is_ascii_ident)
}

fn is_prose_hyphenated_words(core: &str) -> bool {
    core.contains('-')
        && core.split('-').all(|seg| {
            !seg.is_empty()
                && seg.bytes().all(|b| b.is_ascii_alphabetic())
                && seg.as_bytes()[1..].iter().all(|b| b.is_ascii_lowercase())
        })
}

fn is_bearer_token_candidate(core: &str) -> bool {
    if core.len() < 8 || core.starts_with(REDACTED) || is_prose_hyphenated_words(core) {
        return false;
    }
    if core.len() >= 24 {
        return true;
    }
    if core
        .bytes()
        .any(|b| b.is_ascii_digit() || matches!(b, b'_' | b'/' | b'+' | b'~' | b'=' | b'.'))
    {
        return true;
    }
    // Mixed-case opaque token with internal uppercase (`AbCdEfGhIjKlMn`), excluding
    // capitalized English prose words (`Authorization`, `Authentication`).
    core.len() >= 12
        && core[1..].bytes().any(|b| b.is_ascii_uppercase())
        && core.bytes().any(|b| b.is_ascii_lowercase())
}

/// Returns `true` if `path` names (or traverses through) a secret/credential/private-key
/// file that must NEVER be opened, indexed, or sliced:
/// `.env`, `.env.*`, `*.env` (e.g. `config/prod.env`), `*.pem`, `*.key`,
/// `id_rsa*`, `id_ed25519*` (case-insensitive on filename).
pub fn is_denied_secret_path(path: &Path) -> bool {
    for comp in path.components() {
        let Component::Normal(os_name) = comp else {
            continue;
        };
        let lower = os_name.to_string_lossy().to_ascii_lowercase();
        if lower == ".env"
            || lower.starts_with(".env.")
            || lower.ends_with(".env")
            || lower.ends_with(".pem")
            || lower.ends_with(".key")
            || lower.starts_with("id_rsa")
            || lower.starts_with("id_ed25519")
        {
            return true;
        }
    }
    false
}

/// Redacts recognized secret/credential patterns from `text` while preserving
/// safe code identifiers, type annotations, function calls, prose `"Bearer ..."`,
/// and log lines following truncated PEM private-key blocks.
pub fn redact_secrets(text: &str) -> RedactionResult {
    let mut current = text.to_string();
    let mut count = 0usize;

    // 1. Full or truncated PEM private key blocks (without swallowing subsequent log lines).
    let pem_matches = PEM_SECRET_RE.find_iter(&current).count();
    if pem_matches > 0 {
        count += pem_matches;
        current = PEM_SECRET_RE.replace_all(&current, REDACTED).into_owned();
    }

    // 2. High-confidence token prefixes (`AKIA`/`ASIA`, `ghp_`, `github_pat_`, `sk-`, `sk_live_`, `xoxb-`).
    let tok_matches = TOKEN_PREFIX_SECRET_RE.find_iter(&current).count();
    if tok_matches > 0 {
        count += tok_matches;
        current = TOKEN_PREFIX_SECRET_RE
            .replace_all(&current, REDACTED)
            .into_owned();
    }

    // 3. URLs with embedded `user:pass@` credentials (`https://`, `postgres://`, `redis://`, etc.).
    {
        let mut url_hits = 0usize;
        let replaced = BASIC_AUTH_URL_RE
            .replace_all(&current, |caps: &regex::Captures<'_>| {
                let prefix = &caps[1];
                let creds = &caps[2];
                if creds == REDACTED || creds.starts_with("[REDACTED]") {
                    caps[0].to_string()
                } else {
                    url_hits += 1;
                    format!("{prefix}{REDACTED}@")
                }
            })
            .into_owned();
        if url_hits > 0 {
            count += url_hits;
            current = replaced;
        }
    }

    // 4. HTTP `Bearer <token>` headers (preserving prose such as `"Bearer authentication."`
    //    or `"Bearer token-based auth"`).
    {
        let mut bearer_hits = 0usize;
        let replaced = BEARER_SECRET_RE
            .replace_all(&current, |caps: &regex::Captures<'_>| {
                let prefix = &caps[1];
                let tok = &caps[2];
                let core = tok.trim_end_matches('.');
                let trailing_dots = &tok[core.len()..];
                if !is_bearer_token_candidate(core) {
                    caps[0].to_string()
                } else {
                    bearer_hits += 1;
                    format!("{prefix}{REDACTED}{trailing_dots}")
                }
            })
            .into_owned();
        if bearer_hits > 0 {
            count += bearer_hits;
            current = replaced;
        }
    }

    // 5. Quoted JSON/dict credential key-value pairs (`"password": "..."`, `"api_key": "..."`, `"token": "..."`).
    {
        let mut json_hits = 0usize;
        let replaced = JSON_CRED_SECRET_RE
            .replace_all(&current, |caps: &regex::Captures<'_>| {
                let prefix = &caps[1];
                let (val, quote) = if let Some(m) = caps.get(2) {
                    (m.as_str(), "\"")
                } else if let Some(m) = caps.get(3) {
                    (m.as_str(), "'")
                } else {
                    return caps[0].to_string();
                };
                let trimmed = val.trim();
                if trimmed.is_empty() || trimmed == REDACTED || trimmed == "REDACTED" {
                    return caps[0].to_string();
                }
                json_hits += 1;
                format!("{prefix}{quote}{REDACTED}{quote}")
            })
            .into_owned();
        if json_hits > 0 {
            count += json_hits;
            current = replaced;
        }
    }

    // 6. `UPPER_SNAKE_CASE` secret/token/password env assignments (`AWS_SECRET_ACCESS_KEY=`, `DB_PASS=`, etc.).
    {
        let snap = current.clone();
        let snap_bytes = snap.as_bytes();
        let mut upper_hits = 0usize;
        let replaced = UPPER_ENV_SECRET_RE
            .replace_all(&snap, |caps: &regex::Captures<'_>| {
                let full = caps.get(0).expect("full match");
                let prefix = &caps[1];
                let key = prefix.split('=').next().unwrap_or("").trim();
                if is_non_secret_upper_var(key) {
                    return full.as_str().to_string();
                }
                let eq_rel = prefix.find('=').unwrap_or(0);
                let eq_abs = full.start() + eq_rel;
                let before_eq = eq_abs
                    .checked_sub(1)
                    .and_then(|i| snap_bytes.get(i).copied());
                if matches!(before_eq, Some(b'=' | b'!' | b'<' | b'>'))
                    || snap_bytes.get(eq_abs + 1) == Some(&b'=')
                {
                    return full.as_str().to_string();
                }
                let (val, quote) = if let Some(m) = caps.get(2) {
                    (m.as_str(), "'")
                } else if let Some(m) = caps.get(3) {
                    (m.as_str(), "\"")
                } else if let Some(m) = caps.get(4) {
                    (m.as_str(), "")
                } else {
                    return full.as_str().to_string();
                };
                if val == REDACTED
                    || val == "REDACTED"
                    || (quote.is_empty() && val.starts_with(REDACTED))
                {
                    return full.as_str().to_string();
                }
                if quote.is_empty() {
                    let next_b = snap_bytes.get(full.end()).copied();
                    if matches!(next_b, Some(b'(' | b'<' | b':' | b'[')) || val.contains("::") {
                        return full.as_str().to_string();
                    }
                    if is_null_or_bool_keyword(val) {
                        return full.as_str().to_string();
                    }
                    let next_non_ws = snap_bytes[full.end()..]
                        .iter()
                        .copied()
                        .find(|&b| b != b' ' && b != b'\t');
                    if is_code_identifier_or_member_expr(val)
                        && val
                            .bytes()
                            .all(|b| b.is_ascii_alphabetic() || b == b'_' || b == b'.')
                        && (val.contains('_')
                            || val.contains('.')
                            || matches!(next_non_ws, Some(b')' | b',' | b';' | b'}')))
                    {
                        return full.as_str().to_string();
                    }
                }
                upper_hits += 1;
                format!("{prefix}{quote}{REDACTED}{quote}")
            })
            .into_owned();
        if upper_hits > 0 {
            count += upper_hits;
            current = replaced;
        }
    }

    // 7. Named credential assignments (`api_key=`, `password:`, `secret=`, `token=`, etc.).
    {
        let snap = current.clone();
        let snap_bytes = snap.as_bytes();
        let mut cred_hits = 0usize;
        let replaced = NAMED_CRED_SECRET_RE
            .replace_all(&snap, |caps: &regex::Captures<'_>| {
                let full = caps.get(0).expect("full match");
                let prefix = &caps[1];
                let sep_m = caps.get(2).expect("sep match");
                let raw_key = &snap[full.start()..sep_m.start()];
                if is_non_secret_upper_var(raw_key) {
                    return full.as_str().to_string();
                }
                let before_sep = sep_m
                    .start()
                    .checked_sub(1)
                    .and_then(|i| snap_bytes.get(i).copied());
                let after_sep = snap_bytes.get(sep_m.end()).copied();
                if matches!(
                    before_sep,
                    Some(b':' | b'!' | b'=' | b'<' | b'>' | b'"' | b'\'')
                ) || matches!(after_sep, Some(b':' | b'='))
                {
                    return full.as_str().to_string();
                }
                let (val, quote) = if let Some(m) = caps.get(3) {
                    (m.as_str(), "'")
                } else if let Some(m) = caps.get(4) {
                    (m.as_str(), "\"")
                } else if let Some(m) = caps.get(5) {
                    (m.as_str(), "")
                } else {
                    return full.as_str().to_string();
                };
                if val == REDACTED
                    || val == "REDACTED"
                    || (quote.is_empty() && val.starts_with(REDACTED))
                {
                    return full.as_str().to_string();
                }
                if quote.is_empty() {
                    let next_b = snap_bytes.get(full.end()).copied();
                    if matches!(next_b, Some(b'(' | b'<' | b':' | b'[')) || val.contains("::") {
                        return full.as_str().to_string();
                    }
                    if is_null_or_bool_keyword(val) {
                        return full.as_str().to_string();
                    }
                    // Type annotations (`pub client_secret: SecretString`, `token: String`)
                    if sep_m.as_str() == ":"
                        && val.as_bytes()[0].is_ascii_uppercase()
                        && val.bytes().all(|b| b.is_ascii_alphabetic())
                    {
                        return full.as_str().to_string();
                    }
                    // Code variable/field references (`client(password=db_password_value)`,
                    // `cfg.Password = defaultPassword`, `Auth{Token: authToken}`,
                    // `return { token: accessToken }`, `password = supplied`).
                    let next_non_ws = snap_bytes[full.end()..]
                        .iter()
                        .copied()
                        .find(|&b| b != b' ' && b != b'\t');
                    if is_code_identifier_or_member_expr(val)
                        && val
                            .bytes()
                            .all(|b| b.is_ascii_alphabetic() || b == b'_' || b == b'.')
                    {
                        let has_mixed_case = val.bytes().any(|b| b.is_ascii_uppercase())
                            && val.bytes().any(|b| b.is_ascii_lowercase());
                        let has_spaced_eq = sep_m.as_str() == "="
                            && matches!(before_sep, Some(b' ' | b'\t'))
                            && matches!(after_sep, Some(b' ' | b'\t'));
                        if val.contains('_')
                            || val.contains('.')
                            || has_mixed_case
                            || has_spaced_eq
                            || matches!(next_non_ws, Some(b')' | b',' | b';' | b'}'))
                        {
                            return full.as_str().to_string();
                        }
                    }
                }
                cred_hits += 1;
                format!("{prefix}{quote}{REDACTED}{quote}")
            })
            .into_owned();
        if cred_hits > 0 {
            count += cred_hits;
            current = replaced;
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

/// Returns true if `text` contains any secret that [`redact_secrets`] would redact.
pub fn contains_secret(text: &str) -> bool {
    redact_secrets(text).redacted
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn canonical_redactor_preserves_safe_code_and_redacts_json_env_pem_and_urls() {
        for safe_code in [
            "let mut budget = TokenBudget::from_optional(params.budget_tokens, DEFAULT);",
            "pub budget_tokens: Option<u32>,\npub max_output_tokens: Option<u32>,\npub client_secret: SecretString,",
            "secret = config.LoadSecret()",
            "password = get_password_from_store(port)",
            "client(password=db_password_value)",
            "password = db_password_value",
            "password = supplied\ntoken = incoming\n",
            "let token = cancel_token;",
            "AuthConfig { token: auth_token }",
            "AuthConfig { token: supplied }",
            "const AUTH_TOKEN = default_token;",
            "cfg.Password = defaultPassword\nreq.Token = cfg.authToken\n",
            "Auth{Token: authToken}",
            "return { token: accessToken }",
            "this.apiKey = opts.clientSecret\n",
            "const opts = { token: undefined }",
            "def connect(password=default_password, auth_token=fallback_token):",
            "connect(token=self.auth_token, port=443)",
            "// bearer authentication and Bearer credentials",
            "This endpoint requires Bearer authentication.",
            "Supports Bearer token-based auth and Bearer Authorization.",
            "### Bearer Authentication",
            "const DEFAULT_BUDGET_TOKENS: u32 = 12000000;",
            r#"{"pass": "ok", "budget_tokens": 500, "token_type": "Bearer"}"#,
        ] {
            let r = redact_secrets(safe_code);
            assert!(
                !r.redacted && r.text == safe_code && !contains_secret(safe_code),
                "false-positive redaction altered safe code {safe_code:?} -> {:?}",
                r.text
            );
        }

        let fake_stripe = ["sk", "live", "51AbCdEfGhIjKlMnOpQrStUv"].join("_");
        let fake_akia = ["AKIA", "1234567890ABCDEF"].join("");
        let fake_ghp = ["ghp", "1234567890abcdefghij"].join("_");
        let fake_ghpat = ["github", "pat", "11ABCDEFG0123456789abcdef"].join("_");
        let fake_oa = ["sk", "proj", "1234567890abcdefghij"].join("-");
        let secrets_sample = format!(
            "\
AWS_SECRET_ACCESS_KEY = 'wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY'
DB_PASS=supersecret12345
token=eyJhbGciOiJIUzI1NiJ9.payload987654
STRIPE={fake_stripe}
DATABASE_URL=postgres://dbadmin:hunter2pass@db.internal:5432/app
id = {fake_akia}
gh1 = {fake_ghp}
gh2 = {fake_ghpat}
oa = {fake_oa}
auth = Bearer shortTok98765
json_creds = {{\"password\": \"MADE-UP-VALUE\", \"api_key\": \"json_key_val\", \"secret\": \"s3cr3t\", \"token\": \"tok_json_1\"}}
const APIKey = \"MADE-UP-VALUE\"
def connect(password=\"MADE-UP-VALUE\"):
password: supersecretalpha
"
        );
        let res = redact_secrets(&secrets_sample);
        assert!(res.redacted);
        for forbidden in [
            "wJalrXUtnFEMI",
            "supersecret12345",
            "eyJhbGciOiJIUzI1NiJ9",
            fake_stripe.as_str(),
            "hunter2pass",
            fake_akia.as_str(),
            fake_ghp.as_str(),
            fake_ghpat.as_str(),
            fake_oa.as_str(),
            "shortTok98765",
            "MADE-UP-VALUE",
            "json_key_val",
            "s3cr3t",
            "tok_json_1",
            "supersecretalpha",
        ] {
            assert!(
                !res.text.contains(forbidden),
                "secret {forbidden:?} leaked in redact_secrets: {}",
                res.text
            );
        }
        assert!(!contains_secret(&res.text));

        let pem_then_log = "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA0Z3VS5JJcds3xfn/ygWyF8PbnGy0AHB7MhgHcTz6sE2I2yPB\n2026-12-25 03:00:00 ERROR server failed";
        let pem_red = redact_secrets(pem_then_log);
        assert!(
            pem_red.redacted
                && !pem_red.text.contains("MIIEpAIBAAKCAQEA")
                && pem_red
                    .text
                    .contains("2026-12-25 03:00:00 ERROR server failed"),
            "truncated PEM redaction swallowed subsequent log line: {:?}",
            pem_red.text
        );
    }

    #[test]
    fn is_denied_secret_path_covers_dotenv_env_suffix_and_keys_case_insensitively() {
        for denied in [
            ".env",
            ".ENV",
            ".env.local",
            ".env.production",
            "config/prod.env",
            "deploy/STAGING.ENV",
            "sub/.env/file.txt",
            "tls/cert.pem",
            "tls/SERVER.KEY",
            "ssh/id_rsa",
            "ssh/id_rsa.pub",
            "ssh/ID_ED25519",
            "ssh/id_ed25519_deploy",
        ] {
            assert!(
                is_denied_secret_path(Path::new(denied)),
                "expected {denied:?} to be denied"
            );
        }

        for allowed in [
            "src/env.rs",
            "internal/env_loader.go",
            "docs/environment.md",
            "src/key_ring.py",
            "pkg/pem_parser.go",
            ".aira/config",
        ] {
            assert!(
                !is_denied_secret_path(Path::new(allowed)),
                "expected {allowed:?} to be allowed"
            );
        }
    }
}
