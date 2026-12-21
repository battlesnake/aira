//! Deterministic, byte-for-byte stable repo-map system prompt builder for
//! shared KV prefix caching on local `llama-server` / `vLLM`, plus structured
//! repair prompt formatting for the verifier retry loop.

use std::collections::BTreeSet;

use intel_proto::{IntelConfig, VerificationError};
use serde_json::{json, Value};

/// Deterministic repo-map snapshot compiled into the shared KV cache prefix.
/// Every collection is stored sorted (`BTreeSet`) so identical repositories
/// produce byte-for-byte identical system prompts across calls.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct RepoMapPrefix {
    pub languages: BTreeSet<String>,
    pub units: BTreeSet<(String, String)>,
    pub index_files: BTreeSet<String>,
    pub retired_globs: BTreeSet<String>,
    pub key_files: BTreeSet<String>,
}

impl RepoMapPrefix {
    pub fn from_config(config: &IntelConfig, key_files: impl IntoIterator<Item = String>) -> Self {
        let mut prefix = Self::default();
        for lang in &config.languages {
            if !lang.trim().is_empty() {
                prefix.languages.insert(lang.trim().to_string());
            }
        }
        for u in &config.unit_globs {
            prefix.units.insert((u.kind.clone(), u.glob.clone()));
        }
        for idx in &config.docs.index_files {
            if !idx.trim().is_empty() {
                prefix.index_files.insert(idx.trim().to_string());
            }
        }
        prefix.retired_globs.insert("docs/retired/**".to_string());
        for w in &config.docs.weights {
            if w.retired {
                prefix.retired_globs.insert(w.glob.clone());
            }
        }
        for f in key_files {
            if !f.trim().is_empty() {
                prefix.key_files.insert(f.trim().to_string());
            }
        }
        prefix
    }
}

