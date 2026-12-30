//! The one place that decides what `aira-intel` hides: which names look like credentials,
//! which text is masked, and which files are never opened. Every other crate calls this module.
//!
//! Masking is best effort. It recognises these shapes, and only these:
//!
//! - private key blocks, including a slice cut out of the middle of one ([`redact_slice`]);
//! - `key separator value` on one line, where [`is_credential_key`] says the key names a
//!   credential and the separator is `=`, `:` or `:=`;
//! - `scheme://user:password@host` URLs, tokens with a well-known prefix, `Bearer` tokens and
//!   `Authorization: Basic` headers;
//! - in parsed data ([`redact_json_value`]), every string and number below a credential key.
//!
//! It does **not** find a secret under a name that does not look like one, a literal passed to a
//! function (`connect("...")`, `Secret::new("...")`), a list or a block after a credential key in
//! plain text, a value that continues on another line, XML element text, or anything encoded. Other
//! forms than `key separator value` are not read either: `key => value`, a comparison
//! (`password == "..."`), `#define API_KEY "..."`, `char password[] = "..."`. The names `pass`,
//! `auth`, `secret_id` and `session_key` do not count as credentials. Of a private key without an END
//! line only plain lines of base64 below the BEGIN line are found, not quoted ones.
//!
//! An unquoted value ends at the first white space, so the rest of an unquoted pass phrase that
//! contains spaces stays visible. After `:` a first word of fewer than 8 letters with more words
//! behind it is taken for prose and stays visible too (`password: hunter two`). In source code an
//! unquoted value without a digit is taken for a name in most positions and stays visible, also in a
//! comment. `redacted: false` therefore means "none of the known shapes was found", never "this text
//! holds no secret".

use std::borrow::Cow;
use std::path::{Component, Path};
use std::sync::LazyLock;

use regex::Regex;
use serde_json::Value;

const REDACTED: &str = "[REDACTED]";

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct RedactionResult {
    pub text: String,
    pub redacted: bool,
    pub count: usize,
}

/// How to read an unquoted value after a credential key.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TextKind {
    /// A programming language in which an unquoted word is a variable, a type or a call, so
    /// `password = supplied` stays readable. Literals are quoted there.
    Source,
    /// Everything else: settings files, documents, logs, shell. An unquoted word is the value.
    Text,
}

impl TextKind {
    pub fn from_path(path: &str) -> Self {
        match lower_extension(path).as_str() {
            "rs" | "go" | "py" | "pyi" | "js" | "jsx" | "mjs" | "cjs" | "ts" | "tsx" | "mts"
            | "cts" | "vue" | "svelte" | "java" | "kt" | "kts" | "scala" | "groovy" | "c" | "h"
            | "cc" | "cpp" | "cxx" | "hh" | "hpp" | "cs" | "rb" | "php" | "pl" | "pm" | "swift"
            | "m" | "mm" | "lua" | "dart" | "ex" | "exs" | "zig" | "tf" | "hcl" => Self::Source,
            _ => Self::Text,
        }
    }
}

fn lower_extension(path: &str) -> String {
    Path::new(path)
        .extension()
        .map(|e| e.to_string_lossy().to_ascii_lowercase())
        .unwrap_or_default()
}

// ---------------------------------------------------------------------------------------------
// Which names look like credentials
// ---------------------------------------------------------------------------------------------

/// Credential nouns that are recognised anywhere in a key, with or without word separators
/// (`dbpassword`, `API_KEY`, `awsSecretAccessKey`).
const CREDENTIAL_NOUNS: &str =
    "password passwd passphrase credential apikey secretkey accesskey privatekey encryptionkey \
    signingkey masterkey";

/// A key that ends in one of these describes a credential and does not hold it
/// (`token_count`, `password_file`, `secretName`).
const DESCRIPTION_WORDS: &str =
    "age algorithm at attempts audience budget count counts description dir disabled enabled end \
    endpoint env error errors estimate exists expiration expired expires expiry field fields \
    file files format header helper hint id ids index issuer kind label len length limit limits \
    manager max message min missing mode name names offset pct path paths pattern policy present \
    prompt provider ref regex remaining required scheme scope scopes seconds size source start \
    state status store total ttl type types uri url usage used valid version";

/// `<word>_pass` that is a step or a verdict and not a password, and words that end in "pass".
const NOT_A_PASSWORD: &str =
    "all bypass compass depth did encompass false fast final first full gate last multi must next \
    num one opt render review second should single slow test tests third two will xpass";

/// Splits `db_password`, `dbPassword`, `DB-PASSWORD` and `DBPassword` into the same words.
/// Digits separate words and are dropped.
fn key_words(key: &str) -> Vec<String> {
    let chars: Vec<char> = key.chars().collect();
    let mut words = vec![String::new()];
    for (i, &c) in chars.iter().enumerate() {
        if !c.is_alphabetic() {
            words.push(String::new());
            continue;
        }
        let after_lower = i > 0 && chars[i - 1].is_lowercase();
        let before_lower = chars.get(i + 1).is_some_and(|n| n.is_lowercase());
        let after_upper = i > 0 && chars[i - 1].is_uppercase();
        if c.is_uppercase() && (after_lower || (after_upper && before_lower)) {
            words.push(String::new());
        }
        if let Some(word) = words.last_mut() {
            word.extend(c.to_lowercase());
        }
    }
    words.retain(|w| !w.is_empty());
    words
}

