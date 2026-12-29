//! Deterministic token estimation and output budget tracking.

use crate::SourceSlice;

/// Fits one function with its callers and tests. `aira` prints both limits
/// (`internal/intelclient/protocol.go`), and a Go test compares them.
pub const DEFAULT_BUDGET_TOKENS: u32 = 2_000;
pub const MAX_BUDGET_TOKENS: u32 = 8_192;

/// Fast, deterministic, conservative token estimate for code & prose.
/// Uses `max(ceil(chars / 4), whitespace_words)` so dense code punctuation
/// and short identifiers are both accounted for without requiring a tokenizer.
pub fn estimate_tokens(text: &str) -> u32 {
    if text.is_empty() {
        return 0;
    }
    let char_count = text.chars().count();
    let by_chars = char_count.div_ceil(4);
    let by_words = text.split_whitespace().count();
    let est = by_chars.max(by_words).max(1);
    u32::try_from(est).unwrap_or(u32::MAX)
}

/// The part of a reply that no list item accounts for: about 300 bytes of response envelope and
/// 180 bytes for a truncation warning.
pub const REPLY_OVERHEAD_TOKENS: u32 = 120;

/// What `value` costs as one list item of a reply: 4 bytes of compact JSON per token, with the
/// comma.
pub fn json_tokens<T: serde::Serialize + ?Sized>(value: &T) -> u32 {
    let bytes = serde_json::to_vec(value).map_or(usize::MAX, |json| json.len());
    u32::try_from(bytes.saturating_add(1).div_ceil(4)).unwrap_or(u32::MAX)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct TokenBudget {
    limit: u32,
    used: u32,
}

impl TokenBudget {
    pub fn new(limit: u32) -> Self {
        Self {
            limit: limit.min(MAX_BUDGET_TOKENS),
            used: 0,
        }
    }

    pub fn from_optional(limit: Option<u32>, default_limit: u32) -> Self {
        Self::new(limit.unwrap_or(default_limit))
    }

    pub fn limit(&self) -> u32 {
        self.limit
    }

    pub fn used(&self) -> u32 {
        self.used
    }

    pub fn remaining(&self) -> u32 {
        self.limit.saturating_sub(self.used)
    }

    pub fn is_exhausted(&self) -> bool {
        self.used >= self.limit
    }

    /// Consumes `tokens` if they fit within the remaining budget.
    pub fn try_consume(&mut self, tokens: u32) -> bool {
        if tokens > self.remaining() {
            return false;
        }
        self.used = self.used.saturating_add(tokens);
        true
    }

    /// Consumes `tokens` whether they fit or not: a part of the reply that cannot be left out.
    pub fn charge(&mut self, tokens: u32) {
        self.used = self.used.saturating_add(tokens);
    }

    /// How many of `items` fit, from the first on. They are consumed.
    pub fn fit_count<T: serde::Serialize>(&mut self, items: &[T]) -> usize {
        let fits = |item: &T| self.try_consume(json_tokens(item));
        items.iter().map(fits).take_while(|fit| *fit).count()
    }

    /// Cuts `items` to those that fit. Returns whether one was dropped.
    pub fn fit<T: serde::Serialize>(&mut self, items: &mut Vec<T>) -> bool {
        let all = items.len();
        items.truncate(self.fit_count(items));
        items.len() < all
    }

    /// Cuts `text` to the characters that fit as a JSON string, with an ellipsis. Returns
    /// whether it was cut.
    pub fn truncate_text(&mut self, text: &str) -> (String, bool) {
        if self.try_consume(json_tokens(text)) {
            return (text.to_string(), false);
        }
        // The quotes, the comma and the ellipsis cost 6 bytes.
        let mut left = (self.remaining() as usize * 4).saturating_sub(6);
        let end = text.char_indices().find(|(_, ch)| {
            let cost = json_char_bytes(*ch);
            let full = cost > left;
            left = left.saturating_sub(cost);
            full
        });
        let end = end.map_or(text.len(), |(at, _)| at);
        self.used = self.used.max(self.limit);
        let cut = &text[..end];
        let shown = if cut.is_empty() {
            String::new()
        } else {
            format!("{cut}…")
        };
        (shown, true)
    }

    /// Cuts `slice` to the lines that fit, or to the start of the first line if that is too
    /// long. `None` if nothing fits. Returns whether it was cut.
    pub fn fit_slice(&mut self, mut slice: SourceSlice) -> (Option<SourceSlice>, bool) {
        if self.try_consume(json_tokens(&slice)) {
            return (Some(slice), false);
        }
        let content = std::mem::take(&mut slice.content);
        slice.truncated = true;
        let mut longest_fitting = |ends: Vec<usize>| {
            let count = ends.partition_point(|end| {
                slice.content = content[..*end].to_string();
                json_tokens(&slice) <= self.remaining()
            });
            count.checked_sub(1).map(|last| ends[last])
        };
        let line_ends = content.match_indices('\n').map(|(at, _)| at).collect();
        let first_line = content.lines().next().unwrap_or_default();
        let char_ends = || {
            first_line
                .char_indices()
                .skip(1)
                .map(|(at, _)| at)
                .collect()
        };
        let Some(end) = longest_fitting(line_ends).or_else(|| longest_fitting(char_ends())) else {
            return (None, true);
        };
        slice.content = content[..end].to_string();
        slice.end_line = slice.start_line + slice.content.matches('\n').count() as u32;
        self.charge(json_tokens(&slice));
        (Some(slice), true)
    }
}

/// What `ch` costs inside a JSON string.
fn json_char_bytes(ch: char) -> usize {
    match ch {
        '"' | '\\' | '\n' | '\r' | '\t' | '\u{8}' | '\u{c}' => 2,
        ch if ch < ' ' => 6,
        ch => ch.len_utf8(),
    }
}
