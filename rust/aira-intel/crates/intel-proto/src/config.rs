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
}

fn is_loopback_http_url(url: &str) -> bool {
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
}

impl GpuConfig {
    pub fn is_empty(&self) -> bool {
        self.llm_url.is_none()
            && self.embed_url.is_none()
            && self.vram_budget.is_none()
            && self.max_slots.is_none()
            && self.scout_timeout_ms.is_none()
            && self.max_output_tokens.is_none()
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