/// Says whether a key, in any spelling, names a credential whose value must be masked. The text
/// masker and the structured masker both ask this function and nothing else.
///
/// It errs towards masking: a credential noun anywhere in the name is enough, unless the name ends
/// in a word that describes the credential (`token_count`). Of a dotted name only the last part
/// counts, so `spring.datasource.password` is a credential and `secret.go` is not. `tokens` alone
/// is a quantity here, because this tool reports token budgets everywhere.
fn is_credential_key(raw_key: &str) -> bool {
    let key = raw_key.trim().trim_matches(['"', '\'', '`']);
    let key = key.rsplit('.').next().unwrap_or(key);
    if matches!(key, "PWD" | "OLDPWD") {
        return false; // the shell's working directory
    }
    let words = key_words(key);
    let listed = |list: &str, word: &str| list.split_whitespace().any(|entry| entry == word);
    let joined = words.concat();
    let names_one = CREDENTIAL_NOUNS
        .split_whitespace()
        .any(|noun| joined.contains(noun))
        || words.iter().enumerate().any(|(i, word)| {
            let before = i.checked_sub(1).map(|p| words[p].as_str());
            match word.as_str() {
                "secrets" | "pwd" => true,
                "tokens" => matches!(before, Some("access" | "refresh" | "auth" | "bearer")),
                "pass" => {
                    i + 1 == words.len() && before.is_some_and(|b| !listed(NOT_A_PASSWORD, b))
                }
                w => {
                    w.ends_with("secret")
                        || w.ends_with("token")
                        || (w.ends_with("pass") && !listed(NOT_A_PASSWORD, w))
                }
            }
        });
    names_one
        && words
            .last()
            .is_some_and(|last| !listed(DESCRIPTION_WORDS, last))
}

/// Masks parsed data by key: every string and number below a credential key, at any depth. Other
/// strings go through [`redact_secrets`]. `true`, `false` and `null` stay, they hold no secret.
pub fn redact_json_value(key: Option<&str>, value: Value) -> Value {
    if key.is_some_and(is_credential_key) {
        return mask_scalars(value);
    }
    match value {
        Value::String(s) => Value::String(redact_secrets_str(&s)),
        Value::Array(items) => items
            .into_iter()
            .map(|item| redact_json_value(None, item))
            .collect(),
        Value::Object(map) => map
            .into_iter()
            .map(|(k, v)| {
                let masked = redact_json_value(Some(&k), v);
                (k, masked)
            })
            .collect(),
        other => other,
    }
}

fn mask_scalars(value: Value) -> Value {
    match value {
        Value::String(s) if s.trim().is_empty() => Value::String(s),
        Value::String(_) | Value::Number(_) => Value::String(REDACTED.to_string()),
        Value::Array(items) => items.into_iter().map(mask_scalars).collect(),
        Value::Object(map) => map.into_iter().map(|(k, v)| (k, mask_scalars(v))).collect(),
        other => other,
    }
}

// ---------------------------------------------------------------------------------------------
// Which files are never opened
// ---------------------------------------------------------------------------------------------

/// Returns `true` if `path` names a file that must never be opened, indexed or sliced because its
/// name says it holds secrets. `.env`, `*.env`, `*.pem` and `*.key` count anywhere in the path; the
/// other names count as the file name only. Case is ignored, and a backup suffix (`.bak`, `~`) does
/// not hide a name. A program or document that is only named after a key (`id_rsa_test.go`) is an
/// ordinary file.
pub fn is_denied_secret_path(path: &Path) -> bool {
    let names: Vec<String> = path
        .components()
        .filter_map(|c| match c {
            Component::Normal(name) => Some(without_backup_suffix(&name.to_string_lossy())),
            _ => None,
        })
        .collect();
    let anywhere = names.iter().any(|n| {
        n == ".env"
            || n.starts_with(".env.")
            || n.ends_with(".env")
            || n.ends_with(".pem")
            || n.ends_with(".key")
    });
    let Some((name, parents)) = names.split_last() else {
        return false;
    };
    anywhere
        || is_secret_file_name(name)
        || parents.last().is_some_and(|parent| {
            matches!(
                (parent.as_str(), name.as_str()),
                (".aws", "credentials") | (".kube", "config") | (".docker", "config.json")
            )
        })
}

fn without_backup_suffix(name: &str) -> String {
    let mut name = name.to_ascii_lowercase();
    while let Some(shorter) = ["~", ".bak", ".backup", ".old", ".orig", ".save", ".swp"]
        .iter()
        .find_map(|suffix| name.strip_suffix(suffix))
        .filter(|shorter| !shorter.is_empty())
    {
        name = shorter.to_string();
    }
    name
}

fn is_secret_file_name(name: &str) -> bool {
    let ext = lower_extension(name);
    match name {
        ".envrc" | ".netrc" | "_netrc" | ".npmrc" | ".pypirc" | ".pgpass" | ".my.cnf"
        | ".git-credentials" | ".htpasswd" | ".dockercfg" => return true,
        _ => {}
    }
    match ext.as_str() {
        "tfvars" | "tfstate" | "p12" | "pfx" | "ppk" | "jks" | "keystore" => return true,
        "json" => {
            let stem = name.trim_end_matches(".json").replace('_', "-");
            if name.ends_with(".tfvars.json")
                || stem.ends_with("credentials")
                || stem.starts_with("service-account")
                || stem.starts_with("client-secret")
            {
                return true;
            }
        }
        _ => {}
    }
    let named_after_key = ["id_rsa", "id_dsa", "id_ecdsa", "id_ed25519"]
        .iter()
        .filter_map(|base| name.strip_prefix(base))
        .any(|rest| !rest.starts_with(|c: char| c.is_ascii_alphanumeric()));
    let program_or_document = TextKind::from_path(name) == TextKind::Source
        || matches!(ext.as_str(), "sh" | "bash" | "md" | "markdown" | "rst");
    named_after_key && !program_or_document
}

// ---------------------------------------------------------------------------------------------
// Which text is masked
// ---------------------------------------------------------------------------------------------

/// Masks `text` of unknown origin (a log, a message, a document) as [`TextKind::Text`].
pub fn redact_secrets(text: &str) -> RedactionResult {
    redact_as(text, TextKind::Text)
}

