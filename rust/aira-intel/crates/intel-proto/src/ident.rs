//! Identifier-aware tokenization and FTS5 query expansion helpers shared across
//! indexing (`intel-store`) and retrieval (`intel-tools`, `intel-scout`).

use std::collections::HashSet;

/// Maximum number of high-signal terms emitted by [`expand_fts_or_query`].
pub const MAX_FTS_OR_TERMS: usize = 12;

/// Common grammatical stop words excluded from natural-language FTS5 `OR` queries.
const STOP_WORDS: &[&str] = &[
    "a", "about", "above", "after", "all", "also", "an", "and", "any", "are", "as", "at", "be",
    "been", "before", "being", "below", "between", "both", "but", "by", "can", "could", "did",
    "do", "does", "down", "during", "each", "else", "every", "for", "from", "had", "has", "have",
    "he", "her", "here", "his", "how", "i", "if", "in", "into", "is", "it", "its", "just", "may",
    "me", "might", "more", "most", "must", "my", "no", "nor", "not", "of", "off", "on", "only",
    "onto", "or", "other", "our", "out", "over", "own", "per", "same", "shall", "she", "should",
    "so", "some", "such", "than", "that", "the", "their", "them", "then", "there", "these", "they",
    "this", "those", "through", "to", "too", "under", "up", "upon", "very", "via", "was", "we",
    "were", "what", "when", "where", "which", "while", "who", "whom", "why", "will", "with",
    "would", "you", "your",
];

fn is_stop_word(tok: &str) -> bool {
    STOP_WORDS.binary_search(&tok).is_ok()
}

/// Splits `camelCase`, `PascalCase`, acronyms (`HTTPServer` -> `http server`,
/// `ExitForCode` -> `exit for code`, `parseJSON2HTML` -> `parse json 2 html`),
/// `snake_case`, `kebab-case`, and structural separators (`::`, `.`, `/`, etc.)
/// into lowercase sub-tokens while preserving exact lowercased coarse tokens
/// (deduplicated, space-separated) for FTS5 indexing and query expansion.
pub fn split_identifier_tokens(input: &str) -> String {
    collect_identifier_tokens(input).join(" ")
}

fn collect_identifier_tokens(input: &str) -> Vec<String> {
    let mut out = Vec::new();
    let mut seen: HashSet<String> = HashSet::new();

    for raw_coarse in input.split(|c: char| !c.is_alphanumeric() && c != '_' && c != '-') {
        let coarse = raw_coarse.trim_matches(|c| c == '_' || c == '-');
        if coarse.is_empty() {
            continue;
        }
        let coarse_lower = coarse.to_lowercase();
        if seen.insert(coarse_lower.clone()) {
            out.push(coarse_lower);
        }

        for seg in coarse.split(['_', '-']) {
            if seg.is_empty() {
                continue;
            }
            for sub in split_camel_and_digits(seg) {
                let sub_lower = sub.to_lowercase();
                if !sub_lower.is_empty() && seen.insert(sub_lower.clone()) {
                    out.push(sub_lower);
                }
            }
        }
    }

    out
}

fn split_camel_and_digits(segment: &str) -> Vec<String> {
    let chars: Vec<char> = segment.chars().collect();
    if chars.is_empty() {
        return Vec::new();
    }

    let mut parts = Vec::new();
    let mut start = 0usize;

    for i in 1..chars.len() {
        let prev = chars[i - 1];
        let curr = chars[i];
        let next = chars.get(i + 1).copied();

        let lower_to_upper = prev.is_lowercase() && curr.is_uppercase();
        let acronym_end =
            prev.is_uppercase() && curr.is_uppercase() && next.is_some_and(char::is_lowercase);
        let alpha_digit_boundary = (prev.is_alphabetic() && curr.is_ascii_digit())
            || (prev.is_ascii_digit() && curr.is_alphabetic());

        if lower_to_upper || acronym_end || alpha_digit_boundary {
            parts.push(chars[start..i].iter().collect());
            start = i;
        }
    }
    parts.push(chars[start..].iter().collect());
    parts
}

/// Escapes a single token as an FTS5 double-quoted string literal so punctuation
/// (`-`, `:`, `.`, `*`) and FTS5 operators (`AND`, `OR`, `NOT`, `NEAR`) are
/// treated strictly as literal terms.
pub fn escape_fts5_term(term: &str) -> String {
    format!("\"{}\"", term.replace('"', "\"\""))
}

