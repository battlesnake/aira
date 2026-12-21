//! Configurable `covers:` / `verifies:` citation site extraction.

use intel_proto::{
    edge_kind, CitationSite, CitationsConfig, EdgeConfidence, EdgeRecord, SymbolRecord,
    DEFAULT_COVERS_REGEX, DEFAULT_VERIFIES_REGEX,
};
use regex::Regex;

use crate::ParseError;

/// Extracts `covers:` and `verifies:` traceability citations from source text
/// and binds them to enclosing or immediately following symbols.
#[derive(Debug, Clone)]
pub struct CitationExtractor {
    covers_re: Regex,
    verifies_re: Regex,
}

impl Default for CitationExtractor {
    fn default() -> Self {
        Self {
            covers_re: Regex::new(DEFAULT_COVERS_REGEX).expect("valid default covers regex"),
            verifies_re: Regex::new(DEFAULT_VERIFIES_REGEX).expect("valid default verifies regex"),
        }
    }
}

impl CitationExtractor {
    pub fn from_config(cfg: &CitationsConfig) -> Result<Self, ParseError> {
        let covers_src = cfg.covers_regex.as_deref().unwrap_or(DEFAULT_COVERS_REGEX);
        let verifies_src = cfg
            .verifies_regex
            .as_deref()
            .unwrap_or(DEFAULT_VERIFIES_REGEX);
        let covers_re = Regex::new(covers_src).map_err(|e| ParseError::Syntax {
            path: "<config>".to_string(),
            message: format!("invalid covers_regex: {e}"),
        })?;
        let verifies_re = Regex::new(verifies_src).map_err(|e| ParseError::Syntax {
            path: "<config>".to_string(),
            message: format!("invalid verifies_regex: {e}"),
        })?;
        Ok(Self {
            covers_re,
            verifies_re,
        })
    }

    /// Scans `source` line by line and returns `(citations, edges)`.
    pub fn extract(
        &self,
        path: &str,
        source: &str,
        symbols: &[SymbolRecord],
    ) -> (Vec<CitationSite>, Vec<EdgeRecord>) {
        let lines: Vec<&str> = source.lines().collect();
        let mut citations = Vec::new();
        let mut edges = Vec::new();

        for (idx, line_text) in lines.iter().enumerate() {
            let line_num = (idx + 1) as u32;
            let associated = find_associated_symbol(line_num, &lines, symbols);

            for (kind, re, edge_k) in [
                ("covers", &self.covers_re, edge_kind::COVERS),
                ("verifies", &self.verifies_re, edge_kind::VERIFIES),
            ] {
                for caps in re.captures_iter(line_text) {
                    let raw = caps
                        .get(1)
                        .or_else(|| caps.get(0))
                        .map(|m| m.as_str())
                        .unwrap_or("");
                    for id in raw.split(',').map(str::trim).filter(|s| !s.is_empty()) {
                        citations.push(CitationSite {
                            ledger_id: id.to_string(),
                            kind: kind.to_string(),
                            file: path.to_string(),
                            line: line_num,
                            symbol: associated.map(|s| s.qualified_name.clone()),
                        });
                        edges.push(EdgeRecord {
                            src: associated
                                .map(|s| s.id.clone())
                                .unwrap_or_else(|| path.to_string()),
                            dst: id.to_string(),
                            kind: edge_k.to_string(),
                            file: path.to_string(),
                            line: line_num,
                            confidence: EdgeConfidence::Ast,
                            meta: None,
                        });
                    }
                }
            }
        }

        (citations, edges)
    }
}

/// Finds the narrowest enclosing symbol for `line_num`, or a symbol starting
/// immediately below a doc-comment block.
fn find_associated_symbol<'a>(
    line_num: u32,
    lines: &[&str],
    symbols: &'a [SymbolRecord],
) -> Option<&'a SymbolRecord> {
    // 1. Narrowest enclosing symbol.
    let enclosing = symbols
        .iter()
        .filter(|s| s.start_line <= line_num && line_num <= s.end_line)
        .min_by_key(|s| s.end_line.saturating_sub(s.start_line));
    if enclosing.is_some() {
        return enclosing;
    }

    // 2. Immediately following symbol separated only by comments, attributes, or blank lines.
    let next = symbols
        .iter()
        .filter(|s| s.start_line > line_num && s.start_line <= line_num.saturating_add(5))
        .min_by_key(|s| s.start_line)?;

    let between_ok = (line_num + 1..next.start_line).all(|l| {
        let text = lines.get((l - 1) as usize).map(|s| s.trim()).unwrap_or("");
        text.is_empty()
            || text.starts_with("//")
            || text.starts_with('#')
            || text.starts_with("/*")
            || text.starts_with('*')
            || text.starts_with('@')
    });

    if between_ok {
        Some(next)
    } else {
        None
    }
}