/// Masks the shapes listed at the top of this module. Use [`redact_slice`] for lines of a file.
pub fn redact_as(text: &str, kind: TextKind) -> RedactionResult {
    let (text, keys) = mask_private_keys(text);
    let (text, urls) = mask_url_passwords(&text);
    let (text, values) = mask_credential_values(&text, kind);
    let (text, tokens) = mask_known_tokens(&text);
    let (text, bearers) = mask_bearer_tokens(&text);
    let count = keys + urls + values + tokens + bearers;
    RedactionResult {
        text,
        redacted: count > 0,
        count,
    }
}

/// Cuts lines `start..=end` (1-based) out of the whole file `content` and masks them, returning the
/// result and the last line number present. Private keys are masked before the cut, so a slice that
/// begins inside one shows no key body. `None` if the range is empty or starts past the end.
pub fn redact_slice(
    path: &str,
    content: &str,
    start: u32,
    end: u32,
) -> Option<(RedactionResult, u32)> {
    if start == 0 || end < start {
        return None;
    }
    let (from, count) = (start as usize - 1, (end - start) as usize + 1);
    // Masking keeps the number of lines, so the line numbers still fit.
    let (masked, _) = mask_private_keys(content);
    let lines: Vec<&str> = masked.lines().skip(from).take(count).collect();
    if lines.is_empty() {
        return None;
    }
    let last_line = start + lines.len() as u32 - 1;
    let mut result = redact_as(&lines.join("\n"), TextKind::from_path(path));
    if !content.lines().skip(from).take(count).eq(lines) {
        result.count += 1;
        result.redacted = true;
    }
    Some((result, last_line))
}

/// Convenience wrapper returning only the masked string.
pub fn redact_secrets_str(text: &str) -> String {
    redact_secrets(text).text
}

#[cfg(test)]
fn contains_secret(text: &str) -> bool {
    redact_secrets(text).redacted
}

// Private keys ----------------------------------------------------------------------------------

/// The start of a key, or the last lines of one whose start was cut off.
static KEY_START_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"(?m)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|(?:^[ \t]*[A-Za-z0-9+/=]{8,}[ \t]*\r?\n)+[ \t]*-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----",
    )
    .expect("valid key start regex")
});

static KEY_END_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----").expect("valid key end regex")
});

/// What follows the BEGIN line of a key with no END line: headers, then lines of base64.
static KEY_BODY_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"\A(?:(?:\r?\n(?:Proc-Type|DEK-Info):[^\r\n]*)+(?:\r?\n[ \t]*)?)?(?:(?:\r?\n|(?:\\r)?\\n)[ \t]*[A-Za-z0-9+/=]{8,})*",
    )
    .expect("valid key body regex")
});

static BASE64_RUN_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"[A-Za-z0-9+/=]{16,}").expect("valid base64 run regex"));

/// Replaces every line of a private key by the marker, keeping the number of lines.
fn mask_private_keys(text: &str) -> (Cow<'_, str>, usize) {
    if !text.contains("PRIVATE KEY") {
        return (Cow::Borrowed(text), 0);
    }
    let mut out = String::with_capacity(text.len());
    let (mut last, mut count) = (0, 0);
    while let Some(start) = KEY_START_RE.find_at(text, last) {
        let mut end = start.end();
        if start.as_str().starts_with("-----BEGIN") {
            let closing = KEY_END_RE
                .find_at(text, end)
                .filter(|m| is_key_material(&text[end..m.start()]));
            end = match closing {
                Some(m) => m.end(),
                None => end + KEY_BODY_RE.find(&text[end..]).map_or(0, |m| m.end()),
            };
        }
        out.push_str(&text[last..start.start()]);
        let lines = text[start.start()..end].split('\n').map(|line| {
            if line.trim().is_empty() {
                ""
            } else {
                REDACTED
            }
        });
        out.push_str(&lines.collect::<Vec<_>>().join("\n"));
        last = end;
        count += 1;
    }
    out.push_str(&text[last..]);
    (Cow::Owned(out), count)
}

/// Tells a key between its BEGIN and END lines from program text that merely mentions both.
fn is_key_material(between: &str) -> bool {
    let lines: Vec<&str> = between.lines().filter(|l| !l.trim().is_empty()).collect();
    let encoded = lines.iter().filter(|l| BASE64_RUN_RE.is_match(l)).count();
    let short = lines.len() <= 4 && !between.contains('(');
    !between.contains("-----BEGIN") && (short || encoded * 2 >= lines.len())
}

// URLs, known tokens, bearer headers --------------------------------------------------------------

/// `scheme://user:password@host`. The user may be empty (Redis). The password ends at the `@` that
/// is followed by a whole host, so it may contain `@` and `/`. A user does not begin with `[`: that
/// is an IPv6 host.
static URL_PASSWORD_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"(\b[A-Za-z][A-Za-z0-9+.-]*://)((?:[^:\s/@'"`\[][^:\s/@'"`]*)?:([^\s'"`]+?))(@[^\s'"`/@?#]*(?:[\s'"`/?#]|$))"#,
    )
    .expect("valid URL password regex")
});

/// `host:8080/...@...` is a port and a path, not a password, and `file://C:/...` is a drive.
static URL_PORT_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^\d{1,5}[/?#]").expect("valid URL port regex"));

fn mask_url_passwords(text: &str) -> (String, usize) {
    let mut count = 0;
    let masked = URL_PASSWORD_RE.replace_all(text, |caps: &regex::Captures<'_>| {
        if URL_PORT_RE.is_match(&caps[3]) || caps[1].eq_ignore_ascii_case("file://") {
            return caps[0].to_string();
        }
        count += 1;
        format!("{}{REDACTED}{}", &caps[1], &caps[4])
    });
    (masked.into_owned(), count)
}

static KNOWN_TOKEN_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"\b(?:(?:AKIA|ASIA)[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{16,}|sk-ant-[A-Za-z0-9_-]{16,}|sk-(?:proj-|live-|test-)?[A-Za-z0-9_-]{16,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{10,}|xox[baprs]-[A-Za-z0-9-]{10,})\b",
    )
    .expect("valid known token regex")
});