/// Builds a compact, deterministic system prompt that stays byte-for-byte stable
/// across scout requests in the same repository so local LLM servers maximize
/// shared KV prefix cache hits.
pub fn build_stable_system_prompt(map: &RepoMapPrefix) -> String {
    let mut out = String::with_capacity(2048);
    out.push_str(
        "You are aira_scout, a strictly grounded local repository intelligence assistant.\n",
    );
    out.push_str("RULES:\n");
    out.push_str(
        "1. Emit ONLY a single JSON object matching ScoutDraft once you have verified evidence.\n",
    );
    out.push_str(
        "2. Every claim MUST list non-empty evidence_ids matching declared citations[].id.\n",
    );
    out.push_str("3. Every citation MUST use an existing repo-relative path, valid 1-based start_line..=end_line, and a verbatim anchor substring appearing in those lines.\n");
    out.push_str("4. Every edge MUST be an exact (src, dst, kind) triple returned by the index.\n");
    out.push_str("5. Every ledger_id MUST exist in the index. NEVER cite retired docs or dead/superseded/dropped ledger entries as active; either omit them or explicitly label them retired/superseded.\n");
    out.push_str(
        "6. Every test_target MUST exist in the worktree. NEVER include secrets/tokens.\n",
    );
    out.push_str("7. Keep the entire JSON response concise and strictly within the caller's max_tokens budget.\n");
    out.push_str("\nSCOUT_DRAFT_SCHEMA:\n");
    out.push_str(r#"{"claims":[{"text":"...","evidence_ids":["e1"]}],"citations":[{"id":"e1","path":"...","start_line":1,"end_line":5,"anchor":"verbatim"}],"edges":[{"src":"...","dst":"...","kind":"calls"}],"ledger_ids":["ID-1"],"test_targets":["path/to/test"],"gaps":[]}"#);
    out.push('\n');

    out.push_str("\nREPO_MAP:\n");
    if !map.languages.is_empty() {
        out.push_str("languages: ");
        let langs: Vec<&str> = map.languages.iter().map(String::as_str).collect();
        out.push_str(&langs.join(", "));
        out.push('\n');
    }
    if !map.units.is_empty() {
        out.push_str("units:\n");
        for (kind, glob) in &map.units {
            out.push_str(&format!("- {kind}: {glob}\n"));
        }
    }
    if !map.index_files.is_empty() {
        out.push_str("index_files: ");
        let files: Vec<&str> = map.index_files.iter().map(String::as_str).collect();
        out.push_str(&files.join(", "));
        out.push('\n');
    }
    if !map.retired_globs.is_empty() {
        out.push_str("retired_docs: ");
        let globs: Vec<&str> = map.retired_globs.iter().map(String::as_str).collect();
        out.push_str(&globs.join(", "));
        out.push('\n');
    }
    if !map.key_files.is_empty() {
        out.push_str("key_files:\n");
        for f in map.key_files.iter().take(40) {
            out.push_str(&format!("- {f}\n"));
        }
    }
    out
}

/// Deterministic OpenAI function-calling tool schema definitions for the bounded
/// read-only `IndexStore` lookup loop (max 3 iterations).
pub fn scout_tool_definitions() -> Vec<Value> {
    vec![
        json!({
            "type": "function",
            "function": {
                "name": "find_symbols",
                "description": "Search indexed symbols by name or query.",
                "parameters": {
                    "type": "object",
                    "properties": {
                        "query": {"type": "string"},
                        "limit": {"type": "integer", "minimum": 1, "maximum": 20}
                    },
                    "required": ["query"]
                }
            }
        }),
        json!({
            "type": "function",
            "function": {
                "name": "symbols_in_file",
                "description": "List symbols defined in a repository-relative file path.",
                "parameters": {
                    "type": "object",
                    "properties": {
                        "path": {"type": "string"}
                    },
                    "required": ["path"]
                }
            }
        }),
        json!({
            "type": "function",
            "function": {
                "name": "edges_from",
                "description": "List outgoing graph edges from a symbol or qualified name.",
                "parameters": {
                    "type": "object",
                    "properties": {
                        "src": {"type": "string"}
                    },
                    "required": ["src"]
                }
            }
        }),
        json!({
            "type": "function",
            "function": {
                "name": "edges_to",
                "description": "List incoming graph edges targeting a symbol or qualified name.",
                "parameters": {
                    "type": "object",
                    "properties": {
                        "dst": {"type": "string"}
                    },
                    "required": ["dst"]
                }
            }
        }),
        json!({
            "type": "function",
            "function": {
                "name": "search_docs",
                "description": "Search indexed documentation sections (returns path, heading, line bounds, retired flag).",
                "parameters": {
                    "type": "object",
                    "properties": {
                        "query": {"type": "string"},
                        "limit": {"type": "integer", "minimum": 1, "maximum": 15}
                    },
                    "required": ["query"]
                }
            }
        }),
        json!({
            "type": "function",
            "function": {
                "name": "ledger_entry",
                "description": "Fetch a single ledger entry by ID (e.g. VR-207) including active/dead status.",
                "parameters": {
                    "type": "object",
                    "properties": {
                        "id": {"type": "string"}
                    },
                    "required": ["id"]
                }
            }
        }),
        json!({
            "type": "function",
            "function": {
                "name": "read_lines",
                "description": "Read secret-redacted 1-based line range from a file in the live worktree.",
                "parameters": {
                    "type": "object",
                    "properties": {
                        "path": {"type": "string"},
                        "start_line": {"type": "integer", "minimum": 1},
                        "end_line": {"type": "integer", "minimum": 1}
                    },
                    "required": ["path", "start_line", "end_line"]
                }
            }
        }),
    ]
}

/// Formats structured [`VerificationError`]s into a compact, deterministic repair
/// diff message for the local LLM retry loop.
pub fn build_repair_prompt(errors: &[VerificationError], max_tokens: u32) -> String {
    let serialized = serde_json::to_string_pretty(errors).unwrap_or_else(|_| "[]".to_string());
    format!(
        "VERIFICATION_FAILED. Fix EVERY error below and emit ONLY the repaired ScoutDraft JSON (strictly <= {max_tokens} tokens):\n{serialized}"
    )
}

#[cfg(test)]
mod tests {
    use super::*;
    use intel_proto::{DocWeightRule, DocsConfig, UnitGlob};

    #[test]
    fn stable_system_prompt_is_byte_for_byte_identical_regardless_of_input_order() {
        let cfg_a = IntelConfig {
            languages: vec!["rust".to_string(), "python".to_string()],
            unit_globs: vec![
                UnitGlob {
                    kind: "service".to_string(),
                    glob: "services/*/**".to_string(),
                },
                UnitGlob {
                    kind: "lib".to_string(),
                    glob: "libs/*/**".to_string(),
                },
            ],
            docs: DocsConfig {
                weights: vec![DocWeightRule {
                    glob: "docs/legacy/**".to_string(),
                    weight: 5,
                    retired: true,
                }],
                index_files: vec!["docs/README.md".to_string(), "docs/MAP.md".to_string()],
            },
            ..IntelConfig::default()
        };

        let cfg_b = IntelConfig {
            languages: vec!["python".to_string(), "rust".to_string()],
            unit_globs: vec![
                UnitGlob {
                    kind: "lib".to_string(),
                    glob: "libs/*/**".to_string(),
                },
                UnitGlob {
                    kind: "service".to_string(),
                    glob: "services/*/**".to_string(),
                },
            ],
            docs: DocsConfig {
                weights: vec![DocWeightRule {
                    glob: "docs/legacy/**".to_string(),
                    weight: 5,
                    retired: true,
                }],
                index_files: vec!["docs/MAP.md".to_string(), "docs/README.md".to_string()],
            },
            ..IntelConfig::default()
        };

        let p1 = build_stable_system_prompt(&RepoMapPrefix::from_config(
            &cfg_a,
            vec!["b.py".to_string(), "a.py".to_string()],
        ));
        let p2 = build_stable_system_prompt(&RepoMapPrefix::from_config(
            &cfg_b,
            vec!["a.py".to_string(), "b.py".to_string()],
        ));
        assert_eq!(p1.as_bytes(), p2.as_bytes());
    }
}
