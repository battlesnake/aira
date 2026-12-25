//! `.aira/config` additive `"intel"` block and schema-2 `entry-v1` subset types.

use std::collections::HashMap;

use serde::{Deserialize, Serialize};
use thiserror::Error;

pub const DEFAULT_COVERS_REGEX: &str = r"\bcovers:\s*([A-Z]+-\d+(?:\s*,\s*[A-Z]+-\d+)*)";
pub const DEFAULT_VERIFIES_REGEX: &str = r"\bverifies:\s*([A-Z]+-\d+(?:\s*,\s*[A-Z]+-\d+)*)";
pub const DEFAULT_DOC_WEIGHT: u32 = 50;
pub const DEFAULT_VRAM_BUDGET: &str = "9G";
pub const DEFAULT_MAX_SLOTS: usize = 2;
pub const DEFAULT_SCOUT_TIMEOUT_MS: u64 = 9_000;
pub const DEFAULT_MAX_OUTPUT_TOKENS: u32 = 1024;
pub const DEFAULT_MAX_INPUT_PROMPT_TOKENS: u32 = 4096;

/// Optional read-only environment variable overriding `intel.gpu.embed_url`.
/// Must be loopback-only (`http://127.0.0.1...`, `http://localhost...`, `http://[::1]...`),
/// or empty (`""`) to explicitly disable embeddings without editing `.aira/config`.
pub const ENV_AIRA_INTEL_EMBED_URL: &str = "AIRA_INTEL_EMBED_URL";
/// Optional read-only environment variable setting the model name sent to `/v1/embeddings`.
pub const ENV_AIRA_INTEL_EMBED_MODEL: &str = "AIRA_INTEL_EMBED_MODEL";
/// Optional read-only environment variable overriding `intel.gpu.llm_url`.
/// Must be loopback-only, or empty (`""`) to explicitly disable the local LLM.
pub const ENV_AIRA_INTEL_LLM_URL: &str = "AIRA_INTEL_LLM_URL";
/// Optional read-only environment variable setting the model name sent to `/v1/chat/completions`.
pub const ENV_AIRA_INTEL_LLM_MODEL: &str = "AIRA_INTEL_LLM_MODEL";

#[derive(Debug, Error)]
pub enum ConfigError {
    #[error("E_CONFIG_INVALID: {0}")]
    Invalid(String),
}

/// Optional top-level `"intel"` block inside `.aira/config`.
/// Every field is optional; repos omitting `"intel"` use [`IntelConfig::default()`].
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct IntelConfig {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub languages: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub exclude_globs: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub unit_globs: Vec<UnitGlob>,
    #[serde(default, skip_serializing_if = "CitationsConfig::is_empty")]
    pub citations: CitationsConfig,
    #[serde(default, skip_serializing_if = "DocsConfig::is_empty")]
    pub docs: DocsConfig,
    #[serde(default, skip_serializing_if = "PluginsConfig::is_empty")]
    pub plugins: PluginsConfig,
    #[serde(default, skip_serializing_if = "HashMap::is_empty")]
    pub checkers: HashMap<String, Vec<String>>,
    #[serde(default, skip_serializing_if = "GpuConfig::is_empty")]
    pub gpu: GpuConfig,
}