fn mask_known_tokens(text: &str) -> (String, usize) {
    let mut count = 0;
    let masked = KNOWN_TOKEN_RE.replace_all(text, |_: &regex::Captures<'_>| {
        count += 1;
        REDACTED
    });
    (masked.into_owned(), count)
}

static BEARER_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"(?i)(\bBearer[ \t]+|\bAuthorization["'\\]*[ \t]*[:=][ \t]*["'\\]*Basic[ \t]+)([A-Za-z0-9._~+/=-]{8,})"#,
    )
    .expect("valid bearer regex")
});

fn mask_bearer_tokens(text: &str) -> (String, usize) {
    let mut count = 0;
    let masked = BEARER_RE.replace_all(text, |caps: &regex::Captures<'_>| {
        let core = caps[2].trim_end_matches('.');
        if !is_bearer_token_candidate(core) {
            return caps[0].to_string();
        }
        count += 1;
        format!("{}{REDACTED}{}", &caps[1], &caps[2][core.len()..])
    });
    (masked.into_owned(), count)
}

/// Keeps prose such as "Bearer authentication." and "Bearer token-based auth".
fn is_bearer_token_candidate(core: &str) -> bool {
    let hyphenated_prose = core.contains('-')
        && core.split('-').all(|word| {
            word.bytes().all(|b| b.is_ascii_alphabetic())
                && word.bytes().skip(1).all(|b| b.is_ascii_lowercase())
        });
    if core.len() < 8 || hyphenated_prose {
        return false;
    }
    core.len() >= 24
        || core.bytes().any(|b| !b.is_ascii_alphabetic() && b != b'-')
        || (core.len() >= 12
            && core.bytes().skip(1).any(|b| b.is_ascii_uppercase())
            && core.bytes().any(|b| b.is_ascii_lowercase()))
}

// `key separator value` ---------------------------------------------------------------------------

/// Any key and its separator. The key may be quoted, also inside another string (`\"key\"`),
/// indexed (`env["KEY"]`), bold in Markdown (`**Key:**`), or followed by Go's `string`.
static KEY_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"([A-Za-z_][A-Za-z0-9_.-]*)(?:\\*["'`])?\]?\*{0,2}(?:[ \t]+string)?[ \t]*(:=|:|=)\*{0,2}[ \t]*"#,
    )
    .expect("valid key regex")
});

/// A type between `:` and `=` (`password: &str = `), so that the value is what follows.
static TYPE_ANNOTATION_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#"\A[&*A-Za-z_][^=\r\n"`,;(){}]*[ \t]=[ \t]*"#).expect("valid annotation regex")
});

/// A reference to a value kept elsewhere: `$NAME`, `${name}`, `$(cmd`, `{name}`, `<name>`, `%s`.
static PLACEHOLDER_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"\A(?:\$[A-Z_][A-Z0-9_]*|\$[0-9]|\$\{[A-Za-z_][A-Za-z0-9_.]*\}|\$\(.*|\$?\{\{.*\}\}|\$?\{[A-Za-z_][A-Za-z0-9_.!:]*\}|<[A-Za-z][A-Za-z0-9_ .|-]*>?|%\([A-Za-z_]+\)[a-z]|%[-+#0-9.]*[A-Za-z]|%[A-Z_]+%)\z",
    )
    .expect("valid placeholder regex")
});

/// Words that stand in the place of a value and say that there is none, or what type it has.
static NO_VALUE_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"(?i)\A(?:null|none|nil|undefined|true|false|&?str|string|bytes|text|int|integer|number|bool|boolean|required|optional)[.?]?\z",
    )
    .expect("valid no-value regex")
});

/// The start of an unquoted word in source code that could be a literal secret.
static SOURCE_WORD_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"\A[A-Za-z0-9._~+/][A-Za-z0-9._~+/=@%-]{7,}").expect("valid source word regex")
});

static SOURCE_STRING_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r##"\A(?:[bBrRfFuUL]{1,2}#{0,3}["'`]|[@$&]")"##).expect("valid string prefix regex")
});

const CLOSERS: [char; 8] = [',', ';', ')', '}', ']', '"', '\'', '`'];

fn mask_credential_values(text: &str, kind: TextKind) -> (String, usize) {
    let mut out = String::with_capacity(text.len());
    let (mut last, mut count, mut pos, mut line_end) = (0, 0, 0, 0);
    let mut quotes = QuoteTracker::default();
    while let Some(caps) = KEY_RE.captures_at(text, pos) {
        let (whole, key, separator) = match (caps.get(0), caps.get(1), caps.get(2)) {
            (Some(whole), Some(key), Some(separator)) => (whole, key, separator),
            _ => break,
        };
        pos = whole.end();
        let between = &text[key.end()..separator.start()];
        // `[Token]: https://...` defines a link in Markdown.
        let link = separator.as_str() == ":" && between.ends_with(']');
        if link || !is_credential_key(key.as_str()) {
            continue;
        }
        // A quoted key starts a pair of its own, whatever string surrounds it (JSON in a literal).
        let quoted_key = text[..key.start()]
            .chars()
            .next_back()
            .filter(|q| matches!(q, '"' | '\'' | '`'))
            .is_some_and(|q| between.trim_start_matches('\\').starts_with(q));
        let place = ValuePlace {
            spaced: between.ends_with([' ', '\t']),
            separator: separator.as_str(),
            open_quote: quotes.open_at(text, key.start()).filter(|_| !quoted_key),
            environment_name: !key.as_str().bytes().any(|b| b.is_ascii_lowercase()),
        };
        if line_end < pos {
            line_end = text[pos..]
                .find(['\n', '\r'])
                .map_or(text.len(), |i| pos + i);
        }
        if let Some((start, end)) = secret_span(&text[pos..line_end], &place, kind) {
            out.push_str(&text[last..pos + start]);
            out.push_str(REDACTED);
            last = pos + end;
            pos = last;
            count += 1;
        }
    }
    out.push_str(&text[last..]);
    (out, count)
}