/// Expands a natural-language or identifier query into stop-word-filtered,
/// identifier-split, FTS5-escaped terms suitable for joining with `" OR "`,
/// capped at [`MAX_FTS_OR_TERMS`] high-signal terms.
pub fn expand_fts_or_query(query: &str) -> Vec<String> {
    let all_tokens = collect_identifier_tokens(query);
    if all_tokens.is_empty() {
        return Vec::new();
    }

    let mut filtered: Vec<(usize, String)> = all_tokens
        .iter()
        .enumerate()
        .filter(|(_, tok)| tok.chars().count() >= 2 && !is_stop_word(tok))
        .map(|(idx, tok)| (idx, tok.clone()))
        .collect();

    // If every token was a stop word or single char (e.g. a single-letter symbol query),
    // fall back to all non-empty tokens rather than returning an empty query.
    if filtered.is_empty() {
        filtered = all_tokens.into_iter().enumerate().collect();
    }

    if filtered.len() > MAX_FTS_OR_TERMS {
        // Retain the highest-signal terms (compound identifiers and longer words),
        // then restore original query order for deterministic FTS5 expression output.
        filtered.sort_by(|(idx_a, a), (idx_b, b)| {
            let compound_a = a.contains('_') || a.contains('-');
            let compound_b = b.contains('_') || b.contains('-');
            compound_b
                .cmp(&compound_a)
                .then_with(|| b.len().cmp(&a.len()))
                .then_with(|| idx_a.cmp(idx_b))
        });
        filtered.truncate(MAX_FTS_OR_TERMS);
        filtered.sort_by_key(|(idx, _)| *idx);
    }

    filtered
        .into_iter()
        .map(|(_, tok)| escape_fts5_term(&tok))
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stop_words_list_is_sorted_for_binary_search() {
        for pair in STOP_WORDS.windows(2) {
            assert!(
                pair[0] < pair[1],
                "STOP_WORDS must be strictly sorted: {:?} >= {:?}",
                pair[0],
                pair[1]
            );
        }
    }

    #[test]
    fn splits_camel_pascal_acronyms_digits_and_delimiters() {
        assert_eq!(
            split_identifier_tokens("HTTPServer"),
            "httpserver http server"
        );
        assert_eq!(
            split_identifier_tokens("ExitForCode"),
            "exitforcode exit for code"
        );
        assert_eq!(
            split_identifier_tokens("parseJSON2HTML"),
            "parsejson2html parse json 2 html"
        );
        assert_eq!(
            split_identifier_tokens("verify_webhook_signature"),
            "verify_webhook_signature verify webhook signature"
        );
        assert_eq!(
            split_identifier_tokens("kebab-case-token"),
            "kebab-case-token kebab case token"
        );
        assert_eq!(
            split_identifier_tokens("crates/intel-store/src/sqlite.rs::IndexStore"),
            "crates intel-store intel store src sqlite rs indexstore index"
        );
        assert_eq!(split_identifier_tokens("AIRA-82"), "aira-82 aira 82");
        assert_eq!(split_identifier_tokens("simple"), "simple");
        assert_eq!(split_identifier_tokens("   :: / . "), "");
    }

    #[test]
    fn deduplicates_repeated_tokens_preserving_order() {
        assert_eq!(
            split_identifier_tokens("getHTTP get_http HTTP"),
            "gethttp get http get_http"
        );
    }

    #[test]
    fn expand_fts_or_query_filters_stop_words_escapes_and_caps() {
        let terms = expand_fts_or_query("How does ExitForCode handle the stripe-webhook?");
        assert_eq!(
            terms,
            vec![
                "\"exitforcode\"",
                "\"exit\"",
                "\"code\"",
                "\"handle\"",
                "\"stripe-webhook\"",
                "\"stripe\"",
                "\"webhook\"",
            ]
        );

        // Operators and quotes are safely escaped as literals
        let ops = expand_fts_or_query("NOT AND OR NEAR foo\"bar");
        assert_eq!(ops, vec!["\"near\"", "\"foo\"", "\"bar\""]);
        assert_eq!(escape_fts5_term("a\"b"), "\"a\"\"b\"");

        // Long queries are capped to MAX_FTS_OR_TERMS while keeping high-signal identifiers
        let long = "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi verify_webhook_signature";
        let capped = expand_fts_or_query(long);
        assert_eq!(capped.len(), MAX_FTS_OR_TERMS);
        assert!(capped.contains(&"\"verify_webhook_signature\"".to_string()));

        // Stop-word-only query still falls back to non-empty terms
        assert_eq!(expand_fts_or_query("the for"), vec!["\"the\"", "\"for\""]);
        assert!(expand_fts_or_query("   ").is_empty());
    }
}