impl IntelConfig {
    /// Validate syntactic invariants (non-empty globs/kinds/argv, valid regexes, localhost GPU URLs).
    pub fn validate(&self) -> Result<(), ConfigError> {
        for (i, u) in self.unit_globs.iter().enumerate() {
            if u.kind.trim().is_empty() {
                return Err(ConfigError::Invalid(format!(
                    "intel.unit_globs[{i}].kind must not be empty"
                )));
            }
            if u.glob.trim().is_empty() {
                return Err(ConfigError::Invalid(format!(
                    "intel.unit_globs[{i}].glob must not be empty"
                )));
            }
        }
        if let Some(ref re) = self.citations.covers_regex {
            regex::Regex::new(re).map_err(|e| {
                ConfigError::Invalid(format!("intel.citations.covers_regex invalid: {e}"))
            })?;
        }
        if let Some(ref re) = self.citations.verifies_regex {
            regex::Regex::new(re).map_err(|e| {
                ConfigError::Invalid(format!("intel.citations.verifies_regex invalid: {e}"))
            })?;
        }
        for (i, w) in self.docs.weights.iter().enumerate() {
            if w.glob.trim().is_empty() {
                return Err(ConfigError::Invalid(format!(
                    "intel.docs.weights[{i}].glob must not be empty"
                )));
            }
        }
        for (name, argv) in [
            ("intel.plugins.edges", &self.plugins.edges),
            ("intel.plugins.impact", &self.plugins.impact),
            ("intel.plugins.log_parsers", &self.plugins.log_parsers),
        ] {
            if let Some(cmd) = argv {
                if cmd.is_empty() || cmd[0].trim().is_empty() {
                    return Err(ConfigError::Invalid(format!(
                        "{name} must be a non-empty argv array"
                    )));
                }
            }
        }
        for (name, argv) in &self.checkers {
            if name.trim().is_empty() || argv.is_empty() || argv[0].trim().is_empty() {
                return Err(ConfigError::Invalid(format!(
                    "intel.checkers.{name} must be a non-empty argv array"
                )));
            }
        }
        for (field, url_opt) in [
            ("intel.gpu.llm_url", &self.gpu.llm_url),
            ("intel.gpu.embed_url", &self.gpu.embed_url),
        ] {
            if let Some(url) = url_opt {
                if !is_loopback_http_url(url) {
                    return Err(ConfigError::Invalid(format!(
                        "{field} must be a localhost/127.0.0.1 HTTP URL (got {url:?})"
                    )));
                }
            }
        }
        for (field, model_opt) in [
            ("intel.gpu.llm_model", &self.gpu.llm_model),
            ("intel.gpu.embed_model", &self.gpu.embed_model),
        ] {
            if let Some(model) = model_opt {
                if !is_valid_gpu_model_name(model) {
                    return Err(ConfigError::Invalid(format!(
                    "{field} must be a non-empty model identifier <= {MAX_GPU_MODEL_NAME_LEN} chars without leading/trailing whitespace or control characters (got {model:?})"
                )));
                }
            }
        }
        if let Some(slots) = self.gpu.max_slots {
            if slots == 0 {
                return Err(ConfigError::Invalid(
                    "intel.gpu.max_slots must be >= 1".to_string(),
                ));
            }
        }
        if let Some(ms) = self.gpu.scout_timeout_ms {
            if ms == 0 {
                return Err(ConfigError::Invalid(
                    "intel.gpu.scout_timeout_ms must be >= 1".to_string(),
                ));
            }
        }
        if let Some(tok) = self.gpu.max_output_tokens {
            if tok == 0 || tok > crate::budget::MAX_BUDGET_TOKENS {
                return Err(ConfigError::Invalid(format!(
                    "intel.gpu.max_output_tokens must be between 1 and {} (got {tok})",
                    crate::budget::MAX_BUDGET_TOKENS
                )));
            }
        }
        Ok(())
    }

    pub fn effective_covers_regex(&self) -> &str {
        self.citations
            .covers_regex
            .as_deref()
            .unwrap_or(DEFAULT_COVERS_REGEX)
    }

    pub fn effective_verifies_regex(&self) -> &str {
        self.citations
            .verifies_regex
            .as_deref()
            .unwrap_or(DEFAULT_VERIFIES_REGEX)
    }

    /// Applies read-only loopback-validated `AIRA_INTEL_{EMBED,LLM}_{URL,MODEL}`
    /// environment overrides onto `self.gpu`.
    pub fn apply_gpu_env_overrides(&mut self) -> Result<(), ConfigError> {
        self.gpu.apply_env_overrides()
    }

    /// Pure, unit-testable helper for [`IntelConfig::apply_gpu_env_overrides`].
    pub fn apply_gpu_env_overrides_from<F>(&mut self, get_env: F) -> Result<(), ConfigError>
    where
        F: FnMut(&str) -> Option<String>,
    {
        self.gpu.apply_env_overrides_from(get_env)
    }
}