struct ValuePlace<'a> {
    separator: &'a str,
    /// White space stands before the separator.
    spaced: bool,
    /// The string that the key itself is part of.
    open_quote: Option<char>,
    environment_name: bool,
}

/// Finds the secret in `line`, which starts right after a credential key and its separator.
/// Returns its byte range without the quotes, or `None` if no secret stands there.
fn secret_span(line: &str, place: &ValuePlace<'_>, kind: TextKind) -> Option<(usize, usize)> {
    // `==`, `=>`, `=~` and `::` are not assignments.
    let operator = match place.separator {
        "=" => line.starts_with(['=', '>', '~']),
        _ => line.starts_with(':'),
    };
    if operator {
        return None;
    }
    // Inside a string (`"password=..."`), and after `NAME=`, source code holds plain text.
    let in_string = place.open_quote.is_some();
    let source = kind == TextKind::Source
        && !in_string
        && !(place.environment_name && place.separator == "=" && !place.spaced);

    if place.separator == ":" {
        if let Some(annotation) = TYPE_ANNOTATION_RE.find(line) {
            let value = &line[annotation.end()..];
            if source || value.starts_with(['"', '\'', '`']) {
                let assigned = ValuePlace {
                    separator: "=",
                    spaced: true,
                    ..*place
                };
                return secret_span(value, &assigned, kind)
                    .map(|(s, e)| (annotation.end() + s, annotation.end() + e));
            }
        }
    }

    let prefix = match SOURCE_STRING_RE.find(line) {
        Some(m) if source => m.end() - 1,
        _ => 0,
    };
    if let Some((start, end)) = quoted_value(&line[prefix..], place.open_quote) {
        let value = line[prefix + start..prefix + end].trim();
        let is_secret = value.contains(char::is_alphanumeric)
            && !matches!(value, REDACTED | "REDACTED")
            && !PLACEHOLDER_RE.is_match(value);
        return is_secret.then_some((prefix + start, prefix + end));
    }

    let end = unquoted_end(line, place.open_quote);
    let value = line[..end].trim_end_matches(CLOSERS);
    let nothing_to_hide = !value.contains(char::is_alphanumeric)
        || line[..end]
            .strip_prefix(REDACTED)
            .is_some_and(|tail| tail.trim_matches(CLOSERS).is_empty())
        || PLACEHOLDER_RE.is_match(line[..end].trim_end_matches([',', ';', '"', '\'', '`']))
        || NO_VALUE_RE.is_match(value)
        || is_bracketed(&line[..end]);
    if nothing_to_hide {
        return None;
    }
    let after = line[value.len()..].trim_start_matches([' ', '\t']);
    let is_secret = if source {
        // A name is followed by more code, or is spaced from its `=`; `# password=correcthorse` and
        // a line of settings in a multi-line string are not.
        let stands_as_text = match place.separator {
            ":" => after.is_empty(),
            _ => !place.spaced && !after.starts_with(CLOSERS),
        };
        is_source_literal(value) || (stands_as_text && is_plain_word(value))
    } else {
        // `Password: at least 12 characters` is prose; `password: hunter` alone on its line is not.
        let ends_string = place
            .open_quote
            .is_some_and(|quote| after.starts_with([quote, '\\']));
        place.separator != ":"
            || ends_string
            || after.trim_start_matches(CLOSERS).is_empty()
            || after.starts_with("# ")
            || value.chars().count() >= 8
            || value.contains(|c: char| !c.is_alphabetic())
    };
    is_secret.then_some((0, value.len()))
}

/// The contents of a quoted value at the start of `line`. A string that is not closed on the line
/// runs to its end. The quote that closes the string around the key (`"token=" + x`) opens nothing;
/// a letter right after it says that it opens one after all (a raw string).
fn quoted_value(line: &str, open_quote: Option<char>) -> Option<(usize, usize)> {
    let escapes = line.len() - line.trim_start_matches('\\').len();
    let quote = line[escapes..].chars().next()?;
    if !matches!(quote, '"' | '\'' | '`') {
        return None;
    }
    if escapes == 0 && open_quote == Some(quote) && !line[1..].starts_with(char::is_alphanumeric) {
        return None;
    }
    let single = &line[..=escapes];
    let triple = single.repeat(3);
    let delimiter = if line.starts_with(&triple) {
        &triple
    } else {
        single
    };
    let start = delimiter.len();
    let mut i = start;
    while i < line.len() {
        let tail = &line[i..];
        if tail.starts_with(delimiter) {
            // A doubled quote is a quote inside the string (YAML, SQL).
            if escapes > 0 || delimiter.len() > 1 || i == start || !tail[1..].starts_with(quote) {
                return Some((start, i));
            }
            i += 2;
        } else if escapes == 0 && tail.starts_with('\\') {
            i += 1 + tail[1..].chars().next().map_or(0, char::len_utf8);
        } else {
            i += tail.chars().next().map_or(1, char::len_utf8);
        }
    }
    Some((start, line.len()))
}

/// An unquoted value runs to white space, or to the quote or the `\n` that ends it in a string. An
/// authentication scheme takes the next word with it (`token: Bearer ...`).
fn unquoted_end(line: &str, open_quote: Option<char>) -> usize {
    let word_end = |from: usize| {
        let mut escaped = false;
        for (i, c) in line[from..].char_indices() {
            let ends_string = !escaped
                && open_quote.is_some_and(|quote| {
                    c == quote || (c == '\\' && line[from + i + 1..].starts_with(['n', 'r', 't']))
                });
            if c.is_whitespace() || ends_string {
                return from + i;
            }
            escaped = c == '\\' && !escaped;
        }
        line.len()
    };
    let end = word_end(0);
    let scheme =
        line[..end].eq_ignore_ascii_case("bearer") || line[..end].eq_ignore_ascii_case("basic");
    let next = end + (line[end..].len() - line[end..].trim_start_matches([' ', '\t']).len());
    if scheme && next > end {
        word_end(next)
    } else {
        end
    }
}

