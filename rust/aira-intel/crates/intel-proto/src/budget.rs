//! Deterministic token estimation and output budget tracking.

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

    /// Estimates and consumes tokens for `text` if it fits.
    pub fn try_consume_text(&mut self, text: &str) -> bool {
        self.try_consume(estimate_tokens(text))
    }

    /// Consumes as much of `text` as fits in the remaining budget, returning
    /// `(output, truncated)`. Truncation is always UTF-8 char-boundary safe.
    pub fn truncate_text(&mut self, text: &str) -> (String, bool) {
        let est = estimate_tokens(text);
        if est <= self.remaining() {
            self.used = self.used.saturating_add(est);
            return (text.to_string(), false);
        }
        let rem = self.remaining();
        if rem == 0 {
            return (String::new(), true);
        }
        // Reserve ~1 token for the ellipsis suffix when truncating.
        let max_chars = (rem.saturating_sub(1) as usize).saturating_mul(4);
        let mut cut = String::new();
        for ch in text.chars().take(max_chars) {
            cut.push(ch);
        }
        if !cut.is_empty() {
            cut.push('…');
        }
        self.used = self.limit;
        (cut, true)
    }
}