pub const MAX_GPU_MODEL_NAME_LEN: usize = 256;

/// Returns `true` iff `model` is a bounded, trimmed, control-char-free model identifier.
pub fn is_valid_gpu_model_name(model: &str) -> bool {
    !model.is_empty()
        && model == model.trim()
        && model.len() <= MAX_GPU_MODEL_NAME_LEN
        && !model.chars().any(char::is_control)
}

/// Returns `true` iff `url` is a plain `http://` URL targeting loopback only
/// (`127.0.0.1`, `localhost`, or `[::1]`) with no whitespace, userinfo, or port 0.
pub fn is_loopback_http_url(url: &str) -> bool {
    let trimmed = url.trim();
    if trimmed.is_empty() || trimmed.chars().any(char::is_whitespace) {
        return false;
    }
    let Some(rest) = trimmed.strip_prefix("http://") else {
        return false;
    };
    let authority = rest.split(['/', '?', '#']).next().unwrap_or("");
    if authority.is_empty() || authority.contains('@') {
        return false;
    }
    let (host, port_opt) = if let Some(after) = authority.strip_prefix('[') {
        let Some((ipv6, tail)) = after.split_once(']') else {
            return false;
        };
        let port = if tail.is_empty() {
            None
        } else if let Some(p) = tail.strip_prefix(':') {
            Some(p)
        } else {
            return false;
        };
        (ipv6, port)
    } else if let Some((h, p)) = authority.split_once(':') {
        (h, Some(p))
    } else {
        (authority, None)
    };
    if let Some(p) = port_opt {
        if p.parse::<u16>().ok().filter(|&n| n > 0).is_none() {
            return false;
        }
    }
    matches!(host, "127.0.0.1" | "localhost" | "::1")
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct UnitGlob {
    pub kind: String,
    pub glob: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CitationsConfig {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub covers_regex: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub verifies_regex: Option<String>,
}

impl CitationsConfig {
    pub fn is_empty(&self) -> bool {
        self.covers_regex.is_none() && self.verifies_regex.is_none()
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DocsConfig {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub weights: Vec<DocWeightRule>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub index_files: Vec<String>,
}

impl DocsConfig {
    pub fn is_empty(&self) -> bool {
        self.weights.is_empty() && self.index_files.is_empty()
    }
}

fn is_false(b: &bool) -> bool {
    !*b
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DocWeightRule {
    pub glob: String,
    pub weight: u32,
    #[serde(default, skip_serializing_if = "is_false")]
    pub retired: bool,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PluginsConfig {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub edges: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub impact: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub log_parsers: Option<Vec<String>>,
}

impl PluginsConfig {
    pub fn is_empty(&self) -> bool {
        self.edges.is_none() && self.impact.is_none() && self.log_parsers.is_none()
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct GpuConfig {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub llm_url: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub embed_url: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub vram_budget: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_slots: Option<usize>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scout_timeout_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_output_tokens: Option<u32>,
    /// Optional model name sent to `/v1/chat/completions` (configurable in `.aira/config`
    /// or overridden at runtime via `AIRA_INTEL_LLM_MODEL`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub llm_model: Option<String>,
    /// Optional model name sent to `/v1/embeddings` (configurable in `.aira/config`
    /// or overridden at runtime via `AIRA_INTEL_EMBED_MODEL`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub embed_model: Option<String>,
}

impl GpuConfig {
    pub fn is_empty(&self) -> bool {
        self.llm_url.is_none()
            && self.embed_url.is_none()
            && self.vram_budget.is_none()
            && self.max_slots.is_none()
            && self.scout_timeout_ms.is_none()
            && self.max_output_tokens.is_none()
            && self.llm_model.is_none()
            && self.embed_model.is_none()
    }

    /// Applies optional read-only `AIRA_INTEL_{EMBED,LLM}_{URL,MODEL}` environment
    /// overrides in-place. Rejects any non-loopback URL via [`is_loopback_http_url`].
    /// An explicit empty string (`""` or whitespace-only) clears the endpoint/model so
    /// A/B arms can disable endpoints without editing `.aira/config`.
    pub fn apply_env_overrides(&mut self) -> Result<(), ConfigError> {
        self.apply_env_overrides_from(|key| std::env::var(key).ok())
    }

    /// Pure, unit-testable helper for [`GpuConfig::apply_env_overrides`].
    pub fn apply_env_overrides_from<F>(&mut self, mut get_env: F) -> Result<(), ConfigError>
    where
        F: FnMut(&str) -> Option<String>,
    {
        if let Some(raw) = get_env(ENV_AIRA_INTEL_EMBED_URL) {
            let trimmed = raw.trim();
            if trimmed.is_empty() {
                self.embed_url = None;
            } else if !is_loopback_http_url(trimmed) {
                return Err(ConfigError::Invalid(format!(
                    "{ENV_AIRA_INTEL_EMBED_URL} must be a localhost/127.0.0.1 HTTP URL (got {raw:?})"
                )));
            } else {
                self.embed_url = Some(trimmed.to_string());
            }
        }
        if let Some(raw) = get_env(ENV_AIRA_INTEL_LLM_URL) {
            let trimmed = raw.trim();
            if trimmed.is_empty() {
                self.llm_url = None;
            } else if !is_loopback_http_url(trimmed) {
                return Err(ConfigError::Invalid(format!(
                    "{ENV_AIRA_INTEL_LLM_URL} must be a localhost/127.0.0.1 HTTP URL (got {raw:?})"
                )));
            } else {
                self.llm_url = Some(trimmed.to_string());
            }
        }
        if let Some(raw) = get_env(ENV_AIRA_INTEL_EMBED_MODEL) {
            let trimmed = raw.trim();
            if trimmed.is_empty() {
                self.embed_model = None;
            } else if !is_valid_gpu_model_name(trimmed) {
                return Err(ConfigError::Invalid(format!(
                    "{ENV_AIRA_INTEL_EMBED_MODEL} must be <= {MAX_GPU_MODEL_NAME_LEN} chars without control characters (got {raw:?})"
                )));
            } else {
                self.embed_model = Some(trimmed.to_string());
            }
        }
        if let Some(raw) = get_env(ENV_AIRA_INTEL_LLM_MODEL) {
            let trimmed = raw.trim();
            if trimmed.is_empty() {
                self.llm_model = None;
            } else if !is_valid_gpu_model_name(trimmed) {
                return Err(ConfigError::Invalid(format!(
                    "{ENV_AIRA_INTEL_LLM_MODEL} must be <= {MAX_GPU_MODEL_NAME_LEN} chars without control characters (got {raw:?})"
                )));
            } else {
                self.llm_model = Some(trimmed.to_string());
            }
        }
        Ok(())
    }

    pub fn effective_max_slots(&self) -> usize {
        self.max_slots.unwrap_or(DEFAULT_MAX_SLOTS)
    }

    pub fn effective_scout_timeout_ms(&self) -> u64 {
        self.scout_timeout_ms.unwrap_or(DEFAULT_SCOUT_TIMEOUT_MS)
    }

    pub fn effective_vram_budget(&self) -> &str {
        self.vram_budget.as_deref().unwrap_or(DEFAULT_VRAM_BUDGET)
    }

    pub fn effective_max_output_tokens(&self) -> u32 {
        self.max_output_tokens
            .unwrap_or(DEFAULT_MAX_OUTPUT_TOKENS)
            .clamp(1, crate::budget::MAX_BUDGET_TOKENS)
    }
}

/// Read-only view of `.aira/config` used by `aira-intel` to read `intel` and
/// schema-2 `entry-v1` `store` definitions without duplicating Go's full config.
/// Intentionally permits other top-level AIRA keys (`lease`, `run`, `git`).
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct AiraConfigSubset {
    #[serde(default)]
    pub schema: u32,
    #[serde(default)]
    pub project: ProjectConfigSubset,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub store: Option<EntryStoreConfig>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub intel: Option<IntelConfig>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ProjectConfigSubset {
    #[serde(default)]
    pub slug: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub id_prefix: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub prefixes: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub requirement_prefixes: Vec<String>,
}

/// Mirrors Go `domain.EntryStoreConfig` for schema-2 `entry-v1` ledger parsing.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct EntryStoreConfig {
    pub format: String,
    pub dir: String,
    #[serde(default, skip_serializing_if = "HashMap::is_empty")]
    pub floors: HashMap<String, i64>,
    #[serde(default)]
    pub classes: Vec<EntryClassConfig>,
}

impl EntryStoreConfig {
    pub fn class_for_prefix(&self, prefix: &str) -> Option<&EntryClassConfig> {
        self.classes
            .iter()
            .find(|c| c.prefixes.iter().any(|p| p == prefix))
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct EntryClassConfig {
    pub name: String,
    #[serde(default)]
    pub prefixes: Vec<String>,
    #[serde(default)]
    pub statuses: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub dead: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub default_status: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub keys: Vec<EntryKeyConfig>,
}

impl EntryClassConfig {
    pub fn is_dead_status(&self, status: &str) -> bool {
        self.dead.iter().any(|d| d == status)
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct EntryKeyConfig {
    pub name: String,
    #[serde(rename = "type")]
    pub key_type: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub values: Vec<String>,
}

#[cfg(test)]
mod tests {
    use super::*;

    fn map_env(pairs: &[(&str, &str)]) -> impl FnMut(&str) -> Option<String> {
        let map: HashMap<String, String> = pairs
            .iter()
            .map(|(k, v)| ((*k).to_string(), (*v).to_string()))
            .collect();
        move |key: &str| map.get(key).cloned()
    }

    #[test]
    fn gpu_env_overrides_validate_loopback_urls() {
        for ok_url in [
            "http://127.0.0.1:18422/v1",
            "http://localhost:18422/v1",
            "http://[::1]:18422/v1",
        ] {
            let mut cfg = IntelConfig::default();
            cfg.apply_gpu_env_overrides_from(map_env(&[
                (ENV_AIRA_INTEL_EMBED_URL, ok_url),
                (ENV_AIRA_INTEL_LLM_URL, ok_url),
            ]))
            .expect("loopback url accepted");
            assert_eq!(cfg.gpu.embed_url.as_deref(), Some(ok_url));
            assert_eq!(cfg.gpu.llm_url.as_deref(), Some(ok_url));
            cfg.validate().expect("config remains valid");
        }

        for bad_url in [
            "https://127.0.0.1:18422/v1",
            "http://example.com:18422/v1",
            "https://api.openai.com/v1",
            "http://0.0.0.0:18422/v1",
            "http://192.168.1.10:18422/v1",
            "http://127.0.0.1@evil.com:18422/v1",
            "http://localhost.evil.com:18422/v1",
            "http://127.0.0.1:0/v1",
        ] {
            let mut cfg_embed = IntelConfig::default();
            assert!(
                cfg_embed
                    .apply_gpu_env_overrides_from(map_env(&[(ENV_AIRA_INTEL_EMBED_URL, bad_url)]))
                    .is_err(),
                "must reject non-loopback embed url {bad_url:?}"
            );
            let mut cfg_llm = IntelConfig::default();
            assert!(
                cfg_llm
                    .apply_gpu_env_overrides_from(map_env(&[(ENV_AIRA_INTEL_LLM_URL, bad_url)]))
                    .is_err(),
                "must reject non-loopback llm url {bad_url:?}"
            );
        }
    }

    #[test]
    fn gpu_env_overrides_support_clean_arm1_arm2_arm3_switching() {
        let base_from_file = IntelConfig {
            gpu: GpuConfig {
                embed_url: Some("http://127.0.0.1:9999/v1".to_string()),
                llm_url: Some("http://127.0.0.1:9998/v1".to_string()),
                ..GpuConfig::default()
            },
            ..IntelConfig::default()
        };

        // Arm 1: both endpoints explicitly disabled via empty strings even when `.aira/config` sets them.
        let mut arm1 = base_from_file.clone();
        arm1.apply_gpu_env_overrides_from(map_env(&[
            (ENV_AIRA_INTEL_EMBED_URL, ""),
            (ENV_AIRA_INTEL_LLM_URL, "   "),
        ]))
        .expect("arm1 overrides");
        assert_eq!(arm1.gpu.embed_url, None);
        assert_eq!(arm1.gpu.llm_url, None);
        assert_eq!(arm1.gpu.embed_model, None);
        assert_eq!(arm1.gpu.llm_model, None);

        // Arm 2: embeddings only, LLM explicitly disabled.
        let mut arm2 = base_from_file.clone();
        arm2.apply_gpu_env_overrides_from(map_env(&[
            (ENV_AIRA_INTEL_EMBED_URL, "http://127.0.0.1:18422/v1"),
            (ENV_AIRA_INTEL_EMBED_MODEL, "qwen3-embedding:0.6b"),
            (ENV_AIRA_INTEL_LLM_URL, ""),
        ]))
        .expect("arm2 overrides");
        assert_eq!(
            arm2.gpu.embed_url.as_deref(),
            Some("http://127.0.0.1:18422/v1")
        );
        assert_eq!(
            arm2.gpu.embed_model.as_deref(),
            Some("qwen3-embedding:0.6b")
        );
        assert_eq!(arm2.gpu.llm_url, None);

        // Arm 3: both embeddings and LLM enabled with explicit models.
        let mut arm3 = IntelConfig::default();
        arm3.apply_gpu_env_overrides_from(map_env(&[
            (ENV_AIRA_INTEL_EMBED_URL, "http://127.0.0.1:18422/v1"),
            (ENV_AIRA_INTEL_EMBED_MODEL, "qwen3-embedding:0.6b"),
            (ENV_AIRA_INTEL_LLM_URL, "http://127.0.0.1:18422/v1"),
            (ENV_AIRA_INTEL_LLM_MODEL, "qwen2.5-coder:7b-instruct-q4_K_M"),
        ]))
        .expect("arm3 overrides");
        assert_eq!(
            arm3.gpu.embed_url.as_deref(),
            Some("http://127.0.0.1:18422/v1")
        );
        assert_eq!(
            arm3.gpu.embed_model.as_deref(),
            Some("qwen3-embedding:0.6b")
        );
        assert_eq!(
            arm3.gpu.llm_url.as_deref(),
            Some("http://127.0.0.1:18422/v1")
        );
        assert_eq!(
            arm3.gpu.llm_model.as_deref(),
            Some("qwen2.5-coder:7b-instruct-q4_K_M")
        );

        // Blank, padded, control-char, or oversized (>256 chars) model names are rejected.
        for bad_model in [
            "".to_string(),
            "   ".to_string(),
            " leading-space".to_string(),
            "bad\nmodel".to_string(),
            "bad\0model".to_string(),
            "m".repeat(MAX_GPU_MODEL_NAME_LEN + 1),
        ] {
            let bad_cfg = IntelConfig {
                gpu: GpuConfig {
                    embed_model: Some(bad_model.clone()),
                    ..GpuConfig::default()
                },
                ..IntelConfig::default()
            };
            assert!(
                bad_cfg.validate().is_err(),
                "expected validate() to reject embed_model {bad_model:?}"
            );
        }
        let mut env_cfg = IntelConfig::default();
        assert!(env_cfg
            .apply_gpu_env_overrides_from(map_env(&[(ENV_AIRA_INTEL_EMBED_MODEL, "bad\rmodel")]))
            .is_err());
        assert!(env_cfg
            .apply_gpu_env_overrides_from(map_env(&[(
                ENV_AIRA_INTEL_LLM_MODEL,
                &"x".repeat(MAX_GPU_MODEL_NAME_LEN + 1)
            )]))
            .is_err());
    }
}