/// A list, an object or a tuple; its parts are not taken for the value.
fn is_bracketed(value: &str) -> bool {
    value.starts_with(['[', '{', '('])
        && (value.ends_with([']', '}', ')', ',']) || value.contains(['"', '\'']))
}

/// In source code a long word with a digit in it is taken for a literal (`# token=abc12345`), unless
/// it is a call, a type or a path.
fn is_source_literal(value: &str) -> bool {
    SOURCE_WORD_RE.find(value).is_some_and(|word| {
        word.as_str().contains(|c: char| c.is_ascii_digit())
            && !value[word.end()..].starts_with(['(', '<', ':', '['])
    })
}

/// A long word of one case that is not itself the name of a credential (`password=password`).
fn is_plain_word(value: &str) -> bool {
    let lower = value.bytes().all(|b| b.is_ascii_lowercase());
    let upper = value.bytes().all(|b| b.is_ascii_uppercase());
    value.len() >= 8 && (lower || upper) && !is_credential_key(value)
}

/// Follows along a line which string, if any, is open at a position. Positions must not decrease.
#[derive(Default)]
struct QuoteTracker {
    pos: usize,
    open: Option<char>,
    before: char,
}

impl QuoteTracker {
    fn open_at(&mut self, text: &str, pos: usize) -> Option<char> {
        for (i, c) in text[self.pos..pos].char_indices() {
            let escaped = self.before == '\\';
            match c {
                '\n' => self.open = None,
                '"' | '\'' | '`' if !escaped => {
                    if self.open == Some(c) {
                        self.open = None;
                    } else if self.open.is_none()
                        && !(c == '\'' && is_apostrophe(self.before, &text[self.pos + i + 1..]))
                    {
                        self.open = Some(c);
                    }
                }
                _ => {}
            }
            self.before = if escaped { ' ' } else { c };
        }
        self.pos = self.pos.max(pos);
        self.open
    }
}

