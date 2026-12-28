//! `.aira/config` loader and `entry-v1` / schema-1 ledger file parser.

use std::collections::BTreeMap;
use std::fs;
use std::path::Path;
use std::sync::LazyLock;

use intel_proto::{redact_json_value, redact_secrets_str, AiraConfigSubset, LedgerRecord};
use regex::Regex;
use serde_json::Value;
use sha2::{Digest, Sha256};

use crate::StoreError;

static ENTRY_FILENAME_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^([A-Z]{2,}-[1-9][0-9]*[a-z]?)\.md$").expect("valid entry re"));

static BOLD_TITLE_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"\*\*(.+?)\*\*").expect("valid bold title re"));

/// Loads `.aira/config` from `worktree_dir` if present; otherwise returns default config.
pub fn load_aira_config(worktree_dir: &Path) -> AiraConfigSubset {
    try_load_aira_config(worktree_dir)
        .map(|(cfg, _)| cfg)
        .unwrap_or_default()
}

/// Strictly loads `.aira/config` alongside its SHA-256 content hash.
/// Returns `Ok((default, [0; 32]))` when `.aira/config` does not exist, and
/// `Err(StoreError::Backend(...))` when the file exists but contains invalid JSON.
pub fn try_load_aira_config(
    worktree_dir: &Path,
) -> Result<(AiraConfigSubset, [u8; 32]), StoreError> {
    let cfg_path = worktree_dir.join(".aira").join("config");
    if !cfg_path.is_file() {
        return Ok((AiraConfigSubset::default(), [0u8; 32]));
    }
    let bytes = fs::read(&cfg_path)?;
    parse_aira_config_bytes(&bytes, &cfg_path.display().to_string())
}

/// Loads `.aira/config` pinned to `<rev>:.aira/config` via `git show <rev>:.aira/config`,
/// returning `Ok((default, [0; 32]))` when `.aira/config` is absent at `<rev>`.
pub fn try_load_aira_config_at_rev(
    worktree_dir: &Path,
    rev: &str,
) -> Result<(AiraConfigSubset, [u8; 32]), StoreError> {
    let Some(bytes) = crate::git::show_file_at_rev(worktree_dir, rev, ".aira/config")? else {
        return Ok((AiraConfigSubset::default(), [0u8; 32]));
    };
    parse_aira_config_bytes(&bytes, &format!("{rev}:.aira/config"))
}

pub fn parse_aira_config_bytes(
    bytes: &[u8],
    source_label: &str,
) -> Result<(AiraConfigSubset, [u8; 32]), StoreError> {
    let mut hasher = Sha256::new();
    hasher.update(bytes);
    let digest = hasher.finalize();
    let mut hash = [0u8; 32];
    hash.copy_from_slice(&digest);
    let mut raw_val = serde_json::from_slice::<Value>(bytes).map_err(|e| {
        StoreError::Backend(format!("E_CONFIG_INVALID: invalid {source_label}: {e}"))
    })?;
    let mut cfg_embed_model: Option<String> = None;
    let mut cfg_llm_model: Option<String> = None;
    if let Some(gpu_obj) = raw_val
        .get_mut("intel")
        .and_then(|i| i.get_mut("gpu"))
        .and_then(Value::as_object_mut)
    {
        if gpu_obj.get("embed_model").is_some_and(Value::is_string) {
            cfg_embed_model = gpu_obj
                .remove("embed_model")
                .and_then(|v| v.as_str().map(str::trim).map(ToString::to_string))
                .filter(|s| !s.is_empty());
        }
        if gpu_obj.get("llm_model").is_some_and(Value::is_string) {
            cfg_llm_model = gpu_obj
                .remove("llm_model")
                .and_then(|v| v.as_str().map(str::trim).map(ToString::to_string))
                .filter(|s| !s.is_empty());
        }
    }
    let mut cfg = serde_json::from_value::<AiraConfigSubset>(raw_val).map_err(|e| {
        StoreError::Backend(format!("E_CONFIG_INVALID: invalid {source_label}: {e}"))
    })?;
    if let Some(ref mut intel) = cfg.intel {
        if cfg_embed_model.is_some() {
            intel.gpu.embed_model = cfg_embed_model;
        }
        if cfg_llm_model.is_some() {
            intel.gpu.llm_model = cfg_llm_model;
        }
    }
    Ok((cfg, hash))
}

/// Returns true if `rel_path` belongs to either the configured `entry-v1` store
/// directory or legacy schema-1 `.aira/tickets/`.
pub fn is_ledger_path(rel_path: &str, cfg: &AiraConfigSubset) -> bool {
    let norm = rel_path.trim_start_matches("./");
    if let Some(ref store) = cfg.store {
        if store.format == "entry-v1" && !store.dir.is_empty() {
            let prefix = format!("{}/", store.dir.trim_matches('/'));
            if let Some(file_name) = norm.strip_prefix(&prefix) {
                if !file_name.contains('/') && ENTRY_FILENAME_RE.is_match(file_name) {
                    return true;
                }
            }
        }
    }
    if let Some(file_name) = norm.strip_prefix(".aira/tickets/") {
        if !file_name.contains('/') && ENTRY_FILENAME_RE.is_match(file_name) {
            return true;
        }
    }
    false
}