/// `don't` and Rust's `&'a` and `<'a, 'b>` open no string.
fn is_apostrophe(before: char, after: &str) -> bool {
    let name = after.trim_start_matches(|c: char| c.is_ascii_alphanumeric() || c == '_');
    before.is_alphanumeric()
        || matches!(before, '&' | '<')
        || (name.len() < after.len() && name.starts_with(['>', ',']))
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
            let r = redact_as(safe_code, TextKind::Source);
            assert!(
                !r.redacted && r.text == safe_code,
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

    fn text(input: &str) -> String {
        redact_secrets(input).text
    }

    fn source(input: &str) -> String {
        redact_as(input, TextKind::Source).text
    }

    #[test]
    fn credential_keys_are_recognised_in_every_spelling() {
        for key in [
            "password",
            "db_password",
            "dbPassword",
            "DB-PASSWORD",
            "DBPassword",
            "dbpassword",
            "mysql_password",
            "smtp_password",
            "password2",
            "PASSWORD_PROD",
            "passphrase",
            "sshPassphrase",
            "passwd",
            "pwd",
            "my_secret",
            "clientSecret",
            "client_secret",
            "secrets",
            "JWT_SECRET_KEY",
            "stripe_api_key",
            "apiKey",
            "APIKey",
            "apikey",
            "x-api-key",
            "token",
            "accessToken",
            "authToken",
            "_authToken",
            "GITHUB_TOKEN",
            "accessTokens",
            "aws_secret_access_key",
            "awsSecretAccessKey",
            "privateKey",
            "encryption_key",
            "credential",
            "credentials",
            "db_pass",
            "DB_PASS",
            "dbpass",
            "STRIPE_PASS",
            "spring.datasource.password",
            "\"password\"",
        ] {
            assert!(is_credential_key(key), "{key} must be a credential key");
        }
        for key in [
            "",
            "42",
            "pass",
            "test_pass",
            "TEST_PASS",
            "first_pass",
            "bypass",
            "compass",
            "tokens",
            "budget_tokens",
            "maxOutputTokens",
            "TOKEN_BUDGET",
            "token_count",
            "tokenCount",
            "token_type",
            "tokenizer",
            "secret_name",
            "passwordFile",
            "password_policy",
            "secretary",
            "secret.go",
            "token.rs",
            "key",
            "primary_key",
            "public_key",
            "PWD",
            "OLDPWD",
            "author",
            "keyboard",
        ] {
            assert!(
                !is_credential_key(key),
                "{key} must not be a credential key"
            );
        }
    }

    #[test]
    fn prefixed_keys_and_go_short_assignment_are_masked() {
        for (input, want) in [
            (
                "db_password = \"made-up-1\"",
                "db_password = \"[REDACTED]\"",
            ),
            (
                "stripe_api_key = 'made-up-1'",
                "stripe_api_key = '[REDACTED]'",
            ),
            ("password := \"made-up-1\"", "password := \"[REDACTED]\""),
            ("password := `made-up-1`", "password := `[REDACTED]`"),
            (
                "var password string = \"made-up-1\"",
                "var password string = \"[REDACTED]\"",
            ),
            (
                "const API_KEY: &'static str = \"made-up-1\";",
                "const API_KEY: &'static str = \"[REDACTED]\";",
            ),
            (
                "password: str = b\"made-up-1\"",
                "password: str = b\"[REDACTED]\"",
            ),
            (
                "os.environ[\"DB_PASSWORD\"] = \"made-up-1\"",
                "os.environ[\"DB_PASSWORD\"] = \"[REDACTED]\"",
            ),
            (
                "x = r#\"{\"password\": \"made-up-1\", \"a\": 1}\"#",
                "x = r#\"{\"password\": \"[REDACTED]\", \"a\": 1}\"#",
            ),
            (
                "x = r#\"password = \"made-up-1\" \"#",
                "x = r#\"password = \"[REDACTED]\" \"#",
            ),
            (
                "let secret = \"it\\\"s made-up\";",
                "let secret = \"[REDACTED]\";",
            ),
        ] {
            assert_eq!(source(input), want);
        }
        for (input, want) in [
            (
                "db_password = \"made-up-1\"",
                "db_password = \"[REDACTED]\"",
            ),
            ("mysql_password: made-up-1", "mysql_password: [REDACTED]"),
            ("dbPassword=made-up-1", "dbPassword=[REDACTED]"),
            ("- **Password:** hunter9", "- **Password:** [REDACTED]"),
            (
                r#"{"Output":"{\"db_password\": \"made-up-1\", \"port\": 1}"}"#,
                r#"{"Output":"{\"db_password\": \"[REDACTED]\", \"port\": 1}"}"#,
            ),
        ] {
            assert_eq!(text(input), want);
        }
    }

    #[test]
    fn unquoted_words_are_values_in_text_and_names_in_source() {
        for (input, want) in [
            ("password = correcthorsebattery", "password = [REDACTED]"),
            ("password=CorrectHorseBattery", "password=[REDACTED]"),
            ("password: correct_horse_battery", "password: [REDACTED]"),
            (
                "DB_PASSWORD=correct.horse.battery",
                "DB_PASSWORD=[REDACTED]",
            ),
            ("token: AbCdEfGhIjKlMnOp", "token: [REDACTED]"),
        ] {
            assert_eq!(text(input), want);
        }
        // Text inside source: a string, and the `NAME=value` form of an environment.
        assert_eq!(
            source("run(\"login --password=correcthorsebattery now\")"),
            "run(\"login --password=[REDACTED] now\")"
        );
        assert_eq!(
            source("say(\"password: hunter\", x)"),
            "say(\"password: [REDACTED]\", x)"
        );
        assert_eq!(
            source("// start it with DB_PASSWORD=correcthorsebattery"),
            "// start it with DB_PASSWORD=[REDACTED]"
        );
        assert_eq!(
            source("# password=correcthorsebattery"),
            "# password=[REDACTED]"
        );
        assert_eq!(
            source("X = \"\"\"\npassword: correcthorsebattery\n\"\"\""),
            "X = \"\"\"\npassword: [REDACTED]\n\"\"\""
        );
        assert_eq!(
            source("# api_key=MADEUPVALUE123456"),
            "# api_key=[REDACTED]"
        );
        for path in ["a.py", "a.go", "src/a.rs", "a.TSX", "main.tf"] {
            assert_eq!(TextKind::from_path(path), TextKind::Source, "{path}");
        }
        for path in [
            "a.md", "a.yaml", "a.ini", "a.toml", "a.log", "a.sh", "Makefile",
        ] {
            assert_eq!(TextKind::from_path(path), TextKind::Text, "{path}");
        }
    }

    #[test]
    fn punctuation_and_short_values_are_masked_whole() {
        for (input, want) in [
            ("password=ab$cdefgh1", "password=[REDACTED]"),
            ("password=$ecretvalue", "password=[REDACTED]"),
            ("password=abcdefgh1!TAILSECRET9", "password=[REDACTED]"),
            ("password=abc'def,x&y=z", "password=[REDACTED]"),
            ("password=x9", "password=[REDACTED]"),
            ("password: hunter\nnext", "password: [REDACTED]\nnext"),
            ("password: hunter # prod", "password: [REDACTED] # prod"),
            (
                "Authorization: Basic TUFERS1VUDpWQUxVRQ==",
                "Authorization: Basic [REDACTED]",
            ),
            (
                r#"{"Authorization": "Basic TUFERS1VUDpWQUxVRQ=="}"#,
                r#"{"Authorization": "Basic [REDACTED]"}"#,
            ),
            ("password=\"ab1\"", "password=\"[REDACTED]\""),
            ("password='it''s made-up'", "password='[REDACTED]'"),
            ("password=abcdefgh(1", "password=[REDACTED]"),
            ("password=abcdefgh:1", "password=[REDACTED]"),
            (
                "x = \"password: ab1\\nport: 5\"",
                "x = \"password: [REDACTED]\\nport: 5\"",
            ),
            ("password=`made-up-1`", "password=`[REDACTED]`"),
            ("{\"password\": 12345678}", "{\"password\": [REDACTED]}"),
            ("url?token=abc12&x", "url?token=[REDACTED]"),
            ("token: Bearer made-up-1", "token: [REDACTED]"),
            (
                "say 'password=ab1' twice",
                "say 'password=[REDACTED]' twice",
            ),
            ("password=\"never closed", "password=\"[REDACTED]"),
        ] {
            let r = redact_secrets(input);
            assert_eq!(r.text, want);
            assert!(r.redacted);
            assert!(!contains_secret(&r.text), "not stable: {:?}", r.text);
        }
        for (input, want) in [
            ("redis://:made-up@h:1/0", "redis://[REDACTED]@h:1/0"),
            ("postgres://u:pa/ss@h/db", "postgres://[REDACTED]@h/db"),
            (
                "postgres://u:p@ss@h/db?a=b@c",
                "postgres://[REDACTED]@h/db?a=b@c",
            ),
            ("mssql://u:made-up@h", "mssql://[REDACTED]@h"),
        ] {
            assert_eq!(text(input), want);
        }
    }

    #[test]
    fn references_types_prose_and_source_code_stay_readable() {
        for input in [
            "password=$DB_PASSWORD",
            "password: ${DB_PASSWORD}",
            "password: \"${DB_PASSWORD}\"",
            "password: {{ .Values.password }}",
            "token: ${{ secrets.DEPLOY }}",
            "token=<your-token>",
            "token=%s password=%(password)s",
            "token: %#v",
            "msg = \"unknown token: lane reason\"",
            "unknown token: lane #3",
            "[`TokenStream`]: https://example.com/doc.html",
            "fn hash(password: &str, salt: &str)",
            "password=",
            "password: \"\"",
            "password: ********",
            "password: null",
            "token: string",
            "Password: at least 12 characters",
            "The secret: never print it.",
            "if password == \"\" || token != other",
            "internal/secret.go:12:3: undefined: x",
            "internal/secret.go: handles rotation",
            "3 tokens: 1200, gate_pass: clean",
            "http://localhost:8080/path/@scope/pkg",
            "https://example.com/@user",
            "http://[::1]:8080/a@b",
            "file://C:/src/node_modules/@types/x",
            "Authorization: Basic authentication is off",
        ] {
            assert_eq!(text(input), input);
        }
        for input in [
            "db_password := os.Getenv(\"DB_PASSWORD\")",
            "user_token = make_token(user2, port=443)",
            "let apiKey = config.apiKey;",
            "fn login<'a>(password: SecretBox, token: &'a str) {}",
            "fn login<'a, 'b>(password: SecretBox) {}",
            "password: HashMap<String, u32>,",
            "token := []byte(raw)",
            "Token::Password => \"password\",",
            "f\"token={self.token} password={password!r}\"",
            "url = \"x?token=\" + token + \"&y\"",
            "secret_file = \"/run/secrets/db\"",
            "f(\n    password=password\n)",
            ":param token: REQUIRED.  The token to revoke.",
            "token = parts[0]",
            "if not password: raise ValueError(1234567890)",
        ] {
            assert_eq!(source(input), input);
        }
    }

    /// The BEGIN or END line of a made-up key.
    fn marker(which: &str) -> String {
        format!("-----{which} RSA PRIVATE KEY-----")
    }

    #[test]
    fn a_slice_inside_a_private_key_shows_no_key_body() {
        let body = "FAKEKEYBODY".repeat(4);
        let (begin, end) = (marker("BEGIN"), marker("END"));
        let file =
            format!("a = 1\nk = `\n{begin}\n{body}\n{body}\n{body}\nFAKE\n{end}\n`\nb = 2\n");
        for start in 1..=8 {
            let (r, last) = redact_slice("t/fixture.py", &file, start, start + 1).unwrap();
            assert!(!r.text.contains("FAKE"), "line {start}: {:?}", r.text);
            assert_eq!(last, start + 1);
            assert_eq!(r.text.lines().count(), 2);
            assert_eq!(r.redacted, start >= 2, "line {start}");
        }
        let (tail, last) = redact_slice("t/fixture.py", &file, 9, 99).unwrap();
        assert_eq!(
            (tail.text.as_str(), tail.redacted, last),
            ("`\nb = 2", false, 10)
        );
        assert!(redact_slice("t/fixture.py", &file, 11, 12).is_none());
        assert!(redact_slice("t/fixture.py", &file, 0, 1).is_none());

        // Without the file: the lines above an END line are the key.
        assert_eq!(
            text(&format!("{body}\n{body}\n{end}\nafter")),
            "[REDACTED]\n[REDACTED]\n[REDACTED]\nafter"
        );
    }

    #[test]
    fn code_that_mentions_both_key_markers_is_not_swallowed() {
        let code = format!(
            "begin := \"{}\"\n{}end := \"{}\"\n",
            marker("BEGIN"),
            "\tx := f(y)\n".repeat(20),
            marker("END")
        );
        assert_eq!(source(&code).matches("x := f(y)").count(), 20);
    }

    #[test]
    fn structured_values_are_masked_by_key() {
        let masked = redact_json_value(
            None,
            serde_json::json!({
                "clientSecret": "made-up", "api_key": 123, "passwords": ["made-up", 4],
                "credentials": {"user": "made-up", "active": true},
                "note": "password=made-up", "tokenCount": 5, "password": null, "secret": ""
            }),
        );
        assert_eq!(
            masked,
            serde_json::json!({
                "clientSecret": "[REDACTED]", "api_key": "[REDACTED]",
                "passwords": ["[REDACTED]", "[REDACTED]"],
                "credentials": {"user": "[REDACTED]", "active": true},
                "note": "password=[REDACTED]", "tokenCount": 5, "password": null, "secret": ""
            })
        );
    }

    #[test]
    fn secret_file_names_are_denied_and_files_named_after_a_key_are_not() {
        for denied in [
            "terraform.tfvars",
            "prod.tfvars.json",
            ".netrc",
            ".npmrc",
            ".pgpass",
            ".pypirc",
            ".git-credentials",
            "credentials.json",
            "gcp-credentials.json",
            ".aws/credentials",
            "service-account.json",
            "service_account_prod.json",
            "key.p12",
            "x.jks",
            "ssh/id_ecdsa",
            "ssh/id_dsa",
            "ssh/id_rsa.bak",
            "ssh/id_rsa_deploy",
            "id_ed25519.pub",
            "prod.env.bak",
            "server.key.old",
            ".envrc",
            "home/.NETRC~",
            "terraform.tfstate",
            "terraform.tfstate.backup",
            "client_secret_123.json",
            "putty.ppk",
            "home/.kube/config",
            "home/.docker/config.json",
        ] {
            assert!(
                is_denied_secret_path(Path::new(denied)),
                "{denied} must be denied"
            );
        }
        for allowed in [
            "ssh/id_rsa_test.go",
            "src/id_ed25519.rs",
            "docs/id_rsa_rotation.md",
            "bin/id_rsa_setup.sh",
            "id_rsa_fix/main.go",
            "src/id_rsax",
            "credentials.go",
            "docs/credentials.md",
            "deploy/service-account.yaml",
            "src/npmrc.ts",
            "deploy/config.json",
            "src/tfstate.go",
        ] {
            assert!(
                !is_denied_secret_path(Path::new(allowed)),
                "{allowed} must be allowed"
            );
        }
    }
}