/// Parses an `entry-v1` (YAML-style front-matter) or schema-1 ticket (JSON
/// front-matter) file into a [`LedgerRecord`].
pub fn parse_ledger_file(
    rel_path: &str,
    content: &str,
    cfg: &AiraConfigSubset,
) -> Option<LedgerRecord> {
    let file_name = Path::new(rel_path).file_name()?.to_str()?;
    let caps = ENTRY_FILENAME_RE.captures(file_name)?;
    let file_id = caps.get(1)?.as_str().to_string();

    let (front, body) = split_front_matter(content)?;
    let trimmed_front = front.trim();

    if trimmed_front.starts_with('{') {
        parse_schema1_ticket(rel_path, &file_id, trimmed_front, body)
    } else {
        parse_entry_v1(rel_path, &file_id, front, body, cfg)
    }
}

fn split_front_matter(content: &str) -> Option<(&str, &str)> {
    let rest = content
        .strip_prefix("---\n")
        .or_else(|| content.strip_prefix("---\r\n"))?;
    let mut offset = 0usize;
    for line in rest.split_inclusive('\n') {
        let clean = line.trim_end_matches(['\r', '\n']);
        if clean == "---" {
            let front = &rest[..offset];
            let body = &rest[offset + line.len()..];
            return Some((front, body));
        }
        offset += line.len();
    }
    None
}

fn parse_entry_v1(
    rel_path: &str,
    id: &str,
    front: &str,
    body: &str,
    cfg: &AiraConfigSubset,
) -> Option<LedgerRecord> {
    let mut fields: BTreeMap<String, Value> = BTreeMap::new();
    let mut status = String::new();

    for line in front.lines() {
        let trimmed = line.trim();
        if trimmed.is_empty() {
            continue;
        }
        let Some((k, v)) = trimmed.split_once(':') else {
            continue;
        };
        let key = k.trim().to_string();
        let val = v.trim();
        if key == "status" {
            status = redact_secrets_str(val);
        } else {
            let masked = redact_json_value(Some(&key), Value::String(val.to_string()));
            fields.insert(key, masked);
        }
    }

    let prefix = id.split('-').next().unwrap_or("");
    let class_cfg = cfg.store.as_ref().and_then(|s| s.class_for_prefix(prefix));
    let class_name = class_cfg.map(|c| c.name.clone());

    if status.is_empty() {
        status = class_cfg
            .and_then(|c| c.default_status.clone())
            .unwrap_or_else(|| "open".to_string());
    }

    let is_dead = class_cfg
        .map(|c| c.is_dead_status(&status))
        .unwrap_or_else(|| is_default_dead_status(&status));

    let title = redact_secrets_str(&derive_entry_title(body));
    let body_excerpt = make_body_excerpt(body);

    Some(LedgerRecord {
        id: id.to_string(),
        class: class_name,
        status,
        is_dead,
        title,
        file: rel_path.to_string(),
        fields,
        body_excerpt,
    })
}

fn parse_schema1_ticket(
    rel_path: &str,
    file_id: &str,
    json_front: &str,
    body: &str,
) -> Option<LedgerRecord> {
    // Parse first, then mask each value by its key: masking the raw text could break the JSON.
    let Value::Object(mut map) = serde_json::from_str::<Value>(json_front).ok()? else {
        return None;
    };
    let id = map
        .remove("id")
        .and_then(|v| v.as_str().map(ToString::to_string))
        .unwrap_or_else(|| file_id.to_string());
    let title = map
        .remove("title")
        .and_then(|v| v.as_str().map(redact_secrets_str))
        .unwrap_or_else(|| redact_secrets_str(&derive_entry_title(body)));
    let status = map
        .remove("status")
        .and_then(|v| v.as_str().map(redact_secrets_str))
        .unwrap_or_else(|| "open".to_string());
    let class = map
        .remove("kind")
        .and_then(|v| v.as_str().map(redact_secrets_str));
    let is_dead = is_default_dead_status(&status);

    let fields = map
        .into_iter()
        .map(|(k, v)| {
            let masked = redact_json_value(Some(&k), v);
            (k, masked)
        })
        .collect();

    Some(LedgerRecord {
        id,
        class,
        status,
        is_dead,
        title,
        file: rel_path.to_string(),
        fields,
        body_excerpt: make_body_excerpt(body),
    })
}

fn is_default_dead_status(status: &str) -> bool {
    matches!(
        status.to_ascii_lowercase().as_str(),
        "superseded" | "dropped" | "retired" | "wontfix" | "done" | "closed"
    )
}

/// Mirrors Go `domain.DeriveEntryTitle`: bold span in first paragraph, else first sentence.
fn derive_entry_title(body: &str) -> String {
    let para = body.split("\n\n").next().unwrap_or(body).trim();
    let title = if let Some(caps) = BOLD_TITLE_RE.captures(para) {
        caps.get(1).map(|m| m.as_str()).unwrap_or(para).to_string()
    } else {
        let bytes = para.as_bytes();
        let mut end = para.len();
        for i in 0..bytes.len().saturating_sub(1) {
            if matches!(bytes[i], b'.' | b'!' | b'?')
                && matches!(bytes[i + 1], b' ' | b'\t' | b'\n')
            {
                end = i + 1;
                break;
            }
        }
        para[..end].to_string()
    };

    if title.chars().count() > 200 {
        let truncated: String = title.chars().take(199).collect();
        format!("{truncated}…")
    } else {
        title
    }
}

fn make_body_excerpt(body: &str) -> Option<String> {
    let trimmed = body.trim();
    if trimmed.is_empty() {
        return None;
    }
    let redacted = redact_secrets_str(trimmed);
    if redacted.chars().count() > 400 {
        let cut: String = redacted.chars().take(399).collect();
        Some(format!("{cut}…"))
    } else {
        Some(redacted)
    }
}
